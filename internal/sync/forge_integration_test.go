package sync_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestSyncEngineForgeBulkSync(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t,
		"forge-sync-1",
		"Forge Bulk Sync",
		syncenv.ForgeTestContext(t, "Please add Forge support.", "Added Forge support."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":360,"output_tokens":55,"cached_input_tokens":85}`,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})
	assertSessionProject(t, env.DB, "forge:forge-sync-1", "agentsview")
	syncenv.AssertSessionMessageCount(t, env.DB, "forge:forge-sync-1", 3)
	assertMessageRoles(t, env.DB, "forge:forge-sync-1", "user", "assistant", "assistant")
	assertToolCallCount(t, env.DB, "forge:forge-sync-1", 1)
	assertMessageContent(
		t, env.DB, "forge:forge-sync-1",
		"Please add Forge support.",
		"[Thinking]\nInspecting the code first.\n[/Thinking]",
		"Added Forge support.",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0, Synced: 0, Skipped: 0})
}

func TestForgeRebuildPreservesPushedSession(t *testing.T) {
	for _, scenario := range []string{"reserved only", "with unreserved"} {
		t.Run(scenario, func(t *testing.T) {
			env := syncenv.Setup(t)
			forge := syncenv.CreateForgeDB(t, env.ForgeDir)
			forge.AddConversation(t, "reserved", "Reserved", syncenv.ForgeTestContext(t, "native", "native answer"), "2026-05-02 09:58:15", "2026-05-02 10:00:16", `{}`)
			if scenario == "with unreserved" {
				forge.AddConversation(t, "other", "Other", syncenv.ForgeTestContext(t, "other prompt", "other answer"), "2026-05-02 09:58:15", "2026-05-02 10:00:16", `{}`)
			}
			receipt := db.SessionPushReceipt{SessionID: "forge:reserved", SourceOrigin: "source", PayloadHash: strings.Repeat("a", 64)}
			write := db.SessionBatchWrite{Session: db.Session{ID: receipt.SessionID, Agent: "forge", Machine: "source", MessageCount: 1, UserMessageCount: 1}, Messages: []db.Message{{SessionID: receipt.SessionID, Ordinal: 0, Role: "user", Content: "accepted snapshot"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}
			created, err := env.DB.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			require.True(t, created)
			stats := env.Engine.ResyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			require.Zero(t, stats.Failed)
			assert.Positive(t, stats.Skipped)
			messages, err := env.DB.GetAllMessages(t.Context(), receipt.SessionID)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "accepted snapshot", messages[0].Content)
			created, err = env.DB.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			assert.False(t, created)
			if scenario == "with unreserved" {
				other, err := env.DB.GetSession(t.Context(), "forge:other")
				require.NoError(t, err)
				require.NotNil(t, other)
			}
		})
	}
}

func TestReconcileWatchRootsGenericDBBackedProviderPreservesArchive(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t,
		"persistent-archive",
		"Persistent Forge Archive",
		syncenv.ForgeTestContext(t, "Preserve this prompt.", "Preserved."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":360,"output_tokens":55,"cached_input_tokens":85}`,
	)
	forge.Close(t)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(forge.Path))

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.ForgeDir}, false,
	))

	sess, err := env.DB.GetSession(t.Context(), "forge:persistent-archive")
	require.NoError(t, err)
	assert.NotNil(t, sess,
		"the generic DB-backed provider must preserve members after its SQLite archive vanishes")
}

func TestReconcileWatchRootsForgeDeletedMemberTombstonesSession(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	for _, id := range []string{"deleted-member", "surviving-member"} {
		forge.AddConversation(
			t, id, id,
			syncenv.ForgeTestContext(t, "Prompt for "+id, "Answer for "+id),
			"2026-05-02 09:58:15.741021507",
			"2026-05-02 10:00:16.848497543",
			`{"input_tokens":1,"output_tokens":1,"cached_input_tokens":0}`,
		)
	}
	require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)
	beforeDelete, err := env.DB.GetSessionFull(t.Context(), "forge:deleted-member")
	require.NoError(t, err)
	require.NotNil(t, beforeDelete)
	forge.MustExec(t, "delete Forge conversation",
		"DELETE FROM conversations WHERE conversation_id = ?", "deleted-member")

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.ForgeDir}, false,
	))

	deleted, err := env.DB.GetSession(t.Context(), "forge:deleted-member")
	require.NoError(t, err)
	assert.NotNil(t, deleted,
		"full sync must baseline dedicated streaming sources for later reconciliation")
	archived, err := env.DB.GetSessionFull(t.Context(), "forge:deleted-member")
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
	assert.Equal(t, beforeDelete.MessageCount, archived.MessageCount,
		"source loss must retain the archived transcript")
	surviving, err := env.DB.GetSession(t.Context(), "forge:surviving-member")
	require.NoError(t, err)
	assert.NotNil(t, surviving)
}

