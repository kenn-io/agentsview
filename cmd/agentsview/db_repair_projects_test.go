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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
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
			clitest.DataDir(t)
			ctx := t.Context()
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database, err := archivedb.Wrap(db.Open(ctx, cfg.DBPath))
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
				database, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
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
				database, err := archivedb.Wrap(db.Open(ctx, cfg.DBPath))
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
		// A normal open adopts the archive, as AgentsView's first start does.
		database, err := daemonctl.OpenDB(ctx, cfg)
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
			output, err := clitest.ExecuteCommand(cmd, args...)
			require.NoError(t, err)
			var report db.RepositoryProjectRepair
			require.NoError(t, json.Unmarshal([]byte(output), &report))
			assert.Zero(t, report.Sessions, "%v", args)
			assert.Empty(t, report.Changes, "%v", args)
		}

		reader, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		assertRepositorySessionProject(t, reader, "configured", "app")
		assert.False(t, repositoryProjectRepairCompleted(t, reader), "explicit repair must leave the startup migration pending")
		rules, err := reader.ListAllWorktreeProjectMappings(ctx)
		require.NoError(t, err)
		assert.Empty(t, rules)
	})
}

func TestDBRepairProjectsConfiguredWorktreeMappingsFollowArchiveOwner(t *testing.T) {
	for _, tc := range []struct {
		name            string
		args            []string
		dropIdentity    bool
		replaceIdentity bool
		adopted         bool
		problem         string
	}{
		// The archive records its local owner, so a missing identity file
		// does not stop repair from applying config rules to its sessions.
		{"adopted_missing_identity_preview", nil, true, false, true, ""},
		{"adopted_missing_identity_apply", []string{"--apply"}, true, false, true, ""},
		// A replaced identity file names a new installation that does not own
		// the archive's sessions, so the rules would no longer cover them.
		{"adopted_replaced_identity_preview", nil, false, true, true, "belong to installation"},
		{"adopted_replaced_identity_apply", []string{"--apply"}, false, true, true, "belong to installation"},
		// With no recorded owner and no identity, nothing names the machine
		// the rules belong to.
		{"unadopted_missing_identity_preview", nil, true, false, false, "no local installation"},
		{"unadopted_missing_identity_apply", []string{"--apply"}, true, false, false, "no local installation"},
		// Apply would adopt first; a read-only preview cannot.
		{"unadopted_preview", nil, false, false, false, "no local installation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadRepositoryProjectRepairConfig(t)
			var database *archivedb.DB
			var err error
			machine := "local"
			if tc.adopted {
				database, err = daemonctl.OpenDB(ctx, cfg)
				machine = cfg.InstallationID
			} else {
				database, err = archivedb.Wrap(db.Open(ctx, cfg.DBPath))
			}
			require.NoError(t, err)
			seedLegacyRepositoryProject(t, database, db.Session{
				ID: "configured", Agent: "codex", Machine: machine, Cwd: "/workspace/app.dev", Project: "app",
			}, "https://example.com/team/other.git")
			require.NoError(t, database.Close())
			if tc.dropIdentity {
				require.NoError(t, os.Remove(filepath.Join(cfg.DataDir, "telemetry-install-id")))
			}
			if tc.replaceIdentity {
				require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "telemetry-install-id"),
					[]byte("0123456789abcdef0123456789abcdef\n"), 0o600))
			}

			cmd := newDBRepairProjectsCommand()
			cmd.SetContext(ctx)
			output, err := clitest.ExecuteCommand(cmd, append([]string{"--format", "json"}, tc.args...)...)
			if tc.problem != "" {
				require.ErrorContains(t, err, tc.problem)
			} else {
				require.NoError(t, err)
				var report db.RepositoryProjectRepair
				require.NoError(t, json.Unmarshal([]byte(output), &report))
				assert.Empty(t, report.Changes)
			}

			reader, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			assertRepositorySessionProject(t, reader, "configured", "app")
			owner, err := reader.GetSyncState(ctx, "artifact_local_installation_id")
			require.NoError(t, err)
			if tc.adopted {
				assert.Equal(t, cfg.InstallationID, owner, "a refused repair must not change the recorded owner")
			}
		})
	}
}

