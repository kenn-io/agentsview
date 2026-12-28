package sync

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// countS3Fetches serves objects from a map and counts fetches per URI.
func countS3Fetches(t *testing.T, objects map[string]string) func(string) int {
	t.Helper()
	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	var mu gosync.Mutex
	counts := make(map[string]int)
	sourcefile.FetchS3Object = func(uri string) (io.ReadCloser, error) {
		mu.Lock()
		counts[uri]++
		mu.Unlock()
		content, ok := objects[uri]
		if !ok {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	return func(uri string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[uri]
	}
}

func TestStartWorkersDownloadsSharedS3CodexParentOnce(t *testing.T) {
	const root = "s3://bucket/laptop/raw/codex"
	const parentID = "11111111-1111-4111-8111-111111111111"
	const ts = "2024-01-01T10:00:00Z"
	parentPath := root + "/2026/08/12/rollout-2026-08-12T00-00-00-" +
		parentID + ".jsonl"
	childIDs := []string{
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
	}
	objects := map[string]string{
		parentPath: testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "parent-turn", ts),
		),
	}
	var files []parser.DiscoveredFile
	for _, childID := range childIDs {
		childPath := root + "/2026/08/13/rollout-2026-08-13T00-00-00-" +
			childID + ".jsonl"
		objects[childPath] = testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "parent-turn", ts),
			testjsonl.CodexMsgJSON("user", "replayed parent task", ts),
			testjsonl.CodexMsgJSON("assistant", "replayed parent answer", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", "child-turn-"+childID, "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("user", "child task "+childID, "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("assistant", "child answer", "2024-01-01T10:00:05Z"),
		)
		files = append(files, parser.DiscoveredFile{
			Agent: parser.AgentCodex, Path: childPath, Machine: "laptop",
			SourceSize: int64(len(objects[childPath])), SourceMtime: 1,
		})
	}
	oldFindParent := sourcefile.FindCodexS3ParentSessionObjects
	t.Cleanup(func() { sourcefile.FindCodexS3ParentSessionObjects = oldFindParent })
	sourcefile.FindCodexS3ParentSessionObjects = func(_, _, gotParent string) []parser.S3Object {
		require.Equal(t, parentID, gotParent)
		return []parser.S3Object{{URI: parentPath}}
	}
	fetches := countS3Fetches(t, objects)

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: openTestDB(t), Machine: "central"}})
	firstMessages := make(map[string]string)
	for job := range e.startWorkers(t.Context(), files) {
		require.NoError(t, job.Err)
		require.Len(t, job.Results, 1)
		assert.Zero(t, job.DeferredCount, "the fork parent must resolve for %s", job.path)
		require.NotEmpty(t, job.Results[0].Messages)
		firstMessages[job.Results[0].Session.ID] = job.Results[0].Messages[0].Content
		job.releaseAll()
	}

	assert.Equal(t, 1, fetches(parentPath),
		"children of one parent must share a single parent download")
	for _, file := range files {
		assert.Equal(t, 1, fetches(file.Path))
	}
	assert.Equal(t, map[string]string{
		"laptop~codex:" + childIDs[0]: "child task " + childIDs[0],
		"laptop~codex:" + childIDs[1]: "child task " + childIDs[1],
	}, firstMessages, "replayed parent turns must stay filtered for every child")
}

func TestS3CodexParentCacheMaterialize(t *testing.T) {
	const a = "s3://bucket/raw/codex/a.jsonl"
	const b = "s3://bucket/raw/codex/b.jsonl"
	const missing = "s3://bucket/raw/codex/missing.jsonl"
	objects := map[string]string{a: "aaaa", b: "bbbb"}
	for _, tt := range []struct {
		name     string
		maxBytes int64
		steps    []string
		want     map[string]int
	}{
		{
			name: "reuses a cached object", maxBytes: 1 << 20,
			steps: []string{a, a, b, a}, want: map[string]int{a: 1, b: 1},
		},
		{
			name: "evicts the least recently used object", maxBytes: 4,
			steps: []string{a, b, a}, want: map[string]int{a: 2, b: 1},
		},
		{
			name: "retries a failed download", maxBytes: 1 << 20,
			steps: []string{missing, missing}, want: map[string]int{missing: 2},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fetches := countS3Fetches(t, objects)
			cache := sourcefile.NewS3CodexParentCache(tt.maxBytes)
			cache.TempRoot = t.TempDir()
			for i, uri := range tt.steps {
				dst := filepath.Join(t.TempDir(), filepath.Base(uri))
				err := cache.Materialize(t.Context(), parser.S3Object{URI: uri}, dst)
				if uri == missing {
					require.Error(t, err, "step %d", i)
					assert.NoFileExists(t, dst)
					continue
				}
				require.NoError(t, err, "step %d", i)
				got, err := os.ReadFile(dst)
				require.NoError(t, err)
				assert.Equal(t, objects[uri], string(got))
			}
			for uri, want := range tt.want {
				assert.Equal(t, want, fetches(uri), uri)
			}
			cache.Close()
			leftovers, err := os.ReadDir(cache.TempRoot)
			require.NoError(t, err)
			assert.Empty(t, leftovers, "close must remove the cached files")
		})
	}
}

