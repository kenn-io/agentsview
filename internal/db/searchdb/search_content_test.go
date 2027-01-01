package searchdb

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/searchtext"
)

type probeVectorSearcher struct {
	fakeVectorSearcher
	started chan struct{}
}

func (s *probeVectorSearcher) PrepareSemanticSearch(ctx context.Context, pattern string) (db.VectorSearchPage, int, error) {
	close(s.started)
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return s.fakeVectorSearcher.PrepareSemanticSearch(ctx, pattern)
}

func TestContentScanStopsAtDeadline(t *testing.T) {
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	coretest.SeedSearchSession(t, d.DB, "s1", "project", [][2]string{{"user", "ask opus and fable"}})
	d.SetVectorSearcher(&fakeVectorSearcher{})
	previous := contentScanTimeout
	// A past deadline makes context.WithDeadline cancel synchronously without
	// waiting for an OS timer tick (about 15.6ms on Windows).
	contentScanTimeout = -time.Second
	t.Cleanup(func() { contentScanTimeout = previous })
	for _, tc := range []struct {
		name, mode, pattern, sessionID string
		keywordOnly                    bool
	}{
		{"substring", "substring", "ask opus and fable", "", false},
		{"regex", "regex", "ask.*fable", "", false},
		{"terms", "terms", "ask opus and fable", "", false},
		{"session substring", "substring", "ask opus and fable", "s1", false},
		{"session regex", "regex", "ask.*fable", "s1", false},
		{"session terms", "terms", "ask opus and fable", "s1", false},
		{"hybrid keyword", "hybrid", "ask opus and fable", "", true},
		{"hybrid", "hybrid", "ask opus and fable", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Mode:        tc.mode,
				Pattern:     tc.pattern,
				SessionID:   tc.sessionID,
				KeywordOnly: tc.keywordOnly,
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

func TestFTSSearchIgnoresContentScanDeadline(t *testing.T) {
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	coretest.SeedSearchSession(t, d.DB, "s1", "project", [][2]string{{"user", "needle"}})
	previous := contentScanTimeout
	contentScanTimeout = -time.Second
	t.Cleanup(func() { contentScanTimeout = previous })
	page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Mode: "fts", Pattern: "needle", SessionID: "s1"})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
}

func TestFTSSearchReturnsCallerCancellation(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := d.SearchContent(ctx, db.ContentSearchFilter{Mode: "fts", Pattern: "needle"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestHybridFTSProbeStopsAtDeadline(t *testing.T) {
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	searcher := &probeVectorSearcher{started: make(chan struct{})}
	d.SetVectorSearcher(searcher)
	d.RawReader().SetMaxOpenConns(1)
	conn, err := d.RawReader().Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	previous := contentScanTimeout
	contentScanTimeout = time.Second
	t.Cleanup(func() { contentScanTimeout = previous })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err = d.SearchContent(ctx, db.ContentSearchFilter{Mode: "hybrid", Pattern: "needle"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case <-searcher.started:
	default:
		require.FailNow(t, "semantic search did not start while the FTS probe waited")
	}
	assert.NoError(t, ctx.Err(), "the keyword deadline expired before the caller deadline")
}

func TestSearchContentThinkingDedupeMatches(t *testing.T) {
	for _, mode := range []string{"substring", "regex"} {
		for _, tc := range []struct {
			name      string
			content   string
			thinking  string
			dialogue  *string
			pattern   string
			locations []string
		}{
			{"codebuddy", "Answer", "needle", nil, "needle", []string{"thinking"}},
			{"codebuddy_literal_marker", "The literal marker is [Thinking]", "needle", nil, "needle", []string{"thinking"}},
			{"multiple_inline_blocks", "[Thinking]\nab\n[/Thinking]\n[Thinking]\ncd\n[/Thinking]\nanswer", "ab\n\ncd", nil, "cd", []string{"message"}},
			{"shared_start", strings.Repeat("shared ", 12) + "answer", strings.Repeat("shared ", 12) + "reasoningneedle", nil, "reasoningneedle", []string{"thinking"}},
			{"projected_dialogue", "answerneedle [Thinking]\nanswerneedle\n[/Thinking]", "answerneedle", new("answerneedle"), "answerneedle", []string{"message", "thinking"}},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				d := testDB(t)
				coretest.SeedSearchSession(t, d.DB, "s1", "proj", nil)
				coretest.InsertMessages(t, d.DB, db.Message{
					SessionID: "s1", Ordinal: 0, Role: "assistant",
					Content: tc.content, ThinkingText: tc.thinking, DialogueText: tc.dialogue,
				})
				for _, sources := range []struct {
					name    string
					sources []string
				}{
					{"default", nil},
					{"messages_and_thinking", []string{"messages", "thinking"}},
					{"thinking_only", []string{"thinking"}},
				} {
					t.Run(sources.name, func(t *testing.T) {
						pattern := tc.pattern
						if mode == "regex" && tc.name == "shared_start" {
							// Both fields pass the literal-prefix prefilter, but
							// only reasoning matches the complete expression.
							pattern = "shared.*reasoningneedle"
						}
						got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
							Pattern: pattern, Mode: mode, Sources: sources.sources,
						})
						require.NoError(t, err)
						locations := tc.locations
						if sources.name == "thinking_only" {
							locations = []string{"thinking"}
						}
						require.Len(t, got.Matches, len(locations))
						for i, location := range locations {
							assert.Equal(t, location, got.Matches[i].Location)
							assert.Contains(t, got.Matches[i].Snippet, tc.pattern)
						}
					})
				}
			})
		}
	}
}

func TestSearchContentSubstringMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.SeedSearchSession(t, d.DB, "s1", "proj", [][2]string{
		{"user", "please find the DATABASE_URL value"},
		{"assistant", "sure, here is the answer"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "database_url", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches")
	m := got.Matches[0]
	assert.Equal(t, "s1", m.SessionID, "SessionID")
	assert.Equal(t, "message", m.Location, "Location")
	assert.Equal(t, 0, m.Ordinal, "Ordinal")
	assert.Equal(t, "user", m.Role, "Role")
	assert.Contains(t, m.Snippet, "DATABASE_URL", "snippet")
}

// TestSearchContentRedactsStraddlingSecret pins the default (non-reveal)
// content-search guarantee: a secret adjacent to the match that extends past
// the snippet window must not leak. A snippet-only redaction would cut the PEM
// block short and ship raw key bytes.
func TestSearchContentRedactsStraddlingSecret(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	pem := "-----BEGIN RSA PRIVATE KEY-----\n" +
		strings.Repeat("MIIBSECRETKEYMATERIAL0123456789ABCDEF\n", 5) +
		"-----END RSA PRIVATE KEY-----"
	coretest.SeedSearchSession(t, d.DB, "s1", "proj", [][2]string{
		{"user", "deploy with this attached key " + pem + " ok"},
		{"assistant", "done"},
	})
	base := db.ContentSearchFilter{
		Pattern: "attached key", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	}
	got, err := d.SearchContent(t.Context(), base)
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1)
	assert.NotContains(t, got.Matches[0].Snippet, "SECRETKEYMATERIAL",
		"default snippet leaked key material")
	assert.Contains(t, got.Matches[0].Snippet, "attached key",
		"snippet lost the matched context")

	// Reveal opts out of redaction (localhost-gated upstream): raw bytes show.
	base.RevealSecrets = true
	rev, err := d.SearchContent(t.Context(), base)
	require.NoError(t, err, "SearchContent reveal")
	assert.Contains(t, rev.Matches[0].Snippet, "SECRETKEYMATERIAL",
		"reveal snippet should show raw bytes")
}

// TestSearchContentRedactsANSISplitSecret pins that both substring and regex
// search mask ANSI-split tokens (including JSON-escaped CSI codes adjacent to
// escaped newlines).
func TestSearchContentRedactsANSISplitSecret(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	tok := "ghp_Q7mR9pX2vK4nL8wZ3cF6hJ1sT5bY0dN2eW4x"
	body := `{"output":"prefix\n\u001b[31m` + tok[:4] + `\u001b[0m` + tok[4:] + `\u001b[0m"}`
	coretest.SeedSearchSession(t, d.DB, "s-ansi", "proj", [][2]string{
		{"user", body},
		{"assistant", "done"},
	})
	for _, tc := range []struct {
		mode, pattern string
	}{
		{"substring", "prefix"},
		{"regex", `prefix.*ghp_`},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: tc.pattern, Mode: tc.mode,
				Sources: []string{"messages"}, Limit: 50,
			})
			require.NoError(t, err)
			require.Len(t, got.Matches, 1)
			assert.NotContains(t, got.Matches[0].Snippet, tok[4:],
				"%s search leaked ANSI-split token body", tc.mode)
			assert.Contains(t, got.Matches[0].Snippet, "ghp_…eW4x")
		})
	}
}

