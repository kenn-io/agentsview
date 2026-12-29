package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/parser"
)

const rovoSyncID = "11111111-2222-4333-8444-555555555555"

// writeRovoSession writes one prompt followed by the given replies.
func writeRovoSession(t *testing.T, root string, replies ...string) string {
	t.Helper()
	path := filepath.Join(root, rovoSyncID, "session_context.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	var history strings.Builder
	history.WriteString(`{"kind":"request","parts":[{"part_kind":"user-prompt","content":"hi","timestamp":"2026-12-01T09:00:00Z"}]}`)
	for _, reply := range replies {
		fmt.Fprintf(&history, `,{"kind":"response","timestamp":"2026-12-01T09:00:05Z","parts":[{"part_kind":"text","content":%q}]}`, reply)
	}
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil,
		`{"id":%q,"timestamp":1796115600,"prompts":["hi"],"workspace_path":"/home/dev/app","message_history":[%s]}`,
		rovoSyncID, history.String()), 0o644))
	return path
}

// newRovoRoots returns the Rovo CLI and Rovo Dev session folders and an engine
// that reads both, Rovo CLI first as in the default configuration.
func newRovoRoots(t *testing.T) (*Engine, *archivedb.DB, string, string) {
	t.Helper()
	base := t.TempDir()
	cli := filepath.Join(base, ".rovo", "sessions")
	legacy := filepath.Join(base, ".rovodev", "sessions")
	require.NoError(t, os.MkdirAll(cli, 0o755))
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentRovo: {cli, legacy}},
		Machine:   "local", DisableSignalRecomputation: true,
	})
	t.Cleanup(engine.Close)
	return engine, database, cli, legacy
}

func assertRovoArchived(t *testing.T, database *archivedb.DB, step, path string, replies ...string) {
	t.Helper()
	session, err := database.GetSessionFull(t.Context(), "rovo:"+rovoSyncID)
	require.NoError(t, err)
	require.NotNil(t, session, step)
	require.NotNil(t, session.FilePath, step)
	assert.Equal(t, path, *session.FilePath, step)
	messages, err := database.GetAllMessages(t.Context(), "rovo:"+rovoSyncID)
	require.NoError(t, err)
	got := make([]string, 0, len(messages))
	for _, message := range messages {
		got = append(got, message.Content)
	}
	assert.Equal(t, append([]string{"hi"}, replies...), got, step)
}

// Rovo CLI copies a Rovo Dev session into its own folder under the same ID
// and leaves the original behind. The archive must keep one session that
// follows the Rovo CLI copy, whichever file changes later.
func TestRovoSyncFollowsSessionCopiedFromRovoDev(t *testing.T) {
	t.Parallel()
	engine, database, cli, legacy := newRovoRoots(t)
	legacyPath := writeRovoSession(t, legacy, "first")
	engine.SyncAll(t.Context(), nil)
	assertRovoArchived(t, database, "before the copy", legacyPath, "first")

	cliPath := writeRovoSession(t, cli, "first", "second")
	engine.SyncPaths([]string{cliPath})
	assertRovoArchived(t, database, "after the copy", cliPath, "first", "second")

	writeRovoSession(t, legacy, "first", "late", "later")
	engine.SyncPaths([]string{legacyPath})
	engine.SyncAll(t.Context(), nil)
	assertRovoArchived(t, database, "after a write to the old copy", cliPath, "first", "second")
}

// A pass that covers only the Rovo Dev folder must still see that Rovo CLI
// holds the session.
func TestRovoPartialPassesKeepTheRovoCLICopy(t *testing.T) {
	t.Parallel()
	engine, database, cli, legacy := newRovoRoots(t)
	cliPath := writeRovoSession(t, cli, "first", "second")
	legacyPath := writeRovoSession(t, legacy, "first")
	engine.SyncAll(t.Context(), nil)
	assertRovoArchived(t, database, "first import", cliPath, "first", "second")

	// The old copy is longer here, so only folder order can keep it out.
	writeRovoSession(t, legacy, "first", "late", "later")
	touched := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(legacyPath, touched, touched))
	for _, roots := range [][]string{{legacy}, {cli}, {cli, legacy}} {
		require.NoError(t, engine.ReconcileWatchRoots(t.Context(), roots, true))
		assertRovoArchived(t, database, fmt.Sprint("reconcile ", roots), cliPath, "first", "second")
		for _, authoritative := range []bool{true, false} {
			require.NoError(t, engine.PollProviderRootsGrouped(t.Context(),
				[]ProviderRootsGroup{{Agent: parser.AgentRovo, Roots: roots}}, authoritative))
			assertRovoArchived(t, database, fmt.Sprint("poll ", roots, authoritative), cliPath, "first", "second")
		}
	}
	engine.SyncRootsSince(t.Context(), []string{legacy}, time.Time{}, nil)
	assertRovoArchived(t, database, "scoped sync", cliPath, "first", "second")
}

