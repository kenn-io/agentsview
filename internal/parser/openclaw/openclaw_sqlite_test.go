package openclaw

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestOpenClawSQLiteStoreDiscoverAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"sqlite-session": openClawSQLiteFixtureEvents("sqlite-session"),
	})
	require.NoError(t, os.MkdirAll(filepath.Join(root, "main", "sessions"), 0o755))

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "test-machine",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	virtualPath := parser.VirtualSourcePath(dbPath, "main:sqlite-session")
	assert.Equal(t, virtualPath, discovered[0].DisplayPath)
	assert.Equal(t, "main", discovered[0].ProjectHint)

	fingerprint, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      discovered[0],
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	assert.Equal(t, "openclaw:main:sqlite-session", result.Session.ID)
	assert.Equal(t, "project_a", result.Session.Project)
	assert.Equal(t, "test-machine", result.Session.Machine)
	assert.Equal(t, virtualPath, result.Session.File.Path)
	assert.Equal(t, fingerprint.Hash, result.Session.File.Hash)
	require.Len(t, result.Messages, 4)
	assert.Equal(t, parser.RoleUser, result.Messages[0].Role)
	assert.Equal(t, "hello from sqlite", result.Messages[0].Content)
	assert.Equal(t, parser.RoleAssistant, result.Messages[1].Role)
	assert.True(t, result.Messages[1].HasToolUse)
	assert.Equal(t, parser.RoleUser, result.Messages[2].Role)
	assert.Equal(t, "tool-1", result.Messages[2].ToolResults[0].ToolUseID)
	assert.Equal(t, parser.RoleAssistant, result.Messages[3].Role)
}

