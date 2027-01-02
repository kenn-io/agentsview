package friction

import (
	"cmp"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/stringutil"
)

// TruncatedMarker is jilog's suffix.
const TruncatedMarker = " … [truncated]"

// TruncateRunes keeps at most n runes and adds no ellipsis.
func TruncateRunes(s string, n int) string {
	return stringutil.TruncateRunes(s, n, "")
}

// TruncateWithMarker keeps at most n runes and appends the marker only
// when text was removed.
func TruncateWithMarker(s string, n int) string {
	return stringutil.TruncateRunes(s, n, TruncatedMarker)
}

// CutByDetector reports whether a detector of kind k marked text as cut to its
// length limit. It returns text without the truncation marker; a caller
// that changes the text appends TruncatedMarker again. Workarounds saved
// before friction-v9 were cut to the limit without the marker.
func CutByDetector(k Kind, text string) (string, bool) {
	if k != KindError && k != KindWorkaround {
		return text, false
	}
	head := strings.TrimSuffix(text, TruncatedMarker)
	return head, head != text || k == KindWorkaround && utf8.RuneCountInString(text) >= workaroundContextRunes
}

// RedactText redacts stored friction text, also masking any partial secret cut
// off at a detector's truncation limit (such as legacy v11 findings cut at 500
// or 200 runes before masking).
func RedactText(kind Kind, text string) string {
	redacted, _ := redactTextWithTruncated(kind, text)
	return redacted
}

// TextTruncated reports whether text carries TruncatedMarker or reaches kind's
// detector truncation limit (500 runes for errors, 200 for workarounds and
// frustration).
func TextTruncated(kind Kind, text string) bool {
	if strings.HasSuffix(text, TruncatedMarker) {
		return true
	}
	return (kind == KindError && utf8.RuneCountInString(text) >= MaxErrorMessageLength) ||
		(kind == KindWorkaround && utf8.RuneCountInString(text) >= workaroundContextRunes) ||
		(kind == KindFrustration && utf8.RuneCountInString(text) >= frustrationTextRunes)
}

func redactTextWithTruncated(kind Kind, text string) (string, bool) {
	if head, ok := strings.CutSuffix(text, TruncatedMarker); ok {
		return secrets.RedactTruncated(head) + TruncatedMarker, true
	}
	if TextTruncated(kind, text) {
		return secrets.RedactTruncated(text), true
	}
	return secrets.Redact(text), false
}

func redactTruncatedText(s string) string {
	if head, ok := strings.CutSuffix(s, TruncatedMarker); ok {
		return secrets.RedactTruncated(head) + TruncatedMarker
	}
	return secrets.RedactTruncated(s)
}

func maskDisplayText(kind Kind, raw string, truncatedHint bool) (rawSanitized, maskedInner, redactedSanitized string, truncated bool) {
	rawSanitized = SanitizeDisplay(raw)
	redactedRaw, truncated := redactTextWithTruncated(kind, raw)
	if truncatedHint && !truncated {
		redactedRaw = redactTruncatedText(redactedRaw)
		truncated = true
	}
	maskedInner = SanitizeDisplay(redactedRaw)
	if maskedInner != redactedRaw {
		if truncated {
			maskedInner = redactTruncatedText(maskedInner)
		} else {
			maskedInner = secrets.Redact(maskedInner)
		}
	}
	redactedSanitized = redactedRaw
	if truncated || rawSanitized != raw {
		redactedSanitized = secrets.Redact(rawSanitized)
	}
	return rawSanitized, maskedInner, redactedSanitized, truncated
}

func maskDisplaySubject(raw string) (rawSanitized, maskedInner string) {
	rawSanitized = SanitizeDisplay(raw)
	redacted := secrets.Redact(raw)
	maskedInner = SanitizeDisplay(redacted)
	if maskedInner != redacted {
		maskedInner = secrets.Redact(maskedInner)
	}
	return rawSanitized, maskedInner
}

