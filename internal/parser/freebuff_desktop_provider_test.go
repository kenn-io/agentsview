package parser

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFreebuffDesktopThreadIDsAreUniqueAcrossProjectStores(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	newFreebuffDesktopTestStore(t, root, "demo-a").write(t,
		freebuffDesktopTestThread{
			ID:    "72a23027-f0e4-4d1e-9c1a-1b2c3d4e5f60",
			Title: "A", CreatedAt: freebuffDesktopTestTS,
		},
	)
	newFreebuffDesktopTestStore(t, root, "demo-b").write(t,
		freebuffDesktopTestThread{
			ID:    "9b771c31-11ab-4a90-8f2e-5d6c7b8a9e01",
			Title: "B", CreatedAt: freebuffDesktopTestTS,
		},
	)
	// The provider expands the projects root when it is constructed, so the
	// stores must exist first; the sync engine rebuilds the provider per pass.
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{root}})

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2,
		"two project stores contribute one source each")

	// The session id is <prefix>:<thread id> with no project discriminator, so
	// two stores must not share a thread id.
	seen := map[string]SourceRef{}
	for _, source := range sources {
		previous, clash := seen[source.Opaque.(dbBackedSource).SessionID]
		require.Falsef(t, clash,
			"thread id %q is claimed by both %s and %s; session IDs would "+
				"collide",
			source.Opaque.(dbBackedSource).SessionID,
			previous.DisplayPath, source.DisplayPath,
		)
		seen[source.Opaque.(dbBackedSource).SessionID] = source
	}
}

