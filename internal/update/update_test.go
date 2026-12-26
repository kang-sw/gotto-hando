package update

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The fixtures are deliberately not executable images: no test runs them, and
// altered PE files can trigger host application controls.
const (
	originalImage = "original executable"
	updateImage   = "updated executable"
)

const (
	latestPath   = "/repos/kang-sw/gotto-hando/releases/latest"
	downloadPath = "/kang-sw/gotto-hando/releases/download/v1.0.0/"
)

// runFixture is an installed executable and the v1.0.0 release offered to it.
// Tests may change any field before calling run.
type runFixture struct {
	swapFixture // only its directory and note helpers are used

	current         string
	goos, goarch    string
	assetName       string
	executable      func() (string, error)
	manifest, asset http.HandlerFunc
}

func newRunFixture(t *testing.T, goos string) *runFixture {
	t.Helper()
	// Run reports resolved paths, and the temporary directory may be a link.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &runFixture{current: "0.2.1", goos: goos, goarch: "arm64", assetName: testAsset}
	if goos == "windows" {
		f.goarch, f.assetName = "amd64", "gotto-hando-windows-amd64.exe"
	}
	f.dir = filepath.Join(root, "bin")
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(t, swapTarget, originalImage)
	f.executable = func() (string, error) { return f.path(swapTarget), nil }
	f.manifest = f.checksumOf(updateImage)
	f.asset = serve(updateImage)
	return f
}

func serve(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }
}

func (f *runFixture) checksumOf(image string) http.HandlerFunc {
	return serve(fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(image)), f.assetName))
}

// run calls Run against a server of its own and returns the paths requested
// from it. Only the metadata request may carry the token.
func (f *runFixture) run(t *testing.T) (result Result, requests []string, err error) {
	t.Helper()
	var mu sync.Mutex
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()

		wantAuth := ""
		if r.URL.Path == latestPath {
			wantAuth = "Bearer secret"
		}
		if got := r.Header.Get("Authorization"); got != wantAuth {
			t.Errorf("%s Authorization = %q, want %q", r.URL.Path, got, wantAuth)
		}
		switch r.URL.Path {
		case latestPath:
			writeTag(w, "v1.0.0")
		case downloadPath + "SHA256SUMS":
			f.manifest(w, r)
		case downloadPath + f.assetName:
			f.asset(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	config := testConfig(server)
	config.CurrentVersion = f.current
	config.GOOS, config.GOARCH = f.goos, f.goarch
	config.Token = "secret"
	config.Executable = f.executable
	result, err = Run(config, &f.notes)

	mu.Lock()
	defer mu.Unlock()
	return result, slices.Clone(requests), err
}

// wantUpdated runs the update and requires it to succeed.
func (f *runFixture) wantUpdated(t *testing.T) {
	t.Helper()
	result, _, err := f.run(t)
	if want := (Result{Version: "1.0.0", Path: f.path(swapTarget)}); err != nil || result != want {
		t.Fatalf("Run = %+v, %v; want %+v, nil", result, err, want)
	}
}

// eachPlatform runs test for every Config.GOOS whose file operations work on
// this host. The Windows sequence consists of renames, so it works anywhere.
func eachPlatform(t *testing.T, test func(t *testing.T, goos string)) {
	platforms := []string{"darwin", "windows"}
	if runtime.GOOS == "windows" {
		platforms = []string{"windows"}
	}
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) { test(t, goos) })
	}
}

func TestRunReplacesExecutable(t *testing.T) {
	eachPlatform(t, func(t *testing.T, goos string) {
		f := newRunFixture(t, goos)
		f.write(t, backupName("stale"), "stale")
		f.asset = func(w http.ResponseWriter, r *http.Request) {
			if got, err := os.ReadFile(f.path(swapTarget)); string(got) != originalImage {
				t.Errorf("target during the download = %q, %v; want the original", got, err)
			}
			io.WriteString(w, updateImage)
		}

		result, requests, err := f.run(t)
		if want := (Result{Version: "1.0.0", Path: f.path(swapTarget)}); err != nil || result != want {
			t.Fatalf("Run = %+v, %v; want %+v, nil", result, err, want)
		}
		if want := []string{latestPath, downloadPath + "SHA256SUMS", downloadPath + f.assetName}; !slices.Equal(requests, want) {
			t.Errorf("requests = %q, want %q", requests, want)
		}
		want := map[string]string{swapTarget: updateImage}
		if goos != "windows" {
			want[backupName("stale")] = "stale" // only Windows updates make backups
		}
		f.wantFiles(t, want)
		f.wantNotes(t)
	})
}

func TestRunWithoutNewerRelease(t *testing.T) {
	eachPlatform(t, func(t *testing.T, goos string) {
		for _, current := range []string{"1.0.0", "1.0.1"} {
			t.Run(current, func(t *testing.T) {
				f := newRunFixture(t, goos)
				f.current = current
				f.write(t, backupName("stale"), "stale")
				result, requests, err := f.run(t)
				if want := (Result{Version: current}); err != nil || result != want {
					t.Errorf("Run = %+v, %v; want %+v, nil", result, err, want)
				}
				if !slices.Equal(requests, []string{latestPath}) {
					t.Errorf("requests = %q, want only the metadata", requests)
				}
				f.wantFiles(t, map[string]string{swapTarget: originalImage, backupName("stale"): "stale"})
				f.wantNotes(t)
			})
		}
	})
}