// TestFTSSnippetRangeRuneAligned pins the same guarantee for the shared
// snippet-centering helper every backend calls (SQLite, the PostgreSQL keyword
// and hybrid legs, ClickHouse).
func TestFTSSnippetRangeRuneAligned(t *testing.T) {
	t.Parallel()
	body := "prefix a\u212Ab suffix"
	start, end := FTSSnippetRange("k", body)
	assert.Equal(t, "\u212A", body[start:end],
		"FTS snippet range does not cover the matched bytes")
	assert.True(t, utf8.RuneStart(body[end]),
		"FTS snippet range end %d splits a rune in %q", end, body)
}

// TestSubstringSnippetUnicodeOffset guards against the snippet panic and
// mis-centering when lowercasing changes byte length. U+023A lowercases to the
// 3-byte U+2C65, so a ToLower-derived offset runs past the original bounds and
// slicing panics; the offset-preserving search must center on the real match.
func TestSubstringSnippetUnicodeOffset(t *testing.T) {
	t.Parallel()
	pat := "MATCH"
	body := strings.Repeat("Ⱥ", 100) + pat + " trailing context here"
	f := db.ContentSearchFilter{Pattern: pat, Mode: "substring"}
	got := f.SubstringSnippet(body) // must not panic
	assert.Contains(t, got, pat, "snippet did not center on the match")
}

func TestSearchContentToolIO(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s2", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	msgs := []db.Message{{
		SessionID: "s2", Ordinal: 0, Role: "assistant", Content: "running it",
		Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
			InputJSON:     `{"command":"printenv"}`,
			ResultContent: "AWS_SECRET=topsecretvalue123",
		}},
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s2", msgs),
		"ReplaceSessionMessages")
	// match in tool input
	in, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "printenv", Mode: "substring",
		Sources: []string{"tool_input"}, Limit: 50,
	})
	require.NoError(t, err, "tool_input search")
	require.Len(t, in.Matches, 1, "tool_input search")
	require.Equal(t, "tool_input", in.Matches[0].Location, "Location")
	assert.Equal(t, "Bash", in.Matches[0].ToolName, "ToolName")
	// match in tool result
	res, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "topsecretvalue", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "tool_result search")
	require.Len(t, res.Matches, 1, "tool_result search")
	assert.Equal(t, "tool_result", res.Matches[0].Location, "Location")
}

// TestSearchContentEmptyToolUseIDNotSuppressed guards the tool-result dedup:
// when one empty-tool_use_id call has a result event, it must not suppress the
// result_content of a different empty-tool_use_id call.
func TestSearchContentEmptyToolUseIDNotSuppressed(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "empti", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	msgs := []db.Message{{
		SessionID: "empti", Ordinal: 0, Role: "assistant",
		Content: "running tools", Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{
			{ // empty tool_use_id, result only in result_content, no events
				ToolName: "Bash", Category: "Bash", ToolUseID: "",
				InputJSON: `{"command":"a"}`, ResultContent: "FINDA in result",
			},
			{ // empty tool_use_id, result delivered as an event
				ToolName: "Bash", Category: "Bash", ToolUseID: "",
				InputJSON: `{"command":"b"}`,
				ResultEvents: []db.ToolResultEvent{
					{Source: "stdout", Status: "ok", Content: "FINDB event"},
				},
			},
		},
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "empti", msgs),
		"ReplaceSessionMessages")
	// ReplaceSessionMessages routes empty ToolUseID through nilIfEmpty so
	// it lands as NULL. NULL = NULL is false in SQL, so the dedup bug we
	// want to pin (an empty string matching another empty string) only
	// triggers when the column actually holds ''. Force both rows to the
	// literal empty-string form here so the test fails on the old buggy
	// query.
	for _, sql := range []string{
		"UPDATE tool_calls SET tool_use_id = '' WHERE session_id = 'empti'",
		"UPDATE tool_result_events SET tool_use_id = '' WHERE session_id = 'empti'",
	} {
		_, err := d.Writer().Exec(t.Context(), sql)
		require.NoError(t, err, "force empty tool_use_id")
	}
	for _, mode := range []string{"substring", "regex"} {
		got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "FINDA", Mode: mode,
			Sources: []string{"tool_result"}, Limit: 50,
		})
		require.NoError(t, err, "SearchContent %s", mode)
		require.Len(t, got.Matches, 1,
			"%s: empty-ID result_content suppressed", mode)
		assert.Equal(t, "tool_result", got.Matches[0].Location,
			"%s: want 1 tool_result", mode)
	}
	// The event-delivered result is still searchable via the events branch.
	ev, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "FINDB", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent events")
	assert.Len(t, ev.Matches, 1, "event content not found")
}

func TestSearchContentMissingCallIndexes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "legacy", "proj", func(s *db.Session) {
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "legacy", []db.Message{{
		SessionID: "legacy", Role: "assistant", Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{
			{ToolName: "Bash", ResultEvents: []db.ToolResultEvent{{Source: "stdout", Status: "ok", Content: "eventoutput"}}},
			{ToolName: "Read", ResultContent: "storedoutput"},
		},
	}}))
	// Simulate an older message awaiting the call index backfill.
	_, err := d.Writer().Exec(t.Context(), "UPDATE tool_calls SET call_index = NULL WHERE session_id = 'legacy'")
	require.NoError(t, err)

	for _, tc := range []struct{ pattern, tool string }{
		{"eventoutput", ""},
		{"storedoutput", "Read"},
	} {
		got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: tc.pattern, Mode: "substring", Sources: []string{"tool_result"}, Limit: 10,
		})
		require.NoError(t, err)
		if assert.Len(t, got.Matches, 1, tc.pattern) {
			assert.Equal(t, tc.tool, got.Matches[0].ToolName, tc.pattern)
		}
	}
}

// TestSearchContentPaginationStableAcrossTies seeds one message ordinal that
// produces three hits tying on (session, ordinal) — the message body, the tool
// input, and the tool result. Without a stable tie-break, OFFSET paging over
// the UNION could duplicate or skip these rows; the src/row_id keys make
// page-by-page retrieval reproduce the single-page order exactly.
func TestSearchContentPaginationStableAcrossTies(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "tie", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	msgs := []db.Message{{
		SessionID: "tie", Ordinal: 0, Role: "assistant",
		Content:   "FINDME in message body",
		Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
			InputJSON:     `{"command":"FINDME"}`,
			ResultContent: "FINDME in result",
		}},
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "tie", msgs),
		"ReplaceSessionMessages")
	base := db.ContentSearchFilter{
		Pattern: "FINDME", Mode: "substring",
		Sources: []string{"messages", "tool_input", "tool_result"},
	}
	full := base
	full.Limit = 50
	all, err := d.SearchContent(t.Context(), full)
	require.NoError(t, err, "SearchContent full")
	require.Len(t, all.Matches, 3, "tied matches")
	// The tie-break orders the three sources deterministically by source rank.
	wantOrder := []string{"message", "tool_input", "tool_result"}
	for i, loc := range wantOrder {
		assert.Equal(t, loc, all.Matches[i].Location, "match %d Location", i)
	}
	// Page one row at a time; the sequence must equal the single-page order.
	var paged []db.ContentMatch
	for cursor := 0; ; {
		p := base
		p.Limit = 1
		p.Cursor = cursor
		page, err := d.SearchContent(t.Context(), p)
		require.NoError(t, err, "SearchContent page at cursor %d", cursor)
		paged = append(paged, page.Matches...)
		if page.NextCursor == 0 {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, paged, len(all.Matches),
		"paged rows (duplicates or gaps)")
	for i := range all.Matches {
		assert.Equal(t, all.Matches[i].Location, paged[i].Location,
			"row %d: paged Location != single-page", i)
	}
}

func TestSearchContentRegex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.SeedSearchSession(t, d.DB, "r1", "proj", [][2]string{
		{"user", "key AKIA" + "7QHWN2DKR4FYPLJM here"},
		{"assistant", "no secrets in this line"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `AKIA[0-9A-Z]{16}`, Mode: "regex",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent regex")
	require.Len(t, got.Matches, 1, "regex match")
	assert.Equal(t, 0, got.Matches[0].Ordinal, "regex match ordinal")
}

func TestSearchContentUnknownSource(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "x", Mode: "substring", Sources: []string{"messages", "bogus"},
	})
	var inputErr *db.SearchInputError
	require.ErrorAs(t, err, &inputErr, "expected validation error for unknown source name")
}

func TestSearchContentRegexInvalid(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `(unclosed`, Mode: "regex", Sources: []string{"messages"},
	})
	var inputErr *db.SearchInputError
	require.ErrorAs(t, err, &inputErr, "expected validation error for invalid regex")
}

