package update

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	metadataTimeout = 15 * time.Second
	downloadTimeout = 60 * time.Second

	maxDocumentSize = 4 << 20   // release JSON and SHA256SUMS, held in memory
	maxAssetSize    = 100 << 20 // streamed executable

	maxRedirects = 10 // net/http's default, which a custom CheckRedirect replaces
)

// fetch streams the body of an HTTPS GET to dst. A non-empty token is sent
// with the first request only. dst may hold partial data after an error.
func (c Config) fetch(rawURL, token string, timeout time.Duration, limit int64, dst io.Writer) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	source := req.URL.Redacted()
	if req.URL.Scheme != "https" {
		return fmt.Errorf("fetch %s: refusing non-HTTPS URL (scheme %q)", source, req.URL.Scheme)
	}
	req.Header.Set("User-Agent", "gotto-hando/"+c.CurrentVersion)
	// Transparent decompression would hide the transferred length.
	req.Header.Set("Accept-Encoding", "identity")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := secureClient(c.Client, timeout).Do(req)
	if err != nil {
		// url.Error names the last hop, whose query may carry a signed CDN
		// credential. Report the original URL instead.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("fetch %s: %w", source, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s: unexpected HTTP status %d", source, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return fmt.Errorf("fetch %s: response size %d exceeds the %d byte limit", source, resp.ContentLength, limit)
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("fetch %s: %w", source, err)
	}
	if n > limit {
		return fmt.Errorf("fetch %s: response exceeds the %d byte limit", source, limit)
	}
	return nil
}

// secureClient copies base, which may be shared, and adds the timeout and
// redirect policy to the copy. A stricter base timeout or redirect policy
// still applies.
func secureClient(base *http.Client, timeout time.Duration) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	basePolicy := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect to non-HTTPS URL (scheme %q)", req.URL.Scheme)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		if basePolicy != nil {
			if err := basePolicy(req, via); err != nil {
				return err
			}
		}
		// net/http keeps Authorization on same-host redirects and derives
		// it from URL userinfo when the header is absent.
		req.Header.Del("Authorization")
		req.URL.User = nil
		return nil
	}
	return &client
}
