package secrets

import (
	"regexp"
	"strings"
)

var (
	repoOwnerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoNameRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
)

// repositoryKeySuffixes are how a key that holds an "owner/name" repository
// path ends: GH_REPO, repository, nameWithOwner, full_name.
var repositoryKeySuffixes = []string{"repo", "repository", "namewithowner", "full_name"}

// isRepositoryReference reports whether m is a high-entropy-assignment
// candidate whose value names a repository. "git@host:owner/name.git" reads as
// the key "com" and a value, and "GH_REPO=owner/name" clears the entropy gate
// because an account name with digits looks random. Neither is a secret, and a
// masked one leaves a transcript's remotes and commands unreadable.
//
// The value's shape alone cannot decide this: base64 has "/" in its alphabet,
// so a secret can look like "owner/name". The context has to say it: ".git"
// right after the value, the "git@host:" of an SSH remote right before it, or
// a key that ends in a word for a repository. A key that names a secret
// (DEPLOY_TOKEN_REPO) is never exempt. Scan still reports the candidate.
func isRepositoryReference(text string, m Match) bool {
	if m.Rule != "high-entropy-assignment" {
		return false
	}
	v := text[m.Start:m.End]
	if !strings.Contains(v, "/") || strings.ContainsAny(v, "+=") {
		return false
	}
	gitStart, isGitHost := afterGitHost(text, m.Start)
	key := strings.ToLower(assignmentKey(text, m.Start))
	if (!isGitHost && namesSecret(key)) || (isGitHost && namesSecret(strings.ToLower(assignmentKey(text, gitStart)))) {
		return false
	}
	if rest, ok := strings.CutPrefix(text[m.End:], ".git"); ok && (rest == "" || !isKeyByte(rest[0])) {
		return true
	}
	owner, name, _ := strings.Cut(v, "/")
	if !repoOwnerRe.MatchString(owner) || !repoNameRe.MatchString(name) {
		return false
	}
	if isGitHost {
		return true
	}
	for _, suffix := range repositoryKeySuffixes {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

// secretKeyWords are the words in a key that say its value is a secret.
var secretKeyWords = []string{"token", "secret", "password", "passwd", "credential", "auth", "key"}

// namesSecret reports whether key, in lower case, names a secret.
func namesSecret(key string) bool {
	for _, word := range secretKeyWords {
		if strings.Contains(key, word) {
			return true
		}
	}
	return false
}

// afterGitHost reports whether the value at text[valueStart] stands right
// after "git@host:", the way an SSH remote names its host. git is the user
// every git host is reached by, and no one's account.
func afterGitHost(text string, valueStart int) (int, bool) {
	i := valueStart - 1
	if i < 0 || text[i] != ':' {
		return 0, false
	}
	host := i
	for host > 0 && (isKeyByte(text[host-1]) || text[host-1] == '.' || text[host-1] == '-') {
		host--
	}
	if host == i || host == 0 || text[host-1] != '@' {
		return 0, false
	}
	user := text[:host-1]
	if !strings.HasSuffix(user, "git") || (len(user) > 3 && isKeyByte(user[len(user)-4])) {
		return 0, false
	}
	return len(user) - 3, true
}

// digestHexLengths maps a key that names a hash to the number of hex digits
// that hash has.
var digestHexLengths = map[string]int{
	"md5": 32, "sha1": 40, "sha256": 64, "sha384": 96, "sha512": 128,
}

// isDigestReference reports whether m is a high-entropy-assignment candidate
// whose value is a hash the key names: "sha256:<64 hex digits>", as an image
// digest or a checksum line writes it. A hash is random by design, so it always
// clears the entropy gate, and a masked one leaves an image reference or a
// lockfile unreadable.
//
// As with isRepositoryReference, the key decides, not the shape. The key has
// to be the hash's name and nothing more: a hex string of the same length
// under any other key is still masked, "password_md5" and "token_sha256"
// among them.
func isDigestReference(text string, m Match) bool {
	if m.Rule != "high-entropy-assignment" {
		return false
	}
	v := text[m.Start:m.End]
	if strings.Trim(v, "0123456789abcdefABCDEF") != "" {
		return false
	}
	keyStart, key := assignmentKeySpan(text, m.Start)
	if namesSecret(strings.ToLower(assignmentKey(text, keyStart))) {
		return false
	}
	n, ok := digestHexLengths[strings.ToLower(key)]
	return ok && len(v) == n
}

// benignReference reports whether m is a candidate the context shows to be a
// reference to something public rather than a secret.
func benignReference(text string, m Match, secretKey bool) bool {
	if isAssetReferencePath(text, m) {
		return true
	}
	if secretKey || (!isRepositoryReference(text, m) && !isDigestReference(text, m)) {
		return false
	}
	return !enclosingJSONSecretKey(text, m.Start)
}

// assignmentKey returns the key of the assignment whose value starts at
// text[valueStart]: it reads back over an opening quote, the "=" or ":", and
// the whitespace around it. It returns "" when no key stands there.
func assignmentKey(text string, valueStart int) string {
	_, key := assignmentKeySpan(text, valueStart)
	return key
}

func assignmentKeySpan(text string, valueStart int) (int, string) {
	i := valueStart
	if i > 0 && (text[i-1] == '"' || text[i-1] == '\'') {
		i--
		for i > 0 && text[i-1] == '\\' {
			i--
		}
	}
	for i > 0 && isAssignmentSpaceByte(text[i-1]) {
		i--
	}
	if i == 0 || (text[i-1] != '=' && text[i-1] != ':') {
		return 0, ""
	}
	i--
	for i > 0 && isAssignmentSpaceByte(text[i-1]) {
		i--
	}
	if i > 0 && (text[i-1] == '"' || text[i-1] == '\'') {
		i--
		for i > 0 && text[i-1] == '\\' {
			i--
		}
	}
	end := i
	for i > 0 && isAssignmentKeyByte(text[i-1]) {
		i--
	}
	return i, text[i:end]
}

func isAssignmentSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isAssignmentKeyByte(c byte) bool {
	return isKeyByte(c) || c == '-' || c == '.'
}

func isKeyByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}
