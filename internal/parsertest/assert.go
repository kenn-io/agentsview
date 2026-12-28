package parsertest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// These helpers repeat the ones in parsertest, which imports this package.
// They go away with the last agent parser that still lives here.

func AssertDBBackedWatchPlan(
	t *testing.T,
	provider parser.Provider,
	root string,
	dbName string,
) {
	t.Helper()

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, dbName)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, dbName+"-*")
}

func AssertDBBackedDiscoverFindFingerprint(
	t *testing.T,
	provider parser.Provider,
	root, dbPath, rawID string,
) {
	t.Helper()

	virtualPath := dbPath + "#" + rawID
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, virtualPath, discovered[0].DisplayPath)
	assert.Equal(t, virtualPath, discovered[0].FingerprintKey)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)

	unrelated, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-backup", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, unrelated)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.NotZero(t, fingerprint.MTimeNS)
	assert.Empty(t, fingerprint.Hash)
}

// AssertDiscoveredFiles verifies that the discovered files match the expected filenames and agent type.
func AssertDiscoveredFiles(t *testing.T, got []parser.DiscoveredFile, wantFilenames []string, wantAgent parser.AgentType) {
	t.Helper()

	want := make(map[string]bool)
	for _, f := range wantFilenames {
		want[f] = true
	}

	gotMap := make(map[string]bool)
	for _, f := range got {
		base := filepath.Base(f.Path)
		gotMap[base] = true
		assert.Equalf(t, wantAgent, f.Agent, "file %q: agent", base)
	}

	assert.Len(t, got, len(want), "files total")

	for file := range want {
		assert.Truef(t, gotMap[file], "missing expected file: %q", file)
	}

	// Check for unexpected files
	for file := range gotMap {
		assert.Truef(t, want[file], "got unexpected file: %q", file)
	}
}

func SourceKeys(sources []parser.SourceRef) []string {
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func SourceProjects(sources []parser.SourceRef) []string {
	projects := make([]string, 0, len(sources))
	for _, source := range sources {
		projects = append(projects, source.ProjectHint)
	}
	return projects
}

func SourceDisplayPaths(sources []parser.SourceRef) []string {
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, source.DisplayPath)
	}
	return paths
}

func RequireRecordedCost(t *testing.T, msg parser.ParsedMessage, want int64) {
	t.Helper()
	cost, ok := msg.RecordedCost()
	require.True(t, ok, "recorded cost missing from %s", msg.TokenUsage)
	assert.Equal(t, money.Money{Microdollars: want}, cost)
}

func AssertSessionMeta(t *testing.T, s *parser.ParsedSession, wantID, wantProject string, wantAgent parser.AgentType) {
	t.Helper()

	require.NotNil(t, s, "session is nil")
	assert.Equal(t, wantID, s.ID, "session ID")
	assert.Equal(t, wantProject, s.Project, "project")
	assert.Equal(t, wantAgent, s.Agent, "agent")
}

func AssertMessage(t *testing.T, m parser.ParsedMessage, wantRole parser.RoleType, wantContentSnippet string) {
	t.Helper()
	assert.Equal(t, wantRole, m.Role, "role")
	if wantContentSnippet != "" {
		assert.Contains(t, m.Content, wantContentSnippet)
	}
}

func assertToolCall(t *testing.T, i int, got, want parser.ParsedToolCall) {
	t.Helper()
	testkit.AssertToolCallField(t, i, "ToolName", got.ToolName, want.ToolName)
	testkit.AssertToolCallField(t, i, "Category", got.Category, want.Category)
	if want.ToolUseID != "" {
		testkit.AssertToolCallField(t, i, "ToolUseID", got.ToolUseID, want.ToolUseID)
	}
	if want.InputJSON != "" {
		testkit.AssertToolCallField(t, i, "InputJSON", got.InputJSON, want.InputJSON)
	}
	if want.SkillName != "" {
		testkit.AssertToolCallField(t, i, "SkillName", got.SkillName, want.SkillName)
	}
	testkit.AssertToolCallField(t, i, "SubagentSessionID", got.SubagentSessionID, want.SubagentSessionID)
}

func AssertToolCalls(
	t *testing.T, got, want []parser.ParsedToolCall,
) {
	t.Helper()
	if !assert.Len(t, got, len(want), "tool calls count") {
		return
	}
	for i := range want {
		assertToolCall(t, i, got[i], want[i])
	}
}

