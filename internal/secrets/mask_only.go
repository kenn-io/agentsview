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
	if firstANSIOffset(text) < 0 {
		return scanMaskOnlyPlain(text)
	}
	blanked := blankANSI(text)
	out := scanMaskOnlyPlain(blanked)
	stripped, origPos := stripANSI(text)
	if len(stripped) < len(text) {
		out = appendMappedMatches(out, scanMaskOnlyPlain(stripped), origPos)
	}
	return out
}

func scanMaskOnlyPlain(text string) []Match {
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
	if strings.Contains(text, "-----BEGIN ") {
		for _, sp := range findPrefixedOpenPrivateKeys(text) {
			kept = append(kept, Match{
				Rule:       "private-key-open",
				Confidence: ConfidenceCandidate,
				Start:      sp.start,
				End:        sp.end,
				Redacted:   "[redacted private key block]",
			})
		}
		sortMatches(kept)
	}
	if len(kept) == 0 {
		return nil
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
	for i := range len(body) {
		hasDigit = hasDigit || body[i] >= '0' && body[i] <= '9'
		hasUpper = hasUpper || body[i] >= 'A' && body[i] <= 'Z'
		hasLower = hasLower || body[i] >= 'a' && body[i] <= 'z'
	}
	return (hasDigit && (hasUpper || hasLower) || hasUpper && hasLower) && highEntropyValue(body)
}

var (
	prefixedPEMBeginRe = regexp.MustCompile(`-----BEGIN ` + pemLabelTail)
	prefixedPEMEndRe   = regexp.MustCompile(`-----END ` + pemLabelTail)
)

// findPrefixedOpenPrivateKeys scans text in a single linear pass over lines to
// find truncated private keys (no END line) and OpenPGP private key blocks
// whose lines carry a non-whitespace prefix (such as "web-1  | " or advancing
// timestamps). Advancing line by line guarantees O(n) worst-case runtime even
// on inputs with repeated or consecutive BEGIN markers.
func findPrefixedOpenPrivateKeys(text string) []span {
	var out []span
	for lineStart := 0; lineStart < len(text); {
		nextNL := strings.IndexByte(text[lineStart:], '\n')
		var lineEnd, nextLine int
		if nextNL < 0 {
			lineEnd = len(text)
			nextLine = len(text)
		} else {
			lineEnd = lineStart + nextNL
			nextLine = lineEnd + 1
		}
		rawFirst := strings.TrimSuffix(text[lineStart:lineEnd], "\r")
		if !strings.Contains(rawFirst, "-----BEGIN ") {
			lineStart = nextLine
			continue
		}
		trimmedFirst := strings.TrimRight(rawFirst, " \t")
		loc := prefixedPEMBeginRe.FindStringIndex(trimmedFirst)
		if loc == nil || loc[1] != len(trimmedFirst) {
			lineStart = nextLine
			continue
		}
		beginPrefix := trimmedFirst[:loc[0]]
		trimmedBeginPrefix := strings.TrimSpace(beginPrefix)
		if trimmedBeginPrefix == "" || strings.HasSuffix(trimmedBeginPrefix, `"`) || strings.HasSuffix(trimmedBeginPrefix, "'") {
			lineStart = nextLine
			continue
		}

		beginStart := lineStart + loc[0]
		beginEnd := lineStart + loc[1]
		exactTrimmed := strings.TrimRight(beginPrefix, " \t")
		inBody, closed, seenShortTail := false, false, false
		var pendingTail string
		var payload strings.Builder
		maxLine := 0
		lastMatchEnd := beginEnd

		pos := nextLine
		for pos < len(text) {
			nl := strings.IndexByte(text[pos:], '\n')
			var curEnd, curNext int
			if nl < 0 {
				curEnd = len(text)
				curNext = len(text)
			} else {
				curEnd = pos + nl
				curNext = curEnd + 1
			}
			rawLine := strings.TrimSuffix(text[pos:curEnd], "\r")
			trimmedRight := strings.TrimRight(rawLine, " \t")

			// Check for a prefixed END marker.
			if endLoc := prefixedPEMEndRe.FindStringIndex(trimmedRight); endLoc != nil {
				afterEnd := trimmedRight[endLoc[1]:]
				if afterEnd == "" || isTrailingJSONClose(afterEnd) {
					endPre := trimmedRight[:endLoc[0]]
					if strings.TrimSpace(endPre) != "" && !strings.ContainsAny(endPre, "\"'`") {
						if pendingTail != "" {
							payload.WriteString(pendingTail)
							pendingTail = ""
						}
						lastMatchEnd = pos + endLoc[1]
						closed = true
						pos = curNext
						break
					}
				}
			}

			lineBody, hadJSONClose := trimTrailingJSONClose(trimmedRight)

			// Exact prefix match first (handles headers, blank lines, PGP checksums, and ellipsis tails).
			if strings.HasPrefix(rawLine, beginPrefix) && len(lineBody) >= len(beginPrefix) {
				rest := strings.TrimSpace(lineBody[len(beginPrefix):])
				restNoEllipsis, hadEllipsis := trimTrailingEllipsis(rest)
				if !inBody && !hadJSONClose && (rest == "" || looksLikePEMHeaderStart(rest)) {
					pos = curNext
					continue
				}
				if inBody && len(rest) == 5 && rest[0] == '=' && isPureBase64(rest[1:]) {
					if pendingTail != "" {
						payload.WriteString(pendingTail)
						pendingTail = ""
					}
					lastMatchEnd = pos + len(lineBody)
					seenShortTail = true
					pos = curNext
					if hadJSONClose {
						break
					}
					continue
				}
				if seenShortTail {
					break
				}
				if len(restNoEllipsis) >= 16 && validPrefixedBase64Line("", restNoEllipsis) {
					if hadEllipsis && !inBody && len(restNoEllipsis) < 56 {
						break
					}
					inBody = true
					if len(restNoEllipsis) > maxLine {
						maxLine = len(restNoEllipsis)
					}
					payload.WriteString(restNoEllipsis)
					lastMatchEnd = pos + len(lineBody) - (len(rest) - len(restNoEllipsis))
					pos = curNext
					if hadEllipsis || hadJSONClose {
						break
					}
					continue
				}
				if inBody && len(restNoEllipsis) > 0 && len(restNoEllipsis) < 16 && validPrefixedBase64Line("", restNoEllipsis) {
					seenShortTail = true
					if hasBase64TailSignal(restNoEllipsis) {
						payload.WriteString(restNoEllipsis)
						lastMatchEnd = pos + len(lineBody) - (len(rest) - len(restNoEllipsis))
					} else if !hadEllipsis && !hadJSONClose {
						// A lowercase-only final chunk (e.g. a 4-char PGP tail)
						// is confirmed only if a checksum or END marker follows.
						pendingTail = restNoEllipsis
					} else {
						break
					}
					pos = curNext
					if hadEllipsis || hadJSONClose {
						break
					}
					continue
				}
				break
			}
			if !inBody && !hadJSONClose && exactTrimmed != "" && trimmedRight == exactTrimmed {
				pos = curNext
				continue
			}

			// Varying prefix (e.g. advancing millisecond timestamps).
			if !inBody && !hadJSONClose && isPrefixedPEMHeaderLine(trimmedRight) {
				pos = curNext
				continue
			}
			lineNoEllipsis, hadEllipsis := trimTrailingEllipsis(lineBody)
			// OpenPGP CRC24 armor checksum line ("=AbC1") under varying prefix.
			if inBody && !hadEllipsis && len(lineNoEllipsis) >= 6 {
				if idx := len(lineNoEllipsis) - 5; lineNoEllipsis[idx] == '=' && isPureBase64(lineNoEllipsis[idx+1:]) &&
					(lineNoEllipsis[idx-1] == ' ' || lineNoEllipsis[idx-1] == '\t' || lineNoEllipsis[idx-1] == '|' || lineNoEllipsis[idx-1] == ':') {
					if pendingTail != "" {
						payload.WriteString(pendingTail)
						pendingTail = ""
					}
					lastMatchEnd = pos + len(lineBody)
					seenShortTail = true
					pos = curNext
					if hadJSONClose {
						break
					}
					continue
				}
			}
			if seenShortTail {
				break
			}
			tailStart := len(lineNoEllipsis)
			for tailStart > 0 && isBase64Byte(rune(lineNoEllipsis[tailStart-1])) {
				tailStart--
			}
			tail := lineNoEllipsis[tailStart:]
			prefix := lineNoEllipsis[:tailStart]
			if !inBody && !hadEllipsis && !hadJSONClose && isPrefixedBlankLine(trimmedRight, trimmedBeginPrefix, prefix, tail) {
				pos = curNext
				continue
			}
			if prefix == "" || !validPrefixedBase64Line(prefix, tail) {
				break
			}
			if len(tail) >= 16 {
				if hadEllipsis && !inBody && len(tail) < 56 {
					break
				}
				inBody = true
				if len(tail) > maxLine {
					maxLine = len(tail)
				}
				payload.WriteString(tail)
				lastMatchEnd = pos + len(lineNoEllipsis)
				pos = curNext
				if hadEllipsis || hadJSONClose {
					break
				}
				continue
			}
			if inBody && len(tail) > 0 {
				seenShortTail = true
				if hasBase64TailSignal(tail) {
					payload.WriteString(tail)
					lastMatchEnd = pos + len(lineNoEllipsis)
				} else if !hadEllipsis && !hadJSONClose {
					pendingTail = tail
				} else {
					break
				}
				pos = curNext
				if hadEllipsis || hadJSONClose {
					break
				}
				continue
			}
			break
		}

		trimmedPayload := strings.TrimRight(payload.String(), "=")
		if payload.Len() >= 48 && maxLine >= 32 && hasBase64KeyShape(trimmedPayload) && (closed || lastMatchEnd > beginEnd) {
			out = append(out, span{beginStart, lastMatchEnd})
			lineStart = pos
		} else {
			lineStart = max(pos, nextLine)
		}
	}
	return out
}

func trimTrailingEllipsis(s string) (string, bool) {
	if trimmed, ok := strings.CutSuffix(s, "..."); ok {
		return trimmed, true
	}
	if trimmed, ok := strings.CutSuffix(s, "…"); ok {
		return trimmed, true
	}
	return s, false
}

func isTrailingJSONClose(s string) bool {
	i := 0
	for i < len(s) && s[i] == '\\' {
		i++
	}
	if i >= len(s) || s[i] != '"' {
		return false
	}
	after := s[i+1:]
	return after == "" || after[0] == '}' || after[0] == ']' || after[0] == ','
}

// trimTrailingJSONClose strips a closing JSON string quote (and any following
// JSON structural punctuation or sibling fields on the same line) when an
// unfinished prefixed key ends inside a serialized JSON string.
func trimTrailingJSONClose(s string) (string, bool) {
	for i := range len(s) {
		if s[i] != '"' {
			continue
		}
		after := s[i+1:]
		if after != "" && after[0] != '}' && after[0] != ']' && after[0] != ',' {
			continue
		}
		cut := i
		for cut > 0 && s[cut-1] == '\\' {
			cut--
		}
		if cut == 0 {
			continue
		}
		head := s[:cut]
		if !isBase64Byte(rune(head[len(head)-1])) && !strings.HasSuffix(head, "...") && !strings.HasSuffix(head, "…") {
			continue
		}
		return head, true
	}
	return s, false
}

func isPureBase64(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isBase64DataByte(s[i]) {
			return false
		}
	}
	return true
}

func hasBase64TailSignal(tail string) bool {
	if strings.ContainsRune(tail, '=') {
		return true
	}
	for i := range len(tail) {
		c := tail[i]
		if (c >= '0' && c <= '9') || c == '+' || c == '/' || (i > 0 && c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}
