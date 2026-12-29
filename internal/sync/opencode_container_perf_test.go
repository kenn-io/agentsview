package sync_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeSessionPrefilterIssue1557(t *testing.T) {
	watcherLookups := make(map[int]int64)
	for _, n := range []int{5, 40} {
		for _, mode := range []string{"full", "streamed", "watcher"} {
			t.Run(fmt.Sprintf("sessions_%d/%s", n, mode), func(t *testing.T) {
				watcher := mode == "watcher"
				env := syncenv.SetupAgent(t, parser.AgentOpenCode)
				oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
				seedOpenCodeSQLiteTextSessions(t, oc, n, 1779012030000)
				require.Equal(t, n, env.Engine.SyncAll(t.Context(), nil).Synced)
				before := openCodeLocalModifiedSnapshot(t, env.DB, "opencode:ses00001")
				if watcher {
					oc.MustExec(t, "open project before editing", "UPDATE project SET time_updated = 1779015599000")
				}
				oc.UpdateSessionTime(t, "ses00000", 1779015630000)
				oc.ReplaceTextContent(t, "ses00000", "changed prompt", "changed answer", 1779015600000)
				engine := env.Engine
				if !watcher {
					engine = newOpenCodeFamilySQLiteTestEngine(t, parser.AgentOpenCode, env.OpencodeDir, env.DB)
					t.Cleanup(engine.Close)
				}
				scansBefore := opencode.OpenCodeContainerChildScans()
				lookupsBefore := opencode.OpenCodeSessionChildLookups()
				var stats sync.SyncStats
				switch mode {
				case "streamed":
					require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentOpenCode, []string{env.OpencodeDir}))
					stats = engine.LastSyncStats()
				case "watcher":
					require.NoError(t, engine.SyncPathsContext(t.Context(), []string{oc.Path}))
					stats = engine.LastSyncStats()
				default:
					stats = engine.SyncAll(t.Context(), nil)
				}
				require.False(t, stats.Aborted)
				assert.Equal(t, 1, stats.Synced)
				if watcher {
					assert.Zero(t, stats.Skipped)
				} else {
					assert.Equal(t, n-1, stats.Skipped)
				}
				assert.Zero(t, opencode.OpenCodeContainerChildScans()-scansBefore)
				lookups := opencode.OpenCodeSessionChildLookups() - lookupsBefore
				switch mode {
				case "watcher":
					watcherLookups[n] = lookups
				case "streamed":
					assert.LessOrEqual(t, lookups, int64(1))
				default:
					assert.Equal(t, int64(1), lookups)
				}
				assertMessageContent(t, env.DB, "opencode:ses00000", "changed prompt", "changed answer")
				assert.Equal(t, before, openCodeLocalModifiedSnapshot(t, env.DB, "opencode:ses00001"))
				assertMessageContent(t, env.DB, "opencode:ses00001", "prompt", "answer")
				if watcher {
					lookupsBefore = opencode.OpenCodeSessionChildLookups()
					settled := engine.SyncAll(t.Context(), nil)
					assert.Zero(t, settled.Synced)
					assert.Equal(t, n, settled.Skipped)
					assert.Zero(t, opencode.OpenCodeSessionChildLookups()-lookupsBefore)
				}
			})
		}
	}
	assert.Equal(t, watcherLookups[5], watcherLookups[40])
}

func TestOpenCodeLaunchSkipsUnchangedSessions(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	seedOpenCodeSQLiteTextSessions(t, oc, 3, 1779012030000)
	require.Equal(t, 3, env.Engine.SyncAll(t.Context(), nil).Synced)
	ids := []string{"opencode:ses00000", "opencode:ses00001", "opencode:ses00002"}
	before := openCodeLocalModifiedSnapshot(t, env.DB, ids...)

	oc.MustExec(t, "open project", "UPDATE project SET time_updated = 1779013000000")
	lookups := opencode.OpenCodeSessionChildLookups()
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{oc.Path}))
	assert.Equal(t, lookups, opencode.OpenCodeSessionChildLookups())
	// With no candidates LastSyncStats still describes the initial import.
	assert.Equal(t, before, openCodeLocalModifiedSnapshot(t, env.DB, ids...))

	require.NoError(t, env.DB.DeleteSyncStateByPrefix(t.Context(), "sqlite-container:"))
	engine := newOpenCodeFamilySQLiteTestEngine(t, parser.AgentOpenCode, env.OpencodeDir, env.DB)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Zero(t, stats.Synced)
	assert.Equal(t, 3, stats.Skipped)
}

