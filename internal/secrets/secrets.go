// Package secrets detects secret-shaped strings (API keys, tokens,
// private keys, credentials) in arbitrary text. It is pure: no DB,
// no IO. It backs both search-snippet redaction and persisted
// secret findings, and knows about neither.
package secrets

import (
	"slices"
	"sort"
	"strings"
	"sync"
)

// Confidence levels. Definite rules are well-anchored vendor formats;
// candidate rules are FP-prone heuristics that are recorded but do not,
// on their own, mark a session as leaking.
const (
	ConfidenceDefinite  = "definite"
	ConfidenceCandidate = "candidate"
)

// Match is a single secret finding within one scanned field of text.
type Match struct {
	Rule       string // rule name, e.g. "aws-access-key"
	Confidence string // ConfidenceDefinite | ConfidenceCandidate
	Start, End int    // byte offsets of the secret span within the text
	Index      int    // 0-based occurrence within this scanned text
	Redacted   string // masked form of text[Start:End]
}

// Scan returns the findings in a single field of text, sorted by Start.
// A candidate match is suppressed when its span overlaps any definite match
// (e.g. KEY=sk-ant-... yields only the anthropic-key finding) or is fully
// contained in a longer candidate (e.g. a JWT's header segment is not
// reported separately from the JWT). Redact, by contrast, masks every raw
// span regardless of suppression, except agentsview asset reference hashes
// (see maskableSpans).
//
// Matches whose span hashes to agentsview's own test fixture deny-list are
// dropped (see agentsviewTestFixtureHashes); the filter
// prevents a development conversation that recorded a fixture from
// reporting it as a leak on every subsequent scan. Tests inside this
// package opt out via disableFixtureDenyForTest.
func Scan(text string) []Match {
	raw := scanRaw(text)
	definite, candidates := newSpanIndex(raw, ConfidenceDefinite), newSpanIndex(raw, ConfidenceCandidate)
	kept := make([]Match, 0, len(raw))
	denyFixtures := fixtureDenyEnabled.Load()
	for _, m := range raw {
		if m.Confidence == ConfidenceCandidate {
			if definite.overlaps(m) || candidates.containsLonger(m) ||
				(m.Rule == "high-entropy-assignment" && candidates.hasSpecificSameSpan(m)) {
				continue
			}
		}
		if denyFixtures && isAgentsviewTestFixture(stripANSIText(text[m.Start:m.End])) {
			continue
		}
		kept = append(kept, m)
	}
	for i := range kept {
		kept[i].Index = i
	}
	return kept
}

// ScanDefinite returns only the definite (well-anchored vendor format)
// findings in text, sorted by Start. It is the fast inline-sync path: it skips
// the FP-prone, CPU-heavy candidate rules (high-entropy assignments, JWTs,
// basic-auth URLs) entirely. Definite findings are never suppressed by Scan, so
// the spans returned here are exactly the definite-confidence subset Scan would
// report; only candidate findings are omitted. Applies the same
// agentsview-test-fixture hash deny-list as Scan.
func ScanDefinite(text string) []Match {
	raw := scanRulesRaw(text, definiteRules)
	kept := raw[:0]
	denyFixtures := fixtureDenyEnabled.Load()
	for _, m := range raw {
		if denyFixtures && isAgentsviewTestFixture(stripANSIText(text[m.Start:m.End])) {
			continue
		}
		kept = append(kept, m)
	}
	for i := range kept {
		kept[i].Index = i
	}
	return kept
}

// scanRaw returns every rule match in text with no overlap suppression,
// sorted by Start ascending then End descending (longest span first at a
// given start). Index is left at 0; Scan/Redact assign meaning.
func scanRaw(text string) []Match {
	return scanRulesRaw(text, rules)
}

