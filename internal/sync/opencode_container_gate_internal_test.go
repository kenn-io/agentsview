package sync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/parser/sourceset"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

type reconciliationSourceStateTestProvider struct {
	parser.Provider
	source   parser.SourceRef
	state    parser.ReconciliationSourceState
	applied  parser.ReconciliationSourceState
	applyErr error
}

func (p *reconciliationSourceStateTestProvider) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentOpenCode}
}

func (p *reconciliationSourceStateTestProvider) SourceForReconciliation(
	context.Context, string, string,
) (parser.SourceRef, bool, error) {
	return p.source, true, nil
}

func (p *reconciliationSourceStateTestProvider) ReconciliationSourceState(
	context.Context, parser.SourceRef,
) (parser.ReconciliationSourceState, bool) {
	return p.state, true
}

func (p *reconciliationSourceStateTestProvider) SourcesForChangedPath(
	context.Context, parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return []parser.SourceRef{p.source}, nil
}

func (p *reconciliationSourceStateTestProvider) ApplyReconciliationSourceState(
	_ context.Context, _ *parser.SourceRef, state parser.ReconciliationSourceState,
) error {
	if p.applyErr != nil {
		return p.applyErr
	}
	p.applied = state
	return nil
}

func TestReconciliationCandidateCarriesStateAcrossSpool(t *testing.T) {
	t.Parallel()
	container, _ := syncfixture.NewContainerTestDB(t)
	root := filepath.Dir(container)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
	})
	t.Cleanup(engine.Close)

	source := parser.SourceRef{
		Provider:       parser.AgentOpenCode,
		DisplayPath:    container + "#ses_a",
		FingerprintKey: container + "#ses_a",
		Key:            container + "#ses_a",
	}
	state := parser.ReconciliationSourceState{
		Version: 1,
		Payload: []byte("full-discovery-state"),
	}
	discoveryProvider := &reconciliationSourceStateTestProvider{
		source: source,
		state:  state,
	}
	candidate, ok := engine.reconciliationCandidate(t.Context(),
		discoveryProvider, source, []string{root}, nil,
	)
	require.True(t, ok)

	spool, err := newReconciliationSpool(t.Context(), archive.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	require.NoError(t, spool.Add(t.Context(), candidate))
	page, err := spool.Page(t.Context(), reconciliationCursor{}, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)

	rehydrationProvider := &reconciliationSourceStateTestProvider{
		source: source,
	}
	files, _, err := engine.rehydrateReconciliationPage(
		t.Context(), page,
		map[parser.AgentType]parser.Provider{
			parser.AgentOpenCode: rehydrationProvider,
		},
		false,
	)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, state, rehydrationProvider.applied)
}

func TestReconciliationMalformedStateFallsBackToAuthoritativeSource(t *testing.T) {
	t.Parallel()
	source := parser.SourceRef{
		Provider:       parser.AgentOpenCode,
		DisplayPath:    "/data/opencode.db#ses_a",
		FingerprintKey: "/data/opencode.db#ses_a",
		Key:            "/data/opencode.db#ses_a",
	}
	provider := &reconciliationSourceStateTestProvider{
		source: source,
		state: parser.ReconciliationSourceState{
			Version: 1,
			Payload: []byte("malformed"),
		},
		applyErr: errors.New("invalid state"),
	}
	candidate := reconciliationCandidate{
		Provider:    parser.AgentOpenCode,
		Identity:    "ses_a",
		Path:        source.DisplayPath,
		SourceState: provider.state,
	}

	files, _, err := bareEngine(&Engine{}).rehydrateReconciliationPage(
		t.Context(), []reconciliationCandidate{candidate},
		map[parser.AgentType]parser.Provider{
			parser.AgentOpenCode: provider,
		},
		false,
	)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NotNil(t, files[0].ProviderSource)
	assert.Equal(t, source.DisplayPath, files[0].ProviderSource.DisplayPath)
	assert.Empty(t, provider.applied,
		"malformed optional state must not be applied")
}

func TestReconciliationStateFallsBackAfterContainerChanges(t *testing.T) {
	container, conn := syncfixture.NewContainerTestDB(t)
	source := parser.SourceRef{
		Provider:       parser.AgentOpenCode,
		DisplayPath:    container + "#ses_a",
		FingerprintKey: container + "#ses_a",
		Key:            container + "#ses_a",
	}
	provider := &reconciliationSourceStateTestProvider{
		source: source,
		state: parser.ReconciliationSourceState{
			Version: 1,
			Payload: []byte("discovery-state"),
		},
	}
	before, ok := parser.StatSQLiteContainerState(container)
	require.True(t, ok, "container state must be readable")
	engine := bareEngine(&Engine{})
	engine.files.BeginStreamingSQLiteContainerPass(
		map[string]parser.SQLiteContainerState{container: before},
	)

	origStat := sourcefile.StatSQLiteContainerState
	t.Cleanup(func() { sourcefile.StatSQLiteContainerState = origStat })
	statCalls := 0
	sourcefile.StatSQLiteContainerState = func(path string) (parser.SQLiteContainerState, bool) {
		state, ok := origStat(path)
		statCalls++
		if statCalls == 1 {
			_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('ses_a')")
			require.NoError(t, err, "change container after page refresh")
		}
		return state, ok
	}
	files, _, err := engine.rehydrateReconciliationPage(
		t.Context(), []reconciliationCandidate{{
			Provider:    parser.AgentOpenCode,
			Identity:    "ses_a",
			Path:        source.DisplayPath,
			SourceState: provider.state,
		}},
		map[parser.AgentType]parser.Provider{
			parser.AgentOpenCode: provider,
		},
		false,
	)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Empty(t, provider.applied,
		"stale discovery state must not be applied after container change")
}

