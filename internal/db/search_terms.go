package db

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/search/textmatch"
)

// termsSnippetSeparator joins the per-term windows of a terms snippet when
// the matched terms sit too far apart to share one window.
const termsSnippetSeparator = " ... "

func IsASCIITerm(term string) bool {
	return strings.IndexFunc(term, func(r rune) bool { return r > unicode.MaxASCII }) < 0
}

// sqliteFoldsLikeGo reports whether SQLite's trigram tokenizer folds r to the
// token of its Go lower-case form. SQLite's fold table is older than Go's: it
// leaves the pairs from U+0528 and U+037F on unfolded and keeps dotted I,
// which Go lowers to i, distinct from i. TestTermsTrigramSafeMatchesSQLite
// checks this against the bundled SQLite.
func sqliteFoldsLikeGo(r rune) bool {
	return r < 0x528 && r != 0x130 && r != 0x37f ||
		r >= 0x1e00 && r < 0x1f00 || r >= 0x2126 && r <= 0x212b
}

// termsUnfoldedLower holds the lower-case runes that some case variant SQLite
// does not fold to them.
var termsUnfoldedLower = sync.OnceValue(func() map[rune]bool {
	unfolded := make(map[rune]bool)
	for _, cr := range unicode.CaseRanges {
		for r := rune(cr.Lo); r <= rune(cr.Hi); r++ {
			if l := unicode.ToLower(r); l != r && !sqliteFoldsLikeGo(r) {
				unfolded[l] = true
			}
		}
	}
	return unfolded
})

// termsTrigramSafe reports whether every rune that Go lower-casing equates
// with r folds to one SQLite trigram token, so an index lookup on r cannot
// miss a message Go matches.
func termsTrigramSafe(r rune) bool {
	l := unicode.ToLower(r)
	return !termsUnfoldedLower()[l]
}

// TermsIndexQuery returns the trigram query for a term. An ASCII term matches
// by LIKE, which SQLite's folding covers, so every trigram can be used; any
// other term is matched by Go, so only runs of safely folded runes can be.
func TermsIndexQuery(term string) (string, bool) {
	if IsASCIITerm(term) {
		return SubstringIndexQuery(term)
	}
	return SubstringIndexQuery(strings.FieldsFunc(term, func(r rune) bool {
		return !termsTrigramSafe(r)
	})...)
}

// TermsSnippet returns redacted context around the first occurrence of every
// term in an exchange body. Terms close enough to share context produce one
// window; distant terms produce separate windows joined by
// termsSnippetSeparator, so the snippet grows with the number of terms and
// never with the length of the exchange.
func (f ContentSearchFilter) TermsSnippet(body string, terms []string) string {
	type window struct{ lo, hi int }
	windows := make([]window, 0, len(terms))
	for _, term := range terms {
		start, end, ok := stringutil.CaseInsensitiveSpan(body, term)
		if !ok {
			continue
		}
		lo, hi := SnippetBounds(body, start, end, ContentSnippetRadius)
		windows = append(windows, window{lo, hi})
	}
	if len(windows) == 0 {
		return f.BuildSnippet(body, 0, 0)
	}
	slices.SortFunc(windows, func(a, b window) int { return cmp.Compare(a.lo, b.lo) })
	merged := windows[:1]
	for _, w := range windows[1:] {
		last := &merged[len(merged)-1]
		if w.lo <= last.hi {
			last.hi = max(last.hi, w.hi)
			continue
		}
		merged = append(merged, w)
	}
	parts := make([]string, len(merged))
	for i, w := range merged {
		parts[i] = f.redactedWindow(body, w.lo, w.hi)
	}
	return strings.Join(parts, termsSnippetSeparator)
}

// phraseMatch reports whether body holds the words of phrase adjacent and in
// order, under textmatch's rule, with only punctuation or space between them.
func phraseMatch(body, phrase string) bool {
	want := strings.FieldsFunc(textmatch.Fold(phrase), IsSeparator)
	have := strings.FieldsFunc(textmatch.Fold(body), IsSeparator)
	for i := 0; i+len(want) <= len(have); i++ {
		if slices.Equal(have[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func IsSeparator(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }

// SubstringMaterializeLimit bounds the candidate IDs cached per branch.
var SubstringMaterializeLimit int64 = 16384
