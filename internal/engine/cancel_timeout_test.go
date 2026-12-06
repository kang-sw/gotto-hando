package engine_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend"
	"github.com/kang-sw/gotto-hando/internal/backend/dryrun"
	"github.com/kang-sw/gotto-hando/internal/engine"
	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
)

type recordedCtx struct {
	err         error
	hasDeadline bool
	remaining   time.Duration
}

func recordCtx(ctx context.Context) recordedCtx {
	rec := recordedCtx{err: ctx.Err()}
	if dl, ok := ctx.Deadline(); ok {
		rec.hasDeadline = true
		rec.remaining = time.Until(dl)
	}
	return rec
}

// ctxCheckBackend wraps dryrun.Backend to inspect the ctx passed into KeyUp,
// ButtonUp, Exec, Windows, Capture, and Preflight.
type ctxCheckBackend struct {
	*dryrun.Backend
	mu           sync.Mutex
	keyUpCtxs    []recordedCtx
	buttonUpCtxs []recordedCtx
	execFn       func(ctx context.Context, req backend.ExecReq) (backend.ExecResult, error)
	preflightErr error
	preflightFn  func(ctx context.Context, seq *ir.Sequence) error
	onKeyDown    func(key string)
	onCapture    func(ctx context.Context, req backend.CaptureReq) (backend.Image, error)
}

func (b *ctxCheckBackend) Preflight(ctx context.Context, seq *ir.Sequence) error {
	if b.preflightFn != nil {
		return b.preflightFn(ctx, seq)
	}
	if b.preflightErr != nil {
		return b.preflightErr
	}
	return b.Backend.Preflight(ctx, seq)
}

func (b *ctxCheckBackend) KeyDown(ctx context.Context, key string) error {
	err := b.Backend.KeyDown(ctx, key)
	if b.onKeyDown != nil {
		b.onKeyDown(key)
	}
	return err
}

func (b *ctxCheckBackend) KeyUp(ctx context.Context, key string) error {
	b.mu.Lock()
	b.keyUpCtxs = append(b.keyUpCtxs, recordCtx(ctx))
	b.mu.Unlock()
	return b.Backend.KeyUp(ctx, key)
}

func (b *ctxCheckBackend) ButtonUp(ctx context.Context, bt backend.Button) error {
	b.mu.Lock()
	b.buttonUpCtxs = append(b.buttonUpCtxs, recordCtx(ctx))
	b.mu.Unlock()
	return b.Backend.ButtonUp(ctx, bt)
}

func (b *ctxCheckBackend) Exec(ctx context.Context, req backend.ExecReq) (backend.ExecResult, error) {
	if b.execFn != nil {
		return b.execFn(ctx, req)
	}
	return b.Backend.Exec(ctx, req)
}

func (b *ctxCheckBackend) Capture(ctx context.Context, req backend.CaptureReq) (backend.Image, error) {
	if b.onCapture != nil {
		return b.onCapture(ctx, req)
	}
	return b.Backend.Capture(ctx, req)
}

func assertCleanupCtxsLive(t *testing.T, ctxs []recordedCtx, wantAtLeast int, label string) {
	t.Helper()
	if len(ctxs) < wantAtLeast {
		t.Fatalf("%s count = %d, want at least %d", label, len(ctxs), wantAtLeast)
	}
	for i, c := range ctxs {
		if c.err != nil {
			t.Fatalf("%s[%d] received canceled/expired ctx: %v (cleanup must use a fresh context)", label, i, c.err)
		}
		if !c.hasDeadline {
			t.Fatalf("%s[%d] cleanup ctx has no deadline (must be bounded, not context.Background())", label, i)
		}
		if c.remaining <= 0 || c.remaining > 10*time.Second {
			t.Fatalf("%s[%d] cleanup ctx deadline remaining = %s, want in (0, 10s]", label, i, c.remaining)
		}
	}
}