// RedactTitle redacts a stored friction title, also masking a partial secret
// cut off at the 80-rune titleContextRunes limit (for example in a legacy
// pattern row whose source finding is no longer present). Structural
// session-ID prefixes (such as "[friction/correction] codex:<uuid>: ") are
// preserved so provider-prefixed session IDs are not mistaken for key:value
// credentials.
func RedactTitle(title string) string {
	if prefix, node, body, ok := splitSessionTitlePrefix(title); ok {
		if body == "" {
			return prefix
		}
		return prefix + redactTitleBody(node, body)
	}
	if head, ok := strings.CutSuffix(title, TruncatedMarker); ok {
		return secrets.RedactTruncated(head) + TruncatedMarker
	}
	if _, body, ok := strings.Cut(title, ": "); ok && utf8.RuneCountInString(body) >= titleContextRunes {
		return secrets.RedactTruncated(title)
	}
	return secrets.Redact(title)
}

func splitSessionTitlePrefix(title string) (prefix, node, body string, ok bool) {
	if rest, found := strings.CutPrefix(title, "[friction/interruption] "); found && isProviderSessionID(rest) {
		return title, "", "", true
	}
	for _, tag := range [...]string{
		"[friction/correction] ",
		"[friction/frustration] ",
		"[friction/pattern] ",
		"[friction/deferral] ",
	} {
		rest, found := strings.CutPrefix(title, tag)
		if !found {
			continue
		}
		if id, tail, hasBody := strings.Cut(rest, ": "); hasBody {
			if !isProviderSessionID(id) {
				return "", "", "", false
			}
			// Keep the trailing 12-hex UUID node so redacting the body
			// preserves the same "<word>: <body...>" assignment boundary as
			// full-title redaction without touching the session ID itself.
			return title[:len(tag)+len(id)+2], id[len(id)-12:], tail, true
		}
		if isProviderSessionID(rest) {
			return title, "", "", true
		}
		return "", "", "", false
	}
	return "", "", "", false
}

func isProviderSessionID(id string) bool {
	if before, after, ok := strings.Cut(id, "~"); ok {
		if !isMachinePrefix(before) {
			return false
		}
		id = after
	}
	for _, def := range parser.Registry {
		if def.IDPrefix != "" && strings.HasPrefix(id, def.IDPrefix) {
			return isUUID(id[len(def.IDPrefix):])
		}
	}
	return false
}

