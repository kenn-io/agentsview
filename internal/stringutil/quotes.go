package stringutil

import (
	"regexp"
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
)

// quoteParts matches text in straight quotes, which keeps its marks, text from a
// curly mark to the next one, and a « » pair without the spaces French puts just
// inside it. Curly marks inside a « » pair stay as typed here, but ranked word
// search reads them as phrase quotes.
var quoteParts = regexp.MustCompile(
	`"[^"]*"?|[“”„][^“”„"]*[“”„]?|«[\s\p{Z}]*([^«»"]*[^«»"\s\p{Z}])[\s\p{Z}]*»`)

// isSpace matches what \s does in the browser's copy of this rule.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }

// StraightPhraseQuotes rewrites every phrase in « », “ ” or „ “ to use straight
// quotes, wherever it stands. Text already in straight quotes keeps its marks.
func StraightPhraseQuotes(query string) string {
	return quoteParts.ReplaceAllStringFunc(query, func(part string) string {
		if inner, ok := strings.CutPrefix(part, "«"); ok {
			return `"` + strings.TrimFunc(strings.TrimSuffix(inner, "»"), isSpace) + `"`
		}
		if strings.HasPrefix(part, `"`) {
			return part
		}
		return lexical.StraightQuotes(part)
	})
}

// LeadingPhraseQuotes applies StraightPhraseQuotes to a query that opens with a
// quoted phrase, so it parses like one typed with straight quotes. Any other
// query comes back as typed.
// searchTerms in frontend/src/lib/utils/format.ts applies the same rule.
func LeadingPhraseQuotes(query string) string {
	trimmed := strings.TrimSpace(query)
	straight := StraightPhraseQuotes(trimmed)
	phrase, quoted := strings.CutPrefix(straight, `"`)
	// A doubled quote is literal text, so only quotes and spaces mean no phrase.
	if straight == trimmed || !quoted || strings.TrimLeftFunc(phrase, func(r rune) bool { return r == '"' || isSpace(r) }) == "" {
		return query
	}
	return straight
}
