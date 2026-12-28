package sync

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProcessS3SessionNamespacesIDsBySourceMachine(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/shared-id.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, missingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)

	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sess, err := database.GetSessionFull(t.Context(), "laptop~shared-id")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "laptop", sess.Machine)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
	raw, err := database.GetSessionFull(t.Context(), "shared-id")
	require.NoError(t, err)
	assert.Nil(t, raw)
}

func TestProcessS3CodexNamespacesIDsBySourceMachine(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/codex/2026/06/24/rollout-2026-06-24T00-00-00-abc.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", "abc", "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, missingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	t.Cleanup(res.releaseStaged)
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)

	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sess, err := database.GetSessionFull(t.Context(), "laptop~codex:abc")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "laptop", sess.Machine)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
	raw, err := database.GetSessionFull(t.Context(), "codex:abc")
	require.NoError(t, err)
	assert.Nil(t, raw)
}

func TestProcessS3UnknownOriginOmitsStartFolder(t *testing.T) {
	const folder = "/work/project"
	tests := []struct {
		name    string
		agent   parser.AgentType
		path    string
		content string
		machine string
	}{
		{"claude", parser.AgentClaude, "s3://bucket/raw/claude/project/remote.jsonl", testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "Hello", folder).String(), ""},
		{"scoped claude", parser.AgentClaude, "s3://bucket/raw/claude/project/remote.jsonl", testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "Hello", folder).String(), "central"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := openTestDB(t)
			oldFetch := fetchS3Object
			t.Cleanup(func() { fetchS3Object = oldFetch })
			fetchS3Object = func(got string) (io.ReadCloser, error) {
				if got != tt.path {
					return nil, missingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(tt.content)), nil
			}
			e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
			res := e.processFile(t.Context(), parser.DiscoveredFile{Agent: tt.agent, Path: tt.path, Project: "project", Machine: tt.machine, SourceSize: int64(len(tt.content)), SourceMtime: time.Now().UnixNano()})
			t.Cleanup(res.releaseStaged)
			require.NoError(t, res.err)
			require.Len(t, res.results, 1)
			if tt.machine == "" {
				assert.Empty(t, res.results[0].Session.StartCwd)
			} else {
				assert.Equal(t, folder, res.results[0].Session.StartCwd)
			}
		})
	}
}

func TestProcessS3CursorNamespacesIDsBySourceMachine(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/cursor/demo-proj/shared-id.jsonl"
	content := "user:\nHello from Cursor\nassistant:\nHi there.\n"
	objectMtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)

	oldFetch := fetchS3Object
	oldLookup := lookupS3Provider
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		lookupS3Provider = oldLookup
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, missingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	providerLookups := 0
	lookupS3Provider = func(agent parser.AgentType) (parser.S3Provider, bool) {
		providerLookups++
		return providers.S3ProviderFor(agent)
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCursor,
		Path:        path,
		Project:     "demo-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: objectMtime.UnixNano(),
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	assert.Equal(t, 1, providerLookups)

	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sess, err := database.GetSessionFull(t.Context(), "laptop~cursor:shared-id")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "laptop", sess.Machine)
	assert.Equal(t, "cursor", sess.Agent)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
	assert.Equal(t, objectMtime.Format(time.RFC3339Nano), sessionwrite.DerefString(sess.StartedAt))
	assert.Equal(t, objectMtime.Format(time.RFC3339Nano), sessionwrite.DerefString(sess.EndedAt))
	raw, err := database.GetSessionFull(t.Context(), "cursor:shared-id")
	require.NoError(t, err)
	assert.Nil(t, raw)
}

func TestProcessS3CursorForceParseBypassesUnchangedSourceShortcut(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/cursor/demo-proj/forced-id.jsonl"
	content := "user:\nForce this parse\nassistant:\nParsed.\n"
	size := int64(len(content))
	mtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC).UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~cursor:forced-id",
		Project:   "demo-proj",
		Machine:   "laptop",
		Agent:     "cursor",
		FilePath:  &path,
		FileSize:  &size,
		FileMtime: &mtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~cursor:forced-id", db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetches := 0
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCursor,
		Path:        path,
		Project:     "demo-proj",
		Machine:     "laptop",
		SourceSize:  size,
		SourceMtime: mtime,
		ForceParse:  true,
	})

	require.NoError(t, res.err)
	assert.False(t, res.skip)
	assert.Equal(t, 1, fetches)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 2)
	assert.Equal(t, "Force this parse", res.results[0].Messages[0].Content)
}

