package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

const codexPatchHealthUUID = "019eb791-cf7d-75c1-8439-9ed74c122c01"

const (
	codexPatchWriteFailed  = "Exit code: 1\nWall time: 0.1 seconds\nOutput:\nFailed to write file module/migration.md\n"
	codexPatchWriteOK      = "Exit code: 0\nWall time: 0.1 seconds\nOutput:\nSuccess. Updated the following files:\nA module/migration.md\n"
	codexPatchVerifyFailed = "apply_patch verification failed: Failed to find expected lines in module/migration.md"
)

func codexPatchCallLine(call int) string {
	return fmt.Sprintf(`{"type":"response_item","timestamp":"2024-01-01T10:00:%02dZ","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"patch_%d","input":"*** Begin Patch\n*** Add File: module%d/migration.md\n+text\n*** End Patch"}}`, 2*call+2, call, call)
}

// codexPatchOutputLine omits status, as Codex does for apply_patch results.
func codexPatchOutputLine(call int, output string) string {
	return fmt.Sprintf(`{"type":"response_item","timestamp":"2024-01-01T10:00:%02dZ","payload":{"type":"custom_tool_call_output","call_id":"patch_%d","output":%q}}`, 2*call+3, call, output)
}

func codexPatchHealthLines(outputs ...string) []string {
	lines := []string{
		testjsonl.CodexSessionMetaJSON(codexPatchHealthUUID, "/workspace/project-a", "codex_cli_rs", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "write the migration notes", "2024-01-01T10:00:01Z"),
	}
	for i, output := range outputs {
		lines = append(lines, codexPatchCallLine(i), codexPatchOutputLine(i, output))
	}
	return append(lines, testjsonl.CodexMsgJSON("assistant", "That is where the files stand.", "2024-01-01T10:00:30Z"))
}

func codexPatchOutcomes(t *testing.T, database *archivedb.DB, sessionID string) (outcomes, endings []string) {
	t.Helper()
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			require.NotNil(t, call.ObservedOutcome)
			outcomes = append(outcomes, *call.ObservedOutcome)
			if call.SequenceEnding != nil {
				endings = append(endings, *call.SequenceEnding)
			}
		}
	}
	return outcomes, endings
}

func TestCodexPatchFailuresCountInToolHealth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		outputs      []string
		wantFailures int
		wantStreak   int
		wantOutcome  string
		wantCalls    []string
		wantEndings  []string
	}{
		{"writes succeed", []string{codexPatchWriteOK, codexPatchWriteOK, codexPatchWriteOK}, 0, 0, "completed", []string{"content", "content", "content"}, nil},
		{"middle write succeeds", []string{codexPatchWriteFailed, codexPatchWriteOK, codexPatchWriteFailed}, 2, 1, "completed", []string{"errored", "content", "errored"}, []string{"recovered", "open"}},
		{"writes fail", []string{codexPatchWriteFailed, codexPatchWriteFailed, codexPatchWriteFailed}, 3, 3, "errored", []string{"errored", "errored", "errored"}, []string{"open"}},
		{"verification fails", []string{codexPatchVerifyFailed, codexPatchVerifyFailed, codexPatchVerifyFailed}, 3, 3, "errored", []string{"errored", "errored", "errored"}, []string{"open"}},
	} {
		for path, stagedMin := range map[string]int64{"collected": 0, "staged": 1} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				t.Parallel()
				database := openTestDB(t)
				root := syncfixture.WriteCodexTranscriptRoot(t, codexPatchHealthUUID, testjsonl.JoinJSONL(codexPatchHealthLines(tc.outputs...)...))
				syncCodexParityEngine(t, database, root, stagedMin)

				sessionID := "codex:" + codexPatchHealthUUID
				session, err := database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, tc.wantFailures, session.ToolFailureSignalCount)
				assert.Equal(t, tc.wantStreak, session.ConsecutiveFailureMax)
				assert.Equal(t, tc.wantOutcome, session.Outcome)
				outcomes, endings := codexPatchOutcomes(t, database, sessionID)
				assert.Equal(t, tc.wantCalls, outcomes)
				assert.Equal(t, tc.wantEndings, endings)
			})
		}
	}
}

func TestCodexLatePatchFailureCountsInToolHealth(t *testing.T) {
	t.Parallel()
	lines := codexPatchHealthLines(codexPatchWriteFailed)
	// The call is already archived when its result arrives.
	root := syncfixture.WriteCodexTranscriptRoot(t, codexPatchHealthUUID, testjsonl.JoinJSONL(lines[:3]...))
	database := openTestDB(t)
	engine := syncCodexParityEngine(t, database, root, 0)

	path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+codexPatchHealthUUID+".jsonl")
	testutil.AppendFile(t, path, testjsonl.JoinJSONL(lines[3:]...))
	loads := database.MessagesLoads.Load()
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.FlushSignals()
	require.Equal(t, loads, database.MessagesLoads.Load(), "the late result must take the incremental signal path")

	sessionID := "codex:" + codexPatchHealthUUID
	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, session.LastWriteIncremental)
	assert.Equal(t, 1, session.ToolFailureSignalCount)
	outcomes, _ := codexPatchOutcomes(t, database, sessionID)
	assert.Equal(t, []string{"errored"}, outcomes)
}

// A fork whose parent is missing keeps its archived calls when the source is
// shorter on the retry. Their results are staged again from the archive.
func TestCodexForkRetainedPatchFailureCountsInToolHealth(t *testing.T) {
	t.Parallel()
	const child, parent = "22222222-2222-4222-8222-222222222222", "11111111-1111-4111-8111-111111111111"
	const start = "2024-01-01T10:00:00Z"
	root := t.TempDir()
	childPath := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+child+".jsonl")
	meta := testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(child, parent, "/workspace", "user", start))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:                map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
	})
	t.Cleanup(engine.Close)
	body := meta + testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", start),
		codexPatchCallLine(0), codexPatchOutputLine(0, codexPatchWriteFailed),
	)
	require.NoError(t, os.WriteFile(childPath, []byte(body), 0o600))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Deferred)

	sessionID := "codex:" + child
	require.NoError(t, os.WriteFile(childPath, []byte(meta), 0o600))
	require.NoError(t, engine.TrySyncSessionWithSubagentsContext(t.Context(), sessionID))
	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, 1, session.ToolFailureSignalCount)
	outcomes, _ := codexPatchOutcomes(t, database, sessionID)
	assert.Equal(t, []string{"errored"}, outcomes)
}

func TestBackfillSignalsVersion14CodexPatchFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	lines := codexPatchHealthLines(codexPatchWriteFailed, codexPatchWriteFailed, codexPatchWriteFailed)
	root := syncfixture.WriteCodexTranscriptRoot(t, codexPatchHealthUUID, testjsonl.JoinJSONL(lines...))
	engine := syncCodexParityEngine(t, database, root, 0)
	const id = "codex:" + codexPatchHealthUUID
	require.NoError(t, database.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
		Outcome: "completed", QualitySignals: db.QualitySignals{Version: 14},
	}))
	require.NoError(t, database.BackfillSignals(ctx, engine.BackfillSignalComputer()))
	session, err := database.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, db.CurrentQualitySignalVersion, session.QualitySignalVersion)
	assert.Equal(t, 3, session.ToolFailureSignalCount)
	assert.Equal(t, "errored", session.Outcome)
}
