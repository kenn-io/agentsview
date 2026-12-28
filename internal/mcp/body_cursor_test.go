package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/testutil"
)

// Each nonempty chunk must consume a prefix of the remaining text.
func checkMessageBody(tb testing.TB, ts *toolset, in getMessagesIn, want, gap string, next *int) {
	tb.Helper()
	fullLength := utf8.RuneCountInString(want)
	for {
		_, page, err := ts.getMessages(tb.Context(), nil, in)
		require.NoError(tb, err)
		// Measure with the MCP SDK's encoder independently of fitsResponse.
		wire, err := json.Marshal(page)
		require.NoError(tb, err)
		assert.LessOrEqual(tb, len(wire), 12_000)
		require.Len(tb, page.Messages, 1)
		if in.BodyCursor == "" {
			require.NotEmpty(tb, page.TranscriptRevision)
			in = getMessagesIn{
				SessionID: in.SessionID, MaxCharsPerMessage: in.MaxCharsPerMessage,
				ExpectedRevision: page.TranscriptRevision,
			}
		} else {
			assert.Equal(tb, in.ExpectedRevision, page.TranscriptRevision)
		}
		item := page.Messages[0]
		assert.Equal(tb, 1, item.Ordinal)
		assert.True(tb, item.HasToolUse)
		assert.Equal(tb, gap, item.Gap)
		require.NotEmpty(tb, item.Content)
		require.True(tb, utf8.ValidString(item.Content), "body chunk splits a rune")
		assert.LessOrEqual(tb, utf8.RuneCountInString(item.Content), in.MaxCharsPerMessage)
		require.True(tb, strings.HasPrefix(want, item.Content), "unexpected body chunk")
		want = want[len(item.Content):]
		if item.Truncated || in.BodyCursor != "" {
			assert.Equal(tb, fullLength, item.FullLength)
		}
		if want == "" {
			assert.False(tb, item.Truncated)
			assert.Empty(tb, item.BodyCursor)
			assert.Equal(tb, next, page.NextFrom)
			return
		}
		require.True(tb, item.Truncated)
		require.NotEmpty(tb, item.BodyCursor)
		assert.Nil(tb, page.NextFrom)
		in.BodyCursor = item.BodyCursor
	}
}

func TestGetMessages_BodyCursorOverMaxCharsAndBytes(t *testing.T) {
	ts, d := newTestToolset(t)
	const id = "body-mode"
	stored := strings.Repeat("界", maxMaxCharsPerMessage+5)
	dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
		dbtest.UserMsg(id, 0, "before"),
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: stored, HasToolUse: true},
	}, dbtest.WithMessageCounts(2, 1))
	checkMessageBody(t, ts, getMessagesIn{
		SessionID: id, From: new(1), MaxCharsPerMessage: maxMaxCharsPerMessage,
	}, stored, "", nil)
	checkMessageBody(t, ts, getMessagesIn{
		SessionID: id, Around: new(1), Before: new(0), MaxCharsPerMessage: maxMaxCharsPerMessage,
	}, stored, "", new(2))
}

func TestGetMessages_BodyCursorVisibleFallback(t *testing.T) {
	ts, d := newTestToolset(t)
	const id, stored = "fallback", "[Thinking] stored text"
	dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
		dbtest.UserMsg(id, 0, "before"),
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: stored, ThinkingText: "stored", HasToolUse: true},
	}, dbtest.WithMessageCounts(2, 1))
	checkMessageBody(t, ts, getMessagesIn{
		SessionID: id, From: new(1), Limit: 1, TextMode: "visible", MaxCharsPerMessage: 4,
	}, stored, "visible_text_unavailable", new(2))
}

// A limit smaller than the first character still pages forward, and no later
// page ends inside a character.
func TestGetMessages_BodyCursorWholeCharacters(t *testing.T) {
	ts, d := newTestToolset(t)
	for _, tc := range []struct {
		id    string
		limit int
		pages []string
	}{
		{"over-long", 1, []string{"\U0001F469", "\u200d", "\U0001F4BB", "a"}},
		{"accent", 4, []string{"abcd", "xyz", "e\u0301ta", "il"}},
	} {
		content := strings.Join(tc.pages, "")
		dbtest.SeedSessionWithMessages(t, d, tc.id, "proj", []db.Message{
			dbtest.UserMsg(tc.id, 0, content),
		}, dbtest.WithMessageCounts(1, 1))
		in := getMessagesIn{SessionID: tc.id, MaxCharsPerMessage: tc.limit}
		var pages []string
		for len(pages) < len(tc.pages) {
			_, out, err := ts.getMessages(t.Context(), nil, in)
			require.NoError(t, err, tc.id)
			require.Len(t, out.Messages, 1)
			pages = append(pages, out.Messages[0].Content)
			in.BodyCursor = out.Messages[0].BodyCursor
		}
		assert.Equal(t, tc.pages, pages, tc.id)
		assert.Empty(t, in.BodyCursor, tc.id)
	}
}

