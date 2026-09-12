package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kang-sw/gotto-hando/assets"
)

func TestWriteBridgeBanner(t *testing.T) {
	var got bytes.Buffer
	writeBridgeBanner(&got)

	for _, want := range []string{"GOTTO", "BRIDGE READY", "v" + assets.Version(), "Ctrl-C to stop"} {
		if !strings.Contains(got.String(), want) {
			t.Errorf("banner missing %q:\n%s", want, got.String())
		}
	}
}
