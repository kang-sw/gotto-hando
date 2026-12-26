package update

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Run replaces the configured executable with the latest release when that is
// newer than c.CurrentVersion. Without a newer release it changes nothing and
// returns the current version with an empty Path. stderr receives only notes
// about files that could not be cleaned up; the caller reports the outcome.
func Run(c Config, stderr io.Writer) (Result, error) {
	version, asset, err := c.newerRelease()
	if err != nil {
		return Result{}, err
	}
	if version == "" {
		return Result{Version: c.CurrentVersion}, nil
	}

	executable, err := c.Executable()
	if err != nil {
		return Result{}, fmt.Errorf("locate the running executable: %w", err)
	}
	target, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return Result{}, fmt.Errorf("resolve the running executable: %w", err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return Result{}, fmt.Errorf("inspect the running executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return Result{}, fmt.Errorf("update target %s is not a regular file", target)
	}
	// On Windows, Lstat leaves the file ID to be loaded by path at the first
	// SameFile call. Comparing info with itself loads it now; loading it after
	// the download would identify whatever is at target by then.
	if !os.SameFile(info, info) {
		return Result{}, fmt.Errorf("inspect the running executable: cannot identify %s", target)
	}

	stage, err := c.stageRelease(version, asset, filepath.Dir(target), stderr)
	if err != nil {
		return Result{}, err
	}
	// The download takes long enough for the target to be removed or replaced.
	// This does not serialize with other processes: a change between the check
	// and the rename goes unnoticed.
	if err = checkUnchanged(target, info); err == nil {
		if c.GOOS == "windows" {
			err = newWindowsSwap(stderr).replace(stage, target)
		} else if err = os.Rename(stage, target); err != nil {
			err = fmt.Errorf("replace %s: %w; the original was left unchanged", target, err)
		}
	}
	if err != nil {
		discardStage(stage, stderr)
		return Result{}, err
	}
	return Result{Version: version, Path: target}, nil
}

// checkUnchanged reports an error unless target is still the regular file that
// original describes. It does not open target for reading, so a holder that
// denies sharing is left for the replacement to report.
func checkUnchanged(target string, original fs.FileInfo) error {
	const advice = "nothing was replaced, check the file and run --update again"
	current, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("inspect update target %s after the download: %w; %s", target, err, advice)
	}
	if !current.Mode().IsRegular() || !os.SameFile(original, current) {
		return fmt.Errorf("update target %s changed during the download; %s", target, advice)
	}
	return nil
}

// stageRelease downloads asset to a new file in dir and returns its path once
// the bytes on disk match SHA256SUMS. It leaves no file behind on error.
func (c Config) stageRelease(version, asset, dir string, stderr io.Writer) (path string, err error) {
	stage, err := os.CreateTemp(dir, updatePrefix+"*.new")
	if err != nil {
		return "", fmt.Errorf("stage update: %w", err)
	}
	defer func() {
		if err != nil {
			stage.Close() // Windows cannot remove an open file
			discardStage(stage.Name(), stderr)
		}
	}()

	want, err := c.download(version, asset, stage)
	if err != nil {
		return "", err
	}
	if err := stage.Sync(); err != nil {
		return "", fmt.Errorf("stage update: %w", err)
	}
	if err := verifyStage(stage, asset, want); err != nil {
		return "", err
	}
	if c.GOOS != "windows" {
		if err := stage.Chmod(0o755); err != nil {
			return "", fmt.Errorf("stage update: %w", err)
		}
	}
	if err := stage.Close(); err != nil {
		return "", fmt.Errorf("stage update: %w", err)
	}
	return stage.Name(), nil
}

// verifyStage rereads the staged file, so that a bad write is caught as well as
// a bad transfer.
func verifyStage(stage io.ReadSeeker, asset string, want [sha256.Size]byte) error {
	if _, err := stage.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("verify staged %s: %w", asset, err)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, stage)
	if err != nil {
		return fmt.Errorf("verify staged %s: %w", asset, err)
	}
	if n == 0 {
		return fmt.Errorf("downloaded %s is empty", asset)
	}
	if got := hash.Sum(nil); [sha256.Size]byte(got) != want {
		return fmt.Errorf("checksum mismatch for %s: got %x, %s lists %x", asset, got, checksumFile, want)
	}
	return nil
}

func discardStage(path string, stderr io.Writer) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "note: could not remove staged update %s: %v\n", path, err)
	}
}
