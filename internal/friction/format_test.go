package friction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTruncateWithMarker(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"truncated", strings.Repeat("x", 10), 5, "xxxxx … [truncated]"},
		{"no truncation", "short", 100, "short"},
		{"exact limit", strings.Repeat("x", MaxErrorMessageLength), MaxErrorMessageLength, strings.Repeat("x", MaxErrorMessageLength)},
		{"rune count", strings.Repeat("日", 501), MaxErrorMessageLength, strings.Repeat("日", 500) + " … [truncated]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TruncateWithMarker(tt.in, tt.n))
		})
	}
}

func TestPythonRepr(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "hello", `'hello'`},
		{"quote", "it's", `'it\'s'`},
		{"newline", "a\nb", `'a\nb'`},
		{"correction", "don't do that", `'don\'t do that'`},
		{"backslash", `a\b`, `'a\\b'`},
		{"cr and tab", "a\r\tb", `'a\r\tb'`},
		{"other controls", "a\x01\x1fb", `'a\x01\x1fb'`},
		{"del and non-ASCII", "a\x7fé日", "'a\x7fé日'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PythonRepr(tt.in))
		})
	}
}

func TestSanitizeDisplay(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"backtick and controls", "value`\t\nend", "value`  end"},
		{"c1 control", "a\u0085b", "a b"},
		{"nbsp", "a\u00a0b", "a\u00a0b"},
		{"plain", "helper", "helper"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SanitizeDisplay(tt.in))
		})
	}
}

func TestRedactTitlePreservesProviderSessionID(t *testing.T) {
	const sid = "codex:019c9d4a-7b3f-7e21-8c65-4d9f2a1be94b"
	const remoteSID = "remote~codex:019b1df2-99e1-7a65-abc1-281612345678"
	const pass = "harbor-orchid-velvet-otter"

	assert.Equal(t,
		"[friction/correction] "+sid+": please stop doing that",
		RedactTitle("[friction/correction] "+sid+": please stop doing that"),
	)
	assert.Equal(t,
		"[friction/frustration] "+remoteSID+": wtf --password …tter",
		RedactTitle("[friction/frustration] "+remoteSID+": wtf --password "+pass),
	)
	assert.Equal(t,
		"[friction/interruption] "+sid,
		RedactTitle("[friction/interruption] "+sid),
	)
	// Truncated secret at the 80-rune title cut is still masked while keeping sid.
	cutBody := strings.Repeat("a", 71) + " AKIA9X8W"
	assert.Equal(t,
		"[friction/correction] "+sid+": "+strings.Repeat("a", 71)+" AKIA…",
		RedactTitle("[friction/correction] "+sid+": "+cutBody),
	)
}
