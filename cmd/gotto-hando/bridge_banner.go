package main

import (
	"fmt"
	"io"

	"github.com/kang-sw/gotto-hando/assets"
)

const bridgeWordmark = `  ____  ___ _____ _____ ___        _   _    _    _   _ ____   ___
 / ___|/ _ \_   _|_   _/ _ \      | | | |  / \  | \ | |  _ \ / _ \
| |  _| | | || |   | || | | |_____| |_| | / _ \ |  \| | | | | | | |
| |_| | |_| || |   | || |_| |_____|  _  |/ ___ \| |\  | |_| | |_| |
 \____|\___/ |_|   |_| \___/      |_| |_/_/   \_\_| \_|____/ \___/`

// writeBridgeBanner announces a successfully initialized foreground bridge.
// It writes to stderr so the bridge transport and command-result stdout remain
// free of presentation output.
func writeBridgeBanner(w io.Writer) {
	fmt.Fprintf(w, "%s\n\n  GOTTO-HANDO BRIDGE READY  v%s\n  Ctrl-C to stop\n\n", bridgeWordmark, assets.Version())
}
