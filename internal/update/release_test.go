package update

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const testAsset = "gotto-hando-darwin-arm64"

func testConfig(server *httptest.Server) Config {
	return Config{
		CurrentVersion:  "0.2.1",
		GOOS:            "darwin",
		GOARCH:          "arm64",
		APIBaseURL:      server.URL,
		DownloadBaseURL: server.URL,
		Client:          server.Client(),
	}
}

func writeTag(w http.ResponseWriter, tag string) {
	json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
}

func TestReleaseVersionComparison(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		newer           bool
	}{
		{"0.2.1", "0.2.2", true},
		{"0.2.9", "0.2.10", true},
		{"0.9.9", "0.10.0", true},
		{"9.9.9", "10.0.0", true},
		{"0.2.1", "0.2.1", false},
		{"0.2.10", "0.2.9", false},
		{"0.10.0", "0.9.9", false},
		{"1.0.0", "0.99.99", false},
		{"0.02.1", "0.2.01", false},
		{"0.0.18446744073709551616", "0.0.18446744073709551617", true},
	} {
		t.Run(tc.current+" to "+tc.latest, func(t *testing.T) {
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/kang-sw/gotto-hando/releases/latest" {
					t.Errorf("path = %s", r.URL.Path)
				}
				if got, want := r.UserAgent(), "gotto-hando/"+tc.current; got != want {
					t.Errorf("User-Agent = %q, want %q", got, want)
				}
				writeTag(w, "v"+tc.latest)
			})
			config := testConfig(server)
			config.CurrentVersion = tc.current
			version, asset, err := config.newerRelease()
			wantVersion, wantAsset := "", ""
			if tc.newer {
				wantVersion, wantAsset = tc.latest, testAsset
			}
			if err != nil || version != wantVersion || asset != wantAsset {
				t.Errorf("newerRelease = %q, %q, %v; want %q, %q, nil", version, asset, err, wantVersion, wantAsset)
			}
		})
	}
}

func TestReleaseAssetMatrix(t *testing.T) {
	var hits atomic.Int32
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeTag(w, "v1.0.0")
	})
	for _, tc := range []struct{ goos, goarch, asset string }{
		{"darwin", "arm64", "gotto-hando-darwin-arm64"},
		{"darwin", "amd64", "gotto-hando-darwin-amd64"},
		{"windows", "amd64", "gotto-hando-windows-amd64.exe"},
		{"windows", "arm64", ""},
		{"linux", "amd64", ""},
		{"", "", ""},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			hits.Store(0)
			config := testConfig(server)
			config.GOOS, config.GOARCH = tc.goos, tc.goarch
			if tc.asset == "" {
				// The platform is reported even when the version is also bad.
				config.CurrentVersion = "unknown"
			}
			version, asset, err := config.newerRelease()
			if tc.asset == "" {
				if !errors.Is(err, ErrUnsupported) || version != "" || asset != "" || hits.Load() != 0 {
					t.Errorf("newerRelease = %q, %q, %v after %d requests; want ErrUnsupported after 0", version, asset, err, hits.Load())
				}
				return
			}
			if err != nil || version != "1.0.0" || asset != tc.asset {
				t.Errorf("newerRelease = %q, %q, %v; want 1.0.0, %q, nil", version, asset, err, tc.asset)
			}
		})
	}
}

