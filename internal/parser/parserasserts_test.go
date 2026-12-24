package parser

// These helpers repeat the ones in parsertest, which imports this package.
// They go away with the last agent parser that still lives here.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func assertDBBackedWatchPlan(
	t *testing.T,
	provider Provider,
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

func assertDBBackedDiscoverFindFingerprint(
	t *testing.T,
	provider Provider,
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
		ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)

	unrelated, err := provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: dbPath + "-backup", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, unrelated)

	found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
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

// assertDiscoveredFiles verifies that the discovered files match the expected filenames and agent type.
func assertDiscoveredFiles(t *testing.T, got []DiscoveredFile, wantFilenames []string, wantAgent AgentType) {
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

func sourceKeys(sources []SourceRef) []string {
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func sourceProjects(sources []SourceRef) []string {
	projects := make([]string, 0, len(sources))
	for _, source := range sources {
		projects = append(projects, source.ProjectHint)
	}
	return projects
}

func sourceDisplayPaths(sources []SourceRef) []string {
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, source.DisplayPath)
	}
	return paths
}

// memoryFreshnessPager serves rows in ascending path order, honoring afterPath
// and limit, and never more than pageSize rows per call when pageSize > 0.
func memoryFreshnessPager(
	rows []StoredMemberFreshness, pageSize int,
) StoredMemberFreshnessPager {
	sorted := append([]StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}

func collectParseEach(
	t *testing.T, provider Provider, req ParseRequest,
) (ParseOutcome, []ParseResultOutcome, error) {
	t.Helper()
	var got []ParseResultOutcome
	outcome, err := ParseEach(t.Context(), provider, req, func(r ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}

func requireRecordedCost(t *testing.T, msg ParsedMessage, want int64) {
	t.Helper()
	cost, ok := msg.RecordedCost()
	require.True(t, ok, "recorded cost missing from %s", msg.TokenUsage)
	assert.Equal(t, money.Money{Microdollars: want}, cost)
}

func assertSessionMeta(t *testing.T, s *ParsedSession, wantID, wantProject string, wantAgent AgentType) {
	t.Helper()

	require.NotNil(t, s, "session is nil")
	assert.Equal(t, wantID, s.ID, "session ID")
	assert.Equal(t, wantProject, s.Project, "project")
	assert.Equal(t, wantAgent, s.Agent, "agent")
}

func assertMessage(t *testing.T, m ParsedMessage, wantRole RoleType, wantContentSnippet string) {
	t.Helper()
	assert.Equal(t, wantRole, m.Role, "role")
	if wantContentSnippet != "" {
		assert.Contains(t, m.Content, wantContentSnippet)
	}
}

func assertToolCall(t *testing.T, i int, got, want ParsedToolCall) {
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

func assertToolCalls(
	t *testing.T, got, want []ParsedToolCall,
) {
	t.Helper()
	if !assert.Len(t, got, len(want), "tool calls count") {
		return
	}
	for i := range want {
		assertToolCall(t, i, got[i], want[i])
	}
}

// checkSQLiteReadModes reads one WAL-mode session through a live store and
// through a read-only snapshot of it.
func checkSQLiteReadModes(
	t *testing.T, newFactory func(AgentDef) ProviderFactory, agent AgentType, sessionID string,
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
			provider, ok := providerFromFactory(newFactory, agent, ProviderConfig{
				Roots: []string{root}, StableSourceSnapshots: stableSnapshot,
			})
			require.True(t, ok)
			discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, discovery.Sources, 1)
			sources, supported, err := ResolveRawSnapshotSessions(t.Context(), provider, discovery.Sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, sources, 1)
			fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err)
			outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Fingerprint: fingerprint})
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

func providerFromFactory(
	newFactory func(AgentDef) ProviderFactory, agent AgentType, cfg ProviderConfig,
) (Provider, bool) {
	def, ok := AgentByType(agent)
	if !ok {
		return nil, false
	}
	return newFactory(def).NewProvider(cfg), true
}

// checkStreamsLargeArchive requires discovery to yield every session without
// buffering more than one batch. A zero batchSize uses the default.
func checkStreamsLargeArchive(t *testing.T, provider Provider, want, batchSize int) {
	t.Helper()
	streaming, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)

	base := t.Context()
	if batchSize > 0 {
		base = context.WithValue(base, streamingDirectoryBatchSizeKey{}, batchSize)
	} else {
		batchSize = streamingDirectoryBatchSize
	}
	maxBuffered := 0
	ctx := WithStreamingDiscoveryBufferObserver(base, func(buffered int) {
		maxBuffered = max(maxBuffered, buffered)
	})
	count := 0
	err := streaming.DiscoverEach(ctx, func(SourceRef) error {
		count++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, want, count)
	assert.LessOrEqual(t, maxBuffered, batchSize)

	stop := errors.New("stop after first source")
	err = streaming.DiscoverEach(t.Context(), func(SourceRef) error {
		return stop
	})
	require.ErrorIs(t, err, stop)
}

var harnessDeliveries = []string{
	`<hook_prompt hook_run_id="stop:abc">Keep working</hook_prompt>`,
	`[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]` + "\nhello",
	`[T3 Code: the agent in T3 thread "abc" on linked environment "work" sent this message, not the user.]` + "\nhello",
	`[T3 Code: scheduled task "daily" sent this prompt, not the user typing in this chat.]` + "\nhello",
	`[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]` + "\nhello",
	`Delegated task node:delegated-task:abc in child thread xyz [completed]: done`,
	`Delegated tasks node:delegated-task:abc need input`,
	`Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:` + "\nupdated",
	`Pull request #1 (https://example.com/pull/1) was merged into main, so T3 Code stopped watching it.`,
	`Pull request #2 (https://example.com/pull/2) was closed without merging, so T3 Code stopped watching it. If it is reopened, call watch_pull_request to watch it again.`,
	`T3 Code stopped watching pull request #3 (https://example.com/pull/3) because it failed to read it from the host 5 times in a row.`,
}

// harnessTexts is one typed prompt followed by harness deliveries.
func harnessTexts() []string {
	return []string{
		"A typed prompt",
		harnessDeliveries[0],
		harnessDeliveries[1],
		harnessDeliveries[3],
		harnessDeliveries[5],
		harnessDeliveries[7],
	}
}

func checkHarnessMessages(t *testing.T, msgs []ParsedMessage, texts []string) {
	t.Helper()
	require.Len(t, msgs, len(texts))
	for i, msg := range msgs {
		assert.Equal(t, texts[i], msg.Content)
		if i == 0 {
			assert.Empty(t, msg.SourceSubtype)
		} else {
			assert.Equal(t, SourceSubtypeHarnessMessage, msg.SourceSubtype, texts[i])
		}
	}
}

// checkHostedSkillNames requires hosted parsing to name a skill after its
// folder, not after the frontmatter a local parse reads.
func checkHostedSkillNames(t *testing.T, parse func(context.Context, string) string) {
	t.Helper()
	path := testkit.WriteTestSkill(t, "visible-folder", "server-only-frontmatter-name")
	// Populate the local cache first: hosted parsing must not expose
	// either freshly read frontmatter or a previous local lookup.
	assert.Equal(t, "server-only-frontmatter-name", parse(t.Context(), path))
	assert.Equal(t, "visible-folder", parse(WithoutFilesystemProjectDiscovery(t.Context()), path))
}

// checkSkillReadPaths requires infer to name only skills with a valid folder.
func checkSkillReadPaths(t *testing.T, infer func(ctx context.Context, input string) string) {
	t.Helper()
	for _, tt := range []struct{ path, want string }{
		{"/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md", ""},
		{"/nix/store/zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt/SKILL.md", "hm_sqlopt"},
		{"/opt/skills/0.3/SKILL.md", ""},
		{"/opt/skills/$s/SKILL.md", ""},
		{"/opt/skills/data-analytics:index/SKILL.md", "data-analytics:index"},
	} {
		for _, ctx := range []context.Context{t.Context(), WithoutFilesystemProjectDiscovery(t.Context())} {
			t.Run(tt.path, func(t *testing.T) {
				assert.Equal(t, tt.want, infer(ctx, `{"file_path":`+testkit.QuoteJSON(t, tt.path)+`}`))
			})
		}
	}
}

// patchInput updates file a and deletes file b.
const patchInput = `{"input":"*** Begin Patch\n*** Update File: a\n-old\n+new\n*** Delete File: b\n*** End Patch"}`

func checkPatchCalls(t *testing.T, msg ParsedMessage) {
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

func projectRootMemoProviderFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	container := filepath.Join(root, "worktrees")
	mainRepo := filepath.Join(container, "main_repo")
	testkit.MustMkdirAll(t, filepath.Join(mainRepo, ".git", "worktrees", "deleted-child"))
	return root, filepath.Join(container, "deleted-child", "src")
}

func assertProjectRootMemoProviderRoute(
	t *testing.T, provider Provider, req ParseRequest,
) {
	t.Helper()

	origStat, origLstat := osStat, osLstat
	defer func() { osStat, osLstat = origStat, origLstat }()
	var calls atomic.Int64
	osStat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origStat(path)
	}
	osLstat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origLstat(path)
	}

	parse := func(ctx context.Context) string {
		outcome, err := provider.Parse(ctx, req)
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		return outcome.Results[0].Result.Session.Project
	}
	assert.Equal(t, "src", parse(WithoutFilesystemProjectDiscovery(t.Context())))
	assert.Zero(t, calls.Load(), "disabled discovery must not inspect local repositories")

	uncachedProject := parse(t.Context())
	uncachedProjectAgain := parse(t.Context())
	uncachedCalls := calls.Load()

	calls.Store(0)
	memoCtx := WithProjectRootMemo(t.Context())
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