func TestOpenClawSQLiteDiscoveryCarriesPerSessionRecency(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"a-older": openClawSQLiteFixtureEvents("a-older"),
		"z-newer": openClawSQLiteFixtureEvents("z-newer"),
	})
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		UPDATE transcript_events SET created_at = ? WHERE session_id = ?
	`, int64(1_700_000_000_100), "a-older")
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		UPDATE transcript_events SET created_at = ? WHERE session_id = ? AND seq = ?
	`, int64(1_700_000_000_200), "z-newer", 0)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		UPDATE transcript_events SET created_at = ? WHERE session_id = ? AND seq = ?
	`, int64(1_700_000_000_300), "z-newer", 1)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)

	want := map[string]int64{
		parser.VirtualSourcePath(dbPath, "main:a-older"): time.UnixMilli(1_700_000_000_100).UnixNano(),
		parser.VirtualSourcePath(dbPath, "main:z-newer"): time.UnixMilli(1_700_000_000_300).UnixNano(),
	}
	got := make(map[string]int64, len(discovered))
	for _, source := range discovered {
		got[source.DisplayPath] = source.DiscoveryMTimeNS
	}
	assert.Equal(t, want, got)
}

func TestOpenClawSQLiteStoreLayouts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mainDB := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"same-session": openClawSQLiteFixtureEvents("same-session"),
	})
	otherDB := createOpenClawSQLiteFixture(t, root, "other", map[string][]string{
		"same-session": openClawSQLiteFixtureEvents("same-session"),
	})
	legacyPath := filepath.Join(root, "main", "sessions", "same-session.jsonl")
	legacyArchive := legacyPath + ".full.bak"
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("same-session", "legacy"))
	testkit.WriteSourceFile(t, legacyArchive, clawProviderFixture("same-session", "archived legacy"))

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, parser.VirtualSourcePath(mainDB, "main:same-session"), discovered[0].DisplayPath)
	assert.Equal(t, parser.VirtualSourcePath(otherDB, "other:same-session"), discovered[1].DisplayPath)
	for _, source := range discovered {
		assert.NotEqual(t, legacyPath, source.DisplayPath)
	}

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:same-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(mainDB, "main:same-session"), found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:       "main:same-session",
		StoredFilePath:     legacyArchive,
		RequireFreshSource: true,
		PreferStoredSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(mainDB, "main:same-session"), found.DisplayPath)

	require.NoError(t, os.Remove(legacyArchive))
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:       "main:same-session",
		StoredFilePath:     legacyArchive,
		RequireFreshSource: true,
		PreferStoredSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(mainDB, "main:same-session"), found.DisplayPath)

	require.NoError(t, os.Remove(mainDB))
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:same-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, legacyPath, found.DisplayPath)
}

func TestOpenClawSQLiteConfiguredRootWinner(t *testing.T) {
	firstRoot := t.TempDir()
	firstDB := createOpenClawSQLiteFixture(t, firstRoot, "main", map[string][]string{
		"duplicate": openClawSQLiteFixtureEvents("first"),
	})
	secondRoot := t.TempDir()
	secondDB := createOpenClawSQLiteFixture(t, secondRoot, "main", map[string][]string{
		"duplicate":  openClawSQLiteFixtureEvents("second"),
		"later-only": openClawSQLiteFixtureEvents("later-only"),
	})
	updateOpenClawSQLiteSessionCreatedAt(t, firstDB, "duplicate", 1_700_000_000_100)
	updateOpenClawSQLiteSessionCreatedAt(t, secondDB, "duplicate", 1_700_000_000_900)
	updateOpenClawSQLiteSessionCreatedAt(t, secondDB, "later-only", 1_700_000_001_100)
	firstMTime := time.UnixMilli(1_700_000_000_100).UnixNano()
	secondDuplicateMTime := time.UnixMilli(1_700_000_000_900).UnixNano()
	laterOnlyMTime := time.UnixMilli(1_700_000_001_100).UnixNano()
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{firstRoot, secondRoot},
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.ElementsMatch(t, []string{
		parser.VirtualSourcePath(firstDB, "main:duplicate"),
		parser.VirtualSourcePath(secondDB, "main:later-only"),
	}, []string{discovered[0].DisplayPath, discovered[1].DisplayPath})
	gotMTime := make(map[string]int64, len(discovered))
	for _, source := range discovered {
		gotMTime[source.DisplayPath] = source.DiscoveryMTimeNS
	}
	assert.Equal(t, map[string]int64{
		parser.VirtualSourcePath(firstDB, "main:duplicate"):   firstMTime,
		parser.VirtualSourcePath(secondDB, "main:later-only"): laterOnlyMTime,
	}, gotMTime)

	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var streamed []parser.SourceRef
	err = discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		streamed = append(streamed, source)
		return nil
	})
	require.NoError(t, err)
	streamedMTime := make(map[string]int64, len(streamed))
	for _, source := range streamed {
		streamedMTime[source.DisplayPath] = source.DiscoveryMTimeNS
	}
	assert.Equal(t, gotMTime, streamedMTime)

	for _, tc := range []struct {
		name string
		make func(string) parser.FindSourceRequest
	}{
		{
			name: "raw ID",
			make: func(string) parser.FindSourceRequest {
				return parser.FindSourceRequest{RawSessionID: "main:duplicate"}
			},
		},
		{
			name: "stored path",
			make: func(path string) parser.FindSourceRequest {
				return parser.FindSourceRequest{StoredFilePath: path}
			},
		},
		{
			name: "fingerprint key",
			make: func(path string) parser.FindSourceRequest {
				return parser.FindSourceRequest{FingerprintKey: path}
			},
		},
		{
			name: "preferred stored path",
			make: func(path string) parser.FindSourceRequest {
				return parser.FindSourceRequest{
					StoredFilePath:     path,
					PreferStoredSource: true,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, ok, err := provider.FindSource(
				t.Context(), tc.make(parser.VirtualSourcePath(secondDB, "main:duplicate")),
			)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, parser.VirtualSourcePath(firstDB, "main:duplicate"), found.DisplayPath)
			assert.Equal(t, firstMTime, found.DiscoveryMTimeNS)
		})
	}

	laterOnly, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:later-only",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(secondDB, "main:later-only"), laterOnly.DisplayPath)
	assert.Equal(t, laterOnlyMTime, laterOnly.DiscoveryMTimeNS)

	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	found, ok, err := resolver.SourceForReconciliation(
		t.Context(), parser.VirtualSourcePath(secondDB, "main:duplicate"), "main",
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(firstDB, "main:duplicate"), found.DisplayPath)
	assert.Equal(t, firstMTime, found.DiscoveryMTimeNS)

	reversed, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{secondRoot, firstRoot},
	})
	require.True(t, ok)
	found, ok, err = reversed.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:duplicate",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.VirtualSourcePath(secondDB, "main:duplicate"), found.DisplayPath)
	assert.Equal(t, secondDuplicateMTime, found.DiscoveryMTimeNS)
}

func TestOpenClawSQLitePublicLookupContinuesPastRootError(t *testing.T) {
	t.Parallel()
	brokenRoot := t.TempDir()
	testkit.WriteSourceFile(t, openClawSQLiteDBPath(brokenRoot, "main"), "not sqlite")
	healthyRoot := t.TempDir()
	healthyDB := createOpenClawSQLiteFixture(t, healthyRoot, "main", map[string][]string{
		"later": openClawSQLiteFixtureEvents("later"),
	})
	updateOpenClawSQLiteSessionCreatedAt(t, healthyDB, "later", 1_700_000_002_100)
	laterMTime := time.UnixMilli(1_700_000_002_100).UnixNano()
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{brokenRoot, healthyRoot},
	})
	require.True(t, ok)
	wantPath := parser.VirtualSourcePath(healthyDB, "main:later")

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:later",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, wantPath, found.DisplayPath)
	assert.Equal(t, laterMTime, found.DiscoveryMTimeNS)

	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	found, ok, err = resolver.SourceForReconciliation(t.Context(), wantPath, "main")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, wantPath, found.DisplayPath)
	assert.Equal(t, laterMTime, found.DiscoveryMTimeNS)

	missingRoot := t.TempDir()
	provider, ok = newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{brokenRoot, missingRoot},
	})
	require.True(t, ok)
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:missing",
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, found.DisplayPath)
	resolver, ok = provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	found, ok, err = resolver.SourceForReconciliation(
		t.Context(), parser.VirtualSourcePath(openClawSQLiteDBPath(brokenRoot, "main"), "main:missing"), "main",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file is not a database")
	assert.False(t, ok)
	assert.Empty(t, found.DisplayPath)
}

func TestOpenClawSQLiteChangedPathExpandsAndRemapsRoots(t *testing.T) {
	firstRoot := t.TempDir()
	firstDB := createOpenClawSQLiteFixture(t, firstRoot, "main", map[string][]string{
		"duplicate": openClawSQLiteFixtureEvents("first"),
	})
	secondRoot := t.TempDir()
	secondDB := createOpenClawSQLiteFixture(t, secondRoot, "main", map[string][]string{
		"duplicate":  openClawSQLiteFixtureEvents("second"),
		"later-only": openClawSQLiteFixtureEvents("later-only"),
	})
	updateOpenClawSQLiteSessionCreatedAt(t, firstDB, "duplicate", 1_700_000_000_100)
	updateOpenClawSQLiteSessionCreatedAt(t, secondDB, "duplicate", 1_700_000_000_900)
	updateOpenClawSQLiteSessionCreatedAt(t, secondDB, "later-only", 1_700_000_001_100)
	firstMTime := time.UnixMilli(1_700_000_000_100).UnixNano()
	laterOnlyMTime := time.UnixMilli(1_700_000_001_100).UnixNano()
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{firstRoot, secondRoot},
	})
	require.True(t, ok)
	want := []string{
		parser.VirtualSourcePath(firstDB, "main:duplicate"),
		parser.VirtualSourcePath(secondDB, "main:later-only"),
	}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		t.Run("event "+suffix, func(t *testing.T) {
			if suffix == "-wal" {
				testkit.WriteSourceFile(t, secondDB+suffix, testkit.WALWithFrames)
			}
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				Path:      secondDB + suffix,
				EventKind: "write",
				WatchRoot: secondRoot,
			})
			require.NoError(t, err)
			require.Len(t, changed, 2)
			assert.ElementsMatch(t, want, []string{
				changed[0].DisplayPath, changed[1].DisplayPath,
			})
			for _, source := range changed {
				if source.DisplayPath == parser.VirtualSourcePath(firstDB, "main:duplicate") {
					assert.Equal(t, firstMTime, source.DiscoveryMTimeNS)
				}
				if source.DisplayPath == parser.VirtualSourcePath(secondDB, "main:later-only") {
					assert.Equal(t, laterOnlyMTime, source.DiscoveryMTimeNS)
				}
			}
		})
	}

	duplicatePath := parser.VirtualSourcePath(secondDB, "main:duplicate")
	deleteOpenClawSQLiteSession(t, secondDB, "duplicate")
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: secondDB, EventKind: "write", WatchRoot: secondRoot,
		StoredSourcePaths: []string{duplicatePath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	assert.ElementsMatch(t, []string{
		parser.VirtualSourcePath(firstDB, "main:duplicate"),
		parser.VirtualSourcePath(secondDB, "main:later-only"),
	}, []string{changed[0].DisplayPath, changed[1].DisplayPath})
	for _, source := range changed {
		if source.DisplayPath == parser.VirtualSourcePath(firstDB, "main:duplicate") {
			assert.Equal(t, firstMTime, source.DiscoveryMTimeNS)
		}
	}

	deleteOpenClawSQLiteSession(t, firstDB, "duplicate")
	changed, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: secondDB, EventKind: "write", WatchRoot: secondRoot,
		StoredSourcePaths: []string{duplicatePath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	assert.ElementsMatch(t, []string{
		duplicatePath,
		parser.VirtualSourcePath(secondDB, "main:later-only"),
	}, []string{changed[0].DisplayPath, changed[1].DisplayPath})
}

func TestOpenClawSQLitePartialDiscoveryReturnsIncomplete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := openClawSQLiteDBPath(root, "main")
	testkit.WriteSourceFile(t, dbPath, "placeholder")
	sources := newOpenClawSourceSet([]string{root})
	sentinel := errors.New("partial session listing")
	var got []parser.SourceRef
	err := openClawSQLiteDiscoverEachWithEnumerator(
		t.Context(), root, func(match sourceset.MultiSessionMatch) error {
			got = append(got, sources.sqlite.SourceRef(root, match))
			return nil
		}, func(
			ctx context.Context, path string, yield func(string, parser.SourceFingerprint) error,
		) error {
			if err := yield("partial", parser.SourceFingerprint{}); err != nil {
				return err
			}
			return sentinel
		},
	)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.ErrorIs(t, err, sentinel)
	require.Len(t, got, 1)
	assert.Equal(t, "main:partial", got[0].Opaque.(sourceset.MultiSessionSource).MemberID)
}

func TestOpenClawSQLiteChangedContainerEnumerationBoundaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"member": openClawSQLiteFixtureEvents("member"),
	})
	sources := newOpenClawSourceSet([]string{root})
	container := sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	beforeErr := errors.New("listing failed before first member")
	got, err := sources.expandSQLiteChangedContainer(
		t.Context(), container,
		func(context.Context, string, func(string, parser.SourceFingerprint) error) error {
			return beforeErr
		},
	)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, dbPath, got[0].DisplayPath)

	afterErr := errors.New("listing failed after first member")
	got, err = sources.expandSQLiteChangedContainer(
		t.Context(), container,
		func(
			_ context.Context, _ string, yield func(string, parser.SourceFingerprint) error,
		) error {
			if err := yield("member", parser.SourceFingerprint{}); err != nil {
				return err
			}
			return afterErr
		},
	)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.ErrorIs(t, err, afterErr)
	require.Len(t, got, 1)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:member"), got[0].DisplayPath)
}

func TestOpenClawSQLiteChangedPathRootErrors(t *testing.T) {
	t.Parallel()
	brokenRoot := t.TempDir()
	testkit.WriteSourceFile(t, openClawSQLiteDBPath(brokenRoot, "main"), "not sqlite")
	healthyRoot := t.TempDir()
	healthyDB := createOpenClawSQLiteFixture(t, healthyRoot, "main", map[string][]string{
		"later": openClawSQLiteFixtureEvents("later"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{brokenRoot, healthyRoot},
	})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: healthyDB, EventKind: "write", WatchRoot: healthyRoot,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, parser.VirtualSourcePath(healthyDB, "main:later"), changed[0].DisplayPath)

	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	container := openClaw.sources.sqlite.SourceRef(healthyRoot, sourceset.MultiSessionMatch{
		Path: healthyDB, Container: healthyDB,
	})
	_, err = openClaw.sources.expandSQLiteChangedContainer(
		t.Context(), container,
		func(
			_ context.Context, _ string, yield func(string, parser.SourceFingerprint) error,
		) error {
			return yield("missing", parser.SourceFingerprint{})
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file is not a database")
}

func TestOpenClawSQLiteChangedContainerStopsOnDeadlineAfterMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"member": openClawSQLiteFixtureEvents("member"),
	})
	sources := newOpenClawSourceSet([]string{root})
	container := sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	got, err := sources.expandSQLiteChangedContainer(
		t.Context(), container,
		func(
			_ context.Context, _ string, yield func(string, parser.SourceFingerprint) error,
		) error {
			if err := yield("member", parser.SourceFingerprint{}); err != nil {
				return err
			}
			return context.DeadlineExceeded
		},
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, got, 1)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:member"), got[0].DisplayPath)
}

func TestOpenClawSQLitePartialDatabaseKeepsHealthySibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	partialDB := openClawSQLiteDBPath(root, "aaa")
	healthyDB := openClawSQLiteDBPath(root, "main")
	testkit.WriteSourceFile(t, partialDB, "placeholder")
	testkit.WriteSourceFile(t, healthyDB, "placeholder")
	sentinel := errors.New("partial database")
	var got []sourceset.MultiSessionMatch
	err := openClawSQLiteDiscoverEachWithEnumerator(
		t.Context(), root, func(match sourceset.MultiSessionMatch) error {
			got = append(got, match)
			return nil
		}, func(
			_ context.Context, path string, yield func(string, parser.SourceFingerprint) error,
		) error {
			if path == partialDB {
				if err := yield("partial", parser.SourceFingerprint{}); err != nil {
					return err
				}
				return sentinel
			}
			return yield("healthy", parser.SourceFingerprint{})
		},
	)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.ErrorIs(t, err, sentinel)
	require.Len(t, got, 2)
	assert.ElementsMatch(t, []string{
		"aaa:partial", "main:healthy",
	}, []string{got[0].MemberID, got[1].MemberID})
}

func TestOpenClawSQLiteDiscoveryAggregatesRootIncomplete(t *testing.T) {
	t.Parallel()
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	legacyPath := filepath.Join(secondRoot, "legacy", "sessions", "legacy.jsonl")
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("legacy", "legacy"))
	sources := newOpenClawSourceSet([]string{firstRoot, secondRoot})
	sentinel := errors.New("incomplete root")
	sources.sqlite.Cfg.DiscoverEach = func(
		_ context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
	) error {
		if root == firstRoot {
			if err := yield(sourceset.MultiSessionMatch{
				Path:      parser.VirtualSourcePath(openClawSQLiteDBPath(root, "main"), "main:partial"),
				Container: openClawSQLiteDBPath(root, "main"),
				MemberID:  "main:partial",
			}); err != nil {
				return err
			}
			return parser.IncompleteDiscoveryError(parser.AgentOpenClaw, "test root", sentinel)
		}
		return yield(sourceset.MultiSessionMatch{
			Path:      parser.VirtualSourcePath(openClawSQLiteDBPath(root, "main"), "main:later"),
			Container: openClawSQLiteDBPath(root, "main"),
			MemberID:  "main:later",
		})
	}
	var got []parser.SourceRef
	err := sources.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		got = append(got, source)
		return nil
	})
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.ErrorIs(t, err, sentinel)
	assert.ElementsMatch(t, []string{
		parser.VirtualSourcePath(openClawSQLiteDBPath(firstRoot, "main"), "main:partial"),
		parser.VirtualSourcePath(openClawSQLiteDBPath(secondRoot, "main"), "main:later"),
		legacyPath,
	}, []string{got[0].DisplayPath, got[1].DisplayPath, got[2].DisplayPath})
}

func TestOpenClawSQLiteDiscoveryReturnsConsumerIncomplete(t *testing.T) {
	t.Parallel()
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	legacyPath := filepath.Join(firstRoot, "other", "sessions", "legacy.jsonl")
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("legacy", "legacy"))
	sources := newOpenClawSourceSet([]string{firstRoot, secondRoot})
	consumerErr := parser.DiscoveryIncompleteError{
		Provider: parser.AgentOpenClaw,
		Reason:   "consumer stopped discovery",
	}
	var rootsVisited []string
	sources.sqlite.Cfg.DiscoverEach = func(
		_ context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
	) error {
		rootsVisited = append(rootsVisited, root)
		return yield(sourceset.MultiSessionMatch{
			Path:      parser.VirtualSourcePath(openClawSQLiteDBPath(root, "main"), "main:consumer"),
			Container: openClawSQLiteDBPath(root, "main"),
			MemberID:  "main:consumer",
		})
	}
	var yielded int
	err := sources.DiscoverEach(t.Context(), func(parser.SourceRef) error {
		yielded++
		return consumerErr
	})
	require.Equal(t, consumerErr, err)
	assert.Equal(t, 1, yielded)
	assert.Equal(t, []string{firstRoot}, rootsVisited)
}

func TestOpenClawSQLiteDiscoveryStopsOnCancellationAfterMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"one": openClawSQLiteFixtureEvents("one"),
		"two": openClawSQLiteFixtureEvents("two"),
	})
	testkit.WriteSourceFile(t, filepath.Join(root, "other", "sessions", "legacy.jsonl"),
		clawProviderFixture("legacy", "legacy"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	yields := 0
	err := discoverer.DiscoverEach(ctx, func(parser.SourceRef) error {
		yields++
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, yields)
}

func TestOpenClawSQLiteFindSourceStoredHints(t *testing.T) {
	hintFields := []struct {
		name string
		set  func(*parser.FindSourceRequest, string)
	}{
		{
			name: "StoredFilePath",
			set: func(req *parser.FindSourceRequest, path string) {
				req.StoredFilePath = path
			},
		},
		{
			name: "FingerprintKey",
			set: func(req *parser.FindSourceRequest, path string) {
				req.FingerprintKey = path
			},
		},
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) (roots []string, hint, legacyPath string)
	}{
		{
			name: "mismatched live member",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				root := t.TempDir()
				dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
					"other": openClawSQLiteFixtureEvents("other"),
				})
				legacyPath := filepath.Join(root, "main", "sessions", "wanted.jsonl")
				testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("wanted", "legacy wanted"))
				return []string{root}, parser.VirtualSourcePath(dbPath, "main:other"), legacyPath
			},
		},
		{
			name: "stat error",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				brokenRoot := t.TempDir()
				testkit.WriteSourceFile(t, filepath.Join(brokenRoot, "main"), "not a directory")
				goodRoot := t.TempDir()
				legacyPath := filepath.Join(goodRoot, "main", "sessions", "wanted.jsonl")
				testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("wanted", "legacy wanted"))
				hint := parser.VirtualSourcePath(
					filepath.Join(brokenRoot, "main", "agent", openClawSQLiteDBName),
					"main:wanted",
				)
				return []string{brokenRoot, goodRoot}, hint, legacyPath
			},
		},
		{
			name: "SQLite schema error",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				root := t.TempDir()
				dbPath := openClawSQLiteDBPath(root, "main")
				createOpenClawSQLiteSchema(t, dbPath, `
					CREATE TABLE transcript_events (session_id TEXT NOT NULL);
				`)
				legacyPath := filepath.Join(root, "main", "sessions", "wanted.jsonl")
				testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("wanted", "legacy wanted"))
				return []string{root}, parser.VirtualSourcePath(dbPath, "main:wanted"), legacyPath
			},
		},
	}

	for _, field := range hintFields {
		t.Run(field.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					roots, hint, legacyPath := tc.setup(t)
					provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: roots})
					require.True(t, ok)

					req := parser.FindSourceRequest{RawSessionID: "main:wanted"}
					field.set(&req, hint)
					found, foundOK, err := provider.FindSource(t.Context(), req)
					require.NoError(t, err)
					require.True(t, foundOK)
					assert.Equal(t, legacyPath, found.DisplayPath)
					logicalID, valid := openClawLogicalSourceID(found)
					require.True(t, valid)
					assert.Equal(t, "main:wanted", logicalID)
				})
			}
		})
	}

	for _, tc := range []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want error
	}{
		{
			name: "already canceled",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		{
			name: "expired deadline",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(
					t.Context(), time.Now().Add(-time.Second),
				)
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			legacyPath := filepath.Join(root, "main", "sessions", "preferred.jsonl")
			testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("preferred", "preferred legacy"))
			provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)

			found, foundOK, err := provider.FindSource(tc.ctx(t), parser.FindSourceRequest{
				RawSessionID:       "main:preferred",
				StoredFilePath:     legacyPath,
				PreferStoredSource: true,
			})
			require.ErrorIs(t, err, tc.want)
			assert.False(t, foundOK)
			assert.Empty(t, found.DisplayPath)
		})
	}
}

func TestOpenClawSQLiteStoreSupersedesLegacyJSONL(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"duplicate":   openClawSQLiteFixtureEvents("duplicate"),
		"sqlite-only": openClawSQLiteFixtureEvents("sqlite-only"),
	})
	legacyDuplicate := filepath.Join(root, "main", "sessions", "duplicate.jsonl")
	legacyOnly := filepath.Join(root, "main", "sessions", "legacy-only.jsonl")
	testkit.WriteSourceFile(t, legacyDuplicate, clawProviderFixture("duplicate", "legacy"))
	testkit.WriteSourceFile(t, legacyOnly, clawProviderFixture("legacy-only", "legacy only"))

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	for _, source := range discovered {
		assert.NotEqual(t, legacyDuplicate, source.DisplayPath)
	}

	virtual := parser.VirtualSourcePath(dbPath, "main:duplicate")
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: dbPath, EventKind: "write", WatchRoot: root,
		StoredSourcePaths: []string{virtual},
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	assert.ElementsMatch(t, []string{
		parser.VirtualSourcePath(dbPath, "main:duplicate"),
		parser.VirtualSourcePath(dbPath, "main:sqlite-only"),
	}, []string{changed[0].DisplayPath, changed[1].DisplayPath})
	changed, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: legacyDuplicate, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	assert.Empty(t, changed)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: legacyDuplicate,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtual, found.DisplayPath)

	deleteOpenClawSQLiteSession(t, dbPath, "duplicate")
	changed, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: dbPath, EventKind: "write", WatchRoot: root,
		StoredSourcePaths: []string{virtual},
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	for _, source := range changed {
		assert.NotEqual(t, legacyDuplicate, source.DisplayPath)
	}
	changed, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: legacyDuplicate, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, legacyDuplicate, changed[0].DisplayPath)
	fingerprint, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: changed[0], Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, "legacy", outcome.Results[0].Result.Messages[0].Content)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:duplicate",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, legacyDuplicate, found.DisplayPath)
}

func TestOpenClawSQLiteStoreDeletionSafety(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"keep": openClawSQLiteFixtureEvents("keep"),
		"drop": openClawSQLiteFixtureEvents("drop"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	dropPath := parser.VirtualSourcePath(dbPath, "main:drop")
	deleteOpenClawSQLiteSession(t, dbPath, "drop")
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: dbPath, EventKind: "write", WatchRoot: root,
		StoredSourcePaths: []string{dropPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	var keep, tombstone parser.SourceRef
	for _, source := range changed {
		if source.DisplayPath == parser.VirtualSourcePath(dbPath, "main:keep") {
			keep = source
		}
		if source.DisplayPath == dropPath {
			tombstone = source
		}
	}
	require.NotEmpty(t, keep.DisplayPath)
	require.NotEmpty(t, tombstone.DisplayPath)
	keepOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: keep})
	require.NoError(t, err)
	require.Len(t, keepOutcome.Results, 1)
	assert.Equal(t, "openclaw:main:keep", keepOutcome.Results[0].Result.Session.ID)
	tombstoneOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: tombstone})
	require.NoError(t, err)
	assert.Empty(t, tombstoneOutcome.Results)
	assert.True(t, tombstoneOutcome.ForceReplace)

	missingRoot := t.TempDir()
	missingDB := createOpenClawSQLiteFixture(t, missingRoot, "main", map[string][]string{
		"missing": openClawSQLiteFixtureEvents("missing"),
	})
	missingProvider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{missingRoot},
	})
	require.True(t, ok)
	missingPath := parser.VirtualSourcePath(missingDB, "main:missing")
	require.NoError(t, os.Remove(missingDB))
	changed, err = missingProvider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: missingDB, EventKind: "remove", WatchRoot: missingRoot,
		StoredSourcePaths: []string{missingPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	missingOutcome, err := missingProvider.Parse(t.Context(), parser.ParseRequest{
		Source: changed[0],
	})
	require.NoError(t, err)
	assert.True(t, missingOutcome.ResultSetComplete)
	assert.False(t, missingOutcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, missingOutcome.SkipReason)
}

func TestOpenClawSQLiteStoreDeletionKeepsSQLiteArchiveSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"fallback": openClawSQLiteFixtureEvents("fallback"),
	})
	legacyPath := filepath.Join(root, "main", "sessions", "fallback.jsonl")
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("fallback", "legacy fallback"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	storedPath := parser.VirtualSourcePath(dbPath, "main:fallback")
	require.NoError(t, os.Remove(dbPath))

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: dbPath, EventKind: "remove", WatchRoot: root,
		StoredSourcePaths: []string{storedPath},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, dbPath, changed[0].DisplayPath)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: changed[0],
	})
	require.NoError(t, err)
	assert.Empty(t, outcome.Results)
	assert.False(t, outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.NotEqual(t, legacyPath, changed[0].DisplayPath)
}

func TestOpenClawSQLiteSourceForReconciliationMissingDatabase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"archived": openClawSQLiteFixtureEvents("archived"),
	})
	storedPath := parser.VirtualSourcePath(dbPath, "main:archived")
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	require.NoError(t, os.Remove(dbPath))

	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	source, found, err := resolver.SourceForReconciliation(
		t.Context(), storedPath, "main",
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, storedPath, source.DisplayPath)
	assert.Equal(t, "main:archived", source.ReconciliationIdentity)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, discovered)
	_, found, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:archived",
	})
	require.NoError(t, err)
	assert.False(t, found)
}

func TestOpenClawSQLiteFindMemberContinuesPastRootError(t *testing.T) {
	t.Parallel()
	brokenRoot := t.TempDir()
	testkit.WriteSourceFile(t, openClawSQLiteDBPath(brokenRoot, "main"), "not a sqlite database")
	healthyRoot := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, healthyRoot, "main", map[string][]string{
		"later": openClawSQLiteFixtureEvents("later"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{brokenRoot, healthyRoot},
	})
	require.True(t, ok)

	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	source, found, err := openClaw.sources.findSQLiteMember(
		t.Context(), "main:later",
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:later"), source.DisplayPath)
}

func TestOpenClawSQLiteFindMemberReturnsRememberedRootError(t *testing.T) {
	t.Parallel()
	brokenRoot := t.TempDir()
	testkit.WriteSourceFile(t, openClawSQLiteDBPath(brokenRoot, "main"), "not a sqlite database")
	emptyRoot := t.TempDir()
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{brokenRoot, emptyRoot},
	})
	require.True(t, ok)
	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)

	source, found, err := openClaw.sources.findSQLiteMember(
		t.Context(), "main:missing",
	)
	require.Error(t, err)
	assert.False(t, found)
	assert.Empty(t, source.DisplayPath)
	assert.Contains(t, err.Error(), "file is not a database")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, found, err = openClaw.sources.findSQLiteMember(canceled, "main:missing")
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, found)

	deadline, cancel := context.WithDeadline(
		t.Context(), time.Now().Add(-time.Second),
	)
	t.Cleanup(cancel)
	_, found, err = openClaw.sources.findSQLiteMember(deadline, "main:missing")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, found)
}

func TestOpenClawSQLiteStoreDiscoveryAndLookupErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, path string)
	}{
		{
			name: "SQL error",
			make: func(t *testing.T, path string) {
				t.Helper()
				testkit.WriteSourceFile(t, path, "not a sqlite database")
			},
		},
		{
			name: "unsupported schema",
			make: func(t *testing.T, path string) {
				t.Helper()
				createOpenClawSQLiteSchema(t, path, `
					CREATE TABLE transcript_events (session_id TEXT NOT NULL);
				`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "main", "agent", openClawSQLiteDBName)
			tc.make(t, dbPath)
			provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)

			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)
			assert.Equal(t, dbPath, discovered[0].DisplayPath)

			discoverer, ok := provider.(parser.StreamingDiscoverer)
			require.True(t, ok)
			err = discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error {
				return nil
			})
			require.NoError(t, err)

			_, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
				RawSessionID: "main:missing",
			})
			require.NoError(t, err)
			assert.False(t, found)

			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				Path: dbPath, EventKind: "write", WatchRoot: root,
			})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: changed[0]})
			require.Error(t, err)
		})
	}
}

func TestOpenClawSQLiteDiscoveryContinuesPastUnreadableDatabase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	badDB := openClawSQLiteDBPath(root, "aaa")
	testkit.WriteSourceFile(t, badDB, "not a sqlite database")
	goodDB := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"sqlite": openClawSQLiteFixtureEvents("sqlite"),
	})
	legacyPath := filepath.Join(root, "other", "sessions", "legacy.jsonl")
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("legacy", "legacy question"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	paths := []string{
		discovered[0].DisplayPath,
		discovered[1].DisplayPath,
		discovered[2].DisplayPath,
	}
	assert.Contains(t, paths, badDB)
	assert.Contains(t, paths, parser.VirtualSourcePath(goodDB, "main:sqlite"))
	assert.Contains(t, paths, legacyPath)
}

func TestOpenClawSQLiteDiscoveryContinuesPastDatabaseStatError(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not yield EACCES in this environment")
	}
	root := t.TempDir()
	blocked := filepath.Join(root, "aaa", "agent")
	require.NoError(t, os.MkdirAll(blocked, 0o755))
	require.NoError(t, os.Chmod(blocked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
	goodDB := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"sqlite": openClawSQLiteFixtureEvents("sqlite"),
	})
	legacyPath := filepath.Join(root, "other", "sessions", "legacy.jsonl")
	testkit.WriteSourceFile(t, legacyPath, clawProviderFixture("legacy", "legacy question"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	paths := []string{
		discovered[0].DisplayPath,
		discovered[1].DisplayPath,
		discovered[2].DisplayPath,
	}
	assert.Contains(t, paths, openClawSQLiteDBPath(root, "aaa"))
	assert.Contains(t, paths, parser.VirtualSourcePath(goodDB, "main:sqlite"))
	assert.Contains(t, paths, legacyPath)
}

func TestOpenClawSQLiteDiscoveryStopsOnYieldError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"sqlite": openClawSQLiteFixtureEvents("sqlite"),
	})
	testkit.WriteSourceFile(t, filepath.Join(root, "other", "sessions", "legacy.jsonl"),
		clawProviderFixture("legacy", "legacy question"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer := provider.(parser.StreamingDiscoverer)
	wantErr := errors.New("stop")
	yields := 0

	err := discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error {
		yields++
		return wantErr
	})

	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, yields)
}

func TestOpenClawSQLiteSessionIDStreamingStopsOnYieldError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"one": openClawSQLiteFixtureEvents("one"),
		"two": openClawSQLiteFixtureEvents("two"),
	})
	wantErr := errors.New("stop")
	yields := 0

	err := openClawSQLiteSessionIDsEach(t.Context(), dbPath, func(string, parser.SourceFingerprint) error {
		yields++
		return wantErr
	})

	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, yields)
}

func TestOpenClawSQLiteDecoderParity(t *testing.T) {
	t.Parallel()
	events := []string{
		`{"type":"session","version":3,"id":"parity","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}],"timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","model":"gpt-test","usage":{"input":10,"output":4,"cacheRead":2,"cacheWrite":1},"content":[{"type":"thinking","thinking":"plan"},{"type":"toolCall","id":"tool-1","name":"read","input":{"path":"/tmp/file"}}],"timestamp":"2026-09-22T10:00:02Z"}}`,
		`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"tool-1","content":[{"type":"toolResult","text":"contents"}],"timestamp":"2026-09-22T10:00:03Z"}}`,
		`{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"timestamp":"2026-09-22T10:00:04Z"}}`,
	}
	jsonRoot := t.TempDir()
	jsonPath := filepath.Join(jsonRoot, "main", "sessions", "parity.jsonl")
	testkit.WriteSourceFile(t, jsonPath, strings.Join(events, "\n")+"\n")
	jsonProvider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{jsonRoot}})
	require.True(t, ok)
	jsonSource, ok, err := jsonProvider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:parity",
	})
	require.NoError(t, err)
	require.True(t, ok)
	jsonFingerprint, err := jsonProvider.Fingerprint(t.Context(), jsonSource)
	require.NoError(t, err)
	jsonOutcome, err := jsonProvider.Parse(t.Context(), parser.ParseRequest{
		Source: jsonSource, Fingerprint: jsonFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, jsonOutcome.Results, 1)

	sqliteRoot := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, sqliteRoot, "main", map[string][]string{
		"parity": events,
	})
	sqliteProvider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{sqliteRoot},
	})
	require.True(t, ok)
	sources, err := sqliteProvider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	sqliteFingerprint, err := sqliteProvider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	sqliteOutcome, err := sqliteProvider.Parse(t.Context(), parser.ParseRequest{
		Source: sources[0], Fingerprint: sqliteFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, sqliteOutcome.Results, 1)

	jsonResult := jsonOutcome.Results[0].Result
	sqliteResult := sqliteOutcome.Results[0].Result
	assert.Equal(t, jsonResult.Session.ID, sqliteResult.Session.ID)
	assert.Equal(t, jsonResult.Session.Project, sqliteResult.Session.Project)
	assert.Equal(t, jsonResult.Session.FirstMessage, sqliteResult.Session.FirstMessage)
	assert.Equal(t, jsonResult.Session.StartedAt, sqliteResult.Session.StartedAt)
	assert.Equal(t, jsonResult.Session.EndedAt, sqliteResult.Session.EndedAt)
	assert.Equal(t, jsonResult.Session.MessageCount, sqliteResult.Session.MessageCount)
	assert.Equal(t, jsonResult.Session.UserMessageCount, sqliteResult.Session.UserMessageCount)
	assert.Equal(t, jsonResult.Messages, sqliteResult.Messages)
	assert.Equal(t, dbPath+"#main:parity", sqliteResult.Session.File.Path)
}

