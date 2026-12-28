package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

type growingIncrementalProvider struct {
	parser.Provider
	grow func()
}

func TestCodexIncrementalAppendRequiresReplacementAfterFingerprintShrink(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-019eb791-cf7d-75c1-8439-9ed74c122c01.jsonl")
	meta := testjsonl.CodexSessionMetaJSON("019eb791-cf7d-75c1-8439-9ed74c122c01", "/tmp/proj", "codex_cli_rs", "2024-01-01T10:00:00Z")
	initial := testjsonl.JoinJSONL(meta,
		testjsonl.CodexMsgJSON("user", "start", "2024-01-01T10:00:01Z"))
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	firstAppend := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "next", "2024-01-01T10:00:02Z"))
	laterAppend := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "later", "2024-01-01T10:00:03Z"))
	testutil.AppendFile(t, path, firstAppend+laterAppend)
	captured, err := os.Stat(path)
	require.NoError(t, err)
	// Shrink after the fingerprint, while leaving the stored prefix intact.
	require.NoError(t, os.Truncate(path, int64(len(initial)+len(firstAppend))))

	provider, ok := providers.New(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	source := parser.SourceRef{Provider: parser.AgentCodex, Key: path, DisplayPath: path, FingerprintKey: path}
	result, applied := engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path},
		parser.SourceFingerprint{Key: path, Size: captured.Size(), MTimeNS: captured.ModTime().UnixNano()}, nil, "", nil, nil)
	if result.retentionLease != nil {
		t.Cleanup(result.retentionLease.Release)
	}
	require.False(t, applied, "a smaller Codex source must go through a replacing full parse")
	assert.True(t, result.forceReplace)
	assert.Equal(t, "source shrank after fingerprint", result.fullParseReason)
}

func TestClaudeIncrementalAppendBoundsSidecarGrowth(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "project-a", "session-a.jsonl")
	sidecar := filepath.Join(root, "project-a", "session-a", "tool-results", "output.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("x"), 0o644))
	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"start"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo"}}]}}`,
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	appended := fmt.Sprintf(`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"<persisted-output>"}]},"toolUseResult":{"persistedOutputPath":%q}}`, sidecar)
	testutil.AppendFile(t, path, appended+"\n")
	info, err := os.Stat(path)
	require.NoError(t, err)

	provider, ok := providers.New(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	provider = growingIncrementalProvider{Provider: provider, grow: func() {
		require.NoError(t, os.WriteFile(sidecar, []byte(strings.Repeat("x", 2<<20)), 0o644))
	}}
	source := parser.SourceRef{Provider: parser.AgentClaude, Key: path, DisplayPath: path, FingerprintKey: path}
	result, applied := engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{Key: path, Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}, nil, "", nil, nil)
	require.True(t, applied)
	require.NotNil(t, result.incremental)
	require.NotNil(t, result.retentionLease)
	t.Cleanup(result.retentionLease.Release)

	var parsedResultBytes int64
	for _, msg := range result.incremental.Msgs {
		for _, toolResult := range msg.ToolResults {
			parsedResultBytes += int64(len(toolResult.DecodedContent()))
		}
	}
	for _, link := range result.incremental.Links {
		parsedResultBytes += int64(len(link.ResultContentRaw) + len(link.ResultContentText))
	}
	assert.LessOrEqual(t, parsedResultBytes, result.retentionLease.Weight,
		"parsed sidecar content must fit inside the reservation captured before parsing")
}

func TestClaudePlainAppendDoesNotReserveSplitScanWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "project-a", "large-session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	builder := testjsonl.NewSessionBuilder().AddClaudeUserWithUUID(
		"2024-01-01T10:00:00Z", strings.Repeat("x", 300<<10), "a", "",
	)
	initial := builder.String()
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	builder.AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "next", "b", "a")
	updated := builder.String()
	testutil.AppendFile(t, path, updated[len(initial):])
	captured, err := os.Stat(path)
	require.NoError(t, err)
	testutil.AppendFile(t, path, testjsonl.ClaudeUserJSON(
		strings.Repeat("x", 600<<10), "2024-01-01T10:00:02Z")+"\n")
	provider, ok := providers.New(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	source := parser.SourceRef{Provider: parser.AgentClaude, Key: path, DisplayPath: path, FingerprintKey: path}
	result, applied := engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{Key: path, Size: captured.Size(), MTimeNS: captured.ModTime().UnixNano()}, nil, "", nil, nil)
	require.True(t, applied)
	require.NotNil(t, result.retentionLease)
	t.Cleanup(result.retentionLease.Release)
	assert.Equal(t, engine.writer.RetentionBudget().RetainedBytes(
		captured.Size()-int64(len(initial))), result.retentionLease.RetainedBytes,
		"a plain append should reserve only the captured appended bytes")
	require.NotNil(t, result.incremental)
	require.Len(t, result.incremental.Msgs, 1)
	assert.Equal(t, "next", result.incremental.Msgs[0].Content)
}

func TestClaudeSplitScanDoesNotWaitWhenBudgetCannotExtend(t *testing.T) {
	t.Parallel()
	budget := sessionwrite.NewParseRetentionBudget(1 << 20)
	engine := &Engine{writer: sessionwrite.Writer{ParseRetentionBudget: budget}}
	appendLease, err := budget.Acquire(t.Context(), 1)
	require.NoError(t, err)
	t.Cleanup(appendLease.Release)
	otherWeight := budget.Capacity - appendLease.Weight
	require.True(t, budget.Weighted.TryAcquire(otherWeight))
	otherLease := &sessionwrite.ParseRetentionLease{Budget: budget, Weight: otherWeight}
	t.Cleanup(otherLease.Release)

	lease, err := engine.reserveClaudeSplitScan(
		appendLease, claude.ClaudeSplitScanWindow,
	)
	require.ErrorIs(t, err, errSplitScanNoCapacity)
	assert.Nil(t, lease)
	require.True(t, budget.Weighted.TryAcquire(appendLease.Weight),
		"a failed split scan should release the append lease")
	budget.Weighted.Release(appendLease.Weight)
}

