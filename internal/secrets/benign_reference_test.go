package secrets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactKeepsRepositoryReferences(t *testing.T) {
	for _, text := range []string{
		"origin\tgit@example.invalid:octo-org-20261207/sample-service.git (fetch)",
		"origin\tgit@auth.example.invalid:octo-org-20261207/sample-service.git (fetch)",
		"git clone git@example.invalid:octo-org-20261207/sample-service",
		"GH_REPO=octo-org-20261207/sample-service",
		"repository: octo-org-20261207/sample-service",
		`nameWithOwner = "octo-org-20261207/sample-service"`,
	} {
		require.NotEmpty(t, scanRaw(text),
			"precondition: the candidate rule reads %q as an assignment", text)
		assert.Equal(t, text, Redact(text))
	}
}

func TestRedactKeepsHashesNamedByTheirKey(t *testing.T) {
	const hexDigits = "0123456789abcdef"
	sha256 := fakeSecret(14, 64, hexDigits)
	for _, text := range []string{
		"registry.invalid/app@sha256:" + sha256,
		"sha1: " + fakeSecret(15, 40, hexDigits),
		"md5=" + fakeSecret(17, 32, hexDigits),
	} {
		require.NotEmpty(t, scanRaw(text),
			"precondition: the candidate rule reads %q as an assignment", text)
		assert.Equal(t, text, Redact(text))
	}
	assert.Equal(t, `sha256:\n`+sha256, Redact(`sha256:\n`+sha256))
	// Terminal color resets splitting a checksum internally must not turn it
	// into a masked secret, while secret-named keys with ANSI escapes stay masked.
	splitSHA := "sha256:\x1b[32m" + sha256[:8] + "\x1b[0m" + sha256[8:]
	assert.Equal(t, splitSHA, Redact(splitSHA))
	jsonSplitSHA := `{"line":"sha256:\u001b[32m` + sha256[:8] + `\u001b[0m` + sha256[8:] + `"}`
	assert.Equal(t, jsonSplitSHA, Redact(jsonSplitSHA))
	// A checksum split at 32 hex digits alongside an escaped newline must also
	// remain unmasked instead of turning its first half into a 32-hex secret.
	halfSplitEscaped := `sha256:` + sha256[:32] + "\x1b[0m" + sha256[32:] + `\nnext`
	assert.Equal(t, halfSplitEscaped, Redact(halfSplitEscaped))
	jsonHalfSplitEscaped := `{"line":"sha256:` + sha256[:32] + `\u001b[0m` + sha256[32:] + `\nnext"}`
	assert.Equal(t, jsonHalfSplitEscaped, Redact(jsonHalfSplitEscaped))
	for _, text := range []string{
		"signing_key=" + sha256,
		"token_sha256=" + sha256,
		"token-sha256=" + sha256,
		"token.sha256=" + sha256,
		"image_sha256=" + sha256,
		"password_md5=" + fakeSecret(17, 32, hexDigits),
		"sha256:" + sha256[:60],
		"sha256:" + fakeSecret(16, 64, testAlnum),
	} {
		assert.NotEqual(t, text, Redact(text), "Redact should still mask %q", text)
	}
	tail4 := sha256[len(sha256)-4:]
	for _, tc := range []struct {
		text, want string
	}{
		{
			text: "secret_\x1b[31msha256\x1b[0m:" + sha256[:8] + "\x1b[0m" + sha256[8:],
			want: "secret_\x1b[31msha256\x1b[0m:…" + tail4,
		},
		{
			text: "token_sha256=\x1b[31m" + sha256[:8] + "\x1b[0m" + sha256[8:],
			want: "token_sha256=\x1b[31m…" + tail4,
		},
		{
			text: "{\"password\":\"sha256:\x1b[32m" + sha256[:8] + "\x1b[0m" + sha256[8:] + "\"}",
			want: "{\"password\":\"…" + tail4 + "\"}",
		},
	} {
		got := Redact(tc.text)
		assert.Equal(t, tc.want, got, "Redact must mask the entire color-split credential")
		assert.NotContains(t, got, sha256[8:len(sha256)-4])
	}
}

