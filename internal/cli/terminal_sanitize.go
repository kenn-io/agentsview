package cli

import (
	"strings"

	"go.kenn.io/kit/tui/termtext"
)

// PadCell left-aligns s in a column width terminal cells wide, so wide
// characters do not push the next column out of line.
func PadCell(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-termtext.DisplayWidth(s)))
}

// SanitizeTerminal keeps line breaks and tabs in human output. JSON callers
// retain the original session text.
func SanitizeTerminal(s string) string {
	return termtext.SanitizeBlock(s)
}
