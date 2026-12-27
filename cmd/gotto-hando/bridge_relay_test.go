package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend"
	"github.com/kang-sw/gotto-hando/internal/backend/dryrun"
	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/output"
)

// TestWriteBridgeRequestUnblocksOnCancel verifies N4: if conn.Write blocks
// (e.g. an unbuffered pipe or full socket buffer while the bridge is busy),
// canceling ctx unblocks writeBridgeRequest promptly with context.Canceled.
func TestWriteBridgeRequestUnblocksOnCancel(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := writeBridgeRequest(ctx, client, []byte(`{"v":1,"ops":[]}`+"\n"))
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("writeBridgeRequest err = %v, want context.Canceled", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("writeBridgeRequest took %s to unblock after cancel, want <500ms", elapsed)
	}
}

// TestStartBridgeCancelWatcherGraceFallbackOnOldBridge verifies N5(a):
// against an older v0.2.0-style bridge that reads the request and ignores
// post-request cancel frames, startBridgeCancelWatcher terminates boundedly by
// closing conn once bridgeCancelGrace elapses instead of hanging indefinitely.
func TestStartBridgeCancelWatcherGraceFallbackOnOldBridge(t *testing.T) {
	origGrace := bridgeCancelGrace
	bridgeCancelGrace = 80 * time.Millisecond
	t.Cleanup(func() { bridgeCancelGrace = origGrace })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		srv, err := ln.Accept()
		if err != nil {
			return
		}
		defer srv.Close()
		// Simulate v0.2.0 bridge: read only the request line, then hold the
		// connection open during a long sleep without reading cancel frames.
		r := bufio.NewReader(srv)
		_, _ = r.ReadBytes('\n')
		_, _ = srv.Write([]byte(`{"event":"start","out":"","dest":"local","target":{"os":"darwin"}}` + "\n"))
		time.Sleep(2 * time.Second)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := writeBridgeRequest(ctx, conn, []byte(`{"v":1,"ops":[]}`+"\n")); err != nil {
		t.Fatalf("writeBridgeRequest: %v", err)
	}
	stopWatch := startBridgeCancelWatcher(ctx, conn)
	defer stopWatch()

	sc := bufio.NewScanner(conn)
	if !sc.Scan() {
		t.Fatalf("expected start frame before cancel: %v", sc.Err())
	}

	start := time.Now()
	cancel()
	if sc.Scan() {
		t.Fatalf("unexpected frame %q after old-bridge cancel", sc.Text())
	}
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("old-bridge fallback took %s, want bounded close near %s", elapsed, bridgeCancelGrace)
	}
}

type fullWriteCancelOverlapConn struct {
	net.Conn
	cancel          context.CancelFunc
	kdPressed       <-chan struct{}
	firstWriteDone  atomic.Bool
	deadlineSetCh   chan struct{}
	deadlineSetOnce sync.Once
	deadlineCleared atomic.Bool
	closeCount      atomic.Int32
}

func (c *fullWriteCancelOverlapConn) SetWriteDeadline(t time.Time) error {
	err := c.Conn.SetWriteDeadline(t)
	if t.IsZero() {
		c.deadlineCleared.Store(true)
	} else {
		c.deadlineSetOnce.Do(func() { close(c.deadlineSetCh) })
	}
	return err
}

func (c *fullWriteCancelOverlapConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, err
	}
	if c.firstWriteDone.CompareAndSwap(false, true) {
		// Wait deterministically until the real bridge has pressed shift and
		// entered sleep[]10s, then trigger the exact Write-complete/cancel
		// overlap: cancel ctx and wait for the pre-write watcher to trip the
		// write deadline before Write returns (len(p), nil).
		<-c.kdPressed
		c.cancel()
		<-c.deadlineSetCh
	}
	return n, nil
}

func (c *fullWriteCancelOverlapConn) Close() error {
	c.closeCount.Add(1)
	return c.Conn.Close()
}

