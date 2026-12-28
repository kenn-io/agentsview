package sessionwrite

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReadGitCheckout(t *testing.T) {
	const branchPrefix = "ref: refs/heads/"
	maxBranch := strings.Repeat("a", maxGitHEADBytes-len(branchPrefix))

	tests := []struct {
		name       string
		head       string
		wantState  export.CheckoutState
		wantBranch string
	}{
		{
			name:       "normal branch",
			head:       "ref: refs/heads/feature/demo-branch\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "feature/demo-branch",
		},
		{
			name:       "normal branch with CRLF",
			head:       "ref: refs/heads/main\r\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "main",
		},
		{
			name:       "normal branch with UTF-8",
			head:       "ref: refs/heads/release/v1-\u65e5\u672c\u8a9e\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "release/v1-\u65e5\u672c\u8a9e",
		},
		{
			name:       "detached HEAD",
			head:       "0123456789abcdef0123456789abcdef01234567\n",
			wantState:  export.CheckoutDetached,
			wantBranch: "",
		},
		{
			name:       "empty HEAD",
			head:       "\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "empty branch after prefix",
			head:       "ref: refs/heads/\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing ESC",
			head:       "ref: refs/heads/feat\x1b[31mred\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing NUL",
			head:       "ref: refs/heads/feat\x00branch\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "multi-line HEAD",
			head:       "ref: refs/heads/main\nsecond-line\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "leading newline after prefix",
			head:       "ref: refs/heads/\nmain\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing unit separator",
			head:       "ref: refs/heads/feat\x1fpart\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing record separator",
			head:       "ref: refs/heads/feat\x1epart\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing DEL",
			head:       "ref: refs/heads/feat\x7fbranch\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "HEAD at exact 4 KiB cap",
			head:       branchPrefix + maxBranch,
			wantState:  export.CheckoutBranch,
			wantBranch: maxBranch,
		},
		{
			name:       "oversized branch HEAD above 4 KiB",
			head:       branchPrefix + maxBranch + "b",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "oversized detached HEAD above 4 KiB",
			head:       strings.Repeat("a", maxGitHEADBytes+128),
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
	}

	allowAll := func(string) bool { return true }
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gitDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(tc.head), 0o644))

			state, branch := readGitCheckout(gitDir, allowAll)
			assert.Equal(t, tc.wantState, state)
			assert.Equal(t, tc.wantBranch, branch)
		})
	}
}

func TestProjectIdentityWriteBatchKeepsLocalGitCheckout(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = git@github.com:Org/Repo.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "HEAD"),
		[]byte("ref: refs/heads/feature/export\n"), 0o644,
	))
	cwd := root

	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	observed, ok := e.projectIdentityObservation(db.Session{ID: "identity-local", Project: "repo", Machine: "laptop", Agent: "gemini", Cwd: cwd})
	require.True(t, ok)
	expectedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	assert.Equal(t, "origin", observed.GitRemoteName)
	assert.Equal(t, "git@github.com:Org/Repo.git", observed.GitRemote)
	assert.Equal(t, export.WorktreeMain, observed.WorktreeRelationship)
	written, _, failed, _ := e.WriteBatch([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID:        "identity-local",
			Project:   "repo",
			Machine:   "laptop",
			Agent:     parser.AgentClaude,
			Cwd:       cwd,
			StartCwd:  cwd,
			StartedAt: time.Now(),
		},
	}}, ModeDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"repo"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, expectedRoot, observations[0].RootPath)
	assert.Equal(t, expectedRoot, observations[0].RepositoryPath)
	assert.Equal(t, expectedRoot, observations[0].WorktreeRootPath)
	assert.Equal(t, export.CheckoutBranch, observations[0].CheckoutState)
	assert.Equal(t, "feature/export", observations[0].GitBranch)

	linked := filepath.Join(t.TempDir(), "feature")
	linkedGit := filepath.Join(root, ".git", "worktrees", "feature")
	require.NoError(t, os.MkdirAll(linkedGit, 0o755))
	require.NoError(t, os.MkdirAll(linked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+linkedGit+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linkedGit, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linkedGit, "HEAD"), []byte("ref: refs/heads/feature/linked\n"), 0o644))
	linkedObs, ok := e.projectIdentityObservation(db.Session{ID: "linked", Project: "repo", Machine: "laptop", Agent: "gemini", Cwd: linked})
	require.True(t, ok)
	expectedLinked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	assert.Equal(t, export.WorktreeLinked, linkedObs.WorktreeRelationship)
	assert.Equal(t, "git@github.com:Org/Repo.git", linkedObs.GitRemote)
	written, _, failed, _ = e.WriteBatch([]PendingWrite{{Sess: parser.ParsedSession{
		ID: "linked", Project: "linked-repo", Machine: "laptop", Agent: parser.AgentGemini,
		Cwd: linked, StartCwd: linked, StartedAt: time.Now(),
	}}}, ModeDefault, true)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	linkedObservations, err := database.ListProjectIdentityObservations(t.Context(), []string{"linked-repo"})
	require.NoError(t, err)
	require.Len(t, linkedObservations, 1)
	assert.Equal(t, expectedRoot, linkedObservations[0].RepositoryPath)
	assert.Equal(t, expectedLinked, linkedObservations[0].WorktreeRootPath)
	assert.Equal(t, export.CheckoutBranch, linkedObservations[0].CheckoutState)
	assert.Equal(t, "feature/linked", linkedObservations[0].GitBranch)

	localSess, err := database.GetSession(t.Context(), "identity-local")
	require.NoError(t, err)
	require.NotNil(t, localSess)
	assert.Empty(t, localSess.GitBranch)

	linkedSess, err := database.GetSession(t.Context(), "linked")
	require.NoError(t, err)
	require.NotNil(t, linkedSess)
	assert.Equal(t, "feature/linked", linkedSess.GitBranch)
}