func TestRunRejectsDownload(t *testing.T) {
	short := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		io.WriteString(w, updateImage)
	}
	aborted := func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, updateImage)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	eachPlatform(t, func(t *testing.T, goos string) {
		for _, tc := range []struct {
			name, want string
			change     func(f *runFixture)
		}{
			{"checksum mismatch", "checksum mismatch", func(f *runFixture) { f.asset = serve(strings.ToUpper(updateImage)) }},
			{"empty with matching digest", "is empty", func(f *runFixture) {
				f.manifest, f.asset = f.checksumOf(""), serve("")
			}},
			// The received part matches the manifest, so only the transfer
			// error can reject these two.
			{"asset truncated", io.ErrUnexpectedEOF.Error(), func(f *runFixture) { f.asset = short }},
			{"asset interrupted", "EOF", func(f *runFixture) { f.asset = aborted }},
			{"manifest interrupted", "EOF", func(f *runFixture) { f.manifest = aborted }},
			{"asset missing", "HTTP status 404", func(f *runFixture) { f.asset = http.NotFound }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRunFixture(t, goos)
				// A failed update must not start the Windows swap either.
				f.write(t, backupName("stale"), "stale")
				tc.change(f)
				result, _, err := f.run(t)
				wantError(t, err, tc.want)
				if result != (Result{}) {
					t.Errorf("Run = %+v with an error", result)
				}
				f.wantFiles(t, map[string]string{swapTarget: originalImage, backupName("stale"): "stale"})
				f.wantNotes(t)
			})
		}
	})
}

func TestRunRejectsTarget(t *testing.T) {
	lookupErr := errors.New("no executable path")
	eachPlatform(t, func(t *testing.T, goos string) {
		for _, tc := range []struct {
			name, path string
			err, is    error
			want       string
		}{
			{"lookup failure", "", lookupErr, lookupErr, "locate the running executable"},
			{"missing", "missing", nil, fs.ErrNotExist, "resolve the running executable"},
			{"directory", ".", nil, nil, "is not a regular file"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRunFixture(t, goos)
				f.executable = func() (string, error) { return f.path(tc.path), tc.err }
				result, requests, err := f.run(t)
				wantError(t, err, tc.want)
				if tc.is != nil && !errors.Is(err, tc.is) {
					t.Errorf("error %v does not wrap %v", err, tc.is)
				}
				if result != (Result{}) || !slices.Equal(requests, []string{latestPath}) {
					t.Errorf("Run = %+v after requests %q, want no result and no download", result, requests)
				}
				f.wantFiles(t, map[string]string{swapTarget: originalImage})
				f.wantNotes(t)
			})
		}
	})
}

// The target may be removed or replaced while the release downloads. Neither
// platform's replacement may then act on whatever is at that path.
func TestRunRejectsChangedTarget(t *testing.T) {
	const moved = "moved"
	eachPlatform(t, func(t *testing.T, goos string) {
		for _, tc := range []struct {
			name   string
			change func(f *runFixture) error // runs with the original at moved
			want   string
			files  map[string]string // besides moved
		}{
			{"removed", func(f *runFixture) error { return nil }, "inspect", nil},
			{"directory", func(f *runFixture) error {
				return os.Mkdir(f.path(swapTarget), 0o755)
			}, "changed", map[string]string{swapTarget: "dir"}},
			// Even a link to the original itself is not the file to replace.
			{"symlink", func(f *runFixture) error {
				return os.Symlink(moved, f.path(swapTarget))
			}, "changed", map[string]string{swapTarget: originalImage}},
			// The original still exists, so its file ID cannot be reused here.
			{"another file", func(f *runFixture) error {
				return os.WriteFile(f.path(swapTarget), []byte("another executable"), 0o755)
			}, "changed", map[string]string{swapTarget: "another executable"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRunFixture(t, goos)
				// A rejected update must not start the Windows swap either.
				f.write(t, backupName("stale"), "stale")
				if tc.name == "symlink" && runtime.GOOS == "windows" {
					if err := os.Symlink(moved, filepath.Join(t.TempDir(), "probe")); err != nil {
						t.Skipf("cannot create symbolic links: %v", err)
					}
				}
				var changed fs.FileInfo
				f.asset = func(w http.ResponseWriter, r *http.Request) {
					if err := os.Rename(f.path(swapTarget), f.path(moved)); err != nil {
						t.Error(err)
					}
					if err := tc.change(f); err != nil {
						t.Error(err)
					}
					changed, _ = os.Lstat(f.path(swapTarget))
					io.WriteString(w, updateImage)
				}

				result, _, err := f.run(t)
				wantError(t, err, tc.want, f.path(swapTarget), "nothing was replaced", "run --update again")
				if result != (Result{}) {
					t.Errorf("Run = %+v with an error", result)
				}
				want := map[string]string{moved: originalImage, backupName("stale"): "stale"}
				maps.Copy(want, tc.files)
				f.wantFiles(t, want)
				after, err := os.Lstat(f.path(swapTarget))
				if changed == nil {
					if !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("Lstat(target) = %v, want it to stay removed", err)
					}
				} else if err != nil || after.Mode().Type() != changed.Mode().Type() {
					t.Errorf("target after Run = %v, %v; want type %v", after, err, changed.Mode().Type())
				}
				f.wantNotes(t)
			})
		}
	})
}
