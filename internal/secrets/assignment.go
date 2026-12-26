package secrets

import (
	"regexp"
	"strings"
)

// assignmentRe reads a name and its value: NAME=value, name: "value", or the
// quoted name of a JSON member, whose quotes are escaped when the JSON is
// itself inside a string.
var assignmentRe = regexp.MustCompile(
	`(?i)\b([a-z][a-z0-9_]{2,})(?:\s*[=:]\s*['"]?|(\\*['"]\s*:\s*\\*['"]))` +
		`([A-Za-z0-9+/_\-]{20,}={0,2})`)

const (
	assignmentNameGroup   = 1
	assignmentQuotedGroup = 2 // set only when the name is quoted
	assignmentValueGroup  = 3
)

// variableNameRe matches words joined by "_" or "-", each in one letter case
// or in camel case with its digits last, as variable and header names are
// written. A random value of this length does not keep to that.
var variableNameRe = func() *regexp.Regexp {
	const word = `(?:(?:[A-Z]+|[A-Z]?[a-z]+(?:[A-Z][a-z]+)*)[0-9]*|[0-9]+)`
	return regexp.MustCompile(`^` + word + `(?:[_-]+` + word + `)*$`)
}()

// findAssignments returns the values in text that look like secrets.
//
// A value can be the name of the next assignment, as in
// "deploy failed: AWS_SECRET_ACCESS_KEY=...", so each search goes on from the
// start of the value it found, not from its end. Then the name is not
// reported in place of the secret. A value that does not read as a name stays:
// it can be a credential itself, as in "credentials: <id>:<secret>".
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
		nameStart, nameEnd := pos+loc[2*assignmentNameGroup], pos+loc[2*assignmentNameGroup+1]
		start, end := pos+loc[2*assignmentValueGroup], pos+loc[2*assignmentValueGroup+1]
		quoted := loc[2*assignmentQuotedGroup] >= 0
		// The byte before a value is never a word byte, so a name at the start
		// of the next slice still begins at a word boundary.
		pos = start
		value := text[start:end]
		if !highEntropyValue(value) {
			continue
		}
		if quoted && (!namesCredential(quotedName(text, nameStart, nameEnd)) || !opaqueTokenValue(value)) {
			continue
		}
		if n := len(out); n > 0 && nameStart < out[n-1].end {
			prev := strings.TrimRight(text[out[n-1].start:out[n-1].end], "=")
			if out[n-1].start+len(prev) == nameEnd && variableNameRe.MatchString(prev) {
				out = out[:n-1]
			}
		}
		out = append(out, span{start, end})
	}
	return out
}

// quotedName extends the name at text[start:end] back over the "-" and "."
// that assignmentRe does not read as part of a name: "x-api-key".
func quotedName(text string, start, end int) string {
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
