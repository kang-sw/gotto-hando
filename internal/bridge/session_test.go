package bridge_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend"
	"github.com/kang-sw/gotto-hando/internal/backend/dryrun"
	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/syntax"
)

func parseSeq(t *testing.T, lines ...string) *ir.Sequence {
	t.Helper()
	seq, diags := syntax.Parse(lines, ir.Defaults{})
	if len(diags) != 0 {
		t.Fatalf("parse diags: %+v", diags)
	}
	if d := ir.Validate(seq, len(lines)); len(d) != 0 {
		t.Fatalf("validate diags: %+v", d)
	}
	return seq
}

// writeRequest builds and writes one bridge request (bridge.EncodeRequest +
// "\n") to conn. Run in its own goroutine by callers, since net.Pipe()'s
// Write blocks until the peer's Read has consumed every byte.
func writeRequest(t *testing.T, conn net.Conn, seq *ir.Sequence, env bridge.RunEnvelope) {
	t.Helper()
	body, err := bridge.EncodeRequest(seq, env)
	if err != nil {
		t.Errorf("EncodeRequest: %v", err)
		return
	}
	if _, err := conn.Write(append(body, '\n')); err != nil {
		// A closed/half-torn-down pipe on the read side is expected in the
		// disconnect-mid-run test; only a real caller failure is fatal
		// there, so this stays a soft log, not t.Fatal.
		t.Logf("write request: %v", err)
	}
}

// event is one decoded JSONL line read back from a bridge connection.
type event struct {
	raw    map[string]any
	Event  string
	Line   int
	Status string
	Cmd    string
}

// readEvents reads every '\n'-delimited JSON object from conn until EOF (the
// server closes the connection at the end of Handle) and decodes each into
// an event.
func readEvents(t *testing.T, conn net.Conn) []event {
	t.Helper()
	var out []event
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("decode event %q: %v", line, err)
		}
		ev := event{raw: raw}
		if v, ok := raw["event"].(string); ok {
			ev.Event = v
		}
		if v, ok := raw["line"].(float64); ok {
			ev.Line = int(v)
		}
		if v, ok := raw["status"].(string); ok {
			ev.Status = v
		}
		if v, ok := raw["cmd"].(string); ok {
			ev.Cmd = v
		}
		out = append(out, ev)
	}
	return out
}

// (a) a normal run produces the full start/result.../done JSONL sequence.
func TestHandleNormalRunProducesStartResultsDone(t *testing.T) {
	seq := parseSeq(t, "k[]a", "k[]b")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})

	events := readEvents(t, client)
	<-done

	if len(events) != 4 {
		t.Fatalf("events = %+v, want 4 (start, 2 results, done)", events)
	}
	if events[0].Event != "start" {
		t.Errorf("events[0].Event = %q, want start", events[0].Event)
	}
	if events[1].Status != "ok" || events[1].Cmd != "k" || events[1].Line != 1 {
		t.Errorf("events[1] = %+v, want ok/k/line=1", events[1])
	}
	if events[2].Status != "ok" || events[2].Cmd != "k" || events[2].Line != 2 {
		t.Errorf("events[2] = %+v, want ok/k/line=2", events[2])
	}
	if events[3].Event != "done" {
		t.Errorf("events[3].Event = %q, want done", events[3].Event)
	}
	if v, _ := events[3].raw["ok"].(float64); v != 2 {
		t.Errorf("done.ok = %v, want 2", events[3].raw["ok"])
	}
}

func TestHandleRClipExecutesTargetPathAndStreamsMetadata(t *testing.T) {
	path := t.TempDir() + "/target.txt"
	if err := os.WriteFile(path, []byte("bridge"), 0600); err != nil {
		t.Fatal(err)
	}
	seq := parseSeq(t, "rclip[]"+path)
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() { sess.Handle(context.Background(), server); close(done) }()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})
	events := readEvents(t, client)
	<-done
	if len(events) != 3 || events[1].Cmd != "rclip" || events[1].Status != "ok" {
		t.Fatalf("events = %+v", events)
	}
	if got := events[1].raw["type"]; got != "text" {
		t.Errorf("type = %v", got)
	}
	if got := events[1].raw["bytes"]; got != float64(6) {
		t.Errorf("bytes = %v", got)
	}
	if len(be.Calls) < 2 || !strings.Contains(be.Calls[1], "ClipboardSet") {
		t.Fatalf("calls = %v", be.Calls)
	}
}