func TestProcessFileS3UnsupportedAgent(t *testing.T) {
	t.Parallel()
	e := &Engine{writer: sessionwrite.Writer{DB: openTestDB(t), Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentGrok,
		Path:        "s3://bucket/laptop/raw/grok/proj/sess.jsonl",
		SourceMtime: 1,
	})
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "unsupported s3 agent type")
}

func TestProcessS3CodexForkRetriesUntilParentAvailable(t *testing.T) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/codex"
	const parentID = "11111111-1111-4111-8111-111111111111"
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentTurnID = "parent-turn"
	const childTurnID = "child-turn"
	parentPath := root + "/2026/08/12/rollout-2026-08-12T00-00-00-" +
		parentID + ".jsonl"
	childPath := root + "/2026/08/13/rollout-2026-08-13T00-00-00-" +
		childID + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			parentID, "/workspace/project", "codex_cli_rs", "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.4", parentTurnID, "2024-01-01T10:00:00Z",
		),
	)
	child := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/workspace/project", "codex_cli_rs", "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexSessionMetaJSON(
			parentID, "/workspace/project", "codex_cli_rs", "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.4", parentTurnID, "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "replayed parent task", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("assistant", "replayed parent answer", "2024-01-01T10:00:00Z"),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:00Z", 50_000, 9_000, 0),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.5", childTurnID, "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON("user", "child task", "2024-01-01T10:00:01Z"),
		testjsonl.CodexMsgJSON("assistant", "child answer", "2024-01-01T10:00:05Z"),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:05Z", 10_000, 500, 6_000),
	)
	mtime := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC).UnixNano()

	oldFetch := fetchS3Object
	oldFindParent := findCodexS3ParentSessionObjects
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		findCodexS3ParentSessionObjects = oldFindParent
	})
	parentAvailable := false
	var fetched []string
	findCodexS3ParentSessionObjects = func(
		gotRoot, gotChild, gotParent string,
	) []parser.S3Object {
		require.Empty(t, gotRoot)
		require.Equal(t, childPath, gotChild)
		require.Equal(t, parentID, gotParent)
		if !parentAvailable {
			return nil
		}
		return []parser.S3Object{{URI: parentPath}}
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched = append(fetched, got)
		switch got {
		case childPath:
			return io.NopCloser(strings.NewReader(child)), nil
		case parentPath:
			return io.NopCloser(strings.NewReader(parent)), nil
		case indexPath:
			return nil, missingS3ObjectError()
		default:
			return nil, missingS3ObjectError()
		}
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	file := parser.DiscoveredFile{
		Agent: parser.AgentCodex, Path: childPath, Machine: "laptop",
		SourceSize: int64(len(child)), SourceMtime: mtime,
	}
	first := e.processFile(t.Context(), file)
	t.Cleanup(first.releaseStaged)
	require.NoError(t, first.err)
	require.Len(t, first.results, 1)
	assert.Equal(t, 1, first.deferredCount,
		"Codex-format S3 retry results must remain visible to completion gates")
	require.Len(t, first.results[0].Messages, 4)
	fullChildID := "laptop~codex:" + childID
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.results[0].Session,
		Msgs:         first.results[0].Messages,
		NeedsRetry:   first.needsRetryForSession(fullChildID),
		ForceReplace: first.forceReplace,
	}}, sessionwrite.ModeDefault, first.forceReplace)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	assert.Less(t, database.GetSessionDataVersion(t.Context(), fullChildID), db.CurrentDataVersion())

	parentAvailable = true
	fetched = nil
	second := e.processFile(t.Context(), file)
	t.Cleanup(second.releaseStaged)
	require.NoError(t, second.err)
	require.Len(t, second.results, 1)
	assert.Zero(t, second.deferredCount)
	require.Len(t, second.results[0].Messages, 2)
	assert.Equal(t, "child task", second.results[0].Messages[0].Content)
	assert.Equal(t, 500, second.results[0].Messages[1].OutputTokens)
	written, _, failed, _ = e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         second.results[0].Session,
		Msgs:         second.results[0].Messages,
		NeedsRetry:   second.needsRetryForSession(fullChildID),
		ForceReplace: second.forceReplace,
	}}, sessionwrite.ModeDefault, second.forceReplace)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), fullChildID))
	storedMessages, err := database.GetAllMessages(t.Context(), fullChildID)
	require.NoError(t, err)
	require.Len(t, storedMessages, 2)
	assert.Equal(t, []string{childPath, parentPath, indexPath}, fetched)
}

