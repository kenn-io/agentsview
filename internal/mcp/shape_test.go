package mcp

import (
	"encoding/json"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/textcut"
)

func FuzzFitText(f *testing.F) {
	f.Add("")
	f.Add("aé界\U0001d11ee\u0301")
	f.Add("<&>\"\\\n\t\x00\u2028\u2029")
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 64 || !utf8.ValidString(text) {
			t.Skip()
		}
		encode := func(s string) any {
			return messageOut{
				Role: "assistant", Content: s, HasToolUse: true,
				Truncated: true, FullLength: 100, BodyCursor: "cursor",
			}
		}
		// Measure every prefix with encoding/json's wire escaping. One byte
		// below each exact fit, the previous rune boundary must win. A cut
		// inside a character drops it, unless nothing else would be left.
		previous := ""
		for end := range text + "\x00" {
			prefix := text[:end]
			wire, err := json.Marshal(encode(prefix))
			require.NoError(t, err)
			if whole := textcut.PrefixBytes(text, end); whole != "" {
				prefix = whole
			}
			assert.Equal(t, prefix, fitText(text, len(wire), encode))
			assert.Equal(t, previous, fitText(text, len(wire)-1, encode))
			previous = prefix
		}
	})
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	s, cut := truncate("hello", 10)
	assert.Equal(t, "hello", s)
	assert.False(t, cut)

	s, cut = truncate("hello world", 5)
	assert.Equal(t, "hello", s)
	assert.True(t, cut)

	// Rune-boundary safe: multibyte runes are not split.
	s, cut = truncate("héllo", 2)
	assert.True(t, cut)
	assert.Equal(t, "hé", s)

	s, cut = truncate("e\u0301x", 1)
	assert.Empty(t, s, "an over-long character is dropped, not split")
	assert.True(t, cut)

	s, cut = truncate("anything", 0)
	assert.Equal(t, "anything", s)
	assert.False(t, cut, "max<=0 means no truncation")
}

func TestClampLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 20, clampLimit(0, 20, 100), "unset -> default")
	assert.Equal(t, 20, clampLimit(-5, 20, 100), "negative -> default")
	assert.Equal(t, 50, clampLimit(50, 20, 100), "in range -> as-is")
	assert.Equal(t, 20, clampLimit(1000, 20, 100), "over max -> default")
}

func TestIsActiveSince(t *testing.T) {
	t.Parallel()
	now := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	assert.True(t, isActiveSince("2024-06-15T11:55:00Z", now), "5 min ago is active")
	assert.False(t, isActiveSince("2024-06-15T11:00:00Z", now), "1 h ago is not active")
	assert.False(t, isActiveSince("", now), "empty is not active")
	assert.False(t, isActiveSince("garbage", now), "unparseable is not active")
}

func TestRoleAllowed(t *testing.T) {
	t.Parallel()
	assert.True(t, roleAllowed("user", nil))
	assert.True(t, roleAllowed("assistant", nil))
	assert.False(t, roleAllowed("tool", nil), "default excludes tool")
	assert.False(t, roleAllowed("system", nil), "default excludes system")
	assert.True(t, roleAllowed("tool", []string{"tool"}), "explicit allows tool")
	assert.False(t, roleAllowed("user", []string{"tool"}), "explicit filter excludes others")
}

func TestWholePrefix(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "e\u0301", wholePrefix("e\u0301e\u0301", 3))
	assert.Equal(t, "e", wholePrefix("e\u0301x", 1), "an over-long character is split")
}