func TestOpenClawSQLiteStoreChangedPathRouting(t *testing.T) {
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"routing": openClawSQLiteFixtureEvents("routing"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, suffix := range []string{"", "-wal", "-journal"} {
		t.Run("routes "+suffix, func(t *testing.T) {
			if suffix == "-wal" {
				testkit.WriteSourceFile(t, dbPath+suffix, testkit.WALWithFrames)
			}
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				Path:      dbPath + suffix,
				EventKind: "write",
				WatchRoot: root,
			})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:routing"), changed[0].DisplayPath)
		})
	}
	for _, path := range []string{
		dbPath + "-shm",
		filepath.Join(root, "wrong", "openclaw-agent.sqlite"),
		filepath.Join(t.TempDir(), "main", "agent", openClawSQLiteDBName),
	} {
		t.Run("rejects "+filepath.Base(path), func(t *testing.T) {
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				Path:      path,
				EventKind: "write",
				WatchRoot: root,
			})
			require.NoError(t, err)
			assert.Empty(t, changed)
		})
	}
}

func TestOpenClawSQLiteStoreFingerprints(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"one": openClawSQLiteFixtureEvents("one"),
		"two": openClawSQLiteFixtureEvents("two"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	first, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	second, err := provider.Fingerprint(t.Context(), sources[1])
	require.NoError(t, err)
	require.NotEqual(t, first.Hash, second.Hash)
	initialSource := sources[0]

	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	updated := strings.Replace(
		openClawSQLiteFixtureEvents("one")[1],
		"hello from sqlite", "hello from sqlitE", 1,
	)
	updateOpenClawSQLiteEvent(t, dbPath, "one", 1, updated)
	require.NoError(t, os.Chtimes(dbPath, info.ModTime(), info.ModTime()))

	// Discovery carries its snapshot; a later scan must still detect an edit
	// that changes neither the content length nor any source timestamp.
	captured, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.Equal(t, first, captured)
	sources, err = provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	updatedFingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, first.Hash, updatedFingerprint.Hash)
	assert.Equal(t, first.Size, updatedFingerprint.Size)
	assert.Equal(t, first.MTimeNS, updatedFingerprint.MTimeNS)
	parsedAfterEdit, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: initialSource, Fingerprint: first,
	})
	require.NoError(t, err)
	require.Len(t, parsedAfterEdit.Results, 1)
	assert.Equal(t, "hello from sqlitE", parsedAfterEdit.Results[0].Result.Messages[0].Content)
	assert.Equal(t, updatedFingerprint.Hash, parsedAfterEdit.Results[0].Result.Session.File.Hash,
		"the saved hash must describe the parsed messages if discovery raced with an edit")
	unchanged, err := provider.Fingerprint(t.Context(), sources[1])
	require.NoError(t, err)
	assert.Equal(t, second, unchanged)

	walDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = walDB.Close() })
	_, err = walDB.ExecContext(t.Context(), `PRAGMA journal_mode = WAL`)
	require.NoError(t, err)
	_, err = walDB.ExecContext(t.Context(), `
		INSERT INTO transcript_events(session_id, seq, event_json, created_at)
		VALUES (?, ?, ?, ?)
	`, "one", 99,
		`{"type":"message","timestamp":"2026-09-22T10:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"wal append"}]}}`,
		1_700_000_000_099,
	)
	require.NoError(t, err)
	// Sources restored from a stored path have no discovery snapshot.
	pathOnly := parser.SourceRef{DisplayPath: sources[0].DisplayPath}
	walFingerprint, err := provider.Fingerprint(t.Context(), pathOnly)
	require.NoError(t, err)
	walOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: pathOnly, Fingerprint: walFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, walOutcome.Results, 1)
	assert.Equal(t, walFingerprint.MTimeNS,
		walOutcome.Results[0].Result.Session.File.Mtime)
	assert.Equal(t, walFingerprint.Size,
		walOutcome.Results[0].Result.Session.File.Size)
	assert.Equal(t, "wal append", walOutcome.Results[0].Result.Messages[len(
		walOutcome.Results[0].Result.Messages)-1].Content)

	_, err = walDB.ExecContext(t.Context(), `
		DELETE FROM transcript_events WHERE session_id = 'one' AND seq = 1
	`)
	require.NoError(t, err)
	sources, err = provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	deletedFingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, walFingerprint.Hash, deletedFingerprint.Hash)
	assert.Equal(t, walFingerprint.MTimeNS, deletedFingerprint.MTimeNS)
	unchanged, err = provider.Fingerprint(t.Context(), sources[1])
	require.NoError(t, err)
	assert.Equal(t, second, unchanged)
}

