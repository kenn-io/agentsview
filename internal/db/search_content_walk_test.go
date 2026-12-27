package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.kenn.io/docbank/document/ocr"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Substring, word, and regex search read sessions in batches, newest first.
// With the first batch budget set to 16,384 and each session claiming 20,000
// messages, the walk reads a alone, then b and c, then d and e. Sessions a and
// b end at the same time, so the first batch boundary falls between rows whose
// recency ties. Session a holds exactly the first page's two matches, so the walk must read past it
// to find the row that shows another page follows. Paging two rows at a time
// stops some walks early and runs others to the end, and every page must
// continue the order of the one before.
func TestSearchContentWalksSessionBatchesInOrder(t *testing.T) {
	oldBatch, oldPage := substringWalkFirstBatch, contentSessionPage
	substringWalkFirstBatch, contentSessionPage = 16384, 1
	t.Cleanup(func() { substringWalkFirstBatch, contentSessionPage = oldBatch, oldPage })
	d := testDB(t)
	ctx := t.Context()
	seed := func(id, endedAt string, msgs []Message) {
		insertSession(t, d, id, "proj", func(s *Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.StartedAt = new(endedAt)
			s.EndedAt = new(endedAt)
		})
		for i := range msgs {
			msgs[i].SessionID = id
			msgs[i].Ordinal = i
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
		_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET message_count = 20000 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	seed("a", "2026-05-20T10:00:00Z", []Message{
		{Role: "user", Content: "check the deploy window"},
		{Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
			InputJSON: `{"cmd":"deploy window"}`, ResultContent: "done",
		}}},
	})
	seed("b", "2026-05-20T10:00:00Z", []Message{{Role: "user", Content: "deploy window again"}})
	seed("c", "2026-05-20T09:00:00Z", []Message{
		{Role: "assistant", Content: "nothing", ThinkingText: "the deploy window closes"},
		{Role: "user", Content: "window, then deploy"},
	})
	seed("d", "2026-05-20T08:00:00Z", []Message{
		{Role: "user", Content: "Deploy Window caps"},
		{Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu2",
			InputJSON: `{"cmd":"close"}`, ResultContent: "deploy window shut",
		}}},
	})
	seed("e", "2026-05-20T07:00:00Z", []Message{{Role: "user", Content: "deploy the window later"}})

	exact := []string{
		"a/message/0", "a/tool_input/1", "b/message/0",
		"c/thinking/0", "d/message/0", "d/tool_result/1",
	}
	for _, tc := range []struct {
		name    string
		pattern string
		mode    string
		want    []string
	}{
		{"quoted substring", `"deploy window"`, "substring", exact},
		{
			"words after exact matches", "deploy window", "substring",
			append(append([]string(nil), exact...), "c/message/1", "e/message/0"),
		},
		{"regex", `deploy\s+window`, "regex", []string{
			"a/message/0", "a/tool_input/1", "b/message/0",
			"c/thinking/0", "d/tool_result/1",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for cursor := 0; ; {
				page, err := d.SearchContent(ctx, ContentSearchFilter{
					Pattern: tc.pattern, Mode: tc.mode, Limit: 2, Cursor: cursor,
				})
				require.NoError(t, err)
				for _, m := range page.Matches {
					got = append(got, fmt.Sprintf("%s/%s/%d", m.SessionID, m.Location, m.Ordinal))
				}
				if page.NextCursor == 0 {
					break
				}
				require.Equal(t, cursor+2, page.NextCursor)
				cursor = page.NextCursor
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSearchContentSubstringPageParity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	insertSession(t, d, "session", "demo")
	images := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"},{"type":"input_image","image_url":"data:image/png;base64,BgcI"}]`
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "session", Ordinal: 0, Role: "user", Content: "needle message"},
		{SessionID: "session", Ordinal: 1, Role: "assistant", Content: "ok", ThinkingText: "needle thinking"},
		{SessionID: "session", Ordinal: 2, Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{ToolName: "Input", InputJSON: "needle input"}}},
		{SessionID: "session", Ordinal: 3, Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{ToolName: "Output", ResultContent: "needle output"}}},
		{SessionID: "session", Ordinal: 4, Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{ToolName: "Event", ToolUseID: "event", ResultEvents: []ToolResultEvent{{ToolUseID: "event", Source: "tool", Status: "completed", Content: "needle event"}}}}},
		{SessionID: "session", Ordinal: 5, Role: "assistant", Content: "ok", ToolCalls: []ToolCall{{ToolName: "Images", ResultContent: images}}},
	}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	for i, text := range []string{"needle zebra", "needle apple"} {
		require.NoError(t, d.SaveImageText(ctx, RetainedToolResultImages(images)[i].SHA256, identity, text, false))
	}
	all := []string{"session/message/0//needle message", "session/thinking/1//needle thinking", "session/tool_input/2/Input/needle input", "session/tool_result/3/Output/needle output", "session/tool_result/4/Event/needle event", "session/tool_result/5/Images/needle apple", "session/tool_result/5/Images/needle zebra"}
	for _, tc := range []struct {
		name, pattern string
		sources       []string
		want          []string
	}{
		{"all", "needle", nil, all},
		{"results", "needle", []string{"tool_result"}, all[3:]},
		{"two words", "needle output", nil, []string{all[3], all[0]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			cursor := 0
			for {
				page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: tc.pattern, Sources: tc.sources, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
				require.NoError(t, err)
				for _, m := range page.Matches {
					got = append(got, fmt.Sprintf("%s/%s/%d/%s/%s", m.SessionID, m.Location, m.Ordinal, m.ToolName, m.Snippet))
				}
				if page.NextCursor == 0 {
					break
				}
				require.Equal(t, cursor+2, page.NextCursor)
				cursor = page.NextCursor
			}
			assert.Equal(t, tc.want, got)
		})
	}
	pem := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("MIIBSECRETKEYMATERIAL0123456789ABCDEF\n", 5) + "-----END RSA PRIVATE KEY-----"
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "session", Ordinal: 6, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Large", ResultContent: "large needle " + pem + strings.Repeat("x", 128*1024)}}}}))
	page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "large needle", Sources: []string{"tool_result"}, Limit: 2, IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "Large", page.Matches[0].ToolName)
	assert.Equal(t, 6, page.Matches[0].Ordinal)
	assert.Contains(t, page.Matches[0].Snippet, "large needle")
	assert.NotContains(t, page.Matches[0].Snippet, "SECRETKEYMATERIAL")
	assert.Zero(t, page.NextCursor)

	var matches []ContentMatch
	for cursor := 0; ; {
		page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_result"}, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
		require.NoError(t, err)
		matches = append(matches, page.Matches...)
		if page.NextCursor == 0 {
			break
		}
		require.Equal(t, cursor+2, page.NextCursor)
		cursor = page.NextCursor
	}
	require.Len(t, matches, 5)
	for i, want := range []struct {
		ordinal       int
		tool, snippet string
	}{
		{3, "Output", "needle output"},
		{4, "Event", "needle event"},
		{5, "Images", "needle apple"},
		{5, "Images", "needle zebra"},
		{6, "Large", "large needle"},
	} {
		assert.Equal(t, "session", matches[i].SessionID)
		assert.Equal(t, "tool_result", matches[i].Location)
		assert.Equal(t, want.ordinal, matches[i].Ordinal)
		assert.Equal(t, want.tool, matches[i].ToolName)
		assert.Contains(t, matches[i].Snippet, want.snippet)
		assert.NotContains(t, matches[i].Snippet, "SECRETKEYMATERIAL")
	}
	assert.Contains(t, matches[4].Snippet, "[redacted private key block]")
}

