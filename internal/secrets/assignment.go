package secrets

import (
	"regexp"
	"strings"
)

// assignmentRe reads a name and its value: NAME=value, _authToken=value,
// name: "value", or the quoted name of a JSON member, whose quotes are escaped
// when the JSON is itself inside a string. Keeping this pattern free of wide
// bounded repetitions keeps RE2's NFA small and fast on hot paths.
var assignmentRe = regexp.MustCompile(
	`(?i)(?:\b(_*[a-z][a-z0-9_]{2,})\s*[=:]\s*['"]?|(\\*['"]\s*:\s*\\*['"]))` +
		`([A-Za-z0-9+/_\-]{20,}={0,2})`)

const (
	assignmentNameGroup   = 1 // unquoted assignment name
	assignmentQuotedGroup = 2 // set only when the name is quoted
	assignmentValueGroup  = 3
)

// maxVariableWordLen is the longest single word allowed in isVariableName.
// Real variable and header words (such as "AUTHENTICATION" or
// "SYNCHRONIZATION") stay within 15 bytes, while a random single-case token
// or prefixed token body ("tok_<16+ random chars>") is longer and must not be
// discarded as a variable name.
const maxVariableWordLen = 15

// isVariableName reports whether s reads like a multi-word variable or header
// name (such as AWS_SECRET_ACCESS_KEY, my_service_api_token_2,
// mySampleServiceApiToken2, or x-custom-service-token) rather than a random
// secret. Because s has already passed highEntropyValue (at least 20 bytes and
// >= 3.5 bits/byte), a single unbroken monocase string like "[a-z]{20,}" or
// "[A-Z]{20,}" is indistinguishable from a lowercase or uppercase credential
// and is rejected, as is a prefixed token whose body segment exceeds
// maxVariableWordLen.
func isVariableName(s string) bool {
	if s == "" {
		return false
	}
	words := 0
	for i := 0; i < len(s); {
		if s[i] == '_' || s[i] == '-' {
			if words == 0 {
				return false
			}
			for i < len(s) && (s[i] == '_' || s[i] == '-') {
				i++
			}
			if i == len(s) {
				return false
			}
			continue
		}
		segStart := i
		for i < len(s) && s[i] != '_' && s[i] != '-' {
			i++
		}
		n, ok := variableSegmentWords(s[segStart:i])
		if !ok {
			return false
		}
		words += n
	}
	return words >= 2
}

