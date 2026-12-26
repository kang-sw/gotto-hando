package update

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	repository   = "kang-sw/gotto-hando"
	checksumFile = "SHA256SUMS"
)

var versionPattern = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// releaseAsset names the artifact scripts/release.sh publishes for a platform.
func releaseAsset(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "gotto-hando-darwin-arm64", nil
	case "darwin/amd64":
		return "gotto-hando-darwin-amd64", nil
	case "windows/amd64":
		return "gotto-hando-windows-amd64.exe", nil
	}
	return "", fmt.Errorf("%w: no release asset for %s/%s", ErrUnsupported, goos, goarch)
}

// parseVersion splits a strict X.Y.Z version into components without leading
// zeros, so that compareVersions needs no fixed-width integers.
func parseVersion(s string) (parts [3]string, ok bool) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return parts, false
	}
	for i := range parts {
		parts[i] = strings.TrimLeft(m[i+1], "0")
	}
	return parts, true
}

func compareVersions(a, b [3]string) int {
	for i := range a {
		if r := cmp.Or(cmp.Compare(len(a[i]), len(b[i])), cmp.Compare(a[i], b[i])); r != 0 {
			return r
		}
	}
	return 0
}

// newerRelease returns the latest published version, without its v prefix, and
// this platform's asset name. Both are empty when no upgrade is available.
func (c Config) newerRelease() (version, asset string, err error) {
	asset, err = releaseAsset(c.GOOS, c.GOARCH)
	if err != nil {
		return "", "", err
	}
	current, ok := parseVersion(c.CurrentVersion)
	if !ok {
		return "", "", fmt.Errorf("running version %.64q is not X.Y.Z; cannot compare it with a release", c.CurrentVersion)
	}

	var body bytes.Buffer
	url := c.APIBaseURL + "/repos/" + repository + "/releases/latest"
	if err := c.fetch(url, c.Token, metadataTimeout, maxDocumentSize, &body); err != nil {
		return "", "", err
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body.Bytes(), &release); err != nil {
		return "", "", fmt.Errorf("decode latest release: %w", err)
	}
	version, prefixed := strings.CutPrefix(release.TagName, "v")
	latest, ok := parseVersion(version)
	if !prefixed || !ok {
		return "", "", fmt.Errorf("latest release tag %.64q is not vX.Y.Z", release.TagName)
	}
	if compareVersions(latest, current) <= 0 {
		return "", "", nil
	}
	return version, asset, nil
}

// download streams a release asset to dst and returns the digest SHA256SUMS
// lists for it. The caller must compare that digest with the staged bytes.
// dst may hold partial data after an error.
func (c Config) download(version, asset string, dst io.Writer) ([sha256.Size]byte, error) {
	base := c.DownloadBaseURL + "/" + repository + "/releases/download/v" + version + "/"
	var manifest bytes.Buffer
	if err := c.fetch(base+checksumFile, "", downloadTimeout, maxDocumentSize, &manifest); err != nil {
		return [sha256.Size]byte{}, err
	}
	sum, err := findChecksum(manifest.String(), asset)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if err := c.fetch(base+asset, "", downloadTimeout, maxAssetSize, dst); err != nil {
		return [sha256.Size]byte{}, err
	}
	return sum, nil
}

// findChecksum requires exactly one row for asset. Like the install scripts it
// matches the whole second field; malformed rows for asset count as matches so
// that an ambiguous manifest is rejected.
func findChecksum(manifest, asset string) (sum [sha256.Size]byte, err error) {
	matches := 0
	var row []string
	for line := range strings.Lines(manifest) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[1] == asset {
			matches++
			row = fields
		}
	}
	if matches != 1 {
		return sum, fmt.Errorf("%s has %d entries for %s, want exactly 1", checksumFile, matches, asset)
	}
	digest, err := hex.DecodeString(row[0])
	if err != nil || len(digest) != len(sum) || len(row) != 2 {
		return sum, fmt.Errorf("%s has a malformed entry for %s", checksumFile, asset)
	}
	copy(sum[:], digest)
	return sum, nil
}