func TestOpenClawSQLiteStoreMalformedMemberIsolation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"good": openClawSQLiteFixtureEvents("good"),
		"bad": {
			`{"type":"session","id":"wrong-header","timestamp":"2026-09-22T10:00:00Z"}`,
			`{"type":"message","message":{"role":"user","content":"bad"}}`,
		},
		"bad-json": {`{"type":"session"`},
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	container := openClaw.sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: container})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "openclaw:main:good", outcome.Results[0].Result.Session.ID)
	require.Len(t, outcome.SourceErrors, 2)
	assert.ElementsMatch(t, []string{"openclaw:main:bad", "openclaw:main:bad-json"},
		[]string{outcome.SourceErrors[0].SessionID, outcome.SourceErrors[1].SessionID})
	assert.False(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Error(t, outcome.SourceErrors[0].Err)
}

func TestOpenClawSQLiteInvalidSessionIDDoesNotBlockValidMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"valid":      openClawSQLiteFixtureEvents("valid"),
		"invalid:id": openClawSQLiteFixtureEvents("invalid:id"),
	})
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Contains(t, discovered[0].DisplayPath, "#main:valid")
}

func TestQClawIgnoresOpenClawSQLiteStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"qclaw-negative": openClawSQLiteFixtureEvents("qclaw-negative"),
	})
	provider, ok := newTestProvider(parser.AgentQClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, discovered)
	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, []string{"*.jsonl", "*.jsonl.*"}, plan.Roots[0].IncludeGlobs)
}

