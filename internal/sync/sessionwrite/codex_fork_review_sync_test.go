package sessionwrite_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkReviewContentIdentity(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			turn := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime))
			require.NoError(t, os.WriteFile(cp, []byte(meta+turn+testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "archived answer", syncenv.CodexForkTime), testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			// A shorter snapshot has different content at the same source position.
			require.NoError(t, os.WriteFile(cp, []byte(meta+turn+testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "replacement answer", syncenv.CodexForkTime))), 0o600))
			for range 2 {
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
			}
			assert.Equal(t, []string{"archived answer", "replacement answer"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
			require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
			ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
			require.NoError(t, err)
			require.Len(t, ms, 2)
			assert.Equal(t, 5, ms[0].OutputTokens)
			assert.Zero(t, ms[1].OutputTokens, "saved usage belongs only to the archived answer")
		})
	}
}

func TestCodexForkReviewSharedTraeXOrigin(t *testing.T) {
	t.Parallel()
	e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentTraeX)
	body := meta + testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime),
		`{"timestamp":"2026-09-01T10:00:00Z","type":"history_mutation","payload":{"operation":"append","items":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Question"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"First"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Second"}]}]}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_1","usage":{"input_tokens":20,"output_tokens":5}}}`,
	)
	require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
	for range 3 {
		require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "traex:"+syncenv.CodexForkChild))
		assert.Equal(t, []string{"Question", "First", "Second"}, syncfixture.MessageContents(t, d, "traex:"+syncenv.CodexForkChild))
	}
}

func TestCodexForkReviewNormalizedIdentity(t *testing.T) {
	t.Parallel()
	e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	body := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "answer\x00text", syncenv.CodexForkTime))
	require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
	for range 3 {
		require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
	}
	assert.Equal(t, []string{"answertext"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
}

func TestCodexForkReviewRecoveryKeepsBorrowedMetadata(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))
			require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "saved output", syncenv.CodexForkTime), testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
			require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
			for range 3 {
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
				require.NoError(t, err)
				require.Len(t, ms, 1)
				require.Len(t, ms[0].ToolCalls, 1)
				assert.Equal(t, "saved output", ms[0].ToolCalls[0].ResultContent)
				assert.Equal(t, 5, ms[0].OutputTokens)
			}
		})
	}
}

func TestCodexForkReviewMergesResultEvents(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))
			for _, output := range []string{"old output", "fresh output", "fresh output", "newest output"} {
				require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", output, syncenv.CodexForkTime))), 0o600))
				require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
			}
			ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
			require.NoError(t, err)
			require.Len(t, ms, 1)
			require.Len(t, ms[0].ToolCalls, 1)
			events := ms[0].ToolCalls[0].ResultEvents
			require.Len(t, events, 3)
			assert.Equal(t, "old output", events[0].Content)
			assert.Equal(t, "fresh output", events[1].Content)
			assert.Equal(t, "newest output", events[2].Content)
			assert.Equal(t, "newest output", ms[0].ToolCalls[0].ResultContent)
		})
	}
}

func TestCodexForkReviewRetainedActivityBounds(t *testing.T) {
	t.Parallel()
	e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	const later = "2026-09-01T11:00:00Z"
	require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", later), testjsonl.CodexMsgJSON("user", "saved prompt", later))), 0o600))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
	require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
	require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
	s, err := d.GetSessionFull(t.Context(), "codex:"+syncenv.CodexForkChild)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, new(later), s.EndedAt)
	assert.Equal(t, new("saved prompt"), s.FirstMessage)
}

func TestCodexForkReviewHealthySkipsArchivedPayload(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, ordinalUsage := range []bool{false, true} {
			t.Run(strconv.FormatInt(stage, 10)+"/ordinalUsage="+strconv.FormatBool(ordinalUsage), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
				require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime), testjsonl.CodexFunctionCallOutputJSON("call_test", strings.Repeat("x", 32<<10), syncenv.CodexForkTime))), 0o600))
				require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
				id := "codex:" + syncenv.CodexForkChild
				if ordinalUsage {
					require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{SessionID: id, MessageOrdinal: new(0), Source: "turn", Model: "gpt-5", OutputTokens: 5, OccurredAt: syncenv.CodexForkTime, DedupKey: "historical"}}))
				}
				before := d.MessagesLoads.Load()
				for range 3 {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					assert.Equal(t, before, d.MessagesLoads.Load(), "authoritative full parses must not hydrate archived outputs")
					if ordinalUsage {
						events, err := d.GetUsageEvents(t.Context(), id)
						require.NoError(t, err)
						require.Len(t, events, 1)
						assert.Equal(t, new(0), events[0].MessageOrdinal)
					}
				}
			})
		}
	}
}