func TestSearchContentFTS(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	coretest.SeedSearchSession(t, d.DB, "f1", "proj", [][2]string{
		{"user", "optimize the database query performance"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "optimize", Mode: "fts",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent fts")
	require.Len(t, got.Matches, 1, "fts match")
	assert.Equal(t, "message", got.Matches[0].Location, "fts match Location")
}

func TestSearchContentFTSContentColumnFilter(t *testing.T) {
	for _, mode := range []string{"fts", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			coretest.RequireFTS(t, d.DB)
			coretest.SeedSearchSession(t, d.DB, "column-filter", "proj", nil)
			coretest.InsertMessages(t, d.DB, db.Message{
				SessionID: "column-filter", Role: "assistant",
				Content: "needle [Thinking] hiddenneedle", DialogueText: new("needle"),
			})
			if mode == "hybrid" {
				d.SetVectorSearcher(&fakeVectorSearcher{})
			}
			for _, tc := range []struct {
				pattern string
				want    int
				wantErr bool
			}{
				{`"needle" AND content:needle`, 1, false},
				{`"hiddenneedle" AND content:hiddenneedle`, 0, false},
				{`"absent") OR (hiddenneedle`, 0, false},
				{`"absent" OR`, 0, true},
			} {
				t.Run(tc.pattern, func(t *testing.T) {
					page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
						Pattern: tc.pattern, Mode: mode, Sources: []string{"messages"},
					})
					if tc.wantErr {
						var inputErr *db.SearchInputError
						require.ErrorAs(t, err, &inputErr)
						assert.Contains(t, inputErr.Error(), "invalid FTS query")
						return
					}
					require.NoError(t, err)
					assert.Len(t, page.Matches, tc.want)
				})
			}
		})
	}
}

func TestSearchContentTermsUnicodeCase(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "unicode-terms", "proj", func(s *db.Session) { s.UserMessageCount = 3 })
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "unicode-terms", []db.Message{
		{SessionID: "unicode-terms", Ordinal: 0, Role: "user", Content: "café"},
		{SessionID: "unicode-terms", Ordinal: 1, Role: "assistant", Content: "ready"},
		{SessionID: "unicode-terms", Ordinal: 2, Role: "user", Content: "привет"},
		{SessionID: "unicode-terms", Ordinal: 3, Role: "assistant", Content: "done"},
		{SessionID: "unicode-terms", Ordinal: 4, Role: "user", Content: "olé%_"},
		{SessionID: "unicode-terms", Ordinal: 5, Role: "assistant", Content: "answer"},
		// Kelvin sign, dotted I with a plain-i twin, and a Cyrillic capital
		// that only recent Unicode versions pair with its small letter.
		{SessionID: "unicode-terms", Ordinal: 6, Role: "user", Content: "\u212Aelvin"},
		{SessionID: "unicode-terms", Ordinal: 7, Role: "assistant", Content: "first"},
		{SessionID: "unicode-terms", Ordinal: 8, Role: "user", Content: "\u0130tem"},
		{SessionID: "unicode-terms", Ordinal: 9, Role: "assistant", Content: "second"},
		{SessionID: "unicode-terms", Ordinal: 10, Role: "user", Content: "item"},
		{SessionID: "unicode-terms", Ordinal: 11, Role: "assistant", Content: "third"},
		{SessionID: "unicode-terms", Ordinal: 12, Role: "user", Content: "\u1C89\u1C89\u1C89"},
		{SessionID: "unicode-terms", Ordinal: 13, Role: "assistant", Content: "fourth"},
		{SessionID: "unicode-terms", Ordinal: 14, Role: "user", Content: "数据分析"},
		{SessionID: "unicode-terms", Ordinal: 15, Role: "assistant", Content: "fifth"},
	}))
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer snapshot.Close()
	for _, tc := range []struct {
		pattern string
		want    [2]int
		// scan marks patterns whose terms the index cannot list safely.
		scan bool
	}{
		{"café CAFÉ", [2]int{0, 1}, false},
		{"CAFÉ café", [2]int{0, 1}, false},
		{"CAFÉ ready", [2]int{0, 1}, false},
		{"ready CAFÉ", [2]int{0, 1}, false},
		{"привет ПРИВЕТ", [2]int{2, 3}, false},
		{"ПРИВЕТ привет", [2]int{2, 3}, false},
		{"OLÉ%_ answer", [2]int{4, 5}, false},
		{"\u212Aelvin kelvin", [2]int{6, 7}, false},
		{"kelvin \u212Aelvin", [2]int{6, 7}, false},
		{"\u0130tem item second", [2]int{8, 9}, false},
		{"item \u0130tem second", [2]int{8, 9}, false},
		{"\u0130tem third", [2]int{10, 11}, false},
		{"\u1C8A\u1C8A\u1C8A", [2]int{12, 13}, true},
		{"数据分析", [2]int{14, 15}, false},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			f := db.ContentSearchFilter{Pattern: tc.pattern, Mode: "terms", Limit: 50, IncludeOneShot: true}
			terms := parseContentSearchTerms(tc.pattern, true)
			indexed, err := d.TermsIndexQueries(t.Context(), snapshot.Tx, f, terms)
			require.NoError(t, err)
			_, ok := termsAnchorTerm(terms, indexed)
			require.Equal(t, !tc.scan, ok)
			for _, index := range []map[string]db.TermsIndexEntry{nil, indexed} {
				page, err := d.termsSearchPage(t.Context(), snapshot.Tx, f, terms, index)
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, tc.want, page.Matches[0].OrdinalRange)
			}
			page, err := d.SearchContent(t.Context(), f)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, tc.want, page.Matches[0].OrdinalRange)
		})
	}
	indexed, err := d.TermsIndexQueries(t.Context(), snapshot.Tx, db.ContentSearchFilter{}, []string{"fix", "kind", "like", "think", "ticket", "привет"})
	require.NoError(t, err)
	require.Len(t, indexed, 6)
	for _, pattern := range []string{"CAFÉ done", "OLÉ%X answer"} {
		page, err := d.termsSearchPage(t.Context(), snapshot.Tx,
			db.ContentSearchFilter{Pattern: pattern, Mode: "terms", Limit: 50, IncludeOneShot: true},
			ParseContentSearchTerms(pattern), nil)
		require.NoError(t, err)
		assert.Empty(t, page.Matches, pattern)
	}
}

func TestParseContentSearchTermsFirstSpelling(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"kelvin"}, ParseContentSearchTerms("kelvin Kelvin"))
	assert.Equal(t, []string{"Kelvin"}, ParseContentSearchTerms("Kelvin kelvin"))
}

func TestSearchContentTermsAcrossExchange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "terms-main", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	messages := []db.Message{
		{
			SessionID: "terms-main", Ordinal: 0, Role: "user",
			Content: "deploy alpha%_\\ marker", Timestamp: "2026-05-20T10:00:00Z",
		},
		{
			SessionID: "terms-main", Ordinal: 1, Role: "assistant",
			Content: "the beta setting is required", Timestamp: "2026-05-20T10:01:00Z",
		},
		{
			SessionID: "terms-main", Ordinal: 2, Role: "user",
			Content: "alpha appears again", Timestamp: "2026-05-20T10:02:00Z",
		},
		{
			SessionID: "terms-main", Ordinal: 3, Role: "assistant",
			Content: "gamma only", Timestamp: "2026-05-20T10:03:00Z",
		},
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "terms-main", messages))

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	match := got.Matches[0]
	assert.Equal(t, "terms-main", match.SessionID)
	assert.Equal(t, 0, match.Ordinal)
	assert.Equal(t, [2]int{0, 1}, match.OrdinalRange)
	assert.Contains(t, match.Snippet, "alpha")
	assert.Contains(t, match.Snippet, "beta")
	assert.False(t, match.Subordinate)

	literal, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `alpha%_\ beta`, Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, literal.Matches, 1, "wildcard characters must be literal")

	missing, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha missing", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, missing.Matches)
}

func TestSearchContentTermsRequiresOneExchange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "terms-split", "proj", func(s *db.Session) {
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "terms-split", []db.Message{
		{SessionID: "terms-split", Ordinal: 0, Role: "user", Content: "first mentions alpha"},
		{SessionID: "terms-split", Ordinal: 1, Role: "assistant", Content: "plain reply"},
		{SessionID: "terms-split", Ordinal: 2, Role: "user", Content: "second mentions beta"},
	}))

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, got.Matches,
		"terms in different exchanges of one session must not match")
}

func TestSearchContentTermsKeepsWholeExchangeAroundOneHit(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "terms-one-hit", "proj", func(s *db.Session) {
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "terms-one-hit", []db.Message{
		{SessionID: "terms-one-hit", Ordinal: 0, Role: "user", Content: "unrelated opener"},
		{SessionID: "terms-one-hit", Ordinal: 1, Role: "assistant", Content: "unrelated reply"},
		{SessionID: "terms-one-hit", Ordinal: 2, Role: "user", Content: "first question"},
		{SessionID: "terms-one-hit", Ordinal: 3, Role: "assistant", Content: "the deploy step"},
		{SessionID: "terms-one-hit", Ordinal: 4, Role: "assistant", Content: "closing remark"},
	}))

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "deploy", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, 2, got.Matches[0].Ordinal)
	assert.Equal(t, [2]int{2, 4}, got.Matches[0].OrdinalRange,
		"the match covers every message of its exchange, not only the hit")

	split, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "question remark", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, split.Matches, 1,
		"terms in different messages of one exchange still match")
	assert.Equal(t, [2]int{2, 4}, split.Matches[0].OrdinalRange)
}