// TestReconciliationShadowPromotionSurvivesContainerChange pins the capture
// check to the resolved source representation: a candidate promoted to its
// storage shadow does not depend on the SQLite container, so a container
// change mid-pass must not reject its state application into the
// path-matching fallback, which cannot match the promoted path.
func TestReconciliationShadowPromotionSurvivesContainerChange(t *testing.T) {
	t.Parallel()
	container, conn := syncfixture.NewContainerTestDB(t)
	shadowPath := filepath.Join(t.TempDir(), "ses_a.json")
	require.NoError(t, os.WriteFile(shadowPath, []byte("{}"), 0o600))
	source := parser.SourceRef{
		Provider:       parser.AgentOpenCode,
		DisplayPath:    shadowPath,
		FingerprintKey: shadowPath,
		Key:            shadowPath,
	}
	provider := &reconciliationSourceStateTestProvider{
		source: source,
		state: parser.ReconciliationSourceState{
			Version: 1,
			Payload: []byte("discovery-state"),
		},
	}
	before, ok := parser.StatSQLiteContainerState(container)
	require.True(t, ok, "container state must be readable")
	engine := bareEngine(&Engine{})
	engine.files.BeginStreamingSQLiteContainerPass(
		map[string]parser.SQLiteContainerState{container: before},
	)
	_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id) VALUES ('ses_a')")
	require.NoError(t, err, "change container before rehydration")

	files, _, err := engine.rehydrateReconciliationPage(
		t.Context(), []reconciliationCandidate{{
			Provider:    parser.AgentOpenCode,
			Identity:    "ses_a",
			Path:        container + "#ses_a",
			SourceState: provider.state,
		}},
		map[parser.AgentType]parser.Provider{
			parser.AgentOpenCode: provider,
		},
		false,
	)
	require.NoError(t, err,
		"a shadow-promoted candidate must survive a container change")
	require.Len(t, files, 1)
	require.NotNil(t, files[0].ProviderSource)
	assert.Equal(t, shadowPath, files[0].ProviderSource.DisplayPath,
		"the promoted storage shadow source must be kept")
}

