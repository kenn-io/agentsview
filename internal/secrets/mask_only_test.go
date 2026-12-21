package secrets

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAlnum  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	testBase64 = testAlnum + "+/"
)

// fakeSecret returns n characters of alphabet, the same for the same seed.
// Test values are generated so no secret-shaped literal sits in this file.
func fakeSecret(seed uint32, n int, alphabet string) string {
	b := make([]byte, n)
	for i := range b {
		seed = seed*1664525 + 1013904223
		b[i] = alphabet[(seed>>16)%uint32(len(alphabet))]
	}
	return string(b)
}

// fakeKeyLines returns n lines of a private key's body, 64 characters each.
func fakeKeyLines(n int) []string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fakeSecret(uint32(100+i), 64, testBase64)
	}
	return lines
}

// pemLine returns a key block's BEGIN or END line for label, as in
// pemLine("BEGIN", "RSA PRIVATE KEY"). Tests assemble the line so that no
// whole marker is written in this file.
func pemLine(edge, label string) string {
	return "-----" + edge + " " + label + "-----"
}

func TestRedactMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	body := strings.Join(lines, "\n")
	open := pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + body
	tests := map[string]struct {
		text string
		want string
	}{
		"cut after a full line": {
			text: open + "\n(output truncated)",
			want: "[redacted private key block]\n(output truncated)",
		},
		"cut mid line 30 chars": {
			text: open + "\n" + fakeSecret(200, 30, testBase64),
			want: "[redacted private key block]",
		},
		"cut mid line 1 char": {
			text: open + "\n" + fakeSecret(202, 1, testBase64),
			want: "[redacted private key block]",
		},
		"cut mid line 10 chars with trailing text": {
			text: open + "\n" + fakeSecret(203, 10, testBase64) + "\n(output truncated)",
			want: "[redacted private key block]\n(output truncated)",
		},
		"cut mid line 15 chars with padding": {
			text: open + "\n" + fakeSecret(204, 13, testAlnum) + "==",
			want: "[redacted private key block]",
		},
		"crlf line ends": {
			text: strings.ReplaceAll(open+"\n", "\n", "\r\n"),
			want: "[redacted private key block]\r\n",
		},
		"legacy headers": {
			text: pemLine("BEGIN", "RSA PRIVATE KEY") + "\nProc-Type: 4,ENCRYPTED\n" +
				"DEK-Info: AES-128-CBC,0123456789ABCDEF\n\n" + body,
			want: "[redacted private key block]",
		},
		"escaped in a cut-off JSON line": {
			text: `{"key": "` + strings.ReplaceAll(open+"\n"+fakeSecret(205, 8, testBase64), "\n", `\n`) + `"`,
			want: `{"key": "[redacted private key block]"`,
		},
		"short lowercase prose":   {text: open + "\ncompleted", want: "[redacted private key block]\ncompleted"},
		"short capitalized prose": {text: open + "\nDone", want: "[redacted private key block]\nDone"},
		"ellipsis":                {text: open + "\nZ9aBcD7e...", want: "[redacted private key block]..."},
		"prose after unclosed block is not consumed as short tail": {
			text: open + "\nthen the body follows on the next lines.",
			want: "[redacted private key block]\nthen the body follows on the next lines.",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := Redact(tc.text)
			assert.Equal(t, tc.want, got)
			for _, line := range lines {
				assert.NotContains(t, got, line, "Redact leaked a line of the key")
			}
			assert.Contains(t, got, "[redacted private key block]")
		})
	}
}

func TestRedactJSONMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	raw, err := json.Marshal(map[string]string{
		"content": pemLine("BEGIN", "OPENSSH PRIVATE KEY") + "\n" + strings.Join(lines, "\n") + "\n(output truncated)",
	})
	require.NoError(t, err)

	got := RedactJSON(string(raw))
	require.True(t, json.Valid([]byte(got)), "RedactJSON must keep the value valid JSON: %s", got)
	for _, line := range lines {
		assert.NotContains(t, got, line, "RedactJSON leaked a line of the key")
	}
}

func TestRedactWindowMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	full := "see key " + pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + strings.Join(lines, "\n") + "\n(output truncated)"
	lo := strings.Index(full, lines[1]) - 10

	got := RedactWindow(full, lo, lo+30)
	assert.NotContains(t, got, lines[0][54:], "RedactWindow leaked key material at the start")
	assert.NotContains(t, got, lines[1][:19], "RedactWindow leaked key material at the end")
	assert.Contains(t, got, "[redacted private key block]")
}

func TestRedactMasksPGPPrivateKeyBlock(t *testing.T) {
	lines := fakeKeyLines(3)
	block := pemLine("BEGIN", "PGP PRIVATE KEY BLOCK") + "\nVersion: Example 1.0\n\n" +
		strings.Join(lines, "\n") + "\n" + fakeSecret(201, 10, testAlnum) + "==\n=AbC1\n" +
		pemLine("END", "PGP PRIVATE KEY BLOCK")

	assert.Equal(t, "[redacted private key block]\nafter", Redact(block+"\nafter"))
	assert.Empty(t, Scan(block), "a mask-only shape must not become a finding")
}

