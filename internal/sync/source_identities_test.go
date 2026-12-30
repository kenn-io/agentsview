package sync

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// originCwd names a checkout that exists only on the machine that recorded
// the session, so the receiving instance cannot discover its repository.
const originCwd = "/nonexistent-origin/code/widget-feature"

func writeOriginClaudeSession(t *testing.T, root, name string, turns int) string {
	t.Helper()
	dir := filepath.Join(root, "-nonexistent-origin-code-widget-feature")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	builder := testjsonl.NewSessionBuilder()
	for range turns {
		builder.AddClaudeUser("2026-07-01T10:00:00Z", "hello", originCwd)
		builder.AddClaudeAssistant("2026-07-01T10:00:01Z", "hi")
	}
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(builder.String()), 0o600))
	return path
}

func writeIdentityFile(t *testing.T, path, remote string, sessionIDs ...string) {
	t.Helper()
	file := projectdb.ProjectIdentityFile{Version: projectdb.ProjectIdentityFileVersion, Revision: 1}
	for _, id := range sessionIDs {
		file.Sessions = append(file.Sessions, db.RemoteOriginSessionIdentity{
			SessionID:            id,
			Project:              "widget",
			RootPath:             originCwd,
			GitRemote:            remote,
			GitRemoteName:        "origin",
			RepositoryPath:       "/nonexistent-origin/code/widget",
			WorktreeName:         "widget-feature",
			WorktreeRootPath:     originCwd,
			WorktreeRelationship: export.WorktreeLinked,
			CheckoutState:        export.CheckoutBranch,
			GitBranch:            "feature",
			RemoteResolution:     export.ProjectResolutionResolved,
			RemoteCandidateCount: 1,
			ObservedAt:           "2026-07-01T10:00:00Z",
		})
	}
	data, err := json.Marshal(file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func sessionIdentity(t *testing.T, database *archivedb.DB, id string) export.ProjectIdentityObservation {
	t.Helper()
	snapshots, err := database.ListSessionProjectIdentitySnapshotsByID(t.Context(), []string{id})
	require.NoError(t, err)
	require.Contains(t, snapshots, id)
	return snapshots[id]
}

func TestSourceIdentitiesResolveCopiedSessionsFromTheirMachine(t *testing.T) {
	t.Parallel()
	copiedRoot := t.TempDir()
	localRoot := t.TempDir()
	identities := filepath.Join(t.TempDir(), "laptop-identities.json")
	writeOriginClaudeSession(t, copiedRoot, "copied-session.jsonl", 1)
	writeOriginClaudeSession(t, localRoot, "local-session.jsonl", 1)
	// The file also names the local session; it describes laptopbox only, so
	// a session indexed under another machine must not take it.
	writeIdentityFile(t, identities, "https://example.com/acme/widget.git",
		"copied-session", "local-session")
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {copiedRoot, localRoot},
		},
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentClaude: {copiedRoot: "laptopbox", localRoot: "hubbox"},
		},
		SourceIdentities: map[string]string{"laptopbox": identities},
		Machine:          "hubbox",
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)

	copied := sessionIdentity(t, database, "copied-session")
	assert.Equal(t, export.ProjectResolutionResolved, copied.RemoteResolution)
	assert.Equal(t, "https://example.com/acme/widget.git", copied.GitRemote)
	assert.Equal(t, "laptopbox", copied.Machine)
	assert.Equal(t, "/nonexistent-origin/code/widget", copied.RepositoryPath)
	sess, err := database.GetSessionFull(t.Context(), "copied-session")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "widget", sess.Project)

	local := sessionIdentity(t, database, "local-session")
	assert.Empty(t, local.GitRemote)
	assert.NotEqual(t, export.ProjectResolutionResolved, local.RemoteResolution)
}

func newSourceIdentityEngine(t *testing.T, database *archivedb.DB, root, identities string) *Engine {
	t.Helper()
	return NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentClaude: {root: "laptopbox"},
		},
		SourceIdentities: map[string]string{"laptopbox": identities},
		Machine:          "hubbox",
	})
}

