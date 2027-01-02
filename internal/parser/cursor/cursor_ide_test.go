// ABOUTME: Tests for the Cursor IDE (GUI) parser: cursorDiskKV composer/bubble
// ABOUTME: decoding, message ordering, tool calls, and provider source methods.
package cursor

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// cursorIDETestBubble is one synthetic cursorDiskKV bubble row.
type cursorIDETestBubble struct {
	id         string
	bubbleType int
	text       string
	createdAt  string
	tool       *cursorIDEToolFormerData
	raw        []byte
}

// cursorIDETestComposer is one synthetic composerData document plus its
// bubbles, keyed under the same composer ID.
type cursorIDETestComposer struct {
	id        string
	name      string
	createdAt int64
	updatedAt int64
	cwd       string
	repoPath  string
	branch    string
	bubbles   []cursorIDETestBubble
	// omitBubbleIDs skips writing these bubble IDs to cursorDiskKV even
	// though they are still listed in fullConversationHeadersOnly, so the
	// parser must tolerate a header pointing at a row Cursor never wrote or
	// later wiped.
	omitBubbleIDs map[string]bool
}

func createCursorIDEDB(t *testing.T, composers []cursorIDETestComposer) string {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), CursorIDEDBRelPath)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.ExecContext(t.Context(),
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
	)
	require.NoError(t, err)

	for _, c := range composers {
		headers := make([]cursorIDEComposerHeader, 0, len(c.bubbles))
		for _, b := range c.bubbles {
			headers = append(headers, cursorIDEComposerHeader{
				BubbleID: jsonutil.StrictString(b.id), Type: b.bubbleType,
			})
		}
		doc := cursorIDEComposerDoc{
			Headers:       headers,
			Name:          c.name,
			CreatedAt:     c.createdAt,
			LastUpdatedAt: c.updatedAt,
		}
		doc.WorkspaceIdentifier.URI.FSPath = c.cwd
		if c.repoPath != "" {
			doc.TrackedGitRepos = []cursorIDEGitRepo{{
				RepoPath: c.repoPath,
				Branches: []cursorIDEGitBranch{{
					BranchName: c.branch, LastInteractionAt: c.updatedAt,
				}},
			}}
		}
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)`,
			cursorIDEComposerKeyPrefix+c.id, raw,
		)
		require.NoError(t, err)

		for _, b := range c.bubbles {
			if c.omitBubbleIDs[b.id] {
				continue
			}
			bubble := cursorIDEBubble{
				Type: b.bubbleType, Text: b.text, CreatedAt: b.createdAt,
				ToolFormerData: b.tool,
			}
			raw, err := json.Marshal(bubble)
			require.NoError(t, err)
			if b.raw != nil {
				raw = b.raw
			}
			_, err = db.ExecContext(t.Context(),
				`INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)`,
				cursorIDEBubbleKeyPrefix+c.id+":"+b.id, raw,
			)
			require.NoError(t, err)
		}
	}
	return dbPath
}

// assertCursorDiskKVStoredShape pins the on-disk premise the null/empty-blob
// subtests rest on: a SQL NULL value reports typeof "null", while a stored
// zero-length BLOB reports typeof "blob" with length 0. Without this check,
// a driver whose bind path folded []byte{} into NULL (the repo carries a
// second SQLite driver, modernc.org/sqlite, so this is not hypothetical)
// would silently collapse the empty-blob subtests into copies of their null
// siblings and still pass.
func assertCursorDiskKVStoredShape(t *testing.T, dbPath, key string, wantNull bool) {
	t.Helper()

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	var typ string
	var length sql.NullInt64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT typeof(value), length(value) FROM cursorDiskKV WHERE key = ?`,
		key,
	).Scan(&typ, &length))
	if wantNull {
		assert.Equal(t, "null", typ)
		return
	}
	assert.Equal(t, "blob", typ)
	require.True(t, length.Valid)
	assert.Zero(t, length.Int64)
}

func cursorIDEStringResult(t *testing.T, text string) jsontext.Value {
	t.Helper()
	raw, err := json.Marshal(text)
	require.NoError(t, err)
	return jsontext.Value(raw)
}