// CheckSQLiteReadModes reads one WAL-mode session through a live store and
// through a read-only snapshot of it.
func CheckSQLiteReadModes(
	t *testing.T, newFactory func(parser.AgentDef) parser.ProviderFactory, agent parser.AgentType, sessionID string,
	setup func(*testing.T) (database *sql.DB, dbPath string, insert func()),
) {
	t.Helper()
	for _, stableSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("stable=%t", stableSnapshot), func(t *testing.T) {
			database, dbPath, insert := setup(t)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, err := database.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
			require.NoError(t, err)
			insert()
			root := filepath.Dir(dbPath)
			if stableSnapshot {
				// Closing checkpoints the WAL, leaving a self-contained database
				// with the WAL header retained, as an online backup does.
				require.NoError(t, database.Close())
				require.NoError(t, os.Chmod(dbPath, 0o400))
				require.NoError(t, os.Chmod(root, 0o500))
				t.Cleanup(func() { require.NoError(t, os.Chmod(root, 0o700)) })
			}
			provider, ok := NewProvider(newFactory, agent, parser.ProviderConfig{
				Roots: []string{root}, StableSourceSnapshots: stableSnapshot,
			})
			require.True(t, ok)
			discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, discovery.Sources, 1)
			sources, supported, err := parser.ResolveRawSnapshotSessions(t.Context(), provider, discovery.Sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, sources, 1)
			fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fingerprint})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, string(agent)+":"+sessionID, outcome.Results[0].Result.Session.ID)
			assert.Equal(t, "WAL session", outcome.Results[0].Result.Session.FirstMessage)
			// Goose's ordinary discovery also reads watcher watermarks.
			sources, err = provider.Discover(t.Context())
			require.NoError(t, err)
			assert.Len(t, sources, 1)
		})
	}
}

// CheckStreamsLargeArchive requires discovery to yield every session without
// buffering more than one batch. A zero batchSize uses the default.
func CheckStreamsLargeArchive(t *testing.T, provider parser.Provider, want, batchSize int) {
	t.Helper()
	streaming, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)

	base := t.Context()
	if batchSize > 0 {
		base = context.WithValue(base, parser.StreamingDirectoryBatchSizeKey{}, batchSize)
	} else {
		batchSize = parser.StreamingDirectoryBatchSize
	}
	maxBuffered := 0
	ctx := parser.WithStreamingDiscoveryBufferObserver(base, func(buffered int) {
		maxBuffered = max(maxBuffered, buffered)
	})
	count := 0
	err := streaming.DiscoverEach(ctx, func(parser.SourceRef) error {
		count++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, want, count)
	assert.LessOrEqual(t, maxBuffered, batchSize)

	stop := errors.New("stop after first source")
	err = streaming.DiscoverEach(t.Context(), func(parser.SourceRef) error {
		return stop
	})
	require.ErrorIs(t, err, stop)
}

func CheckHarnessMessages(t *testing.T, msgs []parser.ParsedMessage, texts []string) {
	t.Helper()
	require.Len(t, msgs, len(texts))
	for i, msg := range msgs {
		assert.Equal(t, texts[i], msg.Content)
		if i == 0 {
			assert.Empty(t, msg.SourceSubtype)
		} else {
			assert.Equal(t, parser.SourceSubtypeHarnessMessage, msg.SourceSubtype, texts[i])
		}
	}
}

// CheckHostedSkillNames requires hosted parsing to name a skill after its
// folder, not after the frontmatter a local parse reads.
func CheckHostedSkillNames(t *testing.T, parse func(context.Context, string) string) {
	t.Helper()
	path := testkit.WriteTestSkill(t, "visible-folder", "server-only-frontmatter-name")
	// Populate the local cache first: hosted parsing must not expose
	// either freshly read frontmatter or a previous local lookup.
	assert.Equal(t, "server-only-frontmatter-name", parse(t.Context(), path))
	assert.Equal(t, "visible-folder", parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), path))
}

// CheckSkillReadPaths requires infer to name only skills with a valid folder.
func CheckSkillReadPaths(t *testing.T, infer func(ctx context.Context, input string) string) {
	t.Helper()
	for _, tt := range []struct{ path, want string }{
		{"/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md", ""},
		{"/nix/store/zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt/SKILL.md", "hm_sqlopt"},
		{"/opt/skills/0.3/SKILL.md", ""},
		{"/opt/skills/$s/SKILL.md", ""},
		{"/opt/skills/data-analytics:index/SKILL.md", "data-analytics:index"},
	} {
		for _, ctx := range []context.Context{t.Context(), parser.WithoutFilesystemProjectDiscovery(t.Context())} {
			t.Run(tt.path, func(t *testing.T) {
				assert.Equal(t, tt.want, infer(ctx, `{"file_path":`+testkit.QuoteJSON(t, tt.path)+`}`))
			})
		}
	}
}

