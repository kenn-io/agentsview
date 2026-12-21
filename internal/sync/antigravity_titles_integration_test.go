package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func newNativeTitleEngine(t *testing.T, archive *db.DB, agent parser.AgentType, roots ...string) *sync.Engine {
	t.Helper()
	engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: roots}, Machine: "host-a",
	})
	t.Cleanup(engine.Close)
	return engine
}

func nativeStoredTitle(t *testing.T, archive *db.DB, id string) *string {
	t.Helper()
	session, err := archive.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	return session.SessionName
}

func TestAntigravityTitlesFollowStore(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"brain", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
			if mode == "database" {
				dbPath := filepath.Join(root, "conversations", dbtest.AntigravityTitleID+".db")
				require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
				copyAntigravityCLITestSchemaTemplate(t, dbPath)
				transcript = dbPath
			}
			store := dbtest.SetAntigravityTitle(t, root, "First")
			archive := dbtest.OpenTestDB(t)
			engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)

			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))
			require.Equal(t, new("First"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID), "a new session takes its saved title")
			before, err := archive.GetSessionFull(t.Context(), "antigravity:"+dbtest.AntigravityTitleID)
			require.NoError(t, err)
			assert.Equal(t, new(transcript), before.FilePath)

			dbtest.SetAntigravityTitle(t, root, "Second")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			after, err := archive.GetSessionFull(t.Context(), "antigravity:"+dbtest.AntigravityTitleID)
			require.NoError(t, err)
			assert.Equal(t, new("Second"), after.SessionName, "a store-only rename updates the title")
			assert.Equal(t, 1, engine.LastSyncStats().TitlesUpdated)
			assert.Equal(t, before.FileHash, after.FileHash, "a rename leaves the transcript fingerprint alone")

			dbtest.SetAntigravityTitle(t, root, "  ")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			assert.Nil(t, nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID), "a blank saved title clears the name")
			for _, tc := range []struct {
				title   string
				want    *string
				updates int
			}{
				{title: "ab", want: new("ab"), updates: 1},
				{title: "a\x00b", want: new("ab"), updates: 0},
				{title: "\x00", want: nil, updates: 1},
				{title: "\x00\x00", want: nil, updates: 0},
			} {
				dbtest.SetAntigravityTitle(t, root, tc.title)
				plan, err := engine.PlanChangedPathsContext(t.Context(), []string{store})
				require.NoError(t, err)
				result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.updates, result.Stats.TitlesUpdated)
				assert.Equal(t, tc.want, nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
			}
			dbtest.SetAntigravityTitle(t, root, "Direct refresh")
			require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "antigravity:"+dbtest.AntigravityTitleID))
			assert.Equal(t, new("Direct refresh"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
		})
	}
}

func TestAntigravityTitlesReachSessionsWithoutTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
	store := dbtest.SetAntigravityTitle(t, root, "First")
	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))

	require.NoError(t, os.RemoveAll(filepath.Join(root, "brain")))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))
	dbtest.SetAntigravityTitle(t, root, "Renamed")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
	assert.Equal(t, new("Renamed"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
}

func TestAntigravityUnreadableTitleStoreKeepsTitle(t *testing.T) {
	t.Parallel()
	for name, schema := range map[string]string{
		"corrupt":       "",
		"missing_table": "CREATE TABLE other (title TEXT)",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
			store := dbtest.SetAntigravityTitle(t, root, "First")
			archive := dbtest.OpenTestDB(t)
			engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))

			data := []byte("not a database")
			if schema != "" {
				incompatible := filepath.Join(t.TempDir(), parser.AntigravitySummariesDBName)
				conn, err := sql.Open("sqlite3", incompatible)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), schema)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				data, err = os.ReadFile(incompatible)
				require.NoError(t, err)
			}
			require.NoError(t, os.WriteFile(store, data, 0o644))
			dbtest.WriteAntigravityTitleTranscript(t, root, "hello again")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript, store}))
			stats := engine.SyncAll(t.Context(), nil)
			if name == "missing_table" {
				assert.Zero(t, stats.Failed)
			} else {
				assert.Equal(t, 1, stats.Failed)
			}
			assert.Equal(t, new("First"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID), "an unreadable store keeps the stored title")
		})
	}
}

