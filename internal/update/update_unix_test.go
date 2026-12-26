//go:build unix

package update

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// willLock prepares for the test to make dir read-only, which its removal
// would otherwise trip over.
func willLock(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

func TestUnixReplacesAtomically(t *testing.T) {
	f := newRunFixture(t, "darwin")
	target := f.path(swapTarget)
	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}
	// The old inode stays reachable the way a running process holds it, and
	// through a second name.
	running, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	link := filepath.Join(t.TempDir(), "hardlink")
	if err := os.Link(target, link); err != nil {
		t.Fatal(err)
	}
	staged := make(chan fs.FileInfo, 1)
	f.asset = func(w http.ResponseWriter, r *http.Request) {
		names, _ := filepath.Glob(f.path(updatePrefix + "*.new"))
		if len(names) != 1 {
			t.Errorf("staged files during the download = %q, want one", names)
			return
		}
		info, err := os.Lstat(names[0])
		if err != nil {
			t.Error(err)
			return
		}
		staged <- info
		io.WriteString(w, updateImage)
	}
	f.wantUpdated(t)

	if got, err := io.ReadAll(running); err != nil || string(got) != originalImage {
		t.Errorf("old handle reads %q, %v; want the original", got, err)
	}
	if got, err := os.ReadFile(link); err != nil || string(got) != originalImage {
		t.Errorf("hard link reads %q, %v; want the original", got, err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, <-staged) {
		t.Error("the target is not the staged file, so it was not renamed into place")
	}
	if info.Mode() != 0o755 {
		t.Errorf("mode = %v, want 0755", info.Mode())
	}
	f.wantFiles(t, map[string]string{swapTarget: updateImage})
	f.wantNotes(t)
}

func TestUnixReplacesThroughSymlinks(t *testing.T) {
	eachPlatform(t, func(t *testing.T, goos string) {
		f := newRunFixture(t, goos)
		links := t.TempDir()
		inner, outer := filepath.Join(links, "inner"), filepath.Join(links, "outer")
		if err := os.Symlink(f.path(swapTarget), inner); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("inner", outer); err != nil {
			t.Fatal(err)
		}
		f.executable = func() (string, error) { return outer, nil }
		f.wantUpdated(t)

		for link, want := range map[string]string{inner: f.path(swapTarget), outer: "inner"} {
			if got, err := os.Readlink(link); err != nil || got != want {
				t.Errorf("link %s = %q, %v; want %q", link, got, err, want)
			}
		}
		if entries, err := os.ReadDir(links); err != nil || len(entries) != 2 {
			t.Errorf("link directory = %v, %v; want only the two links", entries, err)
		}
		f.wantFiles(t, map[string]string{swapTarget: updateImage})
		f.wantNotes(t)
	})
}

func TestUnixReadOnlyDirectory(t *testing.T) {
	eachPlatform(t, func(t *testing.T, goos string) {
		f := newRunFixture(t, goos)
		willLock(t, f.dir)
		if err := os.Chmod(f.dir, 0o555); err != nil {
			t.Fatal(err)
		}
		result, requests, err := f.run(t)
		wantError(t, err, "stage update")
		if !errors.Is(err, fs.ErrPermission) || result != (Result{}) {
			t.Errorf("Run = %+v, %v; want only a permission error", result, err)
		}
		if !slices.Equal(requests, []string{latestPath}) {
			t.Errorf("requests = %q, want no download", requests)
		}
		f.wantFiles(t, map[string]string{swapTarget: originalImage})
		f.wantNotes(t)
	})
}

// A directory that turns read-only after staging refuses the swap and also the
// cleanup, which must then name the file it leaves behind.
func TestUnixDirectoryTurnsReadOnly(t *testing.T) {
	eachPlatform(t, func(t *testing.T, goos string) {
		f := newRunFixture(t, goos)
		willLock(t, f.dir)
		f.asset = func(w http.ResponseWriter, r *http.Request) {
			if err := os.Chmod(f.dir, 0o555); err != nil {
				t.Error(err)
			}
			io.WriteString(w, updateImage)
		}
		result, _, err := f.run(t)
		wantError(t, err, "replace "+f.path(swapTarget), "original was left unchanged")
		if !errors.Is(err, fs.ErrPermission) || result != (Result{}) {
			t.Errorf("Run = %+v, %v; want only a permission error", result, err)
		}
		stages, _ := filepath.Glob(f.path(updatePrefix + "*.new"))
		if len(stages) != 1 {
			t.Fatalf("staged files = %q, want one", stages)
		}
		f.wantFiles(t, map[string]string{swapTarget: originalImage, filepath.Base(stages[0]): updateImage})
		f.wantNotes(t, "could not remove staged update "+stages[0])
	})
}

func TestUnixRenameFailureDiscardsStage(t *testing.T) {
	f := newRunFixture(t, "darwin")
	f.asset = func(w http.ResponseWriter, r *http.Request) {
		// A file cannot be renamed over a directory.
		if err := os.Rename(f.path(swapTarget), f.path("moved")); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(f.path(swapTarget), 0o755); err != nil {
			t.Error(err)
		}
		io.WriteString(w, updateImage)
	}
	result, _, err := f.run(t)
	wantError(t, err, "replace "+f.path(swapTarget))
	if result != (Result{}) {
		t.Errorf("Run = %+v with an error", result)
	}
	f.wantFiles(t, map[string]string{swapTarget: "dir", "moved": originalImage})
	f.wantNotes(t)
}
