//go:build pgtest

package postgres

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/server"
)

// A hosted listing can rename either side of a Claude conversation, so the ID
// alone doesn't say whether a session is a subagent.
func TestHostedResumeClaudeAliases(t *testing.T) {
	t.Parallel()
	const conversation = "11111111-2222-3333-4444-555555555555"
	f := newProjectionFixture(t)
	project := func(t *testing.T, device, id, sourceID, parent string, rel parser.RelationshipType) (rawsync.CanonicalManifest, rawsync.CommitResult) {
		t.Helper()
		m, accepted := f.accept(t, device, "capture-"+device, "", parser.AgentClaude)
		outcome := parser.ParseOutcome{ResultSetComplete: true, ForceReplace: true, Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: id, SourceSessionID: sourceID, ParentSessionID: parent, RelationshipType: rel,
				Agent: parser.AgentClaude, Project: "synthetic", Machine: "capture-device",
				StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			},
			Messages: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "Check this example for " + id}},
		}}}}
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, rawderive.ParsedManifest{Outcome: outcome}))
		return m, accepted
	}
	// The subagent transcript records its conversation's ID and arrives first,
	// so the conversation is listed under the subagent's name.
	child, _ := project(t, "device-a", "agent-child", conversation, conversation, parser.RelSubagent)
	project(t, "device-b", conversation, conversation, "", parser.RelNone)
	// A retained archive subagent that collides with an upload is listed as
	// legacy~<digest>, and records no provider session ID.
	project(t, "device-c", "agent-kept", "", "", parser.RelSubagent)
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent,relationship_type,message_count,user_message_count) VALUES('agent-kept','synthetic','archive','claude','subagent',2,1)`)
	require.NoError(t, err)
	// A subagent left alone under its conversation's ID takes that ID.
	const later = "22222222-3333-4444-5555-666666666666"
	parent, _ := project(t, "device-d", later, later, "", parser.RelNone)
	project(t, "device-e", "agent-late", later, later, parser.RelSubagent)
	// A retained archive subagent can record its conversation's ID as its source.
	const kept = "33333333-4444-5555-6666-777777777777"
	project(t, "device-f", "agent-sourced", "", "", parser.RelSubagent)
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent,relationship_type,source_session_id,message_count,user_message_count) VALUES('agent-sourced','synthetic','archive','claude','subagent',$1,2,1)`, kept)
	require.NoError(t, err)
	// A fork records the conversation it branched from.
	const forked = "44444444-5555-6666-7777-888888888888"
	project(t, "device-g", forked, forked, "", parser.RelNone)
	fork, _ := project(t, "device-h", forked+"-entry", forked, forked, parser.RelFork)
	// A fork left alone in its conversation's group takes the name of the
	// subagent that arrived first.
	const named = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	first, _ := project(t, "device-i", "agent-named", named, named, parser.RelSubagent)
	project(t, "device-j", named+"-entry", named, named, parser.RelFork)
	// SSH sync stores a session under its host's name.
	const remote = "55555555-6666-7777-8888-999999999999"
	for id, rel := range map[string]string{"box~" + remote: "subagent", "box~" + remote + "-entry": "fork"} {
		_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent,relationship_type,source_session_id,message_count,user_message_count) VALUES($1,'synthetic','box','claude',$2,$3,2,1)`, id, rel, remote)
		require.NoError(t, err)
	}

	h, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	// Purging the subagent leaves only the conversation in the group.
	childID := f.alias(t, child)
	require.NoError(t, h.SoftDeleteSession(t.Context(), childID))
	_, err = h.DeleteSessionIfTrashed(t.Context(), childID)
	require.NoError(t, err)
	firstID := f.alias(t, first)
	require.NoError(t, h.SoftDeleteSession(t.Context(), firstID))
	_, err = h.DeleteSessionIfTrashed(t.Context(), firstID)
	require.NoError(t, err)
	parentID := f.alias(t, parent)
	require.NoError(t, h.SoftDeleteSession(t.Context(), parentID))
	_, err = h.DeleteSessionIfTrashed(t.Context(), parentID)
	require.NoError(t, err)
	cfg, err := config.Default()
	require.NoError(t, err)
	cfg.DataDir = t.TempDir()
	app := server.New(cfg, h, nil)

	page, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 20, IncludeChildren: true})
	require.NoError(t, err)
	var mainID, legacyID, sourcedID string
	for _, s := range page.Sessions {
		switch {
		case s.RelationshipType == "" && s.SourceSessionID == conversation:
			mainID = s.ID
		case strings.HasPrefix(s.ID, "legacy~") && s.SourceSessionID == kept:
			sourcedID = s.ID
		case strings.HasPrefix(s.ID, "legacy~"):
			legacyID = s.ID
		}
	}
	require.Equal(t, "agent-child", mainID, "conversation listed under the subagent's name")
	require.NotEmpty(t, legacyID, "retained subagent: %+v", page.Sessions)

	resume := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sessions/"+id+"/resume", strings.NewReader(`{"command_only":true}`))
		req.Host = "localhost:8080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://localhost:8080")
		w := httptest.NewRecorder()
		app.Handler().ServeHTTP(w, req)
		return w
	}
	assertResumes := func(t *testing.T, id, want string) {
		t.Helper()
		w := resume(id)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var response struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, "claude --resume "+want, response.Command)
	}
	assertRefused := func(t *testing.T, id string) {
		t.Helper()
		w := resume(id)
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "Claude Code cannot resume a subagent")
	}
	t.Run("conversation listed as a subagent", func(t *testing.T) {
		assertResumes(t, mainID, conversation)
	})
	t.Run("retained subagent", func(t *testing.T) { assertRefused(t, legacyID) })
	t.Run("subagent left under its conversation's ID", func(t *testing.T) {
		s, err := h.GetSessionFull(t.Context(), later)
		require.NoError(t, err)
		require.NotNil(t, s)
		require.Equal(t, later, s.ID)
		require.Equal(t, "subagent", s.RelationshipType)
		assertRefused(t, later)
	})
	t.Run("retained subagent recording its conversation", func(t *testing.T) {
		require.NotEmpty(t, sourcedID, "sessions: %+v", page.Sessions)
		assertRefused(t, sourcedID)
	})
	t.Run("fork", func(t *testing.T) { assertResumes(t, f.alias(t, fork), forked) })
	t.Run("SSH-synced subagent type", func(t *testing.T) { assertResumes(t, "box~"+remote, remote) })
	t.Run("SSH-synced fork", func(t *testing.T) { assertResumes(t, "box~"+remote+"-entry", remote) })
	t.Run("fork listed under a subagent's name", func(t *testing.T) {
		s, err := h.GetSessionFull(t.Context(), "agent-named")
		require.NoError(t, err)
		require.NotNil(t, s)
		require.Equal(t, "agent-named", s.ID)
		require.Equal(t, "fork", s.RelationshipType)
		assertResumes(t, s.ID, named)
	})
}