// scanRulesRaw is scanRaw restricted to the rules in rs, so callers can scan a
// subset (e.g. definite-only) through the identical match/sort logic.
func scanRulesRaw(text string, rs []rule) []Match {
	if firstANSIOffset(text) < 0 {
		return scanRulesPlain(text, rs)
	}
	blanked := blankANSI(text)
	out := scanRulesPlain(blanked, rs)
	stripped, origPos := stripANSI(text)
	if len(stripped) < len(text) {
		out = appendMappedMatches(out, scanRulesPlain(stripped, rs), origPos)
	}
	return out
}

func scanRulesPlain(text string, rs []rule) []Match {
	var out []Match
	if len(text) < parallelRuleBytes {
		for i := range rs {
			out = appendRuleMatches(out, text, &rs[i])
		}
	} else {
		// Each rule's prefilter and regexp read the whole text, so a large
		// tool result takes many full passes in a row. Run the rules side by
		// side and join their matches in rule order, which keeps the sort
		// below seeing the same input as the serial loop.
		perRule := make([][]Match, len(rs))
		var wg sync.WaitGroup
		for i := range rs {
			wg.Go(func() { perRule[i] = appendRuleMatches(nil, text, &rs[i]) })
		}
		wg.Wait()
		out = slices.Concat(perRule...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		return out[i].End > out[j].End
	})
	return out
}

// appendMappedMatches maps matches found in an ANSI-stripped string back to
// original byte offsets via origPos and merges them into base. When a mapped
// match covers a shorter same-rule match clipped by an interior ANSI escape
// (e.g. a mid-token color change), the full span replaces the clipped one in
// O((N+M) log(N+M)) time via a per-rule sorted sweep, while preserving the
// original rule-definition precedence for distinct rules sharing a span.
func appendMappedMatches(base, strippedMatches []Match, origPos []int) []Match {
	if len(strippedMatches) == 0 {
		return base
	}
	type orderedMatch struct {
		m     Match
		order int
	}
	merged := make([]orderedMatch, 0, len(base)+len(strippedMatches))
	for i, m := range base {
		merged = append(merged, orderedMatch{m: m, order: i})
	}
	mappedAny := false
	for i, m := range strippedMatches {
		if m.Start >= m.End || m.End > len(origPos) {
			continue
		}
		m.Start = origPos[m.Start]
		m.End = origPos[m.End-1] + 1
		merged = append(merged, orderedMatch{m: m, order: len(base) + i})
		mappedAny = true
	}
	if !mappedAny {
		return base
	}
	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.m.Rule != b.m.Rule {
			return a.m.Rule < b.m.Rule
		}
		if a.m.Start != b.m.Start {
			return a.m.Start < b.m.Start
		}
		if a.m.End != b.m.End {
			return a.m.End > b.m.End
		}
		return a.order < b.order
	})
	kept := merged[:0]
	var curRule string
	maxEnd := -1
	for _, om := range merged {
		if om.m.Rule != curRule {
			curRule = om.m.Rule
			maxEnd = om.m.End
			kept = append(kept, om)
			continue
		}
		if om.m.End <= maxEnd {
			continue
		}
		maxEnd = om.m.End
		kept = append(kept, om)
	}
	sort.Slice(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if a.m.Start != b.m.Start {
			return a.m.Start < b.m.Start
		}
		if a.m.End != b.m.End {
			return a.m.End > b.m.End
		}
		return a.order < b.order
	})
	out := make([]Match, len(kept))
	for i, om := range kept {
		out[i] = om.m
	}
	return out
}

