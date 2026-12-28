package sourcefile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/sourcedb"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudeIDFreshnessRejectsSourceMissingState(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	missingPath := filepath.Join(root, "missing.jsonl")
	userDeletedPath := filepath.Join(root, "user-deleted.jsonl")
	size := int64(4096)
	mtime := int64(1234)
	hash := "unchanged"
	for _, session := range []db.Session{
		{
			ID: "missing", Agent: string(parser.AgentClaude), Project: "project",
			Machine:  "local",
			FilePath: &missingPath, FileSize: &size, FileMtime: &mtime,
			FileHash: &hash, DataVersion: db.CurrentDataVersion(),
		},
		{
			ID: "user-deleted", Agent: string(parser.AgentClaude), Project: "project",
			Machine:  "local",
			FilePath: &userDeletedPath, FileSize: &size, FileMtime: &mtime,
			FileHash: &hash, DataVersion: db.CurrentDataVersion(),
		},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), session))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			session.ID, db.CurrentDataVersion(),
		))
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", []db.SessionSourcePath{{
			Agent: string(parser.AgentClaude), FilePath: missingPath,
		}},
	))
	changed, err := database.MarkSessionSourceMissing(
		t.Context(), "local", string(parser.AgentClaude), "missing", missingPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "user-deleted"))
	processor := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	info := fakeSnapshotInfo{fName: "restored.jsonl", fSize: size, fMtime: mtime}
	storedSize, storedMtime, ok := database.GetSessionFileInfo(t.Context(), "user-deleted")
	require.True(t, ok)
	require.Equal(t, size, storedSize)
	require.Equal(t, mtime, storedMtime)
	storedHash, ok := database.GetSessionFileHash(t.Context(), "user-deleted")
	require.True(t, ok)
	require.Equal(t, hash, storedHash)
	require.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), "user-deleted"))

	assert.False(t, processor.shouldSkipFileWithPrefix(t.Context(),
		"", "missing", info, hash,
	), "a byte-identical restored source must be reparsed")
	assert.True(t, processor.shouldSkipFileWithPrefix(t.Context(),
		"", "user-deleted", info, hash,
	), "ordinary user trash keeps the established freshness behavior")
}

func TestForceFullParseBypassesPersistedProviderFreshness(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.db#session-1")
	syncfixture.SeedActiveBaselineSource(t, database, parser.AgentWarp, "session-1", path)
	source := parser.SourceRef{
		Provider: parser.AgentWarp, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	started := time.Unix(1704067200, 0)
	provider := &syncfixture.StreamingProvider{
		Def:               parser.AgentDef{Type: parser.AgentWarp, FileBased: false},
		SourceFingerprint: parser.SourceFingerprint{Key: path, MTimeNS: 1},
		ParseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "session-1", Agent: parser.AgentWarp,
					Project: "project", Machine: "local",
					StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: path, Mtime: 1},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.StreamingFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	processor.ForceFullParse = true

	result := processor.Process(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: parser.AgentWarp,
		ProviderSource: &source, ProviderProcess: true,
	})

	require.NoError(t, result.Err)
	assert.Equal(t, int32(1), provider.ParseCalls.Load())
	assert.True(t, provider.ParseForce.Load())
	require.Len(t, result.Results, 1)
}

type storedHintScopeProvider struct {
	parser.ProviderBase
	container string
}

func (p *storedHintScopeProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	if req.Path != p.container {
		return nil
	}
	return []parser.StoredSourceHintScope{{
		Path: p.container, IncludeVirtualMembers: true,
	}}
}

func (*storedHintScopeProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func TestProviderForceReplaceRewritesResolvedMultiSessionHintScopes(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	container := filepath.Join(t.TempDir(), "archive")
	remoteContainer := "host:" + container
	for _, id := range []string{"remote-a", "remote-b"} {
		path := remoteContainer + "#" + id
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Agent: "scope-provider", Project: "project", Machine: "host",
			FilePath: &path,
		}))
	}
	provider := &storedHintScopeProvider{
		Def:       parser.AgentDef{Type: "scope-provider"},
		container: container,
	}
	processor := &Processor{
		Writer: &sessionwrite.Writer{
			DB:           database,
			PathRewriter: func(path string) string { return "host:" + path },
		},
	}

	ids, err := processor.providerSourceSessionIDsForForceReplace(
		t.Context(), provider, parser.SourceRef{
			Provider: "scope-provider", DisplayPath: container,
		},
	)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"remote-a", "remote-b"}, ids)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = processor.providerSourceSessionIDsForForceReplace(
		canceled, provider, parser.SourceRef{
			Provider: "scope-provider", DisplayPath: container,
		},
	)
	require.ErrorIs(t, err, context.Canceled)
}

// fakeFileInfo implements os.FileInfo for test use.
type fakeFileInfo struct {
	size  int64
	mtime int64 // UnixNano
}

func (f fakeFileInfo) Name() string { return "test" }

func (f fakeFileInfo) Size() int64 { return f.size }

func (f fakeFileInfo) Mode() os.FileMode { return 0 }

func (f fakeFileInfo) ModTime() time.Time {
	return time.Unix(0, f.mtime)
}

func (f fakeFileInfo) IsDir() bool { return false }

func (f fakeFileInfo) Sys() any { return nil }