// Deleting the Rovo CLI copy exposes the older Rovo Dev one again. It must not
// replace the turns the archive already holds.
func TestRovoDeletedCopyKeepsNewerArchivedMessages(t *testing.T) {
	t.Parallel()
	engine, database, cli, legacy := newRovoRoots(t)
	cliPath := writeRovoSession(t, cli, "first", "second")
	writeRovoSession(t, legacy, "first")
	engine.SyncAll(t.Context(), nil)

	require.NoError(t, os.RemoveAll(filepath.Dir(cliPath)))
	engine.SyncAll(t.Context(), nil)
	assertRovoArchived(t, database, "sync", cliPath, "first", "second")
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{cli, legacy}, true))
	assertRovoArchived(t, database, "reconcile", cliPath, "first", "second")
	engine.ResyncAll(t.Context(), nil)
	assertRovoArchived(t, database, "rebuild", cliPath, "first", "second")
}

// One unreadable session folder must not hold back the readable ones.
func TestRovoReconcileImportsSessionsBesideUnreadableFolder(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that the test cannot read")
	}
	engine, database, cli, _ := newRovoRoots(t)
	path := writeRovoSession(t, cli, "first")
	blocked := filepath.Join(cli, "99999999-2222-4333-8444-555555555555")
	require.NoError(t, os.Mkdir(blocked, 0o755))
	require.NoError(t, os.Chmod(blocked, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(blocked, 0o755)) })

	_ = engine.ReconcileWatchRoots(t.Context(), []string{cli}, true)
	assertRovoArchived(t, database, "reconcile", path, "first")
}

// Rovo CLI's /prune shortens a session. The Rovo CLI copy still outranks a
// longer Rovo Dev one that the archive read first, also in a remote import,
// which stores rewritten paths.
func TestRovoPrunedCLICopyReplacesLongerRovoDevCopy(t *testing.T) {
	t.Parallel()
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%t", remote), func(t *testing.T) {
			t.Parallel()
			_, database, cli, legacy := newRovoRoots(t)
			cfg := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentRovo: {cli, legacy}},
				Machine:   "local", DisableSignalRecomputation: true,
			}
			if remote {
				cfg.Machine, cfg.IDPrefix = "host-a", "host-a~"
				cfg.PathRewriter = func(path string) string { return "host-a:" + path }
			}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			writeRovoSession(t, legacy, "first", "second", "third")
			engine.SyncAll(t.Context(), nil)
			writeRovoSession(t, cli, "after prune")
			engine.SyncAll(t.Context(), nil)

			messages, err := database.GetAllMessages(t.Context(), cfg.IDPrefix+"rovo:"+rovoSyncID)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "after prune", messages[1].Content)
		})
	}
}

// A Rovo CLI copy that cannot be read may still exist, so the Rovo Dev copy
// must not take its place.
func TestRovoUnreadableCLICopyKeepsArchive(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that the test cannot read")
	}
	engine, database, cli, legacy := newRovoRoots(t)
	cliPath := writeRovoSession(t, cli, "first", "second")
	engine.SyncAll(t.Context(), nil)
	require.NoError(t, os.Chmod(filepath.Dir(cliPath), 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(filepath.Dir(cliPath), 0o755)) })

	legacyPath := writeRovoSession(t, legacy, "first", "late", "later")
	engine.SyncPaths([]string{legacyPath})
	assertRovoArchived(t, database, "unreadable", cliPath, "first", "second")
}

// With the Rovo CLI folder no longer configured, folder order says nothing
// about the archived copy, so a shorter Rovo Dev copy must not replace it.
func TestRovoRemovedCLIRootKeepsLongerArchive(t *testing.T) {
	t.Parallel()
	for _, parentConfigured := range []bool{false, true} {
		t.Run(fmt.Sprintf("parentConfigured=%t", parentConfigured), func(t *testing.T) {
			t.Parallel()
			engine, database, cli, legacy := newRovoRoots(t)
			cliPath := writeRovoSession(t, cli, "first", "second")
			engine.SyncAll(t.Context(), nil)
			writeRovoSession(t, legacy, "first")

			roots := []string{legacy}
			if parentConfigured {
				roots = append(roots, filepath.Dir(cli))
			}
			reconfigured := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentRovo: roots},
				Machine:   "local", DisableSignalRecomputation: true,
			})
			t.Cleanup(reconfigured.Close)
			reconfigured.SyncAll(t.Context(), nil)
			assertRovoArchived(t, database, "CLI root removed", cliPath, "first", "second")
		})
	}
}
