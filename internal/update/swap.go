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

// Staged files, backups and recovery files are siblings of the executable with
// this prefix. Only backups are swept.
const (
	updatePrefix   = ".gotto-hando-update-"
	backupSuffix   = ".old"
	recoverySuffix = ".recover"
)

const stopGuidance = "stop any running gotto-hando, including --bridge"

// windowsSwap replaces an executable that may be running. Windows refuses to
// overwrite or delete a running image but lets it be renamed. File operations
// are injected so that every branch can be tested on any platform.
type windowsSwap struct {
	rename  func(oldPath, newPath string) error
	remove  func(path string) error
	readDir func(dir string) ([]os.DirEntry, error)
	unique  func() string // file name part for a backup or recovery file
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
			return s.preserve(backup, target, fmt.Errorf("replace %s: %w; rollback failed: %w", target, err, rollbackErr))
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

// preserve handles a failed rollback: it moves the original out of the sweep's
// reach and returns failure with directions for restoring it by hand.
func (s windowsSwap) preserve(backup, target string, failure error) error {
	// A listing error is ignored: the name part alone is random enough.
	dir := filepath.Dir(target)
	entries, _ := s.readDir(dir)
	recovery := filepath.Join(dir, s.unusedName(entries, recoverySuffix))
	if err := s.rename(backup, recovery); err != nil {
		return fmt.Errorf("%w; could not rename the backup to a recovery file: %w; the original is no longer at %s but is still at %s, which a later update would remove: recover it before running --update again: %s, then rename it back to %s",
			failure, err, target, backup, stopGuidance, target)
	}
	return fmt.Errorf("%w; the original is no longer at that path but is preserved at %s: %s, then rename it back to %s",
		failure, recovery, stopGuidance, target)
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

	return filepath.Join(dir, s.unusedName(entries, backupSuffix))
}

// unusedName returns a sibling name that none of entries has, ignoring case,
// because os.Rename would silently replace an existing file.
func (s windowsSwap) unusedName(entries []os.DirEntry, suffix string) string {
	for {
		name := updatePrefix + s.unique() + suffix
		if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.EqualFold(e.Name(), name) }) {
			return name
		}
	}
}

func (s windowsSwap) discard(backup string) {
	if err := s.remove(backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(s.stderr, "note: could not remove old executable %s: %v; a later update will try again\n", backup, err)
	}
}