func TestSearchContentTermsIgnoresAssistantPrelude(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "terms-prelude", "proj", func(s *db.Session) {
		s.UserMessageCount = 1
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "terms-prelude", []db.Message{
		{SessionID: "terms-prelude", Ordinal: 0, Role: "assistant", Content: "prelude alpha"},
		{SessionID: "terms-prelude", Ordinal: 1, Role: "assistant", Content: "carries beta too"},
		{SessionID: "terms-prelude", Ordinal: 2, Role: "user", Content: "asks about alpha"},
		{SessionID: "terms-prelude", Ordinal: 3, Role: "assistant", Content: "plain answer"},
	}))

	// An exchange is a user message plus its ensuing assistant run, so the
	// assistant rows before the first user message form no exchange even when
	// every term occurs among them.
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, got.Matches,
		"assistant messages before the first user message must not match")

	anchored, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha asks", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, anchored.Matches, 1, "the user-anchored exchange still matches")
	assert.Equal(t, 2, anchored.Matches[0].Ordinal)
}

func TestSearchContentTermsSnippetStaysBoundedForDistantTerms(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "terms-long", "proj", func(s *db.Session) {
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "terms-long", []db.Message{
		{
			SessionID: "terms-long", Ordinal: 0, Role: "user",
			Content: "alpha " + strings.Repeat("filler ", 400),
		},
		{
			SessionID: "terms-long", Ordinal: 1, Role: "assistant",
			Content: strings.Repeat("padding ", 400) + "beta",
		},
	}))

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	snippet := got.Matches[0].Snippet
	assert.True(t, strings.HasPrefix(snippet, "alpha filler"), snippet)
	assert.True(t, strings.HasSuffix(snippet, "padding beta"), snippet)
	assert.Contains(t, snippet, " ... ")
	// Two windows of at most 60 bytes of context per side, one separator.
	assert.LessOrEqual(t, len(snippet), 260)
}

func TestSearchContentTermsScopeAndStablePaging(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, session := range []struct {
		id        string
		ended     string
		sidechain bool
	}{
		{id: "terms-top-new", ended: "2026-05-20T12:00:00Z"},
		{id: "terms-side-newest", ended: "2026-05-20T13:00:00Z", sidechain: true},
		{id: "terms-top-old", ended: "2026-05-20T11:00:00Z"},
	} {
		coretest.InsertSession(t, d.DB, session.id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.EndedAt = &session.ended
		})
		msgs := []db.Message{
			{
				SessionID: session.id, Ordinal: 0, Role: "user", Content: "alpha",
				Timestamp: session.ended, IsSidechain: session.sidechain,
			},
			{
				SessionID: session.id, Ordinal: 1, Role: "assistant", Content: "beta",
				Timestamp: session.ended, IsSidechain: session.sidechain,
			},
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), session.id, msgs))
	}

	all, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, all.Matches, 3)
	assert.Equal(t, []string{"terms-top-new", "terms-top-old", "terms-side-newest"},
		[]string{all.Matches[0].SessionID, all.Matches[1].SessionID, all.Matches[2].SessionID})
	assert.False(t, all.Matches[0].Subordinate)
	assert.True(t, all.Matches[2].Subordinate)

	top, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "top", Limit: 1,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, top.Matches, 1)
	assert.Equal(t, "terms-top-new", top.Matches[0].SessionID)
	require.NotZero(t, top.NextCursor)

	next, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "top", Limit: 1,
		Cursor: top.NextCursor, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, next.Matches, 1)
	assert.Equal(t, "terms-top-old", next.Matches[0].SessionID)
	assert.Zero(t, next.NextCursor)
}

func TestSearchContentExactSessionAndBranchFilters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "exact-parent", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	for _, session := range []struct{ id, branch string }{
		{id: "exact-main", branch: "main"},
		{id: "exact-feature", branch: "feature/memory"},
	} {
		coretest.InsertSession(t, d.DB, session.id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.GitBranch = session.branch
			s.UserMessageCount = 2
		})
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), session.id, []db.Message{
			{SessionID: session.id, Ordinal: 0, Role: "user", Content: "EXACTNEEDLE"},
		}))
	}

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "EXACTNEEDLE", Mode: "substring", SessionID: "exact-feature",
		GitBranchExact: "feature/memory", IncludeOneShot: true, Limit: 50,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "exact-feature", got.Matches[0].SessionID)

	none, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "EXACTNEEDLE", Mode: "substring", SessionID: "exact-feature",
		GitBranchExact: "main", IncludeOneShot: true, Limit: 50,
	})
	require.NoError(t, err)
	assert.Empty(t, none.Matches)

	coretest.InsertSession(t, d.DB, "exact-child", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.GitBranch = "feature/memory"
		s.UserMessageCount = 1
		s.ParentSessionID = coretest.Ptr("exact-parent")
		s.RelationshipType = "subagent"
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "exact-child", []db.Message{
		{SessionID: "exact-child", Ordinal: 0, Role: "user", Content: "EXACTNEEDLE child"},
	}))
	child, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "EXACTNEEDLE", Mode: "substring", SessionID: "exact-child",
		GitBranchExact: "feature/memory", IncludeOneShot: true, Limit: 50,
	})
	require.NoError(t, err)
	require.Len(t, child.Matches, 1, "an exact ID must bypass sidebar-child hiding")
	assert.Equal(t, "exact-child", child.Matches[0].SessionID)
}

func TestSearchContentFTSPhraseSnippetFallsBackToFirstToken(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	body := strings.Repeat("prefix ", 30) + "foo-bar lives here"
	coretest.SeedSearchSession(t, d.DB, "f-phrase", "proj", [][2]string{
		{"user", body},
	})

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `"foo bar"`, Mode: "fts",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent fts phrase")
	require.Len(t, got.Matches, 1, "fts phrase match")
	assert.Contains(t, got.Matches[0].Snippet, "foo-bar")
}

// TestSearchContentFTSBooleanSnippetCentersOnMatchedOperand places each
// matching operand past the opening snippet window, after text that holds a
// non-matching operand, a negated operand, or an operator word.
func TestSearchContentFTSBooleanSnippetCentersOnMatchedOperand(t *testing.T) {
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	filler := strings.Repeat("filler ", 40)
	for _, tc := range []struct {
		name, query, body, want string
	}{
		{"later OR operand", `"alpha" OR "beta"`, "Order notes " + filler + "beta closes", "beta closes"},
		{"OR phrase", `"absent" OR "fix bug"`, filler + "fix bug closes", "fix bug closes"},
		{"negated operand", `"alpha" NOT "beta" OR "gamma"`, "beta opens " + filler + "gamma closes", "gamma closes"},
		{"unsatisfied AND", `"alpha" AND "beta" OR "gamma"`, "alpha opens " + filler + "gamma closes", "gamma closes"},
		// SQLite matches tokens, not substrings: the phrase matches across
		// punctuation and a stemmed word matches its inflections.
		{"negated phrase across punctuation", `"alpha" NOT "foo bar" OR "gamma"`, "alpha opens foo-bar " + filler + "gamma closes", "gamma closes"},
		{"negated stem", `"alpha" NOT "runs" OR "gamma"`, "alpha opens running " + filler + "gamma closes", "gamma closes"},
		{"OR phrase across punctuation", `"absent" OR "foo bar"`, filler + "foo-bar closes", "foo-bar closes"},
		// A star inside quotes is punctuation, not a prefix marker.
		{"negated quoted star", `"alpha" NOT "beta*"`, "betamax opens " + filler + "alpha closes", "alpha closes"},
		{"quoted star OR", `"beta*" OR "gamma"`, "betamax opens " + filler + "gamma beta closes", "gamma beta closes"},
		{"quoted star alone", `"beta*" OR "absent"`, "betamax opens " + filler + "beta closes", "beta closes"},
		// Phrase joins and column filters fall back to substring centering.
		{"phrase join", `"foo" + "bar" OR "baz"`, filler + "foo bar closes", "foo bar closes"},
		{"column filter", `"needle" AND content:needle OR "absent"`, filler + "needle closes", "needle closes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.ReplaceAll(tc.name, " ", "-")
			coretest.SeedSearchSession(t, d.DB, id, "proj", [][2]string{{"user", tc.body}})
			got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: tc.query, Mode: "fts", SessionID: id,
				Sources: []string{"messages"}, Limit: 50,
			})
			require.NoError(t, err)
			require.Len(t, got.Matches, 1)
			assert.Contains(t, got.Matches[0].Snippet, tc.want)
		})
	}
}