func TestProjectIdentityBulkWriteMappingPreservesParserProjectSnapshot(
	t *testing.T,
) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "feature-login")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	written, _, failed, _ := e.WriteBatch([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID:        "mapped-bulk-identity",
			Project:   "feature_login",
			Machine:   "laptop",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	}}, ModeBulk, true)
	require.Equal(t, 0, failed, "no session writes may fail")
	require.Equal(t, 1, written)

	session, err := database.GetSession(
		t.Context(), "mapped-bulk-identity",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-bulk-identity", snapshots[0].SessionID)
	assert.Equal(t, "feature_login", snapshots[0].Project)
	assert.Equal(t, cwd, snapshots[0].RootPath)
}

func TestProjectIdentityFullSessionWriteMappingPreservesParserProjectSnapshot(
	t *testing.T,
) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "feature-login")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	err = e.writeSessionFull(PendingWrite{
		Sess: parser.ParsedSession{
			ID:        "mapped-full-identity",
			Project:   "feature_login",
			Machine:   "laptop",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	})
	require.NoError(t, err, "writeSessionFull")

	session, err := database.GetSession(
		t.Context(), "mapped-full-identity",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-full-identity", snapshots[0].SessionID)
	assert.Equal(t, "feature_login", snapshots[0].Project)
	assert.Equal(t, cwd, snapshots[0].RootPath)
}

func TestProjectIdentityMappedWriteWithEmptyParserProjectOmitsSnapshot(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name string
		mode Mode
	}{
		{name: "ordinary", mode: ModeDefault},
		{name: "bulk", mode: ModeBulk},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			cwd := filepath.Join(root, "unclassified")
			_, err := database.CreateWorktreeProjectMapping(
				t.Context(),
				db.WorktreeProjectMapping{
					Machine:    "laptop",
					PathPrefix: root,
					Project:    "canonical-app",
					Enabled:    true,
				},
			)
			require.NoError(t, err, "CreateWorktreeProjectMapping")

			e := newTestWriter(t, database, &Writer{Machine: "laptop"})
			written, _, failed, _ := e.WriteBatch([]PendingWrite{{
				Sess: parser.ParsedSession{
					ID:        "mapped-empty-" + tt.name,
					Machine:   "laptop",
					Agent:     parser.AgentCodex,
					Cwd:       cwd,
					StartedAt: time.Now(),
				},
			}}, tt.mode, true)
			require.Equal(t, 0, failed, "no session writes may fail")
			require.Equal(t, 1, written)

			session, err := database.GetSession(
				t.Context(), "mapped-empty-"+tt.name,
			)
			require.NoError(t, err, "GetSession")
			require.NotNil(t, session)
			assert.Equal(t, "canonical_app", session.Project)

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{"canonical_app"},
			)
			require.NoError(t, err, "ListProjectIdentityObservations")
			require.Len(t, observations, 1)
			assert.Equal(t, "canonical_app", observations[0].Project)
			assert.Equal(t, cwd, observations[0].RootPath)

			snapshots, err := database.ListSessionProjectIdentitySnapshots(
				t.Context(),
			)
			require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
			assert.Empty(t, snapshots,
				"empty parser project must not become target-labelled evidence")
		})
	}
}