// TestRedactStillMasksSecretsShapedLikeRepositoryPaths holds the exemption to
// its context: base64 has "/" in its alphabet, so a secret can look like
// "owner/name", and only the key or a ".git" ending says which it is.
func TestRedactStillMasksSecretsShapedLikeRepositoryPaths(t *testing.T) {
	value := fakeSecret(9, 14, testAlnum) + "/" + fakeSecret(10, 24, testAlnum)
	for _, text := range []string{
		"password=git@example.invalid:octo-org-20261207/sample-service.git",
		"password=git@example.invalid:octo-org-20261207/sample-service",
		"REPO_TOKEN=git@example.invalid:octo-org-20261207/sample-service.git",
		`password=\ngit@example.invalid:octo-org-20261207/sample-service.git`,
		"REPO_TOKEN=" + value,
		"DEPLOY_TOKEN_REPO=octo-org-20261207/" + fakeSecret(18, 16, testAlnum),
		"secret-repo=octo-org-20261207/" + fakeSecret(19, 16, testAlnum),
		"secret.repo=octo-org-20261207/" + fakeSecret(20, 16, testAlnum),
		"api_key=" + value + ".git",
		"api-key=" + value + ".git",
		"password:\n  " + value + ".git",
		`password:\n` + value + ".git",
		"api_key\n  =\n  " + value + ".git",
		"alice@example.invalid:" + value,
		"deploy_key: " + value,
		"password=" + value + ".github",
		"GH_REPO=" + fakeSecret(11, 14, testAlnum) + "/" + fakeSecret(12, 10, testAlnum) + "+" + fakeSecret(13, 10, testAlnum),
	} {
		got := Redact(text)
		assert.NotEqual(t, text, got, "Redact should still mask %q", text)
	}
}

func TestRedactRepositoryShapedPasswordInJSONAndWindow(t *testing.T) {
	const text = "password=git@example.invalid:octo-org-20261207/sample-service.git"
	assert.NotContains(t, RedactJSON(`{"message":"`+text+`"}`), "octo-org-20261207/sample-service")
	assert.NotContains(t, RedactWindow(text, 0, len(text)), "octo-org-20261207/sample-service")
}

func TestSecretPropertyRepositoryReferences(t *testing.T) {
	const repo = "octo-org-20261207/sample-service"
	for _, tc := range []struct {
		name, text string
		json       bool
	}{
		{"json", `{"password":"git@example.invalid:octo-org-20261207/sample-service.git"}`, true},
		{"nested", `{"outer":{"password":"git@example.invalid:octo-org-20261207/sample-service.git"}}`, true},
		{"embedded", `{"password":"{\"remote\":\"git@example.invalid:octo-org-20261207/sample-service.git\"}"}`, true},
		{"array", `{"password":["git@example.invalid:octo-org-20261207/sample-service.git"]}`, true},
		{"object", `{"password":{"nested":"git@example.invalid:octo-org-20261207/sample-service.git"}}`, true},
		{"unclosed", `{"password":"git@example.invalid:octo-org-20261207/sample-service.git"`, false},
		{"raw", `{"password": "git@example.invalid:octo-org-20261207/sample-service.git"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.text)
			if tc.json {
				got = RedactJSON(tc.text)
			}
			assert.NotContains(t, got, repo)
		})
	}
}

func TestJSONKeepsPublicReferences(t *testing.T) {
	sha := fakeSecret(14, 64, "0123456789abcdef")
	for _, text := range []string{
		`{"repository":"octo-org-20261207/sample-service"}`,
		`{"remote":"git@example.invalid:octo-org-20261207/sample-service.git"}`,
		`{"command":"git clone git@example.invalid:octo-org-20261207/sample-service.git"}`,
		`{"sha256":"` + sha + `"}`,
	} {
		assert.Equal(t, text, RedactJSON(text))
	}
	got := RedactJSON(`{"normal":{"password":"git@example.invalid:octo-org-20261207/sample-service.git","remote":"git@example.invalid:octo-org-20261207/sample-service.git"}}`)
	assert.Equal(t, 1, strings.Count(got, "octo-org-20261207/sample-service"))
}

func TestRedactRepositoryInSecretJSON(t *testing.T) {
	const repo = "octo-org-20261207/sample-service"
	for _, text := range []string{
		`See config:
{"password":{"nested":"git@example.invalid:octo-org-20261207/sample-service.git"}}`,
		`{"password":"{\"remote\":\"git@example.invalid:octo-org-20261207/sample-service.git\"}"}`,
	} {
		assert.NotContains(t, Redact(text), repo)
	}
	text := `msg: {"normal":{"password":"git@example.invalid:octo-org-20261207/sample-service.git","remote":"git@example.invalid:octo-org-20261207/sample-service.git"}}`
	assert.Equal(t, 1, strings.Count(Redact(text), repo))
	for _, text := range []string{`prefix {"repository":"octo-org-20261207/sample-service"}`, `prefix {"remote":"git@example.invalid:octo-org-20261207/sample-service.git"}`} {
		assert.Contains(t, Redact(text), repo)
	}
	for _, text := range []string{`prefix {"password":{"nested":"git@example.invalid:octo-org-20261207/sample-service.git"}}`, `{"password":"git@example.invalid:octo-org-20261207/sample-service.git"}`} {
		assert.NotContains(t, RedactJSONString(text), repo)
	}
	assert.NotContains(t, RedactJSON(`{"msg":"prefix {\"password\":{\"nested\":\"git@example.invalid:octo-org-20261207/sample-service.git\"}}"}`), repo)
}

func TestRedactNestedSecretReferences(t *testing.T) {
	const repo = "git@example.invalid:octo-org-20261207/sample-service.git"
	sha := fakeSecret(14, 64, "0123456789abcdef")
	cases := []struct {
		name, input, value string
		count              int
		redact             func(string) string
	}{
		{"nested password", `{"msg":"{\"password\":\"` + repo + `\"}"}`, repo, 0, Redact},
		{"nested sibling", `{"msg":"{\"normal\":{\"password\":\"` + repo + `\",\"remote\":\"` + repo + `\"}}"}`, repo, 1, Redact},
		{"double nested", `{"msg":"{\"nested\":\"{\\\"password\\\":\\\"` + repo + `\\\"}\"}"}`, repo, 0, Redact},
		{"escaped unicode", `{"msg":"{\"password\":\"\\u0067it@example.invalid:octo-org-20261207/sample-service.git\"}"}`, "octo-org-20261207/sample-service", 0, Redact},
		{"escaped unicode JSON", `{"msg":"{\"password\":\"\\u0067it@example.invalid:octo-org-20261207/sample-service.git\"}"}`, "octo-org-20261207/sample-service", 0, RedactJSON},
		{"nested remote", `{"msg":"{\"remote\":\"` + repo + `\"}"}`, repo, 1, Redact},
		{"json digest password", `{"password":"sha256:` + sha + `"}`, sha, 0, RedactJSON},
		{"json digest nested", `{"password":{"digest":"sha256:` + sha + `"}}`, sha, 0, RedactJSON},
		{"digest password", `{"password":"sha256:` + sha + `"}`, sha, 0, Redact},
		{"nested digest password", `{"msg":"{\"password\":\"sha256:` + sha + `\"}"}`, sha, 0, Redact},
		{"json digest reference", `{"sha256":"` + sha + `"}`, sha, 1, RedactJSON},
		{"digest reference", `{"sha256":"` + sha + `"}`, sha, 1, Redact},
		{"nested digest reference", `{"msg":"{\"sha256\":\"` + sha + `\"}"}`, sha, 1, Redact},
		{"window digest password", `{"password":"sha256:` + sha + `"}`, sha, 0, func(s string) string { return RedactWindow(s, 0, len(s)) }},
		{"unfinished secret", `{"password":{"nested":"` + repo, repo, 0, Redact},
		{"unfinished sibling", `{"password":"ok","remote":"` + repo, repo, 1, Redact},
		{"second object", `{"password":"ok"} {"remote":"` + repo + `"}`, repo, 1, Redact},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.count, strings.Count(tc.redact(tc.input), tc.value)) })
	}
}

