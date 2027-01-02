package searchdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/docbank/document/ocr"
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
	oldBatch, oldPage := substringWalkFirstBatch, db.ContentSessionPage
	substringWalkFirstBatch, db.ContentSessionPage = 16384, 1
	t.Cleanup(func() { substringWalkFirstBatch, db.ContentSessionPage = oldBatch, oldPage })
	d := testDB(t)
	ctx := t.Context()
	seed := func(id, endedAt string, msgs []db.Message) {
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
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
		_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = 20000 WHERE id = ?`, id)
		require.NoError(t, err)
	}
	seed("a", "2026-05-20T10:00:00Z", []db.Message{
		{Role: "user", Content: "check the deploy window"},
		{Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
			InputJSON: `{"cmd":"deploy window"}`, ResultContent: "done",
		}}},
	})
	seed("b", "2026-05-20T10:00:00Z", []db.Message{{Role: "user", Content: "deploy window again"}})
	seed("c", "2026-05-20T09:00:00Z", []db.Message{
		{Role: "assistant", Content: "nothing", ThinkingText: "the deploy window closes"},
		{Role: "user", Content: "window, then deploy"},
	})
	seed("d", "2026-05-20T08:00:00Z", []db.Message{
		{Role: "user", Content: "Deploy Window caps"},
		{Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu2",
			InputJSON: `{"cmd":"close"}`, ResultContent: "deploy window shut",
		}}},
	})
	seed("e", "2026-05-20T07:00:00Z", []db.Message{{Role: "user", Content: "deploy the window later"}})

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
				page, err := d.SearchContent(ctx, db.ContentSearchFilter{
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
	coretest.InsertSession(t, d.DB, "session", "demo")
	images := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"},{"type":"input_image","image_url":"data:image/png;base64,BgcI"}]`
	require.NoError(t, d.InsertMessages(ctx, []db.Message{
		{SessionID: "session", Ordinal: 0, Role: "user", Content: "needle message"},
		{SessionID: "session", Ordinal: 1, Role: "assistant", Content: "ok", ThinkingText: "needle thinking"},
		{SessionID: "session", Ordinal: 2, Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{ToolName: "Input", InputJSON: "needle input"}}},
		{SessionID: "session", Ordinal: 3, Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{ToolName: "Output", ResultContent: "needle output"}}},
		{SessionID: "session", Ordinal: 4, Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{ToolName: "Event", ToolUseID: "event", ResultEvents: []db.ToolResultEvent{{ToolUseID: "event", Source: "tool", Status: "completed", Content: "needle event"}}}}},
		{SessionID: "session", Ordinal: 5, Role: "assistant", Content: "ok", ToolCalls: []db.ToolCall{{ToolName: "Images", ResultContent: images}}},
	}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	for i, text := range []string{"needle zebra", "needle apple"} {
		require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(images)[i].SHA256, identity, text, false))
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
				page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: tc.pattern, Sources: tc.sources, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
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
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "session", Ordinal: 6, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Large", ResultContent: "large needle " + pem + strings.Repeat("x", 128*1024)}}}}))
	page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "large needle", Sources: []string{"tool_result"}, Limit: 2, IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "Large", page.Matches[0].ToolName)
	assert.Equal(t, 6, page.Matches[0].Ordinal)
	assert.Contains(t, page.Matches[0].Snippet, "large needle")
	assert.NotContains(t, page.Matches[0].Snippet, "SECRETKEYMATERIAL")
	assert.Zero(t, page.NextCursor)

	var matches []db.ContentMatch
	for cursor := 0; ; {
		page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_result"}, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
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
	coretest.SeedSearchSession(t, d.DB, "session", "demo", [][2]string{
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
	f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{"messages"}}
	union, args := substringUnion(f, "session_id IN (?)", []any{"session"}, db.SubstringCandidateFilters{})
	rows, total, err := substringBatchRows(ctx, snapshot.Tx, f, union, args, 0, 0, 3)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, 5, total)
	assert.Equal(t, "needle first", rows[0].Snippet)
	assert.Equal(t, "needle second", rows[1].Snippet)
	assert.Empty(t, rows[2].Snippet)

	rows, total, err = substringBatchRows(ctx, snapshot.Tx, f, union, args, 0, 1, 3)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, 5, total)
	assert.Equal(t, "needle second", rows[0].Snippet)
	assert.Equal(t, "needle third", rows[1].Snippet)
	assert.Empty(t, rows[2].Snippet)

	rows, total, err = substringBatchRows(ctx, snapshot.Tx, f, union, args, 0, 6, 3)
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, 5, total)
}