func TestProjectIdentityEmptySourceReparsePreservesExistingSnapshot(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name          string
		writePath     string
		sourceProject string
	}{
		{name: "ordinary", writePath: "ordinary", sourceProject: "feature_login"},
		{name: "full_session", writePath: "full", sourceProject: "feature_login"},
		{name: "bulk", writePath: "bulk", sourceProject: "feature_login"},
		{
			name:          "bulk_source_equals_target",
			writePath:     "bulk",
			sourceProject: "canonical_app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			cwd := filepath.Join(root, "feature-login")
			_, err := database.CreateWorktreeProjectMapping(
				t.Context(),
				db.WorktreeProjectMapping{
					Machine:    "laptop",
					PathPrefix: root,
					Project:    "canonical-app",
					Enabled:    true,
				},
			)
			require.NoError(t, err, "CreateWorktreeProjectMapping")

			e := newTestWriter(t, database, &Writer{Machine: "laptop"})
			write := func(project string) {
				t.Helper()
				pw := PendingWrite{Sess: parser.ParsedSession{
					ID:        "mapped-reparse-" + tt.name,
					Project:   project,
					Machine:   "laptop",
					Agent:     parser.AgentCodex,
					Cwd:       cwd,
					StartedAt: time.Now(),
				}}
				switch tt.writePath {
				case "ordinary":
					written, _, failed, _ := e.WriteBatch(
						[]PendingWrite{pw}, ModeDefault, true,
					)
					require.Equal(t, 0, failed, "ordinary write failures")
					require.Equal(t, 1, written, "ordinary writes")
				case "full":
					require.NoError(t, e.writeSessionFull(pw), "writeSessionFull")
				case "bulk":
					written, _, failed, _ := e.WriteBatch(
						[]PendingWrite{pw}, ModeBulk, true,
					)
					require.Equal(t, 0, failed, "bulk write failures")
					require.Equal(t, 1, written, "bulk writes")
				default:
					require.Fail(t, "unknown write path", tt.writePath)
				}
			}

			write(tt.sourceProject)
			write("")

			session, err := database.GetSession(
				t.Context(), "mapped-reparse-"+tt.name,
			)
			require.NoError(t, err, "GetSession")
			require.NotNil(t, session)
			assert.Equal(t, "canonical_app", session.Project)

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{"canonical_app"},
			)
			require.NoError(t, err, "ListProjectIdentityObservations")
			require.Len(t, observations, 1)
			assert.Equal(t, "canonical_app", observations[0].Project)
			assert.Equal(t, cwd, observations[0].RootPath)

			snapshots, err := database.ListSessionProjectIdentitySnapshots(
				t.Context(),
			)
			require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
			require.Len(t, snapshots, 1)
			assert.Equal(t, "mapped-reparse-"+tt.name, snapshots[0].SessionID)
			assert.Equal(t, tt.sourceProject, snapshots[0].Project)
			assert.Equal(t, cwd, snapshots[0].RootPath)
		})
	}
}

