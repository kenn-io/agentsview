package secrets

import (
	"regexp"
	"sort"
	"strings"
)

// pemLabelTail is the rest of a private key's BEGIN or END line after the
// word BEGIN or END: "RSA PRIVATE KEY-----", "PGP PRIVATE KEY BLOCK-----".
const pemLabelTail = `[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`

// pemLineBreaks is one or more line ends between two lines of a key block,
// with the spaces around them. The copy maskableSpans makes of escaped text
// writes each "\n" as a space and a newline, so a "\r\n" there is two.
const pemLineBreaks = `(?:[ \t]*\r?\n)+[ \t]*`

// maskOnlyRules are shapes Redact masks and Scan does not report. Each one
// covers a secret that a rule in rules misses by a narrow margin. They stay
// out of rules so findings, ScanDefinite, and RulesVersion are unchanged:
// adding one here never makes stored sessions stale.
var maskOnlyRules = []rule{
	{
		// private-key-open: a private key block the private-key-block rule
		// cannot anchor. Tool output cut off before the END line leaves the
		// body with no closing marker, and an OpenPGP export ends its label in
		// "PRIVATE KEY BLOCK". The match runs from the BEGIN line over the
		// armor headers and every full line of base64 that follows, and takes
		// the END line when there is one. A line needs at least 16 base64
		// characters, and scanMaskOnly extends an unclosed block over a short
		// truncated tail (1-15 chars) ending at a line end or closing quote.
		// openPrivateKeyBody gates the final span after any tail extension.
		name:       "private-key-open",
		confidence: ConfidenceCandidate,
		prefilters: []string{"-----BEGIN"},
		re: regexp.MustCompile(
			`-----BEGIN ` + pemLabelTail +
				`(?:` + pemLineBreaks + `[A-Za-z][A-Za-z-]*:[^\r\n]*)*` +
				pemLineBreaks + `[A-Za-z0-9+/]{16,}={0,2}` +
				`(?:` + pemLineBreaks + `[A-Za-z0-9+/]{16,}={0,2})*` +
				`(?:(?:` + pemLineBreaks + `[A-Za-z0-9+/]{1,15}={0,2})?` +
				`(?:` + pemLineBreaks + `=[A-Za-z0-9+/]{4})?` +
				pemLineBreaks + `-----END ` + pemLabelTail + `)?`),
		mask: func(string) string { return "[redacted private key block]" },
	},
	{
		// basic-auth-url-userinfo: the password of a URL the basic-auth-url
		// rule reads short. "redis://:password@host" has no user name, a
		// password may contain ":", and a password written with an unescaped
		// "@" ends at its last "@", not its first.
		name:       "basic-auth-url-userinfo",
		confidence: ConfidenceCandidate,
		prefilters: []string{"://"},
		re:         regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]*:([^\s/?#"'<>]+)@[^\s/?#"'<>@]+`),
		group:      1,
		mask:       func(s string) string { return maskKeepEnds(s, 0, 0) },
	},
	{
		// aws-access-key-joined: an access key ID with "_" on either side, as
		// in "aws_AKIA…" or "AKIA…_old". "_" is a word character, so the
		// aws-access-key rule's \b does not hold there. The pattern does not
		// consume boundary underscores so adjacent "AKIA…_AKIA…" keys both
		// match; scanMaskOnly checks boundary chars directly.
		name:       "aws-access-key-joined",
		confidence: ConfidenceDefinite,
		prefilters: []string{"AKIA", "ASIA"},
		re:         regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`),
		mask:       func(s string) string { return maskKeepEnds(s, 4, 4) },
	},
	{
		// bearer-token: an opaque token after "Bearer". A token with a vendor
		// prefix or a JWT's shape has a rule of its own; this takes the ones
		// with no shape to anchor on. The value needs a letter and either a
		// digit or both letter cases, and must pass the high-entropy gate. An
		// ASCII case-insensitive prefilter keeps mixed-case headers matching.
		name:       "bearer-token",
		confidence: ConfidenceCandidate,
		re:         regexp.MustCompile(`(?i)\bbearer[ \t]+([A-Za-z0-9._~+/\-]{20,}={0,2})`),
		group:      1,
		validate:   opaqueTokenValue,
		mask:       func(s string) string { return maskKeepEnds(s, 0, 4) },
	},
}

// scanMaskable returns scanRaw(text) joined with the maskOnlyRules matches,
// in the order redactSpans needs.
func scanMaskable(text string) []Match {
	raw := scanRaw(text)
	extra := scanMaskOnly(text)
	if len(extra) == 0 {
		return raw
	}
	raw = append(raw, extra...)
	sortMatches(raw)
	return raw
}

func scanMaskOnly(text string) []Match {
	var raw []Match
	for i := range maskOnlyRules {
		r := &maskOnlyRules[i]
		if r.name == "basic-auth-url-userinfo" && !strings.Contains(text, "@") {
			continue
		}
		if r.name == "bearer-token" && !containsBearer(text) {
			continue
		}
		raw = appendRuleMatches(raw, text, r)
	}
	sortMatches(raw)
	if len(raw) == 0 {
		return nil
	}
	kept := raw[:0]
	for _, m := range raw {
		switch m.Rule {
		case "private-key-open":
			if !strings.HasSuffix(text[m.Start:m.End], "-----") {
				m.End = extendOpenPrivateKeyTail(text, m.End)
			}
			if !openPrivateKeyBody(text[m.Start:m.End]) {
				continue
			}
		case "aws-access-key-joined":
			if !joinedAWSKeyValid(text, m.Start, m.End) {
				continue
			}
		}
		kept = append(kept, m)
	}
	return kept
}

func containsBearer(text string) bool {
	for i := 0; i+6 <= len(text); i++ {
		if text[i]|32 == 'b' && strings.EqualFold(text[i:i+6], "bearer") {
			return true
		}
	}
	return false
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func joinedAWSKeyValid(text string, start, end int) bool {
	if start > 0 && isASCIIAlnum(text[start-1]) {
		return false
	}
	if end < len(text) && isASCIIAlnum(text[end]) {
		return false
	}
	joined := (start > 0 && text[start-1] == '_') || (end < len(text) && text[end] == '_')
	return joined && notAWSPlaceholder(text[start:end])
}

// extendOpenPrivateKeyTail extends an unclosed private-key-open match to cover
// a short truncated base64 line (1-15 chars plus optional "=" padding) when
// that line is cleanly terminated by EOF, a line break, or a closing quote.
func extendOpenPrivateKeyTail(text string, end int) int {
	i := end
	sawBreak := false
	for i < len(text) {
		j := i
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j < len(text) && text[j] == '\r' {
			j++
		}
		if j < len(text) && text[j] == '\n' {
			sawBreak = true
			i = j + 1
			continue
		}
		break
	}
	if !sawBreak {
		return end
	}
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	start := i
	base64Len := 0
	for i < len(text) && base64Len < 15 && isBase64DataByte(text[i]) {
		i++
		base64Len++
	}
	if base64Len == 0 {
		return end
	}
	eq := 0
	for i < len(text) && eq < 2 && text[i] == '=' {
		i++
		eq++
	}
	marked := eq > 0
	for j := start; j < start+base64Len; j++ {
		c := text[j]
		if (c >= '0' && c <= '9') || c == '+' || c == '/' || (j > start && c >= 'A' && c <= 'Z') {
			marked = true
		}
	}
	if !marked || !isSafeOpenTailEnd(text, i) {
		return end
	}
	return i
}

func isBase64DataByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/'
}

func isSafeOpenTailEnd(text string, pos int) bool {
	if strings.HasPrefix(text[pos:], "...") || strings.HasPrefix(text[pos:], "…") {
		return true
	}
	if pos >= len(text) {
		return true
	}
	switch text[pos] {
	case '\r', '\n', '"', '\'':
		return true
	case ' ', '\t':
		for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t') {
			pos++
		}
		return pos >= len(text) || text[pos] == '\r' || text[pos] == '\n'
	default:
		return false
	}
}

// sortMatches orders ms by Start ascending, then End descending.
func sortMatches(ms []Match) {
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].Start != ms[j].Start {
			return ms[i].Start < ms[j].Start
		}
		return ms[i].End > ms[j].End
	})
}

// openPrivateKeyBody gates the private-key-open rule on the same body length
// the private-key-block rule asks for: 48 base64 characters after the BEGIN
// line and its headers. The pattern admits only base64 in the body, so no
// purity check is needed.
func openPrivateKeyBody(s string) bool {
	const minBody = 48
	const dashes = "-----"
	_, rest, ok := strings.Cut(strings.TrimPrefix(s, dashes), dashes)
	if !ok {
		return false
	}
	if end := strings.Index(rest, dashes+"END"); end >= 0 {
		rest = rest[:end]
	}
	n := 0
	for line := range strings.SplitSeq(rest, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, ":") {
			continue // an armor header
		}
		n += len(line)
	}
	return n >= minBody
}

// opaqueTokenValue requires a letter and either a digit or both letter cases,
// and applies the high-entropy gate after trimming trailing "=" padding.
func opaqueTokenValue(s string) bool {
	body := strings.TrimRight(s, "=")
	var hasDigit, hasUpper, hasLower bool
	for i := 0; i < len(body); i++ {
		hasDigit = hasDigit || body[i] >= '0' && body[i] <= '9'
		hasUpper = hasUpper || body[i] >= 'A' && body[i] <= 'Z'
		hasLower = hasLower || body[i] >= 'a' && body[i] <= 'z'
	}
	return (hasDigit && (hasUpper || hasLower) || hasUpper && hasLower) && highEntropyValue(body)
}
