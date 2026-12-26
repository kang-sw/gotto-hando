package update

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Staged files and backups are siblings of the executable with this prefix.
const (
	updatePrefix = ".gotto-hando-update-"
	backupSuffix = ".old"
)

const stopGuidance = "stop any running gotto-hando, including --bridge"

// windowsSwap replaces an executable that may be running. Windows refuses to
// overwrite or delete a running image but lets it be renamed. File operations
// are injected so that every branch can be tested on any platform.
type windowsSwap struct {
	rename  func(oldPath, newPath string) error
	remove  func(path string) error
	readDir func(dir string) ([]os.DirEntry, error)
	unique  func() string // file name part for a backup
	stderr  io.Writer     // notes about files left behind
}

func newWindowsSwap(stderr io.Writer) windowsSwap {
	return windowsSwap{
		rename:  os.Rename,
		remove:  os.Remove,
		readDir: os.ReadDir,
		unique:  rand.Text,
		stderr:  stderr,
	}
}

// replace moves stage to target, both in the same directory. On error the
// caller still owns stage, and the original is at target unless the error says
// where else it is.
func (s windowsSwap) replace(stage, target string) error {
	// Sweeping before the backup exists keeps the sweep from removing it.
	backup := s.sweep(target)
	if err := s.rename(target, backup); err != nil {
		return unchangedError(target, err)
	}
	if err := s.rename(stage, target); err != nil {
		if rollbackErr := s.rename(backup, target); rollbackErr != nil {
			return fmt.Errorf("replace %s: %w; rollback failed: %w; the original is no longer at that path but is preserved at %s: %s, then rename it back to %s",
				target, err, rollbackErr, backup, stopGuidance, target)
		}
		return unchangedError(target, err)
	}
	// Expected to fail while the replaced image is still running.
	s.discard(backup)
	return nil
}

func unchangedError(target string, err error) error {
	return fmt.Errorf("replace %s: %w; the original was left unchanged: %s, then retry", target, err, stopGuidance)
}

// sweep removes backups left by earlier updates, as far as they are no longer
// in use, and returns an unused backup path for target.
func (s windowsSwap) sweep(target string) (backup string) {
	// Listing the directory, unlike filepath.Glob, takes its name literally.
	dir := filepath.Dir(target)
	entries, err := s.readDir(dir)
	if err != nil {
		fmt.Fprintf(s.stderr, "note: could not check %s for old update backups: %v\n", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, updatePrefix) && strings.HasSuffix(name, backupSuffix) &&
			entry.Type().IsRegular() && !strings.EqualFold(name, filepath.Base(target)) {
			s.discard(filepath.Join(dir, name))
		}
	}

	// os.Rename would silently replace an existing backup.
	for {
		name := updatePrefix + s.unique() + backupSuffix
		if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.EqualFold(e.Name(), name) }) {
			return filepath.Join(dir, name)
		}
	}
}

func (s windowsSwap) discard(backup string) {
	if err := s.remove(backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(s.stderr, "note: could not remove old executable %s: %v; a later update will try again\n", backup, err)
	}
}
