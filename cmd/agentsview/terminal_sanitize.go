package main

import "go.kenn.io/kit/tui/termtext"

// sanitizeTerminal keeps line breaks and tabs in human output. JSON callers
// retain the original session text.
func sanitizeTerminal(s string) string {
	return termtext.SanitizeBlock(s)
}