func TestWriteBatchBulkDemotesFailedDeclaredMember(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		idPrefix string
	}{
		{name: "local"},
		{name: "remote prefixed", idPrefix: "m2_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			storedID := tc.idPrefix + "omnigent:failed"
			controlID := tc.idPrefix + "semantic:control"
			// Seed the session at the current data version, then fail its
			// update: the demotion must mark the stored row stale, not
			// leave it current.
			for id, agent := range map[string]parser.AgentType{
				storedID:  parser.AgentOmnigent,
				controlID: syncfixture.SemanticTestAgent,
			} {
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: id, Agent: string(agent),
					Project: "project-a", Machine: "local",
				}))
				require.NoError(t, database.SetSessionDataVersion(t.Context(),
					id, db.CurrentDataVersion(),
				))
			}
			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			defer raw.Close()
			_, err = raw.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_declared_member_bulk_session
				BEFORE INSERT ON sessions
				WHEN NEW.id IN ('%s', '%s')
				BEGIN
					SELECT RAISE(FAIL, 'injected bulk failure');
				END`, storedID, controlID))
			require.NoError(t, err)

			e := &Processor{Writer: &sessionwrite.Writer{DB: database, IDPrefix: tc.idPrefix}}
			container := filepath.Join(t.TempDir(), "chat.db")
			makeWrite := func(
				agent parser.AgentType, id string,
			) sessionwrite.PendingWrite {
				return sessionwrite.PendingWrite{
					Sess: parser.ParsedSession{
						ID:        id,
						Project:   "project-a",
						Machine:   "local",
						Agent:     agent,
						StartedAt: time.Unix(1_700_000_000, 0),
						File: parser.FileInfo{
							Path: parser.VirtualSourcePath(container, id),
						},
					},
				}
			}
			// Only the omnigent members carry the demote-on-failed-write
			// policy; the non-omnigent control keeps its stored freshness.
			outcome := e.Writer.WriteBatchBulkWithOutcome([]sessionwrite.PendingWrite{
				makeWrite(parser.AgentOmnigent, "omnigent:ok"),
				makeWrite(parser.AgentOmnigent, "omnigent:failed"),
				makeWrite(syncfixture.SemanticTestAgent, "semantic:control"),
			}, true)
			assert.Equal(t, 1, outcome.WrittenSessions)
			assert.Equal(t, 2, outcome.FailedSessions)
			assert.Less(t, database.GetSessionDataVersion(t.Context(), storedID),
				db.CurrentDataVersion(),
				"a failed member write must demote stored freshness so the "+
					"next container parse rewrites it")
			assert.Equal(t, db.CurrentDataVersion(),
				database.GetSessionDataVersion(t.Context(), controlID),
				"a failed member write without the declared policy must "+
					"keep its stored freshness")
		})
	}
}

// protectedPathIdentityRepo builds a git repo with an origin remote under
// <home>/Documents and returns the fake home plus the session cwd inside it.
func protectedPathIdentityRepo(t *testing.T) (home, cwd string) {
	t.Helper()

	home = t.TempDir()
	root := filepath.Join(home, "Documents", "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	cwd = filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	return home, cwd
}

// TestProjectIdentityObservationSkipsProtectedPathByDefault pins that a cwd
// inside a macOS TCC-protected location is never probed on disk. Probing it
// makes macOS raise a consent prompt for Documents during the first sync,
// which is what issue #1364 reported. The cwd here is a real git repo, so a
// discovered remote would prove the filesystem was read.
func TestProjectIdentityObservationSkipsProtectedPathByDefault(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	home, cwd := protectedPathIdentityRepo(t)
	processor := newTestProcessor(t, database, testConfig{Machine: "current-machine"})
	processor.Writer.Goos = "darwin"
	processor.Writer.HomeDir = home

	require.NoError(t, processor.Writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-skip", Project: "protected-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: sessionwrite.StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"protected-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected-location cwd must not be probed for a git identity")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a resolved git root")
}

// TestProjectIdentityObservationSkipsSymlinkedProtectedCwd pins that a cwd
// reaching a protected location only through a symlink is refused too: a
// lexical-only gate would pass it, and the discovery's own EvalSymlinks and
// git reads would then enter the protected folder.
func TestProjectIdentityObservationSkipsSymlinkedProtectedCwd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := dbtest.OpenTestDB(t)
	home, _ := protectedPathIdentityRepo(t)
	require.NoError(t, os.Symlink(
		filepath.Join(home, "Documents"), filepath.Join(home, "code"),
	))
	cwd := filepath.Join(home, "code", "proj", "subdir")
	processor := newTestProcessor(t, database, testConfig{Machine: "current-machine"})
	processor.Writer.Goos = "darwin"
	processor.Writer.HomeDir = home

	require.NoError(t, processor.Writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-symlink", Project: "symlinked-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: sessionwrite.StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"symlinked-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a cwd symlinked into a protected location must not be probed")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a resolved protected root")
}

// TestMayProbeLocalPathRefusesAutomountDespiteOptIn pins that
// scan_protected_paths lifts only the protected-folder restriction: an
// automounter-namespace path — named directly or reached through a symlink —
// stays refused, because consenting to macOS consent prompts is not
// consenting to waking automountd on every identity-cache miss.
func TestMayProbeLocalPathRefusesAutomountDespiteOptIn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	home := t.TempDir()
	require.NoError(t, os.Symlink("/home", filepath.Join(home, "tohome")))
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		Machine: "current-machine", ScanProtectedPaths: true,
	})
	processor.Writer.Goos = "darwin"
	processor.Writer.HomeDir = home

	assert.False(t, processor.Writer.MayProbeLocalPath("/home/user/repo"),
		"a literal automount path must stay refused under the opt-in")
	assert.False(t, processor.Writer.MayProbeLocalPath(
		filepath.Join(home, "tohome", "user", "repo"),
	), "a symlink into the automount namespace must stay refused too")
	assert.True(t, processor.Writer.MayProbeLocalPath(
		filepath.Join(home, "Documents", "proj"),
	), "the opt-in must still lift the protected-folder restriction")

	require.NoError(t, os.MkdirAll(filepath.Join(home, "Documents"), 0o755))
	require.NoError(t, os.Symlink(
		"/home/user", filepath.Join(home, "Documents", "hidden"),
	))
	assert.False(t, processor.Writer.MayProbeLocalPath(
		filepath.Join(home, "Documents", "hidden", "repo"),
	), "an automount target hidden behind a protected prefix stays refused")
}

// TestProjectIdentityObservationScansProtectedPathWhenOptedIn pins that
// scan_protected_paths restores full git identity for users who keep code in
// Documents and accept the macOS prompt.
func TestProjectIdentityObservationScansProtectedPathWhenOptedIn(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	home, cwd := protectedPathIdentityRepo(t)
	processor := newTestProcessor(t, database, testConfig{
		Machine: "current-machine", ScanProtectedPaths: true,
	})
	processor.Writer.Goos = "darwin"
	processor.Writer.HomeDir = home

	require.NoError(t, processor.Writer.WriteProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-optin", Project: "protected-optin-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: sessionwrite.StrPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"protected-optin-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/docs.git",
		observations[0].GitRemote,
		"opting in must restore git discovery inside protected locations")
}

func TestProjectIdentityIncrementalStatePreservesExplicitSourceProject(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		sourceProject string
	}{
		{name: "non-empty source", sourceProject: "parser_source"},
		{name: "explicit empty source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			path := filepath.Join(root, "session.jsonl")
			initial := []byte("initial-record\n")
			require.NoError(t, os.WriteFile(path, initial, 0o600))
			initialHash, err := ComputeFileHash(path)
			require.NoError(t, err)
			initialInfo, err := os.Stat(path)
			require.NoError(t, err)
			_, err = database.CreateWorktreeProjectMapping(
				ctx,
				db.WorktreeProjectMapping{
					Machine: "laptop", PathPrefix: root,
					Layout:  db.WorktreeMappingLayoutExplicit,
					Project: "mapped_target", Enabled: true,
				},
			)
			require.NoError(t, err)

			e := newTestProcessor(t, database, testConfig{Machine: "laptop"})
			written, _, failed, _ := e.Writer.WriteBatch(
				[]sessionwrite.PendingWrite{{
					Sess: parser.ParsedSession{
						ID: "incremental-source", Project: tc.sourceProject,
						Machine: "laptop", Agent: parser.AgentClaude,
						Cwd: root, StartedAt: initialInfo.ModTime(),
						FirstMessage: "initial", MessageCount: 1,
						File: parser.FileInfo{
							Path: path, Size: int64(len(initial)),
							Mtime: initialInfo.ModTime().UnixNano(), Hash: initialHash,
						},
					},
					Msgs: []parser.ParsedMessage{{
						Role: parser.RoleUser, Content: "initial", Ordinal: 0,
					}},
				}},
				sessionwrite.ModeDefault,
				true,
			)
			require.Equal(t, 0, failed)
			require.Equal(t, 1, written)
			incrementalInfo, found := database.GetSessionForIncremental(ctx,
				path, string(parser.AgentClaude),
			)
			require.True(t, found)
			assert.Equal(t, int64(len(initial)), incrementalInfo.FileSize)
			assert.Equal(t, 1, incrementalInfo.MsgCount)
			assert.Equal(t, db.CurrentDataVersion(),
				database.GetSessionDataVersion(ctx, "incremental-source"))

			appended := []byte("appended-record\n")
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.Write(appended)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			appendedInfo, err := os.Stat(path)
			require.NoError(t, err)

			result, ok := e.tryIncrementalJSONL(
				t.Context(),
				parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
				appendedInfo,
				appendedInfo.Size(),
				parser.AgentClaude,
				func(
					_ string,
					inc *db.IncrementalInfo,
				) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *parser.ParsedSessionTotal, *string, []byte, error) {
					return []parser.ParsedMessage{{
						Role: parser.RoleAssistant, Content: "appended",
						Ordinal: inc.NextOrdinal,
					}}, nil, nil, nil, appendedInfo.ModTime(), int64(len(appended)), nil, nil, nil, nil
				},
				nil, "", nil, "", false, false, nil,
			)
			require.True(t, ok)
			require.NotNil(t, result.Incremental)
			require.NoError(t, e.Writer.WriteIncremental(ctx, result.Incremental))

			persisted, err := database.GetSession(ctx, "incremental-source")
			require.NoError(t, err)
			require.NotNil(t, persisted)
			assert.Equal(t, "mapped_target", persisted.Project)
			observations, err := database.ListProjectIdentityObservations(
				ctx, []string{"mapped_target"},
			)
			require.NoError(t, err)
			require.Len(t, observations, 1)
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			if tc.sourceProject == "" {
				assert.Empty(t, snapshots,
					"incremental append must not fabricate mapped source evidence")
			} else {
				require.Len(t, snapshots, 1)
				assert.Equal(t, tc.sourceProject, snapshots[0].Project)
			}
		})
	}
}

func TestProjectIdentityLegacyMappedSnapshotReparsesBeforeIncrementalAppend(
	t *testing.T,
) {
	t.Parallel()
	const (
		legacyDataVersion = 67
		sessionID         = "legacy-mapped-snapshot"
		sourceProject     = "parser-source"
		targetProject     = "mapped-target"
		machine           = "laptop"
	)
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	initial := []byte("initial-record\n")
	require.NoError(t, os.WriteFile(path, initial, 0o600))
	initialInfo, err := os.Stat(path)
	require.NoError(t, err)
	_, err = database.CreateWorktreeProjectMapping(
		ctx,
		db.WorktreeProjectMapping{
			Machine: machine, PathPrefix: root,
			Layout:  db.WorktreeMappingLayoutExplicit,
			Project: targetProject, Enabled: true,
		},
	)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: sessionID, Project: targetProject, Machine: machine,
		Agent: "claude", Cwd: root, FirstMessage: sessionwrite.StrPtr("initial"),
		MessageCount: 1, UserMessageCount: 1,
		FilePath: sessionwrite.StrPtr(path), FileSize: sessionwrite.Int64Ptr(initialInfo.Size()),
		FileMtime: sessionwrite.Int64Ptr(initialInfo.ModTime().UnixNano()),
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		ctx,
		export.ProjectIdentityObservation{
			SessionID: sessionID, Project: targetProject,
			Machine: machine, RootPath: root,
		},
		targetProject,
	))
	require.Greater(t, db.CurrentDataVersion(), legacyDataVersion,
		"legacy target-labelled snapshots need a data-version upgrade")
	require.NoError(t, database.SetSessionDataVersion(ctx,
		sessionID, legacyDataVersion,
	))

	appended := []byte("appended-record\n")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	appendedInfo, err := os.Stat(path)
	require.NoError(t, err)

	e := newTestProcessor(t, database, testConfig{Machine: machine})
	parseCalled := false
	_, ok := e.tryIncrementalJSONL(
		t.Context(),
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		appendedInfo,
		appendedInfo.Size(),
		parser.AgentClaude,
		func(
			_ string,
			_ *db.IncrementalInfo,
		) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *parser.ParsedSessionTotal, *string, []byte, error) {
			parseCalled = true
			return nil, nil, nil, nil, time.Time{}, 0, nil, nil, nil, nil
		},
		nil, "", nil, "", false, false, nil,
	)
	assert.False(t, ok,
		"legacy snapshots must fall through to a source-aware full parse")
	assert.False(t, parseCalled,
		"stale source evidence must be rejected before incremental parsing")

	written, _, failed, _ := e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{{
			Sess: parser.ParsedSession{
				ID: sessionID, Project: sourceProject,
				Machine: machine, Agent: parser.AgentClaude,
				Cwd: root, FirstMessage: "initial", MessageCount: 2,
				UserMessageCount: 1,
				File: parser.FileInfo{
					Path: path, Size: appendedInfo.Size(),
					Mtime: appendedInfo.ModTime().UnixNano(),
				},
			},
			Msgs: []parser.ParsedMessage{
				{Role: parser.RoleUser, Content: "initial", Ordinal: 0},
				{Role: parser.RoleAssistant, Content: "appended", Ordinal: 1},
			},
		}},
		sessionwrite.ModeDefault,
		true,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, sourceProject, snapshots[0].Project,
		"the required full parse must replace fabricated mapped evidence")
}

func TestWriteBatchFailedReplacementKeepsSourceMissingSessionRetryable(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	path := filepath.Join(t.TempDir(), "session.json")
	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(content, hash string, mtime int64) sessionwrite.PendingWrite {
		return sessionwrite.PendingWrite{
			Sess: parser.ParsedSession{
				ID: "qwenpaw:retry-revival", Project: "default", Machine: "local",
				Agent: parser.AgentQwenPaw, StartedAt: ts, EndedAt: ts,
				MessageCount: 1,
				File: parser.FileInfo{
					Path: path, Size: int64(len(content)), Mtime: mtime, Hash: hash,
				},
			},
			Msgs: []parser.ParsedMessage{{
				Ordinal: 0, Role: parser.RoleUser, Content: content, Timestamp: ts,
			}},
		}
	}

	initial := mkWrite("old content", "old-hash", 1)
	written, _, failed, _ := e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{initial}, sessionwrite.ModeDefault, false,
	)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", []db.SessionSourcePath{{
			Agent: string(parser.AgentQwenPaw), FilePath: path,
		}},
	))
	changed, err := database.MarkSessionSourceMissing(
		t.Context(), "local", string(parser.AgentQwenPaw),
		"qwenpaw:retry-revival", path,
	)
	require.NoError(t, err)
	require.True(t, changed)

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_retry_revival_message
		BEFORE INSERT ON messages
		WHEN NEW.session_id = 'qwenpaw:retry-revival'
		BEGIN
			SELECT RAISE(FAIL, 'injected replacement failure');
		END;
	`)
	require.NoError(t, err)

	retry := mkWrite("new content", "new-hash", 2)
	written, _, failed, _ = e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{retry}, sessionwrite.ModeDefault, false,
	)
	assert.Zero(t, written)
	assert.Equal(t, 1, failed)
	active, err := database.GetSession(t.Context(), "qwenpaw:retry-revival")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a failed content replacement must not clear source-missing state")
	info := fakeSnapshotInfo{
		fName: filepath.Base(path), fSize: int64(len("new content")), fMtime: 2,
	}
	assert.False(t, e.shouldSkipFileWithPrefix(t.Context(),
		"", "qwenpaw:retry-revival", info, "new-hash",
	), "the failed replacement must remain eligible for an unchanged retry")

	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_retry_revival_message")
	require.NoError(t, err)
	written, _, failed, _ = e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{retry}, sessionwrite.ModeDefault, false,
	)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	active, err = database.GetSession(t.Context(), "qwenpaw:retry-revival")
	require.NoError(t, err)
	require.NotNil(t, active)
	messages, err := database.GetMessages(
		t.Context(), "qwenpaw:retry-revival", 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "new content", messages[0].Content)
}

