package sourcefile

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
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProcessS3SessionNamespacesIDsBySourceMachine(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/shared-id.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)

	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/codex/2026/06/24/rollout-2026-06-24T00-00-00-abc.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", "abc", "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		AddCodexMessage("2024-01-01T00:00:02Z", "assistant", "Hi.").
		String()

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	t.Cleanup(res.ReleaseStaged)
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)

	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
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
			database := dbtest.OpenTestDB(t)
			oldFetch := FetchS3Object
			t.Cleanup(func() { FetchS3Object = oldFetch })
			FetchS3Object = func(got string) (io.ReadCloser, error) {
				if got != tt.path {
					return nil, syncfixture.MissingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(tt.content)), nil
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
			res := e.Process(t.Context(), parser.DiscoveredFile{Agent: tt.agent, Path: tt.path, Project: "project", Machine: tt.machine, SourceSize: int64(len(tt.content)), SourceMtime: time.Now().UnixNano()})
			t.Cleanup(res.ReleaseStaged)
			require.NoError(t, res.Err)
			require.Len(t, res.Results, 1)
			if tt.machine == "" {
				assert.Empty(t, res.Results[0].Session.StartCwd)
			} else {
				assert.Equal(t, folder, res.Results[0].Session.StartCwd)
			}
		})
	}
}

func TestProcessS3CursorNamespacesIDsBySourceMachine(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/cursor/demo-proj/shared-id.jsonl"
	content := "user:\nHello from Cursor\nassistant:\nHi there.\n"
	objectMtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)

	oldFetch := FetchS3Object
	oldLookup := LookupS3Provider
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		LookupS3Provider = oldLookup
	})
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	providerLookups := 0
	LookupS3Provider = func(agent parser.AgentType) (parser.S3Provider, bool) {
		providerLookups++
		return providers.S3ProviderFor(agent)
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCursor,
		Path:        path,
		Project:     "demo-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: objectMtime.UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, 1, providerLookups)

	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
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
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetches := 0
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCursor,
		Path:        path,
		Project:     "demo-proj",
		Machine:     "laptop",
		SourceSize:  size,
		SourceMtime: mtime,
		ForceParse:  true,
	})

	require.NoError(t, res.Err)
	assert.False(t, res.Skip)
	assert.Equal(t, 1, fetches)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 2)
	assert.Equal(t, "Force this parse", res.Results[0].Messages[0].Content)
}

func TestProcessFileS3UnsupportedAgent(t *testing.T) {
	t.Parallel()
	e := &Processor{Writer: &sessionwrite.Writer{DB: dbtest.OpenTestDB(t), Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentGrok,
		Path:        "s3://bucket/laptop/raw/grok/proj/sess.jsonl",
		SourceMtime: 1,
	})
	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), "unsupported s3 agent type")
}