// A fork copies the parent thread's live history, which spans its revert
// pages, so every page must be downloaded for the replay filter to see it.
func TestProcessS3CodexForkOfRevertedThreadSkipsReplayedPageTurns(t *testing.T) {
	const root = "s3://bucket/laptop/raw/codex"
	const parentID = "11111111-1111-4111-8111-111111111111"
	const pageRollout = "33333333-3333-4333-8333-333333333333"
	const childID = "22222222-2222-4222-8222-222222222222"
	const ts = "2024-01-01T10:00:00Z"
	headPath := root + "/2026/08/12/rollout-2026-08-12T00-00-00-" + parentID + ".jsonl"
	pagePath := root + "/2026/08/13/rollout-2026-08-13T00-00-00-" +
		parentID + "_" + pageRollout + ".jsonl"
	childPath := root + "/2026/08/14/rollout-2026-08-14T00-00-00-" + childID + ".jsonl"
	objects := map[string]string{
		headPath: testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "head-turn", ts),
		),
		pagePath: testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaWithFieldsJSON(parentID, "/workspace/project", "codex_cli_rs", ts,
				map[string]any{"history_mode": "paginated", "history_base": map[string]any{"thread_id": parentID}}),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "page-turn", ts),
		),
		childPath: testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "head-turn", ts),
			testjsonl.CodexMsgJSON("user", "replayed head task", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "page-turn", ts),
			testjsonl.CodexMsgJSON("user", "replayed page task", ts),
			testjsonl.CodexMsgJSON("assistant", "replayed page answer", ts),
			testjsonl.CodexTokenCountJSON(ts, 50_000, 9_000, 0),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", "child-turn", "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("user", "child task", "2024-01-01T10:00:01Z"),
			testjsonl.CodexMsgJSON("assistant", "child answer", "2024-01-01T10:00:05Z"),
			testjsonl.CodexTokenCountJSON("2024-01-01T10:00:05Z", 10_000, 500, 6_000),
		),
	}
	oldFetch := fetchS3Object
	oldFindParent := findCodexS3ParentSessionObjects
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		findCodexS3ParentSessionObjects = oldFindParent
	})
	findCodexS3ParentSessionObjects = func(_, _, gotParent string) []parser.S3Object {
		require.Equal(t, parentID, gotParent)
		return []parser.S3Object{{URI: headPath}, {URI: pagePath}}
	}
	for _, tt := range []struct {
		name         string
		pageFetchErr bool
		wantMessages []string
		wantDeferred int
	}{
		{"all pages downloaded", false, []string{"child task", "child answer"}, 0},
		{"page download fails", true, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fetchS3Object = func(got string) (io.ReadCloser, error) {
				content, ok := objects[got]
				if !ok || tt.pageFetchErr && got == pagePath {
					return nil, missingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			e := &Engine{writer: sessionwrite.Writer{DB: openTestDB(t), Machine: "central"}}
			res := e.processFile(t.Context(), parser.DiscoveredFile{
				Agent: parser.AgentCodex, Path: childPath, Machine: "laptop",
				SourceSize: int64(len(objects[childPath])), SourceMtime: 1,
			})
			t.Cleanup(res.releaseStaged)
			require.NoError(t, res.err)
			require.Len(t, res.results, 1)
			assert.Equal(t, tt.wantDeferred, res.deferredCount,
				"an incomplete parent leaves the fork marked for retry")
			if tt.wantMessages == nil {
				return
			}
			var got []string
			for _, m := range res.results[0].Messages {
				got = append(got, m.Content)
			}
			assert.Equal(t, tt.wantMessages, got)
			assert.Equal(t, 500, res.results[0].Session.TotalOutputTokens)
		})
	}
}

