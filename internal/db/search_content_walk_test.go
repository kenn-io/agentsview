package db

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/docbank/document/ocr"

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
	all := []string{"session/message/0//needle message", "session/thinking/1//needle thinking", "session/tool_input/2/Input/needle input", "session/tool_result/3/Output/needle output", "session/tool_result/4//needle event", "session/tool_result/5/Images/needle apple", "session/tool_result/5/Images/needle zebra"}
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
		{4, "", "needle event"},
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