func TestProcessS3CodexForkRetriesUntilParentAvailable(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldFindParent := FindCodexS3ParentSessionObjects
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		FindCodexS3ParentSessionObjects = oldFindParent
	})
	parentAvailable := false
	var fetched []string
	FindCodexS3ParentSessionObjects = func(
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
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched = append(fetched, got)
		switch got {
		case childPath:
			return io.NopCloser(strings.NewReader(child)), nil
		case parentPath:
			return io.NopCloser(strings.NewReader(parent)), nil
		case indexPath:
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	file := parser.DiscoveredFile{
		Agent: parser.AgentCodex, Path: childPath, Machine: "laptop",
		SourceSize: int64(len(child)), SourceMtime: mtime,
	}
	first := e.Process(t.Context(), file)
	t.Cleanup(first.ReleaseStaged)
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)
	assert.Equal(t, 1, first.DeferredCount,
		"Codex-format S3 retry results must remain visible to completion gates")
	require.Len(t, first.Results[0].Messages, 4)
	fullChildID := "laptop~codex:" + childID
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.Results[0].Session,
		Msgs:         first.Results[0].Messages,
		NeedsRetry:   first.NeedsRetryForSession(fullChildID),
		ForceReplace: first.ForceReplace,
	}}, sessionwrite.ModeDefault, first.ForceReplace)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	assert.Less(t, database.GetSessionDataVersion(t.Context(), fullChildID), db.CurrentDataVersion())

	parentAvailable = true
	fetched = nil
	second := e.Process(t.Context(), file)
	t.Cleanup(second.ReleaseStaged)
	require.NoError(t, second.Err)
	require.Len(t, second.Results, 1)
	assert.Zero(t, second.DeferredCount)
	require.Len(t, second.Results[0].Messages, 2)
	assert.Equal(t, "child task", second.Results[0].Messages[0].Content)
	assert.Equal(t, 500, second.Results[0].Messages[1].OutputTokens)
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         second.Results[0].Session,
		Msgs:         second.Results[0].Messages,
		NeedsRetry:   second.NeedsRetryForSession(fullChildID),
		ForceReplace: second.ForceReplace,
	}}, sessionwrite.ModeDefault, second.ForceReplace)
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
	oldFetch := FetchS3Object
	oldFindParent := FindCodexS3ParentSessionObjects
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		FindCodexS3ParentSessionObjects = oldFindParent
	})
	FindCodexS3ParentSessionObjects = func(_, _, gotParent string) []parser.S3Object {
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
			FetchS3Object = func(got string) (io.ReadCloser, error) {
				content, ok := objects[got]
				if !ok || tt.pageFetchErr && got == pagePath {
					return nil, syncfixture.MissingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: dbtest.OpenTestDB(t), Machine: "central"}}
			res := e.Process(t.Context(), parser.DiscoveredFile{
				Agent: parser.AgentCodex, Path: childPath, Machine: "laptop",
				SourceSize: int64(len(objects[childPath])), SourceMtime: 1,
			})
			t.Cleanup(res.ReleaseStaged)
			require.NoError(t, res.Err)
			require.Len(t, res.Results, 1)
			assert.Equal(t, tt.wantDeferred, res.DeferredCount,
				"an incomplete parent leaves the fork marked for retry")
			if tt.wantMessages == nil {
				return
			}
			var got []string
			for _, m := range res.Results[0].Messages {
				got = append(got, m.Content)
			}
			assert.Equal(t, tt.wantMessages, got)
			assert.Equal(t, 500, res.Results[0].Session.TotalOutputTokens)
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
	oldFetch := FetchS3Object
	oldFindParent := FindCodexS3ParentSessionObjects
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		FindCodexS3ParentSessionObjects = oldFindParent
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
			FindCodexS3ParentSessionObjects = func(_, _, thread string) []parser.S3Object {
				if thread == grandID && !tt.grandListed {
					return nil
				}
				return []parser.S3Object{{URI: path(thread)}}
			}
			var grandFetched bool
			FetchS3Object = func(got string) (io.ReadCloser, error) {
				if got == path(grandID) {
					grandFetched = true
				}
				content, ok := objects[got]
				if !ok || tt.grandFetchErr && got == path(grandID) {
					return nil, syncfixture.MissingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			e := &Processor{Writer: &sessionwrite.Writer{DB: dbtest.OpenTestDB(t), Machine: "central"}}
			res := e.Process(t.Context(), parser.DiscoveredFile{
				Agent: parser.AgentCodex, Path: path(childID), Machine: "laptop",
				SourceSize: int64(len(objects[path(childID)])), SourceMtime: 1,
			})
			t.Cleanup(res.ReleaseStaged)
			require.NoError(t, res.Err)
			require.Len(t, res.Results, 1)
			assert.Equal(t, tt.grandListed, grandFetched)
			assert.Equal(t, tt.wantDeferred, res.DeferredCount)
			if tt.grandFetchErr {
				require.Len(t, res.RetryCauses, 1)
				assert.Contains(t, res.RetryCauses[0].Reason, parentID)
			}
			assert.Equal(t, tt.wantOutput, res.Results[0].Session.TotalOutputTokens)
		})
	}
}

func TestProcessS3CodexUsesSessionIndex(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content) + len(index)),
		SourceMtime: time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano(),
	})
	t.Cleanup(res.ReleaseStaged)

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "S3 title", res.Results[0].Session.SessionName)
}

func TestProcessS3CodexChangedSessionIndexTitleBypassesStoredSkip(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	logs := syncfixture.CaptureCompressedRolloutLog(t)
	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})
	t.Cleanup(res.ReleaseStaged)

	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetchedRollout)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "New title", res.Results[0].Session.SessionName)
	assert.Contains(t, logs.String(), "full parse codex "+path+": session index title changed")
}

