package recall

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildContextFocusedExcerptHandlesCaseFoldingByteLengthChanges(t *testing.T) {
	t.Run("expanding lowercase rune does not panic", func(t *testing.T) {
		// U+023A ('Ⱥ') is 2 UTF-8 bytes; strings.ToLower("Ⱥ") is U+2C65 ('ⱥ'), 3 UTF-8 bytes.
		body := strings.Repeat("Ⱥ", 45) + " deploy_token_marker tail"
		results := []Result{{
			Entry: Entry{
				ID:    "rec-expand",
				Type:  TypeDecision,
				Title: "Unicode expanding case fold",
				Body:  body,
			},
		}}

		got := BuildContext(results, ContextOptions{
			MaxBytes:      260,
			MaxEntryBytes: 120,
			FocusText:     "deploy_token_marker",
		})
		require.Equal(t, 1, got.EntryCount)
		assert.True(t, utf8.ValidString(got.Text))
		assert.Contains(t, got.Text, "deploy_token_marker")
	})

	t.Run("shrinking lowercase rune aligns to original match", func(t *testing.T) {
		// U+212A ('K') is 3 UTF-8 bytes; strings.ToLower("K") is 'k', 1 UTF-8 byte.
		body := strings.Repeat("K", 40) + " target_marker_value end"
		excerpt := focusedBodyExcerpt(body, "target_marker_value", 60)
		require.NotEmpty(t, excerpt)
		assert.True(t, utf8.ValidString(excerpt))
		assert.Contains(t, excerpt, "target_marker_value")
	})

	t.Run("excluded focus terms handle expanding and shrinking runes", func(t *testing.T) {
		expanding := strings.Repeat("Ⱥ", 40) + ` excluding "alpha_term", which explains "beta_term"`
		excluded := excludedFocusTerms(expanding)
		assert.Contains(t, excluded, "alpha_term")
		assert.NotContains(t, excluded, "beta_term")

		shrinking := strings.Repeat("K", 40) + ` excluding "gamma_term" ` + strings.Repeat("K", 20) + `, which mentions "delta_term"`
		excluded = excludedFocusTerms(shrinking)
		assert.Contains(t, excluded, "gamma_term")
		assert.NotContains(t, excluded, "delta_term")
	})
}