func TestWholeRunTimeoutDuringSleepReleasesHeldKeysWithFreshCtx(t *testing.T) {
	seq := parse(t, "kd[]shift", "sleep[]2s", "k[]a")
	be := &ctxCheckBackend{Backend: &dryrun.Backend{}}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	sum := engine.Run(ctx, be, seq, engine.RunOptions{CapOnError: true})

	// Expect: ok(kd), err(sleep E_TIMEOUT), skip(k), warn(auto-released shift).
	// --cap-on-error must be skipped on timeout.
	if got := statuses(sum); len(got) != 4 || got[0] != "ok" || got[1] != "err" || got[2] != "skip" || got[3] != "warn" {
		t.Fatalf("statuses = %v, want [ok err skip warn]", got)
	}
	if sum.Results[1].ErrCode != output.ETimeout {
		t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ETimeout)
	}
	if sum.OK != 1 || sum.Err != 1 || sum.Skip != 1 || sum.HeldReleased != 1 {
		t.Fatalf("counts ok=%d err=%d skip=%d held=%d, want 1/1/1/1", sum.OK, sum.Err, sum.Skip, sum.HeldReleased)
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
}

func TestWholeRunTimeoutBetweenOps(t *testing.T) {
	seq := parse(t, "kd[]shift", "k[]a", "k[]b")

	// Use a short deadline that expires during OnResult of op 1.
	be := &ctxCheckBackend{Backend: &dryrun.Backend{}}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()

	sum := engine.Run(shortCtx, be, seq, engine.RunOptions{
		KeepGoing: true,
		OnResult: func(r output.Result) {
			if r.Line == 1 {
				time.Sleep(50 * time.Millisecond)
			}
		},
	})

	if got := statuses(sum); len(got) != 4 || got[0] != "ok" || got[1] != "err" || got[2] != "skip" || got[3] != "warn" {
		t.Fatalf("statuses = %v, want [ok err skip warn]", got)
	}
	if sum.Results[1].ErrCode != output.ETimeout {
		t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ETimeout)
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
}

func TestWholeRunTimeoutDuringWinWaitReportsTimeoutNotNoWindow(t *testing.T) {
	seq := parse(t, "kd[]shift", "win[wait=5s]NeverAppears", "k[]a")
	be := &ctxCheckBackend{Backend: &dryrun.Backend{}}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	sum := engine.Run(ctx, be, seq, engine.RunOptions{})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("win[wait=5s] took %s, want prompt timeout abort", elapsed)
	}
	if got := statuses(sum); len(got) != 4 || got[0] != "ok" || got[1] != "err" || got[2] != "skip" || got[3] != "warn" {
		t.Fatalf("statuses = %v, want [ok err skip warn]", got)
	}
	if sum.Results[1].ErrCode != output.ETimeout {
		t.Fatalf("Results[1].ErrCode = %s, want %s (not E_NOWINDOW)", sum.Results[1].ErrCode, output.ETimeout)
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
}

func TestWholeRunTimeoutDuringCapBurst(t *testing.T) {
	seq := parse(t, "kd[]shift", "cap[n=20,ms=200]", "k[]a")
	be := &ctxCheckBackend{Backend: &dryrun.Backend{CaptureResult: synthCapture()}}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	sum := engine.Run(ctx, be, seq, engine.RunOptions{OutDir: t.TempDir()})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cap burst took %s, want prompt timeout abort", elapsed)
	}
	if got := statuses(sum); len(got) != 4 || got[0] != "ok" || got[1] != "err" || got[2] != "skip" || got[3] != "warn" {
		t.Fatalf("statuses = %v, want [ok err skip warn]", got)
	}
	if sum.Results[1].ErrCode != output.ETimeout {
		t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ETimeout)
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
}