func TestReconcileWatchRootsForgeScopedPassPreservesUnscannedReplacement(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentForge, []string{rootA, rootB},
	)
	forgeA := syncenv.CreateForgeDB(t, rootA)
	forgeA.AddConversation(
		t, "moved-member", "Moved member",
		syncenv.ForgeTestContext(t, "original prompt", "original answer"),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":1,"output_tokens":1,"cached_input_tokens":0}`,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	forgeB := syncenv.CreateForgeDB(t, rootB)
	forgeB.AddConversation(
		t, "moved-member", "Moved member",
		syncenv.ForgeTestContext(t, "replacement prompt", "replacement answer"),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:01:16.848497543",
		`{"input_tokens":2,"output_tokens":2,"cached_input_tokens":0}`,
	)
	forgeA.MustExec(t, "remove original Forge conversation",
		"DELETE FROM conversations WHERE conversation_id = ?", "moved-member")

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{rootA}, false,
	))

	active, err := env.DB.GetSession(t.Context(), "forge:moved-member")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a scoped pass cannot prove absence below an unscanned provider root")
}

func TestSyncSingleSessionForge(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t,
		"forge-sync-single",
		"Forge Single Sync",
		syncenv.ForgeTestContext(t, "Please add single-sync support.", "Single sync complete."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":360,"output_tokens":55,"cached_input_tokens":85}`,
	)

	require.NoError(t, env.Engine.SyncSingleSession("forge:forge-sync-single"), "SyncSingleSession")
	assertSessionProject(t, env.DB, "forge:forge-sync-single", "agentsview")
	syncenv.AssertSessionMessageCount(t, env.DB, "forge:forge-sync-single", 3)

	src := env.Engine.FindSourceFile(t.Context(), "forge:forge-sync-single")
	// Forge is a provider-authoritative DB-backed provider: FindSourceFile
	// resolves the per-session virtual <db>#<conversationID> path the
	// provider parses, matching the stored session file_path.
	wantSrc := filepath.Join(env.ForgeDir, ".forge.db") + "#forge-sync-single"
	assert.Equal(t, wantSrc, src)

	mtime := env.Engine.SourceMtime(t.Context(), "forge:forge-sync-single")
	require.NotZero(t, mtime, "SourceMtime returned zero")

	_, storedMtime, ok := env.DB.GetSessionFileInfo(t.Context(), "forge:forge-sync-single")
	require.True(t, ok, "session file info not found")
	assert.Equal(t, mtime, storedMtime)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0, Synced: 0, Skipped: 0})
}

// ---------------------------------------------------------------------------
// Priority 1 — Multi-conversation incremental sync
// ---------------------------------------------------------------------------