func TestSubstringBatchRowsSkipsSentinelBody(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedSearchSession(t, d, "session", "demo", [][2]string{
		{"user", "needle first"},
		{"user", "needle second"},
		{"user", "needle third"},
		{"user", "needle fourth"},
		{"user", "needle fifth"},
	})
	ctx := t.Context()
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer func() { _ = snapshot.Close() }()
	f := ContentSearchFilter{Pattern: "needle", Sources: []string{"messages"}}
	union, args := substringUnion(f, "session_id IN (?)", []any{"session"}, substringCandidateFilters{})
	rows, total, err := substringBatchRows(ctx, snapshot.tx, f, union, args, 0, 0, 3)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, 5, total)
	assert.Equal(t, "needle first", rows[0].Snippet)
	assert.Equal(t, "needle second", rows[1].Snippet)
	assert.Empty(t, rows[2].Snippet)

	rows, total, err = substringBatchRows(ctx, snapshot.tx, f, union, args, 0, 1, 3)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, 5, total)
	assert.Equal(t, "needle second", rows[0].Snippet)
	assert.Equal(t, "needle third", rows[1].Snippet)
	assert.Empty(t, rows[2].Snippet)

	rows, total, err = substringBatchRows(ctx, snapshot.tx, f, union, args, 0, 6, 3)
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 5, total)
}