func TestAntigravityFullSyncBackfillsTitles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
	archive := dbtest.OpenTestDB(t)
	require.NoError(t, newNativeTitleEngine(t, archive, parser.AgentAntigravity, root).SyncPathsContext(t.Context(), []string{transcript}))
	require.Nil(t, nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))

	dbtest.SetAntigravityTitle(t, root, "Saved while closed")
	newNativeTitleEngine(t, archive, parser.AgentAntigravity, root).SyncAll(t.Context(), nil)
	assert.Equal(t, new("Saved while closed"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID), "existing sessions pick up titles without a transcript change")
}

func TestAntigravityTitleStoreRenamesOnlyItsOwnSessions(t *testing.T) {
	t.Parallel()
	owner, other := t.TempDir(), t.TempDir()
	transcript := dbtest.WriteAntigravityTitleTranscript(t, owner, "hello")
	dbtest.SetAntigravityTitle(t, owner, "Owner title")
	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, owner, other)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))

	store := dbtest.SetAntigravityTitle(t, other, "Other root title")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
	assert.Equal(t, new("Owner title"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
}

func TestAntigravityRebuildKeepsRenamesOfSessionsWithoutTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
	dbtest.SetAntigravityTitle(t, root, "First")
	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))

	require.NoError(t, os.RemoveAll(filepath.Join(root, "brain")))
	// A rebuild with no live sources refuses to swap.
	dbtest.WriteTestFile(t, filepath.Join(root, "brain", "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee", ".system_generated", "logs", "transcript.jsonl"),
		[]byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"live"}`+"\n"))
	dbtest.SetAntigravityTitle(t, root, "Later")
	engine.ResyncAll(t.Context(), nil)
	assert.Equal(t, new("Later"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID), "orphan copies must not restore an older title")
}

func TestAntigravityTitleRenamesRespectCwdFilter(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"applied", "rebuild"} {
		for _, tc := range []struct {
			name string
			want string
		}{
			{name: "excluded", want: "First"},
			{name: "allowed", want: "Later"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				root, claudeRoot, workspace := t.TempDir(), t.TempDir(), t.TempDir()
				transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
				store := dbtest.SetAntigravityTitle(t, root, "First")
				archive := dbtest.OpenTestDB(t)
				require.NoError(t, newNativeTitleEngine(t, archive, parser.AgentAntigravity, root).SyncPathsContext(t.Context(), []string{transcript}))
				require.NoError(t, archive.UpdateSessionCwd(t.Context(), "antigravity:"+dbtest.AntigravityTitleID, filepath.Join(workspace, tc.name)))
				allowed := filepath.Join(workspace, "allowed")
				engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentAntigravity: {root}, parser.AgentClaude: {claudeRoot},
					},
					Machine: "host-a", IncludeCwdPrefixes: []string{allowed},
				})
				if mode == "rebuild" {
					require.NoError(t, os.RemoveAll(filepath.Join(root, "brain")))
					dbtest.WriteTestFile(t, filepath.Join(claudeRoot, "project", "live.jsonl"), []byte(fmt.Sprintf(
						`{"type":"user","timestamp":"2026-01-01T10:00:00Z","sessionId":"live","cwd":%q,"message":{"role":"user","content":"hello"}}`+"\n", allowed)))
				}
				dbtest.SetAntigravityTitle(t, root, "Later")
				if mode == "rebuild" {
					stats := engine.ResyncAll(t.Context(), nil)
					require.False(t, stats.Aborted)
					require.Equal(t, 1, stats.Synced)
				} else {
					require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
				}
				assert.Equal(t, new(tc.want), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
			})
		}
	}
}

func TestAntigravityTrashedSessionRestoresWithCurrentTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
	store := dbtest.SetAntigravityTitle(t, root, "First")
	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))
	id := "antigravity:" + dbtest.AntigravityTitleID

	require.NoError(t, archive.SoftDeleteSession(t.Context(), id))
	dbtest.SetAntigravityTitle(t, root, "Renamed in trash")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
	_, err := archive.RestoreSession(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, new("Renamed in trash"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
}

func writeAntigravityCLITitleConversation(t *testing.T, root, prompt string) string {
	t.Helper()
	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, dbtest.AntigravityTitleID+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, prompt)
	dbtest.WriteAntigravityTitleTranscript(t, root, prompt)
	return dbPath
}

func TestAntigravityCLITitlesFollowStore(t *testing.T) {
	t.Parallel()
	for _, layout := range []string{"standalone", "container"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			configuredRoot := base
			sessionRoot := base
			if layout == "container" {
				configuredRoot = filepath.Join(base, ".t3", "userdata", "providers", "antigravity")
				sessionRoot = filepath.Join(configuredRoot, "instance-a", "antigravity-acp")
			}
			dbPath := writeAntigravityCLITitleConversation(t, sessionRoot, "hello")
			store := dbtest.SetAntigravityTitle(t, sessionRoot, "First")

			archive := dbtest.OpenTestDB(t)
			engine := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, configuredRoot)
			const sessionID = "antigravity-cli:" + dbtest.AntigravityTitleID

			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
			require.Equal(t, new("First"), nativeStoredTitle(t, archive, sessionID), "a new session takes its saved title")
			before, err := archive.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Equal(t, new(dbPath), before.FilePath)

			dbtest.SetAntigravityTitle(t, sessionRoot, "Second")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			after, err := archive.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Equal(t, new("Second"), after.SessionName, "a store-only rename updates the title")
			assert.Equal(t, 1, engine.LastSyncStats().TitlesUpdated)
			assert.Equal(t, before.FileHash, after.FileHash, "a rename leaves the transcript fingerprint alone")

			dbtest.SetAntigravityTitle(t, sessionRoot, "  ")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			assert.Nil(t, nativeStoredTitle(t, archive, sessionID), "a blank saved title clears the name")

			dbtest.SetAntigravityTitle(t, sessionRoot, "Saved title")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			require.Equal(t, new("Saved title"), nativeStoredTitle(t, archive, sessionID))

			// An unreadable store keeps the archived title even if the session reparses.
			savedStore, err := os.ReadFile(store)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(store, []byte("not a database"), 0o600))
			dbtest.WriteAntigravityTitleTranscript(t, sessionRoot, "hello updated")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath, store}))
			stats := engine.SyncAll(t.Context(), nil)
			assert.Equal(t, 1, stats.Failed)
			assert.Equal(t, new("Saved title"), nativeStoredTitle(t, archive, sessionID), "an unreadable store keeps the stored title")

			// Restoring the store lets subsequent renames apply again.
			require.NoError(t, os.WriteFile(store, savedStore, 0o600))
			dbtest.SetAntigravityTitle(t, sessionRoot, "Recovered title")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store}))
			assert.Equal(t, new("Recovered title"), nativeStoredTitle(t, archive, sessionID))
		})
	}
}

func TestAntigravityCLIFullSyncBackfillsTitlesInContainer(t *testing.T) {
	t.Parallel()
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	rootA := filepath.Join(container, "instance-a", "antigravity-acp")
	rootB := filepath.Join(container, "instance-b", "antigravity-acp")
	dbPathA := writeAntigravityCLITitleConversation(t, rootA, "hello")
	archive := dbtest.OpenTestDB(t)
	const sessionID = "antigravity-cli:" + dbtest.AntigravityTitleID

	require.NoError(t, newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, container).SyncPathsContext(t.Context(), []string{dbPathA}))
	require.Nil(t, nativeStoredTitle(t, archive, sessionID))

	dbtest.SetAntigravityTitle(t, rootA, "Saved while closed")
	// A sibling instance with the same conversation ID must not overwrite rootA's session.
	require.NoError(t, os.MkdirAll(rootB, 0o755))
	dbtest.SetAntigravityTitle(t, rootB, "Wrong instance title")
	newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, container).SyncAll(t.Context(), nil)
	assert.Equal(t, new("Saved while closed"), nativeStoredTitle(t, archive, sessionID))
}

func writeAntigravityCLIConversationByID(t *testing.T, root, id, prompt string) string {
	t.Helper()
	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, id+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, prompt)
	line := fmt.Sprintf(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-03T12:00:00Z","content":%q}`+"\n", prompt)
	testjsonl.WriteAntigravityBrainTranscript(t, root, id, line)
	return dbPath
}

