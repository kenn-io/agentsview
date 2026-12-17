package mcp

import (
	"encoding/base64"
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
)

func TestGetMessages_BodyCursorTextMode(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		dialogue   *string
		want, gap  string
		maxChars   int
	}{
		{name: "visible", mode: "visible", dialogue: new("αβγδεζηθικ"), want: "αβγδεζηθικ", maxChars: 4},
		{name: "visible fallback", mode: "visible", want: "[Thinking] stored text", gap: "visible_text_unavailable", maxChars: 4},
		{name: "visible byte budget", mode: "visible", dialogue: new(strings.Repeat("界", 9000)), want: strings.Repeat("界", 9000), maxChars: 10000},
		{name: "legacy v2 stored", mode: "stored", dialogue: new("visible text"), want: "[Thinking] stored text", maxChars: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			const sessionID = "body-mode"
			dbtest.SeedSessionWithMessages(t, d, sessionID, "proj", []db.Message{{
				SessionID: sessionID, Role: "assistant", Content: "[Thinking] stored text",
				ThinkingText: "stored", DialogueText: tc.dialogue, HasToolUse: true,
			}}, dbtest.WithMessageCounts(1, 0))
			_, page, err := ts.getMessages(t.Context(), nil, getMessagesIn{
				SessionID: sessionID, TextMode: tc.mode, Limit: 1, MaxCharsPerMessage: tc.maxChars,
			})
			require.NoError(t, err)
			require.Len(t, page.Messages, 1)
			require.NotEmpty(t, page.Messages[0].BodyCursor)
			assert.Nil(t, page.NextFrom)
			if tc.mode == "stored" {
				raw, err := base64.RawURLEncoding.DecodeString(page.Messages[0].BodyCursor)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), `"m"`)
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &fields))
				// Rebuild the pre-text_mode v2 payload using the live bindings.
				raw, err = json.Marshal(map[string]json.RawMessage{
					"v": fields["v"], "s": fields["s"], "i": fields["i"],
					"r": fields["r"], "o": fields["o"], "p": fields["p"], "n": fields["n"],
				})
				require.NoError(t, err)
				page.Messages[0].BodyCursor = base64.RawURLEncoding.EncodeToString(raw)
			}

			var got strings.Builder
			for i := 0; ; i++ {
				require.Less(t, i, 10, "body continuation did not end")
				require.Len(t, page.Messages, 1)
				item := page.Messages[0]
				assert.True(t, fitsResponse(t.Context(), page))
				assert.NotEmpty(t, item.Content)
				assert.Equal(t, utf8.RuneCountInString(tc.want), item.FullLength)
				assert.True(t, item.HasToolUse)
				assert.Equal(t, tc.gap, item.Gap)
				got.WriteString(item.Content)
				if item.BodyCursor == "" {
					assert.False(t, item.Truncated)
					assert.Equal(t, new(1), page.NextFrom)
					break
				}
				assert.True(t, item.Truncated)
				_, page, err = ts.getMessages(t.Context(), nil, getMessagesIn{
					SessionID: sessionID, BodyCursor: item.BodyCursor, MaxCharsPerMessage: tc.maxChars,
				})
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got.String())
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