func TestCodexForkReviewTurnWithoutIDAndPreview(t *testing.T) {
	t.Parallel()
	e, d, cp, pp, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	parentBody := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "parent prompt", syncenv.CodexForkTime))
	require.NoError(t, os.WriteFile(pp, []byte(parentBody), 0o600))
	childBody := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "parent prompt", syncenv.CodexForkTime), `{"type":"turn_context","payload":{"model":"gpt-5"}}`, testjsonl.CodexMsgJSON("user", "child prompt", syncenv.CodexForkTime))
	require.NoError(t, os.WriteFile(cp, []byte(childBody), 0o600))
	require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
	assert.Equal(t, []string{"child prompt"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
	require.NoError(t, os.Remove(pp))
	require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
	assert.Equal(t, []string{"child prompt"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
	s, err := d.GetSessionFull(t.Context(), "codex:"+syncenv.CodexForkChild)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, new("child prompt"), s.FirstMessage)
}

func TestCodexForkReviewPreviewSkipsSlashCommand(t *testing.T) {
	const envelope = "<command-name>/model</command-name>"
	const output = "<local-command-stdout>Set model to gpt-5.5</local-command-stdout>"
	for _, tc := range []struct {
		name    string
		texts   []string
		want    *string
		rewrite bool
	}{
		{"command and output before prompt", []string{envelope, output, "child prompt"}, new("child prompt"), false},
		{"only command and output", []string{envelope, output}, nil, false},
		{"retained rows after rewrite", []string{envelope, "<system-reminder>context</system-reminder> repair"}, new("repair"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
			lines := []string{`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`}
			for _, text := range tc.texts {
				lines = append(lines, testjsonl.CodexMsgJSON("user", text, syncenv.CodexForkTime))
			}
			require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(lines...)), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			id := "codex:" + syncenv.CodexForkChild
			session, err := d.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.want, session.FirstMessage)
			assert.Equal(t, tc.texts, syncfixture.MessageContents(t, d, id))
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET first_message = ? WHERE id = ?", envelope, id)
				return err
			}))
			if tc.rewrite {
				require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
			}
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
			session, err = d.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.want, session.FirstMessage)
			assert.Equal(t, tc.texts, syncfixture.MessageContents(t, d, id))
		})
	}
}

func TestCodexForkReviewLegacyUsage(t *testing.T) {
	t.Parallel()
	e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	oldID := "codex:" + syncenv.CodexForkParent
	require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "live answer", syncenv.CodexForkTime))), 0o600))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: oldID, Agent: "codex", Project: "project", Machine: "local", FilePath: &cp}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), oldID, []db.Message{{SessionID: oldID, Role: "assistant", Content: "archived answer"}}))
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), oldID, []db.UsageEvent{{SessionID: oldID, MessageOrdinal: new(0), Source: "turn", Model: "gpt-5", InputTokens: 20, OutputTokens: 5, OccurredAt: syncenv.CodexForkTime}}))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), oldID, 17))
	stats := e.ResyncAll(t.Context(), nil)
	require.True(t, stats.ArchiveRebuilt)
	assert.Zero(t, stats.Failed)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), "resync: 1 session needs retry; why: ")
	events, err := d.GetUsageEvents(t.Context(), "codex:"+syncenv.CodexForkChild)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "codex:"+syncenv.CodexForkChild, events[0].SessionID)
	assert.Equal(t, new(0), events[0].MessageOrdinal)
	u, err := d.GetSessionUsage(t.Context(), "codex:"+syncenv.CodexForkChild, true)
	require.NoError(t, err)
	require.NotNil(t, u)
	assert.Equal(t, 5, u.TotalOutputTokens)
}