// PatchInput updates file a and deletes file b.
const PatchInput = `{"input":"*** Begin Patch\n*** Update File: a\n-old\n+new\n*** Delete File: b\n*** End Patch"}`

func CheckPatchCalls(t *testing.T, msg parser.ParsedMessage) {
	t.Helper()
	require.Len(t, msg.ToolCalls, 2)
	for i, call := range msg.ToolCalls {
		assert.Equal(t, []string{"a", "b"}[i], call.FilePath)
		assert.Equal(t, "id", call.ToolUseID)
		assert.Equal(t, "Edit", call.Category)
		require.NotEmpty(t, call.ResultEvents)
		assert.Equal(t, "completed", call.ResultEvents[len(call.ResultEvents)-1].Status)
	}
}

func ProjectRootMemoProviderFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	container := filepath.Join(root, "worktrees")
	mainRepo := filepath.Join(container, "main_repo")
	testkit.MustMkdirAll(t, filepath.Join(mainRepo, ".git", "worktrees", "deleted-child"))
	return root, filepath.Join(container, "deleted-child", "src")
}

func AssertProjectRootMemoProviderRoute(
	t *testing.T, provider parser.Provider, req parser.ParseRequest,
) {
	t.Helper()

	origStat, origLstat := parser.OsStat, parser.OsLstat
	defer func() { parser.OsStat, parser.OsLstat = origStat, origLstat }()
	var calls atomic.Int64
	parser.OsStat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origStat(path)
	}
	parser.OsLstat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origLstat(path)
	}

	parse := func(ctx context.Context) string {
		outcome, err := provider.Parse(ctx, req)
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		return outcome.Results[0].Result.Session.Project
	}
	assert.Equal(t, "src", parse(parser.WithoutFilesystemProjectDiscovery(t.Context())))
	assert.Zero(t, calls.Load(), "disabled discovery must not inspect local repositories")

	uncachedProject := parse(t.Context())
	uncachedProjectAgain := parse(t.Context())
	uncachedCalls := calls.Load()

	calls.Store(0)
	memoCtx := parser.WithProjectRootMemo(t.Context())
	memoProject := parse(memoCtx)
	memoProjectAgain := parse(memoCtx)
	memoCalls := calls.Load()

	assert.Equal(t, uncachedProject, uncachedProjectAgain)
	assert.Equal(t, memoProject, memoProjectAgain)
	assert.Equal(t, uncachedProject, memoProject)
	assert.Greater(t, uncachedCalls, memoCalls)
	assert.Positive(t, memoCalls)
	t.Logf("provider=%s uncached_calls=%d memo_calls=%d project=%s",
		provider.Definition().Type, uncachedCalls, memoCalls, memoProject)
}

func CheckCompaction(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage, err error, id, summary string) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, id, sess.ID)
	assert.Equal(t, 1, sess.UserMessageCount)
	require.Len(t, msgs, 2)
	assert.Equal(t, 1, msgs[1].Ordinal)
	assert.True(t, msgs[1].IsCompactBoundary)
	assert.True(t, msgs[1].IsSystem)
	assert.Equal(t, summary, msgs[1].Content)
}

func CheckChangedPathRelevance(t *testing.T, provider parser.Provider, path string, want parser.ChangedPathRelevance) {
	t.Helper()
	relevance, err := parser.ResolveChangedPathRelevance(t.Context(), provider,
		parser.ChangedPathRequest{Path: path, EventKind: "write"})
	require.NoError(t, err)
	assert.Equal(t, want, relevance)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = parser.ResolveChangedPathRelevance(ctx, provider, parser.ChangedPathRequest{Path: path})
	assert.ErrorIs(t, err, context.Canceled)
}

