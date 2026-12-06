package main

import (
	"bufio"
	"context"
	"net"
	"testing"
	"time"
)

// TestWriteBridgeRequestUnblocksOnCancel verifies N4: if conn.Write blocks
// (e.g. an unbuffered pipe or full socket buffer while the bridge is busy),
// canceling ctx closes conn and unblocks writeBridgeRequest promptly.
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
	if err == nil {
		t.Fatal("writeBridgeRequest returned nil on blocked unbuffered pipe after cancel, want error")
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
