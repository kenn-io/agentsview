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
		{"lower-case name", "error: my_service_api_token_2=", ""},
		{"camel-case name", "error: mySampleServiceApiToken2=", ""},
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
// Only a value that reads as a variable name gives way to the one after it.
func TestRedactMasksBothHalvesOfACredentialPair(t *testing.T) {
	t.Parallel()
	first, second := fakeSecret(302, 24, testAlnum), fakeSecret(303, 40, testAlnum)
	got := Redact("credentials: " + first + ":" + second)
	assert.Equal(t, "credentials: …"+first[20:]+":…"+second[36:], got)
}

func TestRedactMasksSecretNamedInJSON(t *testing.T) {
	t.Parallel()
	key := fakeSecret(304, 40, testBase64)
	masked := "…" + key[36:]
	for _, name := range []string{
		"SecretAccessKey", "access_token", "client_secret", "password", "apiKey", "x-api-key",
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

// Tool input with a backslash is scanned one decoded string at a time. The
// finding must still see the value's name and keep its position in the field.
func TestScanFieldFindsSecretNamedInJSON(t *testing.T) {
	t.Parallel()
	key := fakeSecret(306, 40, testAlnum)
	for _, text := range []string{
		`{"client_secret":"` + key + `"}`,
		`{"note":"a\nb","client_secret":"` + key + `"}`,
		`{"note":"a\nb","1st.token/name":"` + key + `"}`,
	} {
		got := ScanField("tool_input", text, Scan)
		require.Len(t, got, 1, text)
		assert.Equal(t, key, text[got[0].Start:got[0].End])
		value, ok := Verify("high-entropy-assignment", "tool_input", text, got[0].Start, got[0].End)
		assert.True(t, ok)
		assert.Equal(t, key, value)
		assert.Empty(t, ScanField("tool_input", text, ScanDefinite))
	}
}