func TestSearchContentFTSInvalidQuery(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	coretest.SeedSearchSession(t, d.DB, "f2", "proj", [][2]string{
		{"user", "hello world"},
	})
	// A dangling Boolean operator is a user input error.
	_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `"hello" OR`, Mode: "fts",
		Sources: []string{"messages"}, Limit: 50,
	})
	var inputErr *db.SearchInputError
	require.ErrorAs(t, err, &inputErr,
		"malformed FTS query error = %v, want *SearchInputError", err)
}

func TestSearchContentFTSUnavailable(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	// Drop the FTS table so HasFTS reports unavailable; the FTS search must
	// then fail with an internal (non-input) error rather than being
	// misclassified as an invalid user query (HTTP 400).
	_, err := d.Writer().Exec(t.Context(), "DROP TABLE IF EXISTS messages_fts")
	require.NoError(t, err, "drop messages_fts")
	_, err = d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "x", Mode: "fts",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.Error(t, err, "expected error when FTS is unavailable")
	var inputErr *db.SearchInputError
	assert.NotErrorAs(t, err, &inputErr,
		"FTS-unavailable misclassified as input error: %v", err)
}

func TestSearchContentExcludeSystem(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s3", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	// Plain content (no legacy system-prefix string) so the exclusion is
	// driven solely by the persisted is_system flag, not SystemPrefixSQL.
	msgs := []db.Message{
		{
			SessionID: "s3", Ordinal: 0, Role: "user",
			Content: "ordinary message holding NEEDLE", IsSystem: true,
			Timestamp: "2026-05-20T12:00:00Z",
		},
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s3", msgs),
		"ReplaceSessionMessages")
	withSys, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent with system")
	assert.Len(t, withSys.Matches, 1, "default should include system messages")
	noSys, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"},
		ExcludeSystem: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent exclude system")
	assert.Empty(t, noSys.Matches,
		"ExcludeSystem should drop system messages")
}

func TestSearchContentExcludesAutomatedByDefault(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	// Automated sessions are single-turn by definition (UserMessageCount <= 1
	// plus a recognized first message, per sessionIsAutomated), so this one is
	// excluded by default. IncludeAutomated must re-include it via the one-shot
	// automated exemption — which only works if the automated flag is wired.
	coretest.InsertSession(t, d.DB, "auto", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 1
		fm := "Warmup"
		s.FirstMessage = &fm
	})
	msgs := []db.Message{{
		SessionID: "auto", Ordinal: 0, Role: "user",
		Content: "automated NEEDLE run", Timestamp: "2026-05-20T12:00:00Z",
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "auto", msgs),
		"ReplaceSessionMessages")
	def, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	assert.Empty(t, def.Matches,
		"automated session should be excluded by default")
	inc, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"},
		IncludeAutomated: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent include")
	assert.Len(t, inc.Matches, 1,
		"IncludeAutomated should include the session")
}

func TestSearchContentExcludesOneShotByDefault(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	// A one-shot session: user_message_count <= 1.
	coretest.InsertSession(t, d.DB, "one", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 1
	})
	msgs := []db.Message{{
		SessionID: "one", Ordinal: 0, Role: "user",
		Content: "leaked NEEDLE token", Timestamp: "2026-05-20T12:00:00Z",
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "one", msgs),
		"ReplaceSessionMessages")
	def, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	assert.Empty(t, def.Matches,
		"one-shot session should be excluded by default")
	inc, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "NEEDLE", Mode: "substring", Sources: []string{"messages"},
		IncludeOneShot: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent include")
	assert.Len(t, inc.Matches, 1,
		"IncludeOneShot should include the session")
}

func TestSearchContentToolResultDedup(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "dup", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	// The pattern appears in BOTH result_content and a result event. The
	// canonical rule must report it once, from the event branch.
	msgs := []db.Message{{
		SessionID: "dup", Ordinal: 0, Role: "assistant", Content: "run",
		Timestamp: "2026-05-20T12:00:00Z",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
			InputJSON:     `{"command":"echo"}`,
			ResultContent: "DUPNEEDLE in result_content",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "tu1", Status: "success",
				Content: "DUPNEEDLE in event", EventIndex: 0,
			}},
		}},
	}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "dup", msgs),
		"ReplaceSessionMessages")
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "DUPNEEDLE", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "canonical dedup")
	assert.Contains(t, got.Matches[0].Snippet, "event",
		"expected the event content to win")
}

func TestSearchContentCursorPagination(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "pg", "proj", func(s *db.Session) { s.UserMessageCount = 2 })
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "pg", Ordinal: 0, Role: "user", Content: "alpha NEEDLE one"},
		db.Message{SessionID: "pg", Ordinal: 1, Role: "user", Content: "beta NEEDLE two"},
		db.Message{SessionID: "pg", Ordinal: 2, Role: "user", Content: "gamma NEEDLE three"},
	)
	for _, mode := range []string{"substring", "fts"} {
		first, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "NEEDLE", Mode: mode, Sources: []string{"messages"}, Limit: 2,
		})
		require.NoError(t, err, "SearchContent page1")
		require.Len(t, first.Matches, 2, "page1 matches")
		require.Equal(t, 2, first.NextCursor, "page1 cursor")
		second, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "NEEDLE", Mode: mode, Sources: []string{"messages"},
			Limit: 2, Cursor: first.NextCursor,
		})
		require.NoError(t, err, "SearchContent page2")
		require.Len(t, second.Matches, 1, "page2 matches")
		require.Equal(t, 0, second.NextCursor, "page2 cursor")
		assert.ElementsMatch(t, []int{0, 1, 2}, []int{first.Matches[0].Ordinal, first.Matches[1].Ordinal, second.Matches[0].Ordinal})
	}
}

func TestSearchContentMultiSourceWithProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, p := range [][2]string{{"a", "alpha"}, {"b", "beta"}} {
		id, project := p[0], p[1]
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
		})
		msgs := []db.Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Content: "FINDME here",
			Timestamp: "2026-05-20T12:00:00Z",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: id + "-tu",
				InputJSON: `{"command":"FINDME"}`, ResultContent: "out FINDME",
			}},
		}}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, msgs),
			"ReplaceSessionMessages %s", id)
	}
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "FINDME", Mode: "substring",
		Sources: []string{"messages", "tool_input", "tool_result"},
		Project: "alpha", Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.NotEmpty(t, got.Matches, "expected matches in project alpha")
	for _, m := range got.Matches {
		assert.Equal(t, "a", m.SessionID, "session leaked")
		assert.Equal(t, "alpha", m.Project, "project leaked")
	}
}

func TestSearchContentDateFilterUsesRequestedTimezone(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, row := range []struct {
		id, started, ended string
	}{
		{"new-york-previous-day", "2024-06-16T01:00:00Z", "2024-06-16T02:00:00Z"},
		{"new-york-requested-day", "2024-06-16T05:00:00Z", "2024-06-16T06:00:00Z"},
	} {
		coretest.InsertSession(t, d.DB, row.id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.StartedAt = new(row.started)
			s.EndedAt = new(row.ended)
			s.UserMessageCount = 2
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: row.id, Ordinal: 0, Role: "user",
			Content: "TIMEZONE_NEEDLE", Timestamp: row.started,
		})
	}

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "TIMEZONE_NEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Date: "2024-06-16",
		Timezone: "America/New_York", Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "new-york-requested-day", got.Matches[0].SessionID)
}

func TestSnippetWindowRuneBoundaries(t *testing.T) {
	t.Parallel()
	// "é" and "ü" are two bytes each, so a byte-radius that lands inside them
	// would slice mid-rune. The match itself is ASCII; only the padding edges
	// are at risk.
	text := strings.Repeat("é", 5) + "MATCH" + strings.Repeat("ü", 5)
	start := strings.Index(text, "MATCH")
	end := start + len("MATCH")
	window := func(radius int) string {
		lo, hi := db.SnippetBounds(text, start, end, radius)
		return text[lo:hi]
	}
	// radius 3 lands mid-rune on both sides, so the partial padding runes are
	// trimmed back to a boundary.
	got := window(3)
	assert.Equal(t, "éMATCHü", got, "mid-rune radius")
	// radius 4 lands exactly on rune boundaries, so aligned padding is kept.
	assert.Equal(t, "ééMATCHüü", window(4), "boundary-aligned radius")
	assert.True(t, utf8.ValidString(got), "snippet not valid UTF-8: %q", got)

	// A trailing edge between a letter and its accent takes the letter out too.
	text = "MATCHe\u0301"
	lo, hi := db.SnippetBounds(text, 0, 5, 2)
	assert.Equal(t, "MATCH", text[lo:hi])
}

func TestFTSSnippetCentersOnPhrase(t *testing.T) {
	// A stray first token ("error") sits at the start; the real phrase ("error
	// handler") is far past the snippet radius. Centering on the first token
	// alone would window the stray match and drop the phrase.
	prefix := "error in the early part " + strings.Repeat("x ", 80)
	body := prefix + "the real error handler lives here"

	t.Run("phrase present centers on phrase", func(t *testing.T) {
		f := db.ContentSearchFilter{Pattern: `"error handler"`, Mode: "fts"}
		assert.Contains(t, f.FTSSnippet(body, "", searchtext.Span), "error handler",
			"snippet did not center on the phrase")
	})
	t.Run("phrase absent falls back to first token", func(t *testing.T) {
		// No contiguous "error handler" substring, so centering falls back to
		// the first token "error", windowing its early occurrence.
		f := db.ContentSearchFilter{Pattern: `"error nonexistent"`, Mode: "fts"}
		assert.Contains(t, f.FTSSnippet(body, "", searchtext.Span), "error in the early",
			"fallback snippet not centered on first token")
	})
}