func variableSegmentWords(seg string) (int, bool) {
	if seg == "" {
		return 0, false
	}
	if allDigits(seg) {
		return 1, len(seg) <= maxVariableWordLen
	}
	end := len(seg)
	for end > 0 && seg[end-1] >= '0' && seg[end-1] <= '9' {
		end--
	}
	letters := seg[:end]
	if letters == "" {
		return 0, false
	}
	if allUpper(letters) {
		if len(seg) > maxVariableWordLen {
			return 0, false
		}
		return 1, true
	}
	words := 0
	for i := 0; i < len(letters); {
		wordStart := i
		if letters[i] >= 'A' && letters[i] <= 'Z' {
			i++
		} else if words > 0 {
			return 0, false
		}
		lowerStart := i
		for i < len(letters) && letters[i] >= 'a' && letters[i] <= 'z' {
			i++
		}
		if i == lowerStart {
			return 0, false
		}
		wordEnd := i
		if i == len(letters) {
			wordEnd = len(seg)
		}
		if wordEnd-wordStart > maxVariableWordLen {
			return 0, false
		}
		words++
	}
	return words, true
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func allUpper(s string) bool {
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return len(s) > 0
}

// findAssignments returns the values in text that look like secrets.
//
// A value can be the name of the next assignment, as in
// "deploy failed: AWS_SECRET_ACCESS_KEY=...", so each search goes on from the
// start of the value it found, not from its end. Such a name is reported too: a
// password made of words can read the same, and it must not lose its mask.
//
// Every search starts after the one before it and stops at the end of its
// match, so a value is read at most twice more and the work stays linear.
func findAssignments(text string) []span {
	var out []span
	for pos := 0; pos < len(text); {
		loc := assignmentRe.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		matchStart := pos
		start, end := pos+loc[2*assignmentValueGroup], pos+loc[2*assignmentValueGroup+1]
		quoted := loc[2*assignmentQuotedGroup] >= 0
		// The byte before a value is never a word byte, so a name at the start
		// of the next slice still begins at a word boundary.
		pos = start

		var name string
		if quoted {
			qStart := matchStart + loc[2*assignmentQuotedGroup]
			name = quotedName(text, qStart, closingQuote(text[qStart:start]))
		} else {
			name = assignmentKey(text, start)
			if name == "" {
				name = text[matchStart+loc[2*assignmentNameGroup] : matchStart+loc[2*assignmentNameGroup+1]]
			}
		}

		origEnd := end
		if namesCredentialValue(name, quoted) && end < len(text) && (text[end] == '.' || text[end] == ':') {
			extEnd := extendStructuredCredential(text, start, end)
			if extEnd > origEnd {
				var handled bool
				out, handled = appendExtendedAssignmentSpans(out, text, start, origEnd, extEnd, func(v string) bool {
					return validAssignmentValue(name, v, quoted)
				})
				if handled {
					pos = extEnd
					continue
				}
				if validAssignmentValue(name, text[start:extEnd], quoted) {
					out = append(out, span{start, extEnd})
					continue
				}
			}
		}
		if !validAssignmentValue(name, text[start:origEnd], quoted) {
			continue
		}
		out = append(out, span{start, origEnd})
	}

	// Pass 2: space-separated double-dash CLI credential flags (--token <val>).
	if strings.Contains(text, "--") {
		out = appendCLIFlagCredentials(out, text)
	}

	// Pass 3: credential-named values whose first segment before "." or ":" is
	// shorter than 20 bytes (e.g. Vault "hvs.…", Telegram "8123456789:AA…").
	if strings.ContainsAny(text, "=:") && strings.ContainsAny(text, ".:") {
		out = appendStructuredCredentials(out, text)
	}

	return dedupeSpans(out)
}

func dedupeSpans(spans []span) []span {
	if len(spans) <= 1 {
		return spans
	}
	seen := make(map[span]struct{}, len(spans))
	out := spans[:0]
	for _, s := range spans {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func validAssignmentValue(name, value string, quoted bool) bool {
	if !highEntropyValue(value) {
		return false
	}
	if strings.ContainsAny(value, ".:") && isNonSecretPathOrURL(value) {
		return false
	}
	if quoted && (!namesCredential(name) || !quotedCredentialValue(value)) {
		return false
	}
	return true
}

func appendCLIFlagCredentials(out []span, text string) []span {
	for pos := 0; pos < len(text); {
		rel := strings.Index(text[pos:], "--")
		if rel < 0 {
			break
		}
		dash := pos + rel
		pos = dash + 2
		if dash > 0 && !isCLIFlagBoundary(text[dash-1]) {
			continue
		}
		nameStart := dash + 2
		nameEnd := nameStart
		for nameEnd < len(text) && (isKeyByte(text[nameEnd]) || text[nameEnd] == '-') {
			nameEnd++
		}
		if nameEnd-nameStart < 3 {
			continue
		}
		flagName := text[nameStart:nameEnd]
		if !isCredentialFlagName(flagName) {
			continue
		}
		i := nameEnd
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i == nameEnd || i >= len(text) {
			continue
		}
		flagQuoted := false
		switch text[i] {
		case '\\':
			k := i
			for k < len(text) && text[k] == '\\' {
				k++
			}
			if k < len(text) && (text[k] == '"' || text[k] == '\'') {
				flagQuoted = true
				i = k + 1
			}
		case '"', '\'':
			flagQuoted = true
			i++
		}
		if i >= len(text) || (!flagQuoted && text[i] == '-') {
			continue
		}
		start := i
		end := scanTokenSegment(text, start)
		if end == start {
			continue
		}
		origEnd := end
		if end < len(text) && (text[end] == '.' || text[end] == ':') {
			extEnd := extendStructuredCredential(text, start, end)
			if extEnd > origEnd {
				var handled bool
				out, handled = appendExtendedAssignmentSpans(out, text, start, origEnd, extEnd, func(v string) bool {
					return highEntropyValue(v) && !isNonSecretPathOrURL(v)
				})
				if handled {
					pos = extEnd
					continue
				}
				extValue := text[start:extEnd]
				if isNonSecretPathOrURL(extValue) {
					if looksLikeRelativePath(text[start:origEnd]) {
						continue
					}
				} else if highEntropyValue(extValue) {
					out = append(out, span{start, extEnd})
					continue
				}
			}
		}
		for eq := 0; eq < 2 && origEnd < len(text) && text[origEnd] == '='; eq++ {
			origEnd++
		}
		value := text[start:origEnd]
		if !highEntropyValue(value) || isNonSecretPathOrURL(value) {
			continue
		}
		out = append(out, span{start, origEnd})
	}
	return out
}

// appendExtendedAssignmentSpans splits an extended credential [start, extEnd)
// around any definite vendor secrets inside text[origEnd+1:extEnd] so every
// surrounding qualifying segment is masked and reported without overlapping
// the definite finding. When no definite secret appears in the extension, it
// returns (out, false) so the caller runs the single-span check.
func appendExtendedAssignmentSpans(
	out []span,
	text string,
	start, origEnd, extEnd int,
	accept func(string) bool,
) ([]span, bool) {
	if extEnd <= origEnd+1 {
		return out, false
	}
	definite := scanRulesRaw(text[origEnd+1:extEnd], definiteRules)
	if len(definite) == 0 {
		return out, false
	}
	sortMatches(definite)

	firstStart := origEnd + 1 + definite[0].Start
	leadEnd := trimTrailingDotColon(text, start, firstStart)
	if leadEnd > origEnd && accept(text[start:leadEnd]) {
		out = append(out, span{start, leadEnd})
	} else {
		out = appendResidualSpan(out, text, start, leadEnd, accept)
	}

	prevEnd := origEnd + 1 + definite[0].End
	for _, m := range definite[1:] {
		mStart, mEnd := origEnd+1+m.Start, origEnd+1+m.End
		if mStart > prevEnd {
			out = appendResidualSpan(out, text, prevEnd, mStart, accept)
		}
		if mEnd > prevEnd {
			prevEnd = mEnd
		}
	}
	if extEnd > prevEnd {
		out = appendResidualSpan(out, text, prevEnd, extEnd, accept)
	}
	return out, true
}

func appendResidualSpan(out []span, text string, lo, hi int, accept func(string) bool) []span {
	segStart, segEnd := trimDotColon(text, lo, hi)
	if segEnd <= segStart {
		return out
	}
	if accept(text[segStart:segEnd]) {
		return append(out, span{segStart, segEnd})
	}
	for p := segStart; p < segEnd; {
		for p < segEnd && (text[p] == '.' || text[p] == ':') {
			p++
		}
		if p >= segEnd {
			break
		}
		q := min(scanTokenSegment(text, p), segEnd)
		for eq := 0; eq < 2 && q < segEnd && text[q] == '='; eq++ {
			q++
		}
		if q > p && accept(text[p:q]) {
			out = append(out, span{p, q})
		}
		if q == p {
			p++
		} else {
			p = q
		}
	}
	return out
}

func trimTrailingDotColon(text string, lo, hi int) int {
	for hi > lo && (text[hi-1] == '.' || text[hi-1] == ':') {
		hi--
	}
	return hi
}

func trimDotColon(text string, lo, hi int) (int, int) {
	for lo < hi && (text[lo] == '.' || text[lo] == ':') {
		lo++
	}
	return lo, trimTrailingDotColon(text, lo, hi)
}

// looksLikeRelativePath reports whether v reads like a slash-separated
// filesystem path (such as "config/Production/login_token_v2") rather than
// a random secret that happens to contain "/" before an extension.
func looksLikeRelativePath(v string) bool {
	if !strings.ContainsRune(v, '/') || strings.ContainsAny(v, "+=") {
		return false
	}
	for seg := range strings.SplitSeq(v, "/") {
		if seg == "" {
			continue
		}
		if !isPathWordSegment(seg) {
			return false
		}
	}
	return true
}

func isPathWordSegment(seg string) bool {
	for part := range strings.FieldsFuncSeq(seg, func(r rune) bool { return r == '_' || r == '-' }) {
		if part == "" {
			continue
		}
		if !isPathWord(part) {
			return false
		}
	}
	return true
}

func isPathWord(part string) bool {
	if _, ok := variableSegmentWords(part); ok {
		return true
	}
	hasUpper := false
	transitions := 0
	prevDigit := false
	for i := range len(part) {
		c := part[i]
		switch {
		case c >= 'a' && c <= 'z':
			if i > 0 && prevDigit {
				transitions++
			}
			prevDigit = false
		case c >= '0' && c <= '9':
			if i > 0 && !prevDigit {
				transitions++
			}
			prevDigit = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		default:
			return false
		}
	}
	if !hasUpper {
		return len(part) <= maxVariableWordLen && transitions <= 3
	}
	return isCamelOrAcronymIdentifier(part)
}

func isCamelOrAcronymIdentifier(s string) bool {
	i := 0
	for i < len(s) {
		if s[i] >= '0' && s[i] <= '9' {
			if i == 0 {
				return false
			}
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			continue
		}
		upperStart := i
		for i < len(s) && s[i] >= 'A' && s[i] <= 'Z' {
			i++
		}
		upperLen := i - upperStart
		lowerStart := i
		for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
			i++
		}
		lowerLen := i - lowerStart
		if upperLen == 0 && lowerLen == 0 {
			return false
		}
		if upperLen > 0 && lowerLen == 0 {
			if upperLen > maxVariableWordLen {
				return false
			}
			continue
		}
		if upperLen > 0 && lowerLen < 2 && (i >= len(s) || !allUpper(s[i:])) {
			return false
		}
		if upperLen+lowerLen > maxVariableWordLen {
			return false
		}
	}
	return true
}

func isCLIFlagBoundary(c byte) bool {
	return isAssignmentSpaceByte(c) || c == '"' || c == '\'' || c == '(' || c == '[' || c == ';' || c == ','
}

func appendStructuredCredentials(out []span, text string) []span {
	for i := range len(text) {
		if text[i] != '=' && text[i] != ':' {
			continue
		}
		// Skip whitespace and optional opening quote (including JSON-escaped quotes).
		j := i + 1
		for j < len(text) && isAssignmentSpaceByte(text[j]) {
			j++
		}
		valStart := j
		quotedVal := false
		if j < len(text) && text[j] == '\\' {
			k := j
			for k < len(text) && text[k] == '\\' {
				k++
			}
			if k < len(text) && (text[k] == '"' || text[k] == '\'') {
				quotedVal = true
				valStart = k + 1
			}
		} else if j < len(text) && (text[j] == '"' || text[j] == '\'') {
			quotedVal = true
			valStart = j + 1
		}
		if valStart >= len(text) {
			continue
		}
		seg1End := scanTokenSegment(text, valStart)
		// Pass 1 already handles first segments >= 20 bytes (and extends them).
		if seg1End == valStart || seg1End-valStart >= 20 || seg1End >= len(text) {
			continue
		}
		if text[seg1End] != '.' && text[seg1End] != ':' {
			continue
		}
		if text[seg1End] == ':' && strings.HasPrefix(text[seg1End:], "://") {
			continue
		}
		end := extendStructuredCredential(text, valStart, seg1End)
		if end <= seg1End || end-valStart < 20 {
			continue
		}
		value := text[valStart:end]
		if !highEntropyValue(value) || isNonSecretPathOrURL(value) {
			continue
		}

		// Determine the key name before text[i] (quoted JSON member or unquoted key).
		k := i
		for k > 0 && isAssignmentSpaceByte(text[k-1]) {
			k--
		}
		var name string
		quotedKey := false
		if k > 0 && (text[k-1] == '"' || text[k-1] == '\'') && text[i] == ':' && quotedVal {
			quote := text[k-1]
			qEnd := k - 1
			for qEnd > 0 && text[qEnd-1] == '\\' {
				qEnd--
			}
			name = quotedName(text, qEnd, quote)
			quotedKey = true
		} else {
			if k > 0 && (text[k-1] == '"' || text[k-1] == '\'') {
				k--
			}
			keyStart := k
			for keyStart > 0 && isAssignmentKeyByte(text[keyStart-1]) {
				keyStart--
			}
			name = text[keyStart:k]
		}
		if !namesCredentialValue(name, quotedKey) {
			continue
		}
		if quotedKey && (!namesCredential(name) || !quotedCredentialValue(value)) {
			continue
		}
		out = append(out, span{valStart, end})
	}
	return out
}

// extendStructuredCredential extends a credential-named value over additional
// "." or ":" segments (for multi-part dotted tokens like PASETO/Vault or
// colon-delimited tokens like Telegram), without swallowing a second
// standalone high-entropy credential in a "user:secret" pair.
func extendStructuredCredential(text string, start, end int) int {
	const maxStructuredSegments = 16
	origEnd := end
	for segs := 0; segs < maxStructuredSegments && end < len(text); segs++ {
		c := text[end]
		if c == '.' {
			next := scanTokenSegment(text, end+1)
			if next == end+1 {
				break
			}
			end = next
			continue
		}
		if c == ':' {
			// Stop before "://" URLs.
			if strings.HasPrefix(text[end:], "://") {
				break
			}
			next := scanTokenSegment(text, end+1)
			if next == end+1 {
				break
			}
			// Preserve split matching of credential pairs ("<secret1>:<secret2>")
			// when both halves are already standalone high-entropy values and the
			// first half can start the next assignment match.
			left := text[start:end]
			right := text[end+1 : next]
			if !strings.ContainsAny(left, ".:") && highEntropyValue(left) && highEntropyValue(right) && endsWithUnquotedKey(left) {
				break
			}
			end = next
			continue
		}
		break
	}
	// Include optional trailing base64 "=" padding if extension moved end.
	if end != origEnd {
		for eq := 0; eq < 2 && end < len(text) && text[end] == '='; eq++ {
			end++
		}
	}
	// Strip trailing sentence/label punctuation.
	for end > start && (text[end-1] == '.' || text[end-1] == ':') {
		end--
	}
	return end
}

func scanTokenSegment(text string, i int) int {
	for i < len(text) {
		c := text[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '_' || c == '-' {
			i++
			continue
		}
		break
	}
	return i
}

// endsWithUnquotedKey reports whether the trailing word segment of s (at a
// word boundary, e.g. after "-" or at start of s) can start the next unquoted
// assignment match before ":".
func endsWithUnquotedKey(s string) bool {
	end := len(s)
	start := end
	for start > 0 && isKeyByte(s[start-1]) {
		start--
	}
	seg := s[start:end]
	i := 0
	for i < len(seg) && seg[i] == '_' {
		i++
	}
	if len(seg)-i < 3 {
		return false
	}
	c := seg[i]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// nonSecretLocationSuffixes are normalized suffixes that indicate a location,
// identifier, or metadata setting rather than a secret value itself (e.g.
// --token-file, TOKEN_URL, SECRET_HOST, PASSWORD_PATH).
var nonSecretLocationSuffixes = []string{
	"id", "url", "uri", "host", "hostname", "endpoint",
	"file", "filepath", "path", "dir", "directory",
	"env", "stdin", "prompt", "timeout", "ttl", "expiry", "length",
}

func hasNonSecretLocationSuffix(norm string) bool {
	for _, suffix := range nonSecretLocationSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

// nonSecretKeyNames are key names ending in "key" that refer to public or
// structural keys rather than credentials.
var nonSecretKeyNames = []string{
	"publickey", "objectkey", "cachekey", "primarykey", "foreignkey",
	"sortkey", "partitionkey", "sshkey", "hostkey", "pubkey", "routingkey",
	"groupkey", "hashkey", "indexkey", "lookupkey", "metadatakey",
}

// namesCredentialValue reports whether name indicates a credential value that
// may carry dots or colons (such as Vault "hvs.…" or Telegram "123456:AA…").
func namesCredentialValue(name string, strict bool) bool {
	norm := nameSeparators.Replace(strings.ToLower(name))
	if norm == "" || hasNonSecretLocationSuffix(norm) || strings.Contains(norm, "tokeniz") {
		return false
	}
	if namesCredential(name) {
		return true
	}
	if strict {
		return false
	}
	if norm == "key" || strings.HasSuffix(norm, "key") {
		for _, benign := range nonSecretKeyNames {
			if strings.HasSuffix(norm, benign) {
				return false
			}
		}
		return true
	}
	return false
}

func isCredentialFlagName(name string) bool {
	norm := nameSeparators.Replace(strings.ToLower(name))
	if norm == "" || hasNonSecretLocationSuffix(norm) || strings.HasSuffix(norm, "name") || strings.Contains(norm, "tokeniz") {
		return false
	}
	return namesCredential(name)
}

// pathFileExtensions are lowercase filename extensions that distinguish a
// relative file path containing "/" (e.g. "config/prod/login_token_v2.json")
// from an opaque token or base64 secret.
var pathFileExtensions = []string{
	".json", ".yaml", ".yml", ".toml", ".env", ".pem", ".key", ".crt", ".cer",
	".p12", ".pfx", ".txt", ".conf", ".cfg", ".ini", ".xml", ".csv", ".log",
	".md", ".go", ".ts", ".js", ".py", ".sh", ".sql",
}

func isNonSecretPathOrURL(v string) bool {
	if strings.Contains(v, "://") ||
		strings.HasPrefix(v, "./") ||
		strings.HasPrefix(v, "../") ||
		strings.HasPrefix(v, "~/") {
		return true
	}
	if strings.ContainsRune(v, '/') {
		lower := strings.ToLower(v)
		for _, ext := range pathFileExtensions {
			if strings.HasSuffix(lower, ext) {
				return true
			}
		}
		if strings.HasPrefix(v, "/") && looksLikeUnixPath(v) {
			return true
		}
	}
	return false
}

// unixPathRoots are standard top-level Unix/macOS directories used to
// distinguish an absolute filesystem path from a base64 credential that
// happens to start with "/".
var unixPathRoots = []string{
	"/etc/", "/var/", "/usr/", "/opt/", "/tmp/", "/home/", "/Users/",
	"/root/", "/run/", "/srv/", "/mnt/", "/dev/", "/proc/", "/sys/", "/private/",
}

func looksLikeUnixPath(v string) bool {
	if strings.ContainsAny(v, "+=") {
		return false
	}
	for _, root := range unixPathRoots {
		if strings.HasPrefix(v, root) {
			return true
		}
	}
	// Require at least two path segments and no uppercase letters so random
	// mixed-case base64 tokens starting with "/" are not mistaken for paths.
	if strings.IndexByte(v[1:], '/') < 0 {
		return false
	}
	for i := 1; i < len(v); i++ {
		if v[i] >= 'A' && v[i] <= 'Z' {
			return false
		}
	}
	return true
}

func closingQuote(sep string) byte {
	for i := range len(sep) {
		if sep[i] == '"' || sep[i] == '\'' {
			return sep[i]
		}
	}
	return '"'
}

// quotedCredentialValue reports whether s, which has already passed
// highEntropyValue, looks like a credential rather than a placeholder
// identifier or filesystem path under a quoted JSON credential name.
// Mixed-case and letter+digit values pass as opaque tokens; single-case values
// also pass when they contain letters, no path separator, no placeholder
// repeat or run, and do not read as a multi-word variable or header name.
func quotedCredentialValue(s string) bool {
	body := strings.TrimRight(s, "=")
	var hasDigit, hasUpper, hasLower, hasSlash bool
	for i := range len(body) {
		c := body[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c == '/':
			hasSlash = true
		}
	}
	if !hasUpper && !hasLower {
		return false
	}
	if hasDigit || (hasUpper && hasLower) {
		return true
	}
	return !hasSlash && !isVariableName(body) && bodyHasNoPlaceholderShape(body)
}

// quotedName returns the quoted key ending at text[end]. When a matching
// opening quote sits earlier on the same line, it returns the full quoted name
// (such as "1st.token/name" or "x-api-key-1"); otherwise it walks back over
// assignment key bytes ("-", ".", "_", letters, and digits).
func quotedName(text string, end int, quote byte) string {
	const maxNameBytes = 256
	lo := max(0, end-maxNameBytes)
	for i := end; i > lo; i-- {
		c := text[i-1]
		if c == quote {
			return text[i:end]
		}
		if c == '\n' || c == '\r' {
			break
		}
	}
	start := end
	for start > 0 && isAssignmentKeyByte(text[start-1]) {
		start--
	}
	return text[start:end]
}

// credentialNameWords are the words that say a quoted name holds a credential,
// in lower case and without "-", "_", and ".".
var credentialNameWords = []string{
	"token", "secret", "password", "passwd", "credential",
	"apikey", "accesskey", "privatekey", "authkey", "accountkey",
	"encryptionkey", "signingkey", "masterkey", "sharedkey",
}

var nameSeparators = strings.NewReplacer("-", "", "_", "", ".", "")

// namesCredential reports whether a quoted name says its value is a
// credential. It is stricter than namesSecret: every value in JSON has a name,
// and "author", "public_key", "object_key", and "key_id" name ordinary ones.
func namesCredential(name string) bool {
	name = nameSeparators.Replace(strings.ToLower(name))
	if strings.HasSuffix(name, "id") || strings.Contains(name, "tokeniz") {
		return false
	}
	if name == "auth" || name == "authorization" {
		return true
	}
	for _, word := range credentialNameWords {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}
