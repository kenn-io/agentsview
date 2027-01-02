package secrets

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactTruncated(t *testing.T) {
	t.Parallel()

	t.Run("masks partial credentials cut off at end", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, in, want string
		}{
			{
				name: "truncated aws key 9 chars",
				in:   "[friction/error] Bash: auth failed with AKIA9X8W7",
				want: "[friction/error] Bash: auth failed with AKIA…",
			},
			{
				name: "truncated joined aws key",
				in:   "error aws_AKIA9X8W7V6U5",
				want: "error aws_AKIA…",
			},
			{
				name: "truncated github pat",
				in:   "auth failed ghp_AbCdEf12345",
				want: "auth failed ghp_…",
			},
			{
				name: "truncated openai key",
				in:   "failed sk-proj-AbCdEf1234",
				want: "failed sk-proj-…",
			},
			{
				name: "truncated anthropic key",
				in:   "failed sk-ant-api03-AbCd",
				want: "failed sk-ant-…",
			},
			{
				name: "truncated stripe key",
				in:   "charge failed sk_live_AbCd123",
				want: "charge failed sk_live_…",
			},
			{
				name: "truncated jwt",
				in:   "invalid eyJhbGciOiJIUzI1",
				want: "invalid eyJ…",
			},
			{
				name: "truncated pem header",
				in:   "load error -----BEGIN RSA PRIVATE KEY-----\nMIIEowIB",
				want: "load error [redacted private key block]",
			},
			{
				name: "truncated bearer token",
				in:   "Authorization: Bearer x9K2mP7q1a",
				want: "Authorization: Bearer …",
			},
			{
				name: "truncated basic auth url",
				in:   "dial postgres://admin:s3cr3tVal",
				want: "dial postgres://admin:…",
			},
			{
				name: "truncated token assignment",
				in:   "auth error token=x9K2mP7q1a",
				want: "auth error token=…",
			},
			{
				name: "truncated json api key",
				in:   `{"api_key": "x9K2mP7q1a`,
				want: `{"api_key": "…`,
			},
			{
				name: "truncated cli credential flag",
				in:   "deploy push --token x9K2mP7q1a",
				want: "deploy push --token …",
			},
			{
				name: "complete secret plus truncated tail",
				in:   "first AKIA9X8W7V6U5T4S3R2Q second AKIA1Z2Y3",
				want: "first AKIA…3R2Q second AKIA…",
			},
			{
				name: "ansi color immediately before truncated aws key",
				in:   "auth failed \x1b[31mAKIA9X8W7",
				want: "auth failed \x1b[31mAKIA…",
			},
			{
				name: "ansi color splitting truncated aws key",
				in:   "auth failed \x1b[31mAKIA\x1b[0m9X8W7",
				want: "auth failed \x1b[31mAKIA…",
			},
			{
				name: "ansi reset after truncated aws key",
				in:   "auth failed \x1b[31mAKIA9X8W7\x1b[0m",
				want: "auth failed \x1b[31mAKIA…",
			},
			{
				name: "json-escaped ansi before truncated github pat",
				in:   `{"err":"\u001b[31mghp_AbCdE`,
				want: `{"err":"\u001b[31mghp_…`,
			},
			{
				name: "ansi colored assignment value",
				in:   "export \x1b[36mtoken\x1b[0m=\x1b[32mx9K2mP7q1a",
				want: "export \x1b[36mtoken\x1b[0m=\x1b[32m…",
			},
			{
				name: "esc-stripped sgr before truncated aws key",
				in:   "auth failed [31mAKIA9X8W7",
				want: "auth failed [31mAKIA…",
			},
			{
				name: "esc-stripped sgr inside truncated github pat",
				in:   "err [31mghp_[0mAbCdE",
				want: "err [31mghp_…",
			},
			{
				name: "truncated npm token with mixed body",
				in:   "auth npm_Ab3Cd5Ef7",
				want: "auth npm_…",
			},
			{
				name: "escaped opening quote on truncated cli password flag",
				in:   `deploy --password \"harbor-orchid`,
				want: `deploy --password \"…`,
			},
			{
				name: "double-escaped opening quote on truncated cli password flag",
				in:   `deploy --password \\\"harbor-orchid`,
				want: `deploy --password \\\"…`,
			},
			{
				name: "escaped json quotes on truncated api key assignment",
				in:   `{\"api_key\": \"harbor-orchid`,
				want: `{\"api_key\": \"…`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Equal(t, tc.want, RedactTruncated(tc.in))
			})
		}
	})

	t.Run("preserves already masked spans and non-secret tails", func(t *testing.T) {
		t.Parallel()
		for _, in := range []string{
			"[friction/error] Bash: auth error token=AKIA…PLJM",
			"[friction/error] Bash: auth error token=…1234",
			"[friction/error] Bash: [redacted private key block]",
			"[friction/error] Bash: exit status 1 connecting to upstream",
			"sha256: " + fakeSecret(14, 64, "0123456789abcdef"),
			"md5: " + fakeSecret(17, 32, "0123456789abcdef"),
			"dial http://localhost:8080",
			"deploy push --token-file /etc/secrets/token.txt",
			"config publickey=abc12345",
			"deploy push --password --verbose",
			"[friction/error] Bash: failed while using a bearer token",
			"[friction/error] Bash: failed to download the npm_package",
			"[friction/error] Bash: could not read from hf_cache",
			"regex [m] matches in [5m] duration",
		} {
			assert.Equal(t, in, RedactTruncated(in))
		}
	})

	t.Run("masks esc-stripped sgr colored full credentials", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA" + fakeSecret(51, 16, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
		ghPat := "ghp_" + fakeSecret(52, 36, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
		assert.Equal(t, "err [31mAKIA…"+awsKey[len(awsKey)-4:]+"[0m", Redact("err [31m"+awsKey+"[0m"))
		assert.Equal(t, "tok [1;31mghp_…"+ghPat[len(ghPat)-4:], Redact("tok [1;31m"+ghPat[:8]+"[0m"+ghPat[8:]))
	})
}
