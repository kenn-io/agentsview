package friction

import (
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

// hasStrictMaskedSecret reports whether s contains a concrete secrets.Redact
// placeholder rather than ordinary punctuation such as prose ellipses ("wtf… ")
// or bullet separators ("wtf • ").
func hasStrictMaskedSecret(s string) bool {
	if strings.Contains(s, "[redacted private key block]") ||
		strings.Contains(s, "••••") ||
		strings.Contains(s, ":…@") {
		return true
	}
	const ellipsis = "…"
	for pos := 0; pos < len(s); {
		rel := strings.Index(s[pos:], ellipsis)
		if rel < 0 {
			return false
		}
		after := pos + rel + len(ellipsis)
		if after+4 <= len(s) {
			ok := true
			for k := range 4 {
				if !isMaskedSuffixByte(s[after+k]) {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		pos = after
	}
	return false
}

func isMaskedSuffixByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
		c == '_' || c == '-' || c == '+' || c == '=' || c == '/' || c == '.' || c == '~'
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
	lines := strings.Split(md, "\n")
	var section string
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = strings.TrimSpace(line)
			continue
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

// redactTruncatedMarkdownCodeSpan masks a partial credential at the end of the
// trailing backtick-fenced code span on a Friction Log bullet line when that
// span reached the detector's truncation limit (e.g. v11 frustration entries
// cut at 200 runes without TruncatedMarker) or was shortened below that limit
// by redacting an earlier secret.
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
	var masked string
	switch {
	case utf8.RuneCountInString(body) >= minRunes:
		masked = secrets.RedactTruncated(body)
	case hasStrictMaskedSecret(body):
		masked = secrets.RedactTruncatedStrict(body)
	default:
		return line
	}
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