// TestWriteBridgeRequestFullWriteCancelHandsOffToCancelFrame verifies H1 end to
// end with a real bridge.Session over TCP (zero sleeps): when ctx cancels right
// as the full request write completes, writeBridgeRequest trips the write
// deadline non-destructively, clears it without closing conn, returns nil, and
// startBridgeCancelWatcher sends {"v":1,"cancel":true}\n so the bridge runs
// releaseAll and delivers E_CANCELED + done.
func TestWriteBridgeRequestFullWriteCancelHandsOffToCancelFrame(t *testing.T) {
	kdPressed := make(chan struct{})
	var kdOnce sync.Once
	be := &dryrun.Backend{
		FailOn: func(call string) error {
			if call == "KeyDown shift" {
				kdOnce.Do(func() { close(kdPressed) })
			}
			return nil
		},
	}
	sess := &bridge.Session{Backend: be}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		srv, err := ln.Accept()
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		sess.Handle(context.Background(), srv)
	}()

	rawConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	opts := parsedOptions{Dest: "local", Delay: "0"}
	seq, diags := parseAndValidate(opts, []string{"kd[]shift", "sleep[]10s", "k[]a"})
	if len(diags) > 0 {
		t.Fatalf("parseAndValidate diags: %+v", diags)
	}
	req, err := bridge.EncodeRequest(seq, bridge.RunEnvelope{DeadlineMS: 15000})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapped := &fullWriteCancelOverlapConn{
		Conn:          rawConn,
		cancel:        cancel,
		kdPressed:     kdPressed,
		deadlineSetCh: make(chan struct{}),
	}

	start := time.Now()
	if err := writeBridgeRequest(ctx, wrapped, append(req, '\n')); err != nil {
		t.Fatalf("writeBridgeRequest err = %v, want nil on committed full write", err)
	}
	if !wrapped.deadlineCleared.Load() {
		t.Fatal("writeBridgeRequest did not clear write deadline with time.Time{}")
	}
	if got := wrapped.closeCount.Load(); got != 0 {
		t.Fatalf("Close calls after full write = %d, want 0 (conn must stay open for cancel frame)", got)
	}

	stopWatch := startBridgeCancelWatcher(ctx, wrapped)
	var events []map[string]any
	sc := bufio.NewScanner(wrapped)
	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("decode event %q: %v", sc.Text(), err)
		}
		events = append(events, ev)
	}
	stopWatch()
	<-serverDone

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancel-frame handoff took %s, want well under 10s", elapsed)
	}
	if len(events) != 6 {
		t.Fatalf("events = %+v, want 6 (start, ok, err, skip, warn, done)", events)
	}
	if events[2]["status"] != "err" || events[2]["code"] != "E_CANCELED" {
		t.Fatalf("events[2] = %+v, want err/E_CANCELED", events[2])
	}
	if events[3]["status"] != "skip" {
		t.Fatalf("events[3] = %+v, want skip", events[3])
	}
	if events[4]["status"] != "warn" || events[4]["cmd"] != "kd" {
		t.Fatalf("events[4] = %+v, want warn/kd", events[4])
	}
	if events[5]["event"] != "done" || events[5]["err"] != float64(1) || events[5]["held_released"] != float64(1) {
		t.Fatalf("events[5] = %+v, want done err=1 held_released=1", events[5])
	}
	foundRelease := false
	for _, c := range be.Calls {
		if c == "KeyUp shift" {
			foundRelease = true
		}
		if c == "KeyDown a" {
			t.Fatalf("calls = %v, line 3 (k[]a) must not run after cancel", be.Calls)
		}
	}
	if !foundRelease {
		t.Fatalf("calls = %v, want KeyUp shift from releaseAll", be.Calls)
	}
}

type deadlineBlockedWriteConn struct {
	cancel          context.CancelFunc
	returnBytes     int
	deadlineSetCh   chan struct{}
	deadlineSetOnce sync.Once
	writes          atomic.Int32
	closes          atomic.Int32
}

func (c *deadlineBlockedWriteConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *deadlineBlockedWriteConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		c.deadlineSetOnce.Do(func() { close(c.deadlineSetCh) })
	}
	return nil
}

func (c *deadlineBlockedWriteConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	if c.cancel != nil {
		c.cancel()
		<-c.deadlineSetCh
	}
	return c.returnBytes, os.ErrDeadlineExceeded
}

func (c *deadlineBlockedWriteConn) Close() error {
	c.closes.Add(1)
	return nil
}

// TestWriteBridgeRequestPartialOrZeroWriteOnCancelClosesConn verifies H1
// deterministically (zero sleeps): when Write is interrupted by the write
// deadline with zero or partial bytes written, writeBridgeRequest closes conn
// and returns context.Canceled.
func TestWriteBridgeRequestPartialOrZeroWriteOnCancelClosesConn(t *testing.T) {
	payload := []byte(`{"v":1,"ops":[]}` + "\n")
	cases := []struct {
		name        string
		returnBytes int
	}{
		{"zero_bytes", 0},
		{"partial_bytes", len(payload) / 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			conn := &deadlineBlockedWriteConn{
				cancel:        cancel,
				returnBytes:   tc.returnBytes,
				deadlineSetCh: make(chan struct{}),
			}

			err := writeBridgeRequest(ctx, conn, payload)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("writeBridgeRequest err = %v, want context.Canceled", err)
			}
			if got := conn.closes.Load(); got != 1 {
				t.Fatalf("Close calls = %d, want 1", got)
			}
		})
	}
}