func TestSyncForgeMultiConversationIncremental(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)

	// Seed two conversations.
	forge.AddConversation(
		t,
		"multi-conv-A", "Conversation A",
		syncenv.ForgeTestContext(t, "First prompt A.", "Answer A."),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00",
		`{"input_tokens":100,"output_tokens":20}`,
	)
	forge.AddConversation(
		t,
		"multi-conv-B", "Conversation B",
		syncenv.ForgeTestContext(t, "First prompt B.", "Answer B."),
		"2026-05-02 09:00:00", "2026-05-02 09:02:00",
		`{"input_tokens":120,"output_tokens":25}`,
	)

	// Full sync: both must be written.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2, Skipped: 0})
	assertSessionProject(t, env.DB, "forge:multi-conv-A", "agentsview")
	assertSessionProject(t, env.DB, "forge:multi-conv-B", "agentsview")

	// Capture the stored mtime for A (should remain unchanged after the partial sync).
	_, storedMtimeA, okA := env.DB.GetSessionFileInfo(t.Context(), "forge:multi-conv-A")
	require.True(t, okA, "session A file info not found after initial sync")

	// Update only B's updated_at (and its context) to simulate a newer version.
	updatedContextB := syncenv.ForgeTestContext(t, "First prompt B updated.", "Answer B updated.")
	forge.MustExec(t, "update B updated_at",
		`UPDATE conversations SET updated_at = '2026-05-02 09:03:00', context = ? WHERE conversation_id = 'multi-conv-B'`,
		updatedContextB,
	)

	// Partial sync: only B changed.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})

	// A's stored mtime must be unchanged.
	_, storedMtimeA2, okA2 := env.DB.GetSessionFileInfo(t.Context(), "forge:multi-conv-A")
	require.True(t, okA2, "session A file info not found after partial sync")
	assert.Equal(t, storedMtimeA, storedMtimeA2, "A's stored mtime changed")

	// B's stored mtime must have advanced.
	_, storedMtimeB2, okB2 := env.DB.GetSessionFileInfo(t.Context(), "forge:multi-conv-B")
	require.True(t, okB2, "session B file info not found after partial sync")
	assert.Greater(t, storedMtimeB2, storedMtimeA, "B's stored mtime did not advance")
}

// ---------------------------------------------------------------------------
// Priority 3 — FindSourceFile / SourceMtime when conversation disappears
// ---------------------------------------------------------------------------

func TestSyncForgeMissingConversation(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)

	forge.AddConversation(
		t,
		"disappearing-conv", "Disappearing",
		syncenv.ForgeTestContext(t, "I will vanish.", "Gone soon."),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00",
		`{"input_tokens":50,"output_tokens":10}`,
	)

	require.NoError(t, env.Engine.SyncSingleSession("forge:disappearing-conv"), "SyncSingleSession")

	// Now delete the conversation from .forge.db.
	forge.MustExec(t, "delete conversation",
		`DELETE FROM conversations WHERE conversation_id = 'disappearing-conv'`,
	)

	// FindSourceFile still returns the db path (it's a directory-level lookup).
	// SourceMtime returns 0 because the conversation row is gone.
	mtime := env.Engine.SourceMtime(t.Context(), "forge:disappearing-conv")
	assert.Zero(t, mtime, "SourceMtime after delete")

	src := env.Engine.FindSourceFile(t.Context(), "forge:disappearing-conv")
	assert.Empty(t, src, "FindSourceFile after delete")

	// SyncSingleSession must return an error indicating the conversation
	// could not be found (either "not found" or a db no-rows error).
	err := env.Engine.SyncSingleSession("forge:disappearing-conv")
	require.Error(t, err, "expected error from SyncSingleSession for deleted conversation")
	msg := strings.ToLower(err.Error())
	assert.True(t, strings.Contains(msg, "not found") || strings.Contains(msg, "no rows"),
		"expected 'not found' or 'no rows' error, got: %v", err)
}

func TestSyncForgeSyncSingleNonExistent(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	// Create an empty .forge.db so the provider discovers the DB.
	syncenv.CreateForgeDB(t, env.ForgeDir)

	err := env.Engine.SyncSingleSession("forge:does-not-exist")
	require.Error(t, err, "expected error for non-existent session")
	msg := strings.ToLower(err.Error())
	assert.True(t, strings.Contains(msg, "not found") || strings.Contains(msg, "no rows"),
		"expected 'not found' or 'no rows' error, got: %v", err)
}

// ---------------------------------------------------------------------------
// Priority 4 — Subagent linking end-to-end
// ---------------------------------------------------------------------------