func TestRedactKeepsPrivateKeyMarkersWithoutAKeyBody(t *testing.T) {
	body := strings.Join(fakeKeyLines(3), "\n")
	for _, text := range []string{
		"the phrase " + pemLine("BEGIN", "RSA PRIVATE KEY") + " marks where a key starts",
		pemLine("BEGIN", "OPENSSH PRIVATE KEY") + "\nthen the body follows on the next lines of the file.",
		pemLine("BEGIN", "PRIVATE KEY") + "\n...\n" + pemLine("END", "PRIVATE KEY"),
		pemLine("BEGIN", "PRIVATE KEY") + "\nMIIEvQIBADANBgkqhkiG9w0B\n",
		pemLine("BEGIN", "PUBLIC KEY") + "\n" + body + "\n" + pemLine("END", "PUBLIC KEY"),
		pemLine("BEGIN", "CERTIFICATE") + "\n" + body,
	} {
		assert.Equal(t, text, Redact(text))
	}
}

func TestRedactMasksURLPasswordsTheBasicAuthRuleReadsShort(t *testing.T) {
	password := fakeSecret(3, 16, testAlnum)
	first, second := fakeSecret(4, 9, testAlnum), fakeSecret(5, 9, testAlnum)

	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+password+"@cache.internal:6379/0"),
		"a password with no user name before it")
	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+first+":"+second+"@cache.internal:6379/0"),
		"a password with no user name and a colon in it")
	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+first+":"+second+"@"+password+"@cache.internal:6379/0"),
		"a password with no user name, a colon, and an unescaped @ in it")
	assert.Equal(t, "https://alice:…@example.invalid/x",
		Redact("https://alice:"+first+"@"+second+"@example.invalid/x"),
		"a password with an unescaped @ in it")
	assert.Equal(t, "https://alice:…@example.invalid/x",
		Redact("https://alice:"+first+":"+second+"@example.invalid/x"),
		"a password with a colon in it")

	for _, text := range []string{
		"http://localhost:8080/path",
		"https://example.invalid:8443/users/@me",
		"ssh://git@example.invalid/owner/repo.git",
		"https://:8443?email=foo@example.invalid",
		"https://:8443#section@top",
		`{"url":"http://localhost:8080","email":"user@example.invalid"}`,
	} {
		assert.Equal(t, text, Redact(text))
	}
	// Ensure mask-only rule itself does not treat @ in query/fragment as userinfo.
	// (The pre-existing basic-auth-url rule in rules.go already flags host:port?a=b@c.)
	for _, text := range []string{
		"https://example.invalid:8443?email=foo@example.invalid",
		"https://example.invalid:8443#section@top",
	} {
		assert.Empty(t, scanMaskOnly(text), "basic-auth-url-userinfo must not match %q", text)
	}
}

func TestRedactMasksAWSKeyJoinedByUnderscore(t *testing.T) {
	const key = "AKIA" + "7QHWN2DKR4FYPLJM"
	const secondKey = "ASIA" + "9MNOP3QRS5TUV6WX"
	for _, text := range []string{
		"aws_" + key,
		key + "_old",
		"creds_" + key + "_backup.csv",
		key + "_" + secondKey,
	} {
		got := Redact(text)
		assert.NotContains(t, got, key, "Redact leaked the key in %q", text)
		assert.Contains(t, got, key[:4]+"…"+key[16:])
		if strings.Contains(text, secondKey) {
			assert.NotContains(t, got, secondKey, "Redact leaked adjacent key in %q", text)
			assert.Contains(t, got, secondKey[:4]+"…"+secondKey[16:])
		}
	}
	for _, text := range []string{"x" + key, key + "x9"} {
		assert.Equal(t, text, Redact(text), "a longer run of letters and digits is not a key")
	}
}

func TestRedactMasksOpaqueBearerToken(t *testing.T) {
	token := fakeSecret(6, 40, testAlnum)
	tail := fakeSecret(8, 30, testAlnum)
	for _, text := range []string{
		"Authorization: Bearer " + token,
		"Authorization: bEaReR " + token,
		"Authorization: Bearer 0123456789abcdefghijklmnopqrstuv",
		"Authorization: Bearer aBcDeFgHiJkLmNoPqRsTuVwX",
		"Authorization: Bearer YOUR_ACCESS_TOKEN_GOES_HERE",
		"Authorization: Bearer 8q7xabcdef2m9v5k3p4r6w1z0",
		`curl -H "authorization: bearer ` + fakeSecret(7, 6, testAlnum) + "+x/" + tail + `=="`,
	} {
		got := Redact(text)
		assert.NotContains(t, got, token)
		assert.NotContains(t, got, tail)
		assert.NotEqual(t, text, got)
	}
	for _, text := range []string{
		"Bearer authentication is required for this endpoint",
		"Authorization: Bearer <token>",
		"Authorization: Bearer token0000000000000000000000",
	} {
		assert.Equal(t, text, Redact(text))
	}
}

func TestRedactClosedPrivateKeyOnce(t *testing.T) {
	block := pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + strings.Join(fakeKeyLines(2), "\n") + "\n" + pemLine("END", "RSA PRIVATE KEY")
	assert.Equal(t, "[redacted private key block]", Redact(block))
}
