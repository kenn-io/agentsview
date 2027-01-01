package secrets

import (
	"regexp"
	"strings"
)

type truncatedPrefixRule struct {
	re         *regexp.Regexp
	prefix     string
	allowUnder bool // allow '_' immediately before prefix (e.g. aws_AKIA…)
}

var (
	truncatedPEMRe       = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?(?:-----)?[\s\S]*$`)
	truncatedBearerRe    = regexp.MustCompile(`(?i)\bbearer[ \t]+([A-Za-z0-9._~+/\-=]+)$`)
	truncatedBasicAuthRe = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://([^\s:/@]*):([^\s/?#"'<>@]+)$`)

	// truncatedPrefixRules match vendor-prefixed credentials, JWTs, and Vault
	// tokens cut off at the end of a truncated string before reaching their
	// full length. Body charsets exclude '…' and '•' so already-masked spans
	// are never matched again.
	truncatedPrefixRules = []truncatedPrefixRule{
		{re: regexp.MustCompile(`(AKIA)[0-9A-Z]+$`), prefix: "AKIA", allowUnder: true},
		{re: regexp.MustCompile(`(ASIA)[0-9A-Z]+$`), prefix: "ASIA", allowUnder: true},
		{re: regexp.MustCompile(`(sk-ant-)[0-9A-Za-z_\-]+$`), prefix: "sk-ant-"},
		{re: regexp.MustCompile(`(sk-svcacct-)[0-9A-Za-z_\-]+$`), prefix: "sk-svcacct-"},
		{re: regexp.MustCompile(`(sk-admin-)[0-9A-Za-z_\-]+$`), prefix: "sk-admin-"},
		{re: regexp.MustCompile(`(sk-proj-)[0-9A-Za-z_\-]+$`), prefix: "sk-proj-"},
		{re: regexp.MustCompile(`(glpat-)[0-9A-Za-z_\-]+$`), prefix: "glpat-"},
		{re: regexp.MustCompile(`(npm_)[0-9A-Za-z]+$`), prefix: "npm_"},
		{re: regexp.MustCompile(`(pypi-AgEIcHlwaS5vcmcC)[0-9A-Za-z_\-]*$`), prefix: "pypi-AgEIcHlwaS5vcmcC"},
		{re: regexp.MustCompile(`(pypi-)[0-9A-Za-z_\-]+$`), prefix: "pypi-"},
		{re: regexp.MustCompile(`(hf_)[0-9A-Za-z]+$`), prefix: "hf_"},
		{re: regexp.MustCompile(`(SG\.)[0-9A-Za-z_\-\.]+$`), prefix: "SG."},
		{re: regexp.MustCompile(`(github_pat_)[0-9A-Za-z_]+$`), prefix: "github_pat_"},
		{re: regexp.MustCompile(`(ghp_)[0-9A-Za-z]+$`), prefix: "ghp_"},
		{re: regexp.MustCompile(`(xoxb-)[0-9A-Za-z\-]+$`), prefix: "xoxb-"},
		{re: regexp.MustCompile(`(xoxa-)[0-9A-Za-z\-]+$`), prefix: "xoxa-"},
		{re: regexp.MustCompile(`(xoxp-)[0-9A-Za-z\-]+$`), prefix: "xoxp-"},
		{re: regexp.MustCompile(`(xoxr-)[0-9A-Za-z\-]+$`), prefix: "xoxr-"},
		{re: regexp.MustCompile(`(xoxs-)[0-9A-Za-z\-]+$`), prefix: "xoxs-"},
		{re: regexp.MustCompile(`(sk_live_)[0-9A-Za-z]+$`), prefix: "sk_live_"},
		{re: regexp.MustCompile(`(rk_live_)[0-9A-Za-z]+$`), prefix: "rk_live_"},
		{re: regexp.MustCompile(`(AIza)[0-9A-Za-z_\-]+$`), prefix: "AIza"},
		{re: regexp.MustCompile(`(eyJ)[0-9A-Za-z_\-\.]+$`), prefix: "eyJ"},
		{re: regexp.MustCompile(`(hvs\.)[0-9A-Za-z_\-]+$`), prefix: "hvs."},
	}
)

