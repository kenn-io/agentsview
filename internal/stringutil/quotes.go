package stringutil

import (
	"regexp"
	"strings"

	"go.kenn.io/kit/search/lexical"
)

// guillemetPadding matches the spaces French puts just inside « » around text.
var guillemetPadding = regexp.MustCompile(
	`«[\s\p{Z}]*([^«»"“”„]*[^«»"“”„\s\p{Z}])[\s\p{Z}]*»`)

// quoteParts splits text into phrases already in straight quotes, including all
// text after an unclosed one, and the text between them.
var quoteParts = regexp.MustCompile(`"[^"]*"?|[^"]+`)

// LeadingPhraseQuotes rewrites a query that opens with a quoted phrase so that
// every phrase in « », “ ” or „ “ uses straight quotes and parses like one typed
// with them. Text already in straight quotes keeps its marks, and any other
// query comes back as typed.
// searchTerms in frontend/src/lib/utils/format.ts applies the same rule.
func LeadingPhraseQuotes(query string) string {
	trimmed := strings.TrimSpace(query)
	straight := quoteParts.ReplaceAllStringFunc(trimmed, func(part string) string {
		if strings.HasPrefix(part, `"`) {
			return part
		}
		return lexical.StraightQuotes(guillemetPadding.ReplaceAllString(part, "«$1»"))
	})
	phrase, quoted := strings.CutPrefix(straight, `"`)
	// A doubled quote is literal text, so only quotes and spaces mean no phrase.
	if straight == trimmed || !quoted || strings.Trim(phrase, "\" \t\r\n") == "" {
		return query
	}
	return straight
}