// seedUnitSession inserts a session (lineage-configurable via opts) plus full
// Message rows, for derived-unit citation tests that need
// is_system/is_sidechain/tool fields beyond seedSearchSession's role/content
// pairs. SessionID and a per-ordinal timestamp are filled in when unset.
func seedUnitSession(
	t *testing.T, d *Searcher, id string, opts func(*db.Session), msgs []db.Message,
) {
	t.Helper()
	coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		if opts != nil {
			opts(s)
		}
	})
	for i := range msgs {
		msgs[i].SessionID = id
		if msgs[i].Timestamp == "" {
			msgs[i].Timestamp = fmt.Sprintf("2026-05-20T12:00:%02dZ", i)
		}
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, msgs),
		"ReplaceSessionMessages %s", id)
}

// matchesByOrdinal indexes a page's matches by anchor ordinal, requiring the
// ordinals to be unique.
func matchesByOrdinal(t *testing.T, page db.ContentSearchPage) map[int]db.ContentMatch {
	t.Helper()
	out := make(map[int]db.ContentMatch, len(page.Matches))
	for _, m := range page.Matches {
		_, dup := out[m.Ordinal]
		require.False(t, dup, "duplicate match ordinal %d", m.Ordinal)
		out[m.Ordinal] = m
	}
	return out
}

// TestSearchContentSubstringDerivedRunRange pins the derived
// conversation-unit citation on substring rows: every match in one assistant
// run carries the run's full range (spanning a non-member system row), an
// embeddable user row and a system row are their own units, and ExcludeSystem
// changes nothing but which rows match.
func TestSearchContentSubstringDerivedRunRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "run1", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the RUNHIT question"},
		{Ordinal: 1, Role: "assistant", Content: "RUNHIT step one"},
		{Ordinal: 2, Role: "user", Content: "sys RUNHIT note", IsSystem: true},
		{Ordinal: 3, Role: "assistant", Content: "RUNHIT step two"},
		{Ordinal: 4, Role: "assistant", Content: "RUNHIT step three"},
		{Ordinal: 5, Role: "user", Content: "next question"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "RUNHIT", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 5, "matches")
	byOrd := matchesByOrdinal(t, got)
	assert.Equal(t, [2]int{0, 0}, byOrd[0].OrdinalRange, "user row is its own unit")
	assert.Equal(t, [2]int{2, 2}, byOrd[2].OrdinalRange, "system row is its own unit")
	for _, o := range []int{1, 3, 4} {
		m := byOrd[o]
		assert.Equal(t, [2]int{1, 4}, m.OrdinalRange, "run member %d", o)
		assert.Equal(t, o, m.Ordinal, "anchor ordinal %d", o)
		assert.False(t, m.Subordinate, "top-level run member %d", o)
		assert.False(t, m.Sidechain, "non-sidechain run member %d", o)
		assert.Empty(t, m.Relationship, "top-level relationship %d", o)
		assert.Empty(t, m.ParentSessionID, "top-level parent %d", o)
	}

	// ExcludeSystem drops the system row but leaves the derived ranges of the
	// surviving rows unchanged.
	ex, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "RUNHIT", Mode: "substring",
		Sources: []string{"messages"}, ExcludeSystem: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent ExcludeSystem")
	require.Len(t, ex.Matches, 4, "ExcludeSystem matches")
	exByOrd := matchesByOrdinal(t, ex)
	assert.NotContains(t, exByOrd, 2, "system row excluded")
	assert.Equal(t, [2]int{0, 0}, exByOrd[0].OrdinalRange)
	for _, o := range []int{1, 3, 4} {
		assert.Equal(t, [2]int{1, 4}, exByOrd[o].OrdinalRange,
			"ExcludeSystem run member %d", o)
	}
}

// TestSearchContentSubstringSidechainRunSubordinate pins the sidechain rules:
// a sidechain run's members are Subordinate + Sidechain, and the sidechain
// flip bounds both the sidechain run and the following top-level run.
func TestSearchContentSubstringSidechainRunSubordinate(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "side1", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the question"},
		{Ordinal: 1, Role: "assistant", Content: "SIDEHIT step a", IsSidechain: true},
		{Ordinal: 2, Role: "assistant", Content: "SIDEHIT step b", IsSidechain: true},
		{Ordinal: 3, Role: "assistant", Content: "main MAINHIT answer"},
	})
	side, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "SIDEHIT", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent sidechain")
	require.Len(t, side.Matches, 2, "sidechain matches")
	for _, m := range side.Matches {
		assert.Equal(t, [2]int{1, 2}, m.OrdinalRange, "sidechain run range")
		assert.True(t, m.Subordinate, "sidechain run is subordinate")
		assert.True(t, m.Sidechain, "anchor sidechain flag")
		assert.Empty(t, m.Relationship, "no session lineage")
	}
	main, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "MAINHIT", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent main")
	require.Len(t, main.Matches, 1, "main matches")
	m := main.Matches[0]
	assert.Equal(t, [2]int{3, 3}, m.OrdinalRange,
		"sidechain flip bounds the top-level run")
	assert.False(t, m.Subordinate, "top-level run")
	assert.False(t, m.Sidechain, "top-level anchor")
}

// TestSearchContentSubstringSubagentLineage pins session-level lineage on
// lexical rows: a match inside a subagent session is Subordinate with
// Relationship and ParentSessionID populated from the sessions join.
func TestSearchContentSubstringSubagentLineage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "parent", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	seedUnitSession(t, d, "child", func(s *db.Session) {
		s.ParentSessionID = coretest.Ptr("parent")
		s.RelationshipType = "subagent"
	}, []db.Message{
		{Ordinal: 0, Role: "user", Content: "subagent prompt"},
		{Ordinal: 1, Role: "assistant", Content: "SUBHIT answer"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "SUBHIT", Mode: "substring",
		Sources: []string{"messages"}, IncludeChildren: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches")
	m := got.Matches[0]
	assert.Equal(t, [2]int{1, 1}, m.OrdinalRange, "single-member run")
	assert.True(t, m.Subordinate, "subagent session is subordinate")
	assert.Equal(t, "subagent", m.Relationship, "Relationship")
	assert.Equal(t, "parent", m.ParentSessionID, "ParentSessionID")
	assert.False(t, m.Sidechain, "anchor not sidechain")
}

// TestSearchContentToolDerivedRunRange pins derivation for tool_input and
// canonical tool_result rows: the anchor is the tool call's message row, so
// both locations carry the enclosing run's range while the wire Role stays
// the hard-coded "assistant".
func TestSearchContentToolDerivedRunRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "tool1", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the question"},
		{
			Ordinal: 1, Role: "assistant", Content: "running the tool",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
				InputJSON:     `{"command":"TOOLHIT"}`,
				ResultContent: "output RESHIT data",
			}},
		},
		{Ordinal: 2, Role: "assistant", Content: "continuing the answer"},
		{Ordinal: 3, Role: "user", Content: "thanks"},
	})
	in, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "TOOLHIT", Mode: "substring",
		Sources: []string{"tool_input"}, Limit: 50,
	})
	require.NoError(t, err, "tool_input search")
	require.Len(t, in.Matches, 1, "tool_input matches")
	assert.Equal(t, "assistant", in.Matches[0].Role, "wire role stays assistant")
	assert.Equal(t, 1, in.Matches[0].Ordinal, "anchor ordinal")
	assert.Equal(t, [2]int{1, 2}, in.Matches[0].OrdinalRange,
		"tool_input anchor classified from the real message row")

	res, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "RESHIT", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "tool_result search")
	require.Len(t, res.Matches, 1, "tool_result matches")
	assert.Equal(t, [2]int{1, 2}, res.Matches[0].OrdinalRange,
		"canonical tool_result anchor classified from the real message row")
}