// A fork-of-fork's usage base can name its grandparent, which S3 parsing must
// download as well as the direct parent.
func TestProcessS3CodexForkDownloadsUsageBaseAncestor(t *testing.T) {
	const root = "s3://bucket/laptop/raw/codex"
	const grandID = "11111111-1111-4111-8111-111111111111"
	const parentID = "33333333-3333-4333-8333-333333333333"
	const childID = "22222222-2222-4222-8222-222222222222"
	const ts = "2024-01-01T10:00:00Z"
	count := `{"timestamp":"2024-01-01T10:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":17},"total_token_usage":{"input_tokens":100,"output_tokens":17,"total_tokens":117}}}}`
	path := func(id string) string { return root + "/2026/08/12/rollout-2026-08-12T00-00-00-" + id + ".jsonl" }
	grand := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(grandID, "/workspace/project", "codex_cli_rs", ts), count)
	fields := func(parent string) map[string]any {
		return map[string]any{"forked_from_id": parent, "history_base": map[string]any{"thread_id": grandID, "end_byte_offset": len(grand)}}
	}
	objects := map[string]string{
		path(grandID):  grand,
		path(parentID): testjsonl.JoinJSONL(testjsonl.CodexSessionMetaWithFieldsJSON(parentID, "/workspace/project", "codex_cli_rs", ts, fields(grandID))),
		path(childID): testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaWithFieldsJSON(childID, "/workspace/project", "codex_cli_rs", ts, fields(parentID)),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", ts),
			testjsonl.CodexMsgJSON("user", "continue", ts),
			count,
		),
	}
	oldFetch := fetchS3Object
	oldFindParent := findCodexS3ParentSessionObjects
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		findCodexS3ParentSessionObjects = oldFindParent
	})
	for _, tt := range []struct {
		name          string
		grandListed   bool
		grandFetchErr bool
		wantOutput    int
		wantDeferred  int
	}{
		{"ancestor downloaded", true, false, 0, 0},
		{"ancestor not listed", false, false, 17, 0},
		{"ancestor download fails", true, true, 17, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findCodexS3ParentSessionObjects = func(_, _, thread string) []parser.S3Object {
				if thread == grandID && !tt.grandListed {
					return nil
				}
				return []parser.S3Object{{URI: path(thread)}}
			}
			var grandFetched bool
			fetchS3Object = func(got string) (io.ReadCloser, error) {
				if got == path(grandID) {
					grandFetched = true
				}
				content, ok := objects[got]
				if !ok || tt.grandFetchErr && got == path(grandID) {
					return nil, missingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			e := &Engine{writer: sessionwrite.Writer{DB: openTestDB(t), Machine: "central"}}
			res := e.processFile(t.Context(), parser.DiscoveredFile{
				Agent: parser.AgentCodex, Path: path(childID), Machine: "laptop",
				SourceSize: int64(len(objects[path(childID)])), SourceMtime: 1,
			})
			t.Cleanup(res.releaseStaged)
			require.NoError(t, res.err)
			require.Len(t, res.results, 1)
			assert.Equal(t, tt.grandListed, grandFetched)
			assert.Equal(t, tt.wantDeferred, res.deferredCount)
			if tt.grandFetchErr {
				require.Len(t, res.retryCauses, 1)
				assert.Contains(t, res.retryCauses[0].reason, parentID)
			}
			assert.Equal(t, tt.wantOutput, res.results[0].Session.TotalOutputTokens)
		})
	}
}

func TestProcessS3CodexUsesSessionIndex(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()
	index := `{"id":"` + uuid + `","thread_name":"S3 title","updated_at":"2026-06-24T00:00:00Z"}` + "\n"

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, missingS3ObjectError()
		}
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content) + len(index)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	t.Cleanup(res.releaseStaged)

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	assert.Equal(t, "S3 title", res.results[0].Session.SessionName)
}

func TestProcessS3CodexChangedSessionIndexTitleBypassesStoredSkip(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()
	index := `{"id":"` + uuid + `","thread_name":"New title","updated_at":"2026-06-24T00:00:00Z"}` + "\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	oldTitle := "Old title"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: &oldTitle,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, missingS3ObjectError()
		}
	}

	logs := captureCompressedRolloutLog(t)
	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})
	t.Cleanup(res.releaseStaged)

	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetchedRollout)
	require.Len(t, res.results, 1)
	assert.Equal(t, "New title", res.results[0].Session.SessionName)
	assert.Contains(t, logs.String(), "full parse codex "+path+": session index title changed")
}

