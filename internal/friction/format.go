package friction

import (
	"cmp"
	"fmt"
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
	var groups map[Kind][]Signal
	var diagGroups []DiagnosticGroup
	if len(signals) > 0 {
		groups = groupByKind(signals)
		diagGroups = GroupDiagnostics(groups[KindDiagnostic])
	}
	indices := map[Kind]int{}
	lines := strings.Split(md, "\n")
	var section string
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = strings.TrimSpace(line)
			continue
		}
		if groups != nil && strings.HasPrefix(line, "- ") {
			if replaced, ok := redactMarkdownLineFromSnapshot(line, section, groups, diagGroups, indices); ok {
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

func redactMarkdownLineFromSnapshot(
	line, section string,
	groups map[Kind][]Signal,
	diagGroups []DiagnosticGroup,
	indices map[Kind]int,
) (string, bool) {
	if section == "## Diagnostics" {
		for j := indices[KindDiagnostic]; j < len(diagGroups); j++ {
			g := diagGroups[j]
			prefix := "- " + code(g.Source) + ": "
			suffix := fmt.Sprintf(" x%d", g.Count)
			if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, suffix) || len(line) <= len(prefix)+len(suffix) {
				continue
			}
			oldSpan := line[len(prefix) : len(line)-len(suffix)]
			oldInner, ok := unwrapCodeSpan(oldSpan)
			if !ok || !spanMatchesRaw(oldInner, SanitizeDisplay(g.Message)) {
				continue
			}
			indices[KindDiagnostic] = j + 1
			return prefix + code(RedactText(KindDiagnostic, g.Message)) + suffix, true
		}
		return "", false
	}
	var kind Kind
	var sep string
	switch section {
	case "## Corrections":
		kind, sep = KindCorrection, " — "
	case "## Errors":
		kind, sep = KindError, ": "
	case "## Workarounds":
		kind, sep = KindWorkaround, ": "
	case "## Patterns":
		kind, sep = KindPattern, ": "
	case "## Frustration":
		kind, sep = KindFrustration, " — "
	default:
		return "", false
	}
	if !strings.HasSuffix(line, "`") {
		return "", false
	}
	closeStart := len(line)
	for closeStart > 0 && line[closeStart-1] == '`' {
		closeStart--
	}
	fence := line[closeStart:]
	sigs := groups[kind]
	for j := indices[kind]; j < len(sigs); j++ {
		sig := sigs[j]
		subjCode := code(sig.SubjectID)
		if subjCode == "" {
			continue
		}
		subjIdx := strings.Index(line[:closeStart], subjCode)
		if subjIdx < 0 {
			continue
		}
		var raw string
		switch kind {
		case KindWorkaround:
			raw = cmp.Or(sig.Evidence, sig.Text)
		case KindPattern:
			raw = sig.Evidence
		default:
			raw = sig.Text
		}
		if raw == "" {
			continue
		}
		searchFrom := subjIdx + len(subjCode)
		if searchFrom >= closeStart {
			continue
		}
		rel := strings.Index(line[searchFrom:closeStart], sep+fence)
		if rel < 0 {
			continue
		}
		spanStart := searchFrom + rel + len(sep)
		oldInner, ok := unwrapCodeSpan(line[spanStart:])
		if !ok || !spanMatchesRaw(oldInner, SanitizeDisplay(raw)) {
			continue
		}
		indices[kind] = j + 1
		return line[:spanStart] + code(RedactText(sig.Kind, raw)), true
	}
	return "", false
}

func unwrapCodeSpan(span string) (string, bool) {
	if len(span) < 2 || span[0] != '`' || span[len(span)-1] != '`' {
		return "", false
	}
	n := 0
	for n < len(span) && span[n] == '`' {
		n++
	}
	if len(span) < 2*n {
		return "", false
	}
	for i := range n {
		if span[len(span)-1-i] != '`' {
			return "", false
		}
	}
	inner := span[n : len(span)-n]
	if len(inner) >= 2 && inner[0] == ' ' && inner[len(inner)-1] == ' ' && strings.Trim(inner, " ") != "" {
		inner = inner[1 : len(inner)-1]
	}
	return inner, true
}

// spanMatchesRaw reports whether oldInner (the stored Markdown code span text)
// could have been produced from rawSanitized (SanitizeDisplay of the snapshot's
// unmasked signal text) with zero or more earlier secret redactions.
func spanMatchesRaw(oldInner, rawSanitized string) bool {
	if oldInner == rawSanitized {
		return true
	}
	parts := splitRedactionPlaceholders(oldInner)
	if len(parts) <= 1 {
		return false
	}
	if parts[0] != "" && !strings.HasPrefix(rawSanitized, parts[0]) {
		return false
	}
	pos := len(parts[0])
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		rel := strings.Index(rawSanitized[pos:], mid)
		if rel < 0 {
			return false
		}
		pos += rel + len(mid)
	}
	last := parts[len(parts)-1]
	return last == "" || strings.HasSuffix(rawSanitized[pos:], last)
}

func splitRedactionPlaceholders(s string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "[redacted private key block]"):
			parts = append(parts, s[start:i])
			i += len("[redacted private key block]")
			start = i
		case strings.HasPrefix(s[i:], "••••"):
			parts = append(parts, s[start:i])
			i += len("••••")
			start = i
		case strings.HasPrefix(s[i:], "…"):
			parts = append(parts, s[start:i])
			i += len("…")
			start = i
		default:
			i++
		}
	}
	parts = append(parts, s[start:])
	return parts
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