// (b) an IR "v" mismatch -> start then abort E_CONNECT, no done.
func TestHandleVersionMismatchAborts(t *testing.T) {
	seq := parseSeq(t, "qinfo")
	seq.V = ir.SchemaVersion + 1 // simulate a caller on a different IR schema
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})

	events := readEvents(t, client)
	<-done

	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (start, abort)", events)
	}
	if events[0].Event != "start" {
		t.Errorf("events[0].Event = %q, want start", events[0].Event)
	}
	if events[1].Event != "abort" {
		t.Fatalf("events[1].Event = %q, want abort", events[1].Event)
	}
	if code, _ := events[1].raw["code"].(string); code != "E_CONNECT" {
		t.Errorf("abort code = %q, want E_CONNECT", code)
	}
	// No line ever ran: the version check happens before engine.Run.
	if len(be.Calls) != 0 {
		t.Errorf("backend calls = %v, want none (version mismatch precedes Preflight/Run)", be.Calls)
	}
}

// (c) two concurrent Handle calls on two net.Pipe()s serialize: the second
// caller's own "start" event is only written after the first caller's
// "done" event, proven by blocking the first run mid-execution via
// dryrun.Backend.FailOn and only releasing it after starting (and letting
// settle) the second Handle goroutine.
func TestHandleSerializesConcurrentRuns(t *testing.T) {
	reached := make(chan struct{})
	release := make(chan struct{})
	var closeOnce sync.Once
	be := &dryrun.Backend{
		FailOn: func(call string) error {
			if call == "KeyDown shift" {
				closeOnce.Do(func() { close(reached) })
				<-release
			}
			return nil
		},
	}
	sess := &bridge.Session{Backend: be}

	blockSeq := parseSeq(t, "kd[]shift")
	fastSeq := parseSeq(t, "qinfo")

	var mu sync.Mutex
	var order []string
	record := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}

	c1, s1 := net.Pipe()
	done1 := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), s1)
		close(done1)
	}()
	go writeRequest(t, c1, blockSeq, bridge.RunEnvelope{})
	read1Done := make(chan struct{})
	go func() {
		for _, ev := range readEvents(t, c1) {
			record("conn1:" + ev.Event)
		}
		close(read1Done)
	}()

	<-reached // the first run is now blocked mid-execution, past its own start

	c2, s2 := net.Pipe()
	done2 := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), s2)
		close(done2)
	}()
	go writeRequest(t, c2, fastSeq, bridge.RunEnvelope{})
	read2Done := make(chan struct{})
	go func() {
		for _, ev := range readEvents(t, c2) {
			record("conn2:" + ev.Event)
		}
		close(read2Done)
	}()

	// Give a wrongly-unlocked second Handle a chance to race ahead before
	// we release the first - if single-run gating were broken, conn2's
	// start would already be recorded here.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	for _, e := range order {
		if e == "conn2:start" {
			mu.Unlock()
			t.Fatal("second Handle produced output before the first finished - single-run gating not enforced")
		}
	}
	mu.Unlock()

	close(release)
	<-done1
	<-done2
	// Wait for both client-side reader goroutines to finish appending to
	// order too - done1/done2 only mean the SERVER side (Handle) returned,
	// not that the client's own event-reading goroutine has drained and
	// recorded everything yet.
	<-read1Done
	<-read2Done

	mu.Lock()
	defer mu.Unlock()
	idx := func(name string) int {
		for i, e := range order {
			if e == name {
				return i
			}
		}
		return -1
	}
	d1, s2start := idx("conn1:done"), idx("conn2:start")
	if d1 < 0 || s2start < 0 {
		t.Fatalf("order = %v, missing conn1:done or conn2:start", order)
	}
	if d1 > s2start {
		t.Fatalf("order = %v, want conn1:done before conn2:start", order)
	}
}

