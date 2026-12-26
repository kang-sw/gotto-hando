package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kang-sw/gotto-hando/assets"
	"github.com/kang-sw/gotto-hando/internal/update"
)

// Not executable images: no test runs them.
const (
	updateOldImage = "original executable"
	updateNewImage = "updated executable"
)

const (
	updateLatestPath   = "/repos/kang-sw/gotto-hando/releases/latest"
	updateDownloadPath = "/kang-sw/gotto-hando/releases/download/v1.0.0/"
)

const updateMisuse = "usage error: --update must be used alone, without a destination, lines or other options\n"

// updateFixture is a trusted TLS server offering release v1.0.0 for every
// published platform, and a file standing in for the running executable.
type updateFixture struct {
	config   update.Config
	target   string
	requests atomic.Int32
	// override replaces the response for a request path.
	override map[string]http.HandlerFunc
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	// The status line has the resolved path, and the temporary directory may
	// be a link.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &updateFixture{target: filepath.Join(dir, "gotto-hando"), override: map[string]http.HandlerFunc{}}
	if err := os.WriteFile(f.target, []byte(updateOldImage), 0o755); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if handler := f.override[r.URL.Path]; handler != nil {
			handler(w, r)
			return
		}
		switch r.URL.Path {
		case updateLatestPath:
			io.WriteString(w, `{"tag_name":"v1.0.0"}`)
		case updateDownloadPath + "SHA256SUMS":
			for _, asset := range []string{"gotto-hando-darwin-arm64", "gotto-hando-windows-amd64.exe"} {
				fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte(updateNewImage)), asset)
			}
		case updateDownloadPath + "gotto-hando-darwin-arm64", updateDownloadPath + "gotto-hando-windows-amd64.exe":
			io.WriteString(w, updateNewImage)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	f.config = update.Config{
		CurrentVersion:  "0.2.1",
		APIBaseURL:      server.URL,
		DownloadBaseURL: server.URL,
		Client:          server.Client(),
		Executable:      func() (string, error) { return f.target, nil },
	}
	f.setPlatform("darwin")
	if runtime.GOOS == "windows" {
		f.setPlatform("windows") // the Unix replacement may not work there
	}
	return f
}

func (f *updateFixture) setPlatform(goos string) {
	f.config.GOOS, f.config.GOARCH = goos, "arm64"
	if goos == "windows" {
		f.config.GOARCH = "amd64"
	}
}

func (f *updateFixture) run() (stdout, stderr string, code int) {
	var outBuf, errBuf bytes.Buffer
	code = runWithUpdate([]string{"--update"}, strings.NewReader(""), &outBuf, &errBuf,
		func() update.Config { return f.config })
	return outBuf.String(), errBuf.String(), code
}

// wantImage requires the executable's directory to hold only the executable,
// with these contents.
func (f *updateFixture) wantImage(t *testing.T, want string) {
	t.Helper()
	if got, err := os.ReadFile(f.target); err != nil || string(got) != want {
		t.Errorf("executable = %q, %v; want %q", got, err, want)
	}
	entries, err := os.ReadDir(filepath.Dir(f.target))
	if err != nil || len(entries) != 1 {
		t.Errorf("directory = %v, %v; want only the executable", entries, err)
	}
}

// wantFailure requires exit code, an empty stdout, a diagnostic containing
// part, no success reminder and an untouched executable.
func (f *updateFixture) wantFailure(t *testing.T, wantCode int, part string) {
	t.Helper()
	stdout, stderr, code := f.run()
	if code != wantCode {
		t.Errorf("exit = %d, want %d", code, wantCode)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.HasPrefix(stderr, "update failed: ") || !strings.Contains(stderr, part) || strings.Contains(stderr, "note:") {
		t.Errorf("stderr = %q, want only an update failure containing %q", stderr, part)
	}
	f.wantImage(t, updateOldImage)
}

func TestUpdateInstallsNewerRelease(t *testing.T) {
	const bridgeNote = "note: a running --bridge keeps using the old version; restart it manually\n"
	const tccNote = "note: with ad-hoc signing, macOS TCC permissions may need re-verification (--help-macos)\n"
	for goos, wantStderr := range map[string]string{"darwin": bridgeNote + tccNote, "windows": bridgeNote} {
		t.Run(goos, func(t *testing.T) {
			if goos == "darwin" && runtime.GOOS == "windows" {
				t.Skip("needs Unix replacement semantics")
			}
			f := newUpdateFixture(t)
			f.setPlatform(goos)
			stdout, stderr, code := f.run()
			if code != 0 {
				t.Errorf("exit = %d, want 0", code)
			}
			if want := "updated 0.2.1 -> 1.0.0 (" + f.target + ")\n"; stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			if stderr != wantStderr {
				t.Errorf("stderr = %q, want %q", stderr, wantStderr)
			}
			f.wantImage(t, updateNewImage)
		})
	}
}

func TestUpdateAlreadyCurrent(t *testing.T) {
	for _, current := range []string{"1.0.0", "1.0.1"} {
		t.Run(current, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.config.CurrentVersion = current
			stdout, stderr, code := f.run()
			if want := "up-to-date " + current + "\n"; code != 0 || stdout != want || stderr != "" {
				t.Errorf("exit = %d, stdout = %q, stderr = %q; want 0, %q, empty", code, stdout, stderr, want)
			}
			if got := f.requests.Load(); got != 1 {
				t.Errorf("requests = %d, want only the metadata", got)
			}
			f.wantImage(t, updateOldImage)
		})
	}
}