func TestCursorIDEProviderDiscoverAndParse(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{
		{
			id:        "0cd7922b-f080-4672-b26f-2d521feee055",
			name:      "Factory course status",
			createdAt: 1782026756842, // 2026-06-21T07:25:56.842Z
			updatedAt: 1782026791522, // 2026-06-21T07:26:31.522Z
			cwd:       "/Users/alice/dev/dark-factory",
			repoPath:  "/Users/alice/dev/dark-factory",
			branch:    "dev",
			bubbles: []cursorIDETestBubble{
				{
					id: "8572a71d-1e3b-4602-bcbb-b76830401b89", bubbleType: cursorIDEBubbleTypeUser,
					text:      "give me an overview on the development status",
					createdAt: "2026-06-21T07:27:29.606Z",
				},
				{
					id: "7337a4cc-dd16-42d3-961e-18c15afba4ca", bubbleType: cursorIDEBubbleTypeAssistant,
					text:      "I'll inspect the factory-course package structure.",
					createdAt: "2026-06-21T07:27:31.522Z",
				},
				{
					id: "25b40601-e097-42e9-b695-d55aa242e920", bubbleType: cursorIDEBubbleTypeAssistant,
					createdAt: "2026-06-21T07:27:32.000Z",
					tool: &cursorIDEToolFormerData{
						ToolCallID: "tool_d4d61399",
						Name:       "glob_file_search",
						RawArgs:    `{"targetDirectory":"/Users/alice/dev/dark-factory","globPattern":"**/*"}`,
						Result:     cursorIDEStringResult(t, `{"directories":[{"absPath":"/Users/alice/dev/dark-factory","files":[]}]}`),
					},
				},
			},
		},
		{
			// An empty draft composer: no headers, so it must not surface as
			// a session at all.
			id:        "empty-draft-0000-0000-0000-000000000000",
			name:      "",
			createdAt: 1782026756000,
			updatedAt: 1782026756000,
		},
	})
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{
		Roots: []string{root}, Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"state.vscdb", "state.vscdb-*"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentCursorIDE, discovered[0].Provider)
	assert.Equal(t, dbPath, discovered[0].DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	require.NotZero(t, fingerprint.MTimeNS)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: discovered[0], Machine: "devbox", Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1, "the empty draft composer must not surface as a session")

	sess := outcome.Results[0].Result.Session
	messages := outcome.Results[0].Result.Messages
	assert.Equal(t, "cursor-ide:0cd7922b-f080-4672-b26f-2d521feee055", sess.ID)
	assert.Equal(t, parser.AgentCursorIDE, sess.Agent)
	assert.Equal(t, "Factory course status", sess.SessionName)
	assert.Equal(t, "/Users/alice/dev/dark-factory", sess.Cwd)
	assert.Equal(t, "dark_factory", sess.Project)
	assert.Equal(t, "dev", sess.GitBranch)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "give me an overview on the development status", sess.FirstMessage)

	// Bubble createdAt values are ISO-8601 strings, unlike composerData's
	// epoch milliseconds. StartedAt is the earliest bubble, not the earlier
	// composer stamp (07:25:56.842Z). This fixture's lastUpdatedAt
	// (07:26:31.522Z) lags the final bubble, so EndedAt comes from the latest
	// message timestamp instead.
	assert.Equal(t, time.Date(2026, 6, 21, 7, 27, 29, 606_000_000, time.UTC), sess.StartedAt)
	assert.Equal(t, time.Date(2026, 6, 21, 7, 27, 32, 0, time.UTC), sess.EndedAt)
	// Both encodings describe the same real conversation, so they must land
	// within the same window rather than merely both parsing without error.
	assert.WithinDuration(t, sess.StartedAt, sess.EndedAt, 2*time.Minute)

	require.Len(t, messages, 3)
	assert.Equal(t, parser.RoleUser, messages[0].Role)
	assert.Equal(t, "give me an overview on the development status", messages[0].Content)
	assert.Equal(t, parser.RoleAssistant, messages[1].Role)
	assert.Equal(t, "I'll inspect the factory-course package structure.", messages[1].Content)
	assert.Equal(t, parser.RoleAssistant, messages[2].Role)
	assert.True(t, messages[2].HasToolUse)
	require.Len(t, messages[2].ToolCalls, 1)
	assert.Equal(t, "glob_file_search", messages[2].ToolCalls[0].ToolName)
	assert.Contains(t, messages[2].ToolCalls[0].InputJSON, "globPattern")
	require.Len(t, messages[2].ToolResults, 1)
	assert.Contains(t, messages[2].ToolResults[0].ContentRaw, "absPath")

	// Ordering must come from fullConversationHeadersOnly, not from a
	// lexicographic bubble-key scan.
	for i, m := range messages {
		assert.Equal(t, i, m.Ordinal)
	}
}

func TestCursorIDEProviderObjectToolResult(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../testdata/cursor-ide-object-tool-result.json")
	require.NoError(t, err)
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{
		{id: "a-healthy", bubbles: []cursorIDETestBubble{{id: "before", bubbleType: 1, text: "before"}}},
		{id: "object-result", bubbles: []cursorIDETestBubble{{id: "tool-bubble", bubbleType: 2, raw: raw}}},
		{id: "z-healthy", bubbles: []cursorIDETestBubble{{id: "after", bubbleType: 1, text: "after"}}},
	})
	provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{Roots: []string{filepath.Dir(dbPath)}, Machine: "test"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "test", Fingerprint: fingerprint})
	t.Logf("container results=%d error=%v", len(outcome.Results), err)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 3)
	var ids []string
	for _, entry := range outcome.Results {
		result := entry.Result
		ids = append(ids, result.Session.ID)
		assert.False(t, result.Session.IsTruncated)
		require.Len(t, result.Messages, 1)
		msg := result.Messages[0]
		switch result.Session.ID {
		case "cursor-ide:a-healthy":
			assert.Equal(t, "before", msg.Content)
			assert.Equal(t, "before", msg.SourceUUID)
		case "cursor-ide:z-healthy":
			assert.Equal(t, "after", msg.Content)
			assert.Equal(t, "after", msg.SourceUUID)
		case "cursor-ide:object-result":
			assert.Equal(t, "tool-bubble", msg.SourceUUID)
			assert.Equal(t, parser.RoleAssistant, msg.Role)
			assert.True(t, msg.HasToolUse)
			require.Len(t, msg.ToolCalls, 1)
			assert.Equal(t, "todo_write", msg.ToolCalls[0].ToolName)
			assert.Equal(t, "00000000-0000-4000-8000-000000000001", msg.ToolCalls[0].ToolUseID)
			assert.Equal(t, `{"todos":[{"id":"sample-task","content":"sample-task","status":"TODO_STATUS_IN_PROGRESS","createdAt":"1782026756842","updatedAt":"1782026756842","dependencies":[]}],"merge":true}`, msg.ToolCalls[0].InputJSON)
			require.Len(t, msg.ToolResults, 1)
			want := `{"success":true,"readyTaskIds":[],"needsInProgressTodos":false,"finalTodos":[{"content":"sample-task","status":"in_progress","id":"sample-task","dependencies":[]}],"initialTodos":[{"content":"sample-task","status":"completed","id":"sample-task","dependencies":[]}],"wasMerge":true}`
			tr := msg.ToolResults[0]
			assert.Equal(t, "00000000-0000-4000-8000-000000000001", tr.ToolUseID)
			assert.Equal(t, want, parser.DecodeContent(tr.ContentRaw))
			assert.Equal(t, len(want), tr.ContentLength)
			var text string
			require.NoError(t, json.Unmarshal([]byte(tr.ContentRaw), &text))
			assert.Equal(t, want, text)
		}
	}
	assert.ElementsMatch(t, []string{"cursor-ide:a-healthy", "cursor-ide:object-result", "cursor-ide:z-healthy"}, ids)
}