// (c2) a run that ends with a still-held key (kd[]shift, no matching ku)
// streams the end-of-run auto-release "warn" result over the wire, not just
// into Summary.Results - closing the gap the OnResult call added to
// run.go's post-loop releaseAll block (internal/engine/run.go) is meant to
// fix. TestHandleWriteFailureStopsRunAndReleasesHeldKey only checked the
// backend's KeyUp call, never the wire, so it could not have caught the
// warn line being dropped from the bridge's JSONL stream.
//
// Note: output.Result.Detail ("auto-released shift") is plain-mode-only
// (internal/output/writer.go: writeResultJSON never emits an r.Detail
// field, for any command, local or bridged) - so the wire-visible signal
// for this line is status=warn + cmd=kd, not free text. That is true of
// every JSONL run, not a bridge-specific gap, so it is out of scope here.
func TestHandleStreamsAutoReleaseWarn(t *testing.T) {
	seq := parseSeq(t, "kd[]shift")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})

	events := readEvents(t, client)
	<-done

	// Expect: start, ok (kd[]shift itself), warn (auto-release), done.
	if len(events) != 4 {
		t.Fatalf("events = %+v, want 4 (start, ok, warn, done)", events)
	}
	warn := events[2]
	if warn.Status != "warn" || warn.Cmd != "kd" {
		t.Fatalf("events[2] = %+v, want status=warn cmd=kd (the auto-released kd[]shift line)", warn)
	}
	if events[3].Event != "done" {
		t.Fatalf("events[3].Event = %q, want done (warn must precede done)", events[3].Event)
	}
}

// (d) a conn whose Write errors mid-run (simulating a disconnected caller)
// causes the run to stop early and a still-held key to appear released in
// dryrun.Backend.Calls. kd[]shift holds a key that only end-of-run
// releaseAll frees; k[]a/k[]b are plain taps (press+release, never held) so
// the only way "KeyUp shift" appears is via the cancel-triggered
// early-stop's releaseAll, not via k[]a/k[]b's own execution.
func TestHandleWriteFailureStopsRunAndReleasesHeldKey(t *testing.T) {
	seq := parseSeq(t, "kd[]shift", "k[]a", "k[]b")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})

	// Read exactly through the "start" event and the first (kd[]shift)
	// result, then close the client end. OnResult fires AFTER a line has
	// already executed, so k[]a itself still runs and streams its own
	// result - but that stream write is the one that now fails (the
	// client already closed), which cancels runCtx: k[]b (the next line)
	// is never reached, and releaseAll still frees the held shift key.
	sc := bufio.NewScanner(client)
	for i := 0; i < 2; i++ {
		if !sc.Scan() {
			t.Fatalf("scan %d: %v", i, sc.Err())
		}
	}
	client.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Handle did not return after the caller disconnected")
	}

	found := false
	for _, c := range be.Calls {
		if c == "KeyUp shift" {
			found = true
		}
	}
	if !found {
		t.Fatalf("calls = %v, want a KeyUp shift release after the caller disconnected", be.Calls)
	}
	for _, c := range be.Calls {
		if c == "KeyDown b" {
			t.Fatalf("calls = %v, line 3 (k[]b) should not have run after the disconnect", be.Calls)
		}
	}
}

// (e) the RunEnvelope's KeepGoing field (-k) actually reaches engine.Run
// through the wire: decodeRequest (wire.go) maps env.KeepGoing into
// engine.RunOptions, and a JSON-tag typo there would silently break -k
// over ssh while every other test still passes (they all use the zero
// RunEnvelope). Builds the request through the real EncodeRequest path (not
// a hand-built struct) so the assertion covers the whole wire, not just
// decodeRequest in isolation. k[]a fails (FailOn), k[]b is a plain tap
// that only runs if the failure did not stop the line: default (fail-fast)
// skips it, KeepGoing:true runs it.
func TestHandleKeepGoingReachesEngineOverWire(t *testing.T) {
	failOnA := func(call string) error {
		if call == "KeyDown a" {
			return errors.New("injected failure")
		}
		return nil
	}

	run := func(t *testing.T, env bridge.RunEnvelope) []event {
		t.Helper()
		seq := parseSeq(t, "k[]a", "k[]b")
		be := &dryrun.Backend{FailOn: failOnA}
		sess := &bridge.Session{Backend: be}

		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			sess.Handle(context.Background(), server)
			close(done)
		}()
		go writeRequest(t, client, seq, env)

		events := readEvents(t, client)
		<-done
		return events
	}

	t.Run("default fail-fast skips line 2", func(t *testing.T) {
		events := run(t, bridge.RunEnvelope{})
		if len(events) != 4 {
			t.Fatalf("events = %+v, want 4 (start, err, skip, done)", events)
		}
		if events[1].Status != "err" || events[1].Line != 1 {
			t.Errorf("events[1] = %+v, want err/line=1", events[1])
		}
		if events[2].Status != "skip" || events[2].Line != 2 {
			t.Errorf("events[2] = %+v, want skip/line=2 (no -k)", events[2])
		}
	})

	t.Run("keep_going:true runs line 2", func(t *testing.T) {
		events := run(t, bridge.RunEnvelope{KeepGoing: true})
		if len(events) != 4 {
			t.Fatalf("events = %+v, want 4 (start, err, ok, done)", events)
		}
		if events[1].Status != "err" || events[1].Line != 1 {
			t.Errorf("events[1] = %+v, want err/line=1", events[1])
		}
		if events[2].Status != "ok" || events[2].Line != 2 {
			t.Errorf("events[2] = %+v, want ok/line=2 (keep_going reached the wire)", events[2])
		}
	})
}

