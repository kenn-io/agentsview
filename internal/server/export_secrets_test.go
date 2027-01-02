package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// exportFakeAWSKey is an obviously fake AWS access key ID, split so this file
// does not hold the whole token.
const exportFakeAWSKey = "AKIA" + "7QHWN2DKR4FYPLJM"

const exportMaskedAWSKey = "AKIA…PLJM"

func seedSecretSession(t *testing.T, te *testEnv) {
	t.Helper()
	te.seedSession(t, "leaky", "my-app", 2)
	te.seedMessages(t, "leaky", 2, func(i int, m *db.Message) {
		if i == 0 {
			m.Content = "deploy with " + exportFakeAWSKey + " please"
			m.HasToolUse = true
			m.ToolCalls = []db.ToolCall{{
				ToolUseID: "tc-leaky",
				ToolName:  "Bash",
				Category:  "Bash",
				InputJSON: `{"command":"curl -H 'X-Key: ` + exportFakeAWSKey + `' https://example.com"}`,
			}}
		}
	})
}

func TestSessionExportsMaskSecretsUnlessRevealed(t *testing.T) {
	te := setup(t)
	seedSecretSession(t, te)

	for _, path := range []string{
		"/api/v1/sessions/leaky/export",
		"/api/v1/sessions/leaky/md",
		"/api/v1/sessions/leaky/tool-calls",
	} {
		t.Run(path, func(t *testing.T) {
			w := te.get(t, path)
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assert.NotContains(t, w.Body.String(), exportFakeAWSKey)
			assert.Contains(t, w.Body.String(), exportMaskedAWSKey)

			w = te.get(t, path+"?reveal=true")
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), exportFakeAWSKey)
		})
	}
}

// TestMarkdownExportMasksSecretsInToolArguments covers a key that JSON escapes
// hide from a plain-text scan: in serialized tool input, the "n" of "\n" sits
// against the key and removes its word boundary.
func TestMarkdownExportMasksSecretsInToolArguments(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "tool-leak", "my-app", 1)
	input := `{"file_path":"creds.txt","content":"[default]\n` + exportFakeAWSKey + `\n"}`
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "tool-leak", Role: "assistant", Content: "writing creds",
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Write", Category: "Write", InputJSON: input}},
	}}))

	w := te.get(t, "/api/v1/sessions/tool-leak/md")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), exportFakeAWSKey)
	assert.Contains(t, w.Body.String(), exportMaskedAWSKey)
	assert.Contains(t, w.Body.String(), "creds.txt", "unmasked arguments are kept")
}

func TestMarkdownExportMasksANSIColoredSecret(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "ansi-leak", "my-app", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "ansi-leak", Role: "assistant",
		Content: "printed \x1b[31m" + exportFakeAWSKey + "\x1b[0m in color",
	}}))

	w := te.get(t, "/api/v1/sessions/ansi-leak/md")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), exportFakeAWSKey)
	assert.Contains(t, w.Body.String(), exportMaskedAWSKey)
}

func TestRevealRequiresDirectLoopback(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seedSecretSession(t, te)
	assertStatus(t, te.post(t, "/api/v1/secrets/scan", ""), http.StatusOK)

	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/sessions/leaky/export?reveal=true"},
		{http.MethodGet, "/api/v1/sessions/leaky/md?reveal=true"},
		{http.MethodGet, "/api/v1/sessions/leaky/tool-calls?reveal=true"},
		{http.MethodGet, "/api/v1/search/content?pattern=deploy&reveal=true"},
		{http.MethodGet, "/api/v1/secrets?reveal=true"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			w := te.wrappedRequest(tc.method, tc.path)
			assertStatus(t, w, http.StatusOK)
			assert.Contains(t, w.Body.String(), exportFakeAWSKey)
			for _, header := range proxyHeaders {
				t.Run(header.name, func(t *testing.T) {
					w := te.wrappedRequest(tc.method, tc.path, withHeader(header.name, header.value))
					assertStatus(t, w, http.StatusForbidden)
					assertErrorResponse(t, w, "reveal is only permitted from localhost")
					assert.NotContains(t, w.Body.String(), exportFakeAWSKey)
				})
			}
		})
	}
}