func TestParseCursorIDEComposer_ResultValues(t *testing.T) {
	for _, tc := range []struct {
		name, field, want, wantRaw string
	}{
		{"string", `,"result":"  café\n\"ok\"\\  "`, "  café\n\"ok\"\\  ", `"  café\n\"ok\"\\  "`},
		{"object", `,"result":{ "ok": true }`, `{ "ok": true }`, `"{ \"ok\": true }"`},
		{"array", `,"result":[1, "two"]`, `[1, "two"]`, `"[1, \"two\"]"`},
		{"number-42", `,"result":42`, "42", `"42"`},
		{"boolean", `,"result":true`, "true", `"true"`},
		{"null", `,"result":null`, "", ""},
		{"absent", "", "", ""},
		{"empty-string", `,"result":""`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"type":2,"text":"visible","toolFormerData":{"toolCallId":"call","name":"sample_tool","rawArgs":"{}"` + tc.field + `}}`)
			dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{id: "result-values", bubbles: []cursorIDETestBubble{
				{id: "tool", bubbleType: 2, raw: raw},
				{id: "visible", bubbleType: 2, text: "answer"},
				{id: "bookkeeping", bubbleType: 3},
			}}})
			conn, err := openCursorIDEDB(dbPath)
			require.NoError(t, err)
			defer conn.Close()
			info, err := os.Stat(dbPath)
			require.NoError(t, err)
			result, err := parseCursorIDEComposer(t.Context(), conn, dbPath, "result-values", "test", info)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Session.IsTruncated)
			require.Len(t, result.Messages, 2)
			msg := result.Messages[0]
			assert.Equal(t, "tool", msg.SourceUUID)
			assert.Equal(t, "visible", msg.Content)
			assert.Equal(t, parser.RoleAssistant, msg.Role)
			assert.True(t, msg.HasToolUse)
			require.Len(t, msg.ToolCalls, 1)
			assert.Equal(t, "call", msg.ToolCalls[0].ToolUseID)
			assert.Equal(t, "sample_tool", msg.ToolCalls[0].ToolName)
			assert.Equal(t, "{}", msg.ToolCalls[0].InputJSON)
			assert.Equal(t, "answer", result.Messages[1].Content)
			assert.Equal(t, "visible", result.Messages[1].SourceUUID)
			assert.Empty(t, result.Messages[1].ToolResults)
			if tc.want == "" {
				assert.Empty(t, msg.ToolResults)
				return
			}
			require.Len(t, msg.ToolResults, 1)
			tr := msg.ToolResults[0]
			assert.Equal(t, "call", tr.ToolUseID)
			assert.Equal(t, tc.wantRaw, tr.ContentRaw)
			assert.Equal(t, tc.want, parser.DecodeContent(tr.ContentRaw))
			assert.Equal(t, len(tc.want), tr.ContentLength)
			t.Logf("preserved text=%s ContentRaw=%s bytes=%d", parser.DecodeContent(tr.ContentRaw), tr.ContentRaw, tr.ContentLength)
		})
	}
}

func TestParseCursorIDEComposer_MalformedResult(t *testing.T) {
	t.Parallel()
	const raw = `{"type":2,"toolFormerData":{"result":{"success":true}`
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{id: "malformed-result", bubbles: []cursorIDETestBubble{
		{id: "before", bubbleType: 1, text: "before"},
		{id: "broken", bubbleType: 2, raw: []byte(raw)},
	}}})
	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	result, err := parseCursorIDEComposer(t.Context(), conn, dbPath, "malformed-result", "test", info)
	require.Error(t, err)
	assert.Nil(t, result)
	t.Logf("input=%s error=%v", raw, err)
}

func TestCursorIDEFindSourceAndFingerprint(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "142856b4-34d8-4950-ba25-b45fe1c47941",
		name:      "Thread",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{{
			id: "b1", bubbleType: cursorIDEBubbleTypeUser,
			text: "hi", createdAt: "2026-06-21T07:27:29.606Z",
		}},
	}})
	root := filepath.Dir(dbPath)
	composerID := "142856b4-34d8-4950-ba25-b45fe1c47941"
	virtualPath := parser.VirtualSourcePath(dbPath, composerID)

	provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{
		Roots: []string{root}, Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "devbox~cursor-ide:" + composerID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.NotZero(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	// A vanished composer (row deleted, DB file still present) fingerprints
	// as keyed-empty rather than erroring, so Parse runs and force-replaces
	// the deleted session out of the archive.
	ghost := found
	if src, ok := ghost.Opaque.(sourceset.MultiSessionSource); ok {
		src.MemberID = "does-not-exist"
		src.Path = parser.VirtualSourcePath(dbPath, "does-not-exist")
		ghost.Opaque = src
	}
	ghostFingerprint, err := provider.Fingerprint(t.Context(), ghost)
	require.NoError(t, err)
	assert.Empty(t, ghostFingerprint.Hash)
}

func TestParseCursorIDEComposer_ToleratesMissingBubbleRow(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "gap-0000-0000-0000-000000000000",
		name:      "Gappy thread",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{
			{id: "missing", bubbleType: cursorIDEBubbleTypeUser, text: "never written"},
			{id: "b2", bubbleType: cursorIDEBubbleTypeUser, text: "hello", createdAt: "2026-06-21T07:27:29.606Z"},
		},
		omitBubbleIDs: map[string]bool{"missing": true},
	}})

	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"gap-0000-0000-0000-000000000000", "devbox", info,
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Messages, 1)
	assert.Equal(t, "hello", result.Messages[0].Content)
	assert.True(t, result.Session.IsTruncated,
		"a transcript with a missing bubble row must be flagged truncated")
}

func TestParseCursorIDEComposer_EmptyComposerSkipped(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id: "empty-0000-0000-0000-000000000000",
	}})
	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"empty-0000-0000-0000-000000000000", "devbox", info,
	)
	require.NoError(t, err)
	assert.Nil(t, result)
}

func TestParseCursorIDEComposer_MalformedBubbleFailsInsteadOfTruncating(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "corrupt-bubble-0000-0000-000000000000",
		name:      "Corrupt bubble",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{
			{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "kept", createdAt: "2026-06-21T07:27:29.606Z"},
			{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:27:31.522Z"},
		},
	}})
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(),
		`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
		[]byte(`{"type": "not-an-int"`),
		"bubbleId:corrupt-bubble-0000-0000-000000000000:b2",
	)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"corrupt-bubble-0000-0000-000000000000", "devbox", info,
	)
	require.Error(t, err,
		"a stored bubble that no longer decodes must fail, not truncate the transcript")
	assert.Nil(t, result)
}

func TestParseCursorIDEComposer_MalformedComposerFailsInsteadOfRetiring(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "corrupt-doc-0000-0000-000000000000",
		name:      "Corrupt doc",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{{
			id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "hi",
			createdAt: "2026-06-21T07:27:29.606Z",
		}},
	}})
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(),
		`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
		[]byte(`{"fullConversationHeadersOnly": [truncated`),
		"composerData:corrupt-doc-0000-0000-000000000000",
	)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"corrupt-doc-0000-0000-000000000000", "devbox", info,
	)
	require.Error(t, err,
		"a composer row that no longer decodes must fail, not read as a clean no-session")
	assert.Nil(t, result)

	_, _, err = loadCursorIDEComposerMeta(
		t.Context(), conn, "corrupt-doc-0000-0000-000000000000",
	)
	require.Error(t, err,
		"the freshness meta load must not fingerprint a malformed composer as vanished")
}

func TestParseCursorIDEComposer_EndedAtNotBeforeLastMessage(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "stale-stamp-0000-0000-000000000000",
		name:      "Stale stamp",
		createdAt: 1782026756842, // 2026-06-21T07:25:56.842Z
		updatedAt: 1782026791522, // 2026-06-21T07:26:31.522Z, before the bubbles
		bubbles: []cursorIDETestBubble{
			{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "hi", createdAt: "2026-06-21T07:27:29.606Z"},
			{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:28:05.000Z"},
		},
	}})
	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"stale-stamp-0000-0000-000000000000", "devbox", info,
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, time.Date(2026, 6, 21, 7, 28, 5, 0, time.UTC), result.Session.EndedAt,
		"a stale lastUpdatedAt must not place EndedAt before the final message")
	assert.False(t, result.Session.EndedAt.Before(result.Session.StartedAt))
}

func TestParseCursorIDEComposer_SessionBounds(t *testing.T) {
	const composerID = "session-bounds-0000-0000-000000000000"
	tests := []struct {
		name      string
		createdAt int64
		updatedAt int64
		bubbles   []cursorIDETestBubble
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "composer stamp days before the first bubble",
			createdAt: time.Date(2026, 6, 14, 9, 0, 0, 0, time.UTC).UnixMilli(),
			updatedAt: time.Date(2026, 6, 21, 7, 28, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:27:31.522Z"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 27, 29, 606_000_000, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 28, 0, 0, time.UTC),
		},
		{
			name:      "composer stamp days after the last bubble",
			createdAt: time.Date(2026, 6, 28, 9, 0, 0, 0, time.UTC).UnixMilli(),
			updatedAt: time.Date(2026, 6, 21, 7, 28, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:27:31.522Z"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 27, 29, 606_000_000, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 28, 0, 0, time.UTC),
		},
		{
			name:      "earliest bubble is not first in header order",
			createdAt: time.Date(2026, 6, 21, 7, 0, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:20:00.000Z"},
				{id: "b3", bubbleType: cursorIDEBubbleTypeUser, text: "follow up", createdAt: "2026-06-21T07:30:00.000Z"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 20, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 30, 0, 0, time.UTC),
		},
		{
			name:      "untimestamped first bubble is skipped",
			createdAt: time.Date(2026, 6, 14, 9, 0, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:27:31.522Z"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 27, 31, 522_000_000, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 27, 31, 522_000_000, time.UTC),
		},
		{
			name:      "composer stamp on the next UTC date",
			createdAt: time.Date(2026, 6, 22, 0, 30, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T23:58:00.000Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-22T00:02:00.000Z"},
			},
			wantStart: time.Date(2026, 6, 21, 23, 58, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 6, 22, 0, 2, 0, 0, time.UTC),
		},
		{
			name:      "zero composer stamp",
			createdAt: 0,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply", createdAt: "2026-06-21T07:27:31.522Z"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 27, 29, 606_000_000, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 27, 31, 522_000_000, time.UTC),
		},
		{
			name:      "no bubble timestamps falls back to composer stamps",
			createdAt: time.Date(2026, 6, 21, 7, 25, 56, 842_000_000, time.UTC).UnixMilli(),
			updatedAt: time.Date(2026, 6, 21, 7, 40, 0, 0, time.UTC).UnixMilli(),
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "reply"},
			},
			wantStart: time.Date(2026, 6, 21, 7, 25, 56, 842_000_000, time.UTC),
			wantEnd:   time.Date(2026, 6, 21, 7, 40, 0, 0, time.UTC),
		},
		{
			name:      "no timestamps at all",
			createdAt: 0,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
				id:        composerID,
				name:      "Session bounds",
				createdAt: tt.createdAt,
				updatedAt: tt.updatedAt,
				bubbles:   tt.bubbles,
			}})
			conn, err := openCursorIDEDB(dbPath)
			require.NoError(t, err)
			defer conn.Close()
			info, err := os.Stat(dbPath)
			require.NoError(t, err)

			result, err := parseCursorIDEComposer(
				t.Context(), conn, dbPath, composerID, "devbox", info,
			)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t,
				[2]time.Time{tt.wantStart, tt.wantEnd},
				[2]time.Time{result.Session.StartedAt, result.Session.EndedAt},
			)
		})
	}
}

func TestCursorIDEParseContainerKeepsSiblingsPastNullComposer(t *testing.T) {
	// NULL and a stored zero-length BLOB both scan into a zero-length []byte,
	// but they are distinct SQLite storage shapes (sql.ErrNoRows never fires
	// for either). The guard is len(raw) == 0, not raw == nil, precisely so a
	// database holding either shape stops failing; both cases must be proven
	// separately so a regression narrowing the predicate to raw == nil would
	// be caught.
	cases := []struct {
		name  string
		value any
	}{
		{name: "null", value: nil},
		{name: "empty-blob", value: []byte{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := createCursorIDEDB(t, []cursorIDETestComposer{
				{
					id:        "husk-0000-0000-0000-000000000000",
					name:      "Husk chat",
					createdAt: 1782026756842,
					updatedAt: 1782026791522,
					bubbles: []cursorIDETestBubble{{
						id: "b1", bubbleType: cursorIDEBubbleTypeUser,
						text: "will be husked", createdAt: "2026-06-21T07:27:29.606Z",
					}},
				},
				{
					id:        "sibling-one-0000-0000-000000000000",
					name:      "Sibling one",
					createdAt: 1782026756842,
					updatedAt: 1782026791522,
					bubbles: []cursorIDETestBubble{{
						id: "b1", bubbleType: cursorIDEBubbleTypeUser,
						text: "kept one", createdAt: "2026-06-21T07:27:29.606Z",
					}},
				},
				{
					id:        "sibling-two-0000-0000-000000000000",
					name:      "Sibling two",
					createdAt: 1782026756842,
					updatedAt: 1782026791522,
					bubbles: []cursorIDETestBubble{{
						id: "b1", bubbleType: cursorIDEBubbleTypeUser,
						text: "kept two", createdAt: "2026-06-21T07:27:29.606Z",
					}},
				},
			})
			writer, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(),
				`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
				tc.value, "composerData:husk-0000-0000-0000-000000000000",
			)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			assertCursorDiskKVStoredShape(t, dbPath,
				"composerData:husk-0000-0000-0000-000000000000", tc.value == nil)

			root := filepath.Dir(dbPath)
			provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{
				Roots: []string{root}, Machine: "devbox",
			})
			require.True(t, ok)

			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)

			fingerprint, err := provider.Fingerprint(t.Context(), discovered[0])
			require.NoError(t, err)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
				Source: discovered[0], Machine: "devbox", Fingerprint: fingerprint,
			})
			require.NoError(t, err,
				"a husk composer must not fail the whole container fan-out")
			require.Len(t, outcome.Results, 2,
				"both healthy siblings must survive past the husk composer")

			var ids []string
			var siblingOne parser.ParseResult
			for _, r := range outcome.Results {
				ids = append(ids, r.Result.Session.ID)
				if r.Result.Session.ID == "cursor-ide:sibling-one-0000-0000-000000000000" {
					siblingOne = r.Result
				}
			}
			assert.ElementsMatch(t, []string{
				"cursor-ide:sibling-one-0000-0000-000000000000",
				"cursor-ide:sibling-two-0000-0000-000000000000",
			}, ids)
			assert.NotContains(t, ids, "cursor-ide:husk-0000-0000-0000-000000000000")

			// P3: a surviving sibling's full parsed-session metadata contract
			// (not just its ID) is unaffected by a sibling husk elsewhere in the
			// same container.
			require.Len(t, siblingOne.Messages, 1)
			assert.Equal(t, "kept one", siblingOne.Messages[0].Content)
			assert.Equal(t, "b1", siblingOne.Messages[0].SourceUUID)
			assert.False(t, siblingOne.Session.IsTruncated)
			assert.Equal(t, "Sibling one", siblingOne.Session.SessionName)
			assert.NotEmpty(t, siblingOne.Session.File.Hash)
			assert.False(t, siblingOne.Session.StartedAt.IsZero())
			assert.False(t, siblingOne.Session.EndedAt.IsZero())
			// P7: cursor-ide assigns none of these lineage fields; a sibling
			// surviving a husk composer must not pick any of them up either.
			assert.Empty(t, siblingOne.Session.RelationshipType)
			assert.Empty(t, siblingOne.Session.SourceVersion)
			assert.Empty(t, siblingOne.Session.ParentSessionID)
			assert.Empty(t, siblingOne.Session.TerminationStatus)
		})
	}
}