// RedactTruncated redacts text like Redact and additionally masks a partial
// secret cut off at the end of text (such as a legacy friction finding cut at
// 500 runes or a pattern title cut at 80 runes). Already-masked spans and
// ordinary non-secret tails are left unchanged.
func RedactTruncated(text string) string {
	return redactTruncatedTail(Redact(text))
}

func redactTruncatedTail(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "-----BEGIN ") {
		if loc := truncatedPEMRe.FindStringIndex(s); loc != nil {
			return s[:loc[0]] + "[redacted private key block]"
		}
	}
	for _, pr := range truncatedPrefixRules {
		if !strings.Contains(s, pr.prefix) {
			continue
		}
		loc := pr.re.FindStringIndex(s)
		if loc == nil {
			continue
		}
		start := loc[0]
		if start > 0 {
			prev := s[start-1]
			if pr.allowUnder {
				if isASCIIAlnum(prev) {
					continue
				}
			} else if isKeyByte(prev) {
				continue
			}
		}
		return s[:start] + pr.prefix + "…"
	}
	if loc := truncatedBearerRe.FindStringSubmatchIndex(s); loc != nil {
		val := s[loc[2]:loc[3]]
		if !strings.HasPrefix(val, "-") && !strings.ContainsAny(val, "…•") {
			return s[:loc[2]] + "…"
		}
	}
	if strings.Contains(s, "://") {
		if loc := truncatedBasicAuthRe.FindStringSubmatchIndex(s); loc != nil {
			user := s[loc[2]:loc[3]]
			pass := s[loc[4]:loc[5]]
			if !strings.ContainsAny(pass, "…•") && (user == "" || !allDigits(pass) || len(pass) > 5) {
				return s[:loc[4]] + "…"
			}
		}
	}
	return redactTruncatedCredentialTail(s)
}

// redactTruncatedCredentialTail masks a cut-off value at the end of s when it
// stands immediately after a credential-named assignment key (token=, api_key:,
// "password": ") or a space-separated CLI credential flag (--token, --password).
func redactTruncatedCredentialTail(s string) string {
	// Walk backwards over the trailing token until whitespace or a structural
	// delimiter. Stop early if an already-masked span is encountered.
	i := len(s)
	for i > 0 {
		c := s[i-1]
		if isAssignmentSpaceByte(c) || c == '"' || c == '\'' || c == ',' || c == ';' || c == '}' || c == ']' || c == ')' {
			break
		}
		if c == '=' || c == ':' {
			val := s[i:]
			if val != "" && !strings.HasPrefix(val, "-") && !strings.ContainsAny(val, "…•") && !isNonSecretPathOrURL(val) {
				if key := assignmentKey(s, i); namesCredentialValue(key, false) {
					return s[:i] + "…"
				}
			}
		}
		i--
	}
	val := s[i:]
	if val == "" || strings.HasPrefix(val, "-") || strings.ContainsAny(val, "…•") || isNonSecretPathOrURL(val) {
		return s
	}
	if key := assignmentKey(s, i); namesCredentialValue(key, false) {
		return s[:i] + "…"
	}
	if hasPrecedingCredentialFlag(s, i) {
		return s[:i] + "…"
	}
	return s
}

func hasPrecedingCredentialFlag(s string, valStart int) bool {
	j := valStart
	if j > 0 && (s[j-1] == '"' || s[j-1] == '\'') {
		j--
	}
	// Must have at least one space/tab between the --flag and the value.
	spaces := j
	for j > 0 && (s[j-1] == ' ' || s[j-1] == '\t') {
		j--
	}
	if j == spaces {
		return false
	}
	end := j
	for j > 0 && (isKeyByte(s[j-1]) || s[j-1] == '-') {
		j--
	}
	tok := s[j:end]
	if !strings.HasPrefix(tok, "--") || len(tok) <= 2 {
		return false
	}
	if j > 0 && !isAssignmentSpaceByte(s[j-1]) && s[j-1] != '"' && s[j-1] != '\'' {
		return false
	}
	return isCredentialFlagName(tok[2:])
}