func TestContentSessionsLazyOrderAndSnapshot(t *testing.T) {
	oldPage := contentSessionPage
	t.Cleanup(func() { contentSessionPage = oldPage })
	for _, narrow := range []bool{false, true} {
		t.Run(fmt.Sprintf("narrow=%t", narrow), func(t *testing.T) {
			d := testDB(t)
			seedRecencyOrderSessions(t, d)
			if narrow {
				narrowSearchRecencyIndex(t, d)
				snapshot, err := d.BeginMessageSnapshot(t.Context())
				require.NoError(t, err)
				defer snapshot.Close()
				sessions, err := newContentSessions(t.Context(), snapshot.tx, ContentSearchFilter{IncludeOneShot: true})
				require.NoError(t, err)
				assert.True(t, sessions.done)
				return
			}
			for _, page := range []int{1, 2, 3} {
				contentSessionPage = page
				for _, f := range []ContentSearchFilter{
					{IncludeOneShot: true},
					{Project: "p", Agent: "claude", ExcludeSessionIDs: []string{"tie-a"}, IncludeOneShot: true},
					{Project: "missing", IncludeOneShot: true},
				} {
					want := listScopeIDs(t, d, f)
					snapshot, err := d.BeginMessageSnapshot(t.Context())
					require.NoError(t, err)
					sessions, err := newContentSessions(t.Context(), snapshot.tx, f)
					require.NoError(t, err)
					got := make([]string, 0)
					for i := 0; ; i++ {
						item, ok, err := sessions.at(t.Context(), i)
						require.NoError(t, err)
						if !ok {
							break
						}
						got = append(got, item.id)
					}
					assert.Equal(t, want, got)
					require.NoError(t, snapshot.Close())
				}
			}
		})
	}
	t.Run("snapshot", func(t *testing.T) {
		contentSessionPage = 1
		d := testDB(t)
		seedRecencyOrderSessions(t, d)
		snapshot, err := d.BeginMessageSnapshot(t.Context())
		require.NoError(t, err)
		defer snapshot.Close()
		sessions, err := newContentSessions(t.Context(), snapshot.tx, ContentSearchFilter{IncludeOneShot: true})
		require.NoError(t, err)
		_, ok, err := sessions.at(t.Context(), 0)
		require.NoError(t, err)
		require.True(t, ok)
		day := "2024-03-01T10:00:00Z"
		require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "new", Project: "p", Agent: "claude", StartedAt: &day, MessageCount: 2, UserMessageCount: 2}))
		for i := 0; ; i++ {
			_, ok, err := sessions.at(t.Context(), i)
			require.NoError(t, err)
			if !ok {
				break
			}
		}
		assert.Len(t, sessions.items, 6)
	})
}

func TestContentSessionsStopsEarly(t *testing.T) {
	oldPage, oldBatch := contentSessionPage, substringWalkFirstBatch
	contentSessionPage, substringWalkFirstBatch = 2, 1
	t.Cleanup(func() { contentSessionPage, substringWalkFirstBatch = oldPage, oldBatch })
	d := testDB(t)
	for i := range 10 {
		seedSearchSession(t, d, fmt.Sprintf("s%02d", i), "p", [][2]string{{"user", "needle first"}, {"user", "needle second"}})
	}
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `UPDATE sessions SET message_count = 2`)
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	f := ContentSearchFilter{Pattern: "needle", Sources: []string{"messages"}, IncludeOneShot: true}
	sessions, err := newContentSessions(ctx, snapshot.tx, f)
	require.NoError(t, err)
	rows, _, err := exactContentRows(ctx, snapshot.tx, f, substringCandidateFilters{sessions: sessions}, 1)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	assert.LessOrEqual(t, len(sessions.items), 2)
	total, exact, err := sessions.messagesAtLeast(ctx, 1)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, total, int64(1))
	assert.False(t, exact)
	assert.LessOrEqual(t, len(sessions.items), 2)
	total, exact, err = sessions.messagesAtLeast(ctx, 1000)
	require.NoError(t, err)
	assert.True(t, exact)
	assert.Equal(t, int64(20), total)
}