func createOpenClawSQLiteFixture(
	t *testing.T, root, agentID string, sessions map[string][]string,
) string {
	t.Helper()
	dbPath := openClawSQLiteDBPath(root, agentID)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	for sessionID, events := range sessions {
		for seq, event := range events {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
				sessionID, seq, event, 1_700_000_000_000+seq,
			)
			require.NoError(t, err)
		}
	}
	require.NoError(t, db.Close())
	return dbPath
}

func updateOpenClawSQLiteEvent(
	t *testing.T, dbPath, sessionID string, seq int, event string,
) {
	t.Helper()
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(),
		`UPDATE transcript_events SET event_json = ? WHERE session_id = ? AND seq = ?`,
		event, sessionID, seq,
	)
	require.NoError(t, err)
}

func updateOpenClawSQLiteSessionCreatedAt(
	t *testing.T, dbPath, sessionID string, createdAt int64,
) {
	t.Helper()
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `
		UPDATE transcript_events SET created_at = ? WHERE session_id = ?
	`, createdAt, sessionID)
	require.NoError(t, err)
}

func deleteOpenClawSQLiteSession(t *testing.T, dbPath, sessionID string) {
	t.Helper()
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(),
		`DELETE FROM transcript_events WHERE session_id = ?`, sessionID,
	)
	require.NoError(t, err)
}

func createOpenClawSQLiteSchema(t *testing.T, dbPath, schemaSQL string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), schemaSQL)
	require.NoError(t, err)
}

func openClawSQLiteFixtureEvents(sessionID string) []string {
	return []string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"hello from sqlite","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tool-1","name":"read","input":{"path":"/tmp/file"}}],"timestamp":"2026-09-22T10:00:02Z"}}`,
		`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"tool-1","content":[{"type":"toolResult","text":"contents"}],"timestamp":"2026-09-22T10:00:03Z"}}`,
		`{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"timestamp":"2026-09-22T10:00:04Z"}}`,
	}
}

func TestOpenClawSQLiteSessionTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := createOpenClawSQLiteFixture(t, root, "main", map[string][]string{
		"named":     openClawSQLiteFixtureEvents("named"),
		"generated": openClawSQLiteFixtureEvents("generated"),
		"untitled":  openClawSQLiteFixtureEvents("untitled"),
	})
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE session_nodes (
			session_key TEXT NOT NULL PRIMARY KEY,
			current_session_id TEXT NOT NULL,
			label TEXT,
			display_name TEXT
		);
		CREATE TABLE session_windows (
			session_id TEXT NOT NULL PRIMARY KEY,
			session_key TEXT NOT NULL
		);
		INSERT INTO session_nodes VALUES
			('agent:main:named', 'named', ' Chosen name ', 'Generated title'),
			('agent:main:generated', 'generated', NULL, 'Generated title'),
			('agent:main:untitled', 'untitled', '', ' ');
		INSERT INTO session_windows VALUES
			('named', 'agent:main:named'),
			('generated', 'agent:main:generated'),
			('untitled', 'agent:main:untitled');
	`)
	require.NoError(t, err)

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parse := func() (map[string]string, map[string]string) {
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 3)
		names := make(map[string]string)
		hashes := make(map[string]string)
		for _, source := range sources {
			fingerprint, err := provider.Fingerprint(t.Context(), source)
			require.NoError(t, err)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
				Source: source, Fingerprint: fingerprint,
			})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			session := outcome.Results[0].Result.Session
			names[session.ID] = session.SessionName
			hashes[session.ID] = fingerprint.Hash
		}
		return names, hashes
	}

	names, hashes := parse()
	assert.Equal(t, map[string]string{
		"openclaw:main:named":     "Chosen name",
		"openclaw:main:generated": "Generated title",
		"openclaw:main:untitled":  "",
	}, names)

	_, err = db.ExecContext(t.Context(), `
		UPDATE session_nodes SET label = 'Renamed' WHERE session_key = 'agent:main:named';
		UPDATE session_nodes SET display_name = 'New title' WHERE session_key = 'agent:main:generated';
	`)
	require.NoError(t, err)
	renamed, renamedHashes := parse()
	assert.Equal(t, "Renamed", renamed["openclaw:main:named"])
	assert.Equal(t, "New title", renamed["openclaw:main:generated"])
	for _, id := range []string{"openclaw:main:named", "openclaw:main:generated"} {
		assert.NotEqual(t, hashes[id], renamedHashes[id],
			"a title change must change the source digest so sync reparses %s", id)
	}
	assert.Equal(t, hashes["openclaw:main:untitled"], renamedHashes["openclaw:main:untitled"])
}

// OpenClaw stores a transcript event either as plain event_json text or, with
// event_json NULL, as a zstd-compressed event_zstd blob.
func TestOpenClawSQLiteZstdCompressedEvents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	events := openClawSQLiteFixtureEvents("zs")
	dbPath := openClawSQLiteDBPath(root, "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	for seq, event := range events {
		if seq%2 == 1 {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd) VALUES (?, ?, NULL, ?, ?)`,
				"zs", seq, 1_700_000_000_000+seq, enc.EncodeAll([]byte(event), nil),
			)
		} else {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd) VALUES (?, ?, ?, ?, NULL)`,
				"zs", seq, event, 1_700_000_000_000+seq,
			)
		}
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	plainRoot := t.TempDir()
	createOpenClawSQLiteFixture(t, plainRoot, "main", map[string][]string{"zs": events})

	parse := func(root string) (parser.SourceFingerprint, []parser.ParsedMessage) {
		provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		fp, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fp})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		return fp, outcome.Results[0].Result.Messages
	}
	// Compressed rows are read as their decompressed event, so the archive
	// is identical to one stored as plain text.
	plainFP, plainMsgs := parse(plainRoot)
	zstdFP, zstdMsgs := parse(root)
	assert.Equal(t, plainFP.Hash, zstdFP.Hash)
	require.Len(t, zstdMsgs, 4)
	assert.Equal(t, plainMsgs, zstdMsgs)
}