func TestProcessS3CodexStoredSkipCachesSessionIndex(t *testing.T) {
	database := openTestDB(t)
	const firstUUID = "11111111-1111-4111-8111-111111111111"
	const secondUUID = "22222222-2222-4222-8222-222222222222"
	root := "s3://bucket/laptop/raw/codex"
	firstPath := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		firstUUID + ".jsonl"
	secondPath := root + "/2026/06/24/rollout-2026-06-24T00-01-00-" +
		secondUUID + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	index := `{"id":"` + firstUUID + `","thread_name":"First title","updated_at":"2026-06-24T00:00:00Z"}` + "\n" +
		`{"id":"` + secondUUID + `","thread_name":"Second title","updated_at":"2026-06-24T00:01:00Z"}` + "\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	for _, seed := range []struct {
		id, path, title, hash string
		size                  int64
	}{
		{
			id:    "laptop~codex:" + firstUUID,
			path:  firstPath,
			title: "First title",
			hash:  "s3:fingerprint:first",
			size:  101,
		},
		{
			id:    "laptop~codex:" + secondUUID,
			path:  secondPath,
			title: "Second title",
			hash:  "s3:fingerprint:second",
			size:  202,
		},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID:          seed.id,
			Project:     "repo",
			Machine:     "laptop",
			Agent:       "codex",
			FilePath:    sessionwrite.StrPtr(seed.path),
			FileSize:    sessionwrite.Int64Ptr(seed.size),
			FileMtime:   sessionwrite.Int64Ptr(mtime),
			FileHash:    sessionwrite.StrPtr(seed.hash),
			SessionName: sessionwrite.StrPtr(seed.title),
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			seed.id, db.CurrentDataVersion(),
		))
	}

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	var statCalls, fetchCalls int
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	for _, file := range []parser.DiscoveredFile{
		{
			Agent:             parser.AgentCodex,
			Path:              firstPath,
			Machine:           "laptop",
			SourceSize:        101,
			SourceMtime:       mtime,
			SourceFingerprint: "s3:fingerprint:first",
		},
		{
			Agent:             parser.AgentCodex,
			Path:              secondPath,
			Machine:           "laptop",
			SourceSize:        202,
			SourceMtime:       mtime,
			SourceFingerprint: "s3:fingerprint:second",
		},
	} {
		res := e.processFile(t.Context(), file)
		require.NoError(t, res.err)
		require.True(t, res.skip)
	}

	assert.Equal(t, 1, statCalls)
	assert.Equal(t, 1, fetchCalls)
}

func TestProcessS3CodexClearedSessionIndexTitleBypassesStoredSkip(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()
	index := `{"id":"` + uuid + `","thread_name":"","updated_at":"2026-06-24T00:00:00Z"}` + "\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, missingS3ObjectError()
		}
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})
	t.Cleanup(res.releaseStaged)

	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetchedRollout)
	require.Len(t, res.results, 1)
	assert.Empty(t, res.results[0].Session.SessionName)
}

func TestProcessS3CodexMissingSessionIndexUsesStoredSkip(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{}, missingS3ObjectError()
	}
	var fetchedRollout bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return nil, missingS3ObjectError()
		default:
			return nil, missingS3ObjectError()
		}
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})

	require.NoError(t, res.err)
	require.True(t, res.skip)
	assert.False(t, fetchedRollout)
	assert.Empty(t, res.results)

	sess, err := database.GetSessionFull(
		t.Context(), "laptop~codex:"+uuid,
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	if assert.NotNil(t, sess.SessionName) {
		assert.Equal(t, "Old title", *sess.SessionName)
	}
}

func TestProcessS3ClaudeSubagentPreservesParentLayout(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Do subtask").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Done.").
		String()

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	metaPath := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == metaPath {
			return nil, missingS3ObjectError()
		}
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 5, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)

	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sess, err := database.GetSessionFull(t.Context(), "laptop~agent-sub1")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.ParentSessionID)
	assert.Equal(t, "laptop~parent-sess", *sess.ParentSessionID)
	assert.Equal(t, "subagent", sess.RelationshipType)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
}

// TestSyncClaudeS3SubagentTranscriptsContextPreservesStoredParentNamespace
// covers the S3 half of the on-demand subagent refresh behind `session usage`.
// The stored parent remains sufficient to namespace a newly discovered child
// after its original S3 root is removed from the current configuration.
func TestSyncClaudeS3SubagentTranscriptsContextPreservesStoredParentNamespace(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	parentPath := root + "/-home-proj/parent-uuid.jsonl"
	childPath := root + "/-home-proj/parent-uuid/subagents/agent-worker1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldFetch := fetchS3Object
	oldStat := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statClaudeS3Session = oldStat
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != childPath {
			return nil, missingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		if got != childPath {
			return parser.S3Object{}, missingS3ObjectError()
		}
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:agent-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "laptop~parent-uuid",
		Project:  "proj",
		Machine:  "laptop",
		Agent:    "claude",
		FilePath: &parentPath,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "central",
		Ephemeral: true,
	})
	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude,
		[]string{childPath}))

	child, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, child, "subagent transcript was not ingested")
	assert.Equal(t, "proj", child.Project,
		"the child inherits the stored parent's project")
	assert.Equal(t, "laptop", child.Machine,
		"the child preserves the stored parent's machine namespace")
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "laptop~parent-uuid", *child.ParentSessionID)
	assert.Equal(t, childPath, sessionwrite.DerefString(child.FilePath))
	rawChild, err := database.GetSessionFull(
		t.Context(), "agent-worker1")
	require.NoError(t, err)
	assert.Nil(t, rawChild, "the child must not collide with a local session")
}