func TestProjectIdentityExplicitEmptyDeleteReinsertClearsNewFallback(
	t *testing.T,
) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "unclassified")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	pw := PendingWrite{Sess: parser.ParsedSession{
		ID:        "mapped-empty-reinsert",
		Machine:   "laptop",
		Agent:     parser.AgentCodex,
		Cwd:       cwd,
		StartedAt: time.Now(),
	}}
	write := func() {
		t.Helper()
		written, _, failed, _ := e.WriteBatch(
			[]PendingWrite{pw}, ModeDefault, true,
		)
		require.Equal(t, 0, failed, "ordinary write failures")
		require.Equal(t, 1, written, "ordinary writes")
	}

	write()
	deleted, err := database.DeleteParserExcludedSessions(t.Context(),
		[]string{"mapped-empty-reinsert"},
	)
	require.NoError(t, err, "DeleteParserExcludedSessions")
	require.Equal(t, 1, deleted)
	write()

	session, err := database.GetSession(
		t.Context(), "mapped-empty-reinsert",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	assert.Empty(t, snapshots,
		"reinsertion must remove the newly triggered mapped fallback")
}

func TestProjectIdentityObservationWriteDeduplicatesSameEngine(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	ctx := t.Context()
	session := db.Session{
		ID:        "identity-dedup",
		Project:   "dedup",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       root,
		StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}

	require.NoError(t, e.WriteProjectIdentityObservation(ctx, session))
	observations, err := database.ListProjectIdentityObservations(ctx, []string{"dedup"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	firstObservedAt := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	observations[0].ObservedAt = firstObservedAt
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx, observations[0]))
	require.NoError(t, e.WriteProjectIdentityObservation(ctx, session))
	observations, err = database.ListProjectIdentityObservations(ctx, []string{"dedup"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, firstObservedAt, observations[0].ObservedAt)
}

func TestProjectIdentityObservationKeepsTrailingSpaceInFolderName(t *testing.T) {
	t.Parallel()
	spaced := filepath.Join(t.TempDir(), "repo ")
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Mkdir(spaced, 0o755))
		var err error
		spaced, err = filepath.EvalSymlinks(spaced)
		require.NoError(t, err)
	}
	// Windows normalizes trailing spaces on disk, so exercise source spelling
	// without probing the filesystem there.
	e := newTestWriter(t, dbtest.OpenTestDB(t), &Writer{Machine: "laptop", DisableProjectDiscovery: runtime.GOOS == "windows"})
	obs, ok := e.projectIdentityObservation(db.Session{ID: "spaced", Project: "spaced", Machine: "laptop", Agent: "codex", Cwd: spaced})
	require.True(t, ok)
	assert.Equal(t, spaced, obs.RootPath)
}

func TestProjectIdentityObservationCachesLocalGitDiscovery(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	configPath := filepath.Join(root, ".git", "config")
	require.NoError(t, os.WriteFile(
		configPath,
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/cache.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.WriteProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-cache-a",
		Project:   "cache-a",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, e.WriteProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-cache-b",
		Project:   "cache-b",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))

	observations, err := database.ListProjectIdentityObservations(ctx, []string{"cache-b"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/cache.git", observations[0].GitRemote)
	assert.Equal(t, "github.com/acme/cache", observations[0].NormalizedRemote)
}

func TestProjectIdentitySnapshotsPreferParsedBranchesForSharedWorkingDirectory(
	t *testing.T,
) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/app.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "HEAD"),
		[]byte("ref: refs/heads/current-checkout\n"), 0o644,
	))
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	now := time.Now()

	written, _, failed, _ := e.WriteBatch([]PendingWrite{
		{Sess: parser.ParsedSession{
			ID: "branch-a", Project: "app", Machine: "laptop",
			Agent: parser.AgentCodex, Cwd: root, GitBranch: "historical-a",
			StartedAt: now,
		}},
		{Sess: parser.ParsedSession{
			ID: "branch-b", Project: "app", Machine: "laptop",
			Agent: parser.AgentCodex, Cwd: root, GitBranch: "historical-b",
			StartedAt: now.Add(time.Second),
		}},
	}, ModeDefault, true)
	require.Equal(t, 2, written)
	require.Equal(t, 0, failed)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	assert.Equal(t, "branch-a", snapshots[0].SessionID)
	assert.Equal(t, "historical-a", snapshots[0].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snapshots[0].CheckoutState)
	assert.Equal(t, "branch-b", snapshots[1].SessionID)
	assert.Equal(t, "historical-b", snapshots[1].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snapshots[1].CheckoutState)
}