func TestCodexForkReviewUsageOrdinalsAfterReplayRemoval(t *testing.T) {
	t.Parallel()
	e, d, cp, pp, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	id := "codex:" + syncenv.CodexForkChild
	replay := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "parent answer", syncenv.CodexForkTime))
	body := meta + replay + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "child answer", syncenv.CodexForkTime))
	require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{
		{SessionID: id, MessageOrdinal: new(0), Source: "turn", Model: "gpt-5", OutputTokens: 40},
		{SessionID: id, MessageOrdinal: new(1), Source: "turn", Model: "gpt-5", OutputTokens: 5},
	}))
	require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))+replay), 0o600))
	for range 3 {
		require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
		events, err := d.GetUsageEvents(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, new(0), events[0].MessageOrdinal)
		assert.Equal(t, 5, events[0].OutputTokens)
		u, err := d.GetSessionUsage(t.Context(), id, true)
		require.NoError(t, err)
		require.NotNil(t, u)
		assert.Equal(t, 5, u.TotalOutputTokens)
	}
}

func TestCodexForkReviewCopiedProjection(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
			body := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallArgsJSON("exec_command", `{"cmd":"echo fixture"}`, syncenv.CodexForkTime), testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
			require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			require.NoError(t, os.Remove(cp))
			d.SetArchiveContent(policy)
			require.True(t, e.ResyncAll(t.Context(), nil).ArchiveRebuilt)
			require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
			require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
			u, err := d.GetSessionUsage(t.Context(), "codex:"+syncenv.CodexForkChild, true)
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, 5, u.TotalOutputTokens, "copied provenance must still restore the saved child usage")
		})
	}
}

func TestCodexForkReviewRetainedTranscriptLength(t *testing.T) {
	t.Parallel()
	for _, arguments := range []string{"", `{"cmd":"echo fixture"}`} {
		t.Run(arguments, func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, 1<<30, parser.AgentCodex)
			d.SetArchiveContent(config.ArchiveContentTranscripts)
			prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallArgsJSON("exec_command", arguments, syncenv.CodexForkTime))
			require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "saved output", syncenv.CodexForkTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			first, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
			require.NoError(t, err)
			require.Len(t, first, 1)
			require.Len(t, first[0].ToolCalls, 1)
			require.Equal(t, 12, first[0].ToolCalls[0].ResultContentLength)
			require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
			require.NoError(t, err)
			require.Len(t, ms, 1)
			require.Len(t, ms[0].ToolCalls, 1)
			assert.Empty(t, ms[0].ToolCalls[0].ResultContent)
			assert.Equal(t, 12, ms[0].ToolCalls[0].ResultContentLength)
			require.Len(t, ms[0].ToolCalls[0].ResultEvents, 1)
			assert.Empty(t, ms[0].ToolCalls[0].ResultEvents[0].Content)
			assert.Equal(t, 12, ms[0].ToolCalls[0].ResultEvents[0].ContentLength)
		})
	}
}

func TestCodexForkReviewSavedParentPage(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			pagePath := filepath.Join(filepath.Dir(pp), "rollout-2026-09-01T09-00-00-"+syncenv.CodexForkParent+"_33333333-3333-4333-8333-333333333333.jsonl")
			head := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "head answer", syncenv.CodexForkTime))
			page := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "page answer", syncenv.CodexForkTime), testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 100, 40, 0))
			child := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "child answer", syncenv.CodexForkTime), testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
			require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))+head), 0o600))
			require.NoError(t, os.WriteFile(pagePath, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaWithFieldsJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime, map[string]any{"history_mode": "paginated", "history_base": map[string]any{"thread_id": syncenv.CodexForkParent, "end_ordinal_exclusive": 3}}))+page), 0o600))
			require.NoError(t, os.WriteFile(cp, []byte(meta+head+page+child), 0o600))
			require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
			require.Equal(t, []string{"child answer"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
			require.NoError(t, os.Remove(pagePath))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
			assert.Equal(t, []string{"child answer"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
			u, err := d.GetSessionUsage(t.Context(), "codex:"+syncenv.CodexForkChild, true)
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, 5, u.TotalOutputTokens)
		})
	}
}