// (f) a malformed request (unparsable JSON) gets Session.Handle's current,
// deliberately non-JSONL response: a plain "malformed request: <err>\n"
// line, then conn is closed - no "start"/"abort" JSONL events at all
// (session.go: the decode happens before WriteStart is ever called). This
// locks in the existing behavior with a test (review finding I2); it does
// not change the response format.
func TestHandleMalformedRequestGetsPlainTextNotJSONL(t *testing.T) {
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go func() {
		// Not valid JSON at all - ir.Unmarshal (decodeRequest's first step)
		// fails immediately.
		if _, err := client.Write([]byte("not json at all\n")); err != nil {
			t.Logf("write malformed request: %v", err)
		}
	}()

	resp, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	<-done

	text := string(resp)
	if !strings.HasPrefix(text, "malformed request: ") {
		t.Fatalf("response = %q, want it to start with %q", text, "malformed request: ")
	}
	if !strings.HasSuffix(text, "\n") {
		t.Fatalf("response = %q, want a trailing newline", text)
	}
	var probe map[string]any
	if err := json.Unmarshal(resp, &probe); err == nil {
		t.Fatalf("response = %q, want plain text, not valid JSON", text)
	}
}

// (g) Handle's request read is bounded (I3 hardening): a caller that never
// sends a trailing '\n' cannot make Handle buffer unbounded memory. This
// sends well past the 16 MiB cap with no newline and asserts Handle still
// returns promptly (bounded, not hung) with the same "malformed request"
// plain-text response as any other undecodable request - it does not try
// to pin the exact byte count where the cut-off happens, only that it
// exists and does not need i.e. gigabytes to trigger.
func TestHandleBoundsUnterminatedRequestRead(t *testing.T) {
	const overCap = 16*1024*1024 + 4096 // just past the 16 MiB cap
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()

	// Handle blocks writing its "malformed request" response until the
	// peer reads it, so the writer below must run concurrently with the
	// read - reading only after <-done would deadlock (writer never
	// reads, Handle never gets past its own blocked write).
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		written := 0
		for written < overCap {
			n, err := client.Write(chunk)
			written += n
			if err != nil {
				// Expected once Handle stops reading past the cap and later
				// closes conn (defer conn.Close() in session.go) - the
				// blocked Write unblocks with an error.
				return
			}
		}
	}()

	respCh := make(chan []byte, 1)
	go func() {
		resp, _ := io.ReadAll(client)
		respCh <- resp
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Handle did not return - the request read appears unbounded")
	}

	var resp []byte
	select {
	case resp = <-respCh:
	case <-time.After(2 * time.Second):
		t.Fatal("did not read Handle's response after it returned")
	}
	if !strings.HasPrefix(string(resp), "malformed request: ") {
		t.Fatalf("response = %q, want it to start with %q", resp, "malformed request: ")
	}

	client.Close()
	<-writerDone
}