func TestProjectIdentitySnapshotsDoNotCacheCheckoutHead(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/app.git\n"),
		0o644,
	))
	headPath := filepath.Join(root, ".git", "HEAD")
	require.NoError(t, os.WriteFile(
		headPath, []byte("ref: refs/heads/branch-a\n"), 0o644,
	))
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.WriteProjectIdentityObservation(ctx, db.Session{
		ID: "head-a", Project: "app-a", Machine: "laptop",
		Agent: "codex", Cwd: root,
	}))
	require.NoError(t, os.WriteFile(
		headPath, []byte("ref: refs/heads/branch-b\n"), 0o644,
	))
	require.NoError(t, e.WriteProjectIdentityObservation(ctx, db.Session{
		ID: "head-b", Project: "app-b", Machine: "laptop",
		Agent: "codex", Cwd: root,
	}))

	observations, err := database.ListProjectIdentityObservations(
		ctx, []string{"app-a", "app-b"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 2)
	branches := map[string]string{}
	for _, observation := range observations {
		branches[observation.Project] = observation.GitBranch
	}
	assert.Equal(t, "branch-a", branches["app-a"])
	assert.Equal(t, "branch-b", branches["app-b"])
}

// TestProjectIdentityObservationSkipsDiscoveryForRemoteMachine pins that
// local git discovery never probes the filesystem for a session recorded on
// another machine: the cwd names a path on that machine, so resolving it
// locally is wrong (and on macOS, stat'ing a remote /home/... cwd wakes the
// automounter — see CachedProjectIdentity). The cwd here is a real local git
// repo, so if discovery ran anyway the observation would carry its remote.
func TestProjectIdentityObservationSkipsDiscoveryForRemoteMachine(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/remote.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.WriteProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-remote-machine",
		Project:   "remote-proj",
		Machine:   "remote-linux",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))

	observations, err := database.ListProjectIdentityObservations(
		ctx, []string{"remote-proj"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"foreign-machine cwd must not be probed for a local git identity")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a locally resolved git root")
}

// TestProjectIdentityObservationSkipsProtectedGitdirTarget pins that a linked
// worktree in an unguarded directory whose .git file targets a gitdir inside
// a protected folder yields no git detail: reading commondir, config, or
// HEAD from that target would raise the consent prompt the cwd gate
// prevented. The worktree relationship stays unknown because classifying it
// requires the refused commondir read.
func TestProjectIdentityObservationSkipsProtectedGitdirTarget(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	mainGitDir := filepath.Join(home, "Documents", "main", ".git")
	worktreeGitDir := filepath.Join(mainGitDir, "worktrees", "wt")
	require.NoError(t, os.MkdirAll(worktreeGitDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktreeGitDir, "commondir"), []byte("../..\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainGitDir, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+worktreeGitDir+"\n"), 0o644,
	))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-gitdir", Project: "gitdir-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"gitdir-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected gitdir target must not be read for remotes")
	assert.Equal(t, export.WorktreeUnknown,
		observations[0].WorktreeRelationship,
		"classifying the worktree requires the refused commondir read")
}