func TestFreebuffDesktopProviderParseReturnsUsageEvents(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	newFreebuffDesktopTestStore(t, root, "demo").write(t,
		freebuffDesktopTestThread{
			ID: "thread-provider", Title: "Provider",
			Model: "z-ai/glm-5.3-flash", CreatedAt: freebuffDesktopTestTS,
			Outcome: "completed",
			Messages: []freebuffDesktopTestMessage{{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"hi"}`),
				Metrics: freebuffDesktopTestMetrics(4000, 3000, 120, "0", false),
				TS:      freebuffDesktopTestTS,
			}},
		},
	)
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{root}})

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)

	// The sync engine writes usage rows only from ParseResult.UsageEvents.
	result := outcome.Results[0].Result
	require.Len(t, result.UsageEvents, 1)
	require.NotNil(t, result.UsageEvents[0].MessageOrdinal)
	assert.Equal(t, 0, *result.UsageEvents[0].MessageOrdinal)
	assert.Equal(t, 1000, result.UsageEvents[0].InputTokens)
	assert.Equal(t, 3000, result.UsageEvents[0].CacheReadInputTokens)
}

func TestFreebuffDesktopProviderCapabilitiesMatchParserOutput(t *testing.T) {
	caps := freebuffDesktopProviderCapabilities()
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-caps", Title: "Capabilities",
			Model: "z-ai/glm-5.3-flash", Branch: "main", Status: "closed",
			Outcome: "completed", CreatedAt: freebuffDesktopTestTS,
			RootPath: "/workspace/demo",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "z-ai/glm-5.3-flash",
				map[string]string{"call-1": `["ok"]`},
			),
			Messages: []freebuffDesktopTestMessage{
				{
					Role:  "user",
					Parts: freebuffDesktopTestParts(`{"kind":"text","text":"do the thing"}`),
					TS:    freebuffDesktopTestTS,
				},
				{
					Role: "assistant",
					Parts: freebuffDesktopTestParts(
						`{"kind":"reasoning","id":"r-1","text":"thinking"}`,
						`{"kind":"tool","id":"call-1","toolName":"read_files","input":{"paths":["a.go"]}}`,
					),
					Metrics: freebuffDesktopTestMetrics(4000, 3000, 120, "0", false),
					TS:      freebuffDesktopTestTS + 1,
				},
			},
		},
	)

	session, messages := store.parse(t, "thread-caps")
	require.Len(t, messages, 2)

	for name, check := range map[string]struct {
		declared CapabilitySupport
		produced bool
	}{
		"FirstMessage": {caps.Content.FirstMessage, session.FirstMessage != ""},
		"SessionName":  {caps.Content.SessionName, session.SessionName != ""},
		"Cwd":          {caps.Content.Cwd, session.Cwd != ""},
		"GitBranch":    {caps.Content.GitBranch, session.GitBranch != ""},
		"Thinking":     {caps.Content.Thinking, messages[1].HasThinking},
		"ToolCalls":    {caps.Content.ToolCalls, len(messages[1].ToolCalls) > 0},
		"ToolResults": {caps.Content.ToolResults, len(
			messages[1].ToolCalls[0].ResultEvents,
		) > 0},
		"Model":                {caps.Content.Model, messages[1].Model != ""},
		"TerminationStatus":    {caps.Content.TerminationStatus, session.TerminationStatus != ""},
		"AggregateUsageEvents": {caps.Content.AggregateUsageEvents, len(session.UsageEvents) > 0},
	} {
		assert.Equalf(t, CapabilitySupported, check.declared,
			"%s must be declared because the parser sets it", name,
		)
		assert.Truef(t, check.produced,
			"%s is declared but the parser produced no such output", name,
		)
	}
	assert.Equal(t, CapabilityNotApplicable, caps.Content.Relationships,
		"the store records no parent reference between threads")
	assert.Equal(t, CapabilityNotApplicable, caps.Content.MalformedLineCount,
		"a database is not a line stream")
	assert.Empty(t, session.ParentSessionID)
}

func TestFreebuffDesktopDiscoveryStaysUnderTheProjectsRoot(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	elsewhere := newFreebuffDesktopTestStore(t, t.TempDir(), "elsewhere")
	elsewhere.write(t, freebuffDesktopTestThread{
		ID: "outside-thread", Title: "Elsewhere", CreatedAt: freebuffDesktopTestTS,
	})
	newFreebuffDesktopTestStore(t, root, "demo-a").write(t,
		freebuffDesktopTestThread{
			ID: "a", Title: "A", CreatedAt: freebuffDesktopTestTS,
		},
	)
	newFreebuffDesktopTestStore(t, root, "demo-b").write(t,
		freebuffDesktopTestThread{
			ID: "b", Title: "B", CreatedAt: freebuffDesktopTestTS,
		},
	)
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{root}})

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2, "the unrelated store is not a discovery root")
	for _, source := range sources {
		rel, err := filepath.Rel(root, source.DisplayPath)
		require.NoError(t, err)
		assert.Falsef(t, rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)),
			"discovery returned %s outside %s", source.DisplayPath, root,
		)
		assert.Contains(t, rel, FreebuffDesktopDBName)
	}
}

func TestFreebuffDesktopRootsExpandToProjectDirectories(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	first := newFreebuffDesktopTestStore(t, root, "demo-a")
	newFreebuffDesktopTestStore(t, root, "demo-b")

	expanded, origins := normalizeFreebuffDesktopRoots([]string{root})
	require.Len(t, expanded, 2)
	assert.Empty(t, origins,
		"a container root labels itself; it does not collapse onto anything")
	for _, dir := range expanded {
		assert.Equal(t, FreebuffDesktopDBName,
			filepath.Base(freebuffDesktopDBPath(dir)),
		)
		assert.Equal(t, dir, filepath.Dir(freebuffDesktopDBPath(dir)))
	}

	// A root that already holds a store is kept as-is.
	same, sameOrigins := normalizeFreebuffDesktopRoots([]string{first.projectDir})
	assert.Equal(t, []string{first.projectDir}, same)
	assert.Empty(t, sameOrigins)
	// A path to the store file resolves to the directory that owns it, and
	// the configured file survives as that directory's origin so the machine
	// label attached to the file still matches.
	collapsed, collapsedOrigins := normalizeFreebuffDesktopRoots(
		[]string{first.dbPath},
	)
	assert.Equal(t, []string{first.projectDir}, collapsed)
	assert.Equal(t, first.dbPath, collapsedOrigins[first.projectDir])
	// A missing root is an empty expansion, never a discovery failure.
	missing := filepath.Join(root, "absent")
	absent, absentOrigins := normalizeFreebuffDesktopRoots([]string{missing})
	assert.Equal(t, []string{missing}, absent)
	assert.Empty(t, absentOrigins)
}

func TestFreebuffDesktopUnreadableStoreGenerationIsRefused(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	v3Dir := filepath.Join(root, "demo-v3")
	require.NoError(t, os.MkdirAll(v3Dir, 0o755))
	v3, err := sql.Open("sqlite3", filepath.Join(v3Dir, "desktop-v3.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, v3.Close()) })
	_, err = v3.ExecContext(t.Context(),
		freebuffDesktopTestSchema)
	require.NoError(t, err)

	// A future generation is not this provider's business: its directory is
	// never expanded into a root and its file is never read.
	refused, _ := normalizeFreebuffDesktopRoots([]string{root})
	assert.NotContains(t, refused, v3Dir)
	assert.Empty(t, freebuffDesktopDBPath(v3Dir))

	// A v2-named file whose schema is not the shape this parser reads is
	// refused rather than parsed on a guess.
	foreignDir := filepath.Join(root, "demo-foreign")
	require.NoError(t, os.MkdirAll(foreignDir, 0o755))
	foreign, err := sql.Open("sqlite3",
		filepath.Join(foreignDir, FreebuffDesktopDBName))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, foreign.Close()) })
	_, err = foreign.ExecContext(t.Context(),
		`CREATE TABLE unrelated (id TEXT PRIMARY KEY)`)
	require.NoError(t, err)

	_, _, err = parseFreebuffDesktopSession(
		t.Context(),
		filepath.Join(foreignDir, FreebuffDesktopDBName), "anything", "", false,
	)
	require.Error(t, err)
	assert.True(t, freebuffDesktopStoreUnsupported(err),
		"an unrecognized schema is a clean unsupported skip, got %v", err,
	)
	// Discovery treats the same store as empty rather than failing.
	assert.Empty(t, freebuffDesktopSessionIDs(
		t, filepath.Join(foreignDir, FreebuffDesktopDBName),
	))
}

// TestFreebuffDesktopDiscoverySkipsForeignStore proves a store with an
// unreadable schema does not fail the pass for its siblings. The unsupported
// store yields no members and no watermark, so it can never read as an empty
// authoritative container that retires the threads archived from it.
// TestFreebuffDesktopPersistentArchiveFindsStoreUnderContainerRoot proves a
// stored thread stays resolvable when its project directory is gone but the
// configured projects root remains. The root no longer lists a child store, so
// resolution may not depend on the current directory layout.
func TestFreebuffDesktopPersistentArchiveFindsStoreUnderContainerRoot(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	dbPath := filepath.Join(root, "demo-a", FreebuffDesktopDBName)
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{root}})
	resolver, ok := provider.(PersistentArchiveSourceResolver)
	require.True(t, ok)

	physical, found := resolver.PersistentArchiveSource(
		VirtualSourcePath(dbPath, "thread-001"),
		"freebuff-desktop:thread-001",
	)
	require.True(t, found, "the archived store path is under the configured root")
	assert.Equal(t, dbPath, physical)

	sourcePath := VirtualSourcePath(dbPath, "thread-001")
	altID := AltSessionID("freebuff-desktop:thread-001", sourcePath)
	physical, found = resolver.PersistentArchiveSource(sourcePath, altID)
	require.True(t, found,
		"a duplicate thread's path-derived session id resolves to the same store")
	assert.Equal(t, dbPath, physical)
}

// TestFreebuffDesktopPersistentArchiveKeepsAVanishedSiblingStore proves a
// stored thread stays resolvable when its store disappears while another
// project store under the same configured container survives. Expansion only
// lists project directories that currently carry a database, so with a
// surviving sibling the container itself is the only configured evidence that
// the vanished store really was one this provider read.
func TestFreebuffDesktopPersistentArchiveKeepsAVanishedSiblingStore(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	newFreebuffDesktopTestStore(t, root, "demo-a")
	vanished := newFreebuffDesktopTestStore(t, root, "demo-b")
	factory := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	})
	sourcePath := VirtualSourcePath(vanished.dbPath, "thread-001")

	resolver, ok := factory.NewProvider(ProviderConfig{
		Roots: []string{root},
	}).(PersistentArchiveSourceResolver)
	require.True(t, ok)
	physical, found := resolver.PersistentArchiveSource(
		sourcePath, "freebuff-desktop:thread-001",
	)
	require.True(t, found)
	assert.Equal(t, vanished.dbPath, physical)

	// demo-a still holds a store, so expansion no longer lists demo-b.
	require.NoError(t, os.RemoveAll(vanished.projectDir))
	resolver, ok = factory.NewProvider(ProviderConfig{
		Roots: []string{root},
	}).(PersistentArchiveSourceResolver)
	require.True(t, ok)
	physical, found = resolver.PersistentArchiveSource(
		sourcePath, "freebuff-desktop:thread-001",
	)
	require.True(t, found,
		"the configured container still recognizes the vanished store")
	assert.Equal(t, vanished.dbPath, physical)

	outside := filepath.Join(
		filepath.Dir(root), "elsewhere", FreebuffDesktopDBName,
	)
	_, found = resolver.PersistentArchiveSource(
		VirtualSourcePath(outside, "thread-001"),
		"freebuff-desktop:thread-001",
	)
	assert.False(t, found,
		"a store outside every configured root is not this provider's source")
}

// TestFreebuffDesktopReconciliationScopeMapsStoreFileToDirectory proves a
// scope requested by the store file traverses its directory, so a scheduled
// sync can enumerate the threads that file holds.
func TestFreebuffDesktopReconciliationScopeMapsStoreFileToDirectory(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo-a")
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{root}})

	plan, err := provider.ResolveReconciliationScopes(
		t.Context(), ReconciliationScopeRequest{Roots: []string{store.dbPath}},
	)
	require.NoError(t, err)
	require.Len(t, plan.Scopes, 1)
	assert.Equal(t, []string{filepath.Clean(store.projectDir)},
		plan.Scopes[0].TraversalRoots)
}

// TestFreebuffDesktopReconciliationKeepsAConfiguredStoreFileRoot proves a scope
// over a store-file root traverses the file in its configured spelling. The
// provider expands its configured roots onto the directories owning the stores,
// so a scope that handed back only the directory would make the engine rebuild
// discovery without the configured root, and every thread it first reads would
// lose the machine label the operator attached to that file.
func TestFreebuffDesktopReconciliationKeepsAConfiguredStoreFileRoot(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo-a")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-001", Title: "Configured file", CreatedAt: freebuffDesktopTestTS,
	})
	factory := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	})
	provider := factory.NewProvider(ProviderConfig{Roots: []string{store.dbPath}})

	plan, err := provider.ResolveReconciliationScopes(
		t.Context(), ReconciliationScopeRequest{Roots: []string{store.dbPath}},
	)
	require.NoError(t, err)
	require.Len(t, plan.Scopes, 1)
	require.Equal(t, []string{store.dbPath}, plan.Scopes[0].TraversalRoots,
		"the scope must traverse the configured store file")

	// The engine rebuilds the discovery provider from the scope's traversal
	// roots alone, so this is the provider that stamps the label.
	scoped := factory.NewProvider(ProviderConfig{
		Roots: plan.Scopes[0].TraversalRoots,
	})
	discoverer, ok := scoped.(StreamingDiscoverer)
	require.True(t, ok)
	var configured []string
	require.NoError(t, discoverer.DiscoverEach(
		t.Context(), func(source SourceRef) error {
			configured = append(configured, source.ConfiguredRoot)
			return nil
		},
	))
	require.Len(t, configured, 1)
	assert.Equal(t, store.dbPath, configured[0],
		"discovery must keep stamping the configured store file")
}

func TestFreebuffDesktopDiscoverySkipsForeignStore(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	valid := newFreebuffDesktopTestStore(t, root, "demo-valid")
	valid.write(t, freebuffDesktopTestThread{
		ID: "thread-ok", Title: "OK", CreatedAt: freebuffDesktopTestTS,
	})

	foreignDir := filepath.Join(root, "demo-foreign")
	require.NoError(t, os.MkdirAll(foreignDir, 0o755))
	foreignPath := filepath.Join(foreignDir, FreebuffDesktopDBName)
	foreign, err := sql.Open("sqlite3", foreignPath)
	require.NoError(t, err)
	_, err = foreign.ExecContext(t.Context(),
		`CREATE TABLE unrelated (id TEXT PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, foreign.Close())

	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop,
	}).NewProvider(ProviderConfig{Roots: []string{root}})

	refs, err := provider.Discover(t.Context())
	require.NoError(t, err, "an unsupported store must not fail its siblings")
	require.Len(t, refs, 1)
	assert.Contains(t, refs[0].Key, "thread-ok")

	_, found, err := freebuffDesktopSessionFingerprint(
		t.Context(), foreignPath, "anything", false,
	)
	require.NoError(t, err, "an unsupported store is not a read failure")
	assert.False(t, found)
}

func TestFreebuffDesktopFingerprintSeesAnInPlaceEdit(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-fingerprint", Title: "Fingerprint",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		// Start with the run state already present and empty, so the only
		// later change is the tool-result window it grows.
		HarnessState: freebuffDesktopTestRunState(
			"freebuff-desktop-thread-local-v3", "z-ai/glm-5.3-flash", nil,
		),
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"tool","id":"a","toolName":"read_files","input":{}}`,
			),
			Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
			TS:      freebuffDesktopTestTS,
		}},
	})
	hash := func() string {
		t.Helper()
		value, found, err := freebuffDesktopSessionFingerprint(
			t.Context(), store.dbPath, "thread-fingerprint", false,
		)
		require.NoError(t, err)
		require.True(t, found)
		return value
	}

	before := hash()
	assert.Equal(t, before, hash(), "the same store hashes the same way")

	// The desktop app fills a turn's metrics in after its message row exists,
	// and the row's timestamp does not move. Only the content hash sees it.
	_, err := store.db.ExecContext(t.Context(),
		`UPDATE messages SET metrics_json = ? WHERE thread_id = ?`,
		freebuffDesktopTestMetrics(9999, 8888, 77, "0.25", false),
		"thread-fingerprint",
	)
	require.NoError(t, err)
	afterMetrics := hash()
	require.NotEqual(t, before, afterMetrics,
		"setup: the metrics rewrite must be visible to the hash")

	// A tool result that arrives only in the run state must change the hash:
	// no message row moves, so without the run-state member a freshly saved
	// result would look unchanged and never be archived.
	withResult := freebuffDesktopTestRunState(
		"freebuff-desktop-thread-local-v3", "z-ai/glm-5.3-flash",
		map[string]string{"a": `"fresh output"`},
	)
	_, err = store.db.ExecContext(t.Context(),
		`UPDATE threads SET harness_state = ? WHERE id = ?`,
		withResult, "thread-fingerprint",
	)
	require.NoError(t, err)
	assert.NotEqual(t, afterMetrics, hash(),
		"a tool result recorded only in the run state must invalidate the "+
			"fingerprint")
}

func TestFreebuffDesktopProviderSyncSemanticsRequireTheContentHash(t *testing.T) {
	caps := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).Capabilities()

	assert.True(t, caps.Sync.FingerprintHashInCacheKey)
	assert.True(t, caps.Sync.FingerprintHashRequiredForFreshness,
		"a millisecond store that rewrites parts in place needs the content "+
			"hash for freshness",
	)
	assert.Equal(t, CapabilityUnsupported, caps.Source.StoredSourceHints)
	assert.Equal(t, CapabilityUnsupported, caps.Source.ExplicitDeletionOnly,
		"a present store is authoritative for a deleted thread; suppressing "+
			"deletion would keep it forever")
	assert.Equal(t, CapabilityUnsupported, caps.RawCapture.Support,
		"project.json is a parse input and SQLite raw capture carries only "+
			"the database file")
}

// TestFreebuffDesktopSessionMtimeMatchesTheProviderFingerprint pins the one
// number the sync engine's DB-backed change detection compares. Every thread in
// a project shares the store file, so the session must report the thread's own
// logical time rather than the container's physical mtime: the provider reports
// the former as the thread's fingerprint mtime, and a session row carrying the
// latter would make every dedicated pass see every thread as changed.
func TestFreebuffDesktopSessionMtimeMatchesTheProviderFingerprint(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-mtime", Title: "Mtime", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, UpdatedAt: freebuffDesktopTestTS + 500,
		Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{{
			Role:  "assistant",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"a"}`),
			Metrics: freebuffDesktopTestMetrics(
				20, 15, 5, "0", false,
			),
			TS: freebuffDesktopTestTS + 250,
		}},
	})

	session, _ := store.parse(t, "thread-mtime")

	fingerprint, found, err := providerFingerprintForTestStore(
		t, store.dbPath, "thread-mtime",
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, fingerprint, session.File.Mtime,
		"the session and the provider must report the same thread mtime")
	assert.Equal(t,
		freebuffDesktopTestTS+500, fingerprint/int64(time.Millisecond),
		"the newest of the thread's update stamp and its message timestamps",
	)
}

// providerFingerprintForTestStore is the provider's own fingerprint for one
// thread, read the way discovery reads it.
func providerFingerprintForTestStore(
	t *testing.T, dbPath, threadID string,
) (int64, bool, error) {
	t.Helper()
	provider := newFreebuffDesktopProviderFactory(AgentDef{
		Type: AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(ProviderConfig{Roots: []string{filepath.Dir(dbPath)}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	for _, source := range sources {
		if source.Opaque.(dbBackedSource).SessionID != threadID {
			continue
		}
		fingerprint, err := provider.Fingerprint(t.Context(), source)
		if err != nil {
			return 0, false, err
		}
		return fingerprint.MTimeNS, true, nil
	}
	return 0, false, nil
}

func freebuffDesktopSessionIDs(t *testing.T, dbPath string) []string {
	t.Helper()
	var ids []string
	require.NoError(t, forEachFreebuffDesktopSessionMeta(
		t.Context(), dbPath, false,
		func(meta dbBackedSessionMeta) error {
			ids = append(ids, meta.SessionID)
			return nil
		},
	))
	return ids
}