func TestParseCursorIDEComposer_NullBubbleValueBecomesGap(t *testing.T) {
	// NULL and a stored zero-length BLOB are distinct storage shapes but must
	// take the same absent path; see the guard-boundary note in
	// TestCursorIDEParseContainerKeepsSiblingsPastNullComposer.
	cases := []struct {
		name  string
		value any
	}{
		{name: "null", value: nil},
		{name: "empty-blob", value: []byte{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			composer := []cursorIDETestComposer{{
				id:        "null-bubble-0000-0000-000000000000",
				name:      "Null bubble thread",
				createdAt: 1782026756842,
				updatedAt: 1782026791522,
				bubbles: []cursorIDETestBubble{
					{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "kept", createdAt: "2026-06-21T07:27:29.606Z"},
					{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "will be husked", createdAt: "2026-06-21T07:27:31.522Z"},
				},
			}}

			// Reference digest: the same composer with bubble b2 intact. This
			// is the one input for which cursorIDEComposerDigest becomes newly
			// reachable by this diff: on base, loadCursorIDEBubble errored at
			// header b2 and parseCursorIDEComposer returned before the digest
			// call. P6 requires the digest to hash every stored bubble's key
			// and value bytes unconditionally, so husking b2 must change it.
			intactPath := createCursorIDEDB(t, composer)
			intactConn, err := openCursorIDEDB(intactPath)
			require.NoError(t, err)
			intactInfo, err := os.Stat(intactPath)
			require.NoError(t, err)
			intactResult, err := parseCursorIDEComposer(
				t.Context(), intactConn, intactPath,
				"null-bubble-0000-0000-000000000000", "devbox", intactInfo,
			)
			require.NoError(t, err)
			require.NotNil(t, intactResult)
			require.NotEmpty(t, intactResult.Session.File.Hash)
			require.NoError(t, intactConn.Close())

			dbPath := createCursorIDEDB(t, composer)
			writer, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(),
				`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
				tc.value, "bubbleId:null-bubble-0000-0000-000000000000:b2",
			)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			assertCursorDiskKVStoredShape(t, dbPath,
				"bubbleId:null-bubble-0000-0000-000000000000:b2", tc.value == nil)

			conn, err := openCursorIDEDB(dbPath)
			require.NoError(t, err)
			defer conn.Close()
			info, err := os.Stat(dbPath)
			require.NoError(t, err)

			result, err := parseCursorIDEComposer(
				t.Context(), conn, dbPath,
				"null-bubble-0000-0000-000000000000", "devbox", info,
			)
			require.NoError(t, err,
				"a bubble whose value is NULL or empty must become a truncation gap, not a fatal error")
			require.NotNil(t, result)
			require.Len(t, result.Messages, 1)
			assert.Equal(t, "kept", result.Messages[0].Content)
			assert.True(t, result.Session.IsTruncated,
				"a transcript with a husked bubble row must be flagged truncated")
			assert.Zero(t, result.Session.MalformedLines,
				"this diff writes no malformed-line counter for a husk bubble")
			assert.Equal(t, "b1", result.Messages[0].SourceUUID,
				"the surviving message's SourceUUID must be unchanged")

			assert.NotEmpty(t, result.Session.File.Hash)
			assert.NotEqual(t, intactResult.Session.File.Hash, result.Session.File.Hash,
				"husking bubble b2 must change the composer digest")
		})
	}
}

func TestCursorIDEEmptyJSONObjectValuesTakeExistingPaths(t *testing.T) {
	t.Run("composer", func(t *testing.T) {
		dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
			id: "empty-object-composer-0000-00000000",
		}})
		writer, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(),
			`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
			[]byte(`{}`), "composerData:empty-object-composer-0000-00000000",
		)
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		conn, err := openCursorIDEDB(dbPath)
		require.NoError(t, err)
		defer conn.Close()
		info, err := os.Stat(dbPath)
		require.NoError(t, err)

		result, err := parseCursorIDEComposer(
			t.Context(), conn, dbPath,
			"empty-object-composer-0000-00000000", "devbox", info,
		)
		require.NoError(t, err,
			"a two-byte {} value decodes cleanly and must not take the absent path")
		assert.Nil(t, result,
			"a composer with zero headers must not surface as a session")

		// parseCursorIDEComposer's (nil, nil) return is identical whether the
		// guard fired or the value decoded to zero headers, so it cannot by
		// itself prove {} took the decode path rather than the absent path. The
		// discriminator lives one level down: loadCursorIDEComposerMeta reports
		// ok=true with a real digest for a value that decoded (this {} case),
		// and ok=false with a zero meta for a husk (TestLoadCursorIDEComposerMetaNullValueReportsNotFound).
		// A guard broadened to catch len(raw) <= 2 would flip this ok to false,
		// which is exactly the false-positive this row exists to catch.
		meta, ok, err := loadCursorIDEComposerMeta(
			t.Context(), conn, "empty-object-composer-0000-00000000",
		)
		require.NoError(t, err)
		assert.True(t, ok,
			"a decoded {} composer must report found, unlike a husk composer")
		assert.NotEmpty(t, meta.digest,
			"a decoded {} composer must fingerprint with a real digest")
	})

	t.Run("bubble", func(t *testing.T) {
		dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
			id:        "empty-object-bubble-0000-0000000000",
			name:      "Empty object bubble",
			createdAt: 1782026756842,
			updatedAt: 1782026791522,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "kept", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "will be emptied", createdAt: "2026-06-21T07:27:31.522Z"},
			},
		}})
		writer, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(),
			`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
			[]byte(`{}`), "bubbleId:empty-object-bubble-0000-0000000000:b2",
		)
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		conn, err := openCursorIDEDB(dbPath)
		require.NoError(t, err)
		defer conn.Close()
		info, err := os.Stat(dbPath)
		require.NoError(t, err)

		result, err := parseCursorIDEComposer(
			t.Context(), conn, dbPath,
			"empty-object-bubble-0000-0000000000", "devbox", info,
		)
		require.NoError(t, err,
			"a two-byte {} bubble value decodes cleanly and must not take the absent path")
		require.NotNil(t, result)
		require.Len(t, result.Messages, 1)
		assert.Equal(t, "kept", result.Messages[0].Content)
		assert.True(t, result.Session.IsTruncated,
			"a bubble that decodes but renders nothing still takes the truncation path")

		// parseCursorIDEComposer's outer result (one surviving message,
		// truncated=true) is identical whether the {} bubble decoded and then
		// rendered nothing, or the row was an absent husk, so it cannot by
		// itself prove {} reached the renderless-bubble branch rather than the
		// absent-bubble branch. The discriminator is one level down, at
		// loadCursorIDEBubble itself: a decoded {} returns a non-nil bubble
		// (this case), while a husk returns nil
		// (TestParseCursorIDEComposer_NullBubbleValueBecomesGap). A guard
		// broadened to catch len(raw) <= 2 would flip this to nil, which is
		// exactly the false-positive this row exists to catch.
		bubble, err := loadCursorIDEBubble(
			t.Context(), conn,
			"empty-object-bubble-0000-0000000000", "b2",
		)
		require.NoError(t, err)
		require.NotNil(t, bubble,
			"a decoded {} bubble must return non-nil, unlike a husk bubble")
		assert.Equal(t, cursorIDEBubble{}, *bubble,
			"a {} bubble decodes to a zero-valued struct, not an absence")
	})
}

func TestLoadCursorIDEComposerMetaNullValueReportsNotFound(t *testing.T) {
	// NULL and a stored zero-length BLOB are distinct storage shapes but must
	// take the same absent path; see the guard-boundary note in
	// TestCursorIDEParseContainerKeepsSiblingsPastNullComposer.
	cases := []struct {
		name  string
		value any
	}{
		{name: "null", value: nil},
		{name: "empty-blob", value: []byte{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
				id:        "null-meta-0000-0000-000000000000",
				name:      "Null meta chat",
				createdAt: 1782026756842,
				updatedAt: 1782026791522,
				bubbles: []cursorIDETestBubble{{
					id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "hi",
					createdAt: "2026-06-21T07:27:29.606Z",
				}},
			}})
			writer, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(),
				`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
				tc.value, "composerData:null-meta-0000-0000-000000000000",
			)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			assertCursorDiskKVStoredShape(t, dbPath,
				"composerData:null-meta-0000-0000-000000000000", tc.value == nil)

			conn, err := openCursorIDEDB(dbPath)
			require.NoError(t, err)
			defer conn.Close()

			meta, ok, err := loadCursorIDEComposerMeta(
				t.Context(), conn, "null-meta-0000-0000-000000000000",
			)
			require.NoError(t, err,
				"a NULL or empty composer value must fingerprint as absent, not error")
			assert.False(t, ok)
			assert.Equal(t, cursorIDEComposerMeta{}, meta)

			assert.True(t, CursorIDEComposerExists(t.Context(), dbPath, "null-meta-0000-0000-000000000000"),
				"the key remains present in cursorDiskKV even though its value is NULL or empty")
		})
	}
}