// TestWriteBridgeRequestPreCanceledSkipsWrite verifies that an already-canceled
// ctx returns ctx.Err() without attempting Write or Close.
func TestWriteBridgeRequestPreCanceledSkipsWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn := &deadlineBlockedWriteConn{deadlineSetCh: make(chan struct{})}

	err := writeBridgeRequest(ctx, conn, []byte(`{"v":1,"ops":[]}`+"\n"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("writeBridgeRequest err = %v, want context.Canceled", err)
	}
	if conn.writes.Load() != 0 || conn.closes.Load() != 0 {
		t.Fatalf("writes=%d closes=%d, want 0/0 on pre-canceled ctx", conn.writes.Load(), conn.closes.Load())
	}
}

func bridgeImage() backend.Image {
	return backend.Image{W: 2, H: 1, OriginX: -4, OriginY: 3, Scale: 1.5, Pixels: []byte{1, 2, 3, 255, 4, 5, 6, 255}}
}

// Use the production request upload and watcher, with either a real session
// or a scripted peer that can send abnormal stream boundaries.
func bridgeRun(t *testing.T, opts parsedOptions, serve func(net.Conn), lines ...string) (string, int) {
	t.Helper()
	opts.Dest = "local"
	opts.Delay = "0"
	seq, diags := parseAndValidate(opts, lines)
	if len(diags) != 0 {
		t.Fatalf("parse %v: %v", lines, diags)
	}
	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer server.Close()
		serve(server)
	}()
	var buf bytes.Buffer
	code := runBridgeRequest(context.Background(), client, opts, seq, &buf, func(code output.ErrorCode, msg string) int {
		t.Errorf("unexpected abort: %s %s", code, msg)
		return output.AbortExit(code)
	})
	<-finished
	return buf.String(), code
}

func captureSession(be *dryrun.Backend) func(net.Conn) {
	be.CaptureResult = bridgeImage()
	session := &bridge.Session{Backend: be}
	return func(conn net.Conn) { session.Handle(context.Background(), conn) }
}

func TestBridgeCaptureFiles(t *testing.T) {
	for _, mode := range []string{"plain", "quiet", "jsonl", "inline", "env", "default"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "missing")
			explicit := filepath.Join(root, "nested", "shot.png")
			opts := parsedOptions{Out: dir, JSONL: mode == "jsonl", Quiet: mode == "quiet" || mode == "inline", InlineCaptures: mode == "inline"}
			if mode == "env" || mode == "default" {
				opts.Out = ""
				t.Setenv("GOTTO_HANDO_OUT", dir)
				if mode == "default" {
					t.Setenv("GOTTO_HANDO_OUT", "")
					t.Setenv("TMPDIR", root)
				}
			}
			out, code := bridgeRun(t, opts, captureSession(&dryrun.Backend{}), "cap", "cap[]"+explicit, "cap[n=2,ms=5,label=pair]")
			if code != 0 || strings.Contains(out, `"data"`) {
				t.Fatalf("exit %d: %s", code, out)
			}
			if opts.InlineCaptures {
				if strings.Count(out, "(inline) 2x1 origin=-4,3 scale=1.5") != 4 {
					t.Fatalf("inline detail: %s", out)
				}
				if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
					t.Fatalf("unexpected files %v %v", files, err)
				}
				return
			}
			if mode == "default" {
				dir = strings.TrimPrefix(strings.Split(out, "\n")[0], "out ")
				if filepath.Dir(filepath.Clean(dir)) != filepath.Join(root, "gotto-hando", "local") {
					t.Fatalf("default: %q", dir)
				}
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 3 || !strings.HasPrefix(files[0].Name(), "0000-cap-") || !strings.HasPrefix(files[1].Name(), "0002-pair-") {
				t.Fatalf("files %v %v: %s", files, err, out)
			}
			paths := []string{filepath.Join(dir, files[0].Name()), explicit, filepath.Join(dir, files[1].Name()), filepath.Join(dir, files[2].Name())}
			for _, path := range paths {
				data, err := os.ReadFile(path)
				if err != nil || !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
					t.Fatalf("PNG %s: %v", path, err)
				}
				if !opts.JSONL && !strings.Contains(out, path+" 2x1 origin=-4,3 scale=1.5") {
					t.Errorf("missing %s in %s", path, out)
				}
			}
			if opts.JSONL {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				var burst struct {
					Path   string
					Frames []struct{ Path string }
				}
				if len(lines) != 5 || capturePathFromLine(t, lines[1]) != paths[0] || capturePathFromLine(t, lines[2]) != explicit {
					t.Fatalf("unexpected JSONL %s", out)
				}
				if json.Unmarshal([]byte(lines[3]), &burst) != nil || burst.Path != paths[2] || len(burst.Frames) != 2 ||
					burst.Frames[0].Path != paths[2] || burst.Frames[1].Path != paths[3] {
					t.Fatalf("unexpected JSONL %s", out)
				}
			}
		})
	}
}

