package update

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tlsServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return server
}

func wantError(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want one containing %q", parts)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not contain %q", err, part)
		}
	}
}

func TestDownloadFetchSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
		wantErr string
	}{
		{"at limit", 8, false, ""},
		{"at limit chunked", 8, true, ""},
		{"declared over limit", 9, false, "response size 9 exceeds the 8 byte limit"},
		{"chunked over limit", 4096, true, "exceeds the 8 byte limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				w.Write(bytes.Repeat([]byte("x"), tc.size))
			})
			var dst bytes.Buffer
			err := Config{Client: server.Client()}.fetch(server.URL, "", time.Minute, 8, &dst)
			if tc.wantErr != "" {
				wantError(t, err, tc.wantErr)
				if dst.Len() > 9 {
					t.Errorf("wrote %d bytes past an 8 byte limit", dst.Len())
				}
				return
			}
			if err != nil || dst.Len() != tc.size {
				t.Fatalf("fetch = %v with %d bytes, want nil with %d", err, dst.Len(), tc.size)
			}
		})
	}
}

func TestDownloadFetchRefusesInsecureURL(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	err := Config{Client: server.Client()}.fetch(server.URL, "secret", time.Minute, 8, io.Discard)
	wantError(t, err, "non-HTTPS", `"http"`)
	if hits.Load() != 0 {
		t.Error("insecure server was contacted")
	}
}

func TestDownloadFetchRefusesInsecureRedirect(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer plain.Close()
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/direct":
			http.Redirect(w, r, plain.URL+"/?sig=signed-secret", http.StatusFound)
		case "/second-hop":
			http.Redirect(w, r, "/direct", http.StatusFound)
		case "/ftp":
			http.Redirect(w, r, "ftp://127.0.0.1/file", http.StatusFound)
		}
	})
	for path, scheme := range map[string]string{"/direct": `"http"`, "/second-hop": `"http"`, "/ftp": `"ftp"`} {
		t.Run(path, func(t *testing.T) {
			err := Config{Client: server.Client()}.fetch(server.URL+path, "bearer-secret", time.Minute, 8, io.Discard)
			wantError(t, err, "refusing redirect to non-HTTPS", scheme)
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error leaks a credential: %v", err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Error("insecure redirect target was contacted")
	}
}

func TestDownloadFetchHidesSignedRedirectURL(t *testing.T) {
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/cdn?sig=signed-secret", http.StatusFound)
			return
		}
		panic(http.ErrAbortHandler)
	})
	err := Config{Client: server.Client()}.fetch(server.URL+"/start", "", time.Minute, 8, io.Discard)
	wantError(t, err, "/start")
	if strings.Contains(err.Error(), "signed-secret") {
		t.Errorf("error leaks the redirect query: %v", err)
	}
}

func TestDownloadFetchRedirectLimit(t *testing.T) {
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		var left int
		fmt.Sscanf(r.URL.Path, "/%d", &left)
		if left > 0 {
			http.Redirect(w, r, fmt.Sprintf("/%d", left-1), http.StatusFound)
		}
	})
	config := Config{Client: server.Client()}
	if err := config.fetch(server.URL+"/9", "", time.Minute, 8, io.Discard); err != nil {
		t.Errorf("9 redirects: %v", err)
	}
	wantError(t, config.fetch(server.URL+"/10", "", time.Minute, 8, io.Discard), "stopped after 10 redirects")
}

func TestDownloadFetchTimeout(t *testing.T) {
	server := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	err := Config{Client: server.Client()}.fetch(server.URL, "", 200*time.Millisecond, 8, io.Discard)
	var timeout interface{ Timeout() bool }
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("error = %v, want a timeout", err)
	}
}

func TestDownloadClientPreservesBase(t *testing.T) {
	policyErr := errors.New("base policy")
	base := &http.Client{
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return policyErr },
		Timeout:       time.Hour,
	}
	client := secureClient(base, time.Minute)
	if client == base || base.Timeout != time.Hour || base.CheckRedirect(nil, nil) != policyErr {
		t.Error("shared client was modified")
	}
	if client.Transport != base.Transport || client.Timeout != time.Minute {
		t.Errorf("client = %+v, want the base transport and a one minute timeout", client)
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err := client.CheckRedirect(req, nil); err != policyErr {
		t.Errorf("CheckRedirect = %v, want the base policy error", err)
	}

	base.Timeout = time.Second
	if got := secureClient(base, time.Minute).Timeout; got != time.Second {
		t.Errorf("timeout = %v, want the stricter base value", got)
	}
	if got := secureClient(nil, time.Minute).Timeout; got != time.Minute {
		t.Errorf("nil base timeout = %v, want 1m", got)
	}
}