func (p growingIncrementalProvider) ParseIncremental(ctx context.Context, req parser.IncrementalRequest) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	p.grow()
	return p.Provider.ParseIncremental(ctx, req)
}

// TestIncrementalAppendStoresMtimeForTheParsedOffset covers a transcript that
// grows between the engine's pre-parse stat and the parser's read. The first
// sync stores only the captured prefix, and the next sync reads the later
// append without a full reparse.
func TestIncrementalAppendStoresMtimeForTheParsedOffset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "raced-append.jsonl")

	builder := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a")
	initial := builder.String()
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// The append the next sync reacts to. The engine stats the file before
	// parsing, so info1 is the size and mtime it carries into the parse.
	builder.AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "next", "c", "b")
	firstAppend := builder.String()
	testutil.AppendFile(t, path, firstAppend[len(initial):])
	preParseMtime := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	require.NoError(t, os.Chtimes(path, preParseMtime, preParseMtime))
	info1, err := os.Stat(path)
	require.NoError(t, err)

	// Grow the transcript again inside the stat-to-read window. The engine's
	// path rewriter runs after tryProviderIncrementalAppend's stat and before
	// the provider reads, which is exactly that window.
	builder.AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "done", "d", "c")
	secondAppend := builder.String()
	readMtime := preParseMtime.Add(time.Second)
	grown := false
	engine.writer.PathRewriter = func(p string) string {
		if !grown {
			grown = true
			testutil.AppendFile(t, path, secondAppend[len(firstAppend):])
			require.NoError(t, os.Chtimes(path, readMtime, readMtime))
		}
		return p
	}

	provider, ok := providers.New(
		parser.AgentClaude,
		parser.ProviderConfig{Roots: []string{root}, Machine: "local"},
	)
	require.True(t, ok)
	pathRef := parser.SourceRef{
		Provider: parser.AgentClaude, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	result, applied := engine.tryProviderIncrementalAppend(
		ctx, provider, pathRef,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{
			Key: path, Size: info1.Size(),
			MTimeNS: info1.ModTime().UnixNano(),
		},
		nil, "", nil, nil,
	)
	require.True(t, applied, "incremental append must apply")
	require.True(t, grown,
		"the rewriter must run between the stat and the provider read")
	require.NotNil(t, result.incremental)

	postRead, err := os.Stat(path)
	require.NoError(t, err)
	require.Greater(t, postRead.Size(), info1.Size(),
		"the file must have grown after the pre-parse stat")

	assert.Equal(t, info1.Size(), result.incremental.FileSize)
	assert.Equal(t, info1.ModTime().UnixNano(), result.incremental.FileMtime)
	require.Len(t, result.incremental.Msgs, 1)
	assert.Equal(t, "next", result.incremental.Msgs[0].Content)
	require.NoError(t, engine.writer.WriteIncremental(ctx, result.incremental))
	result.retentionLease.Release()

	result, applied = engine.tryProviderIncrementalAppend(
		ctx, provider, pathRef,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{Key: path, Size: postRead.Size(), MTimeNS: postRead.ModTime().UnixNano()},
		nil, "", nil, nil,
	)
	require.True(t, applied, "the later append must stay incremental")
	require.NotNil(t, result.incremental)
	require.Len(t, result.incremental.Msgs, 1)
	assert.Equal(t, "done", result.incremental.Msgs[0].Content)
	assert.Equal(t, postRead.Size(), result.incremental.FileSize)
	require.NoError(t, engine.writer.WriteIncremental(ctx, result.incremental))
	result.retentionLease.Release()
	assert.True(t, engine.shouldSkipFile(ctx, result.incremental.SessionID, postRead))
}

// TestIncrementalAppendUnchangedSourceStillSkips guards the ordinary append
// path: when nothing writes during the parse, the stored size and mtime still
// describe the same moment and the next sync skips the unchanged transcript.
func TestIncrementalAppendUnchangedSourceStillSkips(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "steady-append.jsonl")

	builder := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a")
	initial := builder.String()
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	builder.AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "next", "c", "b")
	testutil.AppendFile(t, path, builder.String()[len(initial):])
	appendedAt := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	require.NoError(t, os.Chtimes(path, appendedAt, appendedAt))

	stats := engine.SyncAll(ctx, nil)
	require.Equal(t, 1, stats.Synced)
	info, err := os.Stat(path)
	require.NoError(t, err)

	inc, found := database.GetSessionForIncremental(
		ctx, path, string(parser.AgentClaude),
	)
	require.True(t, found)
	storedSize, storedMtime, ok := database.GetSessionFileInfo(ctx, inc.ID)
	require.True(t, ok)
	assert.Equal(t, info.Size(), storedSize)
	assert.Equal(t, info.ModTime().UnixNano(), storedMtime)
	assert.True(t, engine.shouldSkipFile(ctx, inc.ID, info),
		"a transcript that did not change must still skip",
	)

	unchanged := engine.SyncAll(ctx, nil)
	assert.Equal(t, 1, unchanged.Skipped,
		"the second sync must skip the unchanged transcript")
	assert.Zero(t, unchanged.Synced)
}
