package main

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestDBRepairProjectsPreviewAndApply(t *testing.T) {
	for _, tc := range []struct {
		name           string
		pendingUpgrade bool
		project        string
		wantCount      int
		wantOther      string
	}{
		{"upgraded_filtered", false, "pr123", 1, "pr456"},
		{"pending_filtered", true, "pr123", 1, "pr456"},
		{"upgraded_all", false, "", 2, "sample"},
		{"pending_all", true, "", 2, "sample"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testDataDir(t)
			ctx := t.Context()
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database, err := db.Open(ctx, cfg.DBPath)
			require.NoError(t, err)
			for _, project := range []string{"pr123", "pr456"} {
				s := db.Session{ID: project, Agent: "codex", Machine: "local", Project: project, Cwd: "/workspace/" + project}
				seedLegacyRepositoryProject(t, database, s, "https://example.com/team/sample.git")
			}
			if tc.pendingUpgrade {
				clearRepositoryProjectRepairMarker(t, database)
			}
			require.NoError(t, database.Close())

			args := []string{"--format", "json"}
			if tc.project != "" {
				args = append(args, "--project", tc.project)
			}
			var preview db.RepositoryProjectRepair
			for _, apply := range []bool{false, true} {
				cmd := newDBRepairProjectsCommand()
				if apply {
					args = append(args, "--apply")
				}
				cmd.SetArgs(args)
				var output bytes.Buffer
				cmd.SetOut(&output)
				require.NoError(t, cmd.Execute())
				var report db.RepositoryProjectRepair
				require.NoError(t, json.Unmarshal(output.Bytes(), &report))
				assert.Equal(t, tc.wantCount, report.Sessions)
				if apply {
					assert.Equal(t, preview, report, "apply reports exactly the previewed scope")
				} else {
					preview = report
				}
				database, err := db.OpenReadOnly(ctx, cfg.DBPath)
				require.NoError(t, err)
				for id, repaired := range map[string]string{"pr123": "sample", "pr456": tc.wantOther} {
					got, err := database.GetSessionFull(ctx, id)
					require.NoError(t, err)
					require.NotNil(t, got)
					want := id
					if apply {
						want = repaired
					}
					assert.Equal(t, want, got.Project, id)
				}
				require.NoError(t, database.Close())
			}
			if tc.pendingUpgrade {
				// A filtered repair must leave the automatic upgrade pending.
				database, err := db.Open(ctx, cfg.DBPath)
				require.NoError(t, err)
				defer database.Close()
				got, err := database.GetSessionFull(ctx, "pr456")
				require.NoError(t, err)
				assert.Equal(t, "sample", got.Project)
			}
		})
	}

	t.Run("configured_only", func(t *testing.T) {
		ctx := t.Context()
		cfg := loadRepositoryProjectRepairConfig(t)
		database, err := db.Open(ctx, cfg.DBPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = database.Close() })
		seedLegacyRepositoryProject(t, database, db.Session{
			ID: "configured", Agent: "codex", Machine: cfg.InstallationID, Cwd: "/workspace/app.dev", Project: "app",
		}, "https://example.com/team/other.git")
		clearRepositoryProjectRepairMarker(t, database)
		require.NoError(t, database.Close())

		for _, args := range [][]string{{"--format", "json"}, {"--format", "json", "--apply"}} {
			cmd := newDBRepairProjectsCommand()
			cmd.SetContext(ctx)
			output, err := executeCommand(cmd, args...)
			require.NoError(t, err)
			var report db.RepositoryProjectRepair
			require.NoError(t, json.Unmarshal([]byte(output), &report))
			assert.Zero(t, report.Sessions, "%v", args)
			assert.Empty(t, report.Changes, "%v", args)
		}

		reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		assertRepositorySessionProject(t, reader, "configured", "app")
		assert.False(t, repositoryProjectRepairCompleted(t, reader), "explicit repair must leave the startup migration pending")
		rules, err := reader.ListAllWorktreeProjectMappings(ctx)
		require.NoError(t, err)
		assert.Empty(t, rules)
	})
}