// CheckSharedContainerScannedOnce fingerprints and parses every session of one
// container inside a reconciliation pass.
func CheckSharedContainerScannedOnce(t *testing.T, provider parser.Provider, sessions int) {
	t.Helper()
	scans := 0
	ctx := parser.WithSharedContainerScanObserver(t.Context(), func() { scans++ })
	ctx, cleanup, err := parser.WithReconciliationCache(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	var sources []parser.SourceRef
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		sources = append(sources, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, sources, sessions)
	for _, source := range sources {
		fingerprint, err := provider.Fingerprint(ctx, source)
		require.NoError(t, err)
		_, err = provider.Parse(ctx, parser.ParseRequest{Source: source, Fingerprint: fingerprint})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, scans)
}

// DialogueBlocks is an assistant turn whose text quotes parser markers.
const DialogueBlocks = `[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"},{"type":"thinking","thinking":"reasoningneedle"},{"type":"tool_use","id":"call_a","name":"Read","input":{"file_path":"quokka.txt"}}]`

func CheckDialogueText(t *testing.T, message parser.ParsedMessage) {
	t.Helper()
	want := "Literal [Read: quokka.txt] [Thinking] quotation"
	assert.Equal(t, new(want), message.DialogueText)
}

func CheckTypedPrompt(t *testing.T, s *parser.ParsedSession, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, 1, s.UserMessageCount)
	assert.Equal(t, "review @notes.txt", s.FirstMessage)
}

func EncodePB(fields []testkit.ProtoField) []byte {
	var out []byte
	for _, f := range fields {
		tag := uint64(f.Num<<3) | uint64(f.Wire)
		out = append(out, testkit.EncodeVarint(tag)...)
		switch f.Wire {
		case parser.PbWireVarint:
			out = append(out, testkit.EncodeVarint(f.Varint)...)
		case parser.PbWireBytes:
			out = append(out, testkit.EncodeVarint(uint64(len(f.Bytes)))...)
			out = append(out, f.Bytes...)
		}
	}
	return out
}

// ParseDBBackedAll parses every session in a db-backed agent's database through
// the provider facade (Discover + Fingerprint + Parse), the path production
// uses. It replaces the per-agent whole-database parse free functions
// (ParseForgeDB/ParseWarpDB) that were folded onto the provider, so the legacy
// parse tests exercise the provider rather than a deleted shim.
func ParseDBBackedAll(
	newFactory func(parser.AgentDef) parser.ProviderFactory, agent parser.AgentType, dbPath, machine string,
) ([]parser.ParseResult, error) {
	provider, ok := NewProvider(newFactory, agent, parser.ProviderConfig{
		Roots:   []string{filepath.Dir(dbPath)},
		Machine: machine,
	})
	if !ok {
		return nil, fmt.Errorf("no provider registered for %s", agent)
	}
	sources, err := provider.Discover(context.Background())
	if err != nil {
		return nil, err
	}
	var out []parser.ParseResult
	for _, src := range sources {
		fp, err := provider.Fingerprint(context.Background(), src)
		if err != nil {
			return nil, err
		}
		outcome, err := provider.Parse(context.Background(), parser.ParseRequest{
			Source:      src,
			Fingerprint: fp,
			Machine:     machine,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range outcome.Results {
			out = append(out, r.Result)
		}
	}
	return out, nil
}

// CheckReadsHalfSurrogatePair parses a session whose first message is "cut "
// and half of a surrogate pair. JavaScript apps write half a pair as an escape
// when they cut a text inside an emoji, and one such text must not stop the
// import of its database.
func CheckReadsHalfSurrogatePair(t *testing.T, provider parser.Provider) {
	t.Helper()
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "m"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.NotEmpty(t, outcome.Results[0].Result.Messages)
	assert.Equal(t, "cut \ufffd", outcome.Results[0].Result.Messages[0].Content)
}

// CheckS3ListingFailure lists one S3 root that fails and one that holds a
// session at path, and expects the session and a report of the failure.
func CheckS3ListingFailure(
	t *testing.T, agent parser.AgentType, path string,
	newProvider func(parser.AgentType, parser.ProviderConfig) (parser.Provider, bool),
) {
	t.Helper()
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })
	root := "s3://bucket/laptop/raw/" + string(agent)
	healthy := "s3://bucket/desktop/raw/" + string(agent)
	parser.ListS3Objects = func(r string) ([]parser.S3Object, error) {
		if r != healthy {
			return nil, errors.New("access denied")
		}
		return []parser.S3Object{{URI: healthy + path, Size: 11, LastModified: time.Unix(100, 0)}}, nil
	}
	provider, ok := newProvider(agent, parser.ProviderConfig{Roots: []string{root, healthy}})
	require.True(t, ok)
	ctx, listings := parser.WithS3ListingErrors(t.Context())
	check := func(sources []parser.SourceRef, err error) {
		t.Helper()
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, healthy+path, sources[0].DisplayPath)
	}
	check(provider.Discover(ctx))
	require.Equal(t, []string{"list " + root + ": access denied"}, listings())
	var streamed []parser.SourceRef
	err := provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(src parser.SourceRef) error {
		streamed = append(streamed, src)
		return nil
	})
	check(streamed, err)
	require.Len(t, listings(), 2)
}
