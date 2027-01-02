package secrets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRedactFindsAssignmentAfterALabel covers text where a label comes before
// the assignment, so the variable name stands where the label's value would. A
// name that looks random is masked with the key, because a password can read
// the same.
func TestRedactFindsAssignmentAfterALabel(t *testing.T) {
	t.Parallel()
	key := fakeSecret(301, 40, testBase64)
	masked := "…" + key[36:]
	for _, tc := range []struct{ name, before, wantBefore, after string }{
		{"shell error", "zsh:1: command not found: AWS_SECRET_ACCESS_KEY=", "zsh:1: command not found: AWS_SECRET_ACCESS_KEY=", ""},
		{"label", "deploy failed: AWS_SECRET_ACCESS_KEY=", "deploy failed: AWS_SECRET_ACCESS_KEY=", " (exit 1)"},
		{"quoted value", `deploy failed: AWS_SECRET_ACCESS_KEY="`, `deploy failed: AWS_SECRET_ACCESS_KEY="`, `"`},
		{"short name", "error: api_token=", "error: api_token=", ""},
		{"camel-case name", "error: mySampleServiceApiToken2=", "error: …en2=", ""},
		{"header name", "header: x-custom-service-token: ", "header: …oken: ", ""},
		{"compose file", "environment:\n  AWS_SECRET_ACCESS_KEY: ", "environment:\n  AWS_SECRET_ACCESS_KEY: ", "\n"},
		{"two names", "error: MY_SERVICE_API_TOKEN: BACKUP_QUEUE_PASSWORD_1=", "error: …OKEN: …D_1=", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.before + key + tc.after
			assert.Equal(t, tc.wantBefore+masked+tc.after, Redact(text))
			assert.NotContains(t, RedactWindow(text, len(tc.before)+5, len(tc.before)+25), key[5:25])

			got := Scan(text)
			require.NotEmpty(t, got)
			last := got[len(got)-1]
			assert.Equal(t, key, text[last.Start:last.End])
		})
	}
}

// A value before ":" can be a credential itself, such as a user:password pair.
func TestRedactMasksBothHalvesOfACredentialPair(t *testing.T) {
	t.Parallel()
	const (
		lower = "abcdefghijklmnopqrstuvwxyz"
		upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	)
	second := fakeSecret(303, 40, testAlnum)
	for _, tc := range []struct {
		name, sep, first string
	}{
		{"mixed-case", ":", fakeSecret(302, 24, testAlnum)},
		{"lowercase", ":", fakeSecret(307, 24, lower)},
		{"lowercase spaced", ": ", fakeSecret(307, 24, lower)},
		{"uppercase", ":", fakeSecret(308, 24, upper)},
		{"uppercase spaced", ": ", fakeSecret(308, 24, upper)},
		{"prefixed lowercase", ":", "tok_" + fakeSecret(309, 20, lower)},
		{"prefixed lowercase spaced", ": ", "tok_" + fakeSecret(309, 20, lower)},
		{"hyphenated lowercase", ":", fakeSecret(310, 8, lower) + "-" + fakeSecret(311, 8, lower) + "-" + fakeSecret(312, 8, lower)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := "credentials: " + tc.first + tc.sep + second
			want := "credentials: …" + tc.first[len(tc.first)-4:] + tc.sep + "…" + second[36:]
			assert.Equal(t, want, Redact(text))

			got := Scan(text)
			require.Len(t, got, 2, "both halves of the credential pair must be reported")
			assert.Equal(t, tc.first, text[got[0].Start:got[0].End])
			assert.Equal(t, second, text[got[1].Start:got[1].End])
		})
	}
}