func TestMarkdownExportPreservesDistinctMaskedToolResults(t *testing.T) {
	t.Parallel()
	const otherKey = "AKIA" + "8QHWN2DKR4FYPLJM"
	te := setup(t)
	te.seedSession(t, "masked-results", "synthetic", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "masked-results", Role: "assistant", Content: "[Bash]\n$ make audit", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call", ToolName: "Bash", Category: "Bash", ResultContent: exportFakeAWSKey,
			ResultEvents: []db.ToolResultEvent{{ToolUseID: "call", Source: "tool_result", Status: "errored", Content: otherKey}},
		}},
	}}))

	w := te.get(t, "/api/v1/sessions/masked-results/md")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, 2, strings.Count(w.Body.String(), exportMaskedAWSKey))
	assert.NotContains(t, w.Body.String(), exportFakeAWSKey)
	assert.NotContains(t, w.Body.String(), otherKey)
	assert.Contains(t, w.Body.String(), `status="errored"`)

	w = te.get(t, "/api/v1/sessions/masked-results/md?reveal=true")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), exportFakeAWSKey)
	assert.Contains(t, w.Body.String(), otherKey)
}

func TestMarkdownExportToolResultSummaries(t *testing.T) {
	cases := []struct {
		name, summary string
		events        []db.ToolResultEvent
		count         int
	}{
		{"matching", "mapleproof 37", []db.ToolResultEvent{{ToolUseID: "toolu_demo", Source: "tool_result", Status: "errored", Timestamp: "2025-01-15T10:00:05Z", Content: "mapleproof 37"}}, 1},
		{"timing", "mapleproof 37", []db.ToolResultEvent{{Timestamp: "2025-01-15T10:00:00Z"}, {ToolUseID: "toolu_demo", Source: "tool_result", Status: "errored", Timestamp: "2025-01-15T10:00:05Z", Content: "mapleproof 37"}}, 1},
		{"distinct", "audit failed", []db.ToolResultEvent{{ToolUseID: "toolu_demo", Source: "tool_result", Status: "errored", Timestamp: "2025-01-15T10:00:05Z", Content: "mapleproof 37"}}, 1},
		{"multiple", "mapleproof 37", []db.ToolResultEvent{{Status: "running", Content: "checking"}, {ToolUseID: "toolu_demo", Source: "tool_result", Status: "errored", Timestamp: "2025-01-15T10:00:05Z", Content: "mapleproof 37"}}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te := setup(t)
			te.seedSession(t, "results", "synthetic", 1)
			require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
				SessionID: "results", Role: "assistant", Content: "[Bash]\n$ make audit", HasToolUse: true,
				ToolCalls: []db.ToolCall{{ToolUseID: "toolu_demo", ToolName: "Bash", Category: "Bash", ResultContent: tc.summary, ResultEvents: tc.events}},
			}}))
			for _, query := range []string{"", "?reveal=true"} {
				w := te.get(t, "/api/v1/sessions/results/md"+query)
				require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
				out := w.Body.String()
				assert.Equal(t, tc.count, strings.Count(out, "mapleproof 37"))
				assert.Contains(t, out, `<tool_result tool_call_id="toolu_demo" source="tool_result" status="errored" timestamp="2025-01-15T10:00:05Z"><![CDATA[`+"\nmapleproof 37\n]]></tool_result>")
				if tc.name == "timing" {
					assert.Contains(t, out, `<tool_result tool_call_id="toolu_demo" timestamp="2025-01-15T10:00:00Z">`)
				}
				if tc.name == "distinct" {
					assert.Contains(t, out, "audit failed")
				}
				if tc.name == "multiple" {
					assert.Contains(t, out, `<tool_result tool_call_id="toolu_demo" status="running"><![CDATA[`+"\nchecking\n]]></tool_result>")
				}
			}
		})
	}
}