// A corrupt compressed event must only affect its own session: discovery and
// the container parse still yield the valid sessions before and after it.
func TestOpenClawSQLiteCorruptZstdEventIsolatedToItsSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := openClawSQLiteDBPath(root, "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	for _, id := range []string{"a-good", "b-good", "d-good"} {
		for seq, event := range openClawSQLiteFixtureEvents(id) {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
				id, seq, event, 1_700_000_000_000+seq,
			)
			require.NoError(t, err)
		}
	}
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd) VALUES (?, 0, NULL, ?, ?)`,
		"c-corrupt", 1_700_000_000_000, []byte("not a zstd frame"),
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	var discovered []string
	for _, src := range sources {
		discovered = append(discovered, src.DisplayPath)
	}
	for _, id := range []string{"a-good", "b-good", "d-good"} {
		assert.Contains(t, strings.Join(discovered, "\n"), "#main:"+id,
			"discovery must still list %s", id)
	}

	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	container := openClaw.sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: container})
	require.NoError(t, err)
	var parsed []string
	for _, result := range outcome.Results {
		parsed = append(parsed, result.Result.Session.ID)
	}
	assert.ElementsMatch(t,
		[]string{"openclaw:main:a-good", "openclaw:main:b-good", "openclaw:main:d-good"}, parsed)
	require.Len(t, outcome.SourceErrors, 1)
	assert.Equal(t, "openclaw:main:c-corrupt", outcome.SourceErrors[0].SessionID)
	assert.False(t, outcome.ResultSetComplete)
}

func createOpenClawSQLiteSchema43DB(t *testing.T, root, agentID string) (*sql.DB, string) {
	t.Helper()
	dbPath := openClawSQLiteDBPath(root, agentID)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			event_utf8_bytes INTEGER CHECK (event_utf8_bytes IS NULL OR event_utf8_bytes >= 0),
			navigation_json TEXT,
			navigation_type TEXT,
			navigation_custom_type TEXT,
			navigation_display INTEGER NOT NULL DEFAULT 0,
			message_role TEXT,
			navigation_last_type TEXT,
			navigation_last_custom_type TEXT,
			navigation_valid INTEGER NOT NULL DEFAULT 1,
			PRIMARY KEY (session_id, seq),
			CHECK (
				(event_json IS NOT NULL AND event_zstd IS NULL)
				OR (
					event_json IS NULL AND event_zstd IS NOT NULL
					AND event_utf8_bytes IS NOT NULL
					AND event_utf8_bytes BETWEEN 1 AND 4194304
					AND length(event_zstd) BETWEEN 1 AND 4194304
					AND navigation_json IS NOT NULL
				)
				OR (
					event_json IS NULL AND event_zstd IS NULL
					AND event_utf8_bytes IS NOT NULL
					AND event_utf8_bytes BETWEEN 1 AND 4194304
					AND navigation_json IS NOT NULL
				)
			)
		) STRICT
	`)
	require.NoError(t, err)
	return db, dbPath
}

func TestOpenClawSQLiteNavigationJSONEvents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db, dbPath := createOpenClawSQLiteSchema43DB(t, root, "main")

	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer enc.Close()

	zstdEvent := `{"type":"message","id":"m2","timestamp":"2026-09-01T11:32:39.000Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"from zstd"}],"timestamp":"2026-09-01T11:32:39.000Z"}}`
	zstdBlob := enc.EncodeAll([]byte(zstdEvent), nil)

	navWithContent := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m1","parentId":null,"timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"reset":{"type":"message","id":"m1","message":{"role":"user"}},"model":{"type":"message","id":"m1","timestamp":"2026-09-01T11:32:38.177Z","message":{"role":"user","content":[{"type":"text","text":"hello from navigation_json"}],"providerReplay":{}}},"modelBytes":303,"modelWithoutCheckpointBytes":303,"withoutCustomDataBytes":303}`
	navShadowedByZstd := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m2","parentId":"m1","timestamp":"2026-09-01T11:32:39.000Z","type":"message"}},"navigation":{"type":"message","id":"m2","message":{"role":"assistant"}},"reset":{"type":"message","id":"m2","message":{"role":"assistant"}},"model":{"type":"message","id":"m2","timestamp":"2026-09-01T11:32:39.000Z","message":{"role":"assistant","content":[],"providerReplay":{}}},"modelBytes":120,"modelWithoutCheckpointBytes":120,"withoutCustomDataBytes":120}`
	navStrippedCold := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m3","parentId":"m2","timestamp":"2026-09-01T11:32:40.000Z","type":"message"}},"navigation":{"type":"message","id":"m3","message":{"role":"user"}},"reset":{"type":"message","id":"m3","message":{"role":"user"}},"model":{"type":"message","id":"m3","message":{"role":"user","content":[],"providerReplay":{}}},"modelBytes":100,"modelWithoutCheckpointBytes":100,"withoutCustomDataBytes":100}`
	navToolCall := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m4","parentId":"m3","timestamp":"2026-09-01T11:32:41.000Z","type":"message"}},"navigation":{"type":"message","id":"m4","message":{"role":"assistant"}},"reset":{"type":"message","id":"m4","message":{"role":"assistant"}},"model":{"type":"message","id":"m4","timestamp":"2026-09-01T11:32:41.000Z","message":{"role":"assistant","model":"claude-sonnet-4-6","usage":{"input":12,"output":5,"cacheRead":0,"cacheWrite":0},"content":[{"type":"toolCall","id":"call-nav-1","name":"read"}]}},"modelBytes":220,"modelWithoutCheckpointBytes":220,"withoutCustomDataBytes":220}`
	navShadowedByEventJSON := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m5","parentId":"m4","timestamp":"2026-09-01T11:32:42.000Z","type":"message"}},"navigation":{"type":"message","id":"m5","message":{"role":"assistant"}},"reset":{"type":"message","id":"m5","message":{"role":"assistant"}},"model":{"type":"message","id":"m5","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"text","text":"stale nav"}]}},"modelBytes":150,"modelWithoutCheckpointBytes":150,"withoutCustomDataBytes":150}`
	plainFinalEvent := `{"type":"message","id":"m5","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"text","text":"from event_json"}],"timestamp":"2026-09-01T11:32:42.000Z"}}`

	type row struct {
		seq       int
		eventJSON any
		eventZstd []byte
		utf8Bytes any
		navJSON   any
		createdAt int64
	}
	rows := []row{
		{
			seq:       0,
			eventJSON: `{"type":"session","version":3,"id":"nav-mixed","timestamp":"2026-09-01T11:32:38.000Z","cwd":"/workspace/nav-proj"}`,
			createdAt: 1_788_262_358_000,
		},
		{
			seq:       1,
			utf8Bytes: 303,
			navJSON:   navWithContent,
			createdAt: 1_788_262_358_177,
		},
		{
			seq:       2,
			eventZstd: zstdBlob,
			utf8Bytes: len(zstdEvent),
			navJSON:   navShadowedByZstd,
			createdAt: 1_788_262_359_000,
		},
		{
			seq:       3,
			utf8Bytes: 100,
			navJSON:   navStrippedCold,
			createdAt: 1_788_262_360_000,
		},
		{
			seq:       4,
			utf8Bytes: 220,
			navJSON:   navToolCall,
			createdAt: 1_788_262_361_000,
		},
		{
			seq:       5,
			eventJSON: plainFinalEvent,
			navJSON:   navShadowedByEventJSON,
			createdAt: 1_788_262_362_000,
		},
	}
	for _, r := range rows {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, event_utf8_bytes, navigation_json) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"nav-mixed", r.seq, r.eventJSON, r.createdAt, r.eventZstd, r.utf8Bytes, r.navJSON,
		)
		require.NoError(t, err)
	}
	// Also include an all-stripped cold session (only empty content:[] rows).
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 0, ?, ?)`,
		"nav-all-cold",
		`{"type":"session","version":3,"id":"nav-all-cold","timestamp":"2026-09-01T11:00:00.000Z","cwd":"/workspace/cold"}`,
		1_788_260_400_000,
	)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, event_utf8_bytes, navigation_json) VALUES (?, 1, NULL, ?, NULL, 303, ?)`,
		"nav-all-cold", 1_788_260_401_000, navStrippedCold,
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}, Machine: "m"})
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	var mixedSrc, coldSrc parser.SourceRef
	for _, src := range sources {
		switch src.DisplayPath {
		case parser.VirtualSourcePath(dbPath, "main:nav-mixed"):
			mixedSrc = src
		case parser.VirtualSourcePath(dbPath, "main:nav-all-cold"):
			coldSrc = src
		}
	}
	require.NotEmpty(t, mixedSrc.DisplayPath)
	require.NotEmpty(t, coldSrc.DisplayPath)

	// Discovery fingerprint and path-only fingerprint must agree.
	discFP, err := provider.Fingerprint(t.Context(), mixedSrc)
	require.NoError(t, err)
	pathFP, err := provider.Fingerprint(t.Context(), parser.SourceRef{DisplayPath: mixedSrc.DisplayPath})
	require.NoError(t, err)
	assert.Equal(t, discFP, pathFP)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      mixedSrc,
		Fingerprint: discFP,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Empty(t, outcome.SourceErrors)
	require.Len(t, outcome.Results, 1)

	res := outcome.Results[0].Result
	assert.Equal(t, "openclaw:main:nav-mixed", res.Session.ID)
	assert.Equal(t, "nav_proj", res.Session.Project)
	assert.Equal(t, discFP.Hash, res.Session.File.Hash)
	assert.Equal(t, time.Date(2026, 9, 1, 11, 32, 38, 0, time.UTC), res.Session.StartedAt)
	assert.Equal(t, time.Date(2026, 9, 1, 11, 32, 42, 0, time.UTC), res.Session.EndedAt)
	require.Len(t, res.Messages, 4)
	assert.Equal(t, "hello from navigation_json", res.Messages[0].Content)
	assert.Equal(t, time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC), res.Messages[0].Timestamp)
	assert.Equal(t, "from zstd", res.Messages[1].Content)
	assert.True(t, res.Messages[2].HasToolUse)
	require.Len(t, res.Messages[2].ToolCalls, 1)
	assert.Equal(t, "read", res.Messages[2].ToolCalls[0].ToolName)
	assert.Equal(t, "call-nav-1", res.Messages[2].ToolCalls[0].ToolUseID)
	assert.Equal(t, "claude-sonnet-4-6", res.Messages[2].Model)
	assert.Equal(t, 5, res.Messages[2].OutputTokens)
	assert.Equal(t, "from event_json", res.Messages[3].Content)

	// Container parse must produce both nav-mixed and the empty stripped-only
	// nav-all-cold sentinel (so archive preservation and rebuilds can retain
	// previously synced history while initial import skips empty sessions).
	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	container := openClaw.sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	containerOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: container})
	require.NoError(t, err)
	assert.True(t, containerOutcome.ResultSetComplete)
	assert.Empty(t, containerOutcome.SourceErrors)
	require.Len(t, containerOutcome.Results, 2)
	byID := make(map[string]parser.ParseResult, len(containerOutcome.Results))
	for _, r := range containerOutcome.Results {
		byID[r.Result.Session.ID] = r.Result
	}
	require.Contains(t, byID, "openclaw:main:nav-mixed")
	assert.Equal(t, res.Messages, byID["openclaw:main:nav-mixed"].Messages)
	require.Contains(t, byID, "openclaw:main:nav-all-cold")
	assert.True(t, byID["openclaw:main:nav-all-cold"].Session.HasOpenClawStrippedNavigation)
	assert.Empty(t, byID["openclaw:main:nav-all-cold"].Messages)

	// All-cold session with only stripped content:[] rows emits an empty
	// HasOpenClawStrippedNavigation sentinel so history reconciliation can
	// preserve archived messages across sync and rebuilds.
	coldOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: coldSrc})
	require.NoError(t, err)
	assert.True(t, coldOutcome.ResultSetComplete)
	require.Len(t, coldOutcome.Results, 1)
	assert.Equal(t, "openclaw:main:nav-all-cold", coldOutcome.Results[0].Result.Session.ID)
	assert.True(t, coldOutcome.Results[0].Result.Session.HasOpenClawStrippedNavigation)
	assert.Empty(t, coldOutcome.Results[0].Result.Messages)
}