func TestRedactEscapedWhitespaceReferences(t *testing.T) {
	const repo = "octo-org-20261207/sample-service"
	sha := fakeSecret(14, 64, "0123456789abcdef")
	for _, tc := range []struct {
		name, text, value string
		redact            func(string) string
		visible           bool
	}{
		{"password", `{"note":"line1\nline2","password":"git@example.invalid:octo-org-20261207/sample-service.git"}`, repo, Redact, false},
		{"nested", `{"note":"line1\nline2","password":{"nested":"git@example.invalid:octo-org-20261207/sample-service.git"}}`, repo, Redact, false},
		{"window", `{"note":"line1\nline2","password":"git@example.invalid:octo-org-20261207/sample-service.git"}`, repo, func(s string) string { return RedactWindow(s, strings.Index(s, "password"), len(s)) }, false},
		{"remote", `{"note":"line1\nline2","remote":"git@example.invalid:octo-org-20261207/sample-service.git"}`, repo, Redact, true},
		{"digest", `{"note":"line1\nline2","sha256":"` + sha + `"}`, sha, Redact, true},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.visible, strings.Contains(tc.redact(tc.text), tc.value)) })
	}
}

func TestRedactDigestAssignments(t *testing.T) {
	sha := fakeSecret(14, 64, "0123456789abcdef")
	for _, tc := range []struct {
		name, text string
		redact     func(string) string
		visible    bool
	}{
		{"password equals", "PASSWORD=sha256:" + sha, Redact, false},
		{"password colon", "PASSWORD: sha256:" + sha, Redact, false},
		{"quoted key", `API_KEY="sha256:` + sha + `"`, Redact, false},
		{"json command", `{"command":"export PASSWORD=sha256:` + sha + `"}`, RedactJSON, false},
		{"escaped whitespace", `password:\nsha256:` + sha, Redact, false},
		{"digest", "DIGEST=sha256:" + sha, Redact, true},
		{"registry", "registry.invalid/app@sha256:" + sha, Redact, true},
		{"bare", "sha256:" + sha, Redact, true},
		{"image", "image=registry.invalid/app@sha256:" + sha, Redact, true},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.visible, strings.Contains(tc.redact(tc.text), sha)) })
	}
}