func TestSubstringSessionNarrowerBranches(t *testing.T) {
	materialized := substringFilter{sessions: "SELECT session_id FROM messages"}
	for _, tc := range []struct {
		name string
		f    ContentSearchFilter
		c    substringCandidateFilters
		want bool
	}{
		{"empty", ContentSearchFilter{Sources: []string{"messages"}}, substringCandidateFilters{message: substringFilter{empty: true}}, true},
		{"materialized", ContentSearchFilter{Sources: []string{"messages"}}, substringCandidateFilters{message: materialized}, true},
		{"scan", ContentSearchFilter{Sources: []string{"messages"}}, substringCandidateFilters{}, false},
		{"live match", ContentSearchFilter{Sources: []string{"messages"}}, substringCandidateFilters{message: substringFilter{sql: " AND +m.id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ?)", args: []any{"needle"}}}, false},
		{"missing tool index", ContentSearchFilter{Sources: []string{"messages", "tool_input"}}, substringCandidateFilters{message: materialized}, false},
		{"too many rows", ContentSearchFilter{Sources: []string{"messages"}}, substringCandidateFilters{message: substringFilter{sessions: "SELECT session_id FROM messages", rows: substringMaterializeLimit + 1}}, false},
		{"combined rows", ContentSearchFilter{Sources: []string{"messages", "thinking"}}, substringCandidateFilters{message: substringFilter{sessions: "SELECT session_id FROM messages", rows: substringMaterializeLimit}, thinking: substringFilter{sessions: "SELECT session_id FROM messages", rows: 1}}, false},
		{"standalone output needs message candidates", ContentSearchFilter{Sources: []string{"tool_result"}}, substringCandidateFilters{toolResult: materialized, toolEvent: materialized}, false},
		{"failed events only", ContentSearchFilter{Sources: []string{"tool_result"}, FailedOnly: true}, substringCandidateFilters{toolEvent: materialized}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.c.sessionNarrower(tc.f, [][]string{{"needle"}}, nil) != nil)
		})
	}
}