func TestDBRepairProjectsLegacyOwnership(t *testing.T) {
	t.Run("with_installation_id", func(t *testing.T) {
		checkLegacyRepositoryRepair(t, loadRepositoryProjectRepairConfig(t))
	})
	t.Run("without_installation_id", func(t *testing.T) {
		cfg := loadRepositoryProjectRepairConfig(t)
		path := filepath.Join(cfg.DataDir, "telemetry-install-id")
		require.NoError(t, os.Remove(path))
		checkLegacyRepositoryRepair(t, cfg)
		assert.NoFileExists(t, path, "repair must not adopt the archive")
	})
}

func checkLegacyRepositoryRepair(t *testing.T, cfg config.Config) {
	t.Helper()
	ctx := t.Context()
	database, err := db.Open(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	require.NoError(t, database.SetSyncState(ctx, "artifact_local_machine_name", "former"))
	for _, s := range []db.Session{
		{ID: "empty", Machine: "local", Project: "app", Cwd: "/workspace/app.dev"},
		{ID: "local", Machine: "local", Project: "app", Cwd: "/workspace/app.dev"},
		{ID: "former", Machine: "former", Project: "app", Cwd: "/workspace/app.dev"},
		{ID: "peer", Machine: "remote-host", Project: "app", Cwd: "/workspace/app.dev"},
		{ID: "unmapped", Machine: "local", Project: "app", Cwd: "/elsewhere"},
		{ID: "excluded", Machine: "former", Project: "pr456", Cwd: "/elsewhere"},
	} {
		s.Agent = "codex"
		seedLegacyRepositoryProject(t, database, s, "https://example.com/team/repo.git")
	}
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET machine = '' WHERE id = 'empty'")
		return err
	}))
	excluded, err := database.GetSessionFull(ctx, "excluded")
	require.NoError(t, err)
	clearRepositoryProjectRepairMarker(t, database)
	require.NoError(t, database.Close())

	reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	// Compare on the same connection: data_version changes if another
	// connection commits to any table, including ownership metadata.
	watch, err := sql.Open("sqlite3", "file:"+cfg.DBPath+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { _ = watch.Close() })
	conn, err := watch.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	version := func() int {
		var v int
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v))
		return v
	}
	before := version()
	preview := repairProjectsReport(t, "--project", "app")
	assert.Equal(t, before, version(), "preview must not write")
	require.NoError(t, conn.Close())
	assert.Equal(t, 2, preview.Sessions)
	assert.Equal(t, preview, repairProjectsReport(t, "--project", "app", "--apply"))
	for id, want := range map[string]string{"empty": "app", "local": "app", "former": "app", "peer": "repo", "unmapped": "repo"} {
		assertRepositorySessionProject(t, reader, id, want)
	}
	after, err := reader.GetSessionFull(ctx, "excluded")
	require.NoError(t, err)
	assert.Equal(t, excluded, after)
	owner, err := reader.GetSyncState(ctx, "artifact_local_machine_name")
	require.NoError(t, err)
	assert.Equal(t, "former", owner)
	installed, err := reader.GetSyncState(ctx, "artifact_local_installation_id")
	require.NoError(t, err)
	assert.Empty(t, installed)
	assert.False(t, repositoryProjectRepairCompleted(t, reader))
}

func repairProjectsReport(t *testing.T, args ...string) db.RepositoryProjectRepair {
	t.Helper()
	cmd := newRootCommand()
	cmd.SetContext(t.Context())
	output, err := executeCommand(cmd, append([]string{"db", "repair-projects", "--format", "json"}, args...)...)
	require.NoError(t, err)
	var report db.RepositoryProjectRepair
	require.NoError(t, json.Unmarshal([]byte(output), &report))
	return report
}