func TestCodexForkReviewStagedResultPrefix(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			cp := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+syncenv.CodexForkChild+".jsonl")
			body := testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(syncenv.CodexForkChild, syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime),
				testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{"ids": []string{"agent-1"}}, syncenv.CodexForkTime),
				testjsonl.CodexFunctionCallOutputJSON("call_wait", map[string]any{"status": map[string]any{"agent-1": map[string]any{"completed": "subagent finished"}}}, syncenv.CodexForkTime),
			)
			require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
			d := dbtest.OpenTestDB(t)
			e := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "remote", IDPrefix: "remote-host~", DisableFilesystemProjectDiscovery: true, StagedCodexParseMinBytes: stage})
			t.Cleanup(e.Close)
			id := "remote-host~codex:" + syncenv.CodexForkChild
			require.Zero(t, e.SyncAll(t.Context(), nil).Failed)
			first, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, first, 1)
			require.Len(t, first[0].ToolCalls, 1)
			require.Len(t, first[0].ToolCalls[0].ResultEvents, 1)
			require.Equal(t, "remote-host~codex:agent-1", first[0].ToolCalls[0].ResultEvents[0].SubagentSessionID)
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			ms, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, ms, 1)
			require.Len(t, ms[0].ToolCalls, 1)
			require.Len(t, ms[0].ToolCalls[0].ResultEvents, 1)
			assert.Equal(t, "remote-host~codex:agent-1", ms[0].ToolCalls[0].ResultEvents[0].SubagentSessionID)
		})
	}
}

func TestCodexForkRecoveredFullSourceStopsHydrating(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, ordinalUsage := range []bool{false, true} {
			t.Run(strconv.FormatInt(stage, 10)+"/ordinal="+strconv.FormatBool(ordinalUsage), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				id := "codex:" + syncenv.CodexForkChild
				body := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime), testjsonl.CodexFunctionCallOutputJSON("call_test", strings.Repeat("x", 32<<10), syncenv.CodexForkTime))
				require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				if ordinalUsage {
					require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{SessionID: id, MessageOrdinal: new(0), Source: "turn", Model: "gpt-5", OutputTokens: 5, OccurredAt: syncenv.CodexForkTime, DedupKey: "historical"}}))
				}
				beforeRecovery, err := d.GetCodexForkState(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, beforeRecovery)
				require.Len(t, beforeRecovery.Messages, 1)
				require.NotNil(t, beforeRecovery.Messages[0].PendingUsage)
				t.Logf("before recovery pending raw=%q", string(beforeRecovery.Messages[0].PendingUsage.TokenUsage))
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
				state, err := d.GetCodexForkState(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, state)
				t.Logf("after_recovery preserve=%v known=%v load_count=%d", state.PreserveHistory, state.ParentKnown, d.MessagesLoads.Load())
				before := d.MessagesLoads.Load()
				for refresh := range 3 {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					state, err = d.GetCodexForkState(t.Context(), id)
					require.NoError(t, err)
					require.NotNil(t, state)
					t.Logf("refresh=%d preserve=%v load_count=%d", refresh, state.PreserveHistory, d.MessagesLoads.Load())
					assert.False(t, state.PreserveHistory, "all original source records are available after parent recovery")
					assert.Equal(t, before, d.MessagesLoads.Load(), "recovered authoritative full parses must stop hydrating archived outputs")
				}
			})
		}
	}
}

func TestCodexForkEmptiedTranscript(t *testing.T) {
	t.Parallel()
	e, d, child, parent, meta := syncenv.NewCodexFork(t, 1<<30, parser.AgentCodex)
	replay := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "parent prompt", syncenv.CodexForkTime))
	own := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "child prompt", syncenv.CodexForkTime))
	header := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))
	require.NoError(t, os.WriteFile(parent, []byte(header+replay), 0o600))
	for _, content := range []string{meta + replay + own, meta + strings.Repeat(" ", 2000), meta} {
		require.NoError(t, os.WriteFile(child, []byte(content), 0o600))
		e.SyncAll(t.Context(), nil)
		msgs, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		assert.Equal(t, "child prompt", msgs[0].Content)
	}
}