// TestProjectIdentityObservationSkipsSymlinkedGitDir pins that a .git entry
// which is itself a symlink into a protected folder is refused before being
// read: the type probe would follow the link, and the HEAD and config reads
// under the returned git directory would traverse into the protected
// location. The link target is a real git directory with a branch and a
// remote, so a missing vet is caught by either leaking into the observation.
func TestProjectIdentityObservationSkipsSymlinkedGitDir(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	realGit := filepath.Join(home, "Documents", "main", ".git")
	require.NoError(t, os.MkdirAll(realGit, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(realGit, "HEAD"),
		[]byte("ref: refs/heads/docs-branch\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(realGit, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	repo := filepath.Join(home, "src", "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.Symlink(realGit, filepath.Join(repo, ".git")))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-symlinked-gitdir", Project: "gitlink-project",
			Machine: "current-machine", Agent: "codex", Cwd: repo,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"gitlink-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"config must not be read through a protected .git symlink")
	assert.Empty(t, observations[0].GitBranch,
		"HEAD must not be read through a protected .git symlink")
}

// TestProjectIdentityObservationSkipsProtectedCommonDir pins the second hop
// of the same leak: a gitfile target outside protected folders whose
// commondir points into one. The gitdir itself may be read, but the common
// directory's config must not be.
func TestProjectIdentityObservationSkipsProtectedCommonDir(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	protectedGit := filepath.Join(home, "Documents", "main", ".git")
	require.NoError(t, os.MkdirAll(protectedGit, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(protectedGit, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	gitDir := filepath.Join(home, "gitstore", "wt-git")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(gitDir, "commondir"), []byte(protectedGit+"\n"), 0o644,
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644,
	))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-commondir", Project: "commondir-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"commondir-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected common directory must not be read for remotes")
}

// TestProjectIdentityObservationSkipsSymlinkedMetadataFiles pins that the
// exact metadata-file paths are vetted before reading: HEAD, config, and
// commondir sit inside vetted directories, but as symlinks they can lead
// into a protected folder, and reading through one would raise the consent
// prompt every directory-level vet already prevented. Each protected target
// holds real git data, so a missing vet is caught by that data leaking into
// the observation.
func TestProjectIdentityObservationSkipsSymlinkedMetadataFiles(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	tests := []struct {
		name  string
		build func(t *testing.T, home, gitDir string)
		check func(t *testing.T, obs export.ProjectIdentityObservation)
	}{
		{
			name: "HEAD symlink",
			build: func(t *testing.T, home, gitDir string) {
				t.Helper()

				target := filepath.Join(home, "Documents", "head-target")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
				require.NoError(t, os.WriteFile(
					target, []byte("ref: refs/heads/leak-branch\n"), 0o644,
				))
				require.NoError(t, os.Symlink(
					target, filepath.Join(gitDir, "HEAD"),
				))
			},
			check: func(t *testing.T, obs export.ProjectIdentityObservation) {
				t.Helper()
				assert.Empty(t, obs.GitBranch,
					"HEAD must not be read through a protected symlink")
			},
		},
		{
			name: "config symlink",
			build: func(t *testing.T, home, gitDir string) {
				t.Helper()

				target := filepath.Join(home, "Documents", "config-target")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
				require.NoError(t, os.WriteFile(
					target,
					[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/leak.git\n"),
					0o644,
				))
				require.NoError(t, os.Symlink(
					target, filepath.Join(gitDir, "config"),
				))
			},
			check: func(t *testing.T, obs export.ProjectIdentityObservation) {
				t.Helper()
				assert.Empty(t, obs.GitRemote,
					"config must not be read through a protected symlink")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			home := t.TempDir()
			repo := filepath.Join(home, "src", "repo")
			gitDir := filepath.Join(repo, ".git")
			require.NoError(t, os.MkdirAll(gitDir, 0o755))
			tt.build(t, home, gitDir)
			writer := newTestWriter(t, database, &Writer{
				Machine: "current-machine",
			})
			writer.Goos = "darwin"
			writer.HomeDir = home

			project := "meta-" + strings.ReplaceAll(tt.name, " ", "-")
			require.NoError(t, writer.WriteProjectIdentityObservation(
				t.Context(), db.Session{
					ID: "identity-" + project, Project: project,
					Machine: "current-machine", Agent: "codex", Cwd: repo,
					StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
				},
			))

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{project},
			)
			require.NoError(t, err)
			require.Len(t, observations, 1)
			tt.check(t, observations[0])
		})
	}
}

// TestProjectIdentityObservationSkipsSymlinkedCommondirFile pins the same
// vet for the commondir file inside a linked worktree's gitdir: reading it
// through a protected symlink would both touch the protected folder and
// misclassify the worktree as linked.
func TestProjectIdentityObservationSkipsSymlinkedCommondirFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	gitStore := filepath.Join(home, "gitstore", "wt-git")
	require.NoError(t, os.MkdirAll(gitStore, 0o755))
	target := filepath.Join(home, "Documents", "commondir-target")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte("../..\n"), 0o644))
	require.NoError(t, os.Symlink(
		target, filepath.Join(gitStore, "commondir"),
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+gitStore+"\n"), 0o644,
	))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-commondir-link", Project: "commondir-link-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"commondir-link-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, export.WorktreeMain, observations[0].WorktreeRelationship,
		"an unread commondir must leave the gitdir classified as main")
}

