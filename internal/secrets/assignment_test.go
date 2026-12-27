package secrets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRedactFindsAssignmentAfterALabel covers text where a label comes before
// the assignment, so the variable name stands where the label's value would.
func TestRedactFindsAssignmentAfterALabel(t *testing.T) {
	t.Parallel()
	key := fakeSecret(301, 40, testBase64)
	masked := "…" + key[36:]
	for _, tc := range []struct{ name, before, after string }{
		{"shell error", "zsh:1: command not found: AWS_SECRET_ACCESS_KEY=", ""},
		{"label", "deploy failed: AWS_SECRET_ACCESS_KEY=", " (exit 1)"},
		{"quoted value", `deploy failed: AWS_SECRET_ACCESS_KEY="`, `"`},
		{"name that looks random", "error: MY_SERVICE_API_TOKEN=", ""},
		{"short lower-case name", "error: api_token=", ""},
		{"lower-case name", "error: my_service_api_token_2=", ""},
		{"camel-case name", "error: mySampleServiceApiToken2=", ""},
		{"header name", "header: x-custom-service-token: ", ""},
		{"compose file", "environment:\n  AWS_SECRET_ACCESS_KEY: ", "\n"},
		{"two labels", "error: MY_SERVICE_API_TOKEN: BACKUP_QUEUE_PASSWORD_1=", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.before + key + tc.after
			assert.Equal(t, tc.before+masked+tc.after, Redact(text))
			assert.NotContains(t, RedactWindow(text, len(tc.before)+5, len(tc.before)+25), key[5:25])

			got := Scan(text)
			require.Len(t, got, 1, "the finding is the key, not the variable name")
			assert.Equal(t, key, text[got[0].Start:got[0].End])
		})
	}
}

// A value before ":" can be a credential itself, such as a user:password pair.
// Only a value that clearly reads as an assignment variable or header name
// gives way to the one after it.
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

func TestRedactMasksSecretNamedInJSON(t *testing.T) {
	t.Parallel()
	key := fakeSecret(304, 40, testBase64)
	masked := "…" + key[36:]
	for _, name := range []string{
		"SecretAccessKey", "access_token", "client_secret", "password", "apiKey", "x-api-key", "1st.token/name",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			text := `{"` + name + `": "` + key + `", "kind": "bearer"}`
			want := `{"` + name + `": "` + masked + `", "kind": "bearer"}`
			assert.Equal(t, want, Redact(text))
			assert.Equal(t, want, RedactJSON(text))
			assert.Equal(t, "exit 1: "+want, Redact("exit 1: "+text))

			// Tool output often holds JSON as an escaped string.
			escape := strings.NewReplacer(`"`, `\"`)
			assert.Equal(t, `out="`+escape.Replace(want)+`"`, Redact(`out="`+escape.Replace(text)+`"`))
			assert.Equal(t, `{"out":"`+escape.Replace(want)+`"}`, RedactJSON(`{"out":"`+escape.Replace(text)+`"}`))

			// A record cut off inside the value.
			assert.NotContains(t, RedactJSON(`{"`+name+`":"`+key), key)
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
	} {
		assert.Equal(t, text, Redact(text))
		assert.Equal(t, text, RedactJSON(text))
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
}