func TestDBRepairProjectsMissingIDOnClaimedArchive(t *testing.T) {
	ctx := t.Context()
	cfg := loadRepositoryProjectRepairConfig(t)
	path := filepath.Join(cfg.DataDir, "telemetry-install-id")
	require.NoError(t, os.Remove(path))
	database, err := db.Open(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	require.NoError(t, database.SetSyncState(ctx, "artifact_local_installation_id", cfg.InstallationID))
	seedLegacyRepositoryProject(t, database, db.Session{
		ID: "session", Machine: cfg.InstallationID, Project: "app", Agent: "codex", Cwd: "/workspace/app.dev",
	}, "https://example.com/team/repo.git")
	require.NoError(t, database.Close())

	for _, args := range [][]string{{"--project", "app"}, {"--project", "app", "--apply"}} {
		cmd := newDBRepairProjectsCommand()
		cmd.SetContext(ctx)
		_, err := executeCommand(cmd, args...)
		require.ErrorContains(t, err, "telemetry-install-id")
		assert.NoFileExists(t, path)
	}
	reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	assertRepositorySessionProject(t, reader, "session", "app")
}

func TestDBRepairProjectsDoesNotUpgradeIncompatibleSchema(t *testing.T) {
	ctx := t.Context()
	cfg := loadRepositoryProjectRepairConfig(t)
	database, err := db.Open(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TABLE pg_sync_state")
		return err
	}))
	require.NoError(t, database.Close())

	for _, args := range [][]string{{"--project", "app"}, {"--project", "app", "--apply"}} {
		cmd := newDBRepairProjectsCommand()
		cmd.SetContext(ctx)
		_, err := executeCommand(cmd, args...)
		var gap *db.SchemaUpgradeRequiredError
		require.ErrorAs(t, err, &gap)
		assert.Equal(t, "pg_sync_state", gap.Table)
	}
	watch, err := sql.Open("sqlite3", "file:"+cfg.DBPath+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { _ = watch.Close() })
	var tables int
	require.NoError(t, watch.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name = 'pg_sync_state'").Scan(&tables))
	assert.Zero(t, tables, "apply must leave the schema untouched")
}

