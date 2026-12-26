package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/update"
)

// runUpdate implements --update. stdout gets exactly one status line on
// success (help.txt OPTIONS) and nothing on failure.
func runUpdate(cfg update.Config, stdout, stderr io.Writer) int {
	result, err := update.Run(cfg, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "update failed: %v\n", err)
		if errors.Is(err, update.ErrUnsupported) {
			return output.ExitValidation
		}
		return output.ExitRuntimeFailure
	}

	if result.Path == "" {
		fmt.Fprintf(stdout, "up-to-date %s\n", result.Version)
		return output.ExitOK
	}
	fmt.Fprintf(stdout, "updated %s -> %s (%s)\n", cfg.CurrentVersion, result.Version, result.Path)
	fmt.Fprintln(stderr, "note: a running --bridge keeps using the old version; restart it manually")
	if cfg.GOOS == "darwin" {
		fmt.Fprintln(stderr, "note: with ad-hoc signing, macOS TCC permissions may need re-verification (--help-macos)")
	}
	return output.ExitOK
}