// newCompositeContainerTestDB creates an OpenCode container whose schema
// carries the composite change-signal columns and session_id indexes, so
// watermark-only listings are supported.
func newCompositeContainerTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open container db")
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE project (
			id TEXT PRIMARY KEY,
			worktree TEXT NOT NULL,
			time_updated INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL,
			parent_id TEXT,
			title TEXT,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			data TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			data TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL DEFAULT 0
		);
		CREATE INDEX message_session_idx ON message (session_id);
		CREATE INDEX part_session_idx ON part (session_id);
	`)
	require.NoError(t, err, "create composite schema")
	return path, conn
}

// seedCoveredVirtualMember stores one virtual member whose stored freshness
// fully covers watermarkMS, stamped with the current data version as a
// completed parse would be (UpsertSession seeds data_version 0 by design).
func seedCoveredVirtualMember(
	t *testing.T, database *archivedb.DB, sessionID, virtualPath string,
	watermarkMS int64,
) {
	t.Helper()
	storedMtime := watermarkMS * 1_000_000
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Agent: "opencode", Project: "project",
		Machine: "local", FilePath: &virtualPath, FileMtime: &storedMtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sessionID, db.CurrentDataVersion(),
	))
}

// TestClassifyChangedPathWatermarkMergeRelistsOnStaleCapture pins the
// classification-time capture guard around the merged listing: while the
// container provably has not changed across the listing window, covered
// members are dropped during the stream and a fully covered container
// classifies to nothing; when every recapture differs from the pre-listing
// capture, the merge cannot be trusted and classification re-lists without
// stored authority, keeping every member for the per-file gates.
func TestClassifyChangedPathWatermarkMergeRelistsOnStaleCapture(t *testing.T) {
	dbPath, conn := newCompositeContainerTestDB(t)
	const base = int64(1779012000000)
	for _, id := range []string{"ses-1", "ses-2"} {
		_, err := conn.ExecContext(t.Context(),
			"INSERT INTO session (id, project_id, time_created, time_updated)"+
				" VALUES (?, 'proj', ?, ?)",
			id, base, base,
		)
		require.NoError(t, err, "insert session row")
	}

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {filepath.Dir(dbPath)},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	seedCoveredVirtualMember(t, database, "opencode:ses-1", dbPath+"#ses-1", base)
	seedCoveredVirtualMember(t, database, "opencode:ses-2", dbPath+"#ses-2", base)

	files, err := engine.classifyProviderChangedPath(t.Context(), dbPath)
	require.NoError(t, err)
	assert.Empty(t, files,
		"a fully covered container classifies to nothing under a live capture")

	// A capture that never repeats: the post-listing revalidation always
	// mismatches, so the merged listing must be discarded and re-listed
	// without stored authority.
	orig := sourcefile.StatSQLiteContainerState
	t.Cleanup(func() { sourcefile.StatSQLiteContainerState = orig })
	var drift int64
	sourcefile.StatSQLiteContainerState = func(
		path string,
	) (parser.SQLiteContainerState, bool) {
		state, ok := orig(path)
		drift++
		state.DBSize += drift
		return state, ok
	}

	files, err = engine.classifyProviderChangedPath(t.Context(), dbPath)
	require.NoError(t, err)
	assert.Len(t, files, 2,
		"a stale capture must keep every member for the per-file gates")
}

// TestDiscoveredFileWatermarkCutoffRequiresLiveCapture pins cutoff
// filtering's trust in carried session-row watermarks: the carried value may
// decide the incremental cutoff only while the pass's container capture is
// live. A child-only commit landing during discovery leaves the session-row
// watermark behind the live composite; if the stale carried value were
// trusted after the recapture invalidated the pass, the file would fall
// below the cutoff and be dropped before full fingerprinting ever saw the
// update. Without a live capture the effective mtime must resolve the live
// composite instead.
func TestDiscoveredFileWatermarkCutoffRequiresLiveCapture(t *testing.T) {
	t.Parallel()
	dbPath, conn := newCompositeContainerTestDB(t)
	const sessionRow = int64(1779012000000)
	const childWrite = int64(1779012500000)
	_, err := conn.ExecContext(t.Context(),
		"INSERT INTO session (id, project_id, time_created, time_updated)"+
			" VALUES ('ses-1', 'proj', ?, ?)",
		sessionRow, sessionRow,
	)
	require.NoError(t, err, "insert session row")
	_, err = conn.ExecContext(t.Context(),
		"INSERT INTO message (id, session_id, data, time_created, time_updated)"+
			" VALUES ('msg-1', 'ses-1', '{}', ?, ?)",
		childWrite, childWrite,
	)
	require.NoError(t, err, "insert message row")

	root := filepath.Dir(dbPath)
	provider, ok := providers.New(
		parser.AgentOpenCode,
		parser.ProviderConfig{Roots: []string{root}, Machine: "local"},
	)
	require.True(t, ok)
	sources, err := provider.SourcesForChangedPath(
		t.Context(), parser.ChangedPathRequest{
			Path: dbPath, WatchRoot: root, AllowWatermarkOnlySources: true,
		},
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	carried, watermarkOnly := opencode.SourceWatermarkOnlyMTimeNS(sources[0])
	require.True(t, watermarkOnly)
	require.Equal(t, sessionRow*1_000_000, carried,
		"the carried watermark must be the session row alone")

	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	file := parser.DiscoveredFile{
		Agent:           parser.AgentOpenCode,
		Path:            sources[0].DisplayPath,
		ProviderSource:  &sources[0],
		ProviderProcess: true,
	}

	// No live capture: the stale carried watermark cannot decide the
	// cutoff, so the live composite (dominated by the child write) decides.
	mtime, err := engine.discoveredFileEffectiveMtime(t.Context(), file)
	require.NoError(t, err)
	assert.Equal(t, childWrite*1_000_000, mtime,
		"without a live capture the effective mtime is the live composite")

	// With a live, matching capture the carried watermark is trusted.
	pre, ok := sourcefile.StatSQLiteContainerState(dbPath)
	require.True(t, ok)
	engine.files.BeginSQLiteContainerPass(
		[]parser.DiscoveredFile{file},
		map[string]parser.SQLiteContainerState{dbPath: pre},
	)
	mtime, err = engine.discoveredFileEffectiveMtime(t.Context(), file)
	require.NoError(t, err)
	assert.Equal(t, carried, mtime,
		"a live capture lets the carried watermark decide the cutoff")
}

func TestCaptureSQLiteContainerStatesScopesChangedPathToImpactedContainer(t *testing.T) {
	firstDB, _ := syncfixture.NewContainerTestDB(t)
	secondDB, _ := syncfixture.NewContainerTestDB(t)
	engine := withTestSources(bareEngine(&Engine{}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {
				filepath.Dir(firstDB),
				filepath.Dir(secondDB),
			},
		},
	})

	origStat := sourcefile.StatSQLiteContainerState
	t.Cleanup(func() { sourcefile.StatSQLiteContainerState = origStat })
	var statPaths []string
	sourcefile.StatSQLiteContainerState = func(dbPath string) (parser.SQLiteContainerState, bool) {
		statPaths = append(statPaths, filepath.Clean(dbPath))
		return parser.StatSQLiteContainerState(dbPath)
	}

	states := engine.captureSQLiteContainerStates([]string{firstDB + "-wal"})
	require.Contains(t, states, firstDB)
	require.NotContains(t, states, secondDB)
	assert.Equal(t, []string{filepath.Clean(firstDB)}, statPaths)
	for _, agent := range sourcefile.OpenCodeFamilySQLiteAgents {
		t.Run(string(agent), func(t *testing.T) {
			path := firstDB
			if agent != parser.AgentOpenCode {
				path = filepath.Join(t.TempDir(), sourcefile.OpenCodeFormatDBName(agent))
				data, err := os.ReadFile(firstDB)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, data, 0o600))
				engine.writer.Sources().AgentDirs[agent] = []string{filepath.Dir(path)}
			}
			outside := filepath.Join(t.TempDir(), sourcefile.OpenCodeFormatDBName(agent))
			statPaths = nil
			states := engine.captureSQLiteContainerStates([]string{path + "#ses-1", path + "#ses-2", outside + "#ses-1"})
			require.Len(t, states, 1)
			require.Contains(t, states, path)
			assert.Equal(t, []string{filepath.Clean(path)}, statPaths)
		})
	}
}

func TestOpenCodeEphemeralVerificationIsLocal(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		t.Run(strconv.FormatBool(seeded), func(t *testing.T) {
			path, _ := seededCompositeContainerTestDB(t)
			archive := openTestDB(t)
			if seeded {
				state, ok := parser.StatSQLiteContainerState(path)
				require.True(t, ok)
				syncfixture.WriteSyncState(t, archive, sourcefile.SqliteContainerSyncStatePrefix+path, sourcefile.SqliteContainerVerification{Version: 1, State: state, VerifiedAt: time.Now()})
			}
			raw, err := archive.GetSyncState(t.Context(), sourcefile.SqliteContainerSyncStatePrefix+path)
			require.NoError(t, err)
			e := NewEngine(t.Context(), archive, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(path)}},
				Machine:   "local", Ephemeral: true,
			})
			t.Cleanup(e.Close)
			scans := opencode.OpenCodeContainerChildScans()
			stats := e.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted)
			assert.Equal(t, 1, stats.Synced)
			assert.Greater(t, opencode.OpenCodeContainerChildScans(), scans, "ephemeral discovery must not restore durable trust")
			after, err := archive.GetSyncState(t.Context(), sourcefile.SqliteContainerSyncStatePrefix+path)
			require.NoError(t, err)
			assert.Equal(t, raw, after, "ephemeral verification must leave durable state untouched")
		})
	}
}

// Cutoff recovery requires a full digest listing and existing verification history.
func TestOpenCodeDigestListingForm(t *testing.T) {
	now := time.Unix(1000, 0)
	origNow := sourcefile.OpenCodeContainerDigestVerifyNow
	t.Cleanup(func() { sourcefile.OpenCodeContainerDigestVerifyNow = origNow })
	sourcefile.OpenCodeContainerDigestVerifyNow = func() time.Time { return now }

	// The exemption must match discovery's listing form: an expired stamp
	// alone must not exempt a container whose pass listed watermark-only, as
	// when the interval boundary falls between discovery and the cutoff
	// filter — that pass has no digest findings to process.
	t.Run("lapsed exemption requires the digest listing", func(t *testing.T) {
		dbPath, _ := syncfixture.NewContainerTestDB(t)
		state, ok := parser.StatSQLiteContainerState(dbPath)
		require.True(t, ok, "container state must be readable")
		file := parser.DiscoveredFile{
			Agent: parser.AgentOpenCode, Path: dbPath + "#ses-1",
		}
		e := bareEngine(&Engine{files: sourcefile.Processor{
			DigestVerifiedAt: map[string]time.Time{
				dbPath: now.Add(-2 * sourcefile.OpenCodeContainerDigestVerifyInterval),
			},
		}})
		e.files.BeginSQLiteContainerPass(
			[]parser.DiscoveredFile{file},
			map[string]parser.SQLiteContainerState{dbPath: state},
		)
		assert.Empty(t,
			e.files.LapsedDigestVerificationContainers([]parser.DiscoveredFile{file}),
			"a watermark-listed pass must not exempt an expired stamp")

		e.files.ContainerPass.FullDigestListed[dbPath] = true
		assert.Equal(t, map[string]bool{dbPath: true},
			e.files.LapsedDigestVerificationContainers([]parser.DiscoveredFile{file}),
			"a digest-listed pass exempts the expired stamp")
	})

	t.Run("interleaved quick-sync groups span pages", func(t *testing.T) {
		pageSize := sourceset.StoredMemberFreshnessPageSize
		t.Cleanup(func() { sourceset.StoredMemberFreshnessPageSize = pageSize })
		sourceset.StoredMemberFreshnessPageSize = 2
		archive := openTestDB(t)
		root := t.TempDir()
		states := make(map[string]parser.SQLiteContainerState)
		var files []parser.DiscoveredFile
		require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
			for i := range 3 {
				for _, agent := range []parser.AgentType{parser.AgentOpenCode, parser.AgentMiMoCode} {
					container := filepath.Join(root, sourcefile.OpenCodeFormatDBName(agent))
					states[container] = parser.SQLiteContainerState{DBInode: 1, DBDevice: 1}
					path := fmt.Sprintf("%s#ses-%04d", container, i)
					source := parser.SourceRef{Provider: agent, DisplayPath: path}
					files = append(files, parser.DiscoveredFile{Agent: agent, Path: path, ProviderSource: &source})
					if _, err := tx.ExecContext(t.Context(), `INSERT INTO sessions (id, agent, project, file_path, deleted_at)
						VALUES (?, ?, 'project', ?, '2026-01-01T00:00:00Z')`, fmt.Sprintf("%s:%d", agent, i), agent, path); err != nil {
						return err
					}
				}
			}
			return nil
		}))
		originalStat := sourcefile.StatSQLiteContainerState
		sourcefile.StatSQLiteContainerState = func(path string) (parser.SQLiteContainerState, bool) {
			state, ok := states[path]
			return state, ok
		}
		t.Cleanup(func() { sourcefile.StatSQLiteContainerState = originalStat })
		e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: archive}, files: sourcefile.Processor{DigestVerifiedAt: make(map[string]time.Time)}})
		e.files.BeginSQLiteContainerPass(files, states)
		for container := range states {
			e.files.DigestVerifiedAt[container] = now.Add(-sourcefile.OpenCodeContainerDigestVerifyInterval)
			e.files.ContainerPass.FullDigestListed[container] = true
		}
		pages := archive.VirtualContainerMemberFreshnessPages()
		assert.Empty(t, e.filterQuickSyncFiles(t.Context(), files, now))
		assert.Equal(t, int64(4), archive.VirtualContainerMemberFreshnessPages()-pages,
			"each container/agent group reads two pages once")

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		assert.Len(t, e.filterQuickSyncFiles(canceled, files, now), len(files),
			"unreadable stored freshness leaves every due member for workers")
	})
}

func TestOpenCodeRestartedQuickSyncReconcilesAtOriginalDeadline(t *testing.T) {
	for _, recovery := range []string{"no failure", "same engine", "fresh engine", "no native identity"} {
		t.Run(recovery, func(t *testing.T) {
			dbPath, conn := seededCompositeContainerTestDB(t)
			if recovery == "no native identity" {
				originalStat := sourcefile.StatSQLiteContainerState
				sourcefile.StatSQLiteContainerState = func(path string) (parser.SQLiteContainerState, bool) {
					state, ok := originalStat(path)
					state.DBDevice = 0
					return state, ok
				}
				t.Cleanup(func() { sourcefile.StatSQLiteContainerState = originalStat })
			}
			archive := openTestDB(t)
			factory, ok := providers.FactoryByType(parser.AgentOpenCode)
			require.True(t, ok)
			failing := &failingDBBackedProvider{
				Def: parser.AgentDef{Type: parser.AgentClaude, DisplayName: "Claude", FileBased: true},
				err: errors.New("provider discovery unavailable"),
			}
			otherRoot := t.TempDir()
			newEngine := func() *Engine {
				engine := NewEngine(t.Context(), archive, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(dbPath)}, parser.AgentClaude: {otherRoot}}, Machine: "local",
					ProviderFactories:      []parser.ProviderFactory{factory, failingDBBackedFactory{provider: failing}},
					ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative},
				})
				t.Cleanup(engine.Close)
				return engine
			}
			verifiedAt := time.UnixMilli(1779100000000)
			now := verifiedAt
			originalNow := sourcefile.OpenCodeContainerDigestVerifyNow
			sourcefile.OpenCodeContainerDigestVerifyNow = func() time.Time { return now }
			t.Cleanup(func() { sourcefile.OpenCodeContainerDigestVerifyNow = originalNow })
			initial := newEngine()
			require.Equal(t, 1, initial.SyncAll(t.Context(), nil).Synced)
			childUpdated := verifiedAt.Add(30 * time.Second).UnixMilli()
			if recovery == "no native identity" {
				childUpdated = 1779012500001
				now = verifiedAt.Add(30 * time.Second)
				require.NoError(t, initial.SyncPathsContext(t.Context(), []string{dbPath + "#ses-1"}))
				record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+dbPath)
				require.True(t, found)
				assert.True(t, verifiedAt.Equal(record.VerifiedAt), "partial work preserves verification age")
			}
			_, err := conn.ExecContext(t.Context(),
				`UPDATE part SET data = replace(data, 'original', 'modified'), time_updated = ?`,
				childUpdated)
			require.NoError(t, err)
			if recovery == "no native identity" {
				record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+dbPath)
				assert.True(t, found, "complete checks retain history without native identity")
				assert.Zero(t, record.State)
				engine := initial
				for pass := range 2 {
					if pass == 1 {
						_, err := conn.ExecContext(t.Context(), `UPDATE part SET data=replace(data, 'modified', 'repaired'), time_updated=time_updated+1`)
						require.NoError(t, err)
						engine = newEngine()
					}
					now = verifiedAt.Add(time.Duration(pass+1) * time.Minute)
					scans := opencode.OpenCodeContainerChildScans()
					require.Equal(t, 1, engine.SyncAllSince(t.Context(), now.Add(-10*time.Second), nil).Synced)
					assert.Equal(t, int64(1), opencode.OpenCodeContainerChildScans()-scans)
					record, found = syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+dbPath)
					require.True(t, found)
					assert.Zero(t, record.State)
					assert.True(t, now.Equal(record.VerifiedAt))
				}
				matches, err := archive.SearchSession(t.Context(), "opencode:ses-1", "repaired")
				require.NoError(t, err)
				assert.Len(t, matches, 2)
				return
			}
			previousStart, lastVerified := verifiedAt, verifiedAt
			var failedEngine *Engine
			recovered := false
			for minute := 1; minute <= 6; minute++ {
				now = verifiedAt.Add(time.Duration(minute) * time.Minute)
				engine := newEngine()
				if recovery == "same engine" && failedEngine != nil {
					engine = failedEngine
				}
				if minute == 2 && recovery != "no failure" {
					failing.failOnCall = failing.calls.Load() + 1
					failedEngine = engine
				}
				scans := opencode.OpenCodeContainerChildScans()
				stats := engine.SyncAllSince(t.Context(), previousStart.Add(-10*time.Second), nil)
				record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+dbPath)
				require.True(t, found, "discovery failure preserves verification history")
				if minute == 2 && recovery != "no failure" {
					require.False(t, stats.ProcessingComplete())
					assert.Equal(t, parser.SQLiteContainerState{}, record.State)
				} else {
					require.True(t, stats.ProcessingComplete())
					due := !recovered && (minute == 5 || (minute == 3 && recovery != "no failure"))
					if due {
						require.Equal(t, 1, stats.Synced, "complete verification bypasses the advanced cutoff")
						assert.Equal(t, int64(1), opencode.OpenCodeContainerChildScans()-scans)
						lastVerified, recovered = now, true
					} else {
						require.Zero(t, stats.Synced)
						assert.Zero(t, opencode.OpenCodeContainerChildScans()-scans, "successful verification ends pending complete checks")
					}
				}
				assert.True(t, lastVerified.Equal(record.VerifiedAt), "only successful complete checks renew verification")
				previousStart = now
			}
			matches, err := archive.SearchSession(t.Context(), "opencode:ses-1", "modified")
			require.NoError(t, err)
			assert.Len(t, matches, 2)
		})
	}
}

func TestOpenCodeCheckpointedChildEditReconcilesAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		streamed, matchingMarkers, exact bool
	}{
		{"full/matching markers", false, true, false},
		{"streamed/matching markers", true, true, false},
		{"exact member/advanced markers", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, conn := seededCompositeContainerTestDB(t)
			_, err := conn.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; PRAGMA wal_checkpoint(TRUNCATE)")
			require.NoError(t, err)
			recordedSecond := time.Unix(1700000000, 0)
			require.NoError(t, os.Chtimes(dbPath, recordedSecond, recordedSecond))
			before, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok)
			archive := openTestDB(t)
			newEngine := func() *Engine {
				engine := NewEngine(t.Context(), archive, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(dbPath)}}, Machine: "local",
				})
				t.Cleanup(engine.Close)
				return engine
			}
			origNow := sourcefile.OpenCodeContainerDigestVerifyNow
			t.Cleanup(func() { sourcefile.OpenCodeContainerDigestVerifyNow = origNow })
			verifiedAt := time.Unix(1000, 0)
			now := verifiedAt
			sourcefile.OpenCodeContainerDigestVerifyNow = func() time.Time { return now }
			require.Equal(t, 1, newEngine().SyncAll(t.Context(), nil).Synced)
			_, err = conn.ExecContext(t.Context(), `UPDATE part SET data = replace(data, 'original', 'modified'), time_updated = time_updated+1`)
			require.NoError(t, err)
			if tc.matchingMarkers {
				_, err = conn.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
				require.NoError(t, err)
				require.NoError(t, os.Chtimes(dbPath, recordedSecond, recordedSecond))
			}
			after, ok := parser.StatSQLiteContainerState(dbPath)
			require.True(t, ok)
			if tc.matchingMarkers {
				require.Equal(t, before, after, "same-size checkpointed WAL edits can preserve every captured marker")
			} else {
				require.NotEqual(t, before, after, "ordinary child writes change container markers")
			}
			now = verifiedAt.Add(time.Minute)
			recent := newEngine()
			scans := opencode.OpenCodeContainerChildScans()
			if tc.streamed {
				require.NoError(t, recent.ReconcileWatchRoots(t.Context(), []string{filepath.Dir(dbPath)}, false))
				require.Zero(t, recent.LastSyncStats().Synced)
			} else {
				require.Zero(t, recent.SyncAll(t.Context(), nil).Synced)
			}
			matches, err := archive.SearchSession(t.Context(), "opencode:ses-1", "modified")
			require.NoError(t, err)
			assert.Empty(t, matches, "child-only edits wait for the original verification deadline")
			assert.Zero(t, opencode.OpenCodeContainerChildScans()-scans)
			if tc.exact {
				record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+dbPath)
				require.True(t, found)
				require.Equal(t, after, record.State)
				require.True(t, verifiedAt.Equal(record.VerifiedAt))
			}
			now = verifiedAt.Add(sourcefile.OpenCodeContainerDigestVerifyInterval)
			due := newEngine()
			scans = opencode.OpenCodeContainerChildScans()
			lookups := opencode.OpenCodeSessionChildLookups()
			if tc.exact {
				require.NoError(t, due.SyncPathsContext(t.Context(), []string{dbPath + "#ses-1"}))
				assert.Equal(t, 1, due.LastSyncStats().Synced)
			} else if tc.streamed {
				require.NoError(t, due.ReconcileWatchRoots(t.Context(), []string{filepath.Dir(dbPath)}, false))
				assert.Equal(t, 1, due.LastSyncStats().Synced)
			} else {
				assert.Equal(t, 1, due.SyncAll(t.Context(), nil).Synced)
			}
			if tc.exact {
				assert.Zero(t, opencode.OpenCodeContainerChildScans()-scans)
				assert.Equal(t, int64(1), opencode.OpenCodeSessionChildLookups()-lookups)
			} else {
				assert.Equal(t, int64(1), opencode.OpenCodeContainerChildScans()-scans)
			}
			messages, err := archive.GetAllMessages(t.Context(), "opencode:ses-1")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "modified prompt", messages[0].Content)
			assert.Equal(t, "modified answer", messages[1].Content)
			matches, err = archive.SearchSession(t.Context(), "opencode:ses-1", "modified")
			require.NoError(t, err)
			assert.Len(t, matches, 2)
		})
	}
}

func seededCompositeContainerTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dbPath, conn := newCompositeContainerTestDB(t)
	_, err := conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree, time_updated)
		VALUES ('proj', '/home/user/code/app', 1779012000000);
		INSERT INTO session
			(id, project_id, time_created, time_updated)
		VALUES ('ses-1', 'proj', 1779012000000, 1779099999000);
		INSERT INTO message
			(id, session_id, data, time_created, time_updated)
		VALUES
			('msg-user', 'ses-1', '{"role":"user"}', 1779012000000, 1779012500000),
			('msg-assistant', 'ses-1', '{"role":"assistant"}', 1779012000001, 1779012500001);
		INSERT INTO part
			(id, session_id, message_id, data, time_created, time_updated)
		VALUES
			('part-user', 'ses-1', 'msg-user',
			 '{"type":"text","text":"original prompt"}',
			 1779012000000, 1779012500000),
			('part-assistant', 'ses-1', 'msg-assistant',
			 '{"type":"text","text":"original answer"}',
			 1779012000001, 1779012500001)
	`)
	require.NoError(t, err, "seed composite container")

	return dbPath, conn
}