func TestDBRepairProjectsLeavesUnrelatedBackfillsPending(t *testing.T) {
	ctx := t.Context()
	cfg := loadRepositoryProjectRepairConfig(t)
	database, err := db.Open(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	for _, project := range []string{"branch", "outside"} {
		seedLegacyRepositoryProject(t, database, db.Session{
			ID: project, Agent: "codex", Machine: "local", Project: project, Cwd: "/elsewhere",
		}, "https://example.com/team/repo.git")
	}
	// An older archive can lack the names registry and have prompt links
	// queued for backfill on its next normal writable open.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TABLE repository_project_names;
			INSERT INTO messages(session_id, ordinal, role, content, dialogue_is_content)
			VALUES ('outside', 0, 'user', 'Review https://github.com/team/repo/pull/42', 1);
			INSERT OR REPLACE INTO stats(key, value) VALUES ('pr_links_backfill_state', '1:all:')`)
		return err
	}))
	require.NoError(t, database.Close())

	preview := repairProjectsReport(t, "--project", "branch")
	require.Equal(t, 1, preview.Sessions)
	require.Equal(t, preview, repairProjectsReport(t, "--project", "branch", "--apply"))
	reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	assertRepositorySessionProject(t, reader, "branch", "repo")
	assertRepositorySessionProject(t, reader, "outside", "outside")
	var links, state, name string
	require.NoError(t, reader.Reader().QueryRowContext(ctx, "SELECT pr_links FROM sessions WHERE id = 'outside'").Scan(&links))
	assert.Empty(t, links)
	require.NoError(t, reader.Reader().QueryRowContext(ctx, "SELECT value FROM stats WHERE key = 'pr_links_backfill_state'").Scan(&state))
	assert.Equal(t, "1:all:", state)
	require.NoError(t, reader.Reader().QueryRowContext(ctx, "SELECT project FROM repository_project_names WHERE normalized_remote = 'example.com/team/repo'").Scan(&name))
	assert.Equal(t, "repo", name)
}

func TestRepositoryProjectUpgradeUsesConfiguredWorktreeMappings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		recordedOwner bool
		upgrade       func(*testing.T, config.Config)
	}{
		{"ordinary_open", true, func(t *testing.T, cfg config.Config) {
			t.Helper()
			database, err := openDB(t.Context(), cfg)
			require.NoError(t, err)
			require.NoError(t, database.Close())
		}},
		{"startup_worker", true, func(t *testing.T, cfg config.Config) {
			t.Helper()
			database, lock, err := openWorkerWriteDB(t.Context(), cfg, true, nil)
			require.NoError(t, err)
			closeWriteDB(database, lock)
		}},
		{"adopt_machine", false, func(t *testing.T, cfg config.Config) {
			t.Helper()
			ctx := t.Context()
			cmd := newDBAdoptMachineCommand()
			cmd.SetContext(ctx)
			_, err := executeCommand(cmd, "former-machine", "unknown-machine")
			require.ErrorContains(t, err, "not recorded")
			reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reader.Close() })
			assert.False(t, repositoryProjectRepairCompleted(t, reader), "a failed adoption must not consume the migration")
			assertRepositorySessionProject(t, reader, "peer", "app")
			require.NoError(t, reader.Close())

			cmd = newDBAdoptMachineCommand()
			cmd.SetContext(ctx)
			_, err = executeCommand(cmd, "former-machine")
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadRepositoryProjectRepairConfig(t)
			database, err := db.Open(ctx, cfg.DBPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = database.Close() })
			if tc.recordedOwner {
				require.NoError(t, database.SetSyncState(ctx, "artifact_local_machine_name", "former-machine"))
			}
			_, err = database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
				Machine: "former-machine", PathPrefix: "/stored", Project: "app", Enabled: true,
			})
			require.NoError(t, err)
			sessions := []struct {
				id, machine, cwd, wantMachine, wantProject string
			}{
				{"stored-rule", "former-machine", "/stored/app.dev", cfg.InstallationID, "app"},
				{"config-rule", cfg.InstallationID, "/workspace/app.dev", cfg.InstallationID, "app"},
				{"former-owner", "former-machine", "/workspace/app.dev", cfg.InstallationID, "app"},
				{"local-sentinel", "local", "/workspace/app.dev", cfg.InstallationID, "app"},
				{"peer", "peer", "/workspace/app.dev", "peer", "other"},
			}
			for _, s := range sessions {
				seedLegacyRepositoryProject(t, database, db.Session{
					ID: s.id, Agent: "codex", Machine: s.machine, Cwd: s.cwd, Project: "app",
				}, "https://example.com/team/other.git")
			}
			clearRepositoryProjectRepairMarker(t, database)
			require.NoError(t, database.Close())

			tc.upgrade(t, cfg)

			// Reopen read-only so a second writable open cannot run the migration
			// on behalf of the command we are checking.
			reader, err := db.OpenReadOnly(ctx, cfg.DBPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			for _, s := range sessions {
				got, err := reader.GetSessionFull(ctx, s.id)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, s.wantMachine, got.Machine, s.id)
				assert.Equal(t, s.wantProject, got.Project, s.id)
			}
			assert.True(t, repositoryProjectRepairCompleted(t, reader))
			rules, err := reader.ListAllWorktreeProjectMappings(ctx)
			require.NoError(t, err)
			require.Len(t, rules, 1)
			assert.Equal(t, "/stored", rules[0].PathPrefix)
			assert.Equal(t, cfg.InstallationID, rules[0].Machine)
		})
	}
}

func loadRepositoryProjectRepairConfig(t *testing.T) config.Config {
	t.Helper()
	dataDir := testDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`
[[worktree_mappings]]
path_prefix = "/workspace"
layout = "repo_dot_suffix"
`), 0o600))
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	require.NoError(t, config.ValidateInstallationID(cfg.InstallationID))
	return cfg
}

func seedLegacyRepositoryProject(t *testing.T, database *db.DB, s db.Session, remote string) {
	t.Helper()
	ctx := t.Context()
	obs := export.WithRecordedGitRemote(export.ProjectIdentityObservation{
		SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd,
		ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}, remote)
	require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	// Reproduce the effective label stored by an older importer even though
	// identity-aware writes can already use the recorded repository.
	require.NoError(t, database.UpsertSession(ctx, s))
}

func clearRepositoryProjectRepairMarker(t *testing.T, database *db.DB) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = 'repository_projects_repaired'`)
		return err
	}))
}

func repositoryProjectRepairCompleted(t *testing.T, database *db.DB) bool {
	t.Helper()
	var complete bool
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM stats WHERE key = 'repository_projects_repaired' AND value = 1
	)`).Scan(&complete))
	return complete
}

func assertRepositorySessionProject(t *testing.T, database *db.DB, id, project string) {
	t.Helper()
	got, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, project, got.Project, id)
}