// TestProcessAntigravityWALOnlyUpdateNotSkipped covers a live IDE
// session whose gen_metadata commits land in the SQLite WAL: the main
// .db file's size/mtime are unchanged, so the skip check must consult
// the sidecar set or the session never reparses.
func TestProcessAntigravityWALOnlyUpdateNotSkipped(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	ctx := t.Context()

	root := t.TempDir()
	e := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravity: {root},
		},
		Machine: "local",
	})

	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(
		convDir, "abcdabcd-1111-2222-3333-444455556666.db",
	)
	sqlDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx,
		`CREATE TABLE steps (idx integer, step_type integer, `+
			`step_payload blob, PRIMARY KEY (idx))`,
	)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// The Antigravity provider is provider-authoritative, so Process
	// routes through ProcessProviderFile. The provider resolves the source,
	// fingerprints (folding the WAL/SHM and sidecar set into the freshness
	// identity), and parses.
	file := parser.DiscoveredFile{
		Agent: parser.AgentAntigravity,
		Path:  dbPath,
	}

	res := e.Process(ctx, file)
	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.Len(t, res.Results, 1)

	pw := sessionwrite.PendingWrite{
		Sess:         res.Results[0].Session,
		Msgs:         res.Results[0].Messages,
		UsageEvents:  res.Results[0].UsageEvents,
		ForceReplace: res.ForceReplace,
	}
	written, _, failed, _ := e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{pw}, sessionwrite.ModeDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	// Record the skip-cache entry the collectAndBatch flow would write so the
	// next unchanged Process sees a cached, current fingerprint.
	if res.CacheSkip && res.Mtime != 0 && !res.NoCacheSkip {
		e.Writer.CacheSkip(res.SkipCacheKey(file.Path), res.Mtime)
	}

	res = e.Process(ctx, file)
	require.True(t, res.Skip, "unchanged session should skip")

	// WAL-only update: the main .db is untouched.
	walPath := dbPath + "-wal"
	require.NoError(t, os.WriteFile(walPath, []byte(strings.Repeat("w", 4096)), 0o644))
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	walTime := info.ModTime().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))

	res = e.Process(ctx, file)
	assert.False(t, res.Skip, "WAL-only update must trigger a reparse")
}