type openCodeMemberFailureFactory struct {
	parser.ProviderFactory
	calls       *atomic.Int32
	blockedPath *string
}

func (f openCodeMemberFailureFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return openCodeMemberFailureProvider{failureFingerprintProvider{Provider: f.ProviderFactory.NewProvider(cfg), calls: f.calls}, f.blockedPath}
}

type openCodeMemberFailureProvider struct {
	failureFingerprintProvider
	blockedPath *string
}

func (p openCodeMemberFailureProvider) SourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	if req.Path == *p.blockedPath {
		return nil, errors.New("container classification failed")
	}
	return p.Provider.SourcesForChangedPath(ctx, req)
}

func TestOpenCodePartialVerificationRejectsRollbackAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"partial", "cutoff", "single session"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			path, conn := seededCompositeContainerTestDB(t)
			_, err := conn.ExecContext(t.Context(), `INSERT INTO session SELECT 'ses-2', project_id, parent_id, title, time_created, time_updated FROM session;
				INSERT INTO message SELECT 'msg-2', 'ses-2', data, time_created, time_updated FROM message WHERE id='msg-user';
				INSERT INTO part SELECT 'part-2', 'ses-2', 'msg-2', data, time_created, time_updated FROM part WHERE id='part-user'`)
			require.NoError(t, err)
			archive := openTestDB(t)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(path)}}, Machine: "local"}
			engine := NewEngine(t.Context(), archive, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
			original, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+path)
			require.True(t, found)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `UPDATE session SET time_updated=time_updated+1000 WHERE id='ses-1'; UPDATE part SET data=replace(data, 'original', 'modified'), time_updated=time_updated+1 WHERE session_id='ses-1'`)
			require.NoError(t, err)
			switch mode {
			case "partial":
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path + "#ses-1"}))
			case "single session":
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "opencode:ses-1"))
			default:
				stats := engine.SyncAllSince(t.Context(), time.UnixMilli(1779099999500), nil)
				require.True(t, stats.ProcessingComplete())
			}
			messages, err := archive.GetAllMessages(t.Context(), "opencode:ses-1")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Equal(t, "modified prompt", messages[0].Content)
			advanced, ok := parser.StatSQLiteContainerState(path)
			require.True(t, ok)
			require.Greater(t, advanced.DBChangeCounter, original.State.DBChangeCounter)
			record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+path)
			require.True(t, found)
			assert.Equal(t, original.State, record.State, "partial work cannot authorize skipping untouched members")
			assert.True(t, original.VerifiedAt.Equal(record.VerifiedAt))
			require.NoError(t, conn.Close())
			require.NoError(t, os.WriteFile(path, before, 0o600))
			restored, ok := parser.StatSQLiteContainerState(path)
			require.True(t, ok)
			require.Equal(t, advanced.DBInode, restored.DBInode)
			require.Less(t, restored.DBChangeCounter, advanced.DBChangeCounter)
			restarted := NewEngine(t.Context(), archive, cfg)
			t.Cleanup(restarted.Close)
			require.Equal(t, 1, restarted.SyncAllSince(t.Context(), time.Now(), nil).Synced)
			messages, err = archive.GetAllMessages(t.Context(), "opencode:ses-1")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "original prompt", messages[0].Content)
		})
	}
}

