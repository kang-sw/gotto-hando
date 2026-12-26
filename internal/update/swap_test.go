package update

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	swapTarget = "gotto-hando.exe"
	swapStage  = ".gotto-hando-update-stage.new"
)

func backupName(unique string) string { return ".gotto-hando-update-" + unique + ".old" }

// swapFixture runs windowsSwap on real files. It records each rename and
// remove by base name and fails those listed in faults without running them.
type swapFixture struct {
	windowsSwap
	dir    string
	calls  []string
	faults map[string]error
	notes  bytes.Buffer
}

func newSwapFixture(t *testing.T, faults map[string]error) *swapFixture {
	t.Helper()
	// As a glob pattern this directory name would not match itself.
	f := &swapFixture{dir: filepath.Join(t.TempDir(), "bin[1]"), faults: faults}
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(t, swapTarget, "original")
	f.write(t, swapStage, "update")

	call := func(op string, paths []string, run func() error) error {
		for _, path := range paths {
			if filepath.Dir(path) != f.dir {
				t.Errorf("%s %s is outside %s", op, path, f.dir)
			}
			op += " " + filepath.Base(path)
		}
		f.calls = append(f.calls, op)
		if err := f.faults[op]; err != nil {
			return err
		}
		return run()
	}
	serial := 0
	f.windowsSwap = windowsSwap{
		rename: func(oldPath, newPath string) error {
			return call("rename", []string{oldPath, newPath}, func() error { return os.Rename(oldPath, newPath) })
		},
		remove: func(path string) error {
			return call("remove", []string{path}, func() error { return os.Remove(path) })
		},
		readDir: os.ReadDir,
		unique: func() string {
			serial++
			return "u" + strconv.Itoa(serial)
		},
		stderr: &f.notes,
	}
	return f
}

func (f *swapFixture) path(name string) string { return filepath.Join(f.dir, name) }

