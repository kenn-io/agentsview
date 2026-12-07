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
		// the END line when there is one. A body line needs 16 characters, so
		// prose that quotes the BEGIN marker is left alone.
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
		validate: openPrivateKeyBody,
		mask:     func(string) string { return "[redacted private key block]" },
	},
	{
		// basic-auth-url-userinfo: the password of a URL the basic-auth-url
		// rule reads short. "redis://:password@host" has no user name, and a
		// password written with an unescaped "@" ends at its last "@", not its
		// first.
		name:       "basic-auth-url-userinfo",
		confidence: ConfidenceCandidate,
		prefilters: []string{"://"},
		re:         regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]*:([^\s:/]+)@[^\s/@]+`),
		group:      1,
		mask:       func(s string) string { return maskKeepEnds(s, 0, 0) },
	},
	{
		// aws-access-key-joined: an access key ID with "_" on either side, as
		// in "aws_AKIA…" or "AKIA…_old". "_" is a word character, so the
		// aws-access-key rule's \b does not hold there.
		name:       "aws-access-key-joined",
		confidence: ConfidenceDefinite,
		prefilters: []string{"AKIA", "ASIA"},
		re:         regexp.MustCompile(`(?:\b|_)((?:AKIA|ASIA)[0-9A-Z]{16})(?:\b|_)`),
		group:      1,
		validate:   notAWSPlaceholder,
		mask:       func(s string) string { return maskKeepEnds(s, 4, 4) },
	},
	{
		// bearer-token: an opaque token after "Bearer". A token with a vendor
		// prefix or a JWT's shape has a rule of its own; this takes the ones
		// with no shape to anchor on. The value needs a letter, a digit, and a
		// random-looking body, which leaves prose and placeholders alone.
		name:       "bearer-token",
		confidence: ConfidenceCandidate,
		prefilters: []string{"Bearer", "bearer", "BEARER"},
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
	extra := scanRulesRaw(text, maskOnlyRules)
	if len(extra) == 0 {
		return raw
	}
	raw = append(raw, extra...)
	sortMatches(raw)
	return raw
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
	for _, line := range strings.Split(rest, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, ":") {
			continue // an armor header
		}
		n += len(line)
	}
	return n >= minBody
}

// opaqueTokenValue gates the bearer-token rule: the value has a letter and a
// digit and passes the structural checks the definite rules use. Trailing
// "=" padding is trimmed first, as highEntropyValue does.
func opaqueTokenValue(s string) bool {
	body := strings.TrimRight(s, "=")
	if !strings.ContainsAny(body, "0123456789") {
		return false
	}
	hasLetter := strings.IndexFunc(body, func(r rune) bool {
		return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')
	}) >= 0
	return hasLetter && bodyLooksRandom(body)
}