// A cursor repointed at a system row must not surface that
// row's content: the continuation applies the same visibility contract as
// the listing path before slicing.
func TestGetMessages_BodyCursorRejectsSystemRow(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "sysrow", "proj", []db.Message{
		{
			SessionID: "sysrow", Ordinal: 0, Role: "system",
			Content: "secret system prompt", IsSystem: true,
			ContentLength: len("secret system prompt"),
		},
		dbtest.UserMsg("sysrow", 1, "abcdefghij"),
	}, dbtest.WithMessageCounts(2, 1))

	_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "sysrow", Limit: 2, MaxCharsPerMessage: 4,
	})
	require.NoError(t, err)
	require.Len(t, first.Messages, 1, "the system row must be filtered from the listing")
	require.NotEmpty(t, first.Messages[0].BodyCursor)

	// Re-sign a cursor that points at the hidden system row's ordinal.
	cursor, err := decodeMessageBodyCursor(first.Messages[0].BodyCursor)
	require.NoError(t, err)
	cursor.Ordinal = 0
	systemCursor, err := encodeMessageBodyCursor(cursor)
	require.NoError(t, err)

	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "sysrow", BodyCursor: systemCursor, MaxCharsPerMessage: 4,
	})
	require.ErrorIs(t, err, service.ErrSourceChanged)
	require.ErrorContains(t, err, "cited message is not available")
	assert.Empty(t, out.Messages)
}

// A backend that cannot bind reads to a transcript revision or evidence
// source (for example an older daemon whose responses carry neither
// binding) must not hand out body cursors: decodeMessageBodyCursor rejects
// cursors without both bindings, so the advertised continuation could never
// run. Pagination stays available instead.
func TestGetMessages_TruncatedWithoutRevisionBindingsKeepsPagination(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  string
		maxChars int
		limit    int
	}{
		{name: "character limit", content: "abcdefghij", maxChars: 4, limit: 1},
		{name: "response budget", content: strings.Repeat("<", 20000), maxChars: 20000, limit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !strings.HasSuffix(r.URL.Path, "/messages") {
					_, _ = w.Write([]byte(`{"id":"legacy","message_count":2}`))
					return
				}
				messages := []db.Message{dbtest.UserMsg("legacy", 0, tc.content), dbtest.UserMsg("legacy", 1, "next")}
				if r.URL.Query().Get("limit") == "1" {
					messages = messages[:1]
				}
				testutil.RespondJSON(t, w, map[string]any{"messages": messages, "count": len(messages)})
			}))
			t.Cleanup(srv.Close)

			ts := &toolset{svc: servicehttp.NewHTTPBackend(srv.URL, "", false, ""), now: func() time.Time { return fixedNow }}
			_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "legacy", Limit: tc.limit, MaxCharsPerMessage: tc.maxChars})
			require.NoError(t, err)
			require.Len(t, first.Messages, 1)
			assert.True(t, first.Messages[0].Truncated)
			assert.NotEmpty(t, first.Messages[0].Content)
			assert.True(t, strings.HasPrefix(tc.content, first.Messages[0].Content))
			assert.Empty(t, first.Messages[0].BodyCursor)
			require.NotNil(t, first.NextFrom)
			assert.Equal(t, 1, *first.NextFrom)
		})
	}
}

// A cursor continues under the issuing role without carrying the full list of
// requested roles, even when the continuation request has no Roles.
func TestGetMessages_BodyCursorContinuesUnderIssuingRoles(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "toolroles", "proj", []db.Message{
		dbtest.UserMsg("toolroles", 0, "abcdefghij"),
		{
			SessionID: "toolroles", Ordinal: 1, Role: "tool",
			Content:       "remainder text",
			ContentLength: len("remainder text"),
		},
	}, dbtest.WithMessageCounts(2, 2))

	_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "toolroles", Roles: strings.Split(strings.Repeat("tool,", 1999)+"tool", ","),
		Limit: 2, MaxCharsPerMessage: 4,
	})
	require.NoError(t, err)
	require.Len(t, first.Messages, 1)
	require.Equal(t, "tool", first.Messages[0].Role)
	require.Equal(t, "remainder text"[:4], first.Messages[0].Content)
	require.NotEmpty(t, first.Messages[0].BodyCursor)
	cursor, err := decodeMessageBodyCursor(first.Messages[0].BodyCursor)
	require.NoError(t, err)
	assert.Equal(t, []string{"tool"}, cursor.Roles)

	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "toolroles", BodyCursor: first.Messages[0].BodyCursor,
		MaxCharsPerMessage: 4,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	assert.Equal(t, "remainder text"[4:8], out.Messages[0].Content)

	// Drain the rest through the follow-up cursors.
	parts := []string{out.Messages[0].Content}
	for out.Messages[0].Truncated {
		_, out, err = ts.getMessages(t.Context(), nil, getMessagesIn{
			SessionID: "toolroles", BodyCursor: out.Messages[0].BodyCursor,
			MaxCharsPerMessage: 4,
		})
		require.NoError(t, err)
		require.Len(t, out.Messages, 1)
		parts = append(parts, out.Messages[0].Content)
	}
	assert.Equal(t, "remainder text"[4:], strings.Join(parts, ""))
}