func (f *swapFixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(f.path(name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *swapFixture) swap() error { return f.replace(f.path(swapStage), f.path(swapTarget)) }

func (f *swapFixture) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

// wantFiles compares the whole directory; a subdirectory has content "dir".
func (f *swapFixture) wantFiles(t *testing.T, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() {
			got[entry.Name()] = "dir"
			continue
		}
		content, err := os.ReadFile(f.path(entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[entry.Name()] = string(content)
	}
	if !maps.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

// wantNotes requires one line per element of want, containing that element.
func (f *swapFixture) wantNotes(t *testing.T, want ...string) {
	t.Helper()
	lines := slices.Collect(strings.Lines(f.notes.String()))
	if !slices.EqualFunc(lines, want, strings.Contains) {
		t.Errorf("notes = %q, want one line for each of %q", lines, want)
	}
}

func TestSwapReplacesThroughBackup(t *testing.T) {
	f := newSwapFixture(t, nil)
	if err := f.swap(); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t,
		"rename "+swapTarget+" "+backupName("u1"),
		"rename "+swapStage+" "+swapTarget,
		"remove "+backupName("u1"))
	f.wantFiles(t, map[string]string{swapTarget: "update"})
	f.wantNotes(t)
}

func TestSwapNotesLockedBackup(t *testing.T) {
	f := newSwapFixture(t, map[string]error{"remove " + backupName("u1"): errors.New("in use")})
	if err := f.swap(); err != nil {
		t.Fatalf("leftover backup failed the swap: %v", err)
	}
	f.wantFiles(t, map[string]string{swapTarget: "update", backupName("u1"): "original"})
	f.wantNotes(t, f.path(backupName("u1"))+": in use")
}

func TestSwapSweepsStaleBackups(t *testing.T) {
	f := newSwapFixture(t, map[string]error{
		"remove " + backupName("gone"):   &fs.PathError{Op: "remove", Path: "gone", Err: fs.ErrNotExist},
		"remove " + backupName("locked"): errors.New("in use"),
	})
	kept := map[string]string{
		backupName("gone"):              "stale",
		backupName("locked"):            "stale",
		"gotto-hando.old":               "unrelated",
		".gotto-hando-update-other.new": "unrelated",
		".gotto-hando-update-x.old.txt": "unrelated",
	}
	for name, content := range kept {
		f.write(t, name, content)
	}
	f.write(t, backupName("stale"), "stale")
	// os.Remove would delete an empty directory.
	if err := os.Mkdir(f.path(backupName("dir")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := f.swap(); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t,
		"remove "+backupName("gone"),
		"remove "+backupName("locked"),
		"remove "+backupName("stale"),
		"rename "+swapTarget+" "+backupName("u1"),
		"rename "+swapStage+" "+swapTarget,
		"remove "+backupName("u1"))
	kept[swapTarget] = "update"
	kept[backupName("dir")] = "dir"
	f.wantFiles(t, kept)
	f.wantNotes(t, f.path(backupName("locked"))+": in use")
}

func TestSwapDoesNotSweepTarget(t *testing.T) {
	f := newSwapFixture(t, nil)
	// A preserved backup may itself be the running executable.
	target := backupName("run")
	f.write(t, target, "original")
	// Windows names are case-insensitive, so the two spellings may differ.
	if err := f.replace(f.path(swapStage), f.path(backupName("RUN"))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if slices.Contains(f.calls, "remove "+target) {
		t.Errorf("swept the target: calls = %q", f.calls)
	}
}

func TestSwapListingFailure(t *testing.T) {
	f := newSwapFixture(t, nil)
	f.readDir = func(string) ([]os.DirEntry, error) { return nil, errors.New("cannot list") }
	if err := f.swap(); err != nil {
		t.Fatalf("best-effort sweep failed the swap: %v", err)
	}
	f.wantFiles(t, map[string]string{swapTarget: "update"})
	f.wantNotes(t, f.dir+" for old update backups: cannot list")
}

func TestSwapBackupAvoidsExistingNames(t *testing.T) {
	f := newSwapFixture(t, map[string]error{"remove " + backupName("U1"): errors.New("in use")})
	f.write(t, backupName("U1"), "held by an older bridge")
	if err := os.Mkdir(f.path(backupName("u2")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.swap(); err != nil {
		t.Fatal(err)
	}
	if want := "rename " + swapTarget + " " + backupName("u3"); !slices.Contains(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	f.wantFiles(t, map[string]string{
		swapTarget:       "update",
		backupName("U1"): "held by an older bridge",
		backupName("u2"): "dir",
	})
}

func TestSwapDefaultBackupNamesDiffer(t *testing.T) {
	f := newSwapFixture(t, nil)
	var backups []string
	for range 2 {
		f.write(t, swapStage, "update")
		swap := newWindowsSwap(&f.notes)
		swap.remove = func(path string) error {
			backups = append(backups, path)
			return nil // as if removed, so that both backups stay
		}
		if err := swap.replace(f.path(swapStage), f.path(swapTarget)); err != nil {
			t.Fatal(err)
		}
	}
	// The second run sweeps the first backup, then discards its own.
	if len(backups) != 3 || backups[0] != backups[1] || backups[1] == backups[2] {
		t.Errorf("removed %q, want the first backup twice, then another", backups)
	}
}

func TestSwapTargetRenameFailure(t *testing.T) {
	cause := errors.New("sharing violation")
	moveAway := "rename " + swapTarget + " " + backupName("u1")
	f := newSwapFixture(t, map[string]error{moveAway: cause})
	err := f.swap()
	if !errors.Is(err, cause) {
		t.Errorf("error %v does not wrap the cause", err)
	}
	wantError(t, err, f.path(swapTarget), "original was left unchanged", "stop any running gotto-hando, including --bridge, then retry")
	f.wantCalls(t, moveAway)
	f.wantFiles(t, map[string]string{swapTarget: "original", swapStage: "update"})
	f.wantNotes(t)
}

func TestSwapRollsBack(t *testing.T) {
	cause := errors.New("access denied")
	install := "rename " + swapStage + " " + swapTarget
	f := newSwapFixture(t, map[string]error{install: cause})
	err := f.swap()
	if !errors.Is(err, cause) {
		t.Errorf("error %v does not wrap the cause", err)
	}
	wantError(t, err, f.path(swapTarget), "original was left unchanged", "stop any running gotto-hando, including --bridge, then retry")
	f.wantCalls(t,
		"rename "+swapTarget+" "+backupName("u1"),
		install,
		"rename "+backupName("u1")+" "+swapTarget)
	f.wantFiles(t, map[string]string{swapTarget: "original", swapStage: "update"})
	f.wantNotes(t)
}

func recoveryName(unique string) string { return ".gotto-hando-update-" + unique + ".recover" }

// newRollbackFailureFixture fails both the install and the rollback rename.
func newRollbackFailureFixture(t *testing.T, cause, rollbackCause error) *swapFixture {
	t.Helper()
	return newSwapFixture(t, map[string]error{
		"rename " + swapStage + " " + swapTarget:        cause,
		"rename " + backupName("u1") + " " + swapTarget: rollbackCause,
	})
}

func rollbackFailureCalls(recovery string) []string {
	return []string{
		"rename " + swapTarget + " " + backupName("u1"),
		"rename " + swapStage + " " + swapTarget,
		"rename " + backupName("u1") + " " + swapTarget,
		"rename " + backupName("u1") + " " + recovery,
	}
}

func TestSwapRollbackFailure(t *testing.T) {
	cause, rollbackCause := errors.New("access denied"), errors.New("sharing violation")
	f := newRollbackFailureFixture(t, cause, rollbackCause)
	err := f.swap()
	if !errors.Is(err, cause) || !errors.Is(err, rollbackCause) {
		t.Fatalf("error %v does not wrap both causes", err)
	}
	wantError(t, err,
		"preserved at "+f.path(recoveryName("u2")),
		"stop any running gotto-hando, including --bridge",
		"rename it back to "+f.path(swapTarget))
	if strings.Contains(err.Error(), "unchanged") {
		t.Errorf("error %q claims the original is unchanged", err)
	}
	f.wantCalls(t, rollbackFailureCalls(recoveryName("u2"))...)
	f.wantFiles(t, map[string]string{recoveryName("u2"): "original", swapStage: "update"})
	f.wantNotes(t)

	// A later update, after a reinstall, sweeps without touching the original.
	f.faults, f.calls = nil, nil
	f.write(t, swapTarget, "reinstalled")
	if err := f.swap(); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.calls, "remove "+recoveryName("u2")) {
		t.Errorf("swept the recovery file: calls = %q", f.calls)
	}
	f.wantFiles(t, map[string]string{recoveryName("u2"): "original", swapTarget: "update"})
	f.wantNotes(t)
}

func TestSwapRecoveryRenameFailure(t *testing.T) {
	cause, rollbackCause := errors.New("access denied"), errors.New("sharing violation")
	recoveryCause := errors.New("disk error")
	f := newRollbackFailureFixture(t, cause, rollbackCause)
	f.faults["rename "+backupName("u1")+" "+recoveryName("u2")] = recoveryCause
	err := f.swap()
	for _, want := range []error{cause, rollbackCause, recoveryCause} {
		if !errors.Is(err, want) {
			t.Fatalf("error %v does not wrap %v", err, want)
		}
	}
	wantError(t, err,
		"still at "+f.path(backupName("u1")),
		"recover it before running --update again",
		"stop any running gotto-hando, including --bridge",
		"rename it back to "+f.path(swapTarget))
	if msg := err.Error(); strings.Contains(msg, "unchanged") || strings.Contains(msg, recoveryName("u2")) {
		t.Errorf("error %q claims the original is unchanged or was moved", err)
	}
	f.wantCalls(t, rollbackFailureCalls(recoveryName("u2"))...)
	f.wantFiles(t, map[string]string{backupName("u1"): "original", swapStage: "update"})
	f.wantNotes(t)
}

func TestSwapRecoveryAvoidsExistingNames(t *testing.T) {
	f := newRollbackFailureFixture(t, errors.New("access denied"), errors.New("sharing violation"))
	f.write(t, recoveryName("U2"), "earlier original")
	if err := os.Mkdir(f.path(recoveryName("u3")), 0o755); err != nil {
		t.Fatal(err)
	}
	wantError(t, f.swap(), "preserved at "+f.path(recoveryName("u4")))
	f.wantCalls(t, rollbackFailureCalls(recoveryName("u4"))...)
	f.wantFiles(t, map[string]string{
		recoveryName("U2"): "earlier original",
		recoveryName("u3"): "dir",
		recoveryName("u4"): "original",
		swapStage:          "update",
	})
}