// A password made of words can look like a variable name. It must stay masked
// when another value follows it.
func TestRedactMasksAPasswordThatReadsLikeAName(t *testing.T) {
	t.Parallel()
	second := fakeSecret(313, 40, testAlnum)
	for _, tc := range []struct{ name, before, password string }{
		{"set with an equals sign", "PASSWORD=", "harbor-orchid-velvet-otter"},
		{"after a label", "password: ", "harbor-orchid-velvet-otter"},
		{"with a credential word", "PASSWORD=", "harbor-orchid-password-lamp"},
		{"with a credential word after a label", "password: ", "harbor-orchid-password-lamp"},
		{"in a variable", "DB_PASSWORD: ", "harbor-orchid-password-lamp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.before + tc.password + ": " + second
			assert.Equal(t, tc.before+"…"+tc.password[len(tc.password)-4:]+": …"+second[36:], Redact(text))
			assert.Len(t, Scan(text), 2)
		})
	}
}

func TestRedactMasksSecretNamedInJSON(t *testing.T) {
	t.Parallel()
	key := fakeSecret(304, 40, testBase64)
	masked := "…" + key[36:]
	for _, name := range []string{
		"SecretAccessKey", "access_token", "client_secret", "password", "apiKey",
		"x-api-key", "x-api-key-1", "token-a", "api-key-v2", "1st.token/name", "token value",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			text := `{"` + name + `": "` + key + `", "kind": "bearer"}`
			want := `{"` + name + `": "` + masked + `", "kind": "bearer"}`
			assert.Equal(t, want, Redact(text))
			assert.Equal(t, want, RedactJSON(text))
			assert.Equal(t, "exit 1: "+want, Redact("exit 1: "+text))

			// Standalone, embedded, and escaped JSON must also produce Scan findings.
			escape := strings.NewReplacer(`"`, `\"`)
			for _, sample := range []string{
				text,
				"exit 1: " + text,
				`out="` + escape.Replace(text) + `"`,
			} {
				got := Scan(sample)
				require.Len(t, got, 1, sample)
				assert.Equal(t, key, sample[got[0].Start:got[0].End])
				assert.Equal(t, "high-entropy-assignment", got[0].Rule)
			}

			// Tool output often holds JSON as an escaped string.
			assert.Equal(t, `out="`+escape.Replace(want)+`"`, Redact(`out="`+escape.Replace(text)+`"`))
			assert.Equal(t, `{"out":"`+escape.Replace(want)+`"}`, RedactJSON(`{"out":"`+escape.Replace(text)+`"}`))

			// A record cut off inside the value.
			assert.NotContains(t, RedactJSON(`{"`+name+`":"`+key), key)
		})
	}
}

func TestRedactMasksSingleCaseJSONCredentials(t *testing.T) {
	t.Parallel()
	const (
		lower = "abcdefghijklmnopqrstuvwxyz"
		upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	)
	for _, tc := range []struct {
		name, key, value string
	}{
		{"lowercase password", "password", fakeSecret(313, 24, lower)},
		{"uppercase password", "password", fakeSecret(314, 24, upper)},
		{"prefixed lowercase key", "x-api-key-1", "tok_" + fakeSecret(315, 20, lower)},
		{"prefixed uppercase secret", "client_secret", "SK-" + fakeSecret(316, 20, upper)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := `{"` + tc.key + `":"` + tc.value + `"}`
			want := `{"` + tc.key + `":"…` + tc.value[len(tc.value)-4:] + `"}`
			assert.Equal(t, want, Redact(text))
			assert.Equal(t, want, RedactJSON(text))

			gotScan := Scan(text)
			require.Len(t, gotScan, 1, text)
			assert.Equal(t, tc.value, text[gotScan[0].Start:gotScan[0].End])

			gotField := ScanField("tool_input", text, Scan)
			require.Len(t, gotField, 1, text)
			assert.Equal(t, tc.value, text[gotField[0].Start:gotField[0].End])
			value, ok := Verify("high-entropy-assignment", "tool_input", text, gotField[0].Start, gotField[0].End)
			assert.True(t, ok)
			assert.Equal(t, tc.value, value)
		})
	}
}