// (h) InlineCaptures regression (260908-feat-remote-ssh Phase 2 Codebase
// Findings "public contract violation"): a cap op run through Handle must
// return inline base64 "data" (never a "path") and must not write any file
// to disk - proves the InlineCaptures: true fix. Before the fix, Handle
// built engine.RunOptions without InlineCaptures, so a cap op fell into
// internal/engine/capture.go's on-disk-write branch and wrote a stray PNG
// into the bridge process's own working directory, violating
// help-remote.txt SESSION BRIDGE's "the bridge writes nothing else to
// disk".
func TestHandleCaptureIsInlinedAndWritesNoFile(t *testing.T) {
	dir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	seq := parseSeq(t, "cap")
	be := &dryrun.Backend{CaptureResult: backend.Image{W: 4, H: 3, Scale: 1, Pixels: make([]byte, 4*3*4)}}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{})

	events := readEvents(t, client)
	<-done

	if len(events) != 3 {
		t.Fatalf("events = %+v, want 3 (start, cap result, done)", events)
	}
	capEvent := events[1]
	if capEvent.Status != "ok" || capEvent.Cmd != "cap" {
		t.Fatalf("events[1] = %+v, want ok/cap", capEvent)
	}
	if _, ok := capEvent.raw["data"]; !ok {
		t.Errorf("cap event = %+v, want an inline \"data\" field", capEvent.raw)
	}
	if _, ok := capEvent.raw["path"]; ok {
		t.Errorf("cap event = %+v, want no \"path\" field (inline captures never carry one)", capEvent.raw)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("working directory has %d entries after Handle, want 0 (the bridge must write nothing to disk): %v", len(entries), entries)
	}
}

// (i) a --request-perms request whose RequestPerms callback succeeds gets
// start + perms (help-remote.txt SESSION BRIDGE :122-129), bypasses the
// engine entirely (no Backend call), and never reaches "done".
func TestHandleRequestPermsSuccess(t *testing.T) {
	be := &dryrun.Backend{}
	sess := &bridge.Session{
		Backend: be,
		RequestPerms: func() (accessibility, screen bool, err error) {
			return true, false, nil
		},
	}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go func() {
		if _, err := client.Write(append(bridge.EncodeRequestPerms(), '\n')); err != nil {
			t.Logf("write request_perms: %v", err)
		}
	}()

	events := readEvents(t, client)
	<-done

	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (start, perms)", events)
	}
	if events[0].Event != "start" {
		t.Errorf("events[0].Event = %q, want start", events[0].Event)
	}
	if events[1].Event != "perms" {
		t.Fatalf("events[1].Event = %q, want perms", events[1].Event)
	}
	if acc, _ := events[1].raw["accessibility"].(string); acc != "ok" {
		t.Errorf("accessibility = %q, want ok", acc)
	}
	if scr, _ := events[1].raw["screen"].(string); scr != "missing" {
		t.Errorf("screen = %q, want missing", scr)
	}
	if len(be.Calls) != 0 {
		t.Errorf("backend calls = %v, want none (request_perms bypasses the engine)", be.Calls)
	}
}

// (j) a --request-perms request against a Session with no RequestPerms
// callback wired (nil, e.g. the windows bridge, which never receives this
// message) gets a defensive abort instead of a panic.
func TestHandleRequestPermsNilCallbackAborts(t *testing.T) {
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be} // RequestPerms left nil.

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go func() {
		if _, err := client.Write(append(bridge.EncodeRequestPerms(), '\n')); err != nil {
			t.Logf("write request_perms: %v", err)
		}
	}()

	events := readEvents(t, client)
	<-done

	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (start, abort)", events)
	}
	if events[1].Event != "abort" {
		t.Fatalf("events[1].Event = %q, want abort", events[1].Event)
	}
	if code, _ := events[1].raw["code"].(string); code != "E_VALIDATE" {
		t.Errorf("abort code = %q, want E_VALIDATE", code)
	}
}

