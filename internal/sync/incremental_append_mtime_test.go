package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestCodexIncrementalAppendReplacesAfterFingerprintShrink(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-019eb791-cf7d-75c1-8439-9ed74c122c01.jsonl")
	meta := testjsonl.CodexSessionMetaJSON("019eb791-cf7d-75c1-8439-9ed74c122c01", "/tmp/proj", "codex_cli_rs", "2024-01-01T10:00:00Z")
	first := testjsonl.CodexMsgJSON("user", "start", "2024-01-01T10:00:01Z")
	prefix := testjsonl.JoinJSONL(meta, first)
	initial := testjsonl.JoinJSONL(meta, first,
		testjsonl.CodexMsgJSON("assistant", "stale tail", "2024-01-01T10:00:02Z"))
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	inc, ok := database.GetSessionForIncremental(ctx, path, string(parser.AgentCodex))
	require.True(t, ok)

	// Keep the stored rows but rewind their cursor, as can happen when the
	// cached parser progress lags the content already present in the archive.
	checkpointOffset := int64(len(prefix))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET file_size = ? WHERE id = ?`, checkpointOffset, inc.ID)
		return err
	}))

	appendFile(t, path, testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
		"assistant", "captured tail", "2024-01-01T10:00:03Z")))
	captured, err := os.Stat(path)
	require.NoError(t, err)
	rewritten := testjsonl.JoinJSONL(meta, first,
		testjsonl.CodexMsgJSON("assistant", "new tail", "2024-01-01T10:00:04Z"))
	require.Greater(t, int64(len(rewritten)), checkpointOffset)
	require.Less(t, int64(len(rewritten)), captured.Size())
	require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))

	provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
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
	assert.Contains(t, result.fullParseReason, "shrank")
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
	appendFile(t, path, appended+"\n")
	info, err := os.Stat(path)
	require.NoError(t, err)

	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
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
	for _, msg := range result.incremental.msgs {
		for _, toolResult := range msg.ToolResults {
			parsedResultBytes += int64(len(toolResult.DecodedContent()))
		}
		for _, call := range msg.ToolCalls {
			for _, event := range call.ResultEvents {
				parsedResultBytes += int64(len(event.Content))
			}
		}
	}
	for _, link := range result.incremental.links {
		parsedResultBytes += int64(len(link.ResultContentRaw) + len(link.ResultContentText))
	}
	for _, update := range result.incremental.toolCallUpdates {
		for _, event := range update.ResultEvents {
			parsedResultBytes += int64(len(event.Content))
		}
	}
	assert.LessOrEqual(t, parsedResultBytes, result.retentionLease.weight,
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
	appendFile(t, path, updated[len(initial):])
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	source := parser.SourceRef{Provider: parser.AgentClaude, Key: path, DisplayPath: path, FingerprintKey: path}
	result, applied := engine.tryProviderIncrementalAppend(ctx, provider, source,
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		parser.SourceFingerprint{Key: path, Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}, nil, "", nil, nil)
	require.True(t, applied)
	require.NotNil(t, result.retentionLease)
	t.Cleanup(result.retentionLease.Release)
	assert.Equal(t, engine.retentionBudget().retainedBytes(
		info.Size()-int64(len(initial))), result.retentionLease.retainedBytes,
		"a plain append should reserve only the captured appended bytes")
}

func TestClaudeSplitScanKeepsAppendLeaseWhileWaiting(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	budget := newParseRetentionBudget(1 << 20)
	engine := &Engine{parseRetentionBudget: budget}
	appendLease, err := budget.acquire(ctx, 1)
	require.NoError(t, err)
	t.Cleanup(appendLease.Release)
	otherWeight := budget.capacity - appendLease.weight
	require.True(t, budget.weighted.TryAcquire(otherWeight))
	otherLease := &parseRetentionLease{budget: budget, weight: otherWeight}
	t.Cleanup(otherLease.Release)

	done := make(chan error, 1)
	go func() {
		_, err := engine.reserveClaudeSplitScan(
			ctx, appendLease, parser.ClaudeSplitScanWindow,
		)
		done <- err
	}()

	select {
	case <-budget.pressureSignal():
	case err := <-done:
		t.Fatalf("split scan should wait for capacity: %v", err)
	}
	assert.False(t, budget.weighted.TryAcquire(appendLease.weight),
		"split scan released the append lease while waiting")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.True(t, budget.weighted.TryAcquire(appendLease.weight),
		"a failed split scan should release the append lease")
	budget.weighted.Release(appendLease.weight)
}

func (p growingIncrementalProvider) ParseIncremental(ctx context.Context, req parser.IncrementalRequest) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	p.grow()
	return p.Provider.ParseIncremental(ctx, req)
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

func TestIncrementalAppendReservationUsesCapturedSize(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "project-a", "captured.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	initial := testjsonl.ClaudeUserJSON("start", "2024-01-01T10:00:00Z") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	engine.parseRetentionBudget = newParseRetentionBudget(2 << 20)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	appendFile(t, path, testjsonl.ClaudeUserJSON("next", "2024-01-01T10:00:01Z")+"\n")
	captured, err := os.Stat(path)
	require.NoError(t, err)
	appendFile(t, path, testjsonl.ClaudeUserJSON(strings.Repeat("x", 600<<10), "2024-01-01T10:00:02Z")+"\n")
	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	lease, err := engine.retentionBudget().acquire(ctx, 1)
	require.NoError(t, err)
	defer lease.Release()
	type result struct {
		value   processResult
		applied bool
	}
	done := make(chan result, 1)
	go func() {
		value, applied := engine.tryProviderIncrementalAppend(ctx, provider, parser.SourceRef{Provider: parser.AgentClaude, Key: path, DisplayPath: path, FingerprintKey: path}, parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path}, parser.SourceFingerprint{Key: path, Size: captured.Size(), MTimeNS: captured.ModTime().UnixNano()}, nil, "", nil, nil)
		done <- result{value, applied}
	}()
	var got result
	select {
	case <-engine.retentionBudget().pressureSignal():
		lease.Release()
		got = <-done
		assert.Fail(t,
			"small captured append waited for another read because later uncaptured bytes were reserved",
		)
	case got = <-done:
	}
	require.True(t, got.applied)
	require.NotNil(t, got.value.incremental)
	defer got.value.retentionLease.Release()
	require.Len(t, got.value.incremental.msgs, 1)
	assert.Equal(t, "next", got.value.incremental.msgs[0].Content)
}

type pausedIncrementalFactory struct {
	inner         parser.ProviderFactory
	selected      string
	started       chan<- error
	release       <-chan struct{}
	selectedReady <-chan struct{}
}

func (f pausedIncrementalFactory) Definition() parser.AgentDef       { return f.inner.Definition() }
func (f pausedIncrementalFactory) Capabilities() parser.Capabilities { return f.inner.Capabilities() }

func (f pausedIncrementalFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return pausedIncrementalReader{Provider: f.inner.NewProvider(cfg), selected: f.selected, started: f.started, release: f.release, selectedReady: f.selectedReady}
}

type pausedIncrementalReader struct {
	parser.Provider
	selected      string
	started       chan<- error
	release       <-chan struct{}
	selectedReady <-chan struct{}
}

func (p pausedIncrementalReader) ParseIncremental(ctx context.Context, req parser.IncrementalRequest) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	if req.Source.DisplayPath == p.selected {
		select {
		case <-p.selectedReady:
		case <-ctx.Done():
			return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, ctx.Err()
		}
		return p.Provider.ParseIncremental(ctx, req)
	}
	f, err := os.Open(req.Source.DisplayPath)
	if err != nil {
		p.started <- err
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, err
	}
	defer f.Close()
	var b [1]byte
	_, err = f.Read(b[:])
	p.started <- err
	if err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, err
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, ctx.Err()
	}
	return p.Provider.ParseIncremental(ctx, req)
}

func TestIncrementalAppendSavesWhileOtherSourcesAreReading(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	database := openTestDB(t)
	root := t.TempDir()
	project := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(project, 0o755))
	paths := []string{filepath.Join(project, "selected.jsonl"), filepath.Join(project, "other-a.jsonl"), filepath.Join(project, "other-b.jsonl")}
	for i, path := range paths {
		content := "start"
		if i == 0 {
			content = strings.Repeat("x", 600<<10)
		}
		require.NoError(t, os.WriteFile(path, []byte(testjsonl.ClaudeUserJSON(content, "2024-01-01T10:00:00Z")+"\n"), 0o644))
	}
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	started := make(chan error, 2)
	release := make(chan struct{})
	selectedReady := make(chan struct{})
	engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{pausedIncrementalFactory{inner: factory, selected: paths[0], started: started, release: release, selectedReady: selectedReady}}})
	t.Cleanup(engine.Close)
	engine.workerCountOverride = 3
	engine.parseRetentionBudget = newParseRetentionBudget(2 << 20)
	require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
	for _, path := range paths {
		appendFile(t, path, testjsonl.ClaudeUserJSON("next", "2024-01-01T10:00:01Z")+"\n")
	}
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(ctx, paths) }()
	released, finished := false, false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
		if !finished {
			cancel()
			<-done
		}
		cancel()
	})
	for range 2 {
		require.NoError(t, <-started)
	}
	close(selectedReady)
	// Keep this only as a hang guard; the other reads stay blocked until release.
	require.Eventually(t, func() bool {
		messages, err := database.GetMessages(ctx, "selected", 0, 10, true)
		return err == nil && len(messages) == 2 && messages[1].Content == "next"
	}, 30*time.Second, 10*time.Millisecond, "selected message must be saved while other reads remain open")
	close(release)
	released = true
	err := <-done
	finished = true
	require.NoError(t, err)
}