func TestBridgeErrorCaptureAndSkip(t *testing.T) {
	for _, cmd := range []string{"paste[f]", "cap[]"} {
		t.Run(cmd, func(t *testing.T) {
			original := writeTempFile(t, "source")
			skipped := writeTempFile(t, "preserve")
			dir := t.TempDir()
			failed := false
			be := &dryrun.Backend{FailOn: func(call string) error {
				if !failed && (strings.HasPrefix(call, "ClipboardSet ") || strings.HasPrefix(call, "Capture ")) {
					failed = true
					return errors.New("forced failure")
				}
				return nil
			}}
			out, code := bridgeRun(t, parsedOptions{Out: dir, JSONL: true, CapOnError: true}, captureSession(be), cmd+original, "cap[]"+skipped)
			if code != 1 || !strings.Contains(out, `"status":"skip","cmd":"cap"`) || !strings.Contains(out, `"ok":1,"err":1,"skip":1`) {
				t.Fatalf("exit %d: %s", code, out)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 || !strings.HasPrefix(files[0].Name(), "0000-error-") {
				t.Fatalf("error capture %v %v: %s", files, err, out)
			}
			for path, want := range map[string]string{original: "source", skipped: "preserve"} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Fatalf("%s = %q %v", path, got, err)
				}
			}
		})
	}
}

func TestBridgeCaptureWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keep   bool
		lines  []string
		counts string
	}{
		{"fail-fast", false, []string{"cap", "sleep[]5s", "qinfo"}, `"ok":0,"err":2,"skip":1`},
		{"keep-going", true, []string{"cap", "qinfo"}, `"ok":1,"err":1,"skip":0`},
		{"last", false, []string{"cap"}, `"ok":0,"err":1,"skip":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := parsedOptions{Out: writeTempFile(t, "blocked"), KeepGoing: tc.keep, JSONL: true, CapOnError: true}
			out, code := bridgeRun(t, opts, captureSession(&dryrun.Backend{}), tc.lines...)
			if code != 1 || !strings.Contains(out, `"src":"cap","code":"E_CAPTURE"`) || !strings.Contains(out, tc.counts) || strings.Contains(out, "unknown") {
				t.Fatalf("exit %d: %s", code, out)
			}
			if tc.name == "fail-fast" && (!strings.Contains(out, "E_CANCELED") || !strings.Contains(out, `"status":"skip"`)) {
				t.Fatalf("no cancellation: %s", out)
			}
			if tc.keep && !strings.Contains(out, `"status":"ok","cmd":"qinfo"`) {
				t.Fatalf("missing later result: %s", out)
			}
		})
	}
}

func scriptedBridge(wire string) func(net.Conn) {
	return func(conn net.Conn) {
		if _, err := bufio.NewReader(conn).ReadBytes('\n'); err == nil {
			_, _ = io.WriteString(conn, wire)
		}
	}
}

const relayStart = `{"event":"start","target":{"os":"darwin"}}` + "\r\n"

func TestBridgeInlineVerbatim(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.txt")
	body := `{"line":1, "cmd":"cap","status":"ok","fmt":"png","data":"UE5H"}` + "\n" +
		`{"line":2,"cmd":"qclip","status":"ok","text":"no write"}` + "\n" +
		`{"line":3, "cmd":"paste","status":"err","src":"paste[]","code":"E_CLIPBOARD","msg":"failed"}` + "\n" +
		`{"event":"done", "ok":2,"err":1,"skip":0}`
	out, code := bridgeRun(t, parsedOptions{JSONL: true, InlineCaptures: true, Out: dir}, scriptedBridge(relayStart+body), "cap", "qclip[f]"+path, "paste[]text")
	_, tail, _ := strings.Cut(out, "\n")
	if code != 1 || tail != body+"\n" {
		t.Fatalf("exit %d: %s", code, out)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("unexpected files %v %v", files, err)
	}
}

// Simulate a peer that stopped accepting writes just before cancellation.
type rejectedCancelConn struct {
	net.Conn
	attempted chan struct{}
}

func (c rejectedCancelConn) Write(p []byte) (int, error) {
	if bridge.IsCancelFrame(p) {
		close(c.attempted)
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func TestBridgeLateCancelDrainsDone(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	conn := rejectedCancelConn{client, make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := startBridgeCancelWatcher(ctx, conn)
	defer stop()
	cancel()
	<-conn.attempted
	go func() { _, _ = io.WriteString(server, `{"event":"done"}`+"\n") }()
	if line, ok := readRelayLine(bufio.NewReader(client)); !ok || string(line) != `{"event":"done"}` {
		t.Fatalf("lost pending done: %q", line)
	}
}