func TestParseCursorIDEComposer_TypelessBubbleFallsBackToHeaderType(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "typeless-0000-0000-0000-000000000000",
		name:      "Typeless bubble",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{
			{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "ask", createdAt: "2026-06-21T07:27:29.606Z"},
			{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "answer", createdAt: "2026-06-21T07:27:31.522Z"},
		},
	}})
	// Strip the type field from the assistant bubble's row, as a shrunk or
	// partially-written row would: the header still records the turn's role.
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(),
		`UPDATE cursorDiskKV SET value = ? WHERE key = ?`,
		[]byte(`{"text": "answer", "createdAt": "2026-06-21T07:27:31.522Z"}`),
		"bubbleId:typeless-0000-0000-0000-000000000000:b2",
	)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	result, err := parseCursorIDEComposer(
		t.Context(), conn, dbPath,
		"typeless-0000-0000-0000-000000000000", "devbox", info,
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Messages, 2,
		"a bubble missing its type field must fall back to the header's role")
	assert.Equal(t, parser.RoleUser, result.Messages[0].Role)
	assert.Equal(t, parser.RoleAssistant, result.Messages[1].Role)
	assert.Equal(t, "answer", result.Messages[1].Content)
}

func TestCursorIDEParseEachReadsComposersOneAtATime(t *testing.T) {
	composer := func(id string) cursorIDETestComposer {
		return cursorIDETestComposer{
			id: id, name: id, createdAt: 1782026756842, updatedAt: 1782026791522,
			bubbles: []cursorIDETestBubble{{
				id: "b1", bubbleType: 1, text: id, createdAt: "2026-06-21T07:27:29.606Z",
			}},
		}
	}
	setup := func(t *testing.T) (parser.Provider, parser.ParseRequest, string) {
		t.Helper()
		dbPath := createCursorIDEDB(t, []cursorIDETestComposer{
			composer("composer-a"), composer("composer-b"), composer("composer-c"),
		})
		provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{
			Roots: []string{filepath.Dir(dbPath)}, Machine: "test",
		})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		return provider, parser.ParseRequest{Source: sources[0], Machine: "test", Fingerprint: fingerprint}, dbPath
	}

	t.Run("matches Parse", func(t *testing.T) {
		provider, req, _ := setup(t)
		collected, err := provider.Parse(t.Context(), req)
		require.NoError(t, err)
		var want []string
		for _, r := range collected.Results {
			want = append(want, r.Result.Session.ID)
		}
		var got []string
		outcome, err := sourceset.ParseEach(t.Context(), provider, req, func(r parser.ParseResultOutcome) error {
			got = append(got, r.Result.Session.ID)
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Len(t, got, 3)
		assert.Nil(t, outcome.Results)
		assert.True(t, outcome.ResultSetComplete)
		assert.True(t, outcome.ForceReplace)
	})

	t.Run("reads each composer after the previous yield", func(t *testing.T) {
		provider, req, dbPath := setup(t)
		var got []string
		_, err := sourceset.ParseEach(t.Context(), provider, req, func(r parser.ParseResultOutcome) error {
			if len(got) == 0 {
				writer, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				defer writer.Close()
				_, err = writer.ExecContext(t.Context(),
					`DELETE FROM cursorDiskKV WHERE key = ?`,
					cursorIDEComposerKeyPrefix+"composer-c",
				)
				require.NoError(t, err)
			}
			got = append(got, r.Result.Session.ID)
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"cursor-ide:composer-a", "cursor-ide:composer-b"}, got)
	})

	t.Run("yield error stops the parse", func(t *testing.T) {
		provider, req, _ := setup(t)
		sentinel := errors.New("stop")
		calls := 0
		_, err := sourceset.ParseEach(t.Context(), provider, req, func(parser.ParseResultOutcome) error {
			calls++
			return sentinel
		})
		require.ErrorIs(t, err, sentinel)
		assert.Equal(t, 1, calls)
	})
}

// TestCursorIDEContainerFingerprintIgnoresEmptyWAL pins that a reader-created
// empty state.vscdb-wal does not change the container fingerprint. SQLite
// creates that empty WAL whenever any connection (including this process's
// own read-only scans) opens the WAL-mode database and deletes it on close,
// so counting its mtime or header made every scan look like a change and
// reparse the whole container in a loop while Cursor was not even running.
func TestCursorIDEContainerFingerprintIgnoresEmptyWAL(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "142856b4-34d8-4950-ba25-b45fe1c47941",
		name:      "Thread",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
	}})
	walPath := dbPath + "-wal"
	_ = os.Remove(walPath)
	src := sourceset.MultiSessionSource{Container: dbPath, Path: dbPath}

	before, err := cursorIDEFingerprintSource(t.Context(), src)
	require.NoError(t, err)
	require.NotEmpty(t, before.Hash)

	require.NoError(t, os.WriteFile(walPath, nil, 0o644))
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(walPath, future, future))
	withEmptyWAL, err := cursorIDEFingerprintSource(t.Context(), src)
	require.NoError(t, err)
	assert.Equal(t, before, withEmptyWAL,
		"an empty WAL holds no frames and must not change the fingerprint")

	// A WAL that can carry frames still counts.
	frames := make([]byte, 4096)
	binary.BigEndian.PutUint32(frames[0:4], parser.SqliteWALMagicBE)
	require.NoError(t, os.WriteFile(walPath, frames, 0o644))
	require.NoError(t, os.Chtimes(walPath, future, future))
	withFrames, err := cursorIDEFingerprintSource(t.Context(), src)
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, withFrames.Hash)
	assert.Equal(t, future.UnixNano(), withFrames.MTimeNS)
}