func TestProcessAntigravityBrainOnlyUpdateNotSkipped(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	ctx := t.Context()

	root := t.TempDir()
	e := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravity: {root},
		},
		Machine: "local",
	})

	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	id := "abcdabcd-1111-2222-3333-444455557777"
	dbPath := filepath.Join(convDir, id+".db")
	sqlDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx,
		`CREATE TABLE steps (idx integer, step_type integer, `+
			`step_payload blob, PRIMARY KEY (idx))`,
	)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// Provider-authoritative: the provider Fingerprint folds the brain
	// artifacts into the freshness identity, so a brain-only change busts the
	// skip cache and triggers a reparse.
	file := parser.DiscoveredFile{
		Agent: parser.AgentAntigravity,
		Path:  dbPath,
	}

	res := e.Process(ctx, file)
	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.Len(t, res.Results, 1)

	pw := sessionwrite.PendingWrite{
		Sess:         res.Results[0].Session,
		Msgs:         res.Results[0].Messages,
		UsageEvents:  res.Results[0].UsageEvents,
		ForceReplace: res.ForceReplace,
	}
	written, _, failed, _ := e.Writer.WriteBatch(
		[]sessionwrite.PendingWrite{pw}, sessionwrite.ModeDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	if res.CacheSkip && res.Mtime != 0 && !res.NoCacheSkip {
		e.Writer.CacheSkip(res.SkipCacheKey(file.Path), res.Mtime)
	}

	res = e.Process(ctx, file)
	require.True(t, res.Skip, "unchanged session should skip")

	// Brain-only update: the conversation DB files are untouched.
	brainDir := filepath.Join(root, "brain", id)
	require.NoError(t, os.MkdirAll(brainDir, 0o755))
	brainPath := filepath.Join(brainDir, "task.md")
	require.NoError(t, os.WriteFile(
		brainPath, []byte("brain artifact body"), 0o644,
	))
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	brainTime := info.ModTime().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(brainPath, brainTime, brainTime))

	res = e.Process(ctx, file)
	require.False(t, res.Skip,
		"brain-only update must trigger a reparse")
	require.Len(t, res.Results, 1)
	var found bool
	for _, m := range res.Results[0].Messages {
		if strings.Contains(m.Content, "brain artifact body") {
			found = true
		}
	}
	assert.True(t, found,
		"reparse must pick up the brain artifact message")
}

func TestShouldSkipFileWithIDPrefix(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)

	// Store a session with prefixed ID and file metadata.
	sess := db.Session{
		ID:       "host~abc-123",
		Project:  "test",
		Machine:  "host",
		Agent:    "claude",
		FilePath: sessionwrite.StrPtr("host:/remote/session.jsonl"),
		FileSize: sessionwrite.Int64Ptr(1024),
		FileMtime: sessionwrite.Int64Ptr(
			int64(1700000000000000000),
		),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	// data_version is no longer persisted by UpsertSession;
	// stamp it explicitly so the skip check sees a current
	// row.
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	// Engine with IDPrefix should find the session.
	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "host~",
		},
	}
	got := e.ShouldSkipFile(t.Context(),
		"abc-123",
		fakeFileInfo{size: 1024, mtime: 1700000000000000000},
	)
	assert.True(t, got, "shouldSkipFile should return true")

	// Engine WITHOUT IDPrefix should NOT find it.
	e2 := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	got2 := e2.ShouldSkipFile(t.Context(),
		"abc-123",
		fakeFileInfo{size: 1024, mtime: 1700000000000000000},
	)
	assert.False(t, got2, "shouldSkipFile without prefix should return false")
}

func TestShouldSkipCodexReparsesStaleProject(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "rollout-2026-06-21T18-59-38-abc.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "roborev_ci_28293_3831737461",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  sessionwrite.StrPtr("host:" + path),
		FileSize:  sessionwrite.Int64Ptr(info.Size()),
		FileMtime: sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "host~",
			PathRewriter: func(path string) string {
				return "host:" + path
			},
		},
	}

	assert.False(t, e.shouldSkipCodexFingerprint(t.Context(),
		parser.AgentCodex, path, parser.SourceFingerprint{
			Size:    info.Size(),
			MTimeNS: info.ModTime().UnixNano(),
		}, parser.ProviderSyncSemantics{}),
		"stale generated roborev CI projects must be reparsed")
}