func TestOpenClawSQLiteNavigationJSONVariants(t *testing.T) {
	cases := []struct {
		name      string
		navJSON   string
		createdAt int64
		wantCount int
		wantText  string
		wantTS    time.Time
	}{
		{
			name:      "timestamp from report.entry when model omits timestamp",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m1","parentId":null,"timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"reset":{"type":"message","id":"m1","message":{"role":"user"}},"model":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"entry ts"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "entry ts",
			wantTS:    time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC),
		},
		{
			name:      "timestamp from report.entry when model has null timestamp",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m1","parentId":null,"timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"model":{"type":"message","id":"m1","timestamp":null,"message":{"role":"user","content":[{"type":"text","text":"null ts"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "null ts",
			wantTS:    time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC),
		},
		{
			name:      "numeric top-level model timestamp normalized",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":false,"entry":{"id":"m1","type":"message"}},"model":{"type":"message","id":"m1","timestamp":1788262358500,"message":{"role":"user","content":[{"type":"text","text":"top ms"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "top ms",
			wantTS:    time.UnixMilli(1_788_262_358_500).UTC(),
		},
		{
			name:      "timestamp from numeric message.timestamp when model and report.entry omit it",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":false,"entry":{"id":"m1","type":"message"}},"model":{"type":"message","id":"m1","message":{"role":"user","timestamp":1788262358500,"content":[{"type":"text","text":"msg ms"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "msg ms",
			wantTS:    time.UnixMilli(1_788_262_358_500).UTC(),
		},
		{
			name:      "timestamp from created_at column when model and report.entry omit it",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":false,"entry":{"id":"m1","type":"message"}},"model":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"created_at ts"}]}}}`,
			createdAt: 1_788_262_359_250,
			wantCount: 1,
			wantText:  "created_at ts",
			wantTS:    time.UnixMilli(1_788_262_359_250).UTC(),
		},
		{
			name:      "non-positive created_at omits fabricated epoch timestamp",
			navJSON:   `{"version":1,"report":{"kind":"canonical","hasParentId":false,"entry":{"id":"m1","type":"message"}},"model":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"zero ts"}]}}}`,
			createdAt: 0,
			wantCount: 1,
			wantText:  "zero ts",
		},
		{
			name:      "navigation object fallback when model is null",
			navJSON:   `{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"from navigation null model"}]}},"model":null}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "from navigation null model",
			wantTS:    time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC),
		},
		{
			name:      "navigation object fallback when model is missing",
			navJSON:   `{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"from navigation omitted model"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "from navigation omitted model",
			wantTS:    time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC),
		},
		{
			name:      "unpaired utf16 surrogate string tolerates timestamp injection",
			navJSON:   `{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"model":{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"bad \ud800 surrogate"}]}}}`,
			createdAt: 1_700_000_000_000,
			wantCount: 1,
			wantText:  "bad \ufffd surrogate",
			wantTS:    time.Date(2026, 9, 1, 11, 32, 38, 177_000_000, time.UTC),
		},
		{
			name:      "model null ignored cleanly",
			navJSON:   `{"version":1,"report":{"kind":"ignored"},"model":null}`,
			createdAt: 1_788_262_359_250,
			wantCount: 0,
		},
		{
			name:      "model missing ignored cleanly",
			navJSON:   `{"version":1,"report":{"kind":"ignored"}}`,
			createdAt: 1_788_262_359_250,
			wantCount: 0,
		},
		{
			name:      "model empty object ignored cleanly",
			navJSON:   `{"version":1,"report":{"kind":"ignored"},"navigation":{},"reset":{},"model":{}}`,
			createdAt: 1_788_262_359_250,
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dbPath := openClawSQLiteDBPath(root, "main")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			_, err = db.ExecContext(t.Context(), `
				CREATE TABLE transcript_events (
					session_id TEXT NOT NULL,
					seq INTEGER NOT NULL,
					event_json TEXT,
					created_at INTEGER NOT NULL,
					event_zstd BLOB,
					event_utf8_bytes INTEGER,
					navigation_json TEXT,
					PRIMARY KEY (session_id, seq)
				) STRICT
			`)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 0, ?, ?)`,
				"s1",
				`{"type":"session","version":3,"id":"s1","cwd":"/workspace/proj"}`,
				1_700_000_000_000,
			)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, event_utf8_bytes, navigation_json) VALUES (?, 1, NULL, ?, NULL, 128, ?)`,
				"s1", tc.createdAt, tc.navJSON,
			)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			fp, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fp})
			require.NoError(t, err)
			assert.True(t, outcome.ResultSetComplete)
			assert.Empty(t, outcome.SourceErrors)

			if tc.wantCount == 0 {
				assert.Empty(t, outcome.Results)
				assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
				return
			}
			require.Len(t, outcome.Results, 1)
			res := outcome.Results[0].Result
			require.Len(t, res.Messages, tc.wantCount)
			assert.Equal(t, tc.wantText, res.Messages[0].Content)
			assert.Equal(t, tc.wantTS, res.Messages[0].Timestamp)
			assert.Equal(t, tc.wantTS, res.Session.StartedAt)
			assert.Equal(t, tc.wantTS, res.Session.EndedAt)
		})
	}
}

func TestOpenClawSQLiteNavigationJSONFingerprintDetectsEdits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db, dbPath := createOpenClawSQLiteSchema43DB(t, root, "main")
	navInitial := `{"version":1,"report":{"kind":"canonical","hasParentId":true,"entry":{"id":"m1","parentId":null,"timestamp":"2026-09-01T11:32:38.177Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"reset":{"type":"message","id":"m1","message":{"role":"user"}},"model":{"type":"message","id":"m1","timestamp":"2026-09-01T11:32:38.177Z","message":{"role":"user","content":[{"type":"text","text":"hello world"}]}}}`
	navEdited := strings.Replace(navInitial, "hello world", "hello worlD", 1)

	_, err := db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('s1', 0, ?, 1700000000000)`,
		`{"type":"session","version":3,"id":"s1","timestamp":"2026-09-01T11:32:38.000Z","cwd":"/workspace/proj"}`,
	)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, event_utf8_bytes, navigation_json) VALUES ('s1', 1, NULL, 1700000000001, NULL, 300, ?)`,
		navInitial,
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	firstFP, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	editDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = editDB.Close() })
	_, err = editDB.ExecContext(t.Context(),
		`UPDATE transcript_events SET navigation_json = ? WHERE session_id = 's1' AND seq = 1`,
		navEdited,
	)
	require.NoError(t, err)
	require.NoError(t, editDB.Close())
	require.NoError(t, os.Chtimes(dbPath, info.ModTime(), info.ModTime()))

	sources, err = provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	updatedFP, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, firstFP.Hash, updatedFP.Hash)
	assert.Equal(t, firstFP.Size, updatedFP.Size)
	assert.Equal(t, firstFP.MTimeNS, updatedFP.MTimeNS)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: updatedFP})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "hello worlD", outcome.Results[0].Result.Messages[0].Content)
	assert.Equal(t, updatedFP.Hash, outcome.Results[0].Result.Session.File.Hash)
}

func TestOpenClawSQLiteCorruptNavigationJSONIsolatedToItsSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := openClawSQLiteDBPath(root, "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			event_utf8_bytes INTEGER,
			navigation_json TEXT,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	for _, id := range []string{"a-good", "b-good", "f-good"} {
		for seq, event := range openClawSQLiteFixtureEvents(id) {
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
				id, seq, event, 1_700_000_000_000+seq,
			)
			require.NoError(t, err)
		}
	}
	for _, bad := range []struct {
		id        string
		eventZstd []byte
		navJSON   any
	}{
		{id: "c-corrupt-nav", navJSON: "{not valid json"},
		{id: "d-nonobj-nav", navJSON: `[]`},
		{id: "e-nonobj-model", navJSON: `{"version":1,"model":"not-an-object"}`},
		{id: "g-corrupt-zstd-with-nav", eventZstd: []byte("not zstd"), navJSON: `{"version":1,"report":{"kind":"canonical"},"model":{"type":"message","id":"m1","timestamp":"2026-09-01T11:32:38.177Z","message":{"role":"user","content":[{"type":"text","text":"ignored"}]}}}`},
		{id: "h-all-null", navJSON: nil},
		{id: "i-nonobj-nav-fallback", navJSON: `{"version":1,"model":null,"navigation":"not-an-object"}`},
		{id: "j-empty-nav", navJSON: ""},
	} {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_zstd, navigation_json) VALUES (?, 0, NULL, ?, ?, ?)`,
			bad.id, 1_700_000_000_000, bad.eventZstd, bad.navJSON,
		)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	var discovered []string
	for _, src := range sources {
		discovered = append(discovered, src.DisplayPath)
	}
	for _, id := range []string{"a-good", "b-good", "f-good"} {
		assert.Contains(t, strings.Join(discovered, "\n"), "#main:"+id,
			"discovery must still list %s", id)
	}

	openClaw, ok := provider.(*openClawProvider)
	require.True(t, ok)
	container := openClaw.sources.sqlite.SourceRef(root, sourceset.MultiSessionMatch{
		Path: dbPath, Container: dbPath,
	})
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: container})
	require.NoError(t, err)
	var parsed []string
	for _, result := range outcome.Results {
		parsed = append(parsed, result.Result.Session.ID)
	}
	assert.ElementsMatch(t,
		[]string{"openclaw:main:a-good", "openclaw:main:b-good", "openclaw:main:f-good"}, parsed)
	var errored []string
	for _, srcErr := range outcome.SourceErrors {
		errored = append(errored, srcErr.SessionID)
	}
	assert.ElementsMatch(t,
		[]string{
			"openclaw:main:c-corrupt-nav",
			"openclaw:main:d-nonobj-nav",
			"openclaw:main:e-nonobj-model",
			"openclaw:main:g-corrupt-zstd-with-nav",
			"openclaw:main:h-all-null",
			"openclaw:main:i-nonobj-nav-fallback",
			"openclaw:main:j-empty-nav",
		},
		errored)
	assert.False(t, outcome.ResultSetComplete)

	// Direct member parse on corrupt/missing rows also returns a malformed-member error.
	for _, src := range sources {
		if strings.HasSuffix(src.DisplayPath, "#main:c-corrupt-nav") ||
			strings.HasSuffix(src.DisplayPath, "#main:g-corrupt-zstd-with-nav") {
			_, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src})
			var malformed openClawSQLiteMalformedMemberError
			require.ErrorAs(t, err, &malformed)
		}
	}
}

func TestOpenClawSQLiteLegacySchemaAllNullIsolated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := openClawSQLiteDBPath(root, "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	require.NoError(t, err)
	for seq, event := range openClawSQLiteFixtureEvents("good") {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
			"good", seq, event, 1_700_000_000_000+seq,
		)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('bad', 0, NULL, 1700000000000)`,
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	var badSrc parser.SourceRef
	for _, src := range sources {
		if src.DisplayPath == parser.VirtualSourcePath(dbPath, "main:bad") {
			badSrc = src
		}
	}
	require.NotEmpty(t, badSrc.DisplayPath)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: badSrc})
	require.Error(t, err)
}

