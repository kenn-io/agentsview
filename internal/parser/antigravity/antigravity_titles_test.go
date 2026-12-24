package antigravity

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestAntigravityTitleCacheExpiresMatchingMarkers(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	priorNow := sourceset.SqliteTitleNow
	sourceset.SqliteTitleNow = func() time.Time { return now }
	t.Cleanup(func() { sourceset.SqliteTitleNow = priorNow })
	store := filepath.Join(t.TempDir(), parser.AntigravitySummariesDBName)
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
	before, ok := parser.StatSQLiteContainerState(store)
	require.True(t, ok)
	_, err = conn.ExecContext(t.Context(), "UPDATE conversation_summaries SET title = 'Later'")
	require.NoError(t, err)
	checkpoint()
	after, ok := parser.StatSQLiteContainerState(store)
	require.True(t, ok)
	require.Equal(t, before, after)
	titles, _, err = AntigravityStoreTitles(t.Context(), store)
	require.NoError(t, err)
	assert.Equal(t, "First", titles["conversation-a"])
	now = now.Add(parser.SQLiteContainerDigestVerifyInterval)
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
			path:   filepath.Join(root, parser.AntigravitySummariesDBName),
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

func TestAntigravityTitleStoreOwner(t *testing.T) {
	base := t.TempDir()
	direct := filepath.Join(base, "direct")
	require.NoError(t, os.MkdirAll(filepath.Join(direct, "conversations"), 0o755))
	container := filepath.Join(base, ".t3", "userdata", "providers", "antigravity")
	singleProfile := filepath.Join(base, "single-profile")
	directContainer := filepath.Join(base, "harness-profiles")

	tests := []struct {
		name  string
		agent parser.AgentType
		root  string
		store string
		want  bool
	}{
		{
			name:  "direct root store",
			agent: parser.AgentAntigravityCLI,
			root:  direct,
			store: filepath.Join(direct, parser.AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "nested instance store",
			agent: parser.AgentAntigravityCLI,
			root:  container,
			store: filepath.Join(container, "abc123", "antigravity-acp", parser.AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "single profile store",
			agent: parser.AgentAntigravityCLI,
			root:  singleProfile,
			store: filepath.Join(singleProfile, "antigravity-acp", parser.AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "direct instance container store",
			agent: parser.AgentAntigravityCLI,
			root:  directContainer,
			store: filepath.Join(directContainer, "work", parser.AntigravitySummariesDBName),
			want:  true,
		},
		{
			name:  "nested scratch file rejected",
			agent: parser.AgentAntigravityCLI,
			root:  container,
			store: filepath.Join(container, "abc123", "antigravity-acp", "brain", "id", "scratch", parser.AntigravitySummariesDBName),
			want:  false,
		},
		{
			name:  "unrelated filename rejected",
			agent: parser.AgentAntigravityCLI,
			root:  direct,
			store: filepath.Join(direct, "other.db"),
			want:  false,
		},
		{name: "IDE nested home", agent: parser.AgentAntigravity, root: container, store: filepath.Join(container, "home", parser.AntigravitySummariesDBName), want: true},
		{name: "IDE direct root", agent: parser.AgentAntigravity, root: direct, store: filepath.Join(direct, parser.AntigravitySummariesDBName), want: true},
		{name: "IDE scratch", agent: parser.AgentAntigravity, root: container, store: filepath.Join(container, "home", "brain", "scratch", parser.AntigravitySummariesDBName)},
		{name: "other agent", agent: parser.AgentClaude, root: direct, store: filepath.Join(direct, parser.AntigravitySummariesDBName)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AntigravityTitleStoreOwner(tc.agent, tc.root, tc.store))
		})
	}
}

func TestAntigravityCLIDirectRootWatchPlanIncludesTitleStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "conversations"), 0o755))
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)

	var foundRoot bool
	for _, wr := range plan.Roots {
		if parser.SamePath(wr.Path, root) {
			foundRoot = true
			assert.Contains(t, wr.IncludeGlobs, parser.AntigravitySummariesDBName)
			assert.Contains(t, wr.IncludeGlobs, parser.AntigravitySummariesDBName+"-wal")
		}
	}
	assert.True(t, foundRoot, "expected watch root for %s", root)
}

func TestPreservesStoredSessionNameAntigravityCLI(t *testing.T) {
	t.Parallel()
	assert.True(t, parser.PreservesStoredSessionName(parser.ParsedSession{
		Agent:              parser.AgentAntigravityCLI,
		SessionNamePresent: false,
	}))
	assert.False(t, parser.PreservesStoredSessionName(parser.ParsedSession{
		Agent:              parser.AgentAntigravityCLI,
		SessionName:        "Title",
		SessionNamePresent: true,
	}))
}

