//go:build windows

// bridge_pipe.go implements the session bridge's named-pipe endpoint
// (help-remote.txt SESSION BRIDGE: `\\.\pipe\gotto-hando-<username>`, ACL:
// current user; 260908-feat-remote-ssh Phase 0). It calls
// golang.org/x/sys/windows directly (CreateNamedPipe/ConnectNamedPipe/
// DisconnectNamedPipe/CreateFile/SecurityDescriptorFromString), the same
// convention backend.go/session.go already use for APIs that package
// already wraps - no ffi.go addition, no new dependency
// (github.com/Microsoft/go-winio is deliberately not used).
package windows

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pipeBufSize is CreateNamedPipe's suggested in/out buffer size. The
// bridge's protocol frames one JSON document per read/write (internal/
// bridge's newline-delimited framing), so this only needs to comfortably
// hold one line, not size any hard limit - the OS grows the pipe's
// internal buffer as needed for a single ReadFile/WriteFile call.
const pipeBufSize = 64 * 1024

// ErrBridgeAlreadyRunning is returned by ListenBridge when a bridge for
// this user is already running: CreateNamedPipe with
// FILE_FLAG_FIRST_PIPE_INSTANCE fails ERROR_ACCESS_DENIED/ERROR_PIPE_BUSY
// against an existing single-instance pipe of the same name. The caller
// (dispatch_windows.go's runBridge) surfaces this as "a second instance for
// the same user exits 2" (help.txt --bridge :83-89).
var ErrBridgeAlreadyRunning = errors.New("a gotto-hando bridge for this user is already running")

// ErrListenerClosed is returned by Accept after Close.
var ErrListenerClosed = errors.New("bridge pipe listener closed")

// errPipeReadCanceled is returned by pipeConn.Read after CancelRead.
var errPipeReadCanceled = errors.New("bridge pipe read canceled")

// PipeName builds the current-user-scoped pipe name (help-remote.txt
// SESSION BRIDGE :118-121). Exported so cmd/gotto-hando's local forwarder
// (dispatch_windows.go's forwardToBridge) can build the same name to dial.
func PipeName(username string) string {
	return `\\.\pipe\gotto-hando-` + username
}

// CurrentUsername resolves this process's username, stripping a
// `DOMAIN\` prefix os/user.Current() may include - the pipe name and its
// ACL are per-user, not per-domain-account-string. Exported for the same
// reason as PipeName: both the bridge listener and the local forwarder need
// the identical value.
func CurrentUsername() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	name := u.Username
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	return name, nil
}

// currentUserSDDL builds a SDDL string granting GENERIC_ALL to this
// process's own user SID and nothing else - "ACL: current user"
// (help-remote.txt SESSION BRIDGE :118-121). D:P marks the DACL protected
// (no inherited ACEs loosen it).
func currentUserSDDL() (string, error) {
	tok := windows.GetCurrentProcessToken()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("D:P(A;;GA;;;%s)", tu.User.Sid.String()), nil
}

// PipeListener is the bridge's named-pipe server endpoint: one pipe
// instance (maxInstances=1, per help.txt --bridge "if another bridge of
// this user is already running"), accepted and reused across connections
// (Accept/Close below). Handle ownership is coordinated between Accept,
// Close, and the active pipeConn so shutting down the listener while a
// Session.Handle is in flight lets Handle finish releaseAll and flush its
// terminal E_CANCELED/done frames before the handle is closed.
type PipeListener struct {
	handle windows.Handle

	mu           sync.Mutex
	closed       bool
	handleClosed bool
	inAccept     bool
	acceptOv     *windows.Overlapped
	inConn       bool
}

func (l *PipeListener) closeHandleLocked() error {
	if l.handleClosed {
		return nil
	}
	l.handleClosed = true
	return windows.CloseHandle(l.handle)
}

// ListenBridge creates the current-user-ACL'd named pipe
// `\\.\pipe\gotto-hando-<username>`. A second instance for the same user
// fails with ErrBridgeAlreadyRunning.
func ListenBridge() (*PipeListener, error) {
	username, err := CurrentUsername()
	if err != nil {
		return nil, fmt.Errorf("bridge: resolve username: %w", err)
	}
	return listenBridgeAt(PipeName(username))
}

// listenBridgeAt creates a current-user-ACL'd bridge pipe at name. Production
// uses the stable per-user PipeName; Windows-native tests use a unique private
// name so they never touch the resident desktop bridge.
func listenBridgeAt(name string) (*PipeListener, error) {
	sddl, err := currentUserSDDL()
	if err != nil {
		return nil, fmt.Errorf("bridge: build ACL: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("bridge: parse ACL: %w", err)
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("bridge: pipe name: %w", err)
	}

	h, err := windows.CreateNamedPipe(
		namePtr,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		1, // maxInstances: one run at a time, one bridge per user.
		pipeBufSize, pipeBufSize,
		0, // default timeout (50ms)
		sa,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, ErrBridgeAlreadyRunning
		}
		return nil, fmt.Errorf("bridge: CreateNamedPipe: %w", err)
	}
	return &PipeListener{handle: h}, nil
}