func TestS3CodexParentCacheRefetchesGrownParent(t *testing.T) {
	const root = "s3://bucket/laptop/raw/codex"
	const parentID = "11111111-1111-4111-8111-111111111111"
	const firstChildID = "22222222-2222-4222-8222-222222222222"
	const secondChildID = "33333333-3333-4333-8333-333333333333"
	const ts = "2024-01-01T10:00:00Z"
	parentPath := root + "/2026/08/12/rollout-2026-08-12T00-00-00-" +
		parentID + ".jsonl"
	childPath := func(childID string) string {
		return root + "/2026/08/13/rollout-2026-08-13T00-00-00-" +
			childID + ".jsonl"
	}
	firstTurn := []string{
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "parent-turn-1", ts),
		testjsonl.CodexMsgJSON("user", "first parent task", ts),
		testjsonl.CodexMsgJSON("assistant", "first parent answer", ts),
	}
	secondTurn := []string{
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "parent-turn-2", ts),
		testjsonl.CodexMsgJSON("user", "second parent task", ts),
		testjsonl.CodexMsgJSON("assistant", "second parent answer", ts),
	}
	parentMeta := testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", ts)
	child := func(childID string, replayed ...string) string {
		lines := []string{
			testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/workspace/project", "codex_cli_rs", ts),
			parentMeta,
		}
		lines = append(lines, replayed...)
		lines = append(lines,
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", "child-turn-"+childID, "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("user", "child task "+childID, "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("assistant", "child answer", "2024-01-01T10:00:05Z"),
		)
		return testjsonl.JoinJSONL(lines...)
	}
	objects := map[string]string{
		parentPath:              testjsonl.JoinJSONL(append([]string{parentMeta}, firstTurn...)...),
		childPath(firstChildID): child(firstChildID, firstTurn...),
		childPath(secondChildID): child(
			secondChildID, append(append([]string{}, firstTurn...), secondTurn...)...,
		),
	}
	oldFindParent := sourcefile.FindCodexS3ParentSessionObjects
	t.Cleanup(func() { sourcefile.FindCodexS3ParentSessionObjects = oldFindParent })
	sourcefile.FindCodexS3ParentSessionObjects = func(_, _, gotParent string) []parser.S3Object {
		require.Equal(t, parentID, gotParent)
		// Like a real listing, report the parent's current size.
		return []parser.S3Object{{URI: parentPath, Size: int64(len(objects[parentPath]))}}
	}
	fetches := countS3Fetches(t, objects)
	discovered := func(childID string) []parser.DiscoveredFile {
		path := childPath(childID)
		return []parser.DiscoveredFile{{
			Agent: parser.AgentCodex, Path: path, Machine: "laptop",
			SourceSize: int64(len(objects[path])), SourceMtime: 1,
		}}
	}
	firstMessage := func(ctx context.Context, e *Engine, childID string) string {
		t.Helper()
		var got string
		for job := range e.startWorkers(ctx, discovered(childID)) {
			require.NoError(t, job.Err)
			require.Len(t, job.Results, 1)
			require.NotEmpty(t, job.Results[0].Messages)
			got = job.Results[0].Messages[0].Content
			job.releaseAll()
		}
		return got
	}

	ctx, closeCache := sourcefile.WithS3CodexParentCache(t.Context())
	t.Cleanup(closeCache)
	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: openTestDB(t), Machine: "central"}})
	assert.Equal(t, "child task "+firstChildID, firstMessage(ctx, e, firstChildID))

	// The parent keeps running and is uploaded again before a later child,
	// forked after its second turn, is processed in the same pass.
	objects[parentPath] = testjsonl.JoinJSONL(
		append(append([]string{parentMeta}, firstTurn...), secondTurn...)...,
	)
	assert.Equal(t, "child task "+secondChildID, firstMessage(ctx, e, secondChildID),
		"a parent that grew since it was cached must be downloaded again")
	assert.Equal(t, 2, fetches(parentPath))
}