func TestOpenCodeWatcherShowsReplyFromFailedTurn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		queued          bool
		syncBeforeEvent bool
		age             time.Duration
	}{
		{name: "failed turn"},
		{name: "queued prompt", queued: true},
		{name: "full sync before watcher event", syncBeforeEvent: true},
		{name: "idle session", age: 25 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentOpenCode)
			oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
			finished := time.Now().UnixMilli()
			start := finished - tc.age.Milliseconds() - 5
			seedOpenCodeSQLiteTextSessions(t, oc, 1, start+10)
			oc.AddSession(t, "probe", "proj", start, start+3)
			oc.AddMessage(t, "prompt", "probe", "user", start)
			oc.AddTextPart(t, "p1", "probe", "prompt", "question", start)
			oc.AddMessage(t, "reply", "probe", "assistant", start+1)
			want := []string{"question", "partial reply"}
			if tc.queued {
				oc.AddMessage(t, "queued", "probe", "user", start+2)
				oc.AddTextPart(t, "p2", "probe", "queued", "next question", start+2)
				want = append(want, "next question")
			}
			require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)

			oc.AddTextPart(t, "p3", "probe", "reply", "partial reply", finished-1)
			oc.MustExec(t, "finish failed reply",
				`UPDATE message SET data = ?, time_updated = ? WHERE id = 'reply'`,
				fmt.Sprintf(`{"role":"assistant","time":{"completed":%d},"error":{"name":"MessageAbortedError"}}`, finished), finished)

			if tc.syncBeforeEvent {
				env.Engine.SyncAll(t.Context(), nil)
			}
			scans := opencode.OpenCodeContainerChildScans()
			require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{oc.Path}))
			if tc.age > 0 {
				assertMessageContent(t, env.DB, "opencode:probe", "question")
				assert.Equal(t, scans, opencode.OpenCodeContainerChildScans())
				return
			}
			assertMessageContent(t, env.DB, "opencode:probe", want...)
			assert.Equal(t, 1, env.Engine.LastSyncStats().Synced)

			lookups := opencode.OpenCodeSessionChildLookups()
			require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{oc.Path}))
			assert.Equal(t, lookups, opencode.OpenCodeSessionChildLookups())
			assert.Equal(t, scans, opencode.OpenCodeContainerChildScans())
		})
	}
}

func TestOpenCodeWatcherPassDefersChildOnlyEditToFullDiscovery(t *testing.T) {
	for _, mode := range []string{"child below composite", "child above composite", "metadata below children"} {
		t.Run(mode, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentOpenCode)
			oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
			oc.AddProject(t, "proj", "/workspace/app")
			updated := int64(1779099999000)
			if mode == "metadata below children" {
				updated = 1779012030000
			}
			seedOpenCodeSQLiteTextSession(t, oc, "proj", "probe", 1779012000000, updated, "original prompt", "original answer")
			if mode == "metadata below children" {
				oc.MustExec(t, "raise child timestamps", "UPDATE part SET time_updated = ? WHERE session_id = ?", 1779099999000, "probe")
			}
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			switch mode {
			case "child below composite":
				oc.ReplaceTextContent(t, "probe", "swapped prompt", "swapped answer", 1779012500000)
			case "child above composite":
				oc.AddMessage(t, "late", "probe", "assistant", 1779200000000)
				oc.AddTextPart(t, "part-late", "probe", "late", "late answer", 1779200000000)
			default:
				oc.MustExec(t, "retitle below child timestamps", "UPDATE session SET title = ?, time_updated = ? WHERE id = ?", "renamed by watcher", 1779012040000, "probe")
			}
			scansBefore := opencode.OpenCodeContainerChildScans()
			lookupsBefore := opencode.OpenCodeSessionChildLookups()
			require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{oc.Path}))
			assert.Zero(t, opencode.OpenCodeContainerChildScans()-scansBefore)
			stats := env.Engine.LastSyncStats()
			if mode == "metadata below children" {
				assert.Equal(t, 1, stats.Synced)
				name := openCodeStoredSession(t, env.DB, "opencode:probe").SessionName
				require.NotNil(t, name)
				assert.Equal(t, "renamed by watcher", *name)
			} else {
				assert.Zero(t, opencode.OpenCodeSessionChildLookups()-lookupsBefore)
			}
			assertMessageContent(t, env.DB, "opencode:probe", "original prompt", "original answer")
		})
	}
}