// Accept blocks until a client connects (or Close unblocks it), then
// returns the pipe as an io.ReadWriteCloser. The same handle backs every
// Accept() call in sequence (a named pipe with maxInstances=1 is a single
// instance reused via DisconnectNamedPipe + ConnectNamedPipe again, the
// normal idiom - not recreated per connection).
func (l *PipeListener) Accept() (io.ReadWriteCloser, error) {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("bridge: CreateEvent: %w", err)
	}
	defer windows.CloseHandle(ev)

	ov := &windows.Overlapped{HEvent: ev}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrListenerClosed
	}
	err = windows.ConnectNamedPipe(l.handle, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		l.inAccept = true
		l.acceptOv = ov
		handle := l.handle
		l.mu.Unlock()

		var transferred uint32
		err = windows.GetOverlappedResult(handle, ov, &transferred, true)

		l.mu.Lock()
		l.inAccept = false
		l.acceptOv = nil
		if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			if l.closed {
				_ = l.closeHandleLocked()
				l.mu.Unlock()
				return nil, ErrListenerClosed
			}
			l.mu.Unlock()
			return nil, fmt.Errorf("bridge: ConnectNamedPipe: %w", err)
		}
		l.inConn = true
		l.mu.Unlock()
		return &pipeConn{handle: handle, listener: l}, nil
	}
	if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		closed := l.closed
		l.mu.Unlock()
		if closed {
			return nil, ErrListenerClosed
		}
		return nil, fmt.Errorf("bridge: ConnectNamedPipe: %w", err)
	}
	l.inConn = true
	handle := l.handle
	l.mu.Unlock()
	return &pipeConn{handle: handle, listener: l}, nil
}

// Close marks the listener closed. When idle in Accept it cancels only the
// pending ConnectNamedPipe overlapped I/O so Accept unwinds cleanly and closes
// the handle. When an active pipeConn is currently serving Session.Handle, it
// leaves the handle open so Handle can finish releaseAll and flush its terminal
// frames; pipeConn.Close then closes the handle after DisconnectNamedPipe.
func (l *PipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.inAccept {
		if l.acceptOv != nil {
			_ = windows.CancelIoEx(l.handle, l.acceptOv)
		}
		return nil
	}
	if l.inConn {
		return nil
	}
	return l.closeHandleLocked()
}

// pipeConn wraps a server-side overlapped named-pipe instance so concurrent
// Read (Session.Handle's cancel watcher) and Write (result/done streaming)
// never serialize or deadlock. Close flushes buffered output before
// DisconnectNamedPipe so the terminal done frame reaches the client, then
// releases inConn ownership back to PipeListener (closing the handle if the
// listener was closed while this connection was active).
type pipeConn struct {
	handle   windows.Handle
	listener *PipeListener

	readMu       sync.Mutex
	readCanceled bool
	activeReadOv *windows.Overlapped

	closeOnce sync.Once
	closeErr  error
}

func (c *pipeConn) Read(p []byte) (int, error) {
	return pipeReadOverlapped(c.handle, p,
		func(ov *windows.Overlapped, n *uint32) (bool, error) {
			c.readMu.Lock()
			defer c.readMu.Unlock()
			if c.readCanceled {
				return false, errPipeReadCanceled
			}
			err := windows.ReadFile(c.handle, p, n, ov)
			pending := errors.Is(err, windows.ERROR_IO_PENDING)
			if pending {
				c.activeReadOv = ov
			}
			return pending, err
		},
		func(ov *windows.Overlapped) {
			c.readMu.Lock()
			if c.activeReadOv == ov {
				c.activeReadOv = nil
			}
			c.readMu.Unlock()
		},
	)
}

// CancelRead unblocks any in-flight Read (and makes subsequent Reads fail
// immediately) via per-OVERLAPPED CancelIoEx without affecting concurrent or
// subsequent Write/FlushFileBuffers calls on the same pipe handle.
func (c *pipeConn) CancelRead() {
	c.readMu.Lock()
	c.readCanceled = true
	if c.activeReadOv != nil {
		_ = windows.CancelIoEx(c.handle, c.activeReadOv)
	}
	c.readMu.Unlock()
}