// TestProjectIdentityObservationScansUnprotectedPath pins that the protected
// -path gate does not disturb the ordinary case: a cwd outside the guarded
// locations still gets full git identity with the default configuration.
func TestProjectIdentityObservationScansUnprotectedPath(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	root := filepath.Join(home, "src", "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/src.git\n"),
		0o644,
	))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-unprotected", Project: "unprotected-project",
			Machine: "current-machine", Agent: "codex", Cwd: root,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"unprotected-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/src.git",
		observations[0].GitRemote,
		"paths outside protected locations must still be discovered")
}

func TestProjectIdentityObservationDiscoversForLegacyLocalMachine(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/remote.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	writer := newTestWriter(t, database, &Writer{Machine: "current-machine"})

	require.NoError(t, writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-legacy-local", Project: "legacy-local-project",
			Machine: "local", Agent: "codex", Cwd: cwd,
			StartedAt: StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"legacy-local-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/remote.git",
		observations[0].GitRemote,
		"legacy local attribution must still discover local git identity")
	assert.Equal(t, "local", observations[0].Machine,
		"discovery must not rewrite persisted attribution")
}

func TestProjectIdentitySafeLocalAbsolutePathHandlesWindowsDriveRootsByOS(t *testing.T) {
	t.Parallel()
	wantWindowsDriveLocal := runtime.GOOS == "windows"
	assert.Equal(t, wantWindowsDriveLocal, SafeLocalAbsolutePath(`C:\repo`))
	assert.Equal(t, wantWindowsDriveLocal, SafeLocalAbsolutePath("C:/repo"))
	assert.False(t, SafeLocalAbsolutePath("host:/srv/repo"))
}

func TestProjectIdentityWriteBatchRejectsNonNativeWindowsDriveGitRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-Windows guard does not apply on Windows")
	}
	database := dbtest.OpenTestDB(t)
	base := t.TempDir()
	t.Chdir(base)
	root := "C:/repo"
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/windows.git\n"),
		0o644,
	))
	cwd := root + "/subdir"
	require.NoError(t, os.MkdirAll(cwd, 0o755))

	e := newTestWriter(t, database, &Writer{Machine: "windows-host"})
	written, _, failed, _ := e.WriteBatch([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID:        "identity-windows",
			Project:   "windows",
			Machine:   "windows-host",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	}}, ModeDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"windows"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "C:/repo/subdir", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemoteName)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].NormalizedRemote)
	assert.Equal(t, "root_path", observations[0].KeySource)
	assert.NotEmpty(t, observations[0].Key)
}

func TestProjectIdentityRemoteWriteSkipsLiveDiscovery(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := newTestWriter(t, database, &Writer{
		Machine:  "remote-host",
		IDPrefix: "remote-host~",
		PathRewriter: func(path string) string {
			return "remote-host:" + path
		},
	})
	written, _, failed, _ := e.WriteBatch([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID:        "identity-remote",
			Project:   "remote-project",
			Machine:   "remote-host",
			Agent:     parser.AgentCodex,
			Cwd:       "remote-host:/srv/app",
			StartedAt: time.Now(),
		},
	}}, ModeDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"remote-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "remote-host:/srv/app", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].NormalizedRemote)
	assert.Empty(t, observations[0].Key)
}

func TestProjectIdentityIncrementalAppendPersistsObservation(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/inc.git\n"),
		0o644,
	))

	e := newTestWriter(t, database, &Writer{Machine: "laptop"})
	start := time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:           "inc-identity",
		Project:      "inc",
		Machine:      "laptop",
		Agent:        "codex",
		Cwd:          root,
		StartedAt:    StrPtr(start.Format(time.RFC3339Nano)),
		MessageCount: 1,
	}))

	err := e.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "inc-identity",
		Project:   "inc",
		Machine:   "laptop",
		Cwd:       root,
		Msgs: []parser.ParsedMessage{{
			Role:      parser.RoleAssistant,
			Content:   "delta",
			Timestamp: start.Add(time.Minute),
			Ordinal:   1,
		}},
		MsgCount:     2,
		UserMsgCount: 1,
		FileSize:     100,
		FileMtime:    start.Add(time.Minute).UnixNano(),
	})
	require.NoError(t, err)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"inc"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/inc.git", observations[0].GitRemote)
	assert.Equal(t, "github.com/acme/inc", observations[0].NormalizedRemote)
}

