package server_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestFrictionLookupRoute(t *testing.T) {
	te := setup(t)
	ctx := t.Context()
	failures := []struct{ id, text, status string }{
		{"claude:status-401", "request failed (status:401)\nUnauthorized 100%", "errored"},
		{"claude:status-503", "request failed (status:503)\nUnavailable", "errored"},
		{"claude:image-91", "manifest for acme/team.go:91 not found", "errored"},
		{"claude:image-92", "manifest for acme/team.go:92 not found", "errored"},
		{"claude:success", "status:401 status:503 manifest for acme/team.go:91 not found", "completed"},
	}
	want := make(map[string]db.FrictionErrorOccurrence)
	for _, f := range failures {
		session := db.Session{ID: f.id, Agent: "claude", Project: "sample", Machine: "local"}
		messages := []db.Message{
			{SessionID: f.id, Ordinal: 0, Role: "user", Content: "Run the command"},
			{SessionID: f.id, Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{
				{
					ToolName: "Bash", Category: "Bash", ResultContent: "status:401", ToolUseID: "first",
					ResultEvents: []db.ToolResultEvent{{Status: "completed", Content: "status:401"}},
				},
				{
					ToolName: "Bash", Category: "Bash", ResultContent: f.text, ToolUseID: "second",
					ResultEvents: []db.ToolResultEvent{{Status: f.status, Content: f.text}},
				},
			}},
		}
		require.NoError(t, te.db.UpsertSession(ctx, session))
		require.NoError(t, te.db.ReplaceSessionMessages(ctx, f.id, messages))
		update, err := ingest.ComputeSessionFriction(session, messages, nil, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.NoError(t, te.db.UpdateSessionSignals(ctx, f.id, db.SessionSignalUpdate{Friction: &update}))
		want[f.id] = db.FrictionErrorOccurrence{
			SessionID: f.id, FailingOrdinal: 1, CallIndex: 1, ToolName: "Bash", Text: f.text,
		}
	}
	for _, tc := range []struct {
		name, body string
		ids        []string
	}{
		{"401", `{"text":"status:401"}`, []string{"claude:status-401"}},
		{"503", `{"text":"status:503"}`, []string{"claude:status-503"}},
		{"status broad", `{"text":"status:"}`, []string{"claude:status-401", "claude:status-503"}},
		{"tag 91", `{"text":"acme/team.go:91"}`, []string{"claude:image-91"}},
		{"tag 92", `{"text":"acme/team.go:92"}`, []string{"claude:image-92"}},
		{"tag broad", `{"text":"acme/team.go:"}`, []string{"claude:image-91", "claude:image-92"}},
		{"multiline", `{"text":")\nUnauthorized"}`, []string{"claude:status-401"}},
		{"literal percent", `{"text":"%"}`, []string{"claude:status-401"}},
		{"filtered", `{"text":"status:","tool":"Bash","limit":1}`, []string{"claude:status-401"}},
		{"different tool", `{"text":"status:","tool":"Edit"}`, nil},
		{"no case folding", `{"text":"Status:"}`, nil},
		{"no match", `{"text":"acme/team.go:93"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := te.post(t, "/api/v1/friction/lookup", tc.body)
			assertStatus(t, w, http.StatusOK)
			var out db.FrictionLookupResult
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			require.NotNil(t, out.Occurrences)
			require.Len(t, out.Occurrences, len(tc.ids))
			for i, id := range tc.ids {
				got := out.Occurrences[i]
				got.WebURL = ""
				assert.Equal(t, want[id], got)
			}
		})
	}

	for _, body := range []string{`{}`, `{"text":""}`, `{"text":" \n "}`, `{"text":"\u0000"}`, `{"text":"status:","limit":101}`} {
		t.Run(body, func(t *testing.T) {
			assertStatus(t, te.post(t, "/api/v1/friction/lookup", body), http.StatusBadRequest)
		})
	}
}
