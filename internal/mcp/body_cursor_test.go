package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// Follow the cursor as a client would, measuring the SDK's actual text
// response and supplying neither the original navigation nor text mode again.
func checkMessageBody(t testing.TB, client *mcp.ClientSession, in getMessagesIn, want, gap string, next *int) {
	t.Helper()
	var revision string
	fullLength := utf8.RuneCountInString(want)
	remaining := want
	for {
		res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolGetMessages, Arguments: in})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res.Content)
		require.Len(t, res.Content, 1)
		wire, ok := res.Content[0].(*mcp.TextContent)
		require.True(t, ok)
		assert.LessOrEqual(t, len(wire.Text), 12_000)
		var page getMessagesOut
		require.NoError(t, json.Unmarshal([]byte(wire.Text), &page))
		require.Len(t, page.Messages, 1)
		if in.BodyCursor == "" {
			revision = page.TranscriptRevision
			require.NotEmpty(t, revision)
		}
		assert.Equal(t, revision, page.TranscriptRevision)
		item := page.Messages[0]
		assert.Equal(t, 1, item.Ordinal)
		assert.True(t, item.HasToolUse)
		assert.Equal(t, gap, item.Gap)
		require.NotEmpty(t, item.Content)
		assert.LessOrEqual(t, utf8.RuneCountInString(item.Content), in.MaxCharsPerMessage)
		var matched bool
		remaining, matched = strings.CutPrefix(remaining, item.Content)
		require.True(t, matched, "chunk must consume the next part of the selected body")
		if item.Truncated || in.BodyCursor != "" {
			assert.Equal(t, fullLength, item.FullLength)
		}
		if remaining == "" {
			assert.False(t, item.Truncated)
			assert.Empty(t, item.BodyCursor)
			assert.Equal(t, next, page.NextFrom)
			return
		}
		require.True(t, item.Truncated)
		require.NotEmpty(t, item.BodyCursor)
		assert.Nil(t, page.NextFrom)
		in = getMessagesIn{SessionID: in.SessionID, BodyCursor: item.BodyCursor,
			MaxCharsPerMessage: in.MaxCharsPerMessage, ExpectedRevision: revision}
	}
}

func TestGetMessages_BodyCursorTextMode(t *testing.T) {
	ts, d := newTestToolset(t)
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: ts.svc}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	const stored = "[Thinking] stored text"
	oversized := strings.Repeat("界", maxMaxCharsPerMessage+5)
	visible := strings.Repeat("界", 9000)
	for _, tc := range []struct {
		name, content string
		dialogue      *string
		in            getMessagesIn
		want, gap     string
		next          *int
	}{
		{
			name: "visible", content: stored, dialogue: new("αβγδεζηθικ"),
			in:   getMessagesIn{From: new(1), Limit: 1, TextMode: "visible", MaxCharsPerMessage: 4},
			want: "αβγδεζηθικ", next: new(2),
		},
		{
			name: "visible fallback", content: stored,
			in:   getMessagesIn{From: new(1), Limit: 1, TextMode: "visible", MaxCharsPerMessage: 4},
			want: stored, gap: "visible_text_unavailable", next: new(2),
		},
		{
			name: "visible byte budget", content: stored, dialogue: &visible,
			in:   getMessagesIn{From: new(1), Limit: 1, TextMode: "visible", MaxCharsPerMessage: 10000},
			want: visible, next: new(2),
		},
		{
			name: "linear byte budget", content: oversized,
			in:   getMessagesIn{From: new(1), MaxCharsPerMessage: maxMaxCharsPerMessage},
			want: oversized,
		},
		{
			name: "around byte budget", content: oversized,
			in:   getMessagesIn{Around: new(1), Before: new(0), MaxCharsPerMessage: maxMaxCharsPerMessage},
			want: oversized, next: new(2),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			in.SessionID = tc.name
			dbtest.SeedSessionWithMessages(t, d, in.SessionID, "proj", []db.Message{
				dbtest.UserMsg(in.SessionID, 0, "before"),
				{SessionID: in.SessionID, Ordinal: 1, Role: "assistant", Content: tc.content,
					ThinkingText: "stored", DialogueText: tc.dialogue, HasToolUse: true},
			}, dbtest.WithMessageCounts(2, 1))
			checkMessageBody(t, ct, in, tc.want, tc.gap, tc.next)
		})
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
	systemCursor := encodeMessageBodyCursor(cursor)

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
				_ = json.NewEncoder(w).Encode(map[string]any{"messages": messages, "count": len(messages)})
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