func TestProcessS3CodexStoredSkipCachesSessionIndex(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	var statCalls, fetchCalls int
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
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
		res := e.Process(t.Context(), file)
		require.NoError(t, res.Err)
		require.True(t, res.Skip)
	}

	assert.Equal(t, 1, statCalls)
	assert.Equal(t, 1, fetchCalls)
}

func TestProcessS3CodexClearedSessionIndexTitleBypassesStoredSkip(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})
	t.Cleanup(res.ReleaseStaged)

	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetchedRollout)
	require.Len(t, res.Results, 1)
	assert.Empty(t, res.Results[0].Session.SessionName)
}

func TestProcessS3CodexMissingSessionIndexUsesStoredSkip(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}
	var fetchedRollout bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})

	require.NoError(t, res.Err)
	require.True(t, res.Skip)
	assert.False(t, fetchedRollout)
	assert.Empty(t, res.Results)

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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Do subtask").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Done.").
		String()

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	metaPath := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == metaPath {
			return nil, syncfixture.MissingS3ObjectError()
		}
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 5, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)

	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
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

func TestProcessS3CodexRevertPageIsItsOwnSession(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	objects := map[string]string{}
	var uris []string
	for page := range 2 {
		local := syncfixture.WriteCodexUsagePage(t, root, page, true, true)
		content, err := os.ReadFile(local)
		require.NoError(t, err)
		uri := fmt.Sprintf("s3://bucket/laptop/raw/codex/2026/09/%02d/%s", 24+page, filepath.Base(local))
		objects[uri] = string(content)
		uris = append(uris, uri)
	}
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(uri string) (io.ReadCloser, error) {
		content, ok := objects[uri]
		if !ok {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	var ids []string
	for _, uri := range uris {
		res := e.Process(t.Context(), parser.DiscoveredFile{
			Agent: parser.AgentCodex, Path: uri, Machine: "laptop",
			SourceSize: int64(len(objects[uri])), SourceMtime: time.Now().UnixNano(),
		})
		t.Cleanup(res.ReleaseStaged)
		require.NoError(t, res.Err)
		require.Len(t, res.Results, 1)
		written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
			Sess: res.Results[0].Session, Msgs: res.Results[0].Messages,
		}}, sessionwrite.ModeDefault, false)
		require.Equal(t, 1, written)
		require.Zero(t, failed)
		ids = append(ids, res.Results[0].Session.ID)
	}

	threadID := "laptop~codex:" + syncfixture.PaginationThread
	pageID := threadID + "_" + syncfixture.PaginationRollouts[1]
	assert.Equal(t, []string{threadID, pageID}, ids)
	page, err := database.GetSession(t.Context(), pageID)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.NotNil(t, page.ParentSessionID)
	assert.Equal(t, threadID, *page.ParentSessionID)
	assert.Equal(t, "continuation", page.RelationshipType)
	got, _ := syncfixture.DailyOutputTokens(t, database)
	assert.Equal(t, map[string]int{"2026-09-24": 10, "2026-09-25": 20}, got)
}

func TestProcessS3CodexRevertPageUsesThreadIndexTitle(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	pageKey := syncfixture.PaginationThread + "_" + syncfixture.PaginationRollouts[1]
	path := "s3://bucket/laptop/raw/codex/2026/09/25/" +
		"rollout-2026-09-25T12-00-00-" + pageKey + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.JoinJSONL(
		syncfixture.CodexRevertMeta("2026-09-25T04:00:00Z", syncfixture.PaginationThread, 5),
		syncfixture.CodexUserEntryJSON("2026-09-25T04:00:01Z", "page prompt"),
	)
	index := `{"id":"` + syncfixture.PaginationThread + `","thread_name":"New title","updated_at":"2026-09-25T00:00:00Z"}` + "\n"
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: time.Date(2026, 9, 25, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedPage bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			fetchedPage = true
			return io.NopCloser(strings.NewReader(content)), nil
		case indexPath:
			return io.NopCloser(strings.NewReader(index)), nil
		default:
			return nil, syncfixture.MissingS3ObjectError()
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:page",
	})
	t.Cleanup(res.ReleaseStaged)

	require.NoError(t, res.Err)
	require.False(t, res.Skip, "the thread's renamed title bypasses the stored skip")
	require.True(t, fetchedPage)
	require.Len(t, res.Results, 1)
	assert.Equal(t, storedID, res.Results[0].Session.ID)
	assert.Equal(t, "New title", res.Results[0].Session.SessionName)
}