func TestSyncArchivedS3IcodemateParentPreservesChildAgentAndIDNamespace(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/icodemate"
	const parentPath = root + "/project/parent-uuid.jsonl"
	const childPath = root +
		"/project/parent-uuid/subagents/agent-worker1.jsonl"
	const parentID = "laptop~icodemate:parent-uuid"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldPaths := subagentTranscriptPaths
	oldFetch := fetchS3Object
	oldStat := statClaudeS3Session
	t.Cleanup(func() {
		subagentTranscriptPaths = oldPaths
		fetchS3Object = oldFetch
		statClaudeS3Session = oldStat
	})
	subagentTranscriptPaths = func(got string) []string {
		require.Equal(t, parentPath, got)
		return []string{childPath}
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == parentPath {
			return nil, missingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		if got == parentPath {
			return parser.S3Object{}, missingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:icodemate-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       parentID,
		Project:  "project",
		Machine:  "laptop",
		Agent:    "icodemate",
		FilePath: sessionwrite.StrPtr(parentPath),
	}))
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: parentID, Machine: "laptop", Agent: "icodemate", FilePath: parentPath,
		}},
	))
	tombstoned, err := database.MarkSessionSourceMissing(
		t.Context(), "laptop", "icodemate", parentID, parentPath,
	)
	require.NoError(t, err)
	require.True(t, tombstoned)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "central", Ephemeral: true})
	t.Cleanup(engine.Close)
	require.Error(t, engine.SyncSessionWithSubagentsContext(t.Context(), parentID))

	child, err := database.GetSessionFull(
		t.Context(), "laptop~icodemate:agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, "icodemate", child.Agent)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, parentID, *child.ParentSessionID)
	claudeChild, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	assert.Nil(t, claudeChild)
}

func TestSyncClaudeS3SubagentTranscriptsEmitsSessionsForForkTombstone(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	const childPath = root +
		"/-home-proj/parent-uuid/subagents/agent-replay.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"agent-replay","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"agent-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	mtime := time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC)

	oldFetch := fetchS3Object
	oldStat := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statClaudeS3Session = oldStat
	})
	childMetaPath := strings.TrimSuffix(childPath, ".jsonl") + ".meta.json"
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == childMetaPath {
			return nil, missingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: mtime,
			Fingerprint:  "s3-meta:agent-replay",
		}, nil
	}

	parentPath := root + "/-home-proj/parent-uuid.jsonl"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "laptop~parent-uuid",
		Project:  "proj",
		Machine:  "laptop",
		Agent:    "claude",
		FilePath: &parentPath,
	}))
	replayID := "laptop~agent-replay"
	staleID := replayID + "-11111111-2222-4333-8444-555555555555"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		ParentSessionID:  &replayID,
		RelationshipType: "fork",
		FilePath:         sessionwrite.StrPtr(childPath),
		FileSize:         sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:        sessionwrite.Int64Ptr(mtime.UnixNano()),
		FileHash:         sessionwrite.StrPtr("s3-meta:agent-replay"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "laptop", Agent: "claude", FilePath: childPath,
		}},
	))

	emitter := &fakeEmitter{}
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine: "central",
		Emitter: emitter,
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude, []string{childPath},
	))

	assert.Equal(t, []string{"messages", "sessions"}, emitter.got(),
		"S3 fork cleanup must refresh messages and the session index")
	stale, err := database.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	assertSourceMissingState(t, stale)
}

