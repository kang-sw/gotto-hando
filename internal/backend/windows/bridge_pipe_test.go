//go:build windows

package windows

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend/dryrun"
	"github.com/kang-sw/gotto-hando/internal/bridge"
)

var bridgePipeTestID atomic.Uint64

func uniqueBridgePipeName(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf(`\\.\pipe\gotto-hando-test-%d-%d`, os.Getpid(), bridgePipeTestID.Add(1))
}

func acceptBridgePipe(t *testing.T, l *PipeListener) <-chan io.ReadWriteCloser {
	t.Helper()
	accepted := make(chan io.ReadWriteCloser, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		accepted <- conn
	}()
	return accepted
}

func TestPipeConnCloseFlushesTerminalFrameBeforeDisconnect(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted
	if _, err := server.Write([]byte("terminal-done\n")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()

	select {
	case err := <-closed:
		t.Fatalf("Close returned before client read terminal frame: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	buf := make([]byte, len("terminal-done\n"))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read terminal frame: %v", err)
	}
	if got := string(buf); got != "terminal-done\n" {
		t.Errorf("terminal frame = %q", got)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after client consumed terminal frame")
	}
	var eofBuf [1]byte
	if n, err := client.Read(eofBuf[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("client Read after server DisconnectNamedPipe = (%d, %v), want (0, io.EOF)", n, err)
	}

	nextAccepted := acceptBridgePipe(t, l)
	nextClient, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer nextClient.Close()
	select {
	case nextServer := <-nextAccepted:
		_ = nextServer.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not accept a client after clean flush")
	}
}

func TestPipeConnCloseAfterDisconnectedFlushAllowsNextAccept(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	if _, err := server.Write([]byte("terminal-done\n")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()

	select {
	case err := <-closed:
		t.Fatalf("Close returned before client disconnected: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	_ = client.Close()
	select {
	case err := <-closed:
		if err == nil {
			t.Fatal("Close succeeded after the client disconnected during flush, want flush error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after the client disconnected during flush")
	}

	nextAccepted := acceptBridgePipe(t, l)
	nextClient, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer nextClient.Close()
	select {
	case nextServer := <-nextAccepted:
		_ = nextServer.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not accept a client after disconnected flush")
	}
}

func TestOverlappedPipeConcurrentReadAndWrite(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted
	defer server.Close()

	// Start a blocked Read on both ends simultaneously.
	serverReadCh := make(chan string, 1)
	serverReadErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		n, err := server.Read(buf)
		if err != nil {
			serverReadErr <- err
			return
		}
		serverReadCh <- string(buf[:n])
	}()

	clientReadCh := make(chan string, 1)
	clientReadErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		n, err := client.Read(buf)
		if err != nil {
			clientReadErr <- err
			return
		}
		clientReadCh <- string(buf[:n])
	}()

	// Give both Reads time to enter overlapped wait, then Write concurrently
	// from both ends: overlapped handles must never serialize Read against Write.
	time.Sleep(50 * time.Millisecond)

	if _, err := server.Write([]byte("server-event\n")); err != nil {
		t.Fatalf("server.Write while server.Read pending: %v", err)
	}
	select {
	case err := <-clientReadErr:
		t.Fatalf("client.Read: %v", err)
	case got := <-clientReadCh:
		if got != "server-event\n" {
			t.Fatalf("client read = %q, want %q", got, "server-event\n")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client.Read timed out during concurrent overlapped I/O")
	}

	if _, err := client.Write([]byte(`{"v":1,"cancel":true}` + "\n")); err != nil {
		t.Fatalf("client.Write while server.Read pending: %v", err)
	}
	select {
	case err := <-serverReadErr:
		t.Fatalf("server.Read: %v", err)
	case got := <-serverReadCh:
		if got != `{"v":1,"cancel":true}`+"\n" {
			t.Fatalf("server read = %q, want cancel frame", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Read timed out receiving cancel frame")
	}
}

func TestPipeConnCancelReadUnblocksReadWithoutBreakingWrite(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted

	rc, ok := server.(interface{ CancelRead() })
	if !ok {
		t.Fatalf("server conn %T does not implement CancelRead()", server)
	}

	readErr := make(chan error, 1)
	go func() {
		var buf [16]byte
		_, err := server.Read(buf[:])
		readErr <- err
	}()

	time.Sleep(50 * time.Millisecond)
	rc.CancelRead()

	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("pending Read returned nil after CancelRead, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Read did not unblock after CancelRead")
	}

	// A subsequent Read after CancelRead must return immediately without hanging.
	var buf [16]byte
	if _, err := server.Read(buf[:]); err == nil {
		t.Fatal("subsequent Read after CancelRead returned nil, want error")
	}

	// Writing and flushing terminal frames after CancelRead must still deliver cleanly.
	const payload = `{"event":"done","ok":1,"err":1}` + "\n"
	if _, err := server.Write([]byte(payload)); err != nil {
		t.Fatalf("server.Write after CancelRead: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()

	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("client ReadAll: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("client read = %q, want %q", got, payload)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("server.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Close did not finish after client read terminal payload")
	}
}

func TestPipeListenerCloseDuringActiveConnPreservesTerminalFlush(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted

	// Simulate bridge shutdown (CTRL_C / CTRL_BREAK) while a connection is active:
	// PipeListener.Close must NOT cancel or close the active connection's handle.
	if err := l.Close(); err != nil {
		t.Fatalf("listener.Close during active conn: %v", err)
	}

	const payload = `{"line":2,"status":"err","cmd":"sleep","code":"E_CANCELED","msg":"run canceled"}` + "\n" +
		`{"event":"done","ok":1,"err":1,"skip":1,"elapsed_ms":10,"held_released":1}` + "\n"
	if _, err := server.Write([]byte(payload)); err != nil {
		t.Fatalf("server.Write after listener.Close: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()

	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("client ReadAll: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("client read = %q, want %q", got, payload)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("server.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Close did not finish after client consumed terminal frames")
	}

	// After pipeConn.Close finishes, the pipe handle must be closed and Accept must report ErrListenerClosed.
	if _, err := l.Accept(); !errors.Is(err, ErrListenerClosed) {
		t.Fatalf("Accept after close = %v, want ErrListenerClosed", err)
	}
	if c, err := DialBridge(name); err == nil {
		_ = c.Close()
		t.Fatal("DialBridge succeeded after listener and active conn closed, want error")
	}
}

// TestPipeConnPreRequestCancelAndListenerCloseReleasesHandle verifies N3 on
// Windows: if a client connects and sends 0 bytes while the bridge receives a
// shutdown signal (ctx cancel + PipeListener.Close), Session.Handle unblocks
// the initial Read via CancelRead, exits promptly, and pipeConn.Close releases
// the underlying pipe handle cleanly.
func TestPipeConnPreRequestCancelAndListenerCloseReleasesHandle(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted

	ctx, cancel := context.WithCancel(context.Background())
	sess := &bridge.Session{Backend: &dryrun.Backend{}}
	handleDone := make(chan struct{})
	go func() {
		sess.Handle(ctx, server)
		close(handleDone)
	}()

	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	cancel()
	if err := l.Close(); err != nil {
		t.Fatalf("listener.Close: %v", err)
	}

	select {
	case <-handleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Handle did not exit promptly after ctx cancel during idle pre-request read")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Handle exit took %s, want well under 1s", elapsed)
	}

	if _, err := l.Accept(); !errors.Is(err, ErrListenerClosed) {
		t.Fatalf("Accept after close = %v, want ErrListenerClosed", err)
	}
	if c, err := DialBridge(name); err == nil {
		_ = c.Close()
		t.Fatal("DialBridge succeeded after pre-request cancel + listener close, want error")
	}
}

func TestClientPipeConnSetWriteDeadlineNonDestructive(t *testing.T) {
	name := uniqueBridgePipeName(t)
	l, err := listenBridgeAt(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := acceptBridgePipe(t, l)
	client, err := DialBridge(name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted
	defer server.Close()

	wd, ok := client.(interface{ SetWriteDeadline(time.Time) error })
	if !ok {
		t.Fatalf("client conn %T does not implement SetWriteDeadline", client)
	}

	// Past deadline fails Write with os.ErrDeadlineExceeded without closing the pipe.
	if err := wd.SetWriteDeadline(time.Unix(1, 0)); err != nil {
		t.Fatalf("SetWriteDeadline(past): %v", err)
	}
	if _, err := client.Write([]byte("blocked\n")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write after past deadline err = %v, want os.ErrDeadlineExceeded", err)
	}

	// Clearing the deadline allows subsequent Writes on the same live pipe.
	if err := wd.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("SetWriteDeadline(zero): %v", err)
	}
	const payload = "after-clear\n"
	if _, err := client.Write([]byte(payload)); err != nil {
		t.Fatalf("Write after clearing deadline: %v", err)
	}

	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(server, buf); err != nil {
		t.Fatalf("server ReadFull: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("server read = %q, want %q", buf, payload)
	}
}
