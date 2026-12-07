package shellquote

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPOSIX(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"/homes/b", "/homes/b"},
		{"", "''"},
		{"/homes/My Codex", "'/homes/My Codex'"},
		{"/homes/it's", `'/homes/it'\''s'`},
		{"$HOME", "'$HOME'"},
	} {
		assert.Equal(t, tt.want, POSIX(tt.in), tt.in)
	}
}

func TestPowerShell(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{`C:\homes\codex two`, `'C:\homes\codex two'`},
		{`C:\it's`, `'C:\it''s'`},
		{"$env:HOME", "'$env:HOME'"}, // single quotes keep $ literal
		{"a;b", "'a;b'"},
		// PowerShell also ends a single-quoted string at U+2018 through U+201B.
		{"x\u2018; calc; \u2018", "'x\u2018\u2018; calc; \u2018\u2018'"},
		{"x\u2019; calc; \u2019", "'x\u2019\u2019; calc; \u2019\u2019'"},
		{"x\u201a; calc; \u201a", "'x\u201a\u201a; calc; \u201a\u201a'"},
		{"x\u201b; calc; \u201b", "'x\u201b\u201b; calc; \u201b\u201b'"},
		{"'\u2018\u2019\u201a\u201b", "'''\u2018\u2018\u2019\u2019\u201a\u201a\u201b\u201b'"},
	} {
		assert.Equal(t, tt.want, PowerShell(tt.in), tt.in)
	}
}