// Maintenance commands such as db strip load config without creating an
// installation identity, then open the archive for writing. That open must
// not run the startup repository repair without the config rules.
func TestWritableOpenWithoutIdentityKeepsConfiguredWorktreeMappings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		adopted      bool
		wantRepaired bool
	}{
		{"adopted_archive_repairs_with_rules", true, true},
		{"unadopted_archive_defers_repair", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadRepositoryProjectRepairConfig(t)
			var database *archivedb.DB
			var err error
			machine := "local"
			if tc.adopted {
				database, err = daemonctl.OpenDB(ctx, cfg)
				machine = cfg.InstallationID
			} else {
				database, err = archivedb.Wrap(db.Open(ctx, cfg.DBPath))
			}
			require.NoError(t, err)
			seedLegacyRepositoryProject(t, database, db.Session{
				ID: "configured", Agent: "codex", Machine: machine, Cwd: "/workspace/app.dev", Project: "app",
			}, "https://example.com/team/other.git")
			clearRepositoryProjectRepairMarker(t, database)
			require.NoError(t, database.Close())
			require.NoError(t, os.Remove(filepath.Join(cfg.DataDir, "telemetry-install-id")))

			readOnlyCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			require.NoError(t, err)
			require.Empty(t, readOnlyCfg.InstallationID)
			require.Len(t, readOnlyCfg.WorktreeMappings, 1)
			database, err = daemonctl.OpenDB(ctx, readOnlyCfg)
			require.NoError(t, err)
			require.NoError(t, database.Close())

			reader, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			assertRepositorySessionProject(t, reader, "configured", "app")
			assert.Equal(t, tc.wantRepaired, repositoryProjectRepairCompleted(t, reader))
		})
	}
}

func TestRepositoryProjectUpgradeUsesConfiguredWorktreeMappings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		recordedOwner bool
		// Explicit repair leaves the startup migration pending.
		explicitRepair bool
		upgrade        func(*testing.T, config.Config)
	}{
		{"ordinary_open", true, false, func(t *testing.T, cfg config.Config) {
			t.Helper()
			database, err := daemonctl.OpenDB(t.Context(), cfg)
			require.NoError(t, err)
			require.NoError(t, database.Close())
		}},
		{"startup_worker", true, false, func(t *testing.T, cfg config.Config) {
			t.Helper()
			database, lock, err := openWorkerWriteDB(t.Context(), cfg, nil)
			require.NoError(t, err)
			daemonctl.CloseWriteDB(database, lock)
		}},
		{"adopt_machine", false, false, func(t *testing.T, cfg config.Config) {
			t.Helper()
			ctx := t.Context()
			cmd := newDBAdoptMachineCommand()
			cmd.SetContext(ctx)
			_, err := clitest.ExecuteCommand(cmd, "former-machine", "unknown-machine")
			require.ErrorContains(t, err, "not recorded")
			reader, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = reader.Close() })
			assert.False(t, repositoryProjectRepairCompleted(t, reader), "a failed adoption must not consume the migration")
			assertRepositorySessionProject(t, reader, "peer", "app")
			require.NoError(t, reader.Close())

			cmd = newDBAdoptMachineCommand()
			cmd.SetContext(ctx)
			_, err = clitest.ExecuteCommand(cmd, "former-machine")
			require.NoError(t, err)
		}},
		{"repair_projects_apply", true, true, func(t *testing.T, cfg config.Config) {
			t.Helper()
			cmd := newDBRepairProjectsCommand()
			cmd.SetContext(t.Context())
			_, err := clitest.ExecuteCommand(cmd, "--apply")
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadRepositoryProjectRepairConfig(t)
			database, err := archivedb.Wrap(db.Open(ctx, cfg.DBPath))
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
			reader, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			for _, s := range sessions {
				got, err := reader.GetSessionFull(ctx, s.id)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, s.wantMachine, got.Machine, s.id)
				assert.Equal(t, s.wantProject, got.Project, s.id)
			}
			assert.Equal(t, !tc.explicitRepair, repositoryProjectRepairCompleted(t, reader))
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
	dataDir := clitest.DataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`
[[worktree_mappings]]
path_prefix = "/workspace"
pattern = "{repo}.*"
`), 0o600))
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	require.NoError(t, config.ValidateInstallationID(cfg.InstallationID))
	return cfg
}

func seedLegacyRepositoryProject(t *testing.T, database *archivedb.DB, s db.Session, remote string) {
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

func clearRepositoryProjectRepairMarker(t *testing.T, database *archivedb.DB) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = 'repository_projects_repaired'`)
		return err
	}))
}

func repositoryProjectRepairCompleted(t *testing.T, database *archivedb.DB) bool {
	t.Helper()
	var complete bool
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM stats WHERE key = 'repository_projects_repaired' AND value = 1
	)`).Scan(&complete))
	return complete
}

func assertRepositorySessionProject(t *testing.T, database *archivedb.DB, id, project string) {
	t.Helper()
	got, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, project, got.Project, id)
}