func TestOpenClawSQLiteTracksStrippedNavigationMessages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db, _ := createOpenClawSQLiteSchema43DB(t, root, "main")

	_, err := db.ExecContext(t.Context(),
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at, event_utf8_bytes, navigation_json) VALUES
			('stripped-user', 0, ?, 1700000000000, NULL, NULL),
			('stripped-user', 1, NULL, 1700000000001, 128, ?),
			('stripped-user', 2, ?, 1700000000002, NULL, NULL),
			('stripped-usage', 0, ?, 1700000000000, NULL, NULL),
			('stripped-usage', 1, NULL, 1700000000001, 128, ?),
			('stripped-tool-result', 0, ?, 1700000000000, NULL, NULL),
			('stripped-tool-result', 1, ?, 1700000000001, NULL, NULL),
			('stripped-tool-result', 2, NULL, 1700000000002, 128, ?),
			('stripped-tool-result-spaced-arr', 0, ?, 1700000000000, NULL, NULL),
			('stripped-tool-result-spaced-arr', 1, ?, 1700000000001, NULL, NULL),
			('stripped-tool-result-spaced-arr', 2, NULL, 1700000000002, 128, ?),
			('stripped-tool-result-spaced-obj', 0, ?, 1700000000000, NULL, NULL),
			('stripped-tool-result-spaced-obj', 1, ?, 1700000000001, NULL, NULL),
			('stripped-tool-result-spaced-obj', 2, NULL, 1700000000002, 128, ?),
			('intact-image-tool-result', 0, ?, 1700000000000, NULL, NULL),
			('intact-image-tool-result', 1, ?, 1700000000001, NULL, NULL),
			('intact-image-tool-result', 2, NULL, 1700000000002, 128, ?),
			('stripped-tool-call-args', 0, ?, 1700000000000, NULL, NULL),
			('stripped-tool-call-args', 1, NULL, 1700000000001, 128, ?),
			('stripped-null-tool-call-args', 0, ?, 1700000000000, NULL, NULL),
			('stripped-null-tool-call-args', 1, NULL, 1700000000001, 128, ?),
			('intact-empty-tool-call-args', 0, ?, 1700000000000, NULL, NULL),
			('intact-empty-tool-call-args', 1, NULL, 1700000000001, 128, ?),
			('intact-tool-call-args', 0, ?, 1700000000000, NULL, NULL),
			('intact-tool-call-args', 1, NULL, 1700000000001, 128, ?),
			('intact-nav', 0, ?, 1700000000000, NULL, NULL),
			('intact-nav', 1, NULL, 1700000000001, 128, ?),
			('intact-nav', 2, NULL, 1700000000002, 128, ?),
			('fully-stripped', 0, ?, 1700000000000, NULL, NULL),
			('fully-stripped', 1, NULL, 1700000000001, 128, ?),
			('fully-stripped', 2, NULL, 1700000000002, 128, ?)`,
		`{"type":"session","version":3,"id":"stripped-user","cwd":"/workspace/proj"}`,
		`{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-01T11:32:38.000Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"model":null}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-01T11:32:39.000Z","message":{"role":"assistant","content":[{"type":"text","text":"kept reply"}]}}`,

		`{"type":"session","version":3,"id":"stripped-usage","cwd":"/workspace/proj"}`,
		`{"version":1,"model":{"type":"message","id":"u1","timestamp":"2026-09-01T11:32:40.000Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[],"usage":{"input":12,"output":8}}}}`,

		`{"type":"session","version":3,"id":"stripped-tool-result","cwd":"/workspace/proj"}`,
		`{"type":"message","id":"c1","timestamp":"2026-09-01T11:32:41.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
		`{"version":1,"model":{"type":"message","id":"r1","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"toolResult","toolCallId":"call_1","content":[]}}}`,

		`{"type":"session","version":3,"id":"stripped-tool-result-spaced-arr","cwd":"/workspace/proj"}`,
		`{"type":"message","id":"c2","timestamp":"2026-09-01T11:32:41.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_2","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
		`{"version":1,"model":{"type":"message","id":"r2","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"toolResult","toolCallId":"call_2","content":[ ]}}}`,

		`{"type":"session","version":3,"id":"stripped-tool-result-spaced-obj","cwd":"/workspace/proj"}`,
		`{"type":"message","id":"c3","timestamp":"2026-09-01T11:32:41.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_3","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
		`{"version":1,"model":{"type":"message","id":"r3","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"toolResult","toolCallId":"call_3","content":{ }}}}`,

		`{"type":"session","version":3,"id":"intact-image-tool-result","cwd":"/workspace/proj"}`,
		`{"type":"message","id":"c4","timestamp":"2026-09-01T11:32:41.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_4","name":"read","arguments":{"path":"img.png"}}]}}`,
		`{"version":1,"model":{"type":"message","id":"r4","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"toolResult","toolCallId":"call_4","content":[{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}]}}}`,

		`{"type":"session","version":3,"id":"stripped-tool-call-args","cwd":"/workspace/proj"}`,
		`{"version":1,"model":{"type":"message","id":"tc1","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-nav-1","name":"read"}]}}}`,

		`{"type":"session","version":3,"id":"stripped-null-tool-call-args","cwd":"/workspace/proj"}`,
		`{"version":1,"model":{"type":"message","id":"tc1n","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-nav-1n","name":"read","arguments":null}]}}}`,

		`{"type":"session","version":3,"id":"intact-empty-tool-call-args","cwd":"/workspace/proj"}`,
		`{"version":1,"model":{"type":"message","id":"tc1e","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-nav-1e","name":"get_status","arguments":{}}]}}}`,

		`{"type":"session","version":3,"id":"intact-tool-call-args","cwd":"/workspace/proj"}`,
		`{"version":1,"model":{"type":"message","id":"tc2","timestamp":"2026-09-01T11:32:42.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-nav-2","name":"read","arguments":{"path":"README.md"}}]}}}`,

		`{"type":"session","version":3,"id":"intact-nav","cwd":"/workspace/proj"}`,
		`{"version":1,"report":{"kind":"ignored"},"navigation":{},"model":{}}`,
		`{"version":1,"model":{"type":"message","id":"ok1","timestamp":"2026-09-01T11:32:43.000Z","message":{"role":"assistant","content":[{"type":"text","text":"full nav reply"}]}}}`,

		`{"type":"session","version":3,"id":"fully-stripped","cwd":"/workspace/proj"}`,
		`{"version":1,"report":{"kind":"canonical","entry":{"id":"fs1","timestamp":"2026-09-01T11:32:44.000Z","type":"message"}},"navigation":{"type":"message","id":"fs1","message":{"role":"user"}},"model":null}`,
		`{"version":1,"model":{"type":"message","id":"fs2","timestamp":"2026-09-01T11:32:45.000Z","message":{"role":"assistant","content":[]}}}`,
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 12)

	gotStripped := make(map[string]bool, len(sources))
	gotMsgCount := make(map[string]int, len(sources))
	for _, src := range sources {
		fp, fpErr := provider.Fingerprint(t.Context(), src)
		require.NoError(t, fpErr)
		outcome, parseErr := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Fingerprint: fp})
		require.NoError(t, parseErr)
		require.Len(t, outcome.Results, 1)
		res := outcome.Results[0].Result
		gotStripped[res.Session.ID] = res.Session.HasOpenClawStrippedNavigation
		gotMsgCount[res.Session.ID] = len(res.Messages)
	}

	assert.True(t, gotStripped["openclaw:main:stripped-user"])
	assert.True(t, gotStripped["openclaw:main:stripped-usage"])
	assert.True(t, gotStripped["openclaw:main:stripped-tool-result"])
	assert.True(t, gotStripped["openclaw:main:stripped-tool-result-spaced-arr"])
	assert.True(t, gotStripped["openclaw:main:stripped-tool-result-spaced-obj"])
	assert.True(t, gotStripped["openclaw:main:stripped-tool-call-args"])
	assert.True(t, gotStripped["openclaw:main:stripped-null-tool-call-args"])
	assert.True(t, gotStripped["openclaw:main:fully-stripped"])
	assert.Zero(t, gotMsgCount["openclaw:main:fully-stripped"])
	assert.False(t, gotStripped["openclaw:main:intact-empty-tool-call-args"])
	assert.False(t, gotStripped["openclaw:main:intact-tool-call-args"])
	assert.False(t, gotStripped["openclaw:main:intact-image-tool-result"])
	assert.False(t, gotStripped["openclaw:main:intact-nav"])
}