// TestCursorIDEClassifyPathIgnoresEmptyWALEvents pins that the create and
// delete events of a reader's empty WAL do not resolve to the container, so
// a scan's own read connection cannot schedule the next scan. A WAL holding
// frames, and the database file itself, still resolve.
func TestCursorIDEClassifyPathIgnoresEmptyWALEvents(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        "142856b4-34d8-4950-ba25-b45fe1c47941",
		name:      "Thread",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
	}})
	root := filepath.Dir(dbPath)
	walPath := dbPath + "-wal"

	_ = os.Remove(walPath)
	_, ok := cursorIDEClassifyPath(root, walPath, true)
	assert.False(t, ok, "a deleted reader WAL must not resolve to the container")

	require.NoError(t, os.WriteFile(walPath, nil, 0o644))
	_, ok = cursorIDEClassifyPath(root, walPath, true)
	assert.False(t, ok, "an empty reader WAL must not resolve to the container")

	require.NoError(t, os.WriteFile(walPath, []byte(testkit.WALWithFrames), 0o644))
	match, ok := cursorIDEClassifyPath(root, walPath, true)
	require.True(t, ok, "a WAL with frames must resolve to the container")
	assert.Equal(t, dbPath, match.Container)

	match, ok = cursorIDEClassifyPath(root, dbPath, true)
	require.True(t, ok)
	assert.Equal(t, dbPath, match.Container)
}