// In JSON every value has a name, so only a name that sounds like a secret
// makes a random-looking value one.
func TestRedactKeepsOrdinaryJSONValues(t *testing.T) {
	t.Parallel()
	id := fakeSecret(305, 32, "0123456789abcdef")
	for _, text := range []string{
		`{"session_id": "` + id + `"}`,
		`{"commit": "` + id + `", "path": "/srv/app/internal/Report2/render"}`,
		`{"author_id": "` + id + `"}`,
		`{"tokenizer": "Example/sample-Tokenizer-v2-large"}`,
		`{"public_key": "` + id + `"}`,
		`{"access_key_id": "` + id + `"}`,
		`{"auth_provider": "internal-login-service"}`,
		`{"cache_key": "linux-node-modules-` + id + `"}`,
		`{"x-api-key-id": "` + id + `"}`,
		`{"public_key_1": "` + id + `"}`,
		`{"password": "YOUR_PASSWORD_GOES_HERE"}`,
		`{"api_key": "MY_SERVICE_API_TOKEN"}`,
		`{"password": "replace-with-your-password"}`,
		`{"secret": "replace_with_your_secret"}`,
		`{"private_key": "/etc/ssl/private/server_key"}`,
		`{"password": "abcdefghijklmnopqrstuvwx"}`,
		`{"password": "ZYXWVUTSRQPONMLKJIHGFEDC"}`,
	} {
		assert.Equal(t, text, Redact(text))
		assert.Equal(t, text, RedactJSON(text))
		assert.Empty(t, Scan(text), text)
		assert.Empty(t, ScanField("tool_input", text, Scan), text)
	}
}

