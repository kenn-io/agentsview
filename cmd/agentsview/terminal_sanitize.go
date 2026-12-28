package main

import (
	"strings"

	"go.kenn.io/kit/tui/termtext"
)

// padCell left-aligns s in a column width terminal cells wide, so wide
// characters do not push the next column out of line.
func padCell(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-termtext.DisplayWidth(s)))
}

// sanitizeTerminal keeps line breaks and tabs in human output. JSON callers
// retain the original session text.
func sanitizeTerminal(s string) string {
	return termtext.SanitizeBlock(s)
}
