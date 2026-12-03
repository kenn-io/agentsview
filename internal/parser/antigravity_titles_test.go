package parser

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestAntigravityTitleCacheExpiresMatchingMarkers(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	priorNow := sqliteTitleNow
	sqliteTitleNow = func() time.Time { return now }
	t.Cleanup(func() { sqliteTitleNow = priorNow })
	store := filepath.Join(t.TempDir(), AntigravitySummariesDBName)
	conn, err := sql.Open("sqlite3", store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), testjsonl.AntigravityTitleSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; INSERT INTO conversation_summaries VALUES ('conversation-a', 'First')`)
	require.NoError(t, err)
	checkpoint := func() {
		_, err := conn.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
		require.NoError(t, err)
		for _, path := range []string{store, store + "-wal"} {
			require.NoError(t, os.Chtimes(path, now, now))
		}
	}
	checkpoint()
	titles, _, err := AntigravityStoreTitles(t.Context(), store)
	require.NoError(t, err)
	require.Equal(t, "First", titles["conversation-a"])
	before, ok := StatSQLiteContainerState(store)
	require.True(t, ok)
	_, err = conn.ExecContext(t.Context(), "UPDATE conversation_summaries SET title = 'Later'")
	require.NoError(t, err)
	checkpoint()
	after, ok := StatSQLiteContainerState(store)
	require.True(t, ok)
	require.Equal(t, before, after)
	titles, _, err = AntigravityStoreTitles(t.Context(), store)
	require.NoError(t, err)
	assert.Equal(t, "First", titles["conversation-a"])
	now = now.Add(SQLiteContainerDigestVerifyInterval)
	titles, _, err = AntigravityStoreTitles(t.Context(), store)
	require.NoError(t, err)
	assert.Equal(t, "Later", titles["conversation-a"])
}

func TestAntigravityCLISessionRoot(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	root := filepath.Join(t.TempDir(), "profile", "antigravity-acp")
	tests := []struct {
		name     string
		path     string
		wantRoot string
		wantOK   bool
	}{
		{
			name:     "conversation db",
			path:     filepath.Join(root, "conversations", id+".db"),
			wantRoot: root,
			wantOK:   true,
		},
		{
			name:     "conversation pb",
			path:     filepath.Join(root, "conversations", id+".pb"),
			wantRoot: root,
			wantOK:   true,
		},
		{
			name:     "implicit pb",
			path:     filepath.Join(root, "implicit", id+".pb"),
			wantRoot: root,
			wantOK:   true,
		},
		{
			name:   "implicit db rejected",
			path:   filepath.Join(root, "implicit", id+".db"),
			wantOK: false,
		},
		{
			name:   "unrelated file",
			path:   filepath.Join(root, AntigravitySummariesDBName),
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotRoot, ok := AntigravityCLISessionRoot(tc.path)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantRoot, gotRoot)
		})
	}
}

func TestAntigravityCLITitleStoreOwner(t *testing.T) {
	base := t.TempDir()
	direct := filepath.Join(base, "direct")
	require.NoError(t, os.MkdirAll(filepath.Join(direct, "conversations"), 0o755))
	container := filepath.Join(base, ".t3", "userdata", "providers", "antigravity")
	singleProfile := filepath.Join(base, "single-profile")
	directContainer := filepath.Join(base, "harness-profiles")

	tests := []struct {
		name  string
		root  string
		store string
		want  bool
	}{
		{
			name:  "direct root store",
			root:  direct,
			store: filepath.Join(direct, AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "nested instance store",
			root:  container,
			store: filepath.Join(container, "abc123", "antigravity-acp", AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "single profile store",
			root:  singleProfile,
			store: filepath.Join(singleProfile, "antigravity-acp", AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "direct instance container store",
			root:  directContainer,
			store: filepath.Join(directContainer, "work", AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "nested scratch file rejected",
			root:  container,
			store: filepath.Join(container, "abc123", "antigravity-acp", "brain", "id", "scratch", AntigravitySummariesDBName),
			want:  false,
		},
		{
			name:  "unrelated filename rejected",
			root:  direct,
			store: filepath.Join(direct, "other.db"),
			want:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AntigravityCLITitleStoreOwner(tc.root, tc.store))
		})
	}
}

func TestAntigravityCLIDirectRootWatchPlanIncludesTitleStore(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "conversations"), 0o755))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)

	var foundRoot bool
	for _, wr := range plan.Roots {
		if samePath(wr.Path, root) {
			foundRoot = true
			assert.Contains(t, wr.IncludeGlobs, AntigravitySummariesDBName)
			assert.Contains(t, wr.IncludeGlobs, AntigravitySummariesDBName+"-wal")
		}
	}
	assert.True(t, foundRoot, "expected watch root for %s", root)
}

func TestPreservesStoredSessionNameAntigravityCLI(t *testing.T) {
	assert.True(t, PreservesStoredSessionName(ParsedSession{
		Agent:              AgentAntigravityCLI,
		SessionNamePresent: false,
	}))
	assert.False(t, PreservesStoredSessionName(ParsedSession{
		Agent:              AgentAntigravityCLI,
		SessionName:        "Title",
		SessionNamePresent: true,
	}))
}

func TestParseAntigravityAnnotationTitle(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{
			name:   "simple title",
			input:  `title:"Optimize Daemon Startup Speed"`,
			want:   "Optimize Daemon Startup Speed",
			wantOK: true,
		},
		{
			name:   "with timestamp field and comment",
			input:  "# annotation\nlast_user_view_time:{seconds:1779326586 nanos:0}\ntitle: \"Fix \\\"Quotes\\\" & Backslash \\\\\"",
			want:   `Fix "Quotes" & Backslash \`,
			wantOK: true,
		},
		{
			name:   "octal utf8 and unicode escapes",
			input:  `title:"Part \342\200\224 \u0041\x21"`,
			want:   "Part — A!",
			wantOK: true,
		},
		{
			name:   "adjacent concatenated literals",
			input:  `title: "First " "Second"`,
			want:   "First Second",
			wantOK: true,
		},
		{
			name:   "nested title ignored when top-level title follows",
			input:  `meta { title: "Nested Wrong" } subtitle: "Also Wrong" title: "Real Title"`,
			want:   "Real Title",
			wantOK: true,
		},
		{
			name:   "only nested title ignored",
			input:  `meta { title: "Nested Wrong" }`,
			wantOK: false,
		},
		{
			name:   "only timestamp present",
			input:  `last_user_view_time:{seconds:1779326586 nanos:0}`,
			wantOK: false,
		},
		{
			name:   "blank title rejected",
			input:  `title:"   "`,
			wantOK: false,
		},
		{
			name:   "unterminated string rejected",
			input:  `title:"unterminated`,
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseAntigravityAnnotationTitle(tc.input)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAntigravityAnnotationTitleStore(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	base := t.TempDir()
	direct := filepath.Join(base, "direct")
	require.NoError(t, os.MkdirAll(filepath.Join(direct, "conversations"), 0o755))
	container := filepath.Join(base, ".t3", "userdata", "providers", "antigravity")

	tests := []struct {
		name      string
		agent     AgentType
		root      string
		path      string
		wantStore string
		wantOK    bool
	}{
		{
			name:      "ide direct annotation",
			agent:     AgentAntigravity,
			root:      direct,
			path:      filepath.Join(direct, "annotations", id+".pbtxt"),
			wantStore: filepath.Join(direct, AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:      "cli direct annotation",
			agent:     AgentAntigravityCLI,
			root:      direct,
			path:      filepath.Join(direct, "annotations", id+".pbtxt"),
			wantStore: filepath.Join(direct, AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:      "cli nested container annotation",
			agent:     AgentAntigravityCLI,
			root:      container,
			path:      filepath.Join(container, "inst-a", "antigravity-acp", "annotations", id+".pbtxt"),
			wantStore: filepath.Join(container, "inst-a", "antigravity-acp", AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:   "nested scratch annotations rejected",
			agent:  AgentAntigravityCLI,
			root:   container,
			path:   filepath.Join(container, "inst-a", "antigravity-acp", "brain", id, "annotations", id+".pbtxt"),
			wantOK: false,
		},
		{
			name:   "non-pbtxt file rejected",
			agent:  AgentAntigravityCLI,
			root:   direct,
			path:   filepath.Join(direct, "annotations", id+".json"),
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, ok := AntigravityAnnotationTitleStore(tc.agent, tc.root, tc.path)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantStore, store)
		})
	}
}

func TestT3CodeStateDBForAntigravityCLIRoot(t *testing.T) {
	base := t.TempDir()
	userData := filepath.Join(base, ".t3", "userdata")
	container := filepath.Join(userData, "providers", "antigravity")
	wantDB := filepath.Join(userData, T3CodeStateDBName)

	tests := []struct {
		name   string
		root   string
		want   string
		wantOK bool
	}{
		{
			name:   "nested instance antigravity-acp",
			root:   filepath.Join(container, "hash123", "antigravity-acp"),
			want:   wantDB,
			wantOK: true,
		},
		{
			name:   "nested instance antigravity-cli",
			root:   filepath.Join(container, "hash123", "antigravity-cli"),
			want:   wantDB,
			wantOK: true,
		},
		{
			name:   "single profile antigravity-acp",
			root:   filepath.Join(container, "antigravity-acp"),
			want:   wantDB,
			wantOK: true,
		},
		{
			name:   "direct instance root under container",
			root:   filepath.Join(container, "hash123"),
			want:   wantDB,
			wantOK: true,
		},
		{
			name:   "standalone antigravity-cli root",
			root:   filepath.Join(base, ".gemini", "antigravity-cli"),
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := T3CodeStateDBForAntigravityCLIRoot(tc.root)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func writeTestT3StateDB(t *testing.T, dbPath string, rows []struct {
	threadID         string
	providerThreadID string
	driver           string
	nativeID         string
	title            string
	updatedAt        string
	deletedAt        *string
},
) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	_, err = conn.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE IF NOT EXISTS orchestration_v2_projection_threads (
			thread_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			deleted_at TEXT
		);
		CREATE TABLE IF NOT EXISTS orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY,
			thread_id TEXT NOT NULL,
			driver TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			payload_json TEXT NOT NULL
		);
	`)
	require.NoError(t, err)
	for _, r := range rows {
		_, err = conn.ExecContext(t.Context(),
			`INSERT OR REPLACE INTO orchestration_v2_projection_threads (thread_id, title, deleted_at) VALUES (?, ?, ?)`,
			r.threadID, r.title, r.deletedAt,
		)
		require.NoError(t, err)
		payload := `{"nativeThreadRef":{"driver":"` + r.driver + `","nativeId":"` + r.nativeID + `","strength":"strong"}}`
		_, err = conn.ExecContext(t.Context(),
			`INSERT OR REPLACE INTO orchestration_v2_projection_provider_threads (provider_thread_id, thread_id, driver, updated_at, payload_json) VALUES (?, ?, ?, ?, ?)`,
			r.providerThreadID, r.threadID, r.driver, r.updatedAt, payload,
		)
		require.NoError(t, err)
	}
}

func TestAntigravityResolvedTitlesPrecedence(t *testing.T) {
	base := t.TempDir()
	userData := filepath.Join(base, ".t3", "userdata")
	root := filepath.Join(userData, "providers", "antigravity", "inst-a", "antigravity-acp")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "annotations"), 0o755))

	const (
		idSummary = "11111111-1111-1111-1111-111111111111"
		idAnn     = "22222222-2222-2222-2222-222222222222"
		idT3      = "33333333-3333-3333-3333-333333333333"
		idBlank   = "44444444-4444-4444-4444-444444444444"
		idOther   = "55555555-5555-5555-5555-555555555555"
	)

	storePath := filepath.Join(root, AntigravitySummariesDBName)
	conn, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), testjsonl.AntigravityTitleSchema)
	require.NoError(t, err)
	for _, pair := range [][2]string{
		{idSummary, "Summary Title"},
		{idAnn, ""},
		{idT3, ""},
		{idBlank, ""},
	} {
		_, err = conn.ExecContext(t.Context(), `INSERT INTO conversation_summaries VALUES (?, ?)`, pair[0], pair[1])
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close())

	require.NoError(t, os.WriteFile(filepath.Join(root, "annotations", idSummary+".pbtxt"), []byte(`title:"Annotation Summary"`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "annotations", idAnn+".pbtxt"), []byte(`title:"Annotation Title"`), 0o600))

	deleted := "2026-12-03T10:00:00Z"
	t3Path := filepath.Join(userData, T3CodeStateDBName)
	writeTestT3StateDB(t, t3Path, []struct {
		threadID         string
		providerThreadID string
		driver           string
		nativeID         string
		title            string
		updatedAt        string
		deletedAt        *string
	}{
		{threadID: "t-sum", providerThreadID: "pt-sum", driver: "antigravity", nativeID: idSummary, title: "T3 Summary", updatedAt: "2026-12-03T12:00:00Z"},
		{threadID: "t-ann", providerThreadID: "pt-ann", driver: "antigravity", nativeID: idAnn, title: "T3 Ann", updatedAt: "2026-12-03T12:00:00Z"},
		{threadID: "t-t3-del", providerThreadID: "pt-t3-del", driver: "antigravity", nativeID: idT3, title: "Deleted Newer T3", updatedAt: "2026-12-03T14:00:00Z", deletedAt: &deleted},
		{threadID: "t-t3-old", providerThreadID: "pt-t3-old", driver: "antigravity", nativeID: idT3, title: "Older Live T3", updatedAt: "2026-12-03T11:00:00Z"},
		{threadID: "t-t3-new", providerThreadID: "pt-t3-new", driver: "antigravity", nativeID: idT3, title: "Live T3 Title", updatedAt: "2026-12-03T13:00:00Z"},
		{threadID: "t-other", providerThreadID: "pt-other", driver: "claudeAgent", nativeID: idOther, title: "Claude Title", updatedAt: "2026-12-03T13:00:00Z"},
	})

	titles, _, fallbackErr, err := AntigravityResolvedTitles(t.Context(), AgentAntigravityCLI, storePath)
	require.NoError(t, err)
	require.NoError(t, fallbackErr)
	assert.Equal(t, "Summary Title", titles[idSummary], "non-empty summary title beats annotation and T3")
	assert.Equal(t, "Annotation Title", titles[idAnn], "annotation title fills blank summary and beats T3")
	assert.Equal(t, "Live T3 Title", titles[idT3], "T3 live latest title fills blank summary without annotation")
	blankVal, hasBlank := titles[idBlank]
	assert.True(t, hasBlank, "blank summary without fallbacks keeps blank entry so blankClears works")
	assert.Empty(t, blankVal)
	assert.NotContains(t, titles, idOther, "non-antigravity T3 drivers are excluded")

	// A corrupt T3 DB preserves non-empty titles, drops blank entries so stored
	// titles are not cleared, and surfaces fallbackErr.
	InvalidateT3CodeTitles(t3Path)
	require.NoError(t, os.WriteFile(t3Path, []byte("not a sqlite database"), 0o600))
	titles, _, fallbackErr, err = AntigravityResolvedTitles(t.Context(), AgentAntigravityCLI, storePath)
	require.NoError(t, err)
	require.Error(t, fallbackErr)
	assert.Equal(t, "Summary Title", titles[idSummary])
	assert.Equal(t, "Annotation Title", titles[idAnn])
	assert.NotContains(t, titles, idBlank, "blank summary entries must be suppressed when a fallback fails to read")
	assert.NotContains(t, titles, idT3)
}

func TestT3CodeAntigravityTitlesCooldownAndMissRefresh(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	priorNow := t3CodeTitleNow
	t3CodeTitleNow = func() time.Time { return now }
	t.Cleanup(func() { t3CodeTitleNow = priorNow })

	const (
		idA = "aaaaaaaa-1111-1111-1111-111111111111"
		idB = "bbbbbbbb-2222-2222-2222-222222222222"
	)
	t3Path := filepath.Join(t.TempDir(), T3CodeStateDBName)
	// Keep one WAL writer connection open, matching a live T3 Code server so
	// commits append frames to statev2.sqlite-wal instead of truncating on close.
	writer, err := sql.Open("sqlite3", t3Path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE orchestration_v2_projection_threads (
			thread_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			deleted_at TEXT
		);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY,
			thread_id TEXT NOT NULL,
			driver TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			payload_json TEXT NOT NULL
		);
	`)
	require.NoError(t, err)
	upsert := func(threadID, providerThreadID, nativeID, title, updatedAt string) {
		t.Helper()
		_, err := writer.ExecContext(t.Context(),
			`INSERT OR REPLACE INTO orchestration_v2_projection_threads (thread_id, title, deleted_at) VALUES (?, ?, NULL)`,
			threadID, title,
		)
		require.NoError(t, err)
		payload := `{"nativeThreadRef":{"driver":"antigravity","nativeId":"` + nativeID + `","strength":"strong"}}`
		_, err = writer.ExecContext(t.Context(),
			`INSERT OR REPLACE INTO orchestration_v2_projection_provider_threads (provider_thread_id, thread_id, driver, updated_at, payload_json) VALUES (?, ?, 'antigravity', ?, ?)`,
			providerThreadID, threadID, updatedAt, payload,
		)
		require.NoError(t, err)
	}
	upsert("t-a", "pt-a", idA, "Title A", "2026-12-03T12:00:00Z")

	titles, stateA, err := T3CodeAntigravityTitles(t.Context(), t3Path)
	require.NoError(t, err)
	require.Equal(t, "Title A", titles[idA])

	// Advance statev2.sqlite-wal within the cooldown window.
	now = now.Add(5 * time.Second)
	upsert("t-a", "pt-a", idA, "Title A Renamed", "2026-12-03T12:00:05Z")
	upsert("t-b", "pt-b", idB, "Title B", "2026-12-03T12:00:05Z")
	stateB, ok := StatSQLiteContainerState(t3Path)
	require.True(t, ok)
	require.NotEqual(t, stateA, stateB)

	// Bulk read inside cooldown reuses cached map.
	titles, _, err = T3CodeAntigravityTitles(t.Context(), t3Path)
	require.NoError(t, err)
	assert.Equal(t, "Title A", titles[idA])
	assert.NotContains(t, titles, idB)

	// Per-ID parse lookup for missing idB refreshes immediately because state moved.
	gotB, err := t3CodeAntigravityTitleForID(t.Context(), t3Path, idB)
	require.NoError(t, err)
	assert.Equal(t, "Title B", gotB)

	// After cooldown elapses, bulk read picks up later writes too.
	now = now.Add(T3CodeTitleCacheMinRefreshInterval)
	upsert("t-a", "pt-a", idA, "Title A Final", "2026-12-03T12:01:00Z")
	titles, _, err = T3CodeAntigravityTitles(t.Context(), t3Path)
	require.NoError(t, err)
	assert.Equal(t, "Title A Final", titles[idA])
}
