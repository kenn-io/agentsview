package sessionmaterialize

import (
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/rawarchive"
	syncer "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/docbank/docbank"
)

const snapshotDevice = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func backupAndDrainFixture(t *testing.T, root string, roots []rawarchive.RootSpec, attachDirectory bool) (config.Config, *archivedb.DB, string) {
	t.Helper()
	ctx := t.Context()
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(data, 0o700))
	database, err := archivedb.Wrap(db.OpenIsolatedContext(ctx, filepath.Join(data, "sessions.db")))
	require.NoError(t, err)
	require.NoError(t, database.Close())
	dbtest.WriteTestFile(t, filepath.Join(data, "telemetry-install-id"), []byte(snapshotDevice))
	settings := rawarchive.RecoverySettings{LocalMachineName: "fixture"}
	capture := filepath.Join(root, "capture")
	_, err = rawarchive.Capture(ctx, rawarchive.CaptureOptions{DataDir: data, Destination: capture, Settings: settings, Roots: roots})
	require.NoError(t, err)
	seed := filepath.Join(root, "seed")
	_, err = rawarchive.Seed(ctx, filepath.Join(capture, "capture.json"), seed, nil)
	require.NoError(t, err)
	saved, err := archivedb.Wrap(db.OpenIsolatedContext(ctx, filepath.Join(seed, "sessions.db")))
	require.NoError(t, err)
	archive, err := rawarchive.Open(ctx, saved, seed, nil)
	require.NoError(t, err)
	repository := filepath.Join(root, "repository")
	report, err := archive.Backup(ctx, repository, settings, "fixture")
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	require.NoError(t, saved.Close())
	for _, spec := range roots {
		require.NoError(t, os.RemoveAll(spec.Path))
	}
	receiver := dbtest.OpenTestDB(t)
	_, err = receiver.EnsureInstallationIdentity(ctx, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	require.NoError(t, err)
	cfg := config.Config{
		DataDir:        filepath.Dir(receiver.Path()),
		ArchiveContent: config.ArchiveContentFull,
		ArchiveSources: []config.ArchiveSource{{Name: "fixture", Repository: repository, Snapshot: report.SnapshotID}},
	}
	if attachDirectory {
		cfg.ArchiveSources = append(cfg.ArchiveSources, config.ArchiveSource{Name: "directory", Directory: seed})
	}
	engine := syncer.NewEngine(ctx, receiver, syncer.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	manager, err := archivesource.NewManager(ctx, cfg, receiver, engine, nil)
	require.NoError(t, err)
	t.Cleanup(manager.Close)
	_, err = manager.Drain(ctx, nil)
	require.NoError(t, err)
	return cfg, receiver, report.SnapshotID
}

// Capture and attach real synthetic sources so publication is exercised through
// the same independent parent and subagent manifests as a saved archive.
func TestMaterializeSnapshotInstallsCapturedCompanions(t *testing.T) {
	const id = "019eb791-cf7d-75c1-8439-9ed74c122e02"
	ctx := t.Context()
	root := t.TempDir()
	projects := filepath.Join(root, "claude", "projects")
	primary := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-01-01T00:00:00Z", "parent fixture", id).String()
	child := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-01-01T00:00:00Z", "child fixture", "agent-child").String()
	dbtest.WriteTestFile(t, filepath.Join(projects, "project", id+".jsonl"), []byte(primary))
	dbtest.WriteTestFile(t, filepath.Join(projects, "project", id, "tool-results", "tool.txt"), []byte("tool output"))
	dbtest.WriteTestFile(t, filepath.Join(projects, "project", id, "subagents", "agent-child.jsonl"), []byte(child))

	cfg, receiver, snapshotID := backupAndDrainFixture(t, root, []rawarchive.RootSpec{{Provider: "claude", Path: projects}}, true)
	session, err := receiver.GetSessionFull(ctx, snapshotDevice+"~"+id)
	require.NoError(t, err)
	require.NotNil(t, session)

	home, scratch, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "fixture")
	t.Setenv("TMPDIR", scratch)
	t.Setenv("TMP", scratch)
	t.Setenv("TEMP", scratch)
	result, err := Materialize(ctx, cfg, receiver, session, cwd)
	require.NoError(t, err)
	assert.Equal(t, "snapshot:"+snapshotID, result.Source)
	assert.Equal(t, "installed", result.Status)
	for rel, want := range map[string]string{
		filepath.Join("projects", "fixture", id+".jsonl"):                          primary,
		filepath.Join("projects", "fixture", id, "tool-results", "tool.txt"):       "tool output",
		filepath.Join("projects", "fixture", id, "subagents", "agent-child.jsonl"): child,
	} {
		content, err := os.ReadFile(filepath.Join(home, rel))
		require.NoError(t, err)
		assert.Equal(t, want, string(content))
	}
	result, err = Materialize(ctx, cfg, receiver, session, cwd)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", result.Status)
	entries, err := os.ReadDir(scratch)
	require.NoError(t, err)
	assert.Empty(t, entries)

	checkDirectoryRouting(t, cfg, receiver, session, cwd, map[string]string{
		filepath.Join("projects", "fixture", id+".jsonl"):                          primary,
		filepath.Join("projects", "fixture", id, "tool-results", "tool.txt"):       "tool output",
		filepath.Join("projects", "fixture", id, "subagents", "agent-child.jsonl"): child,
	})

	bad := *session
	bad.Machine = "wrong-device"
	_, err = Materialize(ctx, cfg, receiver, &bad, cwd)
	require.ErrorContains(t, err, "archive session identity differs")
	require.NoError(t, receiver.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive_session_provenance SET native_session_id=? WHERE session_id=?`, "00000000-0000-4000-8000-000000000000", session.ID)
		return err
	}))
	_, err = Materialize(ctx, cfg, receiver, session, cwd)
	require.ErrorContains(t, err, "archive session identity differs")
}

func TestMaterializeCodexSnapshotLineage(t *testing.T) {
	const parent = "11111111-1111-4111-8111-111111111111"
	const thread = "22222222-2222-4222-8222-222222222222"
	ctx := t.Context()
	root := t.TempDir()
	codexHome := filepath.Join(root, "codex")
	live := filepath.Join(codexHome, "sessions")
	parentName := "rollout-2024-01-15T00-00-00-" + parent + ".jsonl"
	pageName := "rollout-2026-01-01T00-00-00-" + thread + ".jsonl"
	ancestor := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaWithFieldsJSON(parent, "/work", "codex_cli_rs", "2024-01-15T00:00:00Z", map[string]any{"history_mode": "paginated"}),
		testjsonl.CodexMsgJSON("user", "ancestor", "2024-01-15T00:00:01Z"),
	)
	page := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaWithFieldsJSON(thread, "/work", "codex_cli_rs", "2026-01-01T00:00:00Z", map[string]any{
			"history_mode": "paginated",
			"history_base": map[string]any{"thread_id": parent, "end_ordinal_exclusive": 2, "end_byte_offset": len(ancestor)},
		}),
		testjsonl.CodexMsgJSON("user", "question", "2026-01-01T00:00:01Z"),
	)
	dbtest.WriteTestFile(t, filepath.Join(live, pageName), []byte(page))
	dbtest.WriteTestFile(t, filepath.Join(codexHome, "archived_sessions", parentName), []byte(ancestor))

	cfg, receiver, snapshotID := backupAndDrainFixture(t, root, []rawarchive.RootSpec{{Provider: "codex", Path: live}}, true)
	session, err := receiver.GetSessionFull(ctx, snapshotDevice+"~codex:"+thread)
	require.NoError(t, err)
	require.NotNil(t, session)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_SESSIONS_DIR", "")
	result, err := Materialize(ctx, cfg, receiver, session, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, "snapshot:"+snapshotID, result.Source)
	assertInstalledBytes(t, result.Paths, [][]byte{[]byte(ancestor), []byte(page)})
	checkDirectoryRouting(t, cfg, receiver, session, t.TempDir(), map[string]string{
		filepath.Join("sessions", "2024", "01", "15", parentName): ancestor,
		filepath.Join("sessions", "2026", "01", "01", pageName):   page,
	})
}

func checkDirectoryRouting(t *testing.T, cfg config.Config, receiver *archivedb.DB, session *db.Session, cwd string, expected map[string]string) {
	t.Helper()
	owners, err := receiver.ArchiveSessionOwners(t.Context(), session.ID)
	require.NoError(t, err)
	require.True(t, hasDirectoryOwner(owners), "directory attachment must own this source")
	directoryOnly := cfg
	directoryOnly.ArchiveSources = cfg.ArchiveSources[1:]
	directory := directoryOnly.ArchiveSources[0].Directory
	beforeDB, _, beforeNames := seedArchiveState(t, directory)
	setHome := func() string {
		t.Helper()
		home := t.TempDir()
		if session.Agent == "codex" {
			t.Setenv("CODEX_HOME", home)
		} else {
			t.Setenv("CLAUDE_CONFIG_DIR", home)
		}
		return home
	}
	checkInstalled := func(home string, result Result) {
		t.Helper()
		var paths []string
		for rel, want := range expected {
			name := filepath.Join(home, rel)
			paths = append(paths, name)
			got, err := os.ReadFile(name)
			require.NoError(t, err)
			assert.Equal(t, want, string(got))
		}
		assert.ElementsMatch(t, paths, result.Paths)
	}
	home := setHome()
	result, err := Materialize(t.Context(), directoryOnly, receiver, session, cwd)
	require.NoError(t, err)
	assert.Contains(t, result.Source, "directory:")
	checkInstalled(home, result)
	// The imported foreign session's archive URI must retain its exact owner
	// binding; a different root is not an alternate source.
	require.NotNil(t, session.FilePath)
	assert.Contains(t, *session.FilePath, "archive://")
	wrong := *session
	wrongPath := "archive://wrong-root/source"
	wrong.FilePath = &wrongPath
	_, err = Materialize(t.Context(), directoryOnly, receiver, &wrong, cwd)
	require.ErrorContains(t, err, "binding")
	vault, err := docbank.New(t.Context(), docbank.Config{Root: filepath.Join(directoryOnly.ArchiveSources[0].Directory, rawarchive.Directory, "artifacts")})
	require.NoError(t, err)
	busyVault := vault
	t.Cleanup(func() { _ = busyVault.Close() })
	_, err = Materialize(t.Context(), directoryOnly, receiver, session, cwd)
	require.ErrorIs(t, err, docbank.ErrVaultLocked)
	require.ErrorContains(t, err, "archive is busy")
	require.NoError(t, vault.Close())
	afterDB, _, afterNames := seedArchiveState(t, directory)
	assert.Equal(t, beforeDB, afterDB)
	assert.Equal(t, beforeNames, afterNames)
	unavailable := cfg
	unavailable.ArchiveSources = append([]config.ArchiveSource(nil), cfg.ArchiveSources...)
	unavailable.ArchiveSources[0].Repository = filepath.Join(t.TempDir(), "missing")
	home = setHome()
	result, err = Materialize(t.Context(), unavailable, receiver, session, cwd)
	require.NoError(t, err)
	assert.Contains(t, result.Source, "directory:")
	checkInstalled(home, result)
	// Corrupt the already attached snapshot; its valid directory alternate must not mask the error.
	manifest := filepath.Join(cfg.ArchiveSources[0].Repository, "snapshots", cfg.ArchiveSources[0].Snapshot+".mvmanifest")
	original, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(manifest, 0o600))
	require.NoError(t, os.WriteFile(manifest, []byte("corrupt"), 0o600))
	t.Cleanup(func() { _ = os.WriteFile(manifest, original, 0o600) })
	brokenHome := setHome()
	_, err = Materialize(t.Context(), cfg, receiver, session, cwd)
	require.ErrorContains(t, err, "parsing snapshot")
	entries, err := os.ReadDir(brokenHome)
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.NoError(t, os.WriteFile(manifest, original, 0o600))
}

func TestMaterializeCodexSnapshotForkParentAcrossRoots(t *testing.T) {
	const (
		grandID = "11111111-1111-4111-8111-111111111111"
		parent  = "22222222-2222-4222-8222-222222222222"
		childID = "33333333-3333-4333-8333-333333333333"
		revID   = "44444444-4444-4444-8444-444444444444"
	)
	pageJSON := func(id, ts, text string, extra map[string]any) string {
		fields := map[string]any{"history_mode": "paginated"}
		maps.Copy(fields, extra)
		return testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work", "codex_cli_rs", ts, fields),
			testjsonl.CodexMsgJSON("user", text, ts),
		)
	}
	baseObj := func(id string, ord, size int) map[string]any {
		return map[string]any{"thread_id": id, "end_ordinal_exclusive": ord, "end_byte_offset": size}
	}
	for _, tc := range []struct {
		name     string
		reverted bool
	}{
		{name: "three homes"},
		{name: "revert skips parent", reverted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			child, parentDir, grandparent := filepath.Join(root, "child"), filepath.Join(root, "parent"), filepath.Join(root, "grandparent")
			gName := "rollout-2023-01-15T00-00-00-" + grandID + ".jsonl"
			pName := "rollout-2024-01-15T00-00-00-" + parent + ".jsonl"
			key := childID
			if tc.reverted {
				key += "_" + revID
			}
			cName := "rollout-2026-01-01T00-00-00-" + key + ".jsonl"
			g := pageJSON(grandID, "2023-01-15T00:00:00Z", "grandparent", nil)
			p := pageJSON(parent, "2024-01-15T00:00:00Z", "parent", map[string]any{
				"forked_from_id": grandID, "forked_from_ordinal_exclusive": 2,
				"history_base": baseObj(grandID, 2, len(g)),
			})
			base, ordinal := baseObj(parent, 4, len(p)), 4
			if tc.reverted {
				base, ordinal = baseObj(grandID, 2, len(g)), 2
			}
			c := pageJSON(childID, "2026-01-01T00:00:00Z", "child", map[string]any{
				"forked_from_id": parent, "forked_from_ordinal_exclusive": ordinal,
				"history_base": base,
			})
			dbtest.WriteTestFile(t, filepath.Join(grandparent, "sessions", "2023", "01", "15", gName), []byte(g))
			dbtest.WriteTestFile(t, filepath.Join(parentDir, "sessions", "2024", "01", "15", pName), []byte(p))
			dbtest.WriteTestFile(t, filepath.Join(child, "sessions", "2026", "01", "01", cName), []byte(c))

			cfg, receiver, snapshotID := backupAndDrainFixture(t, root, []rawarchive.RootSpec{
				{Provider: "codex", Path: child}, {Provider: "codex", Path: parentDir}, {Provider: "codex", Path: grandparent},
			}, false)
			session, err := receiver.GetSessionFull(t.Context(), snapshotDevice+"~codex:"+key)
			require.NoError(t, err)
			require.NotNil(t, session)
			t.Setenv("CODEX_HOME", t.TempDir())
			t.Setenv("CODEX_SESSIONS_DIR", "")
			result, err := Materialize(t.Context(), cfg, receiver, session, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, "snapshot:"+snapshotID, result.Source)
			wants := [][]byte{[]byte(g), []byte(p), []byte(c)}
			if tc.reverted {
				wants = [][]byte{[]byte(g), []byte(c)}
			}
			assertInstalledBytes(t, result.Paths, wants)
		})
	}

	t.Run("non-fork revert across captured roots", func(t *testing.T) {
		const (
			thread = "55555555-5555-4555-8555-555555555555"
			rev1   = "66666666-6666-4666-8666-666666666666"
			rev2   = "77777777-7777-4777-8777-777777777777"
		)
		root := t.TempDir()
		homeA, homeB, homeC := filepath.Join(root, "home-a"), filepath.Join(root, "home-b"), filepath.Join(root, "home-c")
		p0 := pageJSON(thread, "2024-01-15T00:00:00Z", "initial", nil)
		p1 := pageJSON(thread, "2025-01-15T00:00:00Z", "first revert", map[string]any{
			"history_base": baseObj(thread, 2, len(p0)),
		})
		p2 := pageJSON(thread, "2026-01-01T00:00:00Z", "second revert", map[string]any{
			"history_base": baseObj(rev1, 2, len(p1)),
		})
		dbtest.WriteTestFile(t, filepath.Join(homeA, "sessions", "2024", "01", "15", "rollout-2024-01-15T00-00-00-"+thread+".jsonl"), []byte(p0))
		dbtest.WriteTestFile(t, filepath.Join(homeB, "sessions", "2025", "01", "15", "rollout-2025-01-15T00-00-00-"+thread+"_"+rev1+".jsonl"), []byte(p1))
		dbtest.WriteTestFile(t, filepath.Join(homeC, "sessions", "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+thread+"_"+rev2+".jsonl"), []byte(p2))

		cfg, receiver, snapshotID := backupAndDrainFixture(t, root, []rawarchive.RootSpec{
			{Provider: "codex", Path: homeA}, {Provider: "codex", Path: homeB}, {Provider: "codex", Path: homeC},
		}, false)
		session, err := receiver.GetSessionFull(t.Context(), snapshotDevice+"~codex:"+thread+"_"+rev2)
		require.NoError(t, err)
		require.NotNil(t, session)
		t.Setenv("CODEX_HOME", t.TempDir())
		t.Setenv("CODEX_SESSIONS_DIR", "")
		result, err := Materialize(t.Context(), cfg, receiver, session, t.TempDir())
		require.NoError(t, err)
		assert.Equal(t, "snapshot:"+snapshotID, result.Source)
		assertInstalledBytes(t, result.Paths, [][]byte{[]byte(p0), []byte(p1), []byte(p2)})
	})

	t.Run("live companion beats archived companion across captured roots", func(t *testing.T) {
		for _, compressedLive := range []bool{true, false} {
			name := "live plain beats differing archived plain"
			if compressedLive {
				name = "live compressed beats stale archived plain"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				child, parentDir := filepath.Join(root, "child"), filepath.Join(root, "parent")
				pBase := "rollout-2024-01-15T00-00-00-" + parent + ".jsonl"
				cName := "rollout-2026-01-01T00-00-00-" + childID + ".jsonl"
				staleArchived := pageJSON(parent, "2024-01-15T00:00:00Z", "stale", nil)
				liveFull := staleArchived + testjsonl.CodexMsgJSON("assistant", "complete live reply beyond stale cutoff", "2024-01-15T00:00:02Z") + "\n"
				c := pageJSON(childID, "2026-01-01T00:00:00Z", "child", map[string]any{
					"forked_from_id": parent, "forked_from_ordinal_exclusive": 3,
					"history_base": baseObj(parent, 3, len(liveFull)),
				})
				liveRel := filepath.Join(parentDir, "sessions", "2024", "01", "15", pBase)
				wantParent := []byte(liveFull)
				if compressedLive {
					liveRel += ".zst"
					encoder, err := zstd.NewWriter(nil)
					require.NoError(t, err)
					wantParent = encoder.EncodeAll([]byte(liveFull), nil)
					require.NoError(t, encoder.Close())
				}
				dbtest.WriteTestFile(t, liveRel, wantParent)
				dbtest.WriteTestFile(t, filepath.Join(parentDir, "archived_sessions", pBase), []byte(staleArchived))
				dbtest.WriteTestFile(t, filepath.Join(child, "sessions", "2026", "01", "01", cName), []byte(c))

				cfg, receiver, snapshotID := backupAndDrainFixture(t, root, []rawarchive.RootSpec{
					{Provider: "codex", Path: child}, {Provider: "codex", Path: parentDir},
				}, false)
				session, err := receiver.GetSessionFull(t.Context(), snapshotDevice+"~codex:"+childID)
				require.NoError(t, err)
				require.NotNil(t, session)
				t.Setenv("CODEX_HOME", t.TempDir())
				t.Setenv("CODEX_SESSIONS_DIR", "")
				result, err := Materialize(t.Context(), cfg, receiver, session, t.TempDir())
				require.NoError(t, err)
				assert.Equal(t, "snapshot:"+snapshotID, result.Source)
				assertInstalledBytes(t, result.Paths, [][]byte{wantParent, []byte(c)})
			})
		}
	})
}
