package server_test

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

const fxRetrySession = "fx:retry-session"

func readRetryFindings(t *testing.T, te *testEnv, sessionID string) []service.FrictionFindingView {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/friction/findings?session_id="+sessionID+"&kind=error", nil)
	rec := httptest.NewRecorder()
	te.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page service.FrictionFindingPage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	return page.Findings
}

func readFxRetryFindings(t *testing.T, te *testEnv) []service.FrictionFindingView {
	t.Helper()
	findings := readRetryFindings(t, te, fxRetrySession)
	require.Len(t, findings, 3)
	return findings
}

func TestFrictionObservedRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy config.ArchiveContent
		link   bool
	}{
		{"full", config.ArchiveContentFull, true},
		{"redacted", config.ArchiveContentTranscripts, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setup(t)
			ctx := t.Context()
			engine := sync.NewEngine(ctx, te.db, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {filepath.Join("..", "parser", "testdata", "fx-retry")}},
				Machine:   "test", ArchiveContent: tc.policy, FrictionEnabled: true,
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Equal(t, 1, stats.Synced, "%+v", stats)
			_, err := engine.BackfillFriction(ctx)
			require.NoError(t, err)

			if tc.policy == config.ArchiveContentTranscripts {
				// Blank failed tool results (including redacted outputs) are
				// suppressed as noise for every tool.
				assert.Empty(t, readRetryFindings(t, te, fxRetrySession))
				return
			}
			findings := readFxRetryFindings(t, te)
			for i, want := range []int{1, 9, 15} {
				require.NotNil(t, findings[i].MessageOrdinal)
				assert.Equal(t, want, *findings[i].MessageOrdinal)
				assert.Equal(t, new(0), findings[i].CallIndex)
				if tc.link && i < 2 {
					assert.Equal(t, &db.FrictionRetry{MessageOrdinal: 11, CallIndex: 1}, findings[i].Retry)
				} else {
					assert.Nil(t, findings[i].Retry)
				}
			}
		})
	}
}

func TestFrictionObservedRetryRequiresReparseOfLegacyEvidence(t *testing.T) {
	t.Parallel()
	te := setup(t)
	ctx := t.Context()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "retry-session")
	fixtureDir := filepath.Join("..", "parser", "testdata", "fx-retry", "retry-session")
	require.NoError(t, os.Mkdir(sessionDir, 0o700))
	metadata, err := os.ReadFile(filepath.Join(fixtureDir, "session.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "session.json"), metadata, 0o600))
	frames, err := os.ReadFile(filepath.Join(fixtureDir, "events.jsonl"))
	require.NoError(t, err)
	eventsPath := filepath.Join(sessionDir, "events.jsonl")
	// Earlier archives kept normalized success/failure status, but never
	// recorded proof that the provider output and input were complete.
	legacy := bytes.ReplaceAll(frames, []byte(`,"argument_integrity":"valid"`), nil)
	require.NoError(t, os.WriteFile(eventsPath, legacy, 0o600))
	engine := sync.NewEngine(ctx, te.db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}},
		Machine:   "test", FrictionEnabled: true,
	})
	t.Cleanup(engine.Close)
	backfill := func() {
		t.Helper()
		_, err := engine.BackfillFriction(ctx)
		require.NoError(t, err)
	}
	stats := engine.SyncAll(ctx, nil)
	require.Equal(t, 1, stats.Synced, "%+v", stats)
	require.NoError(t, te.db.SetSessionDataVersion(ctx, fxRetrySession, 197))
	backfill()
	for _, finding := range readFxRetryFindings(t, te) {
		assert.Nil(t, finding.Retry)
	}
	require.NoError(t, te.db.SetSessionDataVersion(ctx, fxRetrySession, db.CurrentDataVersion()))
	backfill()
	for _, finding := range readFxRetryFindings(t, te) {
		assert.Nil(t, finding.Retry)
	}

	require.NoError(t, os.WriteFile(eventsPath, frames, 0o600))
	stats = engine.SyncAll(ctx, nil)
	require.Equal(t, 1, stats.Synced, "%+v", stats)
	backfill()
	findings := readFxRetryFindings(t, te)
	assert.Equal(t, &db.FrictionRetry{MessageOrdinal: 11, CallIndex: 1}, findings[0].Retry)
	assert.Nil(t, findings[2].Retry)
}

func TestFrictionObservedRetryIgnoresCodexTextBoundaries(t *testing.T) {
	te := setup(t)
	ctx := t.Context()
	const header = "Exit code: 0\nWall time: 1 second\nOutput:"
	const body = " trailing prose\nFAIL sample"
	const input = `{"cmd":"sample"}`
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"whole", []string{header + body}},
		{"split", []string{header, body}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "codex:" + tc.name
			var events []db.ToolResultEvent
			for i, part := range tc.parts {
				events = append(events, db.ToolResultEvent{ToolUseID: "retry", Source: "function_call_output", Content: part, ContentLength: len(part), EventIndex: i})
			}
			require.NoError(t, te.db.UpsertSession(ctx, db.Session{ID: id, Agent: "codex", Machine: "test", Project: "test", MessageCount: 2}))
			require.NoError(t, te.db.InsertMessages(ctx, []db.Message{
				{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "exec_command", ToolUseID: "failure", InputJSON: input}}},
				{SessionID: id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "exec_command", ToolUseID: "retry", InputJSON: input, ResultEvents: events}}},
			}))
			finding := db.FrictionFinding{
				SessionID: id, Kind: "error", Detector: "error", ToolName: "exec_command", MessageOrdinal: new(0), CallIndex: new(0), Text: "command not found",
			}
			require.NoError(t, te.db.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v7", Findings: []db.FrictionFinding{finding}},
			}))
			findings := readRetryFindings(t, te, id)
			require.Len(t, findings, 1)
			assert.Nil(t, findings[0].Retry)
		})
	}
}