func TestSearchContentNarrowsOldSessions(t *testing.T) {
	oldBatch, oldNarrow := substringWalkFirstBatch, substringWalkNarrowBatches
	substringWalkFirstBatch, substringWalkNarrowBatches = 1, 2
	t.Cleanup(func() { substringWalkFirstBatch, substringWalkNarrowBatches = oldBatch, oldNarrow })
	d := testDB(t)
	ctx := t.Context()
	images := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
	for i := range 12 {
		id := fmt.Sprintf("s%03d", i)
		ended := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		insertSession(t, d, id, "demo", func(s *Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		msg := Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []ToolCall{{ToolName: "tool", ToolUseID: id, InputJSON: "ordinary", ResultContent: "ordinary"}}}
		switch i {
		case 6:
			msg.Content = "needle message"
		case 7:
			msg.ThinkingText = "needle thinking"
		case 8:
			msg.ToolCalls[0].InputJSON = "needle input"
		case 9:
			msg.ToolCalls[0].ResultContent = "needle result"
		case 10:
			msg.ToolCalls[0].ResultEvents = []ToolResultEvent{{ToolUseID: id, Source: "tool", Status: "completed", Content: "needle event"}}
		case 11:
			msg.ToolCalls[0].ResultContent = images
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []Message{msg}))
	}
	// Put the unrelated event at a different call index from the result under test.
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,call_index,tool_use_id,source,status,content,content_length,event_index)
		SELECT id,0,1,id || '-other','tool','completed','ordinary',8,0 FROM sessions`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, RetainedToolResultImages(images)[0].SHA256, identity, "needle image", false))
	_, err = d.getWriter().ExecContext(ctx, `
		INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
		VALUES ('unrelated','processor','provider','model','revision','ordinary image',1);
		INSERT INTO image_text_occurrences(session_id,image_index,image_hash)
		VALUES ('s004',0,'missing'), ('s005',0,'unrelated')`)
	require.NoError(t, err)

	f := ContentSearchFilter{Pattern: "needle", Sources: []string{"messages", "thinking", "tool_input", "tool_result"}, IncludeOneShot: true, IncludeAutomated: true}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	candidates, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{"needle"}}, substringMaterializeLimit, toolSubstringCandidateLimit, toolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.narrow)
	visitedIDs := []string{"s006", "s007", "s008", "s009", "s010"}
	kept, narrowed, err := candidates.narrow(ctx, snapshot.tx, visitedIDs)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 1)
	assert.Equal(t, "s011", kept[0].id)
	for _, tc := range []struct {
		literals []string
		want     bool
	}{
		{[]string{"NEEDLE", "image"}, true},
		{[]string{"needle", "missing"}, false},
		{[]string{strings.Repeat("x", 50001)}, false},
	} {
		narrow := candidates.sessionNarrower(f, [][]string{tc.literals}, d.readAhead)
		kept, narrowed, err := narrow(ctx, snapshot.tx, visitedIDs)
		require.NoError(t, err)
		require.True(t, narrowed)
		assert.Equal(t, tc.want, len(kept) == 1)
	}
	var visited int
	err = walkContentSessions(ctx, snapshot.tx, candidates, func(_ string, args []any) (bool, error) {
		var ids []string
		require.NoError(t, json.Unmarshal([]byte(args[0].(string)), &ids))
		visited += len(ids)
		return false, nil
	})
	require.NoError(t, err)
	assert.Equal(t, (1<<substringWalkNarrowBatches)-1+6, visited)
	wantErr := errors.New("narrow failed")
	errorCandidates := substringCandidateFilters{
		sessions: &contentSessions{items: []contentSession{{id: "a"}, {id: "b"}, {id: "c"}, {id: "d"}}, done: true},
		narrow:   func(context.Context, *sql.Tx, []string) ([]contentSession, bool, error) { return nil, false, wantErr },
	}
	err = walkContentSessions(ctx, nil, errorCandidates, func(string, []any) (bool, error) { return false, nil })
	require.ErrorIs(t, err, wantErr)
	require.NoError(t, snapshot.Close())

	type pageCase struct {
		mode   string
		cursor int
	}
	var cases []pageCase
	var indexed []ContentSearchPage
	for _, mode := range []string{"substring", "regex"} {
		for _, cursor := range []int{0, 2, 4} {
			cases = append(cases, pageCase{mode, cursor})
			page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "needle", Mode: mode, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
			require.NoError(t, err)
			require.Len(t, page.Matches, 2)
			indexed = append(indexed, page)
		}
	}
	require.NoError(t, d.DropFTS(ctx))
	for i, tc := range cases {
		page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "needle", Mode: tc.mode, Limit: 2, Cursor: tc.cursor, IncludeOneShot: true, IncludeAutomated: true})
		require.NoError(t, err)
		assert.Equal(t, indexed[i], page, "%+v", tc)
	}
}

func TestRegexSearchCapsNarrowingLiterals(t *testing.T) {
	oldBatch, oldNarrow := substringWalkFirstBatch, substringWalkNarrowBatches
	substringWalkFirstBatch, substringWalkNarrowBatches = 1, 1
	t.Cleanup(func() { substringWalkFirstBatch, substringWalkNarrowBatches = oldBatch, oldNarrow })
	d := testDB(t)
	ctx := t.Context()
	var pattern, body strings.Builder
	for i := range 240 {
		word := fmt.Sprintf("word%04d ", i)
		pattern.WriteString(`\b` + word)
		body.WriteString(word)
	}
	images := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
	for i := range 3 {
		id := fmt.Sprintf("s%d", i)
		ended := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		insertSession(t, d, id, "proj", func(s *Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		content := "ordinary"
		if i == 2 {
			content = images
		}
		msg := Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []ToolCall{{ToolName: "tool", ToolUseID: id, ResultContent: content}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []Message{msg}))
	}
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, RetainedToolResultImages(images)[0].SHA256, identity, body.String(), false))
	var schemaCount int
	require.NoError(t, d.getReader().QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&schemaCount))
	forceReaderLimit(t, d, sqlite3.SQLITE_LIMIT_EXPR_DEPTH, 200)
	page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: pattern.String(), Mode: "regex", Limit: 10, Sources: []string{"tool_result"}, IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "s2", page.Matches[0].SessionID)
}

func TestNarrowSessionScopeAndOrder(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct{ id, project, ended string }{
		{"a", "wanted", "2026-01-02T00:00:00Z"},
		{"b", "wanted", "2026-01-02T00:00:00Z"},
		{"c", "wanted", ""},
		{"d", "other", "2026-01-03T00:00:00Z"},
	} {
		insertSession(t, d, tc.id, tc.project, func(s *Session) {
			if tc.ended != "" {
				s.StartedAt = &tc.ended
				s.EndedAt = &tc.ended
			}
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, tc.id, []Message{{SessionID: tc.id, Role: "user", Content: "needle"}}))
	}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	f := ContentSearchFilter{Project: "wanted", Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true}
	sessions, err := newContentSessions(ctx, snapshot.tx, f)
	require.NoError(t, err)
	c := substringCandidateFilters{sessions: sessions, message: substringFilter{sessions: "SELECT session_id FROM messages"}}
	narrow := c.sessionNarrower(f, [][]string{nil}, nil)
	got, narrowed, err := narrow(ctx, snapshot.tx, []string{"a"})
	require.True(t, narrowed)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "b", got[0].id)
	assert.Equal(t, "c", got[1].id)
	got, narrowed, err = narrow(ctx, snapshot.tx, []string{"a", "b", "c", "d"})
	require.True(t, narrowed)
	require.NoError(t, err)
	assert.Empty(t, got)
	f.SessionID = "b"
	c.sessions, err = newContentSessions(ctx, snapshot.tx, f)
	require.NoError(t, err)
	assert.True(t, c.sessions.done)
	got, narrowed, err = c.sessionNarrower(f, [][]string{nil}, nil)(ctx, snapshot.tx, nil)
	require.True(t, narrowed)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "b", got[0].id)
}

func TestImageNarrowingScopeAndLimit(t *testing.T) {
	oldBatch, oldNarrow, oldLimit := substringWalkFirstBatch, substringWalkNarrowBatches, substringMaterializeLimit
	substringWalkFirstBatch, substringWalkNarrowBatches, substringMaterializeLimit = 1, 1, 3
	t.Cleanup(func() {
		substringWalkFirstBatch, substringWalkNarrowBatches, substringMaterializeLimit = oldBatch, oldNarrow, oldLimit
	})
	d := testDB(t)
	ctx := t.Context()
	images := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
	for i := range 7 {
		id := fmt.Sprintf("s%d", i)
		project := "wanted"
		if i >= 4 {
			project = "other"
		}
		ended := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		insertSession(t, d, id, project, func(s *Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		msg := Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []ToolCall{{ToolName: "tool", ToolUseID: id, ResultContent: images}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []Message{msg}))
	}
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, RetainedToolResultImages(images)[0].SHA256, identity, "needle image", false))

	f := ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_result"}, IncludeOneShot: true, IncludeAutomated: true, Limit: 20}
	page, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	require.Len(t, page.Matches, 7)
	for i, match := range page.Matches {
		assert.Equal(t, fmt.Sprintf("s%d", i), match.SessionID)
	}

	f.Project = "wanted"
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	candidates, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{"needle"}}, substringMaterializeLimit, toolSubstringCandidateLimit, toolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.narrow)
	// Four in-scope images exceed the limit, regardless of unrelated images.
	_, narrowed, err := candidates.narrow(ctx, snapshot.tx, nil)
	require.NoError(t, err)
	assert.False(t, narrowed)
	substringMaterializeLimit = 4
	kept, narrowed, err := candidates.narrow(ctx, snapshot.tx, nil)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 4)
	for i, session := range kept {
		assert.Equal(t, fmt.Sprintf("s%d", i), session.id)
	}
	candidates, err = d.substringCandidates(ctx, snapshot.tx, f, [][]string{{"needle"}, {"zebra"}}, substringMaterializeLimit, toolSubstringCandidateLimit, toolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.narrow)
	kept, narrowed, err = candidates.narrow(ctx, snapshot.tx, nil)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 4)
	for i, session := range kept {
		assert.Equal(t, fmt.Sprintf("s%d", i), session.id)
	}
}