func forgeParentContext(t *testing.T, childConvID string) string {
	t.Helper()
	messages := []map[string]any{
		{
			"message": map[string]any{
				"text": map[string]any{
					"role":      "User",
					"content":   "Run a sub-task.",
					"timestamp": "2026-05-02T10:00:00Z",
				},
			},
		},
		{
			"message": map[string]any{
				"text": map[string]any{
					"role": "Assistant",
					"tool_calls": []map[string]any{{
						"name":    "task",
						"call_id": "call_task_parent",
						"arguments": map[string]any{
							"session_id": childConvID,
							"prompt":     "do the child work",
						},
					}},
					"timestamp": "2026-05-02T10:00:01Z",
				},
			},
		},
	}
	raw, err := json.Marshal(map[string]any{"messages": messages})
	require.NoError(t, err)
	return string(raw)
}

func TestSyncForgeSubagentLinking(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)

	childID := "child-conv"
	parentID := "parent-conv"

	forge.AddConversation(
		t,
		parentID, "Parent",
		forgeParentContext(t, childID),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00",
		"",
	)
	forge.AddConversation(
		t,
		childID, "Child",
		syncenv.ForgeTestContext(t, "Child work.", "Child done."),
		"2026-05-02 09:00:30", "2026-05-02 09:01:30",
		"",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2, LinksUpdated: 1,
	})

	// After SyncAll the tool_call row must already carry subagent_session_id.
	// This is set by the parser before LinkSubagentSessions runs.
	var subagentSessID sql.NullString
	err := env.DB.Reader().QueryRow(t.Context(),
		`SELECT subagent_session_id FROM tool_calls WHERE session_id = ? AND tool_name = 'task'`,
		"forge:"+parentID,
	).Scan(&subagentSessID)
	require.NoError(t, err, "query tool_calls for parent")
	require.True(t, subagentSessID.Valid, "tool_calls.subagent_session_id not valid")
	assert.Equal(t, "forge:"+childID, subagentSessID.String)

	// SyncAll must now call LinkSubagentSessions after the Forge write,
	// so parent_session_id and relationship_type on the child must already
	// be set without any SyncSingleSession workaround.
	var parentSessID sql.NullString
	var relType sql.NullString
	err = env.DB.Reader().QueryRow(t.Context(),
		`SELECT parent_session_id, relationship_type FROM sessions WHERE id = ?`,
		"forge:"+childID,
	).Scan(&parentSessID, &relType)
	require.NoError(t, err, "query child session")
	require.True(t, parentSessID.Valid, "child parent_session_id not valid")
	assert.Equal(t, "forge:"+parentID, parentSessID.String)
	require.True(t, relType.Valid, "child relationship_type not valid")
	assert.Equal(t, "subagent", relType.String)
}