func TestParseAntigravityAnnotationTitle(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantOK  bool
		wantErr bool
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
			name:   "raw invalid byte stripped",
			input:  "title:\"a\xffb\"",
			want:   "ab",
			wantOK: true,
		},
		{
			name:    "unterminated string is an error",
			input:   `title:"unterminated`,
			wantErr: true,
		},
		{
			name:    "truncated after title is an error",
			input:   "title:\"Kept\"\nlast_user_view_time:{seconds:1",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := parseAntigravityAnnotationTitle(tc.input)
			assert.Equal(t, tc.wantErr, err != nil)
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
		agent     parser.AgentType
		root      string
		path      string
		wantStore string
		wantOK    bool
	}{
		{
			name:      "ide direct annotation",
			agent:     parser.AgentAntigravity,
			root:      direct,
			path:      filepath.Join(direct, "annotations", id+".pbtxt"),
			wantStore: filepath.Join(direct, parser.AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:      "cli direct annotation",
			agent:     parser.AgentAntigravityCLI,
			root:      direct,
			path:      filepath.Join(direct, "annotations", id+".pbtxt"),
			wantStore: filepath.Join(direct, parser.AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:      "cli nested container annotation",
			agent:     parser.AgentAntigravityCLI,
			root:      container,
			path:      filepath.Join(container, "inst-a", "antigravity-acp", "annotations", id+".pbtxt"),
			wantStore: filepath.Join(container, "inst-a", "antigravity-acp", parser.AntigravitySummariesDBName),
			wantOK:    true,
		},
		{
			name:   "nested scratch annotations rejected",
			agent:  parser.AgentAntigravityCLI,
			root:   container,
			path:   filepath.Join(container, "inst-a", "antigravity-acp", "brain", id, "annotations", id+".pbtxt"),
			wantOK: false,
		},
		{
			name:   "non-pbtxt file rejected",
			agent:  parser.AgentAntigravityCLI,
			root:   direct,
			path:   filepath.Join(direct, "annotations", id+".json"),
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, gotID, ok := AntigravityAnnotationTitleStore(tc.agent, tc.root, tc.path)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantStore, store)
			wantID := ""
			if tc.wantOK {
				wantID = id
			}
			assert.Equal(t, wantID, gotID)
		})
	}
}

func TestAntigravityResolvedTitlesPrecedence(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.MkdirAll(annDir, 0o755))

	const (
		idSummary = "11111111-1111-1111-1111-111111111111"
		idAnn     = "22222222-2222-2222-2222-222222222222"
		idAnnOnly = "33333333-3333-3333-3333-333333333333"
		idBlank   = "44444444-4444-4444-4444-444444444444"
	)

	storePath := testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{
		idSummary: {Title: "Summary Title"}, idAnn: {}, idBlank: {},
	})

	require.NoError(t, os.WriteFile(filepath.Join(annDir, idSummary+".pbtxt"), []byte(`title:"Annotation Summary"`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnn+".pbtxt"), []byte(`title:"Annotation Title"`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnnOnly+".pbtxt"), []byte(`title:"Annotation Only"`), 0o600))

	titles, _, fallbackErr, err := AntigravityResolvedTitles(t.Context(), storePath)
	require.NoError(t, err)
	require.NoError(t, fallbackErr)
	assert.Equal(t, "Summary Title", titles[idSummary], "non-empty summary title beats annotation")
	assert.Equal(t, "Annotation Title", titles[idAnn], "annotation title fills blank summary")
	assert.Equal(t, "Annotation Only", titles[idAnnOnly], "annotation title applies when summary row is absent")
	blankVal, hasBlank := titles[idBlank]
	assert.True(t, hasBlank, "blank summary without annotation keeps blank entry so blankClears works")
	assert.Empty(t, blankVal)

	// An unreadable annotations directory preserves non-empty summary titles,
	// drops blank entries so stored titles are not cleared, and surfaces fallbackErr.
	require.NoError(t, os.RemoveAll(annDir))
	require.NoError(t, os.WriteFile(annDir, []byte("not a directory"), 0o600))
	titles, _, fallbackErr, err = AntigravityResolvedTitles(t.Context(), storePath)
	require.NoError(t, err)
	require.Error(t, fallbackErr)
	assert.Equal(t, "Summary Title", titles[idSummary])
	assert.NotContains(t, titles, idBlank, "blank summary entries must be suppressed when annotations fail to read")
}

func TestAntigravityResolvedTitlesKeepsReadableAnnotationsWhenOneFails(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root unix")
	}
	const (
		idReadable   = "11111111-1111-1111-1111-111111111111"
		idUnreadable = "22222222-2222-2222-2222-222222222222"
		idNoFile     = "33333333-3333-3333-3333-333333333333"
	)
	root := t.TempDir()
	storePath := testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{
		idReadable: {}, idUnreadable: {}, idNoFile: {},
	})
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.Mkdir(annDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(annDir, idReadable+".pbtxt"), []byte(`title:"Readable"`), 0o600))
	unreadable := filepath.Join(annDir, idUnreadable+".pbtxt")
	require.NoError(t, os.WriteFile(unreadable, []byte(`title:"Hidden"`), 0o600))
	require.NoError(t, os.Chmod(unreadable, 0))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	titles, _, fallbackErr, err := AntigravityResolvedTitles(t.Context(), storePath)
	require.NoError(t, err)
	require.Error(t, fallbackErr)
	assert.Equal(t, map[string]string{idReadable: "Readable", idNoFile: ""}, titles,
		"the unreadable file's blank summary must not clear its name, and other titles still apply")
}