// Tool input is JSON, so member-name matching must produce the same findings
// and offsets whether or not the JSON contains a backslash escape.
func TestScanFieldFindsSecretNamedInJSON(t *testing.T) {
	t.Parallel()
	key := fakeSecret(306, 40, testAlnum)
	masked := "…" + key[36:]
	for _, member := range []string{
		"client_secret",
		"1st.token/name",
		"x-api-key-1",
		"token value",
	} {
		t.Run(member, func(t *testing.T) {
			t.Parallel()
			plain := `{"` + member + `":"` + key + `"}`
			escaped := `{"note":"a\nb","` + member + `":"` + key + `"}`

			gotPlain := ScanField("tool_input", plain, Scan)
			gotEscaped := ScanField("tool_input", escaped, Scan)
			require.Len(t, gotPlain, 1, plain)
			require.Len(t, gotEscaped, 1, escaped)

			wantPlainStart := strings.Index(plain, key)
			wantEscapedStart := strings.Index(escaped, key)
			assert.Equal(t, Match{
				Rule:       "high-entropy-assignment",
				Confidence: ConfidenceCandidate,
				Start:      wantPlainStart,
				End:        wantPlainStart + len(key),
				Index:      0,
				Redacted:   masked,
			}, gotPlain[0])
			assert.Equal(t, Match{
				Rule:       "high-entropy-assignment",
				Confidence: ConfidenceCandidate,
				Start:      wantEscapedStart,
				End:        wantEscapedStart + len(key),
				Index:      0,
				Redacted:   masked,
			}, gotEscaped[0])

			for _, tc := range []struct {
				text string
				m    Match
			}{
				{plain, gotPlain[0]},
				{escaped, gotEscaped[0]},
			} {
				assert.Equal(t, key, tc.text[tc.m.Start:tc.m.End])
				value, ok := Verify("high-entropy-assignment", "tool_input", tc.text, tc.m.Start, tc.m.End)
				assert.True(t, ok)
				assert.Equal(t, key, value)
				assert.Empty(t, ScanField("tool_input", tc.text, ScanDefinite))
				assert.NotContains(t, RedactJSON(tc.text), key)
			}
		})
	}

	t.Run("nested JSON without inner escapes", func(t *testing.T) {
		t.Parallel()
		text := `{"inner":"{\"1st.token/name\":\"` + key + `\"}"}`
		got := ScanField("tool_input", text, Scan)
		require.Len(t, got, 1, text)
		wantStart := strings.Index(text, key)
		assert.Equal(t, wantStart, got[0].Start)
		assert.Equal(t, wantStart+len(key), got[0].End)
		value, ok := Verify("high-entropy-assignment", "tool_input", text, got[0].Start, got[0].End)
		assert.True(t, ok)
		assert.Equal(t, key, value)
	})

	t.Run("ESC-stripped SGR leading bracket preserves enclosing credential name", func(t *testing.T) {
		t.Parallel()
		text := `{"token":"[31m` + key + `[0m"}`
		assert.Equal(t, `{"token":"[31m`+masked+`[0m"}`, RedactJSON(text))
		got := ScanField("tool_input", text, Scan)
		require.Len(t, got, 1, text)
		wantStart := strings.Index(text, key)
		assert.Equal(t, wantStart, got[0].Start)
		assert.Equal(t, wantStart+len(key), got[0].End)
		value, ok := Verify("high-entropy-assignment", "tool_input", text, got[0].Start, got[0].End)
		assert.True(t, ok)
		assert.Equal(t, key, value)
	})

	t.Run("unterminated credential value without escapes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, text string
			wantKeys   []string
		}{
			{
				name:     "direct member",
				text:     `{"client_secret":"` + key,
				wantKeys: []string{key},
			},
			{
				name:     "spaced numeric-suffix member",
				text:     `{"x-api-key-1" : "` + key,
				wantKeys: []string{key},
			},
			{
				name:     "member name with space",
				text:     `{"token value":"` + key,
				wantKeys: []string{key},
			},
			{
				name:     "second member cut off after complete secret",
				text:     `{"password":"` + key + `","token-a":"` + key,
				wantKeys: []string{key, key},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := ScanField("tool_input", tc.text, Scan)
				require.Len(t, got, len(tc.wantKeys), tc.text)
				offset := 0
				for i, wantKey := range tc.wantKeys {
					pos := strings.Index(tc.text[offset:], wantKey)
					require.GreaterOrEqual(t, pos, 0)
					wantStart := offset + pos
					assert.Equal(t, Match{
						Rule:       "high-entropy-assignment",
						Confidence: ConfidenceCandidate,
						Start:      wantStart,
						End:        wantStart + len(wantKey),
						Index:      i,
						Redacted:   masked,
					}, got[i])
					assert.Equal(t, wantKey, tc.text[got[i].Start:got[i].End])
					value, ok := Verify("high-entropy-assignment", "tool_input", tc.text, got[i].Start, got[i].End)
					assert.True(t, ok)
					assert.Equal(t, wantKey, value)
					offset = wantStart + len(wantKey)
				}
				assert.Empty(t, ScanField("tool_input", tc.text, ScanDefinite))
			})
		}

		// A truncated non-credential member must still stay unreported.
		assert.Empty(t, ScanField("tool_input", `{"session_id":"`+key, Scan))
	})
}