func TestReleaseMalformedCurrentVersion(t *testing.T) {
	var hits atomic.Int32
	server := tlsServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	for _, current := range []string{"", "unknown", "v0.2.1", "0.2", "0.2.1.0", "0.2.1-dev", "0.2.1+build", "0.2.1\n", " 0.2.1", "0.-2.1"} {
		config := testConfig(server)
		config.CurrentVersion = current
		version, asset, err := config.newerRelease()
		if err == nil || errors.Is(err, ErrUnsupported) || version != "" || asset != "" {
			t.Errorf("current %q: newerRelease = %q, %q, %v; want a version error", current, version, asset, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("made %d requests with a malformed current version", hits.Load())
	}
}

func TestReleaseMalformedMetadata(t *testing.T) {
	tags := []string{"", "1.0.0", "vv1.0.0", "V1.0.0", "v1.0", "v1.0.0-rc.1", "v1.0.0+build", "v1.0.0\n", "v1.0.0/../x", "latest"}
	for _, tag := range tags {
		t.Run(fmt.Sprintf("tag %q", tag), func(t *testing.T) {
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { writeTag(w, tag) })
			version, asset, err := testConfig(server).newerRelease()
			wantError(t, err, "is not vX.Y.Z")
			if version != "" || asset != "" {
				t.Errorf("newerRelease = %q, %q with an error", version, asset)
			}
		})
	}
	for _, body := range []string{"", "<html>", `{"tag_name":"v1.0.0"`, `{"tag_name":1}`} {
		t.Run("body "+body, func(t *testing.T) {
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
			_, _, err := testConfig(server).newerRelease()
			wantError(t, err, "decode latest release")
		})
	}
}

func TestReleaseResponseFailures(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		handler    http.HandlerFunc
	}{
		{"status", "HTTP status 403", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			writeTag(w, "v1.0.0")
		}},
		{"size", "byte limit", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(maxDocumentSize+1))
		}},
		{"truncated", io.ErrUnexpectedEOF.Error(), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			writeTag(w, "v1.0.0")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := testConfig(tlsServer(t, tc.handler)).newerRelease()
			wantError(t, err, tc.want)
		})
	}
}

func TestReleaseTokenScope(t *testing.T) {
	other := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("other host received Authorization %q", got)
		}
		writeTag(w, "v1.0.0")
	})
	for _, tc := range []struct{ name, token, target string }{
		{"direct", "secret", ""},
		{"no token", "", ""},
		{"same host redirect", "secret", "/moved"},
		{"other host redirect", "secret", other.URL},
		{"userinfo redirect", "secret", strings.Replace(other.URL, "https://", "https://user:pass@", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
				want := ""
				if r.URL.Path != "/moved" && tc.token != "" {
					want = "Bearer " + tc.token
				}
				if got := r.Header.Get("Authorization"); got != want {
					t.Errorf("%s Authorization = %q, want %q", r.URL.Path, got, want)
				}
				if tc.target != "" && r.URL.Path != "/moved" {
					http.Redirect(w, r, tc.target, http.StatusFound)
					return
				}
				writeTag(w, "v1.0.0")
			})
			config := testConfig(server)
			config.Token = tc.token
			if version, _, err := config.newerRelease(); err != nil || version != "1.0.0" {
				t.Errorf("newerRelease = %q, %v; want 1.0.0, nil", version, err)
			}
		})
	}
}

func TestDownloadStreamsPinnedAsset(t *testing.T) {
	content := []byte("new executable")
	// The listed digest is deliberately not the content's digest: download
	// returns the expected value and leaves the comparison to its caller.
	expected := sha256.Sum256([]byte("listed"))
	cdn := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("CDN received Authorization")
		}
		w.Write(content)
	})
	var mu sync.Mutex
	var paths []string
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			t.Error("download host received Authorization")
		}
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
			fmt.Fprintf(w, "%x  %s\n", expected, testAsset)
			return
		}
		http.Redirect(w, r, cdn.URL+"/asset?sig=x", http.StatusFound)
	})
	// Each request gets a connection, and so a handler goroutine, of its own.
	server.Config.SetKeepAlivesEnabled(false)
	config := testConfig(server)
	config.Token = "secret"
	var dst bytes.Buffer
	sum, err := config.download("1.0.0", testAsset, &dst)
	if err != nil || sum != expected || !bytes.Equal(dst.Bytes(), content) {
		t.Errorf("download = %x, %v with %q; want %x, nil with %q", sum, err, dst.Bytes(), expected, content)
	}
	prefix := "/kang-sw/gotto-hando/releases/download/v1.0.0/"
	mu.Lock()
	defer mu.Unlock()
	if want := []string{prefix + "SHA256SUMS", prefix + testAsset}; !slices.Equal(paths, want) {
		t.Errorf("paths = %q, want %q", paths, want)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDownloadFailures(t *testing.T) {
	diskErr := errors.New("disk full")
	manifest := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%064x  %s\n", 1, testAsset)
	}
	ok := func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "data") }
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
	}
	oversized := func(size int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Length", fmt.Sprint(size)) }
	}
	short := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		io.WriteString(w, "partial")
	}
	aborted := func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	for _, tc := range []struct {
		name            string
		manifest, asset http.HandlerFunc
		dst             io.Writer
		want            string
		assetRequests   int32
	}{
		{"manifest status", status(404), ok, io.Discard, "HTTP status 404", 0},
		{"manifest size", oversized(maxDocumentSize + 1), ok, io.Discard, "byte limit", 0},
		{"manifest truncated", short, ok, io.Discard, io.ErrUnexpectedEOF.Error(), 0},
		{"manifest without asset", ok, ok, io.Discard, "has 0 entries", 0},
		{"asset status", manifest, status(500), io.Discard, "HTTP status 500", 1},
		{"asset partial status", manifest, status(206), io.Discard, "HTTP status 206", 1},
		{"asset size", manifest, oversized(maxAssetSize + 1), io.Discard, "byte limit", 1},
		{"asset truncated", manifest, short, io.Discard, io.ErrUnexpectedEOF.Error(), 1},
		{"asset chunked interrupted", manifest, aborted, io.Discard, "EOF", 1},
		{"destination", manifest, ok, failingWriter{diskErr}, diskErr.Error(), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var assetRequests atomic.Int32
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
					tc.manifest(w, r)
					return
				}
				assetRequests.Add(1)
				tc.asset(w, r)
			})
			sum, err := testConfig(server).download("1.0.0", testAsset, tc.dst)
			wantError(t, err, tc.want)
			if sum != [sha256.Size]byte{} {
				t.Errorf("digest = %x with an error, want zero", sum)
			}
			if got := assetRequests.Load(); got != tc.assetRequests {
				t.Errorf("asset requests = %d, want %d", got, tc.assetRequests)
			}
		})
	}
}