func TestUpdateUnsupportedPlatform(t *testing.T) {
	for _, platform := range [][2]string{{"linux", "amd64"}, {"windows", "arm64"}} {
		name := platform[0] + "/" + platform[1]
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.config.GOOS, f.config.GOARCH = platform[0], platform[1]
			f.wantFailure(t, 2, name)
			if got := f.requests.Load(); got != 0 {
				t.Errorf("requests = %d, want none", got)
			}
		})
	}
}

func TestUpdateInvalidRunningVersion(t *testing.T) {
	for _, current := range []string{"unknown", "0.2.1-dev", ""} {
		t.Run(fmt.Sprintf("%q", current), func(t *testing.T) {
			f := newUpdateFixture(t)
			f.config.CurrentVersion = current
			f.wantFailure(t, 1, fmt.Sprintf("running version %q", current))
			if got := f.requests.Load(); got != 0 {
				t.Errorf("requests = %d, want none", got)
			}
		})
	}
}

func TestUpdateRuntimeFailure(t *testing.T) {
	for _, tc := range []struct {
		name, path, want string
		handler          http.HandlerFunc
	}{
		{"API status", updateLatestPath, "HTTP status 503", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}},
		{"release tag", updateLatestPath, `"nightly"`, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"tag_name":"nightly"}`)
		}},
		{"checksum", updateDownloadPath + "SHA256SUMS", "checksum mismatch", func(w http.ResponseWriter, r *http.Request) {
			for _, asset := range []string{"gotto-hando-darwin-arm64", "gotto-hando-windows-amd64.exe"} {
				fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte("other")), asset)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.override[tc.path] = tc.handler
			f.wantFailure(t, 1, tc.want)
		})
	}
}

func TestUpdateRefusesNonHTTPS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("plain HTTP server received %s", r.URL)
	}))
	t.Cleanup(plain.Close)

	for _, location := range []string{plain.URL, "ftp://127.0.0.1/file"} {
		scheme, _, _ := strings.Cut(location, ":")
		for name, path := range map[string]string{"metadata": updateLatestPath, "download": updateDownloadPath + "SHA256SUMS"} {
			t.Run(scheme+" "+name+" redirect", func(t *testing.T) {
				f := newUpdateFixture(t)
				f.override[path] = func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, location, http.StatusFound)
				}
				f.wantFailure(t, 1, fmt.Sprintf("scheme %q", scheme))
			})
		}
	}
	t.Run("http base URL", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.config.APIBaseURL = plain.URL
		f.wantFailure(t, 1, `scheme "http"`)
	})
}

// noUpdateConfig fails the test if an invocation gets as far as updating.
func noUpdateConfig(t *testing.T) func() update.Config {
	return func() update.Config {
		t.Error("update configuration requested")
		return update.Config{} // unsupported platform, so Run does nothing
	}
}

func TestUpdateRejectsOtherArguments(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no ssh to find, should a check regress

	others := [][]string{
		{"--update"},
		{""},
		{"-"},
		{"local"},
		{"devbox"},
		{"local", "qinfo"},
		{"devbox", "qinfo"},
		{"--not-real"},
	}
	for _, def := range optDefs {
		if strings.HasPrefix(def.long, "--help") {
			continue // TestUpdateHelpPrecedence
		}
		for _, flag := range []string{def.long, def.short} {
			if flag == "" {
				continue
			}
			// For a value option this one has --update in place of the value.
			others = append(others, []string{flag})
			if def.kind == optValue {
				others = append(others, []string{flag, "1"})
			}
		}
	}

	for _, other := range others {
		for _, args := range [][]string{
			slices.Concat([]string{"--update"}, other),
			slices.Concat(other, []string{"--update"}),
		} {
			t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
				// Checked first: run could otherwise start a bridge or a
				// desktop session.
				if _, err := parseArgs(args); err == nil {
					t.Fatal("parseArgs accepted the arguments")
				}
				var stdout, stderr bytes.Buffer
				code := runWithUpdate(args, strings.NewReader(""), &stdout, &stderr, noUpdateConfig(t))
				if code != 2 || stdout.Len() != 0 || stderr.String() != updateMisuse {
					t.Errorf("exit = %d, stdout = %q, stderr = %q; want 2, empty, %q", code, &stdout, &stderr, updateMisuse)
				}
			})
		}
	}
}

func TestUpdateHelpPrecedence(t *testing.T) {
	for flag, want := range map[string]string{
		"--help":         assets.Help,
		"--help-macos":   assets.HelpMacos,
		"--help-windows": assets.HelpWindows,
		"--help-remote":  assets.HelpRemote,
	} {
		for _, args := range [][]string{{"--update", flag}, {flag, "--update"}} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				code := runWithUpdate(args, strings.NewReader(""), &stdout, &stderr, noUpdateConfig(t))
				if code != 0 || stdout.String() != want || stderr.Len() != 0 {
					t.Errorf("exit = %d, stdout matches help = %t, stderr = %q; want 0, true, empty", code, stdout.String() == want, &stderr)
				}
			})
		}
	}
}

func TestUpdateConfigUnusedByOtherCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runWithUpdate([]string{"--version"}, strings.NewReader(""), &stdout, &stderr, noUpdateConfig(t))
	if want := version() + "\n"; code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Errorf("exit = %d, stdout = %q, stderr = %q; want 0, %q, empty", code, &stdout, &stderr, want)
	}
}
