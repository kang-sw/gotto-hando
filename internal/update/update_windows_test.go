//go:build windows

package update

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// hold opens path for reading, as another process might, and lets other
// openers do only what share allows. It returns nil after reporting an error,
// so that HTTP handlers can call it too.
func hold(t *testing.T, path string, share uint32) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Error(err)
		return nil
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Errorf("hold %s: %v", path, err)
		return nil
	}
	file := os.NewFile(uintptr(handle), path)
	t.Cleanup(func() { file.Close() })
	return file
}

func wantHeld(t *testing.T, file *os.File, want string) {
	t.Helper()
	if got, err := io.ReadAll(file); err != nil || string(got) != want {
		t.Errorf("held file reads %q, %v; want %q", got, err, want)
	}
}

// Like a running image, a holder that shares deletion permits the rename and
// keeps reading the original.
func TestWindowsReplacesOpenTarget(t *testing.T) {
	f := newRunFixture(t, "windows")
	held := hold(t, f.path(swapTarget), windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE)
	f.wantUpdated(t)
	wantHeld(t, held, originalImage)
	// Without POSIX delete semantics the backup's name lasts until now.
	held.Close()
	f.wantFiles(t, map[string]string{swapTarget: updateImage})
	f.wantNotes(t)
}

func TestWindowsLockedTarget(t *testing.T) {
	f := newRunFixture(t, "windows")
	held := hold(t, f.path(swapTarget), windows.FILE_SHARE_READ)
	result, _, err := f.run(t)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || result != (Result{}) {
		t.Fatalf("Run = %+v, %v; want only a sharing violation", result, err)
	}
	wantError(t, err, f.path(swapTarget), "original was left unchanged", "stop any running gotto-hando, including --bridge, then retry")
	wantHeld(t, held, originalImage)
	f.wantFiles(t, map[string]string{swapTarget: originalImage})
	f.wantNotes(t)

	held.Close()
	f.wantUpdated(t)
	f.wantFiles(t, map[string]string{swapTarget: updateImage})
	f.wantNotes(t)
}

// Locking the staged file lets the original be renamed away and then denies
// the second rename, which requires a real rollback.
func TestWindowsRollsBackLockedStage(t *testing.T) {
	f := newRunFixture(t, "windows")
	f.asset = func(w http.ResponseWriter, r *http.Request) {
		stages, _ := filepath.Glob(f.path(updatePrefix + "*.new"))
		if len(stages) != 1 {
			t.Errorf("staged files during the download = %q, want one", stages)
			return
		}
		// Run still has the file open for writing.
		hold(t, stages[0], windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		io.WriteString(w, updateImage)
	}
	result, _, err := f.run(t)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || result != (Result{}) {
		t.Fatalf("Run = %+v, %v; want only a sharing violation", result, err)
	}
	wantError(t, err, "original was left unchanged")
	stages, _ := filepath.Glob(f.path(updatePrefix + "*.new"))
	if len(stages) != 1 {
		t.Fatalf("staged files = %q, want the locked one", stages)
	}
	f.wantFiles(t, map[string]string{swapTarget: originalImage, filepath.Base(stages[0]): updateImage})
	f.wantNotes(t, "could not remove staged update "+stages[0])
}

func TestWindowsLockedStaleBackup(t *testing.T) {
	f := newRunFixture(t, "windows")
	f.write(t, backupName("held"), "held by an older bridge")
	held := hold(t, f.path(backupName("held")), windows.FILE_SHARE_READ)
	f.wantUpdated(t)
	wantHeld(t, held, "held by an older bridge")
	f.wantFiles(t, map[string]string{swapTarget: updateImage, backupName("held"): "held by an older bridge"})
	f.wantNotes(t, "could not remove old executable "+f.path(backupName("held")))

	// The next update removes the released backup.
	held.Close()
	f.notes.Reset()
	f.wantUpdated(t)
	f.wantFiles(t, map[string]string{swapTarget: updateImage})
	f.wantNotes(t)
}
