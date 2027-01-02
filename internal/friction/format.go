package friction

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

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
	if head, ok := strings.CutSuffix(text, TruncatedMarker); ok {
		return secrets.RedactTruncated(head) + TruncatedMarker
	}
	if (kind == KindError && utf8.RuneCountInString(text) >= MaxErrorMessageLength) ||
		(kind == KindWorkaround && utf8.RuneCountInString(text) >= workaroundContextRunes) ||
		(kind == KindFrustration && utf8.RuneCountInString(text) >= frustrationTextRunes) {
		return secrets.RedactTruncated(text)
	}
	return secrets.Redact(text)
}

// RedactTitle redacts a stored friction title, also masking a partial secret
// cut off at the 80-rune titleContextRunes limit (for example in a legacy
// pattern row whose source finding is no longer present).
func RedactTitle(title string) string {
	if head, ok := strings.CutSuffix(title, TruncatedMarker); ok {
		return secrets.RedactTruncated(head) + TruncatedMarker
	}
	if _, body, ok := strings.Cut(title, ": "); ok && utf8.RuneCountInString(body) >= titleContextRunes {
		return secrets.RedactTruncated(title)
	}
	return secrets.Redact(title)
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
		if idx != nil && strings.HasPrefix(line, "- ") {
			if replaced, ok := redactMarkdownLineFromSnapshot(line, section, idx); ok {
				lines[i] = replaced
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

type markdownTextKey struct {
	kind Kind
	raw  string
}

type markdownRedactedText struct {
	rawSanitized      string
	maskedInner       string
	redactedSanitized string
	replacement       string
	changes           bool
}

type markdownSubjectKey struct {
	kind    Kind
	subject string
}

type markdownSignalKey struct {
	kind    Kind
	subject string
	text    string
}

type markdownSignalEntry struct {
	maskedInner string
	replacement string
}

type markdownRedactionIndex struct {
	exact       map[markdownSignalKey][]markdownSignalEntry
	redacted    map[markdownSignalKey][]markdownSignalEntry
	hasRedacted map[markdownSubjectKey]bool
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
// and redacted display forms once and indexes signals whose redaction changes
// display output by (kind, subject, text) for linear-time bullet lookups.
func buildMarkdownRedactionIndex(signals []Signal) *markdownRedactionIndex {
	if len(signals) == 0 {
		return nil
	}
	textCache := make(map[markdownTextKey]markdownRedactedText, len(signals))
	var subjectCache map[string]string
	var idx *markdownRedactionIndex

	for _, sig := range signals {
		kind, rawSubject, raw, ok := signalMarkdownTarget(sig)
		if !ok {
			continue
		}
		tk := markdownTextKey{kind: kind, raw: raw}
		info, cached := textCache[tk]
		if !cached {
			rawSanitized := SanitizeDisplay(raw)
			redactedRaw := RedactText(kind, raw)
			maskedInner := SanitizeDisplay(redactedRaw)
			if maskedInner != rawSanitized {
				finalInner := SanitizeDisplay(secrets.Redact(redactedRaw))
				info = markdownRedactedText{
					rawSanitized:      rawSanitized,
					maskedInner:       finalInner,
					redactedSanitized: secrets.Redact(rawSanitized),
					replacement:       wrapCodeSpan(finalInner),
					changes:           true,
				}
			}
			textCache[tk] = info
		}
		if !info.changes {
			continue
		}
		if subjectCache == nil {
			subjectCache = make(map[string]string)
		}
		subjCode, ok := subjectCache[rawSubject]
		if !ok {
			subjCode = code(rawSubject)
			subjectCache[rawSubject] = subjCode
		}
		if subjCode == "" {
			continue
		}
		if idx == nil {
			idx = &markdownRedactionIndex{
				exact:       make(map[markdownSignalKey][]markdownSignalEntry),
				redacted:    make(map[markdownSignalKey][]markdownSignalEntry),
				hasRedacted: make(map[markdownSubjectKey]bool),
			}
		}
		entry := markdownSignalEntry{
			maskedInner: info.maskedInner,
			replacement: info.replacement,
		}
		appendMarkdownSignalEntry(idx.exact, markdownSignalKey{kind: kind, subject: subjCode, text: info.rawSanitized}, entry)
		appendMarkdownSignalEntry(idx.redacted, markdownSignalKey{kind: kind, subject: subjCode, text: info.redactedSanitized}, entry)
		idx.hasRedacted[markdownSubjectKey{kind: kind, subject: subjCode}] = true
	}
	return idx
}

func appendMarkdownSignalEntry(
	m map[markdownSignalKey][]markdownSignalEntry,
	key markdownSignalKey,
	entry markdownSignalEntry,
) {
	if slices.Contains(m[key], entry) {
		return
	}
	m[key] = append(m[key], entry)
}

func redactMarkdownLineFromSnapshot(
	line, section string,
	idx *markdownRedactionIndex,
) (string, bool) {
	kind, subjCode, prefix, oldInner, suffix, ok := parseMarkdownBullet(line, section)
	if !ok {
		return "", false
	}
	if entry, found := lookupMarkdownSignalEntry(
		idx.exact,
		markdownSignalKey{kind: kind, subject: subjCode, text: oldInner},
		oldInner,
	); found {
		return prefix + entry.replacement + suffix, true
	}
	if !idx.hasRedacted[markdownSubjectKey{kind: kind, subject: subjCode}] {
		return "", false
	}
	oldRedacted := secrets.Redact(oldInner)
	if entry, found := lookupMarkdownSignalEntry(
		idx.redacted,
		markdownSignalKey{kind: kind, subject: subjCode, text: oldRedacted},
		oldInner,
	); found {
		return prefix + entry.replacement + suffix, true
	}
	return "", false
}

// lookupMarkdownSignalEntry returns the first entry for key whose maskedInner
// differs from oldInner. Already-masked bullets are never matched so they
// cannot shadow or alter a stored line.
func lookupMarkdownSignalEntry(
	m map[markdownSignalKey][]markdownSignalEntry,
	key markdownSignalKey,
	oldInner string,
) (markdownSignalEntry, bool) {
	for _, entry := range m[key] {
		if oldInner != entry.maskedInner {
			return entry, true
		}
	}
	return markdownSignalEntry{}, false
}

// parseMarkdownBullet extracts the section kind, encoded subject/source code
// span, line prefix before the trailing text code span, unwrapped inner text,
// and optional trailing suffix (such as " x3" on Diagnostics lines) in a single
// pass over line.
func parseMarkdownBullet(line, section string) (kind Kind, subjCode, prefix, oldInner, suffix string, ok bool) {
	if !strings.HasPrefix(line, "- ") {
		return "", "", "", "", "", false
	}
	if section == "## Diagnostics" {
		body, countSuffix, hasCount := splitDiagnosticCountSuffix(line)
		if !hasCount {
			return "", "", "", "", "", false
		}
		sourceSpan, _, rest, hasSource := consumeCodeSpan(body[2:])
		if !hasSource || !strings.HasPrefix(rest, ": ") {
			return "", "", "", "", "", false
		}
		msgSpan := rest[2:]
		_, inner, tail, hasMsg := consumeCodeSpan(msgSpan)
		if !hasMsg || tail != "" {
			return "", "", "", "", "", false
		}
		return KindDiagnostic, sourceSpan, body[:len(body)-len(msgSpan)], inner, countSuffix, true
	}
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
		return "", "", "", "", "", false
	}
	pos := 2
	for pos < len(line) && line[pos] == '`' {
		tokSpan, _, rest, hasTok := consumeCodeSpan(line[pos:])
		if !hasTok {
			return "", "", "", "", "", false
		}
		pos += len(tokSpan)
		if spanStart, matched := bulletTextSpanStart(kind, pos, rest); matched {
			_, inner, tail, hasText := consumeCodeSpan(line[spanStart:])
			if !hasText || tail != "" {
				return "", "", "", "", "", false
			}
			return kind, tokSpan, line[:spanStart], inner, "", true
		}
		if !strings.HasPrefix(rest, " ") {
			return "", "", "", "", "", false
		}
		pos++
	}
	return "", "", "", "", "", false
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