func TestAntigravityCLIAnnotationTitleFallback(t *testing.T) {
	t.Parallel()
	const (
		idSummary = "11111111-1111-1111-1111-111111111111"
		idAnn     = "22222222-2222-2222-2222-222222222222"
		idLate    = "33333333-3333-3333-3333-333333333333"
	)

	for _, layout := range []string{"standalone", "container"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			configuredRoot := base
			root := base
			if layout == "container" {
				configuredRoot = filepath.Join(base, "providers", "antigravity")
				root = filepath.Join(configuredRoot, "instance-a", "antigravity-acp")
			}

			dbSummary := writeAntigravityCLIConversationByID(t, root, idSummary, "hello summary")
			dbAnn := writeAntigravityCLIConversationByID(t, root, idAnn, "hello annotation")
			dbLate := writeAntigravityCLIConversationByID(t, root, idLate, "hello late")

			dbtest.SetAntigravityTitleFor(t, root, idSummary, "Summary Title")
			dbtest.SetAntigravityTitleFor(t, root, idAnn, "")
			dbtest.SetAntigravityTitleFor(t, root, idLate, "")

			annDir := filepath.Join(root, "annotations")
			require.NoError(t, os.MkdirAll(annDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(annDir, idSummary+".pbtxt"), []byte(`title:"Annotation Ignored"`), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnn+".pbtxt"), []byte(`title:"Annotation Title"`), 0o600))

			archive := dbtest.OpenTestDB(t)
			engine := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, configuredRoot)

			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbSummary, dbAnn, dbLate}))
			assert.Equal(t, new("Summary Title"), nativeStoredTitle(t, archive, "antigravity-cli:"+idSummary))
			assert.Equal(t, new("Annotation Title"), nativeStoredTitle(t, archive, "antigravity-cli:"+idAnn))
			assert.Nil(t, nativeStoredTitle(t, archive, "antigravity-cli:"+idLate))

			beforeLate, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+idLate)
			require.NoError(t, err)

			// A late-arriving annotation file updates only the title without reparsing
			// the transcript or triggering a provider fallback scan.
			lateAnnPath := filepath.Join(annDir, idLate+".pbtxt")
			require.NoError(t, os.WriteFile(lateAnnPath, []byte(`title:"Late Annotation Title"`), 0o600))
			plan, err := engine.PlanChangedPathsContext(t.Context(), []string{lateAnnPath})
			require.NoError(t, err)
			assert.Empty(t, plan.Files)
			assert.Empty(t, plan.FallbackProviders)
			result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, result.Stats.TitlesUpdated)
			afterLate, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+idLate)
			require.NoError(t, err)
			assert.Equal(t, new("Late Annotation Title"), afterLate.SessionName)
			assert.Equal(t, beforeLate.FileHash, afterLate.FileHash)

			// Removing the annotation while the summary row is still blank clears the title on SyncAll.
			require.NoError(t, os.Remove(lateAnnPath))
			engine.SyncAll(t.Context(), nil)
			assert.Nil(t, nativeStoredTitle(t, archive, "antigravity-cli:"+idLate))
		})
	}
}