func TestAntigravityResolvedTitlesFor(t *testing.T) {
	const (
		idSummary = "11111111-1111-1111-1111-111111111111"
		idAnn     = "22222222-2222-2222-2222-222222222222"
		idBlank   = "33333333-3333-3333-3333-333333333333"
		idUnknown = "44444444-4444-4444-4444-444444444444"
	)
	ids := []string{idSummary, idAnn, idBlank, idUnknown}
	newRoot := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{
			idSummary: {Title: "Summary Title"}, idAnn: {}, idBlank: {},
		})
		return root
	}

	t.Run("annotations present", func(t *testing.T) {
		root := newRoot(t)
		annDir := filepath.Join(root, "annotations")
		require.NoError(t, os.Mkdir(annDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(annDir, idSummary+".pbtxt"), []byte(`title:"Ignored"`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnn+".pbtxt"), []byte(`title:"Annotation Title"`), 0o600))
		titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), filepath.Join(root, parser.AntigravitySummariesDBName), ids)
		require.NoError(t, err)
		require.NoError(t, fallbackErr)
		assert.Equal(t, map[string]string{
			idSummary: "Summary Title", idAnn: "Annotation Title", idBlank: "",
		}, titles)
	})

	t.Run("annotations absent", func(t *testing.T) {
		root := newRoot(t)
		titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), filepath.Join(root, parser.AntigravitySummariesDBName), ids)
		require.NoError(t, err)
		require.NoError(t, fallbackErr)
		assert.Equal(t, map[string]string{idSummary: "Summary Title", idAnn: "", idBlank: ""}, titles)
	})

	t.Run("malformed annotation keeps the stored name", func(t *testing.T) {
		root := newRoot(t)
		annDir := filepath.Join(root, "annotations")
		require.NoError(t, os.Mkdir(annDir, 0o755))
		// Read mid-rewrite: the title line is whole, the rest is cut off.
		require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnn+".pbtxt"), []byte("title:\"Half\"\nlast_user_view_time:{seconds:1"), 0o600))
		titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), filepath.Join(root, parser.AntigravitySummariesDBName), ids)
		require.NoError(t, err)
		require.Error(t, fallbackErr)
		assert.Equal(t, map[string]string{idSummary: "Summary Title", idBlank: ""}, titles,
			"a malformed annotation must not clear its session's name")
	})

	t.Run("oversized annotation keeps the stored name", func(t *testing.T) {
		root := newRoot(t)
		annDir := filepath.Join(root, "annotations")
		require.NoError(t, os.Mkdir(annDir, 0o755))
		oversized := "title:\"Big\"\n#" + strings.Repeat("x", maxAntigravityAnnotationBytes)
		require.NoError(t, os.WriteFile(filepath.Join(annDir, idAnn+".pbtxt"), []byte(oversized), 0o600))
		titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), filepath.Join(root, parser.AntigravitySummariesDBName), ids)
		require.NoError(t, err)
		require.Error(t, fallbackErr)
		assert.Equal(t, map[string]string{idSummary: "Summary Title", idBlank: ""}, titles,
			"an annotation too large to read must not clear its session's name")
	})

	t.Run("annotations is not a directory", func(t *testing.T) {
		root := newRoot(t)
		require.NoError(t, os.WriteFile(filepath.Join(root, "annotations"), []byte("not a directory"), 0o600))
		titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), filepath.Join(root, parser.AntigravitySummariesDBName), ids)
		require.NoError(t, err)
		require.Error(t, fallbackErr)
		assert.Equal(t, map[string]string{idSummary: "Summary Title"}, titles,
			"blank summaries must not clear names when annotations cannot be listed")
	})
}

func TestAntigravityResolvedTitlesForUnlistableAnnotations(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod permission test requires non-root unix")
	}
	const id = "11111111-1111-1111-1111-111111111111"
	root := t.TempDir()
	storePath := testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{id: {}})
	annDir := filepath.Join(root, "annotations")
	require.NoError(t, os.Mkdir(annDir, 0o755))
	// Traversable but not listable: a lookup of the missing file reports
	// ENOENT, which alone would look like "no title".
	require.NoError(t, os.Chmod(annDir, 0o111))
	t.Cleanup(func() { _ = os.Chmod(annDir, 0o755) })

	titles, fallbackErr, err := AntigravityResolvedTitlesFor(t.Context(), storePath, []string{id})
	require.NoError(t, err)
	require.Error(t, fallbackErr)
	assert.Empty(t, titles, "a blank summary must not clear the name when annotations cannot be listed")

	all, _, fallbackErr, err := AntigravityResolvedTitles(t.Context(), storePath)
	require.NoError(t, err)
	require.Error(t, fallbackErr)
	assert.Empty(t, all)
}