func TestCursorIDEHeaderChunks(t *testing.T) {
	for _, tc := range []struct {
		name, root, first, second       string
		want                            []string
		truncated, malformed, nullFirst bool
	}{
		{"ordered", `{"_v":18,"fullConversationHeadersOnly":[],"headerLog":{"count":2,"chunkCount":2}}`, `[{"bubbleId":"b2","type":2}]`, `[{"bubbleId":"b1","type":1}]`, []string{"b2", "b1"}, false, false, false},
		{"lagging count and extra row", `{"headerLog":{"count":1,"chunkCount":1}}`, `[{"bubbleId":"b1","type":1},{"bubbleId":"b2","type":2}]`, `[{"bubbleId":"stale","type":1}]`, []string{"b1", "b2"}, false, false, false},
		{"missing", `{"headerLog":{"count":1,"chunkCount":2}}`, ``, `[{"bubbleId":"b2","type":2}]`, []string{"b2"}, true, false, false},
		{"all missing", `{"headerLog":{"count":2,"chunkCount":1}}`, ``, ``, nil, true, false, false},
		{"null", `{"headerLog":{"count":1,"chunkCount":2}}`, ``, `[{"bubbleId":"b2","type":2}]`, []string{"b2"}, true, false, true},
		{"empty", `{"headerLog":{"count":1,"chunkCount":2}}`, `[]`, `[{"bubbleId":"b2","type":2}]`, []string{"b2"}, true, false, false},
		{"short", `{"headerLog":{"count":2,"chunkCount":1}}`, `[{"bubbleId":"b1","type":1}]`, ``, []string{"b1"}, true, false, false},
		{"malformed", `{"headerLog":{"count":2,"chunkCount":2}}`, `[{"bubbleId":"b1","type":1}]`, `bad`, nil, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "chunk-test"
			path := createCursorIDEDB(t, []cursorIDETestComposer{{id: id, bubbles: []cursorIDETestBubble{{id: "b1", raw: []byte(`{"text":"hello"}`)}, {id: "b2", raw: []byte(`{"text":"answer"}`)}}}})
			execCursorIDEDB(t, path, `UPDATE cursorDiskKV SET value = ? WHERE key = ?`, tc.root, "composerData:"+id)
			for i, chunk := range []string{tc.first, tc.second} {
				if chunk != "" {
					execCursorIDEDB(t, path, `INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)`, fmt.Sprintf("composerConvHeaders:%s:%06d", id, i), chunk)
				}
			}
			if tc.nullFirst {
				execCursorIDEDB(t, path, `INSERT INTO cursorDiskKV (key, value) VALUES (?, NULL)`, "composerConvHeaders:"+id+":000000")
			}
			conn, err := openCursorIDEDB(path)
			require.NoError(t, err)
			defer conn.Close()
			info, err := os.Stat(path)
			require.NoError(t, err)
			result, err := parseCursorIDEComposer(t.Context(), conn, path, id, "test", info)
			if tc.malformed {
				require.ErrorContains(t, err, "decoding cursor IDE headers composerConvHeaders:chunk-test:000001")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tc.truncated, result.Session.IsTruncated)
			var ids []string
			for _, message := range result.Messages {
				ids = append(ids, message.SourceUUID)
				switch message.SourceUUID {
				case "b1":
					assert.Equal(t, parser.RoleUser, message.Role)
				case "b2":
					assert.Equal(t, parser.RoleAssistant, message.Role)
				}
			}
			assert.Equal(t, tc.want, ids)
		})
	}
}