func TestSyncForgeSubagentLinkFailureRetriesOnUnchangedPoll(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(t, "parent-conv", "Parent",
		forgeParentContext(t, "child-conv"),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00", "")
	forge.AddConversation(t, "child-conv", "Child",
		syncenv.ForgeTestContext(t, "Child work.", "Child done."),
		"2026-05-02 09:00:30", "2026-05-02 09:01:30", "")
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			CREATE TRIGGER fail_subagent_link
			BEFORE UPDATE OF relationship_type ON sessions
			WHEN NEW.id = 'forge:child-conv' AND NEW.relationship_type = 'subagent'
			BEGIN
				SELECT RAISE(FAIL, 'injected linking failure');
			END;
		`)
		return err
	}))

	stats := env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, stats.Synced)
	assert.Equal(t, 1, stats.Failed)
	child, err := env.DB.GetSession(t.Context(), "forge:child-conv")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.Nil(t, child.ParentSessionID)

	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "DROP TRIGGER fail_subagent_link")
		return err
	}))
	require.NoError(t, env.Engine.ReconcileProviderRootsGrouped(
		t.Context(), []sync.ProviderRootsGroup{{
			Agent: parser.AgentForge, Roots: []string{env.ForgeDir},
		}},
	))
	child, err = env.DB.GetSession(t.Context(), "forge:child-conv")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "forge:parent-conv", *child.ParentSessionID)
}

func TestSyncForgeCanceledImportRetriesLinksOnUnchangedPoll(t *testing.T) {
	for _, rebuild := range []string{"none", "canceled", "failed swap", "installed"} {
		t.Run(rebuild, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentForge)
			defer env.Engine.Close()
			forge := syncenv.CreateForgeDB(t, env.ForgeDir)
			forge.AddConversation(t, "parent-conv", "Parent",
				forgeParentContext(t, "child-conv"),
				"2026-05-02 09:00:00", "2026-05-02 09:01:00", "")
			forge.AddConversation(t, "child-conv", "Child",
				syncenv.ForgeTestContext(t, "Child work.", "Child done."),
				"2026-05-02 09:00:30", "2026-05-02 09:01:30", "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stats := env.Engine.SyncAll(ctx, func(progress sync.Progress) {
				if progress.SessionsDone == 2 {
					cancel()
				}
			})
			require.True(t, stats.Aborted)
			require.Equal(t, 2, stats.Synced)
			child, err := env.DB.GetSession(t.Context(), "forge:child-conv")
			require.NoError(t, err)
			require.NotNil(t, child)
			require.Nil(t, child.ParentSessionID)

			switch rebuild {
			case "canceled":
				buildCtx, cancelBuild := context.WithCancel(t.Context())
				defer cancelBuild()
				reached := false
				stats = env.Engine.ResyncAll(buildCtx, func(p sync.Progress) {
					if p.Detail == "Copying sync metadata" {
						reached = true
						cancelBuild()
					}
				})
				require.True(t, reached)
				require.True(t, stats.Aborted)
				require.False(t, stats.ArchiveRebuilt)
			case "failed swap":
				restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
				defer restore()
				// A reader held across the build prevents the live archive
				// from closing, so the replacement cannot be installed.
				pinned, err := env.DB.Reader().Query(t.Context(), "SELECT 1")
				require.NoError(t, err)
				defer pinned.Close()
				stats = env.Engine.ResyncAll(t.Context(), nil)
				require.NoError(t, pinned.Err())
				require.NoError(t, pinned.Close())
				require.True(t, stats.Aborted)
				require.False(t, stats.ArchiveRebuilt)
			case "installed":
				stats = env.Engine.ResyncAll(t.Context(), nil)
				require.False(t, stats.Aborted)
				require.True(t, stats.ArchiveRebuilt)
				assert.False(t, env.Engine.PendingSubagentLinks(),
					"an installed replacement must not inherit the old retry")
			}
			if rebuild != "installed" {
				child, err = env.DB.GetSession(t.Context(), "forge:child-conv")
				require.NoError(t, err)
				require.NotNil(t, child)
				require.Nil(t, child.ParentSessionID,
					"a discarded rebuild must leave the live archive unchanged")
			}

			require.NoError(t, env.Engine.ReconcileProviderRootsGrouped(
				t.Context(), []sync.ProviderRootsGroup{{
					Agent: parser.AgentForge, Roots: []string{env.ForgeDir},
				}},
			))
			child, err = env.DB.GetSession(t.Context(), "forge:child-conv")
			require.NoError(t, err)
			require.NotNil(t, child)
			require.NotNil(t, child.ParentSessionID,
				"unchanged polling must repair links after a discarded rebuild")
			assert.Equal(t, "forge:parent-conv", *child.ParentSessionID)
			assert.False(t, env.Engine.PendingSubagentLinks())
		})
	}
}

// ---------------------------------------------------------------------------
// Priority 6 — Failure isolation: malformed JSON in one conversation
// ---------------------------------------------------------------------------

func TestSyncForgeFailureIsolation(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)

	// Valid conversation.
	forge.AddConversation(
		t,
		"valid-conv", "Valid",
		syncenv.ForgeTestContext(t, "Valid prompt.", "Valid answer."),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00",
		`{"input_tokens":50,"output_tokens":10}`,
	)

	// Malformed JSON context — buildForgeSession will return nil, nil, nil
	// (gjson.Parse(...).Get("messages").IsArray() == false).
	forge.AddConversation(
		t,
		"broken-conv", "Broken",
		"{not valid json",
		"2026-05-02 09:00:00", "2026-05-02 09:02:00",
		"",
	)

	// Should not panic; valid session must be written.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})
	assertSessionProject(t, env.DB, "forge:valid-conv", "agentsview")

	// Broken session must not be in the DB.
	var count int
	err := env.DB.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM sessions WHERE id = 'forge:broken-conv'",
	).Scan(&count)
	require.NoError(t, err, "query broken session")
	assert.Zero(t, count, "broken session present in DB")
}