// TestSearchContentToolAnchorUsesRealRowRole pins the role-sensitive anchor
// classification: a tool call hanging off a user-role message keeps the
// hard-coded "assistant" wire role, but derivation must classify the anchor
// by the REAL row's role — an embeddable user row is its own unit, never an
// assistant run member.
func TestSearchContentToolAnchorUsesRealRowRole(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "toolu", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "prompt"},
		{
			Ordinal: 1, Role: "user", Content: "user-attached call",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tuu",
				InputJSON: `{"command":"UHIT"}`,
			}},
		},
		{Ordinal: 2, Role: "assistant", Content: "assistant reply"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "UHIT", Mode: "substring",
		Sources: []string{"tool_input"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches")
	m := got.Matches[0]
	assert.Equal(t, "assistant", m.Role, "wire role stays assistant")
	assert.Equal(t, [2]int{1, 1}, m.OrdinalRange,
		"user-role anchor row is its own unit")
}

// TestSearchContentToolResultEventsDerived pins the events branches: an
// orphaned event (no message row at its ordinal) still returns its match
// (row cardinality must not change) with the [o, o] fallback and session
// lineage, while an event whose message row sits inside a run gets the run's
// range via the post-scan anchor lookup.
func TestSearchContentToolResultEventsDerived(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "boss", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "evorph", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.ParentSessionID = coretest.Ptr("boss")
		s.RelationshipType = "subagent"
	})
	_, err := d.Writer().Exec(t.Context(), `INSERT INTO tool_result_events
		(session_id, tool_call_message_ordinal, tool_use_id, source, status,
		 content, content_length, timestamp, event_index)
		VALUES ('evorph', 7, 'tux', 'stdout', 'success',
		 'ORPHHIT event content', 21, '2026-05-20T12:00:00Z', 0),
		 ('boss', 7, 'top-orphan', 'stdout', 'success',
		 'TOPORPH', 7, '2026-05-20T12:00:00Z', 0)`)
	require.NoError(t, err, "insert orphan event")

	seedUnitSession(t, d, "evrun", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the question"},
		{
			Ordinal: 1, Role: "assistant", Content: "running",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tu1",
				InputJSON: `{"command":"x"}`,
				ResultEvents: []db.ToolResultEvent{{
					ToolUseID: "tu1", Source: "stdout", Status: "success",
					Content: "EVHIT streamed output", EventIndex: 0,
				}},
			}},
		},
		{Ordinal: 2, Role: "assistant", Content: "wrapping up"},
	})

	orph, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "ORPHHIT", Mode: "substring",
		Sources: []string{"tool_result"}, IncludeChildren: true, Limit: 50,
	})
	require.NoError(t, err, "orphan search")
	require.Len(t, orph.Matches, 1, "orphaned event row must not be dropped")
	m := orph.Matches[0]
	assert.Empty(t, m.ToolName, "orphaned event has no tool")
	assert.Equal(t, 7, m.Ordinal, "event ordinal")
	assert.Equal(t, [2]int{7, 7}, m.OrdinalRange, "missing anchor falls back to [o, o]")
	assert.False(t, m.Sidechain, "missing anchor has no sidechain flag")
	assert.True(t, m.Subordinate, "session lineage still applies")
	assert.Equal(t, "subagent", m.Relationship, "Relationship from sessions join")
	assert.Equal(t, "boss", m.ParentSessionID, "ParentSessionID from sessions join")

	for _, mode := range []string{"substring", "regex"} {
		page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "ORPHHIT", Mode: mode, Scope: "subordinate", Sources: []string{"tool_result"}, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		assert.Equal(t, "evorph", page.Matches[0].SessionID)
		page, err = d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "TOPORPH", Mode: mode, Scope: "top", Sources: []string{"tool_result"}, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		assert.Equal(t, "boss", page.Matches[0].SessionID)
	}

	ev, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "EVHIT", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "event search")
	require.Len(t, ev.Matches, 1, "event matches")
	assert.Equal(t, "Bash", ev.Matches[0].ToolName)
	assert.Equal(t, 1, ev.Matches[0].Ordinal, "anchor ordinal")
	assert.Equal(t, [2]int{1, 2}, ev.Matches[0].OrdinalRange,
		"event with a message row inside a run gets the run's range")
}

// TestSearchContentRegexDerivedRange spot-checks that regex mode routes
// through the shared derivation pass.
func TestSearchContentRegexDerivedRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "rx1", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the question"},
		{Ordinal: 1, Role: "assistant", Content: "RXHIT alpha"},
		{Ordinal: 2, Role: "assistant", Content: "RXHIT beta"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `RXHIT [a-z]+`, Mode: "regex",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent regex")
	require.Len(t, got.Matches, 2, "regex matches")
	for _, m := range got.Matches {
		assert.Equal(t, [2]int{1, 2}, m.OrdinalRange, "derived run range")
	}
}

// TestSearchContentFTSDerivedRange spot-checks that fts mode routes through
// the shared derivation pass.
func TestSearchContentFTSDerivedRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("fts5 not available")
	}
	seedUnitSession(t, d, "fx1", nil, []db.Message{
		{Ordinal: 0, Role: "user", Content: "the question"},
		{Ordinal: 1, Role: "assistant", Content: "ftshit alpha step"},
		{Ordinal: 2, Role: "assistant", Content: "ftshit beta step"},
	})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "ftshit", Mode: "fts",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent fts")
	require.Len(t, got.Matches, 2, "fts matches")
	for _, m := range got.Matches {
		assert.Equal(t, [2]int{1, 2}, m.OrdinalRange, "derived run range")
		assert.False(t, m.Subordinate, "top-level run")
	}
}

func TestSearchContentExcludeSessionIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.SeedSearchSession(t, d.DB, "keep", "proj", [][2]string{
		{"user", "needle in keep"},
		{"assistant", "ok"},
	})
	coretest.SeedSearchSession(t, d.DB, "drop", "proj", [][2]string{
		{"user", "needle in drop"},
		{"assistant", "ok"},
	})

	all, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "needle", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err)
	require.Len(t, all.Matches, 2)

	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "needle", Mode: "substring",
		Sources: []string{"messages"}, Limit: 1,
		ExcludeSessionIDs: []string{"drop", " drop "},
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1, "excluded id must not consume the page")
	assert.Equal(t, "keep", got.Matches[0].SessionID)
}

func TestContentScanDeadlineReleasesActiveReader(t *testing.T) {
	d := testDB(t)
	msgs := make([][2]string, 200)
	for i := range msgs {
		msgs[i] = [2]string{"user", "needle"}
	}
	coretest.SeedSearchSession(t, d.DB, "s1", "project", msgs)
	d.RawReader().SetMaxIdleConns(0)
	d.RawReader().SetMaxOpenConns(1)
	d.RawReader().SetMaxIdleConns(1)
	previous := contentScanTimeout
	contentScanTimeout = time.Second
	t.Cleanup(func() { contentScanTimeout = previous })
	entered := make(chan struct{})
	started := sync.OnceFunc(func() { close(entered) })
	releaseScan := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseScan) })
	defer unblock()
	conn, err := d.Reader().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		return raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("julianday", func(string) float64 {
			started()
			<-releaseScan
			return 0
		}, false)
	}))
	require.NoError(t, conn.Close())
	done := make(chan error, 1)
	go func() {
		_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Mode: "substring", Pattern: "needle", Sources: []string{"messages"}, IncludeOneShot: true})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		require.FailNow(t, "search returned before reaching the reader", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "search did not reach the reader")
	}
	assert.Positive(t, d.RawReader().Stats().InUse)
	select {
	case err := <-done:
		require.FailNow(t, "search returned before its deadline", "%v", err)
	case <-time.After(2 * time.Second):
		unblock()
	}
	require.ErrorIs(t, <-done, context.DeadlineExceeded)
	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err = d.RawReader().Conn(waitCtx)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	assert.Zero(t, d.RawReader().Stats().InUse)
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for range db.ContentScanSlots {
		release, ok := d.ContentScans.TryAcquire(db.ContentScanSlots)
		require.True(t, ok)
		releases = append(releases, release)
	}
}

func TestTermsAcrossAttachedText(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "attached", "proj")
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "attached", Role: "user", Content: "review @notes.txt"},
		db.Message{SessionID: "attached", Ordinal: 1, Role: "tool", Content: "quartz", SourceSubtype: "tool_result"},
		db.Message{SessionID: "attached", Ordinal: 2, Role: "assistant", Content: "approved"})
	got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "quartz approved", Mode: "terms", Scope: "all", Limit: 50, IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, [2]int{0, 2}, got.Matches[0].OrdinalRange)
}

func TestSearchStandaloneSources(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "attached", "proj")
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "attached", Role: "tool", Content: "quartz file", SourceSubtype: "tool_result"},
		db.Message{SessionID: "attached", Ordinal: 1, Role: "assistant", Content: "quartz output", SourceSubtype: "tool_result"})
	for _, mode := range []string{"substring", "regex", "literal"} {
		for _, tc := range []struct{ source, location, snippet string }{
			{"messages", "message", "file"},
			{"tool_result", "tool_result", "output"},
		} {
			t.Run(mode+"/"+tc.source, func(t *testing.T) {
				got, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
					Pattern: "quartz", Mode: mode, Sources: []string{tc.source}, IncludeOneShot: true,
				})
				require.NoError(t, err)
				require.Len(t, got.Matches, 1)
				assert.Equal(t, tc.location, got.Matches[0].Location)
				assert.Contains(t, got.Matches[0].Snippet, tc.snippet)
			})
		}
	}
}