func TestCursorIDERejectsDamagedToolCallID(t *testing.T) {
	t.Parallel()
	const id = "damaged-tool-id-0000-0000-000000000000"
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{{
		id:        id,
		name:      "Damaged tool ID",
		createdAt: 1782026756842,
		updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{
			{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "run", createdAt: "2026-06-21T07:27:29.606Z"},
			{id: "b2", raw: []byte(`{"type":2,"text":"","createdAt":"2026-06-21T07:27:30.000Z","toolFormerData":{"toolCallId":"c-\ud83d","name":"read_file","rawArgs":"{}","result":"READ OUTPUT"}}`)},
			{id: "b3", raw: []byte(`{"type":2,"text":"","createdAt":"2026-06-21T07:27:31.000Z","toolFormerData":{"toolCallId":"c-\ud83e","name":"write_file","rawArgs":"{}","result":"WRITE OUTPUT"}}`)},
		},
	}})
	conn, err := openCursorIDEDB(dbPath)
	require.NoError(t, err)
	defer conn.Close()
	info, err := os.Stat(dbPath)
	require.NoError(t, err)

	_, err = parseCursorIDEComposer(t.Context(), conn, dbPath, id, "devbox", info)
	require.Error(t, err)
}

func TestCursorIDEContainerParseSkipsDamagedComposerWithoutBlockingSiblings(t *testing.T) {
	t.Parallel()
	dbPath := createCursorIDEDB(t, []cursorIDETestComposer{
		{
			id:        "11111111-1111-4111-8111-111111111111",
			name:      "First clean",
			createdAt: 1782026756842,
			updatedAt: 1782026791522,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "first ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "first reply", createdAt: "2026-06-21T07:27:30.000Z"},
			},
		},
		{
			id:        "22222222-2222-4222-8222-222222222222",
			name:      "Middle damaged",
			createdAt: 1782026756842,
			updatedAt: 1782026791522,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "run", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", raw: []byte(`{"type":2,"text":"","createdAt":"2026-06-21T07:27:30.000Z","toolFormerData":{"toolCallId":"c-\ud83d","name":"read_file","rawArgs":"{}","result":"OUT"}}`)},
			},
		},
		{
			id:        "33333333-3333-4333-8333-333333333333",
			name:      "Third clean",
			createdAt: 1782026756842,
			updatedAt: 1782026791522,
			bubbles: []cursorIDETestBubble{
				{id: "b1", bubbleType: cursorIDEBubbleTypeUser, text: "third ask", createdAt: "2026-06-21T07:27:29.606Z"},
				{id: "b2", bubbleType: cursorIDEBubbleTypeAssistant, text: "third reply", createdAt: "2026-06-21T07:27:30.000Z"},
			},
		},
	})

	var gotIDs []string
	outcome, err := cursorIDEParseContainerEach(t.Context(), sourceset.MultiSessionSource{
		Container: dbPath,
		Path:      dbPath,
	}, parser.ParseRequest{Machine: "devbox"}, func(res parser.ParseResult) error {
		gotIDs = append(gotIDs, res.Session.ID)
		return nil
	})
	require.NoError(t, err)
	assert.False(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	require.Len(t, outcome.SourceErrors, 1)
	assert.Equal(t, "cursor-ide:22222222-2222-4222-8222-222222222222", outcome.SourceErrors[0].SessionID)
	require.ErrorIs(t, outcome.SourceErrors[0].Err, jsonutil.ErrInvalidStrictString)
	assert.Equal(t, []string{
		"cursor-ide:11111111-1111-4111-8111-111111111111",
		"cursor-ide:33333333-3333-4333-8333-333333333333",
	}, gotIDs)
}
