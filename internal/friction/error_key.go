package friction

import (
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"path"
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

var errorColor = regexp.MustCompile(`\x1b\[[0-9:;]*m`)

var errorCodes = []struct {
	family string
	match  *regexp.Regexp
}{
	{"rust", regexp.MustCompile(`(?m)(?:\berror\[|^\s*)(E\d{4})(?:\]|\s*$)`)},
	{"ts", regexp.MustCompile(`(?m)(?:\b(?:error|warning)\s+|^\s*)(TS\d{4,5})(?::|\s*$)`)},
	{"eslint", regexp.MustCompile(`(?m)^\s*\d+:\d+\s+(?:error|warning)\s+.*?\s{2,}(@?[\w-]+(?:/[\w-]+)*)[\t ]*$`)},
	{"go-test", regexp.MustCompile(`(?m)^\s*--- FAIL: ([^\s]+)`)},
	{"pytest", regexp.MustCompile(`(?m)^FAILED[\t ]+(.+?\.py)::(.+?)(?: - .*|[\t ]*)$`)},
	{"vitest", regexp.MustCompile(`(?m)^\s*FAIL[\t ]+(\S.*?) > (.+)$`)},
	{"jest", regexp.MustCompile(`(?m)^\s*FAIL[\t ]+(\S+).*\n\s*●[\t ]+(.+)$`)},
}

// Preserve the spans whose punctuation otherwise looks like a path, source
// position or memory address.
var stableErrorSpan = regexp.MustCompile(`(?i)https?://[^\s<>"']+|\b(?:error(?: code)?|code|status|HRESULT)[:=]?\s*0x[0-9a-f]+\b`)

var errorNoise = []struct {
	match *regexp.Regexp
	repl  string
}{
	{regexp.MustCompile(`\b(?:\d{4}[-/]\d{2}[-/]\d{2}[T ]+)?\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`), `<time>`},
	{regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`), `<address>`},
	{regexp.MustCompile(`\b(?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|s|m|h))+\b`), `<duration>`},
	{regexp.MustCompile(`(?i)\b(line|column)\s+\d+\b`), `${1} <position>`},
	{regexp.MustCompile(`(?:\b|/):\d+(?::\d+)?\b`), `<position>`},
	{regexp.MustCompile(`"(?:[a-zA-Z]:[/\\]|\\\\|/)[^"\r\n]+"`), `"<path>"`},
	{regexp.MustCompile(`'(?:[a-zA-Z]:[/\\]|\\\\|/)[^'\r\n]+'`), `'<path>'`},
	// A single leading slash starts a Unix path; do not match the // in a URL.
	{regexp.MustCompile(`(^|[^\w./\\])(?:[a-zA-Z]:[/\\]|\\\\|/[^/\s:"'<>|,;()\[\]])[^\s:"'<>|,;()\[\]]*`), `${1}<path>`},
}

// Strip execution metadata only for lookup keys. Display text and filing
// fingerprints continue to use the original result.
func errorKeyBody(text string) string {
	// A typed text array alone can be ordinary business data. Only unwrap
	// it when a block actually contains an execution envelope.
	var blocks []string
	unwrapped := false
	for _, run := range codexTextRuns(text) {
		// A leading exit header owns the entire run, as in codexRunOutcome.
		joined := strings.TrimSpace(strings.Join(run, ""))
		if end, _ := parser.CodexExitHeader(joined); end != 0 && CleanErrorText(joined[end:]) != "" {
			blocks = append(blocks, joined[end:])
			unwrapped = true
			continue
		}
		for _, seg := range parser.CodexTextSegments(run, codexEnvelopeKey) {
			for _, block := range seg {
				block = strings.TrimSpace(block)
				body := codexErrorBody(block)
				blocks = append(blocks, body)
				unwrapped = unwrapped || body != block
			}
		}
	}
	if unwrapped {
		return strings.Join(blocks, "\n")
	}
	return codexErrorBody(text)
}

func codexErrorBody(text string) string {
	e, ok := parser.ParseCodexExecEnvelope(text)
	if _, exited := e.ExitCode(); ok && exited && e.Output.Kind() == '"' {
		var output string
		if json.Unmarshal(e.Output, &output) == nil && CleanErrorText(output) != "" {
			return output
		}
	}
	if end, _ := parser.CodexExitHeader(text); end != 0 && CleanErrorText(text[end:]) != "" {
		return text[end:]
	}
	return text
}

// ErrorKey identifies an error within a tool without changing its title or
// filing fingerprint. A blank result has no key to look up.
func ErrorKey(toolName, text string) string {
	prefix := ErrorKeyPrefix(text)
	if prefix == "" {
		return ""
	}
	return fmt.Sprintf("%s:%x", prefix, sha256.Sum256([]byte(toolName)))
}

// ErrorKeyPrefix is the text portion shared by different tools. The separator
// and tool digest follow it in a stored key.
func ErrorKeyPrefix(text string) string {
	text = CleanErrorText(errorKeyBody(strings.TrimSpace(text)))
	if text == "" {
		return ""
	}
	for _, code := range errorCodes {
		if m := code.match.FindStringSubmatch(text); m != nil {
			if code.family == "go-test" {
				// Prefer a leaf; at equal depth use the first reported.
				depth := strings.Count(m[1], "/")
				for _, sub := range code.match.FindAllStringSubmatch(text, -1) {
					if d := strings.Count(sub[1], "/"); d > depth {
						m, depth = sub, d
					}
				}
			}
			if len(m) == 3 {
				// Keep relative suite paths. When a runner prints an absolute
				// path, only its filename survives a different checkout root.
				file := strings.ReplaceAll(m[1], `\`, "/")
				if strings.HasPrefix(file, "/") || (len(file) >= 3 && file[1:3] == ":/") {
					file = path.Base(file)
				}
				m[1] = strings.TrimPrefix(file, "./")
			}
			id := strings.Join(strings.Fields(strings.Join(m[1:], " ")), " ")
			return hashErrorText(code.family + ":" + id)
		}
	}
	var normalized strings.Builder
	for {
		span := stableErrorSpan.FindStringIndex(text)
		if span == nil {
			break
		}
		normalized.WriteString(maskNoise(text[:span[0]]))
		stable := text[span[0]:span[1]]
		// An unmatched closer belongs to surrounding prose, not the URL.
		// Keep balanced punctuation (including query parameters and IPv6).
		var parens, brackets int
		for i, ch := range stable {
			switch ch {
			case '(':
				parens++
			case ')':
				parens--
			case '[':
				brackets++
			case ']':
				brackets--
			}
			if parens < 0 || brackets < 0 {
				stable = stable[:i]
				break
			}
		}
		normalized.WriteString(stable)
		text = text[span[0]+len(stable):]
	}
	normalized.WriteString(maskNoise(text))
	return hashErrorText("text:" + strings.Join(strings.Fields(normalized.String()), " "))
}

// CleanErrorText removes terminal coloring and surrounding whitespace.
func CleanErrorText(text string) string {
	return strings.TrimSpace(errorColor.ReplaceAllString(text, ""))
}

func maskNoise(text string) string {
	for _, rule := range errorNoise {
		text = rule.match.ReplaceAllString(text, rule.repl)
	}
	return text
}

func hashErrorText(text string) string {
	return fmt.Sprintf("ek1:%x", sha256.Sum256([]byte(text)))
}