// Every way a pass can reach an already indexed session applies an
// identities file that arrived after that session.
func TestSourceIdentitiesArrivingAfterTheirSessionsApplyOnEveryPass(t *testing.T) {
	t.Parallel()
	passes := map[string]func(t *testing.T, engine *Engine, root string){
		"scheduled reconcile": func(t *testing.T, engine *Engine, root string) {
			t.Helper()
			require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{root}))
		},
		"single session refresh": func(t *testing.T, engine *Engine, _ string) {
			t.Helper()
			require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "copied-session"))
		},
		"full resync": func(t *testing.T, engine *Engine, _ string) {
			t.Helper()
			require.False(t, engine.ResyncAll(t.Context(), nil).Aborted)
		},
		"scheduled identities refresh": func(t *testing.T, engine *Engine, _ string) {
			t.Helper()
			engine.RefreshSourceIdentities(t.Context())
		},
		// A rebuild applies a new file to its replacement database first. When
		// that rebuild is discarded, the archive must still take the file.
		"pass after an aborted rebuild": func(t *testing.T, engine *Engine, _ string) {
			t.Helper()
			archive := engine.writer.DB
			engine.writer.DB = openTestDB(t)
			engine.RefreshSourceIdentities(t.Context())
			engine.writer.DB = archive
			engine.RefreshSourceIdentities(t.Context())
		},
	}
	for name, pass := range passes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			identities := filepath.Join(t.TempDir(), "laptop-identities.json")
			writeOriginClaudeSession(t, root, "copied-session.jsonl", 1)
			database := openTestDB(t)
			engine := newSourceIdentityEngine(t, database, root, identities)
			require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
			require.Empty(t, sessionIdentity(t, database, "copied-session").GitRemote)

			writeIdentityFile(t, identities, "https://example.com/acme/widget.git", "copied-session")
			pass(t, engine, root)

			identity := sessionIdentity(t, database, "copied-session")
			assert.Equal(t, "https://example.com/acme/widget.git", identity.GitRemote)
			assert.Equal(t, export.ProjectResolutionResolved, identity.RemoteResolution)
		})
	}
}

// After a restart without the identities file, re-parsing a copied session
// keeps the repository label that the file supplied earlier.
func TestSourceIdentitiesSurviveForcedReparseWithoutTheFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	identities := filepath.Join(t.TempDir(), "laptop-identities.json")
	writeOriginClaudeSession(t, root, "copied-session.jsonl", 1)
	writeIdentityFile(t, identities, "https://example.com/acme/widget.git", "copied-session")
	database := openTestDB(t)
	require.False(t, newSourceIdentityEngine(t, database, root, identities).SyncAll(t.Context(), nil).Aborted)
	require.NoError(t, os.Remove(identities))

	restarted := newSourceIdentityEngine(t, database, root, identities)
	require.False(t, restarted.SyncAllForceParse(t.Context(), nil).Aborted)

	sess, err := database.GetSessionFull(t.Context(), "copied-session")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "widget", sess.Project)
	assert.Equal(t, "https://example.com/acme/widget.git",
		sessionIdentity(t, database, "copied-session").GitRemote)
}

func TestSourceIdentitiesApplyToIndexedSessionsAndSurviveReparse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	identities := filepath.Join(t.TempDir(), "laptop-identities.json")
	path := writeOriginClaudeSession(t, root, "copied-session.jsonl", 1)
	database := openTestDB(t)
	engine := newSourceIdentityEngine(t, database, root, identities)

	// The session arrives before its machine's identities file.
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	assert.Empty(t, sessionIdentity(t, database, "copied-session").GitRemote)

	// A later pass applies the new file without the transcript changing.
	writeIdentityFile(t, identities, "https://example.com/acme/widget.git", "copied-session")
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	applied := sessionIdentity(t, database, "copied-session")
	assert.Equal(t, export.ProjectResolutionResolved, applied.RemoteResolution)
	assert.Equal(t, "https://example.com/acme/widget.git", applied.GitRemote)

	// The transcript grows; re-parsing it keeps the origin identity.
	writeOriginClaudeSession(t, root, "copied-session.jsonl", 2)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
	sess, err := database.GetSessionFull(t.Context(), "copied-session")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 4, sess.MessageCount)
	assert.Equal(t, "widget", sess.Project)
	reparsed := sessionIdentity(t, database, "copied-session")
	assert.Equal(t, "https://example.com/acme/widget.git", reparsed.GitRemote)

	// A replaced file applies on the next pass.
	writeIdentityFile(t, identities, "https://example.com/acme/widget-renamed.git", "copied-session")
	require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
	assert.Equal(t, "https://example.com/acme/widget-renamed.git",
		sessionIdentity(t, database, "copied-session").GitRemote)
}