func TestWholeRunTimeoutDuringExecStopsEvenWithKeepGoing(t *testing.T) {
	seq := parse(t, "kd[]shift", "exec[timeout=5s,noerr]long", "k[]a")
	be := &ctxCheckBackend{
		Backend: &dryrun.Backend{},
		execFn: func(ctx context.Context, req backend.ExecReq) (backend.ExecResult, error) {
			<-ctx.Done()
			return backend.ExecResult{Stdout: "partial\n"}, ctx.Err()
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	sum := engine.Run(ctx, be, seq, engine.RunOptions{KeepGoing: true})
	if got := statuses(sum); len(got) != 4 || got[0] != "ok" || got[1] != "err" || got[2] != "skip" || got[3] != "warn" {
		t.Fatalf("statuses = %v, want [ok err skip warn]", got)
	}
	if sum.Results[1].ErrCode != output.ETimeout {
		t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ETimeout)
	}
	if len(sum.Results[1].Extra) != 1 || sum.Results[1].Extra[0] != "  1\tpartial" {
		t.Errorf("Extra = %#v, want preserved partial output", sum.Results[1].Extra)
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
}

func TestPerOpExecTimeoutContinuesWithKeepGoing(t *testing.T) {
	seq := parse(t, "exec[timeout=1s]slow", "k[]a")
	be := &ctxCheckBackend{
		Backend: &dryrun.Backend{},
		execFn: func(ctx context.Context, req backend.ExecReq) (backend.ExecResult, error) {
			// Parent ctx is still alive; only per-op timeout expired.
			return backend.ExecResult{TimedOut: true}, nil
		},
	}

	sum := engine.Run(context.Background(), be, seq, engine.RunOptions{KeepGoing: true})
	if got := statuses(sum); len(got) != 2 || got[0] != "err" || got[1] != "ok" {
		t.Fatalf("statuses = %v, want [err ok]", got)
	}
	if sum.Results[0].ErrCode != output.ETimeout {
		t.Fatalf("Results[0].ErrCode = %s, want %s", sum.Results[0].ErrCode, output.ETimeout)
	}
	if sum.OK != 1 || sum.Err != 1 || sum.Skip != 0 || sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("counts ok=%d err=%d skip=%d exit=%d, want 1/1/0/1", sum.OK, sum.Err, sum.Skip, sum.Exit)
	}
}

func TestWholeRunCancelDuringSleepAndHeldButtonUsesFreshCleanupCtx(t *testing.T) {
	seq := parse(t, "kd[]ctrl", "md[]", "sleep[]2s", "k[]a")
	be := &ctxCheckBackend{Backend: &dryrun.Backend{}}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	sum := engine.Run(ctx, be, seq, engine.RunOptions{KeepGoing: true, CapOnError: true})

	// Expect: ok(kd), ok(md), err(sleep E_CANCELED), skip(k), warn(kd), warn(md).
	if got := statuses(sum); len(got) != 6 || got[0] != "ok" || got[1] != "ok" || got[2] != "err" || got[3] != "skip" || got[4] != "warn" || got[5] != "warn" {
		t.Fatalf("statuses = %v, want [ok ok err skip warn warn]", got)
	}
	if sum.Results[2].ErrCode != output.ECanceled {
		t.Fatalf("Results[2].ErrCode = %s, want %s", sum.Results[2].ErrCode, output.ECanceled)
	}
	if sum.HeldReleased != 2 || sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("held=%d exit=%d, want 2/1", sum.HeldReleased, sum.Exit)
	}
	assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
	assertCleanupCtxsLive(t, be.buttonUpCtxs, 1, "ButtonUp")
}

func TestWholeRunCancelOnFinalOpDelayReportsErrorWithoutDoubleEmit(t *testing.T) {
	seq := parse(t, "k[d=2s]a")
	be := &ctxCheckBackend{Backend: &dryrun.Backend{}}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	var streamed []output.Result
	sum := engine.Run(ctx, be, seq, engine.RunOptions{
		OnResult: func(r output.Result) { streamed = append(streamed, r) },
	})
	if len(sum.Results) != 1 || len(streamed) != 1 {
		t.Fatalf("results=%d streamed=%d, want 1 each (no double emit)", len(sum.Results), len(streamed))
	}
	if sum.Results[0].Status != "err" || sum.Results[0].ErrCode != output.ETimeout {
		t.Fatalf("result = %+v, want err/E_TIMEOUT", sum.Results[0])
	}
	if sum.Exit != output.ExitRuntimeFailure {
		t.Fatalf("exit = %d, want 1", sum.Exit)
	}
}

