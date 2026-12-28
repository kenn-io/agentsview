package parser

import (
	"strings"

	"go.kenn.io/agentsview/internal/stringutil"
)

func IsASCIILetter(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

var unicodeReplacer = strings.NewReplacer(
	"\u275D", `"`, // HEAVY DOUBLE TURNED COMMA QUOTATION MARK ORNAMENT
	"\u275E", `"`, // HEAVY DOUBLE COMMA QUOTATION MARK ORNAMENT
	"\u275B", "'", // HEAVY SINGLE TURNED COMMA QUOTATION MARK ORNAMENT
	"\u275C", "'", // HEAVY SINGLE COMMA QUOTATION MARK ORNAMENT
	"\u201C", `"`, // LEFT DOUBLE QUOTATION MARK
	"\u201D", `"`, // RIGHT DOUBLE QUOTATION MARK
	"\u2018", "'", // LEFT SINGLE QUOTATION MARK
	"\u2019", "'", // RIGHT SINGLE QUOTATION MARK
	"\u2013", "-", // EN DASH
	"\u2014", "--", // EM DASH
	"\u2026", "...", // HORIZONTAL ELLIPSIS
)

// NormalizeUnicode replaces decorative Unicode characters with
// their plain ASCII equivalents.
func NormalizeUnicode(s string) string {
	return unicodeReplacer.Replace(s)
}

func Truncate(s string, maxLen int) string {
	return stringutil.TruncateRunes(strings.TrimSpace(s), maxLen, "...")
}

func WrappedText(text, tag string) (string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<"+tag+">")
	if !ok {
		return "", false
	}
	body, ok = strings.CutSuffix(body, "</"+tag+">")
	return strings.TrimSpace(body), ok
}

func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return ""
}

// ExtractUserQuery extracts text from <user_query> tags.
// Falls back to joining all lines if no tags are found.
func ExtractUserQuery(lines []string) string {
	text := strings.Join(lines, "\n")

	start := strings.Index(text, "<user_query>")
	end := strings.Index(text, "</user_query>")
	if start >= 0 && end > start {
		return strings.TrimSpace(
			text[start+len("<user_query>") : end],
		)
	}

	return strings.TrimSpace(text)
}

func JoinNonEmpty(parts ...string) string {
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			filtered = append(filtered, part)
		}
	}
	return strings.Join(filtered, "\n")
}

// IsThinkingOnlyContent reports whether content consists only of a
// [Thinking]...[/Thinking] block with no substantive text after the
// closing tag. This is how RooCode formats thinking-only assistant
// messages (Content = "[Thinking]\n<reasoning>\n[/Thinking]").
func IsThinkingOnlyContent(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || !strings.HasPrefix(trimmed, "[Thinking]") {
		return false
	}
	rest := strings.TrimSpace(trimmed[len("[Thinking]"):])
	closingTag := "[/Thinking]"
	_, after, ok := strings.Cut(rest, closingTag)
	if !ok {
		return false
	}
	afterClose := strings.TrimSpace(after)
	return afterClose == ""
}

func FirstNonEmptyJSONLString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
