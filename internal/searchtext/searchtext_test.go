package searchtext

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/search/textmatch"
)

// SQLite's search indexes hold folded text. When a kit or Unicode update
// changes this hash, bump searchCorpusVersion, sessionNameIndexVersion, and
// recallFTSVersion in internal/db so archives rebuild them.
func TestTextFoldRuleMatchesIndexVersions(t *testing.T) {
	t.Parallel()
	hash := sha256.New()
	for r := range unicode.MaxRune {
		if utf8.ValidRune(r) {
			fmt.Fprintln(hash, textmatch.Fold("a"+string(r)))
		}
	}
	assert.Equal(t, "5314e2a81477c629a17fd6b2fd584503e04ebdc9524032d037549b672452ad28",
		hex.EncodeToString(hash.Sum(nil)))
}

func TestMarkUsesStoredText(t *testing.T) {
	t.Parallel()
	forms := func(term string) []string {
		if term == "running" {
			return []string{"run"}
		}
		return nil
	}
	for _, tc := range []struct {
		body  string
		terms []string
		want  string
	}{
		{"go\u0332od target", []string{"target"}, "go\u0332od [target]"},
		{"ask Müller today", []string{"muller"}, "ask [Müller] today"},
		{"the Straße sign", []string{"strasse"}, "the [Straße] sign"},
		{"an отчёт here", []string{"отчет"}, "an [отчёт] here"},
		{"tests run now", []string{"running"}, "tests [run] now"},
		{"alpha then beta", []string{"beta", "alpha"}, "[alpha] then [beta]"},
		{"ago we go", []string{"go"}, "ago we [go]"},
		{"goldmark parses", []string{"gold*"}, "[gold]mark parses"},
		{"ask Müller today", []string{"absent"}, "ask Müller today"},
	} {
		assert.Equal(t, tc.want, Mark(tc.body, tc.terms, forms, "[", "]"), "%+q", tc.body)
	}
}
