package cli

import (
	"fmt"
	"io"
	"os"

	"go.kenn.io/agentsview/internal/promo"
)

// ShowDesktopBetaNotice writes the one-time Kenn desktop notice to stderr. It
// does nothing in CI or unless both streams are terminals, and those runs leave
// the notice unseen.
func ShowDesktopBetaNotice(dataDir string, disabled bool, stdout, stderr io.Writer) {
	showDesktopBetaNotice(dataDir, disabled, stdout, stderr, IsTerminalWriter)
}

func showDesktopBetaNotice(
	dataDir string, disabled bool, stdout, stderr io.Writer, isTerminal func(io.Writer) bool,
) {
	if disabled || os.Getenv("CI") != "" || !isTerminal(stdout) || !isTerminal(stderr) {
		return
	}
	if promo.Claim(dataDir) {
		fmt.Fprintln(stderr, promo.Text, promo.URL)
	}
}