// firstANSIOffset returns the first byte offset of a raw ("\x1b[…"),
// JSON-escaped ("\u001b[…" / "\u001B[…"), or ESC-stripped SGR ("[31m") escape
// sequence, or -1 if none.
func firstANSIOffset(text string) int {
	for pos := 0; pos < len(text); {
		rel := strings.IndexByte(text[pos:], '[')
		if rel < 0 {
			return -1
		}
		at := pos + rel
		if at > 0 && text[at-1] == '\x1b' && csiEscapeEnd(text, at-1) > 0 {
			return at - 1
		}
		if at >= 6 && text[at-6] == '\\' && text[at-5] == 'u' &&
			text[at-4] == '0' && text[at-3] == '0' && text[at-2] == '1' &&
			(text[at-1] == 'b' || text[at-1] == 'B') && csiEscapeEnd(text, at-6) > 0 {
			return at - 6
		}
		if orphanedSGREnd(text, at) > 0 {
			return at
		}
		pos = at + 1
	}
	return -1
}

// orphanedSGREnd returns the end offset of an ECMA-48 SGR sequence whose
// leading ESC byte was removed by storage sanitization (e.g. "[31m", "[0m",
// "[1;32m", "[38;5;196m", "[m"), or -1 if text[i:] does not start one.
func orphanedSGREnd(text string, i int) int {
	if i+1 >= len(text) || text[i] != '[' {
		return -1
	}
	j := i + 1
	if text[j] == 'm' {
		// Avoid matching regex character classes or index expressions like "[m]".
		if j+1 < len(text) && text[j+1] == ']' {
			return -1
		}
		return j + 1
	}
	hasDigit := false
	limit := min(len(text), j+32)
	for j < limit {
		c := text[j]
		if c >= '0' && c <= '9' {
			hasDigit = true
			j++
			continue
		}
		if c == ';' || c == ':' {
			j++
			continue
		}
		if c == 'm' && hasDigit {
			return j + 1
		}
		return -1
	}
	return -1
}

// csiEscapeEnd returns the end offset of a raw ("\x1b[…"), JSON-escaped
// ("\u001b[…" / "\u001B[…"), or ESC-stripped SGR ("[31m") escape sequence
// starting at text[i], or -1 if text[i:] does not start one.
func csiEscapeEnd(text string, i int) int {
	var j int
	switch {
	case i+1 < len(text) && text[i] == '\x1b' && text[i+1] == '[':
		j = i + 2
	case i+6 < len(text) && text[i] == '\\' && text[i+1] == 'u' &&
		text[i+2] == '0' && text[i+3] == '0' && text[i+4] == '1' &&
		(text[i+5] == 'b' || text[i+5] == 'B') && text[i+6] == '[':
		j = i + 7
	case i < len(text) && text[i] == '[':
		return orphanedSGREnd(text, i)
	default:
		return -1
	}
	for j < len(text) && text[j] >= 0x30 && text[j] <= 0x3f {
		j++
	}
	for j < len(text) && text[j] >= 0x20 && text[j] <= 0x2f {
		j++
	}
	if j < len(text) && text[j] >= 0x40 && text[j] <= 0x7e {
		return j + 1
	}
	return -1
}

// blankANSI replaces raw, JSON-escaped, and ESC-stripped SGR escape sequences
// (such as "\x1b[31m", "\u001b[31m", or "[31m") with equal-length ASCII
// spaces, keeping byte offsets identical to text. A color code ends in a letter
// ('m'), which otherwise breaks leading \b word boundaries and assignment
// separators. Returns text unchanged with no allocation when none is present.
func blankANSI(text string) string {
	first := firstANSIOffset(text)
	if first < 0 {
		return text
	}
	var b []byte
	for i := first; i < len(text); {
		if text[i] == '\x1b' || text[i] == '\\' || text[i] == '[' {
			if end := csiEscapeEnd(text, i); end > 0 {
				if b == nil {
					b = []byte(text)
				}
				for k := i; k < end; k++ {
					b[k] = ' '
				}
				i = end
				continue
			}
		}
		i++
	}
	if b == nil {
		return text
	}
	return string(b)
}

