// Package update checks GitHub Releases and replaces the local executable.
package update

import (
	"errors"
	"net/http"
	"os"
	"runtime"
)

// ErrUnsupported indicates that there is no release asset for this platform.
var ErrUnsupported = errors.New("unsupported update platform")

// Config keeps the release source, host and executable lookup injectable in
// process. Only the API request may use Token.
type Config struct {
	CurrentVersion  string
	GOOS, GOARCH    string
	APIBaseURL      string // prefix before /repos/kang-sw/gotto-hando/releases/latest
	DownloadBaseURL string // prefix before /kang-sw/gotto-hando/releases/download
	Client          *http.Client
	Token           string
	Executable      func() (string, error)
}

// DefaultConfig selects the public release sources and this process's image.
func DefaultConfig(current string) Config {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	return Config{
		CurrentVersion:  current,
		GOOS:            runtime.GOOS,
		GOARCH:          runtime.GOARCH,
		APIBaseURL:      "https://api.github.com",
		DownloadBaseURL: "https://github.com",
		Client:          http.DefaultClient,
		Token:           token,
		Executable:      os.Executable,
	}
}

// Result reports the version now installed and, only after replacement,
// the resolved path of the updated executable.
type Result struct {
	Version string
	Path    string
}