func TestAntigravityIDEBrainOnlyAnnotationEventIsTitleOnly(t *testing.T) {
	t.Parallel()
	for _, nested := range []bool{false, true} {
		configured := t.TempDir()
		root := configured
		if nested {
			root = filepath.Join(configured, "home")
		}

		transcript := dbtest.WriteAntigravityTitleTranscript(t, root, "hello")
		dbtest.SetAntigravityTitle(t, root, "")
		annDir := filepath.Join(root, "annotations")
		require.NoError(t, os.MkdirAll(annDir, 0o755))
		annPath := filepath.Join(annDir, dbtest.AntigravityTitleID+".pbtxt")
		require.NoError(t, os.WriteFile(annPath, []byte(`title:"First"`), 0o600))

		archive := dbtest.OpenTestDB(t)
		engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, configured)
		require.NoError(t, engine.SyncPathsContext(t.Context(), []string{transcript}))
		require.Equal(t, new("First"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))

		// No conversations/<id>.db exists, so the annotation feeds only the title.
		require.NoError(t, os.WriteFile(annPath, []byte(`title:"Second"`), 0o600))
		plan, err := engine.PlanChangedPathsContext(t.Context(), []string{annPath})
		require.NoError(t, err)
		assert.Empty(t, plan.Files)
		assert.Empty(t, plan.FallbackProviders, "a brain-only annotation change must not scan the provider")
		result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, result.Stats.TitlesUpdated)
		assert.Equal(t, new("Second"), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
	}
}

