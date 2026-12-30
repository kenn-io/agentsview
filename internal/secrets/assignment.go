package secrets

import (
	"regexp"
	"strings"
)

// assignmentRe reads a name and its value: NAME=value, name: "value", or the
// quoted name of a JSON member, whose quotes are escaped when the JSON is
// itself inside a string.
var assignmentRe = regexp.MustCompile(
	`(?i)(?:\b([a-z][a-z0-9_]{2,})\s*[=:]\s*['"]?|(\\*['"]\s*:\s*\\*['"]))` +
		`([A-Za-z0-9+/_\-]{20,}={0,2})`)

const (
	assignmentNameGroup   = 1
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
// start of the value it found, not from its end. Then the name is not
// reported in place of the secret. A value stays when it does not read as the
// name of a credential, or when it sits before a bare ":" credential-pair
// separator, as in "credentials: <id>:<secret>". It also stays when its own name
// says it is a credential or it was set with "=", because a password made of
// words, such as "blue-river-password-lamp", can read like a name.
//
// Every search starts after the one before it and stops at the end of its
// match, so a value is read at most twice more and the work stays linear.
func findAssignments(text string) []span {
	var out []span
	lastWasGiven := false // whether the last span in out was given as a secret
	for pos := 0; pos < len(text); {
		loc := assignmentRe.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[2*assignmentValueGroup], pos+loc[2*assignmentValueGroup+1]
		quoted := loc[2*assignmentQuotedGroup] >= 0
		var nameStart, nameEnd int
		if quoted {
			nameEnd = pos + loc[2*assignmentQuotedGroup]
		} else {
			nameStart, nameEnd = pos+loc[2*assignmentNameGroup], pos+loc[2*assignmentNameGroup+1]
		}
		// The byte before a value is never a word byte, so a name at the start
		// of the next slice still begins at a word boundary.
		pos = start
		value := text[start:end]
		if !highEntropyValue(value) {
			continue
		}
		if quoted {
			name := quotedName(text, nameEnd, closingQuote(text[nameEnd:start]))
			if !namesCredential(name) || !quotedCredentialValue(value) {
				continue
			}
			nameStart = nameEnd - len(name)
		}
		if n := len(out); n > 0 && nameStart < out[n-1].end {
			prev := strings.TrimRight(text[out[n-1].start:out[n-1].end], "=")
			if out[n-1].start+len(prev) == nameEnd && text[nameEnd:start] != ":" &&
				!lastWasGiven && isVariableName(prev) && namesCredential(prev) {
				out = out[:n-1]
			}
		}
		out = append(out, span{start, end})
		lastWasGiven = strings.Contains(text[nameEnd:start], "=") || namesCredential(text[nameStart:nameEnd])
	}
	return out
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
