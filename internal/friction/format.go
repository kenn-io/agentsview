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
// any partial secret standing immediately before a TruncatedMarker in a legacy
// digest.
func RedactMarkdown(md string) string {
	if !strings.Contains(md, TruncatedMarker) {
		return secrets.Redact(md)
	}
	parts := strings.Split(md, TruncatedMarker)
	for i := range len(parts) - 1 {
		parts[i] = secrets.RedactTruncated(parts[i])
	}
	parts[len(parts)-1] = secrets.Redact(parts[len(parts)-1])
	return strings.Join(parts, TruncatedMarker)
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