// stripANSI removes raw, JSON-escaped, and ESC-stripped SGR escape sequences
// from text and returns the stripped string together with origPos[k] = byte
// offset in text of stripped[k]. This detects secrets split internally by color
// changes (e.g. "\x1b[31mghp_\x1b[0m<body...>", JSON "\u001b[31m…\u001b[0m",
// or sanitized "[31mghp_[0m<body...>").
func stripANSI(text string) (string, []int) {
	if firstANSIOffset(text) < 0 {
		return text, nil
	}
	var b strings.Builder
	b.Grow(len(text))
	origPos := make([]int, 0, len(text))
	for i := 0; i < len(text); {
		if text[i] == '\x1b' || text[i] == '\\' || text[i] == '[' {
			if end := csiEscapeEnd(text, i); end > 0 {
				i = end
				continue
			}
		}
		b.WriteByte(text[i])
		origPos = append(origPos, i)
		i++
	}
	return b.String(), origPos
}

// stripANSIText returns text with raw and JSON-escaped ECMA-48 CSI escape
// sequences removed, without allocating when no CSI prefix is present.
func stripANSIText(text string) string {
	if firstANSIOffset(text) < 0 {
		return text
	}
	stripped, _ := stripANSI(text)
	return stripped
}

// parallelRuleBytes is the text size from which scanRulesRaw runs its rules
// concurrently. Below it, goroutine startup costs more than the scan.
const parallelRuleBytes = 1 << 20

func appendRuleMatches(out []Match, text string, r *rule) []Match {
	if !hasPrefilter(text, r.prefilters) {
		return out
	}
	find := r.find
	if find == nil {
		find = r.findAll
	}
	for _, sp := range find(text) {
		out = append(out, Match{
			Rule:       r.name,
			Confidence: r.confidence,
			Start:      sp.start,
			End:        sp.end,
			Redacted:   r.mask(text[sp.start:sp.end]),
		})
	}
	return out
}

// span is a byte range within a scanned text.
type span struct{ start, end int }

// findAll returns the spans of the non-overlapping matches of r.re in text
// that pass r.validate.
func (r *rule) findAll(text string) []span {
	var out []span
	for _, loc := range r.re.FindAllStringSubmatchIndex(text, -1) {
		s, e := loc[2*r.group], loc[2*r.group+1]
		if s < 0 || (r.validate != nil && !r.validate(text[s:e])) {
			continue
		}
		out = append(out, span{s, e})
	}
	return out
}

func hasPrefilter(text string, prefilters []string) bool {
	if len(prefilters) == 0 {
		return true
	}
	for _, p := range prefilters {
		if strings.Contains(text, p) {
			return true
		}
	}
	return false
}

// spanIndex answers questions about sorted matches without reading all of them for
// each one. A long tool result can hold many thousands of matches.
type spanIndex struct {
	matches []Match // sorted as scanRulesRaw returns them
	maxEnd  []int   // maxEnd[i] is the largest End in matches[:i+1]
}

func newSpanIndex(raw []Match, confidence string) spanIndex {
	var x spanIndex
	for _, m := range raw {
		if m.Confidence != confidence {
			continue
		}
		end := m.End
		if n := len(x.maxEnd); n > 0 {
			end = max(end, x.maxEnd[n-1])
		}
		x.matches, x.maxEnd = append(x.matches, m), append(x.maxEnd, end)
	}
	return x
}

// startingBefore returns how many matches start before pos.
func (x spanIndex) startingBefore(pos int) int {
	return sort.Search(len(x.matches), func(i int) bool { return x.matches[i].Start >= pos })
}

func (x spanIndex) overlaps(m Match) bool {
	n := x.startingBefore(m.End)
	return n > 0 && x.maxEnd[n-1] > m.Start
}

// containsLonger reports whether m's span is fully contained in a strictly
// larger one. This drops a sub-span finding (e.g. a JWT header segment matched
// as high-entropy) in favor of the longer, more specific candidate.
func (x spanIndex) containsLonger(m Match) bool {
	n := x.startingBefore(m.Start)
	if n > 0 && x.maxEnd[n-1] >= m.End {
		return true
	}
	// The first match with the same start is the longest one.
	return n < len(x.matches) && x.matches[n].Start == m.Start && x.matches[n].End > m.End
}