// (k) Session.Handle enforces RunEnvelope.DeadlineMS: a run exceeding it
// reports E_TIMEOUT, releases held keys under a fresh cleanup context, emits
// done with err=1 and held_released=1.
func TestHandleEnforcesDeadlineMS(t *testing.T) {
	seq := parseSeq(t, "kd[]shift", "sleep[]2s", "k[]a")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{DeadlineMS: 60})

	events := readEvents(t, client)
	<-done

	// Expect: start, ok(kd), err(sleep E_TIMEOUT), skip(k), warn(auto-release), done.
	if len(events) != 6 {
		t.Fatalf("events = %+v, want 6 (start, ok, err, skip, warn, done)", events)
	}
	if events[2].Status != "err" || events[2].raw["code"] != "E_TIMEOUT" {
		t.Fatalf("events[2] = %+v, want err/E_TIMEOUT", events[2])
	}
	if events[3].Status != "skip" {
		t.Fatalf("events[3] = %+v, want skip", events[3])
	}
	if events[4].Status != "warn" || events[4].Cmd != "kd" {
		t.Fatalf("events[4] = %+v, want warn/kd", events[4])
	}
	if events[5].Event != "done" || events[5].raw["err"] != float64(1) || events[5].raw["held_released"] != float64(1) {
		t.Fatalf("events[5] = %+v, want done with err=1 held_released=1", events[5])
	}
}

// (l) Session.Handle with DeadlineMS == 0 (v0.2.0 client compatibility) falls
// back to the default 300s deadline and succeeds cleanly.
func TestHandleZeroDeadlineCompat(t *testing.T) {
	seq := parseSeq(t, "k[]a")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{DeadlineMS: 0})

	events := readEvents(t, client)
	<-done

	if len(events) != 3 || events[1].Status != "ok" || events[2].Event != "done" {
		t.Fatalf("events = %+v, want start, ok, done", events)
	}
}

// (m) Parent context cancellation during Session.Handle (bridge shutdown via
// SIGINT/SIGTERM) cancels the in-flight run with E_CANCELED and releases held
// keys before returning.
func TestHandleParentContextCancel(t *testing.T) {
	seq := parseSeq(t, "kd[]shift", "sleep[]2s", "k[]a")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	ctx, cancel := context.WithCancel(context.Background())
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(ctx, server)
		close(done)
	}()
	go writeRequest(t, client, seq, bridge.RunEnvelope{DeadlineMS: 5000})
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()

	events := readEvents(t, client)
	<-done

	if len(events) != 6 {
		t.Fatalf("events = %+v, want 6 (start, ok, err, skip, warn, done)", events)
	}
	if events[2].Status != "err" || events[2].raw["code"] != "E_CANCELED" {
		t.Fatalf("events[2] = %+v, want err/E_CANCELED", events[2])
	}
	if events[4].Status != "warn" || events[4].Cmd != "kd" {
		t.Fatalf("events[4] = %+v, want warn/kd", events[4])
	}
	if events[5].Event != "done" || events[5].raw["err"] != float64(1) || events[5].raw["held_released"] != float64(1) {
		t.Fatalf("events[5] = %+v, want done with err=1 held_released=1", events[5])
	}
}

type cleanupCheckBackend struct {
	*dryrun.Backend
	mu               sync.Mutex
	keyUpHasDeadline []bool
	keyUpLive        []bool
}

func (b *cleanupCheckBackend) KeyUp(ctx context.Context, key string) error {
	b.mu.Lock()
	_, hasDL := ctx.Deadline()
	b.keyUpHasDeadline = append(b.keyUpHasDeadline, hasDL)
	b.keyUpLive = append(b.keyUpLive, ctx.Err() == nil)
	b.mu.Unlock()
	return b.Backend.KeyUp(ctx, key)
}