func TestProcessFileSkipCacheReparsesStaleCodexProject(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "roborev_ci_28293_3831737461",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  sessionwrite.StrPtr("host:" + path),
		FileSize:  sessionwrite.Int64Ptr(info.Size()),
		FileMtime: sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB:        database,
			IDPrefix:  "host~",
			SkipCache: map[string]int64{path: info.ModTime().UnixNano()},
			PathRewriter: func(path string) string {
				return "host:" + path
			},
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})

	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:   parser.AgentCodex,
		Path:    path,
		Machine: "host",
	})
	t.Cleanup(res.ReleaseStaged)
	require.NoError(t, res.Err)
	require.False(t, res.Skip,
		"remote skip cache must not hide stale generated roborev CI projects")
	require.Len(t, res.Results, 1)
	assert.Equal(t, "agentsview", res.Results[0].Session.Project)
}

func TestProcessFileSkipCacheReparsesStaleCodexDataVersion(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/user/code/agentsview",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "agentsview",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  sessionwrite.StrPtr("host:" + path),
		FileSize:  sessionwrite.Int64Ptr(info.Size()),
		FileMtime: sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion()-1,
	))

	e := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB:        database,
			IDPrefix:  "host~",
			SkipCache: map[string]int64{path: info.ModTime().UnixNano()},
			PathRewriter: func(path string) string {
				return "host:" + path
			},
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})

	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	defer res.ReleaseStaged()
	defer res.RetentionLease.Release()
	require.NoError(t, res.Err)
	require.False(t, res.Skip,
		"skip cache must not hide stale parser data versions")
	require.Len(t, res.Results, 1)
}

func TestProcessCodexAppendedStaleProjectDoesFullReparse(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat initial codex fixture")

	sess := db.Session{
		ID:               "host~codex:abc",
		Project:          "roborev_ci_28293_3831737461",
		Machine:          "host",
		Agent:            "codex",
		FirstMessage:     sessionwrite.StrPtr("review this"),
		MessageCount:     1,
		UserMessageCount: 1,
		FilePath:         sessionwrite.StrPtr("host:" + path),
		FileSize:         sessionwrite.Int64Ptr(info.Size()),
		FileMtime:        sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      1,
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "host~codex:abc",
			Ordinal:   0,
			Role:      "user",
			Content:   "review this",
		},
	}))

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open codex fixture for append")
	_, err = f.WriteString(testjsonl.CodexMsgJSON(
		"assistant", "done", "2024-01-01T10:00:02Z",
	) + "\n")
	require.NoError(t, err, "append codex fixture")
	require.NoError(t, f.Close(), "close codex fixture")

	e := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "host~",
			PathRewriter: func(path string) string {
				return "host:" + path
			},
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})

	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	t.Cleanup(res.ReleaseStaged)
	require.NoError(t, res.Err)
	require.Nil(t, res.Incremental,
		"stale project metadata must force full parse even when file appended")
	require.Len(t, res.Results, 1)
	assert.Equal(t, "agentsview", res.Results[0].Session.Project)
}

func TestProcessCodexAppendedStaleProjectCarriesForceReplace(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "run command", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command",
			"call_cmd",
			map[string]any{"cmd": "go test"},
			"2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat initial codex fixture")

	sess := db.Session{
		ID:               "host~codex:abc",
		Project:          "roborev_ci_28293_3831737461",
		Machine:          "host",
		Agent:            "codex",
		FirstMessage:     sessionwrite.StrPtr("run command"),
		MessageCount:     2,
		UserMessageCount: 1,
		FilePath:         sessionwrite.StrPtr("host:" + path),
		FileSize:         sessionwrite.Int64Ptr(info.Size()),
		FileMtime:        sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      2,
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "host~codex:abc",
			Ordinal:   0,
			Role:      "user",
			Content:   "run command",
		},
		{
			SessionID: "host~codex:abc",
			Ordinal:   1,
			Role:      "assistant",
			ToolCalls: []db.ToolCall{
				{
					ToolUseID: "call_cmd",
					ToolName:  "exec_command",
					InputJSON: `{"cmd":"go test"}`,
				},
			},
		},
	}))

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open codex fixture for append")
	_, err = f.WriteString(testjsonl.CodexFunctionCallOutputJSON(
		"call_cmd", `{"status":"ok"}`, "2024-01-01T10:00:03Z",
	) + "\n")
	require.NoError(t, err, "append codex fixture")
	require.NoError(t, f.Close(), "close codex fixture")

	e := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "host~",
			PathRewriter: func(path string) string {
				return "host:" + path
			},
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})

	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	t.Cleanup(res.ReleaseStaged)
	require.NoError(t, res.Err)
	require.Nil(t, res.Incremental,
		"stale project metadata must force full parse even when file appended")
	require.Len(t, res.Results, 1)
	assert.Equal(t, "agentsview", res.Results[0].Session.Project)
	assert.True(t, res.ForceReplace,
		"fallback-triggering appended data must replace existing messages")
}

type incrementalRequestRecorder struct {
	parser.ProviderBase
	request parser.IncrementalRequest
}

func TestStampProviderFileIdentityPreservesProviderSnapshotIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("old snapshot\n"), 0o600))
	oldInfo, err := os.Stat(path)
	require.NoError(t, err)
	oldInode, oldDevice := filestat.Identity(path, oldInfo)

	replacementPath := path + ".replacement"
	require.NoError(t, os.WriteFile(replacementPath, []byte("new pathname\n"), 0o600))
	if runtime.GOOS == "windows" {
		require.NoError(t, os.Remove(path))
	}
	require.NoError(t, os.Rename(replacementPath, path))
	replacementInfo, err := os.Stat(path)
	require.NoError(t, err)
	replacementInode, replacementDevice := filestat.Identity(path, replacementInfo)

	// If the filesystem cannot provide identity, use a provider-owned token so
	// this still proves that an authoritative nonzero result is not erased
	// merely because a later path stat cannot supply an identity.
	authoritativeInode, authoritativeDevice := oldInode, oldDevice
	if authoritativeInode == 0 && authoritativeDevice == 0 {
		authoritativeInode, authoritativeDevice = 101, 202
	}

	provider := &incrementalRequestRecorder{
		Def: parser.AgentDef{Type: parser.AgentCodex},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			IncrementalAppend: parser.CapabilitySupported,
		}},
	}
	results := []parser.ParseResult{
		{Session: parser.ParsedSession{File: parser.FileInfo{
			Path: path, Inode: authoritativeInode, Device: authoritativeDevice,
		}}},
		{Session: parser.ParsedSession{File: parser.FileInfo{Path: path}}},
	}

	(&Processor{Writer: &sessionwrite.Writer{}}).stampProviderFileIdentity(
		provider,
		parser.SourceRef{Provider: parser.AgentCodex, DisplayPath: path},
		results,
	)

	assert.Equal(t, authoritativeInode, results[0].Session.File.Inode)
	assert.Equal(t, authoritativeDevice, results[0].Session.File.Device)
	assert.Equal(t, replacementInode, results[1].Session.File.Inode)
	assert.Equal(t, replacementDevice, results[1].Session.File.Device)
}