func TestRedactMasksCLIFlagsUnderscoreNamesAndStructuredTokens(t *testing.T) {
	t.Parallel()
	secret40 := fakeSecret(401, 40, testAlnum)
	secret44 := fakeSecret(402, 44, testAlnum)
	vaultToken := "hvs." + fakeSecret(403, 90, testAlnum)
	telegramToken := "8123456789:AA" + fakeSecret(404, 33, testAlnum)
	pasetoToken := "v2.local." + fakeSecret(405, 40, testAlnum) + "." + fakeSecret(406, 20, testAlnum)

	cases := []struct {
		name, before, secret, after string
	}{
		{"cli --token", "Command failed: deploy push --token ", secret40, ""},
		{"cli --password", "Command failed: deploy push --password ", secret40, " --env prod"},
		{"cli --password leading slash base64", "Command failed: deploy push --password ", "/" + fakeSecret(407, 32, testBase64), " --env prod"},
		{"cli --password word passphrase", "Command failed: deploy push --password ", "harbor-orchid-velvet-otter", " --env prod"},
		{"cli --token double-quoted", `deploy push --token "`, secret40, `"`},
		{"cli --token json-escaped double-quoted", `{"command":"deploy push --token \"`, secret40, `\""}`},
		{"cli --password single-quoted", `deploy push --password '`, secret40, `'`},
		{"cli --api-key", "deploy push --api-key ", secret40, ""},
		{"cli --token with vault value", "deploy push --token ", vaultToken, ""},
		{"cli --token with telegram value", "deploy push --token ", telegramToken, ""},
		{"npm _authToken", "Command failed: npm publish --//npm.example.com/:_authToken=", secret44, ""},
		{"npm _password", "Command failed: npm publish --//npm.example.com/:_password=", secret44, ""},
		{"vault env", "VAULT_TOKEN=", vaultToken, ""},
		{"vault header", "X-Vault-Token: ", vaultToken, ""},
		{"vault sentence punctuation", "Error: VAULT_TOKEN=", vaultToken, "."},
		{"telegram env", "TELEGRAM_BOT_TOKEN=", telegramToken, ""},
		{"paseto multi-dot env", "SESSION_SECRET=", pasetoToken, ""},
		{"json vault token", `{"vault_token": "`, vaultToken, `"}`},
		{"json telegram token", `{"telegram_bot_token": "`, telegramToken, `"}`},
		{"json _authToken", `{"_authToken": "`, secret44, `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.before + tc.secret + tc.after
			want := tc.before + "…" + tc.secret[len(tc.secret)-4:] + tc.after
			assert.Equal(t, want, Redact(text))
			assert.NotContains(t, Redact(text), tc.secret)

			got := Scan(text)
			require.NotEmpty(t, got, "Scan must report %q", text)
			last := got[len(got)-1]
			assert.Equal(t, tc.secret, text[last.Start:last.End])
			assert.Equal(t, "high-entropy-assignment", last.Rule)

			if strings.HasPrefix(tc.before, "{") {
				assert.Equal(t, want, RedactJSON(text))
				fieldMatches := ScanField("tool_input", text, Scan)
				require.Len(t, fieldMatches, 1)
				assert.Equal(t, tc.secret, text[fieldMatches[0].Start:fieldMatches[0].End])
			}
		})
	}
}

func TestRedactKeepsNonSecretFlagsPathsAndStructuredValues(t *testing.T) {
	t.Parallel()
	id := fakeSecret(410, 32, "0123456789abcdef")
	longToken := fakeSecret(411, 32, testAlnum)
	for _, text := range []string{
		"deploy push --token-file /etc/secrets/production_deploy_token_file",
		"deploy push --password-path /var/run/secrets/db_password_file",
		"deploy push --token-id tok_" + id,
		"deploy push --secret-name prod_service_credentials_v2",
		"deploy push --auth-url https://auth.example.com/oauth2/token/callback",
		"deploy push --password --verbose-output-flag-enabled",
		"deploy push --password aaaaaaaaaaaaaaaaaaaaaaaa",
		"deploy push --token /etc/secrets/production_deploy_token",
		"deploy push --token /etc/ssl/private/service_token.pem",
		"deploy push --token ./secrets/local_token_file.txt",
		"deploy push --token config/production/login_token_v2.json",
		"deploy push --token config/Production/login_token_v2.json",
		"deploy push --token config/k8s/login_token_v2.json",
		"deploy push --token config/k8s/serviceaccountkey.json",
		"deploy push --token config/gcp/test-project-9a3f17ee812e.json",
		"deploy push --token config/gcp/test-project-9A3F17EE812E.json",
		"deploy push --token config/ci/1Password/service-account.json",
		"deploy push --token config/ci/service-account-20261231T235959Z.json",
		"deploy push --token config/mysql/MySQL8-credentials.json",
		"deploy push --token config/Production/GCPServiceAccount.json",
		"deploy push --commit " + id,
		"TOKEN_URL=https://auth.example.com/oauth2/token/callback",
		"SECRET_HOST=vault.internal.example.com:8200",
		`{"SECRET_HOST": "vault.internal.example.com:8200"}`,
		`{"TOKEN_URL": "https://auth.example.com/oauth2/token/callback"}`,
		"PRIVATE_KEY_FILE=server_key.pem",
		"deploy push --private-key-file /etc/ssl/private/server_signing_key.pem",
		"PUBLIC_KEY=v1." + longToken,
		"host=api.very-long-subdomain-name.example.com",
		"image=registry.example.com:5000/service/worker",
		"time=2026-12-28T08:00:00Z",
		"deploy --token 0123456789012345678901234567",
	} {
		assert.Equal(t, text, Redact(text), "must not mask %q", text)
		assert.Equal(t, text, RedactJSON(text), "RedactJSON must not mask %q", text)
		assert.Empty(t, Scan(text), "must not report %q", text)
	}
}

func TestRedactKeepsOriginalSpanWhenExtendedValueFails(t *testing.T) {
	t.Parallel()
	key := fakeSecret(420, 26, testAlnum)
	slashKey := key[:12] + "/" + key[13:]
	secondKey := fakeSecret(421, 26, testAlnum)
	maskOf := func(s string) string { return "…" + s[len(s)-4:] }

	cases := []struct {
		name   string
		input  string
		want   string
		secret string
	}{
		{
			name:   "dot_low_entropy_suffix_keeps_original",
			input:  "API_TOKEN=" + key + "." + strings.Repeat("a", 80),
			want:   "API_TOKEN=" + maskOf(key) + "." + strings.Repeat("a", 80),
			secret: key,
		},
		{
			name:   "colon_repeating_suffix_keeps_original",
			input:  "API_TOKEN=" + key + ":" + strings.Repeat("ab", 40),
			want:   "API_TOKEN=" + maskOf(key) + ":" + strings.Repeat("ab", 40),
			secret: key,
		},
		{
			name:   "dot_file_extension_path_check_keeps_original",
			input:  "API_TOKEN=" + slashKey + ".json",
			want:   "API_TOKEN=" + maskOf(slashKey) + ".json",
			secret: slashKey,
		},
		{
			name:   "quoted_json_dot_low_entropy_suffix_keeps_original",
			input:  `{"api_token": "` + key + `.` + strings.Repeat("a", 80) + `"}`,
			want:   `{"api_token": "` + maskOf(key) + `.` + strings.Repeat("a", 80) + `"}`,
			secret: key,
		},
		{
			name:   "cli_flag_dot_low_entropy_suffix_keeps_original",
			input:  "deploy --token " + key + "." + strings.Repeat("a", 80),
			want:   "deploy --token " + maskOf(key) + "." + strings.Repeat("a", 80),
			secret: key,
		},
		{
			name:   "quoted_json_location_suffix_key_still_masked",
			input:  `{"passwordForHost":"` + key + `"}`,
			want:   `{"passwordForHost":"` + maskOf(key) + `"}`,
			secret: key,
		},
		{
			name:   "qualifying_extended_value_still_preferred",
			input:  "API_TOKEN=" + key + "." + secondKey,
			want:   "API_TOKEN=" + maskOf(secondKey),
			secret: key + "." + secondKey,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, Redact(tc.input))
			assert.NotContains(t, Redact(tc.input), key)
			got := Scan(tc.input)
			require.Len(t, got, 1)
			assert.Equal(t, tc.secret, tc.input[got[0].Start:got[0].End])
			if strings.HasPrefix(tc.input, "{") {
				assert.Equal(t, tc.want, RedactJSON(tc.input))
				gotJSON := ScanField("tool_input", tc.input, Scan)
				require.Len(t, gotJSON, 1)
				assert.Equal(t, tc.secret, tc.input[gotJSON[0].Start:gotJSON[0].End])
			}
		})
	}

	t.Run("dot_definite_vendor_suffix_preserves_both_findings", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA3GB6TZJ9SPX2Y7NR"
		input := "API_TOKEN=" + key + "." + awsKey
		assert.Equal(t, "API_TOKEN="+maskOf(key)+".AKIA…Y7NR", Redact(input))
		got := Scan(input)
		require.Len(t, got, 2)
		assert.Equal(t, key, input[got[0].Start:got[0].End])
		assert.Equal(t, "high-entropy-assignment", got[0].Rule)
		assert.Equal(t, awsKey, input[got[1].Start:got[1].End])
		assert.Equal(t, "aws-access-key", got[1].Rule)
	})

	t.Run("multipart_before_definite_vendor_suffix_masks_all_segments", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA3GB6TZJ9SPX2Y7NR"
		for _, prefix := range []string{"API_TOKEN=", "deploy --token "} {
			input := prefix + key + "." + secondKey + "." + awsKey
			gotRedact := Redact(input)
			assert.Equal(t, prefix+maskOf(secondKey)+".AKIA…Y7NR", gotRedact)
			assert.NotContains(t, gotRedact, key)
			assert.NotContains(t, gotRedact, secondKey)
			assert.NotContains(t, gotRedact, awsKey)

			got := Scan(input)
			require.Len(t, got, 2, input)
			assert.Equal(t, key+"."+secondKey, input[got[0].Start:got[0].End])
			assert.Equal(t, "high-entropy-assignment", got[0].Rule)
			assert.Equal(t, awsKey, input[got[1].Start:got[1].End])
			assert.Equal(t, "aws-access-key", got[1].Rule)
		}
	})

	t.Run("multipart_around_definite_vendor_secret_masks_all_segments", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA3GB6TZJ9SPX2Y7NR"
		cases := []struct {
			name, before, after string
		}{
			{"env", "API_TOKEN=", ""},
			{"cli", "deploy --token ", ""},
			{"json", `{"api_token":"`, `"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				input := tc.before + key + "." + awsKey + "." + secondKey + tc.after
				want := tc.before + maskOf(key) + ".AKIA…Y7NR." + maskOf(secondKey) + tc.after
				gotRedact := Redact(input)
				assert.Equal(t, want, gotRedact)
				assert.NotContains(t, gotRedact, key)
				assert.NotContains(t, gotRedact, awsKey)
				assert.NotContains(t, gotRedact, secondKey)

				got := Scan(input)
				require.Len(t, got, 3, input)
				assert.Equal(t, key, input[got[0].Start:got[0].End])
				assert.Equal(t, "high-entropy-assignment", got[0].Rule)
				assert.Equal(t, awsKey, input[got[1].Start:got[1].End])
				assert.Equal(t, "aws-access-key", got[1].Rule)
				assert.Equal(t, secondKey, input[got[2].Start:got[2].End])
				assert.Equal(t, "high-entropy-assignment", got[2].Rule)

				if strings.HasPrefix(tc.before, "{") {
					assert.Equal(t, want, RedactJSON(input))
					gotJSON := ScanField("tool_input", input, Scan)
					require.Len(t, gotJSON, 3, input)
					assert.Equal(t, key, input[gotJSON[0].Start:gotJSON[0].End])
					assert.Equal(t, awsKey, input[gotJSON[1].Start:gotJSON[1].End])
					assert.Equal(t, secondKey, input[gotJSON[2].Start:gotJSON[2].End])
				}
			})
		}
	})

	t.Run("colon_after_vendor_secret_emits_no_duplicate_findings", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA3GB6TZJ9SPX2Y7NR"
		for _, tc := range []struct {
			name, before, sep, after string
		}{
			{"env_colon", "API_TOKEN=", ":", ""},
			{"env_colon_space", "API_TOKEN=", ": ", ""},
			{"env_colon_password", "API_TOKEN=", ":password=", ""},
			{"cli_colon", "deploy --token ", ":", ""},
			{"json_colon_space", `{"api_token":"`, ": ", `"}`},
			{"json_colon_password", `{"api_token":"`, ":password=", `"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				input := tc.before + key + "." + awsKey + tc.sep + secondKey + tc.after
				want := tc.before + maskOf(key) + ".AKIA…Y7NR" + tc.sep + maskOf(secondKey) + tc.after
				assert.Equal(t, want, Redact(input))
				assert.NotContains(t, Redact(input), secondKey)
				got := Scan(input)
				require.Len(t, got, 3, input)
				assert.Equal(t, key, input[got[0].Start:got[0].End])
				assert.Equal(t, awsKey, input[got[1].Start:got[1].End])
				assert.Equal(t, secondKey, input[got[2].Start:got[2].End])
				if strings.HasPrefix(tc.before, "{") {
					assert.Equal(t, want, RedactJSON(input))
					gotJSON := ScanField("tool_input", input, Scan)
					require.Len(t, gotJSON, 3, input)
					assert.Equal(t, key, input[gotJSON[0].Start:gotJSON[0].End])
					assert.Equal(t, awsKey, input[gotJSON[1].Start:gotJSON[1].End])
					assert.Equal(t, secondKey, input[gotJSON[2].Start:gotJSON[2].End])
				}
			})
		}
	})

	t.Run("low_entropy_segment_between_vendor_and_trailing_key_still_masks_trailing", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA3GB6TZJ9SPX2Y7NR"
		nilUUID := "00000000-0000-0000-0000-000000000000"
		cases := []struct {
			name, before, after string
		}{
			{"env", "API_TOKEN=", ""},
			{"cli", "deploy --token ", ""},
			{"json", `{"api_token":"`, `"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				input := tc.before + key + "." + awsKey + "." + nilUUID + "." + secondKey + tc.after
				want := tc.before + maskOf(key) + ".AKIA…Y7NR." + nilUUID + "." + maskOf(secondKey) + tc.after
				gotRedact := Redact(input)
				assert.Equal(t, want, gotRedact)
				assert.NotContains(t, gotRedact, key)
				assert.NotContains(t, gotRedact, awsKey)
				assert.NotContains(t, gotRedact, secondKey)

				got := Scan(input)
				require.Len(t, got, 3, input)
				assert.Equal(t, key, input[got[0].Start:got[0].End])
				assert.Equal(t, awsKey, input[got[1].Start:got[1].End])
				assert.Equal(t, secondKey, input[got[2].Start:got[2].End])

				if strings.HasPrefix(tc.before, "{") {
					assert.Equal(t, want, RedactJSON(input))
					gotJSON := ScanField("tool_input", input, Scan)
					require.Len(t, gotJSON, 3, input)
					assert.Equal(t, key, input[gotJSON[0].Start:gotJSON[0].End])
					assert.Equal(t, awsKey, input[gotJSON[1].Start:gotJSON[1].End])
					assert.Equal(t, secondKey, input[gotJSON[2].Start:gotJSON[2].End])
				}
			})
		}
	})

	t.Run("cli_path_embedding_vendor_key_reports_only_vendor_key", func(t *testing.T) {
		t.Parallel()
		awsKey := "AKIA7KG8H4W2C3S9XB1P"
		input := "deploy --token config/aws/credentials." + awsKey + ".csv"
		want := "deploy --token config/aws/credentials.AKIA…XB1P.csv"
		assert.Equal(t, want, Redact(input))
		// Redaction must be idempotent when a second layer (such as MCP) masks
		// an already-redacted tool input containing "…".
		assert.Equal(t, want, Redact(want))
		jsonInput := `{"command":"` + input + `"}`
		jsonWant := `{"command":"` + want + `"}`
		assert.Equal(t, jsonWant, RedactJSON(jsonInput))
		assert.Equal(t, jsonWant, RedactJSON(jsonWant))
		got := Scan(input)
		require.Len(t, got, 1)
		assert.Equal(t, awsKey, input[got[0].Start:got[0].End])
		assert.Equal(t, "aws-access-key", got[0].Rule)
	})
}