func TestContentSessionsStopsEarly(t *testing.T) {
	oldPage, oldBatch := db.ContentSessionPage, substringWalkFirstBatch
	db.ContentSessionPage, substringWalkFirstBatch = 2, 1
	t.Cleanup(func() { db.ContentSessionPage, substringWalkFirstBatch = oldPage, oldBatch })
	d := testDB(t)
	for i := range 10 {
		coretest.SeedSearchSession(t, d.DB, fmt.Sprintf("s%02d", i), "p", [][2]string{{"user", "needle first"}, {"user", "needle second"}})
	}
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET message_count = 2`)
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{"messages"}, IncludeOneShot: true}
	sessions, err := db.NewContentSessions(ctx, snapshot.Tx, f)
	require.NoError(t, err)
	rows, _, err := exactContentRows(ctx, snapshot.Tx, f, db.SubstringCandidateFilters{Sessions: sessions}, 1)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	assert.LessOrEqual(t, len(sessions.Items), 2)
	total, exact, err := sessions.MessagesAtLeast(ctx, 1)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, total, int64(1))
	assert.False(t, exact)
	assert.LessOrEqual(t, len(sessions.Items), 2)
	total, exact, err = sessions.MessagesAtLeast(ctx, 1000)
	require.NoError(t, err)
	assert.True(t, exact)
	assert.Equal(t, int64(20), total)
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
		coretest.InsertSession(t, d.DB, id, "demo", func(s *db.Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		msg := db.Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []db.ToolCall{{ToolName: "tool", ToolUseID: id, InputJSON: "ordinary", ResultContent: "ordinary"}}}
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
			msg.ToolCalls[0].ResultEvents = []db.ToolResultEvent{{ToolUseID: id, Source: "tool", Status: "completed", Content: "needle event"}}
		case 11:
			msg.ToolCalls[0].ResultContent = images
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{msg}))
	}
	// Put the unrelated event at a different call index from the result under test.
	_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,call_index,tool_use_id,source,status,content,content_length,event_index)
		SELECT id,0,1,id || '-other','tool','completed','ordinary',8,0 FROM sessions`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(images)[0].SHA256, identity, "needle image", false))
	_, err = d.Writer().ExecContext(ctx, `
		INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
		VALUES ('unrelated','processor','provider','model','revision','ordinary image',1);
		INSERT INTO image_text_occurrences(session_id,image_index,image_hash)
		VALUES ('s004',0,'missing'), ('s005',0,'unrelated')`)
	require.NoError(t, err)

	f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{"messages", "thinking", "tool_input", "tool_result"}, IncludeOneShot: true, IncludeAutomated: true}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	candidates, err := d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{"needle"}}, db.SubstringMaterializeLimit, db.ToolSubstringCandidateLimit, db.ToolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.Narrow)
	visitedIDs := []string{"s006", "s007", "s008", "s009", "s010"}
	kept, narrowed, err := candidates.Narrow(ctx, snapshot.Tx, visitedIDs)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 1)
	assert.Equal(t, "s011", kept[0].ID)
	for _, tc := range []struct {
		literals []string
		want     bool
	}{
		{[]string{"NEEDLE", "image"}, true},
		{[]string{"needle", "missing"}, false},
		{[]string{strings.Repeat("x", 50001)}, false},
	} {
		narrow := candidates.SessionNarrower(f, [][]string{tc.literals}, d.ReadAhead)
		kept, narrowed, err := narrow(ctx, snapshot.Tx, visitedIDs)
		require.NoError(t, err)
		require.True(t, narrowed)
		assert.Equal(t, tc.want, len(kept) == 1)
	}
	var visited int
	err = walkContentSessions(ctx, snapshot.Tx, &candidates, func(_ string, args []any) (bool, error) {
		var ids []string
		require.NoError(t, json.Unmarshal([]byte(args[0].(string)), &ids))
		visited += len(ids)
		return false, nil
	})
	require.NoError(t, err)
	assert.Equal(t, (1<<substringWalkNarrowBatches)-1+6, visited)
	wantErr := errors.New("narrow failed")
	errorCandidates := db.SubstringCandidateFilters{
		Sessions: &db.ContentSessions{Items: []db.ContentSession{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}, Done: true},
		Narrow: func(context.Context, *sql.Tx, []string) ([]db.ContentSession, bool, error) {
			return nil, false, wantErr
		},
	}
	err = walkContentSessions(ctx, nil, &errorCandidates, func(string, []any) (bool, error) { return false, nil })
	require.ErrorIs(t, err, wantErr)
	require.NoError(t, snapshot.Close())

	type pageCase struct {
		mode   string
		cursor int
	}
	var cases []pageCase
	var indexed []db.ContentSearchPage
	for _, mode := range []string{"substring", "regex"} {
		for _, cursor := range []int{0, 2, 4} {
			cases = append(cases, pageCase{mode, cursor})
			page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "needle", Mode: mode, Limit: 2, Cursor: cursor, IncludeOneShot: true, IncludeAutomated: true})
			require.NoError(t, err)
			require.Len(t, page.Matches, 2)
			indexed = append(indexed, page)
		}
	}
	require.NoError(t, d.DropFTS(ctx))
	for i, tc := range cases {
		page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "needle", Mode: tc.mode, Limit: 2, Cursor: tc.cursor, IncludeOneShot: true, IncludeAutomated: true})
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
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		content := "ordinary"
		if i == 2 {
			content = images
		}
		msg := db.Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []db.ToolCall{{ToolName: "tool", ToolUseID: id, ResultContent: content}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{msg}))
	}
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(images)[0].SHA256, identity, body.String(), false))
	var schemaCount int
	require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&schemaCount))
	coretest.ForceReaderLimit(t, d.DB, sqlite3.SQLITE_LIMIT_EXPR_DEPTH, 200)
	page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: pattern.String(), Mode: "regex", Limit: 10, Sources: []string{"tool_result"}, IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "s2", page.Matches[0].SessionID)
}