func TestProviderProcessCacheKeyCodexIncludesContentHash(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	file := parser.DiscoveredFile{Path: path, Agent: parser.AgentCodex}
	source := parser.SourceRef{
		Provider:       parser.AgentCodex,
		FingerprintKey: path,
	}

	first := ProviderProcessCacheKey(file, source, parser.SourceFingerprint{
		Key: path, Hash: "first-content-hash",
	}, parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	})
	second := ProviderProcessCacheKey(file, source, parser.SourceFingerprint{
		Key: path, Hash: "second-content-hash",
	}, parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	})

	assert.Equal(t, path+"?agent=codex?source_hash=first-content-hash", first)
	assert.Equal(t, path+"?agent=codex?source_hash=second-content-hash", second)
	assert.NotEqual(t, first, second,
		"same-stat content rewrites must not reuse a rowless skip entry")

	traex := ProviderProcessCacheKey(
		parser.DiscoveredFile{Path: path, Agent: parser.AgentTraeX},
		parser.SourceRef{Provider: parser.AgentTraeX, FingerprintKey: path},
		parser.SourceFingerprint{Key: path, Hash: "first-content-hash"},
		parser.ProviderSyncSemantics{FingerprintHashInCacheKey: true},
	)
	assert.NotEqual(t, first, traex,
		"agents sharing one source path must not share skip state")
}

func TestProviderProcessCacheKeyOmnigentContainerIncludesDataVersion(t *testing.T) {
	t.Parallel()
	container := filepath.Join(t.TempDir(), "chat.db")
	fingerprint := parser.SourceFingerprint{
		Key: container, Hash: "container-content-hash",
	}
	providerSemantics := parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	}

	containerKey := ProviderProcessCacheKey(
		parser.DiscoveredFile{Path: container, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: container,
			DisplayPath: container, FingerprintKey: container,
		},
		fingerprint, providerSemantics,
	)
	memberPath := parser.VirtualSourcePath(container, "conv")
	memberKey := ProviderProcessCacheKey(
		parser.DiscoveredFile{Path: memberPath, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: memberPath,
			DisplayPath: memberPath, FingerprintKey: memberPath,
		},
		parser.SourceFingerprint{Key: memberPath, Hash: "member-hash"},
		providerSemantics,
	)

	legacy := container + "?agent=omnigent?source_hash=container-content-hash"
	assert.Equal(t,
		legacy+"&data_version="+strconv.Itoa(db.AgentCacheDataVersion(parser.AgentOmnigent)),
		containerKey,
		"whole-container cache identity must include the cache data version",
	)
	assert.Equal(t,
		memberPath+"?agent=omnigent?source_hash=member-hash", memberKey,
		"virtual member cache identity must not carry a data-version suffix")
}

func (p *incrementalRequestRecorder) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, errors.New("unexpected full parse")
}

func (p *incrementalRequestRecorder) ParseIncremental(
	_ context.Context,
	req parser.IncrementalRequest,
) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	p.request = req
	return parser.IncrementalOutcome{
		SessionID:     req.SessionID,
		ConsumedBytes: 3,
	}, parser.IncrementalApplied, nil
}

func TestTryProviderIncrementalAppendPassesPersistedSessionID(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(
		root, "rollout-2024-01-01T00-00-00-abc.jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte("{}\n{}\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)

	const persistedID = "remote~codex:abc"
	_, hash, err := CodexResumeHash(path, 0, 3, nil)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               persistedID,
		Project:          "project",
		Machine:          "remote",
		Agent:            string(parser.AgentCodex),
		FirstMessage:     sessionwrite.StrPtr("hello"),
		MessageCount:     1,
		UserMessageCount: 1,
		FilePath:         sessionwrite.StrPtr(path),
		FileSize:         sessionwrite.Int64Ptr(3),
		FileHash:         &hash,
		FileMtime:        sessionwrite.Int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      1,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		persistedID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: persistedID,
		Ordinal:   0,
		Role:      "user",
		Content:   "hello",
	}}))

	provider := &incrementalRequestRecorder{
		Def: parser.AgentDef{
			Type:     parser.AgentCodex,
			IDPrefix: "codex:",
		},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			IncrementalAppend: parser.CapabilitySupported,
		}},
	}
	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "remote~",
		},
	}
	source := parser.SourceRef{
		Provider:       parser.AgentCodex,
		DisplayPath:    path,
		FingerprintKey: path,
	}
	result, applied := e.TryProviderIncrementalAppend(
		t.Context(),
		provider,
		source,
		parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path},
		parser.SourceFingerprint{
			Key:     path,
			Size:    info.Size(),
			MTimeNS: info.ModTime().UnixNano(),
		},
		nil, "", nil, nil,
	)

	require.True(t, applied)
	require.NotNil(t, result.Incremental)
	assert.Equal(t, persistedID, provider.request.SessionID,
		"provider continuation identity must come from the persisted row")
	assert.Equal(t, persistedID, result.Incremental.SessionID)
}

func TestShouldSkipByPathWithRewriter(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)

	// Store a session with rewritten file path.
	sess := db.Session{
		ID:       "host~codex:abc",
		Project:  "test",
		Machine:  "host",
		Agent:    "codex",
		FilePath: sessionwrite.StrPtr("host:/remote/codex/abc.jsonl"),
		FileSize: sessionwrite.Int64Ptr(2048),
		FileMtime: sessionwrite.Int64Ptr(
			int64(1700000000000000000),
		),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	rewriter := func(p string) string {
		return "host:" + p
	}

	// Engine with PathRewriter should find the session.
	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:           database,
			PathRewriter: rewriter,
		},
	}
	got := e.shouldSkipByPath(t.Context(),
		"/remote/codex/abc.jsonl",
		fakeFileInfo{size: 2048, mtime: 1700000000000000000},
	)
	assert.True(t, got, "shouldSkipByPath should return true")

	// Without rewriter, lookup misses.
	e2 := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	got2 := e2.shouldSkipByPath(t.Context(),
		"/remote/codex/abc.jsonl",
		fakeFileInfo{size: 2048, mtime: 1700000000000000000},
	)
	assert.False(t, got2, "shouldSkipByPath without rewriter should return false")
}

func TestOpenCodeLegacyArchiveLooksIncomplete(t *testing.T) {
	stored := []db.Message{
		{
			Ordinal:          1,
			Role:             "assistant",
			ContentLength:    100,
			HasOutputTokens:  true,
			OutputTokens:     200,
			HasContextTokens: true,
			ContextTokens:    400,
			ToolCalls:        []db.ToolCall{{ToolName: "Read"}},
			HasThinking:      true,
		},
	}

	t.Run("extra parsed messages still preserve incomplete prefix", func(t *testing.T) {
		parsed := []db.Message{
			{
				Ordinal:          1,
				Role:             "assistant",
				ContentLength:    50,
				HasOutputTokens:  false,
				HasContextTokens: false,
				ToolCalls:        nil,
				HasThinking:      false,
			},
			{
				Ordinal:       2,
				Role:          "assistant",
				ContentLength: 25,
			},
		}

		require.True(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"want incomplete archive detection")
	})

	t.Run("extra parsed messages with complete prefix do not preserve", func(t *testing.T) {
		parsed := []db.Message{
			{
				Ordinal:          1,
				Role:             "assistant",
				ContentLength:    100,
				HasOutputTokens:  true,
				OutputTokens:     200,
				HasContextTokens: true,
				ContextTokens:    400,
				ToolCalls:        []db.ToolCall{{ToolName: "Read"}},
				HasThinking:      true,
			},
			{
				Ordinal:       2,
				Role:          "assistant",
				ContentLength: 25,
			},
		}

		require.False(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"got incomplete archive detection, want false")
	})

	t.Run("stripped control bytes cannot pad parsed content", func(t *testing.T) {
		stored := []db.Message{
			{
				Ordinal:       1,
				Role:          "assistant",
				Content:       "complete archived content",
				ContentLength: len("complete archived content"),
			},
		}
		parsed := []db.Message{
			{
				Ordinal:       1,
				Role:          "assistant",
				Content:       "short" + strings.Repeat("\x00", 20),
				ContentLength: len("complete archived content"),
			},
		}

		require.True(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"want sanitized parsed content to preserve complete archive")
	})
}