// (n) Client sending a cancel frame mid-sleep cancels the in-flight run
// immediately, runs bounded releaseAll, and streams E_CANCELED, skip, warn,
// and done over the same connection.
func TestHandleClientCancelFrameCancelsAndStreamsDone(t *testing.T) {
	seq := parseSeq(t, "kd[]shift", "sleep[]10s", "k[]a")
	be := &cleanupCheckBackend{Backend: &dryrun.Backend{}}
	sess := &bridge.Session{Backend: be}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		sess.Handle(context.Background(), server)
		close(done)
	}()

	reqDone := make(chan struct{})
	go func() {
		writeRequest(t, client, seq, bridge.RunEnvelope{DeadlineMS: 15000})
		close(reqDone)
	}()

	start := time.Now()
	sc := bufio.NewScanner(client)
	var events []event
	sentCancel := false
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("decode event %q: %v", line, err)
		}
		ev := event{raw: raw}
		if v, ok := raw["event"].(string); ok {
			ev.Event = v
		}
		if v, ok := raw["line"].(float64); ok {
			ev.Line = int(v)
		}
		if v, ok := raw["status"].(string); ok {
			ev.Status = v
		}
		if v, ok := raw["cmd"].(string); ok {
			ev.Cmd = v
		}
		events = append(events, ev)
		if !sentCancel && ev.Status == "ok" && ev.Cmd == "kd" {
			sentCancel = true
			<-reqDone
			go func() {
				if _, err := client.Write(append(bridge.EncodeCancel(), '\n')); err != nil {
					t.Errorf("write cancel frame: %v", err)
				}
			}()
		}
	}
	<-done
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancel took %s, want well under 1s", elapsed)
	}
	if !sentCancel {
		t.Fatalf("did not observe kd ok before EOF: %+v", events)
	}
	if len(events) != 6 {
		t.Fatalf("events = %+v, want 6 (start, ok, err, skip, warn, done)", events)
	}
	if events[2].Status != "err" || events[2].raw["code"] != "E_CANCELED" {
		t.Fatalf("events[2] = %+v, want err/E_CANCELED", events[2])
	}
	if events[3].Status != "skip" {
		t.Fatalf("events[3] = %+v, want skip", events[3])
	}
	if events[4].Status != "warn" || events[4].Cmd != "kd" {
		t.Fatalf("events[4] = %+v, want warn/kd", events[4])
	}
	if events[5].Event != "done" || events[5].raw["err"] != float64(1) || events[5].raw["held_released"] != float64(1) {
		t.Fatalf("events[5] = %+v, want done with err=1 held_released=1", events[5])
	}
	if len(be.keyUpLive) != 1 || !be.keyUpLive[0] || !be.keyUpHasDeadline[0] {
		t.Fatalf("KeyUp cleanup ctx live=%v hasDeadline=%v, want [true]/[true]", be.keyUpLive, be.keyUpHasDeadline)
	}
	for _, c := range be.Calls {
		if c == "KeyDown a" {
			t.Fatalf("calls = %v, line 3 (k[]a) must not run after cancel", be.Calls)
		}
	}
}

// (o) v0.2.0 half-close compatibility (N1): a caller that writes its request
// and immediately half-closes the write side (CloseWrite) must NOT be treated
// as canceled - request-side EOF leaves the run executing normally to done.
func TestHandleHalfCloseRunsToCompletion(t *testing.T) {
	seq := parseSeq(t, "sleep[]30ms", "qinfo")
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv, err := ln.Accept()
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		sess.Handle(context.Background(), srv)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	tcpConn := conn.(*net.TCPConn)

	body, err := bridge.EncodeRequest(seq, bridge.RunEnvelope{DeadlineMS: 5000})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	if _, err := tcpConn.Write(append(body, '\n')); err != nil {
		t.Fatalf("Write request: %v", err)
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	events := readEvents(t, tcpConn)
	<-done

	if len(events) != 4 {
		t.Fatalf("events = %+v, want 4 (start, sleep ok, qinfo ok, done)", events)
	}
	if events[1].Status != "ok" || events[1].Cmd != "sleep" {
		t.Fatalf("events[1] = %+v, want ok/sleep", events[1])
	}
	if events[2].Status != "ok" || events[2].Cmd != "qinfo" {
		t.Fatalf("events[2] = %+v, want ok/qinfo", events[2])
	}
	if events[3].Event != "done" || events[3].raw["ok"] != float64(2) || events[3].raw["err"] != float64(0) {
		t.Fatalf("events[3] = %+v, want done ok=2 err=0 (half-close must not cancel)", events[3])
	}
}

// (p) Pre-request context cancel (N3): if a client connects and sends 0 bytes,
// canceling Handle's ctx unblocks the initial request read promptly without
// writing a bogus parse error.
func TestHandlePreRequestReadHonorsContextCancel(t *testing.T) {
	be := &dryrun.Backend{}
	sess := &bridge.Session{Backend: be}

	ctx, cancel := context.WithCancel(context.Background())
	client, server := net.Pipe()
	defer client.Close()

	done := make(chan struct{})
	go func() {
		sess.Handle(ctx, server)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Handle did not return promptly after ctx cancel during pre-request read")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Handle took %s to exit after ctx cancel, want <500ms", elapsed)
	}

	resp, _ := io.ReadAll(client)
	if len(resp) != 0 {
		t.Fatalf("response = %q, want empty (no bogus parse error on canceled pre-request read)", resp)
	}
}