func (c *pipeConn) Write(p []byte) (int, error) {
	return pipeWriteOverlapped(c.handle, p,
		func(chunk []byte, ov *windows.Overlapped, n *uint32) (bool, error) {
			err := windows.WriteFile(c.handle, chunk, n, ov)
			return errors.Is(err, windows.ERROR_IO_PENDING), err
		},
		nil,
	)
}

func (c *pipeConn) Close() error {
	c.closeOnce.Do(func() {
		c.CancelRead()
		flushErr := windows.FlushFileBuffers(c.handle)
		disconnectErr := windows.DisconnectNamedPipe(c.handle)
		if c.listener != nil {
			c.listener.mu.Lock()
			c.listener.inConn = false
			if c.listener.closed {
				_ = c.listener.closeHandleLocked()
			}
			c.listener.mu.Unlock()
		}
		if flushErr != nil {
			c.closeErr = flushErr
		} else {
			c.closeErr = disconnectErr
		}
	})
	return c.closeErr
}

// clientPipeConn wraps a client-side overlapped dial (DialBridge). Concurrent
// Read (response scanner) and Write (request/cancel frame) run independently on
// the overlapped handle; SetWriteDeadline supports non-destructive write
// timeouts/cancellations via per-OVERLAPPED CancelIoEx without closing the
// pipe; Close cancels pending I/O, waits for active overlapped calls to unwind,
// and then closes the handle.
type clientPipeConn struct {
	handle windows.Handle

	mu                    sync.Mutex
	closed                bool
	inflight              sync.WaitGroup
	writeDeadlineExceeded bool
	activeWriteOv         *windows.Overlapped
	writeTimer            *time.Timer
	closeOnce             sync.Once
	closeErr              error
}

// SetWriteDeadline sets the deadline for future and currently pending Write
// calls without closing the pipe. A zero time clears the deadline; a past or
// expiring deadline cancels only the active overlapped write (via per-OVERLAPPED
// CancelIoEx) so Read and subsequent Writes after clearing remain usable.
func (c *clientPipeConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	if c.closed {
		return io.ErrClosedPipe
	}
	if t.IsZero() {
		c.writeDeadlineExceeded = false
		return nil
	}
	now := time.Now()
	if !t.After(now) {
		c.writeDeadlineExceeded = true
		if c.activeWriteOv != nil {
			_ = windows.CancelIoEx(c.handle, c.activeWriteOv)
		}
		return nil
	}
	c.writeDeadlineExceeded = false
	var timer *time.Timer
	timer = time.AfterFunc(t.Sub(now), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed || c.writeTimer != timer {
			return
		}
		c.writeTimer = nil
		c.writeDeadlineExceeded = true
		if c.activeWriteOv != nil {
			_ = windows.CancelIoEx(c.handle, c.activeWriteOv)
		}
	})
	c.writeTimer = timer
	return nil
}

func (c *clientPipeConn) Read(p []byte) (int, error) {
	return pipeReadOverlapped(c.handle, p,
		func(ov *windows.Overlapped, n *uint32) (bool, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.closed {
				return false, io.ErrClosedPipe
			}
			err := windows.ReadFile(c.handle, p, n, ov)
			pending := errors.Is(err, windows.ERROR_IO_PENDING)
			if pending {
				c.inflight.Add(1)
			}
			return pending, err
		},
		func(_ *windows.Overlapped) {
			c.inflight.Done()
		},
	)
}

func (c *clientPipeConn) Write(p []byte) (int, error) {
	return pipeWriteOverlapped(c.handle, p,
		func(chunk []byte, ov *windows.Overlapped, n *uint32) (bool, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.closed {
				return false, io.ErrClosedPipe
			}
			if c.writeDeadlineExceeded {
				return false, os.ErrDeadlineExceeded
			}
			err := windows.WriteFile(c.handle, chunk, n, ov)
			pending := errors.Is(err, windows.ERROR_IO_PENDING)
			if pending {
				c.inflight.Add(1)
				c.activeWriteOv = ov
			}
			return pending, err
		},
		func(ov *windows.Overlapped, err error) error {
			c.mu.Lock()
			if c.activeWriteOv == ov {
				c.activeWriteOv = nil
			}
			deadlineHit := c.writeDeadlineExceeded
			c.mu.Unlock()
			c.inflight.Done()
			if errors.Is(err, windows.ERROR_OPERATION_ABORTED) && deadlineHit {
				return os.ErrDeadlineExceeded
			}
			return err
		},
	)
}

func (c *clientPipeConn) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		if c.writeTimer != nil {
			c.writeTimer.Stop()
			c.writeTimer = nil
		}
		_ = windows.CancelIoEx(c.handle, nil)
		c.mu.Unlock()
		c.inflight.Wait()
		c.closeErr = windows.CloseHandle(c.handle)
	})
	return c.closeErr
}