func TestOpenCodeUsageOnlyArchiveLooksIncomplete(t *testing.T) {
	t.Parallel()
	t.Run("sparse stored ordinals detect a missing usage row", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{
			{Ordinal: 1, Role: "assistant", Model: "model-a"},
			{
				Ordinal: 3, Role: "assistant", Model: "model-a",
				TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
			},
		}
		parsed := []db.Message{
			{Ordinal: 0, Role: "user"},
			{Ordinal: 1, Role: "assistant", Model: "model-a"},
		}

		require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"a different row count cannot hide a missing stored ordinal")
	})

	t.Run("stored usage counters cannot regress", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{{
			Ordinal: 3, Role: "assistant", Model: "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}
		parsed := []db.Message{{
			Ordinal: 3, Role: "assistant", Model: "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":20}`),
		}}

		require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"a partial token payload cannot replace complete stored usage")
	})

	t.Run("stable source identity survives ordinal shifts", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{{
			Ordinal: 1, Role: "assistant", SourceUUID: "message-a",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}
		parsed := []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-a",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}

		require.False(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"the same complete source row may move when an earlier row disappears")
	})
}

func TestEngine_ProcessFileProviderDeletedSQLiteSourcesDoNotFail(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name  string
		agent parser.AgentType
		path  func(string) string
	}{
		{
			name:  "zed",
			agent: parser.AgentZed,
			path: func(root string) string {
				return filepath.Join(root, "threads", "threads.db")
			},
		},
		{
			name:  "shelley",
			agent: parser.AgentShelley,
			path: func(root string) string {
				return filepath.Join(root, ShelleyDBFile)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := dbtest.OpenTestDB(t)
			root := t.TempDir()
			processor := newTestProcessor(t, db, testConfig{
				AgentDirs: map[parser.AgentType][]string{
					tt.agent: {root},
				},
				Machine: "local",
			})
			dbPath := tt.path(root)
			require.NoFileExists(t, dbPath)

			res := processor.Process(t.Context(), parser.DiscoveredFile{
				Path:       dbPath,
				Agent:      tt.agent,
				ForceParse: true,
			})
			require.NoError(t, res.Err)
			assert.Empty(t, res.Results)
			assert.True(t, res.ForceReplace)
		})
	}
}

// codexRenameFixture is a seeded Codex session whose stored file_mtime is the
// folded index-mtime watermark, used to exercise title-rename detection in
// codexIndexSessionNameChanged.
type codexRenameFixture struct {
	e              *Processor
	path           string
	info           os.FileInfo
	effectiveMtime int64
	root           string
	uuid           string
}

// writeCodexIndexForTest writes the session_index.jsonl mapping uuid -> title
// at indexMtime, the file codexIndexSessionNameChanged's title check reads.
func writeCodexIndexForTest(
	t *testing.T, root, uuid, title string, indexMtime time.Time,
) string {
	t.Helper()
	idxPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	line := `{"id":"` + uuid + `","thread_name":"` + title + `"}` + "\n"
	require.NoError(t, os.WriteFile(idxPath, []byte(line), 0o600))
	require.NoError(t, os.Chtimes(idxPath, indexMtime, indexMtime))
	return idxPath
}

// seedCodexRenameCase stores a Codex session whose file_mtime watermark is the
// folded index mtime (the index is newer than the transcript). That is the
// exact shape where a later title-only rename whose index mtime lands at or
// below the watermark is invisible to an mtime comparison.
func seedCodexRenameCase(t *testing.T, database *archivedb.DB) codexRenameFixture {
	t.Helper()

	root := t.TempDir()
	const uuid = "11111111-2222-3333-4444-555555555555"
	sessDir := filepath.Join(root, "sessions", "2026", "06", "21")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	path := filepath.Join(sessDir, "rollout-2026-06-21T18-59-38-"+uuid+".jsonl")

	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "user", "2026-06-21T18:59:38Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2026-06-21T18:59:39Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	transcriptMtime := time.Unix(1_700_000_000, 0)
	require.NoError(t, os.Chtimes(path, transcriptMtime, transcriptMtime))
	origIndexMtime := transcriptMtime.Add(time.Hour)
	writeCodexIndexForTest(t, root, uuid, "Original Title", origIndexMtime)

	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")
	effectiveMtime := codex.CodexEffectiveMtime(path, info.ModTime().UnixNano())
	require.Equal(t, origIndexMtime.UnixNano(), effectiveMtime,
		"folded watermark should be the index mtime")

	sess := db.Session{
		ID:          "host~codex:" + uuid,
		Project:     "api",
		Machine:     "host",
		Agent:       "codex",
		SessionName: sessionwrite.StrPtr("Original Title"),
		FilePath:    sessionwrite.StrPtr("host:" + path),
		FileSize:    sessionwrite.Int64Ptr(info.Size()),
		FileMtime:   sessionwrite.Int64Ptr(effectiveMtime),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:       database,
			IDPrefix: "host~",
			PathRewriter: func(p string) string {
				return "host:" + p
			},
		},
	}
	return codexRenameFixture{
		e: e, path: path, info: info,
		effectiveMtime: effectiveMtime, root: root, uuid: uuid,
	}
}

// TestCodexIndexSessionNameChangedDetectsTitleRenameBelowStoredMtime pins the
// masking fix: a title-only rename whose folded index mtime is at or below the
// stored watermark is invisible to an mtime gate, so the skip decision instead
// consults codexIndexSessionNameChanged, which compares the live index title to
// the stored session_name directly. It must report a change for a renamed title
// while staying quiet for an unchanged one.
func TestCodexIndexSessionNameChangedDetectsTitleRenameBelowStoredMtime(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	f := seedCodexRenameCase(t, database)

	// Control: nothing changed -> no rename reported, so the caller may skip.
	assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
		"unchanged title must not report a change")

	// Title-only rename whose index mtime lands at or below the stored
	// watermark. The transcript bytes are untouched, so the mtime gate would
	// skip; the mtime-independent title check must catch the rename.
	writeCodexIndexForTest(t, f.root, f.uuid, "Renamed Title",
		time.Unix(0, f.effectiveMtime))
	renamedEff := codex.CodexEffectiveMtime(f.path, f.info.ModTime().UnixNano())
	require.LessOrEqual(t, renamedEff, f.effectiveMtime,
		"renamed index mtime must be at or below the stored watermark")
	require.Equal(t, "Renamed Title",
		codex.LookupCodexThreadName(f.path, f.uuid),
		"live index must report the renamed title")

	assert.True(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
		"title-only rename at or below stored watermark must report a change")
}

// TestCodexIndexSessionNameChangedIgnoresAbsentIndexEntry pins the reparse-loop
// fix: a stored title with no session_index.jsonl entry to compare against is
// not a rename signal. Modern Codex releases no longer write
// session_index.jsonl at all, so treating the absent index as "renamed to
// empty" made every titled session force a full re-parse on every sync,
// forever — the full parse preserves the stored title, so the check could
// never converge.
func TestCodexIndexSessionNameChangedIgnoresAbsentIndexEntry(t *testing.T) {
	t.Parallel()
	t.Run("index file removed", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		f := seedCodexRenameCase(t, database)
		idxPath := filepath.Join(f.root, parser.CodexSessionIndexFilename)
		require.NoError(t, os.Remove(idxPath))

		assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
			"a missing index must not report a stored title as renamed")
	})

	t.Run("index has no entry for this session", func(t *testing.T) {
		t.Parallel()
		database := dbtest.OpenTestDB(t)
		f := seedCodexRenameCase(t, database)
		writeCodexIndexForTest(t, f.root,
			"99999999-8888-7777-6666-555555555555", "Other Session",
			time.Unix(0, f.effectiveMtime))

		assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
			"an index without this session's entry must not report a rename")
	})
}

func TestCodexStoredNameDiffersPreservesMissingSemantics(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "codex:null-name", Project: "p", Machine: "host", Agent: "codex",
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "codex:stored-name", Project: "p", Machine: "host", Agent: "codex",
		SessionName: sessionwrite.StrPtr("Stored Title"),
	}))
	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}

	tests := []struct {
		name           string
		sessionID      string
		indexTitle     string
		missingDiffers bool
		want           bool
	}{
		{
			name: "direct refresh treats missing as changed", sessionID: "missing",
			missingDiffers: true, want: true,
		},
		{
			name: "index-only lookup ignores missing", sessionID: "missing",
			indexTitle: "New Title", want: false,
		},
		{
			name: "null name equals blank index title", sessionID: "codex:null-name",
			indexTitle: "  ", want: false,
		},
		{
			name: "stored name trims whitespace", sessionID: "codex:stored-name",
			indexTitle: " Stored Title ", want: false,
		},
		{
			name: "stored rename differs", sessionID: "codex:stored-name",
			indexTitle: "Renamed Title", want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, e.codexStoredNameDiffersBySessionID(
				t.Context(), tt.sessionID, tt.indexTitle, tt.missingDiffers,
			))
		})
	}
}

func TestOpenCodeUsageOnlyArchiveRejectsOrdinalReuse(t *testing.T) {
	t.Parallel()
	// A source that lost a message and gained a later one can present a new
	// row at the vanished ordinal with larger token counts. Identity comes
	// from the storage message ID, so the replacement does not match.
	stored := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_lost",
		Model:      "model-a",
		TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
	}}
	parsed := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_new",
		Model:      "model-a",
		TokenUsage: []byte(`{"input_tokens":500,"output_tokens":400}`),
	}}

	require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
		"a different message at the same ordinal cannot replace stored usage")
}

func TestOpenCodeUsageOnlyArchiveRejectsReplacedSubagentLink(t *testing.T) {
	t.Parallel()
	stored := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_a", Model: "model-a",
		ToolCalls: []db.ToolCall{{
			ToolName: "subagent", Category: "Task",
			ToolUseID: "call-1", SubagentSessionID: "child-1",
		}},
	}}
	parsed := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_a", Model: "model-a",
		ToolCalls: []db.ToolCall{{
			ToolName: "subagent", Category: "Task",
			ToolUseID: "call-2", SubagentSessionID: "child-2",
		}},
	}}

	require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
		"a same-count replacement cannot drop a retained delegation link")
}

func TestOpenCodeUsageOnlyPreservesModelWithoutTokens(t *testing.T) {
	t.Parallel()
	stored := []db.Message{{Role: "assistant", Ordinal: 0, SourceUUID: "message-a", Model: "model-a"}}
	parsed := []db.Message{{Role: "assistant", Ordinal: 0, SourceUUID: "message-a"}}
	assert.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored))
	parsed[0].Model = "model-b"
	assert.False(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored), "a complete model correction remains allowed")
}

func TestProviderStoredFreshnessDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                         string
		agent                        parser.AgentType
		mtime                        int64
		required, changedHash, stale bool
		project                      string
		want                         bool
		wantReads                    int32
	}{
		{name: "optional hash with matching stats", agent: parser.AgentVibe, mtime: 100, want: true},
		{name: "stat mismatch rejects before hash", agent: parser.AgentOpenCode, mtime: 200, required: true},
		{name: "required matching hash", agent: parser.AgentOpenCode, mtime: 100, required: true, want: true, wantReads: 1},
		{name: "required changed hash", agent: parser.AgentOpenCode, mtime: 100, required: true, changedHash: true, wantReads: 1},
		{name: "hash overrides shared stat", agent: parser.AgentHermes, mtime: 200, want: true, wantReads: 1},
		{name: "stale data version", agent: parser.AgentVibe, mtime: 100, stale: true},
		{name: "project needs reparse", agent: parser.AgentVibe, mtime: 100, project: "_home_user_app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			archive := dbtest.OpenTestDB(t)
			const path = "/data/source"
			stored := sourcedb.VirtualContainerMemberFreshness{Agent: string(tc.agent), Project: "app", MTimeNS: 100, Hash: "digest", DataVersion: db.CurrentDataVersion()}
			if tc.project != "" {
				stored.Project = tc.project
			}
			if tc.stale {
				stored.DataVersion = 0
			}
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `INSERT INTO sessions
					(id, project, agent, file_path, file_size, file_mtime, file_hash, data_version)
					VALUES ('session', ?, ?, ?, 0, ?, ?, ?)`, stored.Project, stored.Agent, path, stored.MTimeNS, stored.Hash, stored.DataVersion)
				return err
			}))
			reads := countSessionFileHashReads(t, archive)
			fp := parser.SourceFingerprint{MTimeNS: tc.mtime, Hash: "digest"}
			if tc.changedHash {
				fp.Hash = "changed"
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: archive}}
			unchanged := e.providerSourceUnchangedInDB(t.Context(), parser.SourceRef{Provider: tc.agent, DisplayPath: path}, fp,
				parser.ProviderSyncSemantics{FingerprintHashRequiredForFreshness: tc.required}, nil)
			assert.Equal(t, tc.want, unchanged)
			assert.Equal(t, tc.wantReads > 0, reads.Load() > 0,
				"whether the freshness check reads the stored hash")
		})
	}
}

// countSessionFileHashReads counts statement compilations that read
// sessions.file_hash. Serving readers cache prepared statements, so repeated
// executions of the same SQL count once: use it to tell whether a path reads
// the hash at all, not how many times it runs a query.
func countSessionFileHashReads(t *testing.T, archive *archivedb.DB) *atomic.Int32 {
	t.Helper()
	reads := &atomic.Int32{}
	reader := archive.Reader()
	conn, err := reader.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(interface {
			RegisterAuthorizer(func(int, string, string, string) int)
		}).RegisterAuthorizer(func(op int, table, column, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "sessions" && column == "file_hash" {
				reads.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	return reads
}
