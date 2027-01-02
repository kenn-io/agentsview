package friction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/secrets"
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
	// Non-provider titles must never bypass secret masking.
	const key = "r5Tn8Qp3Yv7Wd2Sj6Lx4Ku9ZmG"
	assert.Equal(t,
		"[friction/correction] password: …9ZmG",
		RedactTitle("[friction/correction] password: "+key),
	)
	assert.Equal(t,
		"[friction/correction] password:…9ZmG: foo",
		RedactTitle("[friction/correction] password:"+key+": foo"),
	)
	assert.Equal(t,
		"[friction/correction] codex:AKIA…Y7NR: foo",
		RedactTitle("[friction/correction] codex:AKIA3GB6TZJ9SPX2Y7NR: foo"),
	)
	assert.Equal(t,
		"[friction/correction] codex:password: …9ZmG",
		RedactTitle("[friction/correction] codex:password: "+key),
	)
	assert.Equal(t,
		"[friction/correction] codex:…9ZmG: foo",
		RedactTitle("[friction/correction] codex:"+key+": foo"),
	)
	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	assert.NotContains(t, RedactTitle("[friction/correction] codex:"+jwt+": foo"), jwt)
	assert.Equal(t,
		"[friction/correction] codex:"+secrets.Redact(jwt)+": foo",
		RedactTitle("[friction/correction] codex:"+jwt+": foo"),
	)
	assert.Equal(t,
		"[friction/correction] password:…9ZmG~codex:…"+sid[len(sid)-4:]+": foo",
		RedactTitle("[friction/correction] password:"+key+"~"+sid+": foo"),
	)
	assert.Equal(t,
		"[friction/correction] AKIA…Y7NR~codex:…"+sid[len(sid)-4:]+": foo",
		RedactTitle("[friction/correction] AKIA3GB6TZJ9SPX2Y7NR~"+sid+": foo"),
	)
	assert.Equal(t,
		"[friction/correction] build_AKIA…Y7NR~codex:…"+sid[len(sid)-4:]+": foo",
		RedactTitle("[friction/correction] build_AKIA3GB6TZJ9SPX2Y7NR~"+sid+": foo"),
	)
	// When the UUID's final node starts with a letter (e.g. ad9f2a1be94b), an
	// opaque key immediately following ": " must still be masked just as
	// full-title redaction masks it.
	letterNodeSID := "codex:019c7198-958a-7463-a4a8-ad9f2a1be94b"
	assert.Equal(t,
		"[friction/correction] "+letterNodeSID+": …9ZmG",
		RedactTitle("[friction/correction] "+letterNodeSID+": "+key),
	)
	assert.Equal(t,
		"[friction/correction] host-a~"+letterNodeSID+": …9ZmG",
		RedactTitle("[friction/correction] host-a~"+letterNodeSID+": "+key),
	)
}