// hasSpecificSameSpan reports whether another candidate rule covers the exact
// same span as m (e.g. "jwt" matching the same token as
// "high-entropy-assignment"), so the generic assignment rule is suppressed.
func (x spanIndex) hasSpecificSameSpan(m Match) bool {
	n := x.startingBefore(m.Start)
	for i := n; i < len(x.matches) && x.matches[i].Start == m.Start; i++ {
		if x.matches[i].End == m.End && x.matches[i].Rule != m.Rule {
			return true
		}
	}
	return false
}

// Redact returns text with every secret-shaped span replaced by a masked
// form. Overlapping spans (e.g. a high-entropy candidate covering a vendor
// token) are merged so no full secret survives; a merged interval is
// masked generically, a lone span uses its rule's mask.
func Redact(text string) string {
	return redactWithContext(text, false)
}

func redactWithContext(text string, secretKey bool) string {
	return redactSpans(text, maskableSpans(text, secretKey))
}

// maskableSpans returns scanRaw(text) without spans that are only the hash
// path of an agentsview asset reference ("asset://<sha256 hex>.png"). The
// high-entropy-assignment candidate reads "asset:" as a key and the digest as
// its value, but the reference names a local image by the hash of its bytes
// and carries no secret. Masking it would break every exported image. Scan
// still reports the candidate, so findings and RulesVersion are unchanged.
//
// Text can also hold escaped JSON or Go string literals, such as a Codex
// terminal-input preview or the cut-off tail of a JSON Lines record. There the
// "n" of a "\n" escape removes a key's leading word boundary, and a key
// block's "\n" escapes fail the PEM body check. maskableSpans also scans a
// copy of text where each "\n", "\r", and "\t" escape is whitespace, so the
// mask covers those secrets too. Scan does not, so findings are unchanged.
//
// Both scans also run maskOnlyRules, the shapes Redact masks and Scan does not
// report, and a candidate the context shows to be a public reference is dropped
// (benignReference): an asset path, a repository, a hash named by its key.
func maskableSpans(text string, secretKey bool) []Match {
	hasANSI := firstANSIOffset(text) >= 0
	var stripped string
	var origPos []int
	if hasANSI {
		stripped, origPos = stripANSI(text)
	}
	raw := scanMaskable(text)
	shadow, escaped := unescapeWhitespace(text)
	var shadowMatches []Match
	var shadowStripped string
	var shadowOrigPos []int
	if escaped {
		shadowMatches = scanMaskable(shadow)
		if hasANSI {
			shadowStripped, shadowOrigPos = stripANSI(shadow)
		}
	}
	isBenign := func(src, alt string, pos []int, m Match) bool {
		if hasANSI && len(pos) > 0 {
			sm := m
			sm.Start = sort.SearchInts(pos, m.Start)
			sm.End = sort.SearchInts(pos, m.End)
			if sm.Start < sm.End && sm.End <= len(alt) {
				return benignReference(alt, sm, secretKey)
			}
			return false
		}
		return benignReference(src, m, secretKey)
	}
	rawSpans := make(map[span]bool, len(raw))
	for _, m := range raw {
		rawSpans[span{m.Start, m.End}] = true
	}
	shadowSpans := make(map[span]Match, len(shadowMatches))
	for _, sm := range slices.Backward(shadowMatches) {
		shadowSpans[span{sm.Start, sm.End}] = sm // the first match of a span wins
	}
	kept := raw[:0]
	for _, m := range raw {
		benign := isBenign(text, stripped, origPos, m)
		if sm, ok := shadowSpans[span{m.Start, m.End}]; ok {
			benign = benign && isBenign(shadow, shadowStripped, shadowOrigPos, sm)
		}
		if !benign {
			kept = append(kept, m)
		}
	}
	for _, m := range shadowMatches {
		if !rawSpans[span{m.Start, m.End}] && !isBenign(shadow, shadowStripped, shadowOrigPos, m) {
			m.Redacted = ruleMask(m.Rule, stripANSIText(text[m.Start:m.End]))
			kept = append(kept, m)
		}
	}
	if escaped {
		sortMatches(kept)
	}
	return kept
}