func (p openCodeMemberFailureProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if req.Source.DisplayPath == *p.blockedPath {
		var data any
		err := json.Unmarshal([]byte("!"), &data)
		return parser.ParseOutcome{}, fmt.Errorf("decode %s: %w", req.Source.DisplayPath, err)
	}
	return p.Provider.Parse(ctx, req)
}

func TestOpenCodePartialPassConsumesVerification(t *testing.T) {
	for _, mode := range []string{"failed first partial pass", "preparation write fails", "initial capture fails", "planned virtual member", "classification failure", "restarted classification failure", "single session failure", "single session preparation write fails"} {
		t.Run(mode, func(t *testing.T) {
			preparationFails := mode == "preparation write fails" || mode == "single session preparation write fails"
			classificationFails := mode == "classification failure" || mode == "restarted classification failure"
			path, conn := seededCompositeContainerTestDB(t)
			archive := openTestDB(t)
			factory, ok := providers.FactoryByType(parser.AgentOpenCode)
			require.True(t, ok)
			var calls atomic.Int32
			blockedPath := ""
			cfg := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(path)}}, Machine: "local",
				ProviderFactories: []parser.ProviderFactory{openCodeMemberFailureFactory{factory, &calls, &blockedPath}},
			}
			first := NewEngine(t.Context(), archive, cfg)
			t.Cleanup(first.Close)
			require.Equal(t, 1, first.SyncAll(t.Context(), nil).Synced)
			original, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+path)
			require.True(t, found)
			if !classificationFails {
				_, err := conn.ExecContext(t.Context(), `UPDATE session SET time_updated=time_updated+1; UPDATE part SET data=replace(data, 'original', 'modified'), time_updated=time_updated+1 WHERE id='part-user'`)
				require.NoError(t, err)
			}
			if preparationFails {
				raw, err := sql.Open("sqlite3", archive.Path())
				require.NoError(t, err)
				t.Cleanup(func() { raw.Close() })
				_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER block_consumption BEFORE UPDATE ON pg_sync_state BEGIN SELECT RAISE(ABORT, 'blocked authority consumption'); END`)
				require.NoError(t, err)
			}
			blockedPath = path + "#ses-1"
			if classificationFails {
				blockedPath = path
			}
			fresh := NewEngine(t.Context(), archive, cfg)
			t.Cleanup(fresh.Close)
			calls.Store(0)
			if mode == "initial capture fails" {
				originalStat := sourcefile.StatSQLiteContainerState
				failed := false
				sourcefile.StatSQLiteContainerState = func(p string) (parser.SQLiteContainerState, bool) {
					if p == path && !failed {
						failed = true
						return parser.SQLiteContainerState{}, false
					}
					return originalStat(p)
				}
				t.Cleanup(func() { sourcefile.StatSQLiteContainerState = originalStat })
			}
			if mode == "planned virtual member" {
				provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{filepath.Dir(path)}})
				source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: blockedPath})
				require.NoError(t, err)
				require.True(t, found)
				_, err = fresh.SyncChangedPathPlanWithOptionsContext(t.Context(), ChangedPathPlan{Files: []parser.DiscoveredFile{{
					Agent: parser.AgentOpenCode, Path: blockedPath, ProviderSource: &source, ProviderProcess: true,
				}}}, ChangedPathSyncOptions{}, nil)
				require.Error(t, err)
			} else if strings.HasPrefix(mode, "single session") {
				require.Error(t, fresh.SyncSingleSessionContext(t.Context(), "opencode:ses-1"))
			} else {
				changed := path
				require.Error(t, fresh.SyncPathsContext(t.Context(), []string{changed}))
			}
			record, found := syncfixture.ReadSyncState[sourcefile.SqliteContainerVerification](t, archive, sourcefile.SqliteContainerSyncStatePrefix+path)
			require.True(t, found)
			assert.True(t, original.VerifiedAt.Equal(record.VerifiedAt))
			if preparationFails {
				assert.Zero(t, calls.Load(), "preparation failure aborts before worker fingerprinting")
				assert.Equal(t, original.State, record.State)
				return
			}
			assert.Equal(t, parser.SQLiteContainerState{}, record.State, "first partial failure cannot leave durable authority")
			if classificationFails {
				assert.Zero(t, fresh.LastSync(), "a failed classification is not a completed sync")
				_, err := conn.ExecContext(t.Context(), `UPDATE part SET data=replace(data, 'original', 'repaired'), time_updated=time_updated+1`)
				require.NoError(t, err)
				blockedPath = ""
				if mode == "restarted classification failure" {
					fresh = NewEngine(t.Context(), archive, cfg)
					t.Cleanup(fresh.Close)
				}
				require.Equal(t, 1, fresh.SyncAllSince(t.Context(), time.Now(), nil).Synced)
				matches, err := archive.SearchSession(t.Context(), "opencode:ses-1", "repaired")
				require.NoError(t, err)
				assert.Len(t, matches, 2)
			}
		})
	}
}

func TestOpenCodeFailedContainerRetriesOnlyUnresolvedMembers(t *testing.T) {
	path, conn := seededCompositeContainerTestDB(t)
	_, err := conn.ExecContext(t.Context(), `
        WITH RECURSIVE copies(n) AS (VALUES(2) UNION ALL SELECT n+1 FROM copies WHERE n<33)
        INSERT INTO session (id, project_id, time_created, time_updated)
        SELECT 'ses-'||n, project_id, time_created, time_updated FROM session, copies WHERE id='ses-1';
        INSERT INTO message (id, session_id, data, time_created, time_updated)
        SELECT 'msg-'||id, id, '{"role":"user"}', time_created, time_updated FROM session WHERE id!='ses-1';
        INSERT INTO part (id, session_id, message_id, data, time_created, time_updated)
        SELECT 'part-'||id, session_id, id, '{"type":"text","text":"original prompt"}', time_created, time_updated FROM message WHERE session_id!='ses-1'
    `)
	require.NoError(t, err)
	archive := openTestDB(t)
	factory, ok := providers.FactoryByType(parser.AgentOpenCode)
	require.True(t, ok)
	var calls atomic.Int32
	blockedPath := ""
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(path)}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{openCodeMemberFailureFactory{factory, &calls, &blockedPath}},
	})
	t.Cleanup(engine.Close)
	originalNow := sourcefile.OpenCodeContainerDigestVerifyNow
	now := time.UnixMilli(1779100000000)
	sourcefile.OpenCodeContainerDigestVerifyNow = func() time.Time { return now }
	t.Cleanup(func() { sourcefile.OpenCodeContainerDigestVerifyNow = originalNow })
	require.Equal(t, 33, engine.SyncAll(t.Context(), nil).Synced)
	_, err = conn.ExecContext(t.Context(), `UPDATE part SET time_updated=time_updated+1 WHERE id='part-user'; UPDATE part SET data=replace(data, 'original', 'modified'), time_updated=time_updated+1 WHERE session_id='ses-2'`)
	require.NoError(t, err)
	blockedPath = path + "#ses-1"
	now = now.Add(sourcefile.OpenCodeContainerDigestVerifyInterval)
	calls.Store(0)
	first := engine.SyncAllSince(t.Context(), now.Add(-10*time.Second), nil)
	assert.False(t, first.ProcessingComplete())
	require.Equal(t, 1, first.Synced)
	assert.Equal(t, int32(2), calls.Load(), "unchanged members finish before worker dispatch")
	calls.Store(0)
	second := engine.SyncAllSince(t.Context(), now.Add(-10*time.Second), nil)
	assert.Zero(t, second.Synced)
	assert.Equal(t, int32(1), calls.Load(), "a persistent failure retries only the unresolved member")
	_, err = conn.ExecContext(t.Context(), `UPDATE part SET data='{"type":"text","text":"repaired prompt"}', time_updated=time_updated+1 WHERE id='part-user'`)
	require.NoError(t, err)
	blockedPath = ""
	require.Equal(t, 1, engine.SyncAllSince(t.Context(), now.Add(-10*time.Second), nil).Synced)
	calls.Store(0)
	settled := engine.SyncAllSince(t.Context(), now.Add(-10*time.Second), nil)
	require.True(t, settled.ProcessingComplete())
	assert.Zero(t, calls.Load(), "successful complete verification ends recovery work")
	matches, err := archive.SearchSession(t.Context(), "opencode:ses-2", "modified")
	require.NoError(t, err)
	assert.Len(t, matches, 1)
}