func isMachinePrefix(s string) bool {
	if s == "" || secrets.Redact(s) != s {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isWord := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isWord && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range 36 {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func redactTitleBody(node, body string) string {
	ctxPrefix := node + ": "
	var masked string
	switch {
	case strings.HasSuffix(body, TruncatedMarker):
		head := strings.TrimSuffix(body, TruncatedMarker)
		masked = secrets.RedactTruncated(ctxPrefix+head) + TruncatedMarker
	case utf8.RuneCountInString(body) >= titleContextRunes:
		masked = secrets.RedactTruncated(ctxPrefix + body)
	default:
		masked = secrets.Redact(ctxPrefix + body)
	}
	return strings.TrimPrefix(masked, ctxPrefix)
}

// RedactMarkdown redacts a rendered Friction Log Markdown document, including
// any partial secret standing immediately before a TruncatedMarker or at the
// end of a 200-rune legacy Frustration or Workaround line.
func RedactMarkdown(md string) string {
	return RedactMarkdownWithSignals(md, nil)
}

// RedactMarkdownWithSignals redacts a stored Friction Log Markdown document
// while keeping the stored Markdown as the source of truth. For each bullet
// line in a text-bearing section that matches the corresponding frozen
// snapshot signal, it masks the signal's original text before display
// sanitization so flattened multiline private keys and shortened 200-rune
// entries are redacted without altering surrounding lines or dropping stored
// content when a snapshot is empty or from an older format.
func RedactMarkdownWithSignals(md string, signals []Signal) string {
	idx := buildMarkdownRedactionIndex(signals)
	lines := strings.Split(md, "\n")
	var section string
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = strings.TrimSpace(line)
			continue
		}
		if strings.HasPrefix(line, "- ") {
			if b, ok := parseMarkdownBullet(line, section); ok {
				var oldRedacted string
				var hasOldRedacted bool
				if idx != nil {
					var replaced string
					var matched bool
					replaced, oldRedacted, hasOldRedacted, matched = redactMarkdownLineFromSnapshot(line, b, idx)
					if matched {
						lines[i] = replaced
						continue
					}
				}
				if replaced, changed := redactParsedMarkdownBullet(line, b, oldRedacted, hasOldRedacted); changed {
					lines[i] = replaced
				}
				continue
			}
		}
		if strings.Contains(line, TruncatedMarker) {
			parts := strings.Split(line, TruncatedMarker)
			for j := range len(parts) - 1 {
				parts[j] = secrets.RedactTruncated(parts[j])
			}
			line = strings.Join(parts, TruncatedMarker)
		}
		switch section {
		case "## Frustration":
			line = redactTruncatedMarkdownCodeSpan(line, " — ", frustrationTextRunes)
		case "## Workarounds":
			line = redactTruncatedMarkdownCodeSpan(line, ": ", workaroundContextRunes)
		}
		lines[i] = line
	}
	return secrets.Redact(strings.Join(lines, "\n"))
}

// redactParsedMarkdownBullet masks a parsed bullet's subject and trailing code
// span inner text directly without surrounding backticks so flag-style secrets
// such as `--password <secret>` are not shielded by leading backtick fences
// when no snapshot signal matched.
func redactParsedMarkdownBullet(
	line string,
	b parsedMarkdownBullet,
	oldRedacted string,
	hasOldRedacted bool,
) (string, bool) {
	var maskedInner string
	switch {
	case strings.Contains(b.oldInner, TruncatedMarker):
		parts := strings.Split(b.oldInner, TruncatedMarker)
		for j := range len(parts) - 1 {
			parts[j] = secrets.RedactTruncated(parts[j])
		}
		parts[len(parts)-1] = secrets.Redact(parts[len(parts)-1])
		maskedInner = strings.Join(parts, TruncatedMarker)
	case (b.kind == KindFrustration && utf8.RuneCountInString(b.oldInner) >= frustrationTextRunes) ||
		(b.kind == KindWorkaround && utf8.RuneCountInString(b.oldInner) >= workaroundContextRunes) ||
		(b.kind == KindError && utf8.RuneCountInString(b.oldInner) >= MaxErrorMessageLength):
		maskedInner = secrets.RedactTruncated(b.oldInner)
	case hasOldRedacted:
		maskedInner = oldRedacted
	default:
		maskedInner = secrets.Redact(b.oldInner)
	}
	maskedSubj := secrets.Redact(b.subjInner)
	if maskedInner == b.oldInner && maskedSubj == b.subjInner {
		return "", false
	}
	textSpan := line[b.spanStart : len(line)-len(b.suffix)]
	if maskedInner != b.oldInner {
		textSpan = wrapCodeSpan(maskedInner)
	}
	if maskedSubj != b.subjInner {
		return line[:b.subjStart] + wrapCodeSpan(maskedSubj) + line[b.subjEnd:b.spanStart] + textSpan + b.suffix, true
	}
	return line[:b.spanStart] + textSpan + b.suffix, true
}

type markdownTextKey struct {
	kind      Kind
	raw       string
	truncated bool
}

type markdownRedactedText struct {
	rawSanitized      string
	maskedInner       string
	redactedSanitized string
	legacyPartial     string
	replacement       string
	truncated         bool
}

type markdownSubjectInfo struct {
	rawInner      string
	maskedInner   string
	legacyPartial string
	maskedSpan    string
}

type markdownSubjectKey struct {
	kind    Kind
	subject string
}

type markdownSubjectMeta struct {
	minOrder     int
	hasTruncated bool
}

type markdownSignalKey struct {
	kind    Kind
	subject string
	text    string
}

type markdownSignalEntry struct {
	order         int
	truncated     bool
	maskedSubject string
	maskedInner   string
	replacement   string
}

type markdownRedactionIndex struct {
	exact            map[markdownSignalKey][]markdownSignalEntry
	redacted         map[markdownSignalKey][]markdownSignalEntry
	subjectMeta      map[markdownSubjectKey]markdownSubjectMeta
	hasSecretSubject map[Kind]bool
}

func signalMarkdownTarget(sig Signal) (kind Kind, subject, raw string, ok bool) {
	switch sig.Kind {
	case KindDiagnostic:
		return KindDiagnostic, sig.Label, sig.Text, sig.Label != "" && sig.Text != ""
	case KindWorkaround:
		raw = cmp.Or(sig.Evidence, sig.Text)
		return KindWorkaround, sig.SubjectID, raw, sig.SubjectID != "" && raw != ""
	case KindPattern:
		return KindPattern, sig.SubjectID, sig.Evidence, sig.SubjectID != "" && sig.Evidence != ""
	case KindCorrection, KindError, KindFrustration:
		return sig.Kind, sig.SubjectID, sig.Text, sig.SubjectID != "" && sig.Text != ""
	default:
		return "", "", "", false
	}
}

// buildMarkdownRedactionIndex precomputes each distinct signal's raw, sanitized,
// and redacted display forms once and indexes signals by (kind, subject, text)
// for linear-time bullet lookups.
func buildMarkdownRedactionIndex(signals []Signal) *markdownRedactionIndex {
	if len(signals) == 0 {
		return nil
	}
	textCache := make(map[markdownTextKey]markdownRedactedText, len(signals))
	subjectCache := make(map[string]markdownSubjectInfo)
	var idx *markdownRedactionIndex

	for order, sig := range signals {
		kind, rawSubject, raw, ok := signalMarkdownTarget(sig)
		if !ok {
			continue
		}
		subjInfo, hasSubj := subjectCache[rawSubject]
		if !hasSubj {
			rawInner, maskedInner := maskDisplaySubject(rawSubject)
			subjInfo = markdownSubjectInfo{
				rawInner:      rawInner,
				maskedInner:   maskedInner,
				legacyPartial: legacyPartialMask(rawInner, maskedInner),
				maskedSpan:    wrapCodeSpan(maskedInner),
			}
			subjectCache[rawSubject] = subjInfo
		}
		if subjInfo.maskedSpan == "" {
			continue
		}
		tk := markdownTextKey{kind: kind, raw: raw, truncated: sig.Truncated}
		info, cached := textCache[tk]
		if !cached {
			rawSanitized, maskedInner, redactedSanitized, truncated := maskDisplayText(kind, raw, sig.Truncated)
			info = markdownRedactedText{
				rawSanitized:      rawSanitized,
				maskedInner:       maskedInner,
				redactedSanitized: redactedSanitized,
				legacyPartial:     legacyPartialMask(rawSanitized, redactedSanitized),
				replacement:       wrapCodeSpan(maskedInner),
				truncated:         truncated,
			}
			textCache[tk] = info
		}
		if idx == nil {
			idx = &markdownRedactionIndex{
				exact:            make(map[markdownSignalKey][]markdownSignalEntry, len(signals)),
				redacted:         make(map[markdownSignalKey][]markdownSignalEntry, len(signals)),
				subjectMeta:      make(map[markdownSubjectKey]markdownSubjectMeta),
				hasSecretSubject: make(map[Kind]bool),
			}
		}
		entry := markdownSignalEntry{
			order:         order,
			truncated:     info.truncated,
			maskedSubject: subjInfo.maskedSpan,
			maskedInner:   info.maskedInner,
			replacement:   info.replacement,
		}
		indexMarkdownSignal(idx, kind, subjInfo.maskedInner, info, entry)
		if subjInfo.rawInner != subjInfo.maskedInner {
			idx.hasSecretSubject[kind] = true
			indexMarkdownSignal(idx, kind, subjInfo.rawInner, info, entry)
		}
		if subjInfo.legacyPartial != "" {
			indexMarkdownSignal(idx, kind, subjInfo.legacyPartial, info, entry)
		}
	}
	return idx
}

func indexMarkdownSignal(
	idx *markdownRedactionIndex,
	kind Kind,
	subjInner string,
	info markdownRedactedText,
	entry markdownSignalEntry,
) {
	appendMarkdownSignalEntry(idx.exact, markdownSignalKey{kind: kind, subject: subjInner, text: info.rawSanitized}, entry)
	appendMarkdownSignalEntry(idx.redacted, markdownSignalKey{kind: kind, subject: subjInner, text: info.redactedSanitized}, entry)
	if info.legacyPartial != "" {
		appendMarkdownSignalEntry(idx.redacted, markdownSignalKey{kind: kind, subject: subjInner, text: info.legacyPartial}, entry)
	}
	subjKey := markdownSubjectKey{kind: kind, subject: subjInner}
	meta, exists := idx.subjectMeta[subjKey]
	if !exists {
		meta = markdownSubjectMeta{minOrder: entry.order, hasTruncated: entry.truncated}
	} else if entry.truncated {
		meta.hasTruncated = true
	}
	idx.subjectMeta[subjKey] = meta
}

func betterMarkdownEntry(cand, best markdownSignalEntry) bool {
	if cand.truncated != best.truncated {
		return cand.truncated
	}
	return cand.order < best.order
}

// appendMarkdownSignalEntry keeps at most the two highest-priority entries
// with distinct (maskedSubject, maskedInner) pairs per key. Because
// lookupMarkdownSignalEntry only skips an entry when both fields match the
// stored bullet, a third entry can never be reached and insertion stays O(1).
func appendMarkdownSignalEntry(
	m map[markdownSignalKey][]markdownSignalEntry,
	key markdownSignalKey,
	entry markdownSignalEntry,
) {
	entries := m[key]
	switch len(entries) {
	case 0:
		m[key] = []markdownSignalEntry{entry}
	case 1:
		same := entries[0].maskedInner == entry.maskedInner && entries[0].maskedSubject == entry.maskedSubject
		if same {
			if betterMarkdownEntry(entry, entries[0]) {
				entries[0] = entry
			}
			return
		}
		if betterMarkdownEntry(entry, entries[0]) {
			m[key] = []markdownSignalEntry{entry, entries[0]}
		} else {
			m[key] = append(entries, entry)
		}
	default:
		if !betterMarkdownEntry(entry, entries[1]) {
			return
		}
		same0 := entries[0].maskedInner == entry.maskedInner && entries[0].maskedSubject == entry.maskedSubject
		if betterMarkdownEntry(entry, entries[0]) {
			if same0 {
				entries[0] = entry
			} else {
				entries[1] = entries[0]
				entries[0] = entry
			}
			return
		}
		if !same0 {
			entries[1] = entry
		}
	}
}

func redactMarkdownLineFromSnapshot(
	line string,
	b parsedMarkdownBullet,
	idx *markdownRedactionIndex,
) (replaced, oldRedacted string, hasOldRedacted, matched bool) {
	subjLookup := b.subjInner
	subjKey := markdownSubjectKey{kind: b.kind, subject: subjLookup}
	meta, hasSubject := idx.subjectMeta[subjKey]
	if !hasSubject && idx.hasSecretSubject[b.kind] {
		subjLookup = secrets.Redact(b.subjInner)
		subjKey = markdownSubjectKey{kind: b.kind, subject: subjLookup}
		meta, hasSubject = idx.subjectMeta[subjKey]
	}
	if !hasSubject {
		return "", "", false, false
	}
	best, found := lookupMarkdownSignalEntry(
		idx.exact,
		markdownSignalKey{kind: b.kind, subject: subjLookup, text: b.oldInner},
		b.subjCode,
		b.oldInner,
	)
	if !found || (!best.truncated && meta.hasTruncated) || meta.minOrder < best.order {
		oldRedacted = secrets.Redact(b.oldInner)
		hasOldRedacted = true
		if cand, okRedacted := lookupMarkdownSignalEntry(
			idx.redacted,
			markdownSignalKey{kind: b.kind, subject: subjLookup, text: oldRedacted},
			b.subjCode,
			b.oldInner,
		); okRedacted && (!found || betterMarkdownEntry(cand, best)) {
			best, found = cand, true
		}
	}
	if !found {
		return "", oldRedacted, hasOldRedacted, false
	}
	if best.maskedSubject != b.subjCode {
		return line[:b.subjStart] + best.maskedSubject + line[b.subjEnd:b.spanStart] + best.replacement + b.suffix, oldRedacted, hasOldRedacted, true
	}
	return line[:b.spanStart] + best.replacement + b.suffix, oldRedacted, hasOldRedacted, true
}

// legacyPartialMask derives the exact historical v11 partial mask for a
// sanitized signal containing a compound credential spanning '.' or ':' (for
// example "token=R7kwLpzO1mtz3XqjN80vZLwt.<secret>" -> "token=…ZLwt.<secret>").
// Older rules stopped before '.' or ':', leaving later segments unmasked and
// prefixed with '…' so plain secrets.Redact skips them on read. Returns ""
// when no distinct partial mask applies.
func legacyPartialMask(rawSanitized, redactedSanitized string) string {
	if rawSanitized == redactedSanitized || !strings.ContainsAny(rawSanitized, ".:") {
		return ""
	}
	matches := secrets.Scan(rawSanitized)
	var b strings.Builder
	prevEnd := 0
	changed := false
	for _, m := range matches {
		if m.Start < prevEnd || m.End > len(rawSanitized) {
			continue
		}
		if !precededByLegacyAssignment(rawSanitized, m.Start) {
			continue
		}
		val := rawSanitized[m.Start:m.End]
		sepIdx := strings.IndexAny(val, ".:")
		if sepIdx <= 0 {
			continue
		}
		head := rawSanitized[prevEnd : m.Start+sepIdx]
		redactedHead := secrets.Redact(head)
		if redactedHead == head {
			continue
		}
		if !changed {
			b.Grow(len(rawSanitized))
			changed = true
		}
		b.WriteString(redactedHead)
		b.WriteString(rawSanitized[m.Start+sepIdx : m.End])
		prevEnd = m.End
	}
	if !changed {
		return ""
	}
	b.WriteString(rawSanitized[prevEnd:])
	partial := secrets.Redact(b.String())
	if partial == rawSanitized || partial == redactedSanitized {
		return ""
	}
	return partial
}

// precededByLegacyAssignment reports whether s[pos:] starts a value matched by
// v11's assignmentRe: either an unquoted identifier starting with an ASCII
// letter ([A-Za-z][A-Za-z0-9_]{2,}) before '=' or ':', or a quoted JSON member
// before ':'. This excludes v12-only forms such as CLI flags ("--token ...")
// and underscore-prefixed keys ("_authToken=...").
func precededByLegacyAssignment(s string, pos int) bool {
	i := pos
	hasOpenQuote := false
	escapedOpenQuote := false
	if i > 0 && (s[i-1] == '"' || s[i-1] == '\'') {
		hasOpenQuote = true
		i--
		for i > 0 && s[i-1] == '\\' {
			escapedOpenQuote = true
			i--
		}
	}
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	if i == 0 || (s[i-1] != '=' && s[i-1] != ':') {
		return false
	}
	sep := s[i-1]
	i--
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	if i == 0 {
		return false
	}
	if sep == ':' && hasOpenQuote && (s[i-1] == '"' || s[i-1] == '\'') {
		return true
	}
	if escapedOpenQuote {
		return false
	}
	end := i
	for i > 0 && isASCIIWordByte(s[i-1]) {
		i--
	}
	if end-i < 3 {
		return false
	}
	c := s[i]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// lookupMarkdownSignalEntry returns the first entry for key whose masked output
// differs from the stored bullet. Already-masked bullets are never matched so
// they cannot shadow or alter a stored line.
func lookupMarkdownSignalEntry(
	m map[markdownSignalKey][]markdownSignalEntry,
	key markdownSignalKey,
	subjCode, oldInner string,
) (markdownSignalEntry, bool) {
	for _, entry := range m[key] {
		if oldInner != entry.maskedInner || subjCode != entry.maskedSubject {
			return entry, true
		}
	}
	return markdownSignalEntry{}, false
}

type parsedMarkdownBullet struct {
	kind      Kind
	subjCode  string
	subjInner string
	subjStart int
	subjEnd   int
	spanStart int
	oldInner  string
	suffix    string
}

// parseMarkdownBullet extracts the section kind, encoded subject/source code
// span and offsets, trailing text code span offset and unwrapped inner text,
// and optional trailing suffix (such as " x3" on Diagnostics lines) in a single
// pass over line.
func parseMarkdownBullet(line, section string) (parsedMarkdownBullet, bool) {
	if !strings.HasPrefix(line, "- ") {
		return parsedMarkdownBullet{}, false
	}
	if section == "## Diagnostics" {
		body, countSuffix, hasCount := splitDiagnosticCountSuffix(line)
		if !hasCount {
			return parsedMarkdownBullet{}, false
		}
		sourceSpan, sourceInner, rest, hasSource := consumeCodeSpan(body[2:])
		if !hasSource || !strings.HasPrefix(rest, ": ") {
			return parsedMarkdownBullet{}, false
		}
		msgSpan := rest[2:]
		_, inner, tail, hasMsg := consumeCodeSpan(msgSpan)
		if !hasMsg || tail != "" {
			return parsedMarkdownBullet{}, false
		}
		return parsedMarkdownBullet{
			kind:      KindDiagnostic,
			subjCode:  sourceSpan,
			subjInner: sourceInner,
			subjStart: 2,
			subjEnd:   2 + len(sourceSpan),
			spanStart: len(body) - len(msgSpan),
			oldInner:  inner,
			suffix:    countSuffix,
		}, true
	}
	var kind Kind
	switch section {
	case "## Corrections":
		kind = KindCorrection
	case "## Errors":
		kind = KindError
	case "## Workarounds":
		kind = KindWorkaround
	case "## Patterns":
		kind = KindPattern
	case "## Frustration":
		kind = KindFrustration
	default:
		return parsedMarkdownBullet{}, false
	}
	pos := 2
	for pos < len(line) && line[pos] == '`' {
		tokStart := pos
		tokSpan, tokInner, rest, hasTok := consumeCodeSpan(line[pos:])
		if !hasTok {
			return parsedMarkdownBullet{}, false
		}
		pos += len(tokSpan)
		if spanStart, matched := bulletTextSpanStart(kind, pos, rest); matched {
			_, inner, tail, hasText := consumeCodeSpan(line[spanStart:])
			if !hasText || tail != "" {
				return parsedMarkdownBullet{}, false
			}
			return parsedMarkdownBullet{
				kind:      kind,
				subjCode:  tokSpan,
				subjInner: tokInner,
				subjStart: tokStart,
				subjEnd:   pos,
				spanStart: spanStart,
				oldInner:  inner,
			}, true
		}
		if !strings.HasPrefix(rest, " ") {
			return parsedMarkdownBullet{}, false
		}
		pos++
	}
	return parsedMarkdownBullet{}, false
}

func bulletTextSpanStart(kind Kind, pos int, rest string) (int, bool) {
	switch kind {
	case KindCorrection, KindFrustration:
		if strings.HasPrefix(rest, " — ") {
			return pos + len(" — "), true
		}
		return 0, false
	case KindError:
		return middleSpanTextStart(pos, rest, " / ")
	case KindWorkaround:
		return middleSpanTextStart(pos, rest, " pattern=")
	case KindPattern:
		return middleSpanTextStart(pos, rest, " kind=")
	default:
		return 0, false
	}
}

func middleSpanTextStart(pos int, rest, lead string) (int, bool) {
	if !strings.HasPrefix(rest, lead) {
		return 0, false
	}
	after := rest[len(lead):]
	offset := pos + len(lead)
	if strings.HasPrefix(after, ": ") {
		return offset + len(": "), true
	}
	midSpan, _, afterMid, ok := consumeCodeSpan(after)
	if !ok || !strings.HasPrefix(afterMid, ": ") {
		return 0, false
	}
	return offset + len(midSpan) + len(": "), true
}

// splitDiagnosticCountSuffix splits a Diagnostics bullet line ending in
// " x<digits>" into the portion before the suffix and the suffix itself.
func splitDiagnosticCountSuffix(line string) (string, string, bool) {
	i := len(line)
	for i > 0 && line[i-1] >= '0' && line[i-1] <= '9' {
		i--
	}
	if i == len(line) || i < 2 || line[i-2] != ' ' || line[i-1] != 'x' {
		return "", "", false
	}
	return line[:i-2], line[i-2:], true
}

// consumeCodeSpan parses one backtick-fenced code span at the start of s,
// returning the raw span, its unwrapped inner text, and any trailing bytes.
func consumeCodeSpan(s string) (span, inner, rest string, ok bool) {
	if len(s) < 2 || s[0] != '`' {
		return "", "", "", false
	}
	n := 0
	for n < len(s) && s[n] == '`' {
		n++
	}
	for i := n; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == n {
			rawInner := s[n:i]
			if len(rawInner) >= 2 && rawInner[0] == ' ' && rawInner[len(rawInner)-1] == ' ' && strings.Trim(rawInner, " ") != "" {
				rawInner = rawInner[1 : len(rawInner)-1]
			}
			return s[:j], rawInner, s[j:], true
		}
		i = j
	}
	return "", "", "", false
}

// redactTruncatedMarkdownCodeSpan masks a partial credential at the end of the
// trailing backtick-fenced code span on a Friction Log bullet line when that
// span reached the detector's truncation limit.
func redactTruncatedMarkdownCodeSpan(line, sep string, minRunes int) string {
	if !strings.HasPrefix(line, "- ") || !strings.HasSuffix(line, "`") {
		return line
	}
	closeStart := len(line)
	for closeStart > 0 && line[closeStart-1] == '`' {
		closeStart--
	}
	fence := line[closeStart:]
	sepIdx := strings.Index(line[:closeStart], sep+fence)
	if sepIdx < 0 {
		return line
	}
	contentStart := sepIdx + len(sep) + len(fence)
	if contentStart >= closeStart {
		return line
	}
	inner := line[contentStart:closeStart]
	padded := len(inner) >= 2 && inner[0] == ' ' && inner[len(inner)-1] == ' '
	body := inner
	if padded {
		body = inner[1 : len(inner)-1]
	}
	if utf8.RuneCountInString(body) < minRunes {
		return line
	}
	masked := secrets.RedactTruncated(body)
	if masked == body {
		return line
	}
	if padded {
		masked = " " + masked + " "
	}
	return line[:contentStart] + masked + fence
}

// PythonRepr approximates Python repr() for a string: single quotes;
// backslash, quote, newline, carriage return, and tab escaped; other
// runes below 0x20 as \xHH; everything else verbatim.
func PythonRepr(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\'':
			b.WriteString(`\'`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// SanitizeDisplay replaces Unicode control runes with spaces for one-line display.
func SanitizeDisplay(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		default:
			return r
		}
	}, s)
}