func TestSyncClaudeS3SubagentTranscriptsContextUsesPrefixedChildProject(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	childPath := root +
		"/-home-proj/parent-uuid/subagents/agent-worker1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldFetch := fetchS3Object
	oldStat := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statClaudeS3Session = oldStat
	})
	childMetaPath := strings.TrimSuffix(childPath, ".jsonl") + ".meta.json"
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == childMetaPath {
			return nil, missingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:agent-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:      "agent-worker1",
		Project: "localproject",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:      "laptop~agent-worker1",
		Project: "remoteproject",
		Machine: "laptop",
		Agent:   "claude",
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine:   "central",
		Ephemeral: true,
	})

	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude,
		[]string{childPath}))

	remoteChild, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, remoteChild)
	assert.Equal(t, "remoteproject", remoteChild.Project)
	localChild, err := database.GetSessionFull(
		t.Context(), "agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, localChild)
	assert.Equal(t, "localproject", localChild.Project)
}

func TestProcessS3CodexRevertPageIsItsOwnSession(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	objects := map[string]string{}
	var uris []string
	for page := range 2 {
		local := writeCodexUsagePage(t, root, page, true, true)
		content, err := os.ReadFile(local)
		require.NoError(t, err)
		uri := fmt.Sprintf("s3://bucket/laptop/raw/codex/2026/09/%02d/%s", 24+page, filepath.Base(local))
		objects[uri] = string(content)
		uris = append(uris, uri)
	}
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(uri string) (io.ReadCloser, error) {
		content, ok := objects[uri]
		if !ok {
			return nil, missingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	var ids []string
	for _, uri := range uris {
		res := e.processFile(t.Context(), parser.DiscoveredFile{
			Agent: parser.AgentCodex, Path: uri, Machine: "laptop",
			SourceSize: int64(len(objects[uri])), SourceMtime: time.Now().UnixNano(),
		})
		t.Cleanup(res.releaseStaged)
		require.NoError(t, res.err)
		require.Len(t, res.results, 1)
		written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
			Sess: res.results[0].Session, Msgs: res.results[0].Messages,
		}}, sessionwrite.ModeDefault, false)
		require.Equal(t, 1, written)
		require.Zero(t, failed)
		ids = append(ids, res.results[0].Session.ID)
	}

	threadID := "laptop~codex:" + paginationThread
	pageID := threadID + "_" + paginationRollouts[1]
	assert.Equal(t, []string{threadID, pageID}, ids)
	page, err := database.GetSession(t.Context(), pageID)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.NotNil(t, page.ParentSessionID)
	assert.Equal(t, threadID, *page.ParentSessionID)
	assert.Equal(t, "continuation", page.RelationshipType)
	got, _ := dailyOutputTokens(t, database)
	assert.Equal(t, map[string]int{"2026-09-24": 10, "2026-09-25": 20}, got)
}

func TestProcessS3CodexRevertPageUsesThreadIndexTitle(t *testing.T) {
	database := openTestDB(t)
	pageKey := paginationThread + "_" + paginationRollouts[1]
	path := "s3://bucket/laptop/raw/codex/2026/09/25/" +
		"rollout-2026-09-25T12-00-00-" + pageKey + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.JoinJSONL(
		codexRevertMeta("2026-09-25T04:00:00Z", paginationThread, 5),
		codexUserEntryJSON("2026-09-25T04:00:01Z", "page prompt"),
	)
	index := `{"id":"` + paginationThread + `","thread_name":"New title","updated_at":"2026-09-25T00:00:00Z"}` + "\n"
	mtime := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC).UnixNano()

	storedID := "laptop~codex:" + pageKey
	oldTitle := "Old title"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          storedID,
		Project:     "project",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:page"),
		SessionName: &oldTitle,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), storedID, db.CurrentDataVersion()))

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 9, 25, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedPage bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedPage = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, missingS3ObjectError()
		}
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:page",
	})
	t.Cleanup(res.releaseStaged)

	require.NoError(t, res.err)
	require.False(t, res.skip, "the thread's renamed title bypasses the stored skip")
	require.True(t, fetchedPage)
	require.Len(t, res.results, 1)
	assert.Equal(t, storedID, res.results[0].Session.ID)
	assert.Equal(t, "New title", res.results[0].Session.SessionName)
}