func TestChecksumSelection(t *testing.T) {
	digest := strings.Repeat("ab", sha256.Size)
	other := strings.Repeat("cd", sha256.Size)
	row := digest + "  " + testAsset + "\n"
	for _, tc := range []struct{ name, manifest, wantErr string }{
		{"release manifest", other + "  gotto-hando-darwin-amd64\n" + row + other + "  install.sh\n" + other + "  install.ps1\n", ""},
		{"no final newline", strings.TrimSpace(row), ""},
		{"uppercase digest", strings.ToUpper(digest) + "  " + testAsset, ""},
		{"empty", "", "has 0 entries"},
		{"similar names", digest + "  " + testAsset + ".sig\n" + digest + "  x-" + testAsset + "\n" + digest + "  dist/" + testAsset + "\n", "has 0 entries"},
		{"different case", digest + "  " + strings.ToUpper(testAsset), "has 0 entries"},
		{"duplicate", row + row, "has 2 entries"},
		{"conflicting", row + other + "  " + testAsset, "has 2 entries"},
		{"valid and malformed", row + "bad  " + testAsset, "has 2 entries"},
		{"short digest", digest[2:] + "  " + testAsset, "malformed"},
		{"long digest", digest + "ab  " + testAsset, "malformed"},
		{"non-hex digest", "zz" + digest[2:] + "  " + testAsset, "malformed"},
		{"extra field", digest + "  " + testAsset + " extra", "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum, err := findChecksum(tc.manifest, testAsset)
			if tc.wantErr != "" {
				wantError(t, err, tc.wantErr)
				return
			}
			if err != nil || fmt.Sprintf("%x", sum) != digest {
				t.Errorf("findChecksum = %x, %v; want %s, nil", sum, err, digest)
			}
		})
	}
}

func TestDefaultConfigTokenPrecedence(t *testing.T) {
	for _, tc := range []struct{ github, gh, want string }{
		{"primary", "fallback", "primary"},
		{"", "fallback", "fallback"},
		{"primary", "", "primary"},
		{"", "", ""},
	} {
		t.Setenv("GITHUB_TOKEN", tc.github)
		t.Setenv("GH_TOKEN", tc.gh)
		if got := DefaultConfig("0.2.1").Token; got != tc.want {
			t.Errorf("GITHUB_TOKEN=%q GH_TOKEN=%q: token = %q, want %q", tc.github, tc.gh, got, tc.want)
		}
	}
}

func TestDefaultConfigSources(t *testing.T) {
	config := DefaultConfig("0.2.1")
	if config.CurrentVersion != "0.2.1" || config.APIBaseURL != "https://api.github.com" || config.DownloadBaseURL != "https://github.com" {
		t.Errorf("DefaultConfig = version %q, API %q, download %q", config.CurrentVersion, config.APIBaseURL, config.DownloadBaseURL)
	}
}