func TestAntigravityCLIAnnotationEventReadsOnlyNamedFile(t *testing.T) {
	t.Parallel()
	const (
		idA = "11111111-1111-1111-1111-111111111111"
		idB = "22222222-2222-2222-2222-222222222222"
	)
	root := t.TempDir()
	dbA := writeAntigravityCLIConversationByID(t, root, idA, "hello a")
	dbB := writeAntigravityCLIConversationByID(t, root, idB, "hello b")
	dbtest.SetAntigravityTitleFor(t, root, idA, "")
	dbtest.SetAntigravityTitleFor(t, root, idB, "")
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.MkdirAll(annDir, 0o755))
	annA := filepath.Join(annDir, idA+".pbtxt")
	annB := filepath.Join(annDir, idB+".pbtxt")
	require.NoError(t, os.WriteFile(annA, []byte(`title:"A1"`), 0o600))
	require.NoError(t, os.WriteFile(annB, []byte(`title:"B1"`), 0o600))

	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, root)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbA, dbB}))
	require.Equal(t, new("A1"), nativeStoredTitle(t, archive, "antigravity-cli:"+idA))
	require.Equal(t, new("B1"), nativeStoredTitle(t, archive, "antigravity-cli:"+idB))

	// Rewriting existing files in place leaves the directory mtime unchanged,
	// so only the event for A says anything changed.
	require.NoError(t, os.WriteFile(annA, []byte(`title:"A2"`), 0o600))
	require.NoError(t, os.WriteFile(annB, []byte(`title:"B2"`), 0o600))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{annA}))
	assert.Equal(t, new("A2"), nativeStoredTitle(t, archive, "antigravity-cli:"+idA))
	assert.Equal(t, new("B1"), nativeStoredTitle(t, archive, "antigravity-cli:"+idB),
		"an annotation event reads only the annotation it names")

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{annB}))
	assert.Equal(t, new("B2"), nativeStoredTitle(t, archive, "antigravity-cli:"+idB))
}

func TestAntigravityCLIUnreadableAnnotationsKeepStoredTitle(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-1111-1111-111111111111"
	for _, mode := range []string{"not a directory", "unlistable"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "unlistable" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("chmod permission test requires non-root unix")
			}
			root := t.TempDir()
			conversation := writeAntigravityCLIConversationByID(t, root, id, "hello")
			dbtest.SetAntigravityTitleFor(t, root, id, "Saved title")
			archive := dbtest.OpenTestDB(t)
			engine := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, root)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{conversation}))
			require.Equal(t, new("Saved title"), nativeStoredTitle(t, archive, "antigravity-cli:"+id))

			dbtest.SetAntigravityTitleFor(t, root, id, "")
			annDir := filepath.Join(root, "annotations")
			if mode == "not a directory" {
				require.NoError(t, os.WriteFile(annDir, []byte("not a directory"), 0o600))
			} else {
				require.NoError(t, os.Mkdir(annDir, 0o755))
				require.NoError(t, os.Chmod(annDir, 0o111))
				t.Cleanup(func() { _ = os.Chmod(annDir, 0o755) })
			}
			// A transcript change reparses the session, which reads its title. The
			// watcher path must not fail the batch, which would block pushes.
			writeAntigravityCLIConversationByID(t, root, id, "hello again")
			_, err := engine.SyncWatchBatchThenRun(t.Context(), sync.WatchBatch{Paths: []string{conversation}}, nil, nil)
			require.NoError(t, err, "an unreadable annotation must not fail the watch batch")
			assert.Equal(t, new("Saved title"), nativeStoredTitle(t, archive, "antigravity-cli:"+id),
				"a reparse must not clear the name while annotations cannot be read")
			engine.SyncAll(t.Context(), nil)
			assert.Equal(t, new("Saved title"), nativeStoredTitle(t, archive, "antigravity-cli:"+id),
				"title reconciliation must not clear the name while annotations cannot be read")
		})
	}
}