func TestSearchContentSubstringFoldCycle(t *testing.T) {
	d := testDB(t)
	seedUnitSession(t, d, "demo", nil, []db.Message{{Role: "user", Content: "ΦΩΣ STRASSE"}})
	for _, session := range []string{"", "demo"} {
		for _, pattern := range []string{"ϕως", "ſtrasse"} {
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: pattern, SessionID: session})
			require.NoError(t, err)
			assert.Len(t, page.Matches, 1, "pattern %q, session %q", pattern, session)
		}
	}
}

func TestSearchContentSubstringUnicodeCase(t *testing.T) {
	d := testDB(t)
	seedUnitSession(t, d, "demo", nil, []db.Message{{Role: "user", Content: "Привет Ärger HELLO ΚΟΣΜΟΣ ΛΌΓΟΣ IŞIK"}})
	for _, pattern := range []string{"привет", "ärger", "hello", "κοσμος", "λόγος"} {
		page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: pattern})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 1, pattern)
	}
	page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "ışık", SessionID: "demo"})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}

func TestSubstringContainsPredicateSQLite(t *testing.T) {
	d := testDB(t)
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	positive := substringContainsPredicate(b, "input", "CAFÉ")
	negative := substringContainsPredicate(b, "result", "CAFÉ")
	var found, absent bool
	err := d.Reader().QueryRowContext(t.Context(), "SELECT "+positive+", NOT "+negative+" FROM (SELECT NULL AS input, NULL AS result)", b.Args()...).Scan(&found, &absent)
	require.NoError(t, err)
	assert.False(t, found)
	assert.True(t, absent)

	b = db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	predicate := substringContainsPredicate(b, "body", "数据istanbul")
	err = d.Reader().QueryRowContext(t.Context(), "SELECT "+predicate+" FROM (SELECT '数据İstanbul' AS body)", b.Args()...).Scan(&found)
	require.NoError(t, err)
	assert.False(t, found)
	b = db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	predicate = termsContainsPredicate(b, "body", "数据istanbul")
	err = d.Reader().QueryRowContext(t.Context(), "SELECT "+predicate+" FROM (SELECT '数据İstanbul' AS body)", b.Args()...).Scan(&found)
	require.NoError(t, err)
	assert.True(t, found)
}

func TestSearchContentDeduplicatesMultiFilePatchRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const needle = "unique_patch_needle_987654"
	const evNeedle = "unique_patch_event_needle_654321"
	patchInput := `{"patchText":"*** Begin Patch\n*** Update File: file1.go\n+` + needle + `\n*** Update File: file2.go\n+plain\n*** Update File: file3.go\n+plain\n*** End Patch"}`
	calls := []db.ToolCall{
		{ToolUseID: "patch-call", ToolName: "patch", Category: "Edit", FilePath: "file1.go", InputJSON: patchInput, ResultContent: "ok " + needle, CallIndex: 0},
		{ToolUseID: "patch-call", ToolName: "patch", Category: "Edit", FilePath: "file2.go", InputJSON: patchInput, ResultContent: "ok " + needle, CallIndex: 1},
		{ToolUseID: "patch-call", ToolName: "patch", Category: "Edit", FilePath: "file3.go", InputJSON: patchInput, ResultContent: "ok " + needle, CallIndex: 2},
	}
	evCalls := []db.ToolCall{
		{
			ToolUseID: "patch-ev", ToolName: "patch", Category: "Edit", FilePath: "a.go", InputJSON: patchInput, CallIndex: 0,
			ResultEvents: []db.ToolResultEvent{{ToolUseID: "patch-ev", Source: "tool_result", Status: "completed", Content: "ev " + evNeedle}},
		},
		{
			ToolUseID: "patch-ev", ToolName: "patch", Category: "Edit", FilePath: "b.go", InputJSON: patchInput, CallIndex: 1,
			ResultEvents: []db.ToolResultEvent{{ToolUseID: "patch-ev", Source: "tool_result", Status: "completed", Content: "ev " + evNeedle}},
		},
		{
			ToolUseID: "patch-ev", ToolName: "patch", Category: "Edit", FilePath: "c.go", InputJSON: patchInput, CallIndex: 2,
			ResultEvents: []db.ToolResultEvent{{ToolUseID: "patch-ev", Source: "tool_result", Status: "completed", Content: "ev " + evNeedle}},
		},
	}
	seedUnitSession(t, d, "patch-search", nil, []db.Message{
		{Ordinal: 0, Role: "assistant", Content: "[Patch]", HasToolUse: true, ToolCalls: calls},
		{Ordinal: 1, Role: "assistant", Content: "[Patch]", HasToolUse: true, ToolCalls: evCalls},
	})

	for _, mode := range []string{"substring", "literal", "regex"} {
		t.Run("tool_input/"+mode, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: needle, Mode: mode, Sources: []string{"tool_input"}, IncludeOneShot: true,
			})
			require.NoError(t, err)
			// One match per distinct patch message (ordinal 0 and ordinal 1), not 3 per message.
			require.Len(t, page.Matches, 2, "expanded patch rows should return one match per patch call in %s mode", mode)
		})
		t.Run("tool_result_legacy/"+mode, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: needle, Mode: mode, Sources: []string{"tool_result"}, IncludeOneShot: true,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1, "expanded patch legacy results should return one match in %s mode", mode)
		})
		t.Run("tool_result_events/"+mode, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: evNeedle, Mode: mode, Sources: []string{"tool_result"}, IncludeOneShot: true,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1, "expanded patch result events should return one match in %s mode", mode)
		})
	}

	// File-operation search still attributes the match to the exact touched file.
	page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: needle, Mode: "substring", Operation: "write", Sources: []string{"tool_input"}, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "file1.go", page.Matches[0].FilePath)
}

func TestSearchContentMasksANSIColoredJSONCredentials(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const (
		ghPat  = "ghp_" + "8Hk3Wn7Dz4Rp2Vx9Mb6Tj0Qc5Lm1Yp8Bv4Hg"
		apiVal = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
		cliTok = "tK9mN4pQ7xR2vL8sB5cW3yZ6aD1eF0gH"
	)
	inputJSON := `{"output":"\u001b[31m` + ghPat + `\u001b[0m","api_key":"\u001b[32m` + apiVal + `\u001b[0m","cmd":"deploy push --token \"` + cliTok + `\""}`
	seedUnitSession(t, d, "ansi-json", nil, []db.Message{{
		Ordinal: 0, Role: "assistant", Content: "[Bash]", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "ansi-call", ToolName: "Bash", Category: "Bash",
			InputJSON: inputJSON, CallIndex: 0,
		}},
	}})

	cases := []struct {
		name      string
		query     string
		wantMask  string
		forbidRaw string
	}{
		{
			name:      "ansi_github_pat",
			query:     ghPat[6:16],
			wantMask:  "ghp_…v4Hg",
			forbidRaw: ghPat[4:14],
		},
		{
			name:      "ansi_json_api_key",
			query:     apiVal[4:14],
			wantMask:  "…" + apiVal[len(apiVal)-4:],
			forbidRaw: apiVal[:10],
		},
		{
			name:      "escaped_quoted_cli_token",
			query:     cliTok[4:14],
			wantMask:  "…" + cliTok[len(cliTok)-4:],
			forbidRaw: cliTok[:10],
		},
	}

	for _, tc := range cases {
		for _, mode := range []string{"substring", "literal", "regex"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
					Pattern: tc.query, Mode: mode, Sources: []string{"tool_input"}, IncludeOneShot: true,
				})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				snip := page.Matches[0].Snippet
				assert.Contains(t, snip, tc.wantMask, "%s/%s snippet did not contain expected mask", tc.name, mode)
				assert.NotContains(t, snip, tc.forbidRaw, "%s/%s snippet leaked raw credential fragment", tc.name, mode)
			})
		}
	}

	// Storage sanitization strips raw ESC (\x1b), leaving "[31m" in stored text.
	// Verify every SQLite search mode still masks raw ANSI-colored credentials.
	const rawAWS = "AKIA9X8W7V6U5T4S3R2Q"
	sanitizedMsg := db.Message{
		Ordinal: 0, Role: "user",
		Content: "deploy marker_esc_sgr \x1b[31m" + rawAWS + "\x1b[0m failed",
	}
	db.SanitizeMessage(&sanitizedMsg)
	require.Contains(t, sanitizedMsg.Content, "[31m"+rawAWS+"[0m")
	seedUnitSession(t, d, "ansi-esc-stripped", nil, []db.Message{sanitizedMsg})

	for _, mode := range []string{"substring", "literal", "regex", "terms", "fts"} {
		t.Run("esc_stripped_sgr/"+mode, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: "marker_esc_sgr", Mode: mode, IncludeOneShot: true,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			snip := page.Matches[0].Snippet
			assert.Contains(t, snip, "AKIA…3R2Q", "mode %s must mask ESC-stripped SGR credential", mode)
			assert.NotContains(t, snip, rawAWS[4:16], "mode %s leaked ESC-stripped SGR credential", mode)
		})
	}
}