// ruleMask masks span with the mask of the rule named name. Rule names are
// unique.
func ruleMask(name, span string) string {
	for _, rs := range [][]rule{rules, maskOnlyRules} {
		for i := range rs {
			if rs[i].name == name {
				return rs[i].mask(span)
			}
		}
	}
	return maskKeepEnds(span, 0, 4)
}

// unescapeWhitespace returns text with each "\n", "\r", and "\t" escape
// replaced by a space and a newline, so offsets into the copy are offsets into
// text. An escaped backslash ("\\") is skipped, so "\\n" stays a backslash and
// a letter. ok is false when text has no such escape.
func unescapeWhitespace(text string) (string, bool) {
	var b []byte
	for i := 0; i+1 < len(text); i++ {
		if text[i] != '\\' {
			continue
		}
		switch text[i+1] {
		case 'n', 'r', 't':
			if b == nil {
				b = []byte(text)
			}
			b[i], b[i+1] = ' ', '\n'
		}
		i++
	}
	if b == nil {
		return "", false
	}
	return string(b), true
}

func isAssetReferencePath(text string, m Match) bool {
	const scheme = "asset:"
	if m.Start < len(scheme) || text[m.Start-len(scheme):m.Start] != scheme {
		return false
	}
	digest, ok := strings.CutPrefix(text[m.Start:m.End], "//")
	if !ok || len(digest) != 64 {
		return false
	}
	for i := range len(digest) {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// redactSpans masks the secret spans raw within text and returns the result.
// raw must be the matches for text (offsets relative to text), sorted by Start
// ascending then End descending — the order scanRaw produces. Overlapping spans
// are merged into one generically-masked region; a lone span uses its rule's
// mask. Callers that scanned a larger string and want to redact a slice must
// first translate offsets to be slice-relative (see RedactWindow); this avoids
// re-scanning the slice, which would drop grouped-rule secrets whose anchoring
// context lies outside the slice.
// RedactTagged is Redact for text into which another program put tags, such as
// search highlights. tags holds the byte ranges of the tags, in order. A tag can
// split a secret, but the text can also contain one of its own beside a secret,
// so it searches every stretch between two tags. When a tag stands inside a
// secret, all tags are left out of the result.
func RedactTagged(text string, tags [][]int) string {
	var plain strings.Builder
	cuts := []int{0} // where each piece between tags starts in the plain text
	prev := 0
	for _, tag := range tags {
		plain.WriteString(text[prev:tag[0]])
		cuts = append(cuts, plain.Len())
		prev = tag[1]
	}
	plain.WriteString(text[prev:])
	all := plain.String()
	var spans []Match
	ends := append(slices.Clone(cuts[1:]), len(all))
	for i, start := range cuts {
		for _, end := range ends[i:] {
			for _, m := range maskableSpans(all[start:end], false) {
				m.Start, m.End = m.Start+start, m.End+start
				spans = append(spans, m)
			}
		}
	}
	sortMatches(spans)
	for _, m := range spans {
		if slices.ContainsFunc(cuts, func(cut int) bool { return m.Start < cut && cut < m.End }) {
			return redactSpans(all, spans)
		}
	}
	var out strings.Builder
	for i, start := range cuts {
		end := len(all)
		if i+1 < len(cuts) {
			end = cuts[i+1]
		}
		var inside []Match
		for _, m := range spans {
			if m.Start >= start && m.End <= end {
				m.Start, m.End = m.Start-start, m.End-start
				inside = append(inside, m)
			}
		}
		out.WriteString(redactSpans(all[start:end], inside))
		if i < len(tags) {
			out.WriteString(text[tags[i][0]:tags[i][1]])
		}
	}
	return out.String()
}

func redactSpans(text string, raw []Match) string {
	if len(raw) == 0 {
		return text
	}
	type masked struct {
		start, end int
		rep        string
	}
	spans := make([]masked, 0, len(raw))
	for _, m := range raw {
		n := len(spans)
		if n > 0 && m.Start < spans[n-1].end {
			if m.End > spans[n-1].end {
				// Span grew: use a generic mask covering the merged region.
				spans[n-1].end = m.End
				spans[n-1].rep = maskKeepEnds(stripANSIText(text[spans[n-1].start:spans[n-1].end]), 0, 4)
			}
			// Span contained within existing: keep existing rep intact.
			continue
		}
		spans = append(spans, masked{m.Start, m.End, m.Redacted})
	}
	var b strings.Builder
	prev := 0
	for _, s := range spans {
		b.WriteString(text[prev:s.start])
		b.WriteString(s.rep)
		prev = s.end
	}
	b.WriteString(text[prev:])
	return b.String()
}

// RedactWindow returns full[lo:hi] with every secret-shaped span overlapping
// that window masked. Unlike redacting the substring full[lo:hi] directly, it
// recognizes secrets that extend past the window edges (e.g. a private-key
// block whose END line falls outside the window): it scans the full text and
// widens the window to fully cover any secret it straddles, then masks those
// spans by their precomputed offsets. Masking precomputed spans — rather than
// re-scanning the (possibly widened) slice — is what makes grouped rules safe:
// the basic-auth password and high-entropy-assignment value are reported as
// capture groups whose anchoring context ("scheme://user:", "key=") sits before
// the span, so a re-scan of a slice starting inside the secret would fail to
// match and leak it. lo/hi are byte offsets, clamped to full and assumed
// rune-aligned (callers pass snippetBounds output; secret spans are
// rune-aligned because they come from regex matches over valid UTF-8).
func RedactWindow(full string, lo, hi int) string {
	if lo < 0 {
		lo = 0
	}
	if hi > len(full) {
		hi = len(full)
	}
	if lo >= hi {
		return ""
	}
	raw := maskableSpans(full, false)
	lo, hi = expandToCoverSecrets(raw, lo, hi)
	// expandToCoverSecrets guarantees every span overlapping the window is now
	// fully inside it; translate those spans to slice-relative offsets and mask
	// them directly, preserving each rule's mask without re-detecting.
	var windowed []Match
	for _, m := range raw {
		if m.Start >= lo && m.End <= hi {
			m.Start -= lo
			m.End -= lo
			windowed = append(windowed, m)
		}
	}
	return redactSpans(full[lo:hi], windowed)
}

// expandToCoverSecrets widens [lo,hi) until no secret span straddles an edge:
// any span overlapping the window is brought fully inside. It iterates to a
// fixpoint because widening can pull in a further span; this terminates since
// each step strictly grows a bounded window over a finite span set.
func expandToCoverSecrets(spans []Match, lo, hi int) (int, int) {
	for {
		grew := false
		for _, m := range spans {
			if m.Start < hi && lo < m.End { // overlaps the window
				if m.Start < lo {
					lo, grew = m.Start, true
				}
				if m.End > hi {
					hi, grew = m.End, true
				}
			}
		}
		if !grew {
			return lo, hi
		}
	}
}

// maskKeepEnds keeps the first `prefix` and last `suffix` runes of s,
// replacing the middle with an ellipsis. Strings too short to keep both
// ends are fully masked with bullets so nothing leaks.
func maskKeepEnds(s string, prefix, suffix int) string {
	r := []rune(s)
	if len(r) <= prefix+suffix {
		return strings.Repeat("•", len(r))
	}
	return string(r[:prefix]) + "…" + string(r[len(r)-suffix:])
}