func TestProjectIdentityIncrementalAppendUsesPersistedMappedProject(t *testing.T) {
	t.Parallel()
	const (
		sessionID     = "mapped-incremental"
		sourceProject = "source_project"
		targetProject = "target_project"
		machine       = "remote-example-host"
		root          = "/srv/custom-worktrees/sample-branch"
	)
	for _, tc := range []struct {
		name           string
		removeSnapshot bool
	}{
		{name: "absent snapshot", removeSnapshot: true},
		{name: "weak empty-key snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "incremental-identity.db")
			database, err := archivedb.Wrap(db.Open(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			recordedAt := time.Date(2026, 7, 16, 10, 0, 0, 0, time.UTC)
			require.NoError(t, database.UpsertSession(ctx, db.Session{
				ID: sessionID, Project: sourceProject, Machine: machine,
				Agent: "claude", Cwd: root, MessageCount: 1,
			}))
			if tc.removeSnapshot {
				raw, openErr := sql.Open("sqlite3", path)
				require.NoError(t, openErr)
				_, deleteErr := raw.ExecContext(ctx,
					`DELETE FROM session_project_identity_snapshots WHERE session_id = ?`,
					sessionID,
				)
				require.NoError(t, deleteErr)
				require.NoError(t, raw.Close())
			}
			_, err = database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
				Machine: machine, PathPrefix: "/srv/custom-worktrees",
				Layout: db.WorktreeMappingLayoutExplicit, Project: targetProject,
				Enabled: true,
			})
			require.NoError(t, err)

			e := newTestWriter(t, database, &Writer{Machine: machine})
			require.NoError(t, e.WriteIncremental(ctx, &IncrementalUpdate{
				SessionID: sessionID, Project: sourceProject,
				SourceProject: sourceProject, Machine: machine, Cwd: root,
				Msgs: []parser.ParsedMessage{{
					Role: parser.RoleAssistant, Content: "delta", Ordinal: 1,
				}},
				MsgCount: 2, UserMsgCount: 1,
				FileSize: 100, FileMtime: recordedAt.Add(time.Minute).UnixNano(),
			}))

			persisted, err := database.GetSession(ctx, sessionID)
			require.NoError(t, err)
			require.NotNil(t, persisted)
			assert.Equal(t, targetProject, persisted.Project)
			targetObservations, err := database.ListProjectIdentityObservations(
				ctx, []string{targetProject},
			)
			require.NoError(t, err)
			require.Len(t, targetObservations, 1)
			assert.Equal(t, root, targetObservations[0].RootPath)
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			assert.Equal(t, sourceProject, snapshots[0].Project,
				"new or upgraded snapshot must retain parser-time project evidence")
			assert.NotEmpty(t, snapshots[0].Key,
				"incremental evidence must create or upgrade the weak snapshot")
		})
	}
}

func TestProjectIdentityIncrementalRemoteAppendSkipsLiveDiscovery(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := newTestWriter(t, database, &Writer{
		Machine:  "remote-host",
		IDPrefix: "remote-host~",
		PathRewriter: func(path string) string {
			return "remote-host:" + path
		},
	})
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:           "remote-host~inc-remote-identity",
		Project:      "remote-inc",
		Machine:      "remote-host",
		Agent:        "codex",
		Cwd:          "remote-host:/srv/app",
		MessageCount: 1,
	}))

	err := e.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "remote-host~inc-remote-identity",
		Project:   "remote-inc",
		Machine:   "remote-host",
		Cwd:       "remote-host:/srv/app",
		Msgs: []parser.ParsedMessage{{
			Role:    parser.RoleAssistant,
			Content: "delta",
			Ordinal: 1,
		}},
		MsgCount:     2,
		UserMsgCount: 1,
		FileSize:     100,
		FileMtime:    time.Now().UnixNano(),
	})
	require.NoError(t, err)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"remote-inc"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "remote-host:/srv/app", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].Key)
}