func TestOpenCodeHiddenChildChangesAreDetected(t *testing.T) {
	t.Parallel()
	deleteAssistant := func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
		t.Helper()

		oc.MustExec(t, "delete assistant parts",
			"DELETE FROM part WHERE session_id = ? AND message_id LIKE ?",
			"probe", "%assistant%")
		oc.MustExec(t, "delete assistant message",
			"DELETE FROM message WHERE session_id = ? AND id LIKE ?",
			"probe", "%assistant%")
	}
	for _, tc := range []struct {
		name string
		// seed builds session "probe"; nil seeds one text session whose
		// session row sits far above every child timestamp, so no later
		// child mutation can move the composite MAX.
		seed   func(t *testing.T, oc *syncenv.OpenCodeTestDB)
		mutate func(t *testing.T, oc *syncenv.OpenCodeTestDB)
		// viaReconcile routes the mutation through a reconciliation pass
		// first: sources rebuilt by FindSource carry no child digest, so
		// the empty fingerprint hash must read as no constraint, not as
		// fresh.
		viaReconcile bool
		// wantAbsent asserts removed content is gone; rows without it
		// assert the session re-parses (Synced == 1).
		wantAbsent    string
		fingerprint   bool
		projectRename bool
	}{
		{
			name: "project rename changes only the digest", fingerprint: true, projectRename: true,
			seed: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()
				oc.AddProject(t, "proj", "/workspace/original-app")
				seedOpenCodeSQLiteTextSession(t, oc, "proj", "probe", 1779012000000, 1779012030000, "stable prompt", "stable answer")
			},
			mutate: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()
				oc.UpdateProjectWorktree(t, "proj", "/workspace/renamed-app", 1779015630000)
			},
		},
		{
			name: "child replacement above the watermark", fingerprint: true,
			seed: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()
				oc.AddProject(t, "proj", "/workspace/app")
				seedOpenCodeSQLiteTextSession(t, oc, "proj", "probe", 1779012000000, 1779012030000, "original prompt", "original answer")
			},
			mutate: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()
				oc.ReplaceTextContent(t, "probe", "changed prompt", "changed answer", 1779012600000)
			},
		},
		{
			// Deleting a child cannot lower the composite MAX, so without a
			// deletion-sensitive digest component the removed content would
			// stay archived indefinitely.
			name:       "deleted child under an unchanged composite max",
			mutate:     deleteAssistant,
			wantAbsent: "drop answer",
		},
		{
			name:         "deleted child via reconciliation",
			mutate:       deleteAssistant,
			viaReconcile: true,
			wantAbsent:   "drop answer",
		},
		{
			// The swapped middle row keeps every aggregate a digest could
			// reduce to — counts, timestamp sums, and min/max ids — so only
			// a complete child identity can tell the two states apart.
			name: "middle-row replacement preserving counts, sums and extrema",
			seed: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()

				oc.AddProject(t, "proj", "/home/user/code/app")
				oc.AddSession(t, "probe", "proj", 1779012000000, 1779099999000)
				oc.AddMessage(t, "probe-msg-a", "probe", "user", 1779012000000)
				oc.AddTextPart(t, "probe-part-a", "probe", "probe-msg-a",
					"alpha", 1779012000000)
				oc.AddTextPart(t, "probe-part-m", "probe", "probe-msg-a",
					"middle", 1779012000001)
				oc.AddTextPart(t, "probe-part-z", "probe", "probe-msg-a",
					"zulu", 1779012000002)
			},
			mutate: func(t *testing.T, oc *syncenv.OpenCodeTestDB) {
				t.Helper()

				oc.MustExec(t, "delete middle part",
					"DELETE FROM part WHERE id = ?", "probe-part-m")
				oc.AddTextPart(t, "probe-part-n", "probe", "probe-msg-a",
					"replaced", 1779012000001)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentOpenCode)
			oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
			if tc.seed != nil {
				tc.seed(t, oc)
			} else {
				oc.AddProject(t, "proj", "/home/user/code/app")
				seedOpenCodeSQLiteTextSession(
					t, oc, "proj", "probe",
					1779012000000, 1779099999000,
					"keep prompt", "drop answer",
				)
			}
			initial := env.Engine.SyncAll(t.Context(), nil)
			require.False(t, initial.Aborted, "initial sync aborted: %+v", initial)
			require.Equal(t, 1, initial.Synced)
			if tc.wantAbsent != "" {
				// The absence assertion below is only meaningful if the
				// content was archived before the mutation removed it.
				archived := false
				for _, m := range syncenv.FetchMessages(t, env.DB, "opencode:probe") {
					archived = archived ||
						strings.Contains(m.Content, tc.wantAbsent)
				}
				require.True(t, archived,
					"the baseline must archive the soon-deleted content")
			}

			if tc.fingerprint {
				require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET local_modified_at = ? WHERE id = ?", "2000-01-01T00:00:00.000Z", "opencode:probe")
					return err
				}))
			}
			before := openCodeStoredSession(t, env.DB, "opencode:probe")
			if tc.projectRename {
				assert.Equal(t, "/workspace/original-app", before.Cwd)
				assert.Equal(t, "original_app", before.Project)
			}
			tc.mutate(t, oc)

			require.NoError(t, env.DB.DeleteSyncStateByPrefix(t.Context(), "sqlite-container:"))
			if tc.viaReconcile {
				require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), []string{env.OpencodeDir}, false))
			} else {
				unverified := newOpenCodeFamilySQLiteTestEngine(t, parser.AgentOpenCode, env.OpencodeDir, env.DB)
				t.Cleanup(unverified.Close)
				stats := unverified.SyncAll(t.Context(), nil)
				require.False(t, stats.Aborted, "full pass aborted: %+v", stats)
				assert.Equal(t, 1, stats.Synced, "a hidden child change must re-parse the session")
			}
			if tc.fingerprint {
				after := openCodeStoredSession(t, env.DB, "opencode:probe")
				require.NotNil(t, before.FileMtime)
				require.NotNil(t, before.FileHash)
				require.NotNil(t, before.LocalModifiedAt)
				require.NotNil(t, after.FileMtime)
				require.NotNil(t, after.FileHash)
				require.NotNil(t, after.LocalModifiedAt)
				assert.NotEqual(t, *before.FileHash, *after.FileHash)
				assert.Greater(t, *after.LocalModifiedAt, *before.LocalModifiedAt)
				if tc.projectRename {
					assert.Equal(t, *before.FileMtime, *after.FileMtime)
					assert.Equal(t, "/workspace/renamed-app", after.Cwd)
					assert.Equal(t, "renamed_app", after.Project)
					assertMessageContent(t, env.DB, "opencode:probe", "stable prompt", "stable answer")
				} else {
					assert.Greater(t, *after.FileMtime, *before.FileMtime)
					assertMessageContent(t, env.DB, "opencode:probe", "changed prompt", "changed answer")
				}
			}
			if tc.wantAbsent != "" {
				// Deletion must be visible immediately after the selected pass.
				for _, m := range syncenv.FetchMessages(t, env.DB, "opencode:probe") {
					assert.NotContains(t, m.Content, tc.wantAbsent,
						"deleted child content must not remain archived")
				}
			}
		})
	}
}

func seedOpenCodeSQLiteTextSessions(t *testing.T, oc *syncenv.OpenCodeTestDB, n int, updated int64) {
	t.Helper()
	oc.InTransaction(t, func(oc *syncenv.OpenCodeTestDB) {
		oc.AddProject(t, "proj", "/home/user/code/app")
		for i := range n {
			seedOpenCodeSQLiteTextSession(t, oc, "proj", fmt.Sprintf("ses%05d", i), 1779012000000, updated, "prompt", "answer")
		}
	})
}
