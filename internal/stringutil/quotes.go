package stringutil

import (
	"regexp"
	"strings"

	"go.kenn.io/kit/search/lexical"
)

// guillemetPadding matches the spaces French puts just inside « » around text.
var guillemetPadding = regexp.MustCompile(
	`«[\s\p{Z}]*([^«»"“”„]*[^«»"“”„\s\p{Z}])[\s\p{Z}]*»`)

// LeadingPhraseQuotes rewrites a query that opens with a phrase in « », “ ” or
// „ “ to straight quotes, so it parses like one typed with them. Any other
// query comes back as typed, including one that already opens with ".
// searchTerms in frontend/src/lib/utils/format.ts applies the same rule.
func LeadingPhraseQuotes(query string) string {
	trimmed := strings.TrimSpace(query)
	if strings.HasPrefix(trimmed, `"`) {
		return query
	}
	straight := lexical.StraightQuotes(guillemetPadding.ReplaceAllString(trimmed, "«$1»"))
	phrase, quoted := strings.CutPrefix(straight, `"`)
	phrase, _, _ = strings.Cut(phrase, `"`)
	if !quoted || strings.TrimSpace(phrase) == "" {
		return query
	}
	return straight
}