func checkCompaction(t *testing.T, sess *ParsedSession, msgs []ParsedMessage, err error, id, summary string) {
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

func checkChangedPathRelevance(t *testing.T, provider Provider, path string, want ChangedPathRelevance) {
	t.Helper()
	relevance, err := ResolveChangedPathRelevance(t.Context(), provider,
		ChangedPathRequest{Path: path, EventKind: "write"})
	require.NoError(t, err)
	assert.Equal(t, want, relevance)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ResolveChangedPathRelevance(ctx, provider, ChangedPathRequest{Path: path})
	assert.ErrorIs(t, err, context.Canceled)
}

// checkSharedContainerScannedOnce fingerprints and parses every session of one
// container inside a reconciliation pass.
func checkSharedContainerScannedOnce(t *testing.T, provider Provider, sessions int) {
	t.Helper()
	scans := 0
	ctx := WithSharedContainerScanObserver(t.Context(), func() { scans++ })
	ctx, cleanup, err := WithReconciliationCache(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	var sources []SourceRef
	err = provider.(StreamingDiscoverer).DiscoverEach(ctx, func(source SourceRef) error {
		sources = append(sources, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, sources, sessions)
	for _, source := range sources {
		fingerprint, err := provider.Fingerprint(ctx, source)
		require.NoError(t, err)
		_, err = provider.Parse(ctx, ParseRequest{Source: source, Fingerprint: fingerprint})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, scans)
}

// dialogueBlocks is an assistant turn whose text quotes parser markers.
const dialogueBlocks = `[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"},{"type":"thinking","thinking":"reasoningneedle"},{"type":"tool_use","id":"call_a","name":"Read","input":{"file_path":"quokka.txt"}}]`

func checkDialogueText(t *testing.T, message ParsedMessage) {
	t.Helper()
	want := "Literal [Read: quokka.txt] [Thinking] quotation"
	assert.Equal(t, new(want), message.DialogueText)
}

func checkTypedPrompt(t *testing.T, s *ParsedSession, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, 1, s.UserMessageCount)
	assert.Equal(t, "review @notes.txt", s.FirstMessage)
}