func TestAntigravityInjectedTitleStatesBackfillExistingAnnotations(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-1111-1111-111111111111"
	root := t.TempDir()
	conversation := writeAntigravityCLIConversationByID(t, root, id, "hello")
	store := dbtest.SetAntigravityTitleFor(t, root, id, "")
	archive := dbtest.OpenTestDB(t)
	first := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, root)
	require.NoError(t, first.SyncPathsContext(t.Context(), []string{conversation}))
	require.Nil(t, nativeStoredTitle(t, archive, "antigravity-cli:"+id))
	states := first.SnapshotAntigravityTitleStates()
	require.Contains(t, states, store)

	// The annotation arrives after the states were saved, as when a mirror
	// extracted it before this build recorded annotations state.
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.MkdirAll(annDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(annDir, id+".pbtxt"), []byte(`title:"Backfilled"`), 0o600))

	second := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, root)
	second.InjectAntigravityTitleStates(states)
	require.NoError(t, second.SyncPathsContext(t.Context(), []string{store + "-shm"}))
	assert.Equal(t, new("Backfilled"), nativeStoredTitle(t, archive, "antigravity-cli:"+id))
}

func TestAntigravityCLILostEventRecoveryRereadsAnnotations(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-1111-1111-111111111111"
	root := t.TempDir()
	conversation := writeAntigravityCLIConversationByID(t, root, id, "hello")
	dbtest.SetAntigravityTitleFor(t, root, id, "")
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.MkdirAll(annDir, 0o755))
	annPath := filepath.Join(annDir, id+".pbtxt")
	require.NoError(t, os.WriteFile(annPath, []byte(`title:"Before"`), 0o600))

	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravityCLI, root)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{conversation}))
	require.Equal(t, new("Before"), nativeStoredTitle(t, archive, "antigravity-cli:"+id))

	// The transcript goes away, so only title reconciliation can rename the
	// archived session.
	require.NoError(t, os.Remove(conversation))
	require.NoError(t, os.RemoveAll(filepath.Join(root, "brain")))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{conversation}))
	require.Equal(t, new("Before"), nativeStoredTitle(t, archive, "antigravity-cli:"+id))

	// An in-place rewrite leaves every directory and store marker unchanged,
	// and its event is lost, so only the recovery pass can notice it.
	require.NoError(t, os.WriteFile(annPath, []byte(`title:"After"`), 0o600))
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(t.Context(), []string{root}, false))
	assert.Equal(t, new("After"), nativeStoredTitle(t, archive, "antigravity-cli:"+id))
}

func TestAntigravityNestedHomeIgnoresCLIFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	for _, dir := range []string{"implicit", "conversations"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0o755))
	}
	engine := newNativeTitleEngine(t, dbtest.OpenTestDB(t), parser.AgentAntigravity, root)
	for _, dir := range []string{"implicit", "conversations"} {
		path := filepath.Join(home, dir, dbtest.AntigravityTitleID+".pb")
		require.NoError(t, os.WriteFile(path, []byte("ignored"), 0o600))
		plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
		require.NoError(t, err)
		assert.Empty(t, plan.Files)
		assert.Empty(t, plan.FallbackProviders)
	}
}