func TestS3ClaudeTruncatedSnapshotsPreserveStaleDAGFork(t *testing.T) {
	database := openTestDB(t)
	const (
		remoteRoot = "s3://bucket/remote-box/raw/claude"
		uri        = remoteRoot + "/proj/forked.jsonl"
		mainID     = "remote-box~forked"
		forkID     = "remote-box~forked-f1"
	)

	assistantLine := func(uuid, parentUUID, msgID, ts, text string) string {
		return fmt.Sprintf(
			`{"type":"assistant","timestamp":%q,"uuid":%q,"parentUuid":%q,"message":{"id":%q,"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":%q}],"usage":{"input_tokens":100,"output_tokens":10}}}`,
			ts, uuid, parentUUID, msgID, text,
		)
	}
	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "root prompt", "2026-01-01T00:00:00Z", "u1", ""),
		assistantLine("a1", "u1", "m1", "2026-01-01T00:00:01Z", "root reply"),
		testjsonl.ClaudeEntryJSON("user", "main two", "2026-01-01T00:00:02Z", "u2", "a1"),
		assistantLine("a2", "u2", "m2", "2026-01-01T00:00:03Z", "main two reply"),
		testjsonl.ClaudeEntryJSON("user", "main three", "2026-01-01T00:00:04Z", "u3", "a2"),
		assistantLine("a3", "u3", "m3", "2026-01-01T00:00:05Z", "main three reply"),
		testjsonl.ClaudeEntryJSON("user", "main four", "2026-01-01T00:00:06Z", "u4", "a3"),
		assistantLine("a4", "u4", "m4", "2026-01-01T00:00:07Z", "main four reply"),
		testjsonl.ClaudeEntryJSON("user", "main five", "2026-01-01T00:00:08Z", "u5", "a4"),
		assistantLine("a5", "u5", "m5", "2026-01-01T00:00:09Z", "main five reply"),
		testjsonl.ClaudeEntryJSON("user", "fork prompt", "2026-01-01T00:01:00Z", "f1", "a1"),
		assistantLine("fa1", "f1", "mf1", "2026-01-01T00:01:01Z", "fork reply"),
		testjsonl.ClaudeEntryJSON("user", "fork follow up", "2026-01-01T00:01:02Z", "f2", "fa1"),
		assistantLine("fa2", "f2", "mf2", "2026-01-01T00:01:03Z", "fork follow up reply"),
	}

	currentContent := testjsonl.JoinJSONL(lines...)
	currentMtime := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC).UnixNano()
	currentFingerprint := "s3:fingerprint:v1"

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(currentContent)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
	}

	factory := &scopeRecordingS3Factory{}
	setSnapshot := func(content, fp string, sec int) {
		currentContent = content
		currentFingerprint = fp
		currentMtime = time.Date(2026, 1, 1, 0, 2, sec, 0, time.UTC).UnixNano()
		factory.source = parser.SourceRef{
			Provider:       parser.AgentClaude,
			Key:            uri,
			DisplayPath:    uri,
			FingerprintKey: uri,
			ProjectHint:    "proj",
			Opaque: parser.S3DiscoveredSource{
				URI:         uri,
				Project:     "proj",
				Machine:     "remote-box",
				Size:        int64(len(currentContent)),
				MtimeNS:     currentMtime,
				Fingerprint: currentFingerprint,
			},
		}
	}
	setSnapshot(currentContent, currentFingerprint, 0)

	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {remoteRoot},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	// 1. Complete snapshot ingests both main and fork branches.
	stats := engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err := database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)

	// 2. First incomplete snapshot cuts off inside the fork branch, preserving
	// the fork and lowering its data_version below CurrentDataVersion.
	setSnapshot(testjsonl.JoinJSONL(lines[:12]...)+lines[12][:24], "s3:fingerprint:v2", 10)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Less(t, forkSess.DataVersion, db.CurrentDataVersion())
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)

	// Ensure the stale fork has active source-ownership baseline authority so a
	// missing truncated-parse guard would immediately mark it source-missing.
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: forkID, Machine: forkSess.Machine, Agent: forkSess.Agent, FilePath: uri,
		}},
	))

	// 3. Shorter incomplete snapshot omits the fork branch completely; the
	// preserved stale fork must stay active instead of being tombstoned.
	setSnapshot(testjsonl.JoinJSONL(lines[0], lines[1])+lines[2][:32], "s3:fingerprint:v3", 20)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)
	mainSess, err := database.GetSessionFull(t.Context(), mainID)
	require.NoError(t, err)
	require.NotNil(t, mainSess)
	assert.Equal(t, 10, mainSess.MessageCount)

	// 4. Complete snapshot omitting the stale fork tombstones it once baselined,
	// confirming complete S3 snapshots retain stale-fork cleanup.
	setSnapshot(testjsonl.JoinJSONL(lines[0], lines[1]), "s3:fingerprint:v4", 30)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.NotNil(t, forkSess.SourceMissingAt)
}