func TestOnStartCalledOnceAfterPreflightIncludingEmptySequence(t *testing.T) {
	t.Run("zero ops", func(t *testing.T) {
		seq := parse(t)
		be := &dryrun.Backend{}
		starts := 0
		sum := engine.Run(context.Background(), be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 1 {
			t.Fatalf("OnStart calls = %d, want 1", starts)
		}
		if sum.Aborted || sum.Exit != output.ExitOK {
			t.Fatalf("sum = %+v, want ok", sum)
		}
	})

	t.Run("preflight abort never calls OnStart", func(t *testing.T) {
		seq := parse(t, "k[]a")
		be := &ctxCheckBackend{
			Backend:      &dryrun.Backend{},
			preflightErr: &backend.PreflightError{Code: output.ESession, Msg: "locked"},
		}
		starts := 0
		sum := engine.Run(context.Background(), be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 0 {
			t.Fatalf("OnStart calls = %d, want 0 on preflight abort", starts)
		}
		if !sum.Aborted || sum.AbortCode != output.ESession {
			t.Fatalf("sum = %+v, want aborted E_SESSION", sum)
		}
	})

	t.Run("preflight ctx cancel maps to E_CANCELED", func(t *testing.T) {
		seq := parse(t, "k[]a")
		be := &ctxCheckBackend{Backend: &dryrun.Backend{}, preflightErr: context.Canceled}
		starts := 0
		sum := engine.Run(context.Background(), be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 0 || !sum.Aborted || sum.AbortCode != output.ECanceled {
			t.Fatalf("starts=%d sum=%+v, want 0 / aborted E_CANCELED", starts, sum)
		}
	})

	t.Run("preflight ctx deadline maps to E_TIMEOUT", func(t *testing.T) {
		seq := parse(t, "k[]a")
		be := &ctxCheckBackend{Backend: &dryrun.Backend{}, preflightErr: context.DeadlineExceeded}
		starts := 0
		sum := engine.Run(context.Background(), be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 0 || !sum.Aborted || sum.AbortCode != output.ETimeout {
			t.Fatalf("starts=%d sum=%+v, want 0 / aborted E_TIMEOUT", starts, sum)
		}
	})

	t.Run("rollbackKeys on partial kd failure uses fresh cleanup ctx", func(t *testing.T) {
		seq := parse(t, "kd[]ctrl+shift")
		ctx, cancel := context.WithCancel(context.Background())
		be := &ctxCheckBackend{
			Backend: &dryrun.Backend{
				FailOn: func(call string) error {
					if call == "KeyDown shift" {
						return errors.New("injected")
					}
					return nil
				},
			},
			onKeyDown: func(key string) {
				if key == "ctrl" {
					cancel()
				}
			},
		}
		sum := engine.Run(ctx, be, seq, engine.RunOptions{})
		if sum.Exit != output.ExitRuntimeFailure {
			t.Fatalf("exit = %d, want 1", sum.Exit)
		}
		assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
	})

	t.Run("preflight returning nil with canceled ctx aborts without OnStart", func(t *testing.T) {
		seq := parse(t, "k[]a")
		ctx, cancel := context.WithCancel(context.Background())
		be := &ctxCheckBackend{
			Backend: &dryrun.Backend{},
			preflightFn: func(ctx context.Context, seq *ir.Sequence) error {
				cancel()
				return nil
			},
		}
		starts := 0
		sum := engine.Run(ctx, be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 0 {
			t.Fatalf("OnStart calls = %d, want 0", starts)
		}
		if !sum.Aborted || sum.AbortCode != output.ECanceled || sum.Exit != output.ExitPreflight {
			t.Fatalf("sum = %+v, want aborted E_CANCELED exit 4", sum)
		}
	})

	t.Run("preflight returning nil with expired deadline aborts without OnStart", func(t *testing.T) {
		seq := parse(t, "k[]a")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		be := &ctxCheckBackend{
			Backend: &dryrun.Backend{},
			preflightFn: func(ctx context.Context, seq *ir.Sequence) error {
				time.Sleep(50 * time.Millisecond)
				return nil
			},
		}
		starts := 0
		sum := engine.Run(ctx, be, seq, engine.RunOptions{
			OnStart: func() { starts++ },
		})
		if starts != 0 {
			t.Fatalf("OnStart calls = %d, want 0", starts)
		}
		if !sum.Aborted || sum.AbortCode != output.ETimeout || sum.Exit != output.ExitPreflight {
			t.Fatalf("sum = %+v, want aborted E_TIMEOUT exit 4", sum)
		}
	})
}

func TestFinalNoDelayOpIgnoringCtxRewritesToCancelOrTimeout(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		seq := parse(t, "kd[]shift", "cap")
		ctx, cancel := context.WithCancel(context.Background())
		captureCalls := 0
		be := &ctxCheckBackend{
			Backend: &dryrun.Backend{},
			onCapture: func(ctx context.Context, req backend.CaptureReq) (backend.Image, error) {
				captureCalls++
				// Backend ignores ctx, triggers cancel mid-op, and returns ok.
				cancel()
				return synthCapture(), nil
			},
		}

		sum := engine.Run(ctx, be, seq, engine.RunOptions{
			CapOnError: true,
			OutDir:     t.TempDir(),
		})
		if got := statuses(sum); len(got) != 3 || got[0] != "ok" || got[1] != "err" || got[2] != "warn" {
			t.Fatalf("statuses = %v, want [ok err warn]", got)
		}
		if sum.Results[1].ErrCode != output.ECanceled {
			t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ECanceled)
		}
		if sum.OK != 1 || sum.Err != 1 || sum.Skip != 0 || sum.HeldReleased != 1 || sum.Exit != output.ExitRuntimeFailure {
			t.Fatalf("counts ok=%d err=%d skip=%d held=%d exit=%d, want 1/1/0/1/1",
				sum.OK, sum.Err, sum.Skip, sum.HeldReleased, sum.Exit)
		}
		if captureCalls != 1 {
			t.Fatalf("captureCalls = %d, want 1 (--cap-on-error must be skipped on cancel)", captureCalls)
		}
		assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
	})

	t.Run("timeout", func(t *testing.T) {
		seq := parse(t, "kd[]shift", "cap")
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		captureCalls := 0
		be := &ctxCheckBackend{
			Backend: &dryrun.Backend{},
			onCapture: func(ctx context.Context, req backend.CaptureReq) (backend.Image, error) {
				captureCalls++
				// Backend ignores ctx, runs past deadline, and returns ok.
				time.Sleep(60 * time.Millisecond)
				return synthCapture(), nil
			},
		}

		sum := engine.Run(ctx, be, seq, engine.RunOptions{
			CapOnError: true,
			OutDir:     t.TempDir(),
		})
		if got := statuses(sum); len(got) != 3 || got[0] != "ok" || got[1] != "err" || got[2] != "warn" {
			t.Fatalf("statuses = %v, want [ok err warn]", got)
		}
		if sum.Results[1].ErrCode != output.ETimeout {
			t.Fatalf("Results[1].ErrCode = %s, want %s", sum.Results[1].ErrCode, output.ETimeout)
		}
		if sum.OK != 1 || sum.Err != 1 || sum.Skip != 0 || sum.HeldReleased != 1 || sum.Exit != output.ExitRuntimeFailure {
			t.Fatalf("counts ok=%d err=%d skip=%d held=%d exit=%d, want 1/1/0/1/1",
				sum.OK, sum.Err, sum.Skip, sum.HeldReleased, sum.Exit)
		}
		if captureCalls != 1 {
			t.Fatalf("captureCalls = %d, want 1 (--cap-on-error must be skipped on timeout)", captureCalls)
		}
		assertCleanupCtxsLive(t, be.keyUpCtxs, 1, "KeyUp")
	})
}