func TestImageNarrowingScopeAndLimit(t *testing.T) {
	oldBatch, oldNarrow, oldLimit := substringWalkFirstBatch, substringWalkNarrowBatches, db.SubstringMaterializeLimit
	substringWalkFirstBatch, substringWalkNarrowBatches, db.SubstringMaterializeLimit = 1, 1, 3
	t.Cleanup(func() {
		substringWalkFirstBatch, substringWalkNarrowBatches, db.SubstringMaterializeLimit = oldBatch, oldNarrow, oldLimit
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
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) { s.StartedAt = &ended; s.EndedAt = &ended })
		msg := db.Message{SessionID: id, Role: "assistant", Content: "ordinary", ToolCalls: []db.ToolCall{{ToolName: "tool", ToolUseID: id, ResultContent: images}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{msg}))
	}
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(images)[0].SHA256, identity, "needle image", false))

	f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_result"}, IncludeOneShot: true, IncludeAutomated: true, Limit: 20}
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
	candidates, err := d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{"needle"}}, db.SubstringMaterializeLimit, db.ToolSubstringCandidateLimit, db.ToolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.Narrow)
	// Four in-scope images exceed the limit, regardless of unrelated images.
	_, narrowed, err := candidates.Narrow(ctx, snapshot.Tx, nil)
	require.NoError(t, err)
	assert.False(t, narrowed)
	db.SubstringMaterializeLimit = 4
	kept, narrowed, err := candidates.Narrow(ctx, snapshot.Tx, nil)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 4)
	for i, session := range kept {
		assert.Equal(t, fmt.Sprintf("s%d", i), session.ID)
	}
	candidates, err = d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{"needle"}, {"zebra"}}, db.SubstringMaterializeLimit, db.ToolSubstringCandidateLimit, db.ToolSubstringInitialLimit)
	require.NoError(t, err)
	require.NotNil(t, candidates.Narrow)
	kept, narrowed, err = candidates.Narrow(ctx, snapshot.Tx, nil)
	require.NoError(t, err)
	require.True(t, narrowed)
	require.Len(t, kept, 4)
	for i, session := range kept {
		assert.Equal(t, fmt.Sprintf("s%d", i), session.ID)
	}
}