// pipeReadOverlapped executes one overlapped ReadFile initiated by start. When
// start reports pending == true, it waits via GetOverlappedResult and then
// invokes onPendingDone (if non-nil). Both ERROR_BROKEN_PIPE (peer closed its
// handle) and ERROR_PIPE_NOT_CONNECTED (server called DisconnectNamedPipe to
// reuse or tear down the pipe instance) indicate peer EOF on a connected named
// pipe.
func pipeReadOverlapped(
	h windows.Handle,
	p []byte,
	start func(ov *windows.Overlapped, n *uint32) (pending bool, err error),
	onPendingDone func(ov *windows.Overlapped),
) (int, error) {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	ov := &windows.Overlapped{HEvent: ev}
	var n uint32
	pending, err := start(ov, &n)
	if pending {
		err = windows.GetOverlappedResult(h, ov, &n, true)
		if onPendingDone != nil {
			onPendingDone(ov)
		}
	} else if err == nil && n == 0 && len(p) > 0 {
		_ = windows.GetOverlappedResult(h, ov, &n, false)
	}

	if err != nil {
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
			return int(n), io.EOF
		}
		return int(n), err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

// pipeWriteOverlapped writes all of p via overlapped WriteFile chunks initiated
// by start. When start reports pending == true, it waits via
// GetOverlappedResult and then invokes onPendingDone (if non-nil), which may
// translate the completion error (e.g., ERROR_OPERATION_ABORTED -> os.ErrDeadlineExceeded).
func pipeWriteOverlapped(
	h windows.Handle,
	p []byte,
	start func(chunk []byte, ov *windows.Overlapped, n *uint32) (pending bool, err error),
	onPendingDone func(ov *windows.Overlapped, err error) error,
) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)

	total := 0
	for total < len(p) {
		_ = windows.ResetEvent(ev)
		ov := &windows.Overlapped{HEvent: ev}
		var n uint32
		pending, err := start(p[total:], ov, &n)
		if pending {
			err = windows.GetOverlappedResult(h, ov, &n, true)
			if onPendingDone != nil {
				err = onPendingDone(ov, err)
			}
		} else if err == nil && n == 0 {
			_ = windows.GetOverlappedResult(h, ov, &n, false)
		}
		total += int(n)
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

// nmpwaitWaitForever is WaitNamedPipe's nTimeOut sentinel for an indefinite
// wait (winbase.h NMPWAIT_WAIT_FOREVER). A bridge run is bounded, so
// blocking until an instance frees up (rather than a bounded retry budget)
// matches help-remote.txt SESSION BRIDGE's "a second caller waits until the
// first run has finished".
const nmpwaitWaitForever = 0xFFFFFFFF

// DialBridge connects to the named pipe (PipeName's return value) as a
// client - the default implementation behind cmd/gotto-hando's local
// forwarder's dialBridge seam (dispatch_windows.go's forwardToBridge).
//
// The pipe is a single instance (ListenBridge's maxInstances=1): while the
// bridge is mid-Handle for another caller, CreateFile fails
// ERROR_PIPE_BUSY - that means the bridge IS running, just occupied, so it
// is not surfaced as an error here. Instead this blocks on WaitNamedPipe
// until an instance frees up and retries CreateFile (a racing third caller
// can re-BUSY it, hence the loop), giving the "one run at a time: a second
// caller waits" contract (help-remote.txt SESSION BRIDGE) instead of the
// wrong "bridge not running" hint. Any other CreateFile error (no pipe at
// all - ERROR_FILE_NOT_FOUND and friends) is a genuine "no bridge running"
// and is returned immediately: the caller maps that to abort E_SESSION
// with the "start `gotto-hando --bridge` ..." hint (help-windows.txt
// :72-73).
func DialBridge(name string) (io.ReadWriteCloser, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	for {
		h, err := windows.CreateFile(
			namePtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,   // no sharing: this is a duplex byte-mode pipe, one client
			nil, // default security, not inherited
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED,
			0,
		)
		if err == nil {
			return &clientPipeConn{handle: h}, nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, err
		}
		if err := waitNamedPipe(namePtr); err != nil {
			return nil, fmt.Errorf("bridge: WaitNamedPipe: %w", err)
		}
	}
}

// waitNamedPipe blocks until an instance of the pipe named by namePtr is
// available to connect to, or returns an error (e.g. the pipe was removed
// while waiting). procWaitNamedPipeW.Call follows the standard BOOL-Win32
// convention: a zero return means failure, and the accompanying error
// (from GetLastError) is meaningful only in that case.
func waitNamedPipe(namePtr *uint16) error {
	r1, _, e1 := procWaitNamedPipeW.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(nmpwaitWaitForever))
	if r1 == 0 {
		return e1
	}
	return nil
}
