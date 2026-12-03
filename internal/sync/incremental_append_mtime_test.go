package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type growingIncrementalProvider struct {
	parser.Provider
	grow func()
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
	for _, staleFingerprint := range []bool{false, true} {
		name := "matching_fingerprint"
		if staleFingerprint {
			name = "fingerprint_larger_than_stat"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testIncrementalAppendCapturedSize(t, staleFingerprint)
		})
	}
}

func TestCodexIncrementalAppendClampsStaleFingerprint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-019eb791-cf7d-75c1-8439-9ed74c122c01.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("019eb791-cf7d-75c1-8439-9ed74c122c01", "/tmp/proj", "codex_cli_rs", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "start", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	first := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "next", "2024-01-01T10:00:02Z"))
	later := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "later", "2024-01-01T10:00:03Z"))
	appendFile(t, path, first+later)
	large, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, int64(len(initial)+len(first))))
	grown := false
	provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	provider = growingIncrementalProvider{Provider: provider, grow: func() {
		if !grown {
			grown = true
			appendFile(t, path, later)
		}
	}}
	source := parser.SourceRef{Provider: parser.AgentCodex, Key: path, DisplayPath: path, FingerprintKey: path}
	result, applied := engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path},
		parser.SourceFingerprint{Key: path, Size: large.Size(), MTimeNS: large.ModTime().UnixNano()}, nil, "", nil, nil)
	require.True(t, applied)
	require.True(t, grown)
	require.NotNil(t, result.incremental)
	t.Cleanup(result.retentionLease.Release)
	require.Len(t, result.incremental.msgs, 1)
	assert.Equal(t, "next", result.incremental.msgs[0].Content)
	assert.Equal(t, int64(len(initial)+len(first)), result.incremental.fileSize)
	require.NoError(t, engine.writeIncremental(ctx, result.incremental))
	result.retentionLease.Release()
	postRead, err := os.Stat(path)
	require.NoError(t, err)
	result, applied = engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path},
		parser.SourceFingerprint{Key: path, Size: postRead.Size(), MTimeNS: postRead.ModTime().UnixNano()}, nil, "", nil, nil)
	require.True(t, applied)
	require.NotNil(t, result.incremental)
	t.Cleanup(result.retentionLease.Release)
	require.Len(t, result.incremental.msgs, 1)
	assert.Equal(t, "later", result.incremental.msgs[0].Content)
}

func testIncrementalAppendCapturedSize(t *testing.T, staleFingerprint bool) {
	t.Helper()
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
	appendFile(t, path, firstAppend[len(initial):])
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
	fingerprintSize := info1.Size()
	if staleFingerprint {
		// Capture the larger fingerprint, then truncate before the engine stat.
		appendFile(t, path, secondAppend[len(firstAppend):])
		larger, err := os.Stat(path)
		require.NoError(t, err)
		fingerprintSize = larger.Size()
		require.NoError(t, os.Truncate(path, info1.Size()))
		require.NoError(t, os.Chtimes(path, preParseMtime, preParseMtime))
	}
	grown := false
	engine.pathRewriter = func(p string) string {
		if !grown {
			grown = true
			appendFile(t, path, secondAppend[len(firstAppend):])
			require.NoError(t, os.Chtimes(path, readMtime, readMtime))
		}
		return p
	}

	provider, ok := parser.NewProvider(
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
			Key: path, Size: fingerprintSize,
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

	assert.Equal(t, info1.Size(), result.incremental.fileSize)
	assert.Equal(t, info1.ModTime().UnixNano(), result.incremental.fileMtime)
	require.Len(t, result.incremental.msgs, 1)
	assert.Equal(t, "next", result.incremental.msgs[0].Content)
	require.NoError(t, engine.writeIncremental(ctx, result.incremental))
	result.retentionLease.Release()

	result, applied = engine.tryProviderIncrementalAppend(
		ctx, provider, pathRef,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{Key: path, Size: postRead.Size(), MTimeNS: postRead.ModTime().UnixNano()},
		nil, "", nil, nil,
	)
	require.True(t, applied, "the later append must stay incremental")
	require.NotNil(t, result.incremental)
	require.Len(t, result.incremental.msgs, 1)
	assert.Equal(t, "done", result.incremental.msgs[0].Content)
	assert.Equal(t, postRead.Size(), result.incremental.fileSize)
	require.NoError(t, engine.writeIncremental(ctx, result.incremental))
	result.retentionLease.Release()
	assert.True(t, engine.shouldSkipFile(ctx, result.incremental.sessionID, postRead))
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
	appendFile(t, path, builder.String()[len(initial):])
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
