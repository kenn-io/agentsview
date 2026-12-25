package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSystemPrefixed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		role    string
		want    bool
	}{
		{"plain user message", "fix the build", "user", false},
		{"continued-session prefix", SystemMsgPrefixes[0] + " from a prior run", "user", true},
		{"task-notification prefix", "<task-notification>done</task-notification>", "user", true},
		{"system-reminder only", "<system-reminder>remember</system-reminder>", "user", true},
		{"consecutive reminders only", "<system-reminder>a</system-reminder><system-reminder>b</system-reminder>", "user", true},
		{"reminder then task notification", "<system-reminder>remember</system-reminder><task-notification>done</task-notification>", "user", true},
		{"reminder then goal context", "<system-reminder>remember</system-reminder><goal_context>state</goal_context>", "user", true},
		{"system-reminder plus prompt", "<system-reminder>remember</system-reminder>\n\nreal prompt", "user", false},
		{"malformed reminder stays user content", "<system-reminder>remember", "user", false},
		{"leading whitespace then prefix", "\n\t  <command-name>/foo", "user", true},
		{"bom then prefix", "\uFEFF<command-message>x", "user", true},
		{"legacy goal context prefix", "\n\t<goal_context>state</goal_context>", "user", true},
		{"codex internal goal context prefix", `<codex_internal_context source="goal">state`, "user", true},
		{"codex goal context with attr before source", `<codex_internal_context foo="bar" source="goal">state`, "user", true},
		{"codex goal context with attr after source", `<codex_internal_context source="goal" foo="bar">state`, "user", true},
		{"codex non-goal internal context", `<codex_internal_context source="other">state`, "user", false},
		{"codex data-source attr is not goal", `<codex_internal_context data-source="goal">state`, "user", false},
		{"assistant role is never system-prefixed", SystemMsgPrefixes[0], "assistant", false},
		{"prefix mid-content does not match", "see <task-notification> later", "user", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsSystemPrefixed(tc.content, tc.role))
		})
	}
	assert.NotContains(t, SystemMsgPrefixes, "<task-notification-status>")
}

func TestIsGoalContextPrefixed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		role    string
		want    bool
	}{
		{"legacy wrapper", "<goal_context>state</goal_context>", "user", true},
		{"legacy wrapper with whitespace", "\n\t<goal_context>state", "user", true},
		{"current wrapper", `<codex_internal_context source="goal">state`, "user", true},
		{"current wrapper with extra attrs", `<codex_internal_context foo="bar" source="goal">state`, "user", true},
		{"current wrapper with attrs after source", `<codex_internal_context source="goal" foo="bar">state`, "user", true},
		{"current wrapper with newline before source", "<codex_internal_context\nsource=\"goal\">state", "user", true},
		{"non goal internal context", `<codex_internal_context source="other">state`, "user", false},
		{"data-source attr is not goal", `<codex_internal_context data-source="goal">state`, "user", false},
		{"missing closing tag delimiter", `<codex_internal_context source="goal" state`, "user", false},
		{"non goal prefix", "This session is being continued from a previous run", "user", false},
		{"assistant role ignored", "<goal_context>state</goal_context>", "assistant", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsGoalContextPrefixed(tc.content, tc.role))
		})
	}
}

func TestSystemPrefixSQL(t *testing.T) {
	t.Parallel()
	postgresSQL := PostgresSystemPrefixSQL("content", "role")
	assert.Contains(t, postgresSQL, "POSITION('</system-reminder>' IN")
	assert.Contains(t, postgresSQL, "WITH RECURSIVE reminder_remainder")
	assert.NotContains(t, postgresSQL, "instr(")

	d := testDB(t)
	rows, err := d.getReader().QueryContext(t.Context(), `
		WITH candidates(label, role, content) AS (
			VALUES
				('normal', 'user', 'regular message'),
				('assistant-goal', 'assistant', '<codex_internal_context source="goal">state'),
				('legacy-goal', 'user', '<goal_context>state</goal_context>'),
				('current-goal', 'user', '<codex_internal_context source="goal">state'),
				('attr-before-source', 'user', '<codex_internal_context foo="bar" source="goal">state'),
				('attr-after-source', 'user', '<codex_internal_context source="goal" foo="bar">state'),
				('newline-before-source', 'user', '<codex_internal_context
source="goal">state'),
				('self-closing-goal', 'user', '<codex_internal_context source="goal"/>state'),
				('non-goal-internal', 'user', '<codex_internal_context source="other">state'),
				('data-source', 'user', '<codex_internal_context data-source="goal">state'),
				('missing-close', 'user', '<codex_internal_context source="goal" state'),
				('reminder-only', 'user', '<system-reminder>remember</system-reminder>'),
				('reminder-plus-prompt', 'user', '<system-reminder>remember</system-reminder>

real prompt'),
				('reminder-reminder-only', 'user', '<system-reminder>a</system-reminder><system-reminder>b</system-reminder>'),
				('reminder-task', 'user', '<system-reminder>remember</system-reminder><task-notification>done</task-notification>'),
				('reminder-goal', 'user', '<system-reminder>remember</system-reminder><goal_context>state</goal_context>'),
				('reminder-ordinary', 'user', '<system-reminder>remember</system-reminder>real prompt'),
				('reminder-malformed', 'user', '<system-reminder>remember')
		)
		SELECT label FROM candidates
		WHERE `+SystemPrefixSQL("content", "role")+`
		ORDER BY label`)
	require.NoError(t, err)
	defer rows.Close()

	var got []string
	for rows.Next() {
		var label string
		require.NoError(t, rows.Scan(&label))
		got = append(got, label)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{
		"assistant-goal",
		"data-source",
		"missing-close",
		"non-goal-internal",
		"normal",
		"reminder-malformed",
		"reminder-ordinary",
		"reminder-plus-prompt",
	}, got)
}

func TestHasFTSColumnFilter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"empty", "", false},
		{"words", "alpha beta", false},
		{"phrase", `"alpha beta"`, false},
		{"quoted colon", `"content:alpha"`, false},
		{"escaped quote before colon", `"alpha"":beta"`, false},
		{"escaped quotes around colon", `"alpha"":""beta"`, false},
		{"or expression", `"alpha beta" OR absent`, false},
		{"and expression", `"alpha beta" AND gamma`, false},
		{"not expression", `"alpha beta" NOT absent`, false},
		{"column", `content:alpha`, true},
		{"column after phrase", `"alpha" AND content:alpha`, true},
		{"column before phrase", `rendered:"alpha beta"`, true},
		{"column set", `{content rendered}:alpha`, true},
		{"column after escaped quote", `"alpha""beta" AND content:gamma`, true},
		{"empty phrase then colon", `"":alpha`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, hasFTSColumnFilter(tc.query))
		})
	}
}

func TestSearchRenderedTranscript(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "classified", "proj")
	insertMessages(t, d, Message{
		SessionID: "classified", Role: "assistant",
		Content:      "alpha [Thinking] consider options [/Thinking] beta [Bash: go test ./widget] gamma delta",
		DialogueText: new("alpha beta gamma delta"),
	})
	insertSession(t, d, "legacy", "proj")
	insertMessages(t, d, Message{
		SessionID: "legacy", Role: "user", Content: "legacy phrase",
	})
	for _, tc := range []struct {
		query   string
		id      string
		snippet string
	}{
		{`"alpha beta"`, "", ""},
		{`"alpha beta" OR absent`, "", ""},
		{`"alpha beta" NOT absent`, "", ""},
		{`"alpha" NOT "alpha beta"`, "classified", "<mark>alpha</mark>"},
		{`"alpha beta" AND gamma`, "", ""},
		{`alpha`, "classified", "<mark>alpha</mark>"},
		{`"alpha" AND content:alpha`, "classified", "<mark>alpha</mark>"},
		{`"go test"`, "classified", "[Bash: <mark>go test</mark> ./widget]"},
		{`"gamma delta"`, "classified", "<mark>gamma delta</mark>"},
		{`"gamma delta" AND alpha`, "classified", "<mark>gamma delta</mark>"},
		{`"legacy phrase"`, "legacy", "<mark>legacy phrase</mark>"},
		{`"legacy phrase" OR absent`, "legacy", "<mark>legacy phrase</mark>"},
		{`"legacy phrase" NOT absent`, "legacy", "<mark>legacy phrase</mark>"},
		{`"legacy phrase" AND content:legacy`, "legacy", "<mark>legacy phrase</mark>"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			page, err := d.Search(t.Context(), SearchFilter{Query: tc.query, Project: "proj"})
			require.NoError(t, err)
			if tc.id == "" {
				assert.Empty(t, page.Results)
				return
			}
			require.Len(t, page.Results, 1)
			assert.Equal(t, tc.id, page.Results[0].SessionID)
			assert.Contains(t, page.Results[0].Snippet, tc.snippet)
			if tc.id == "classified" && tc.query != `"alpha" AND content:alpha` {
				assert.Contains(t, page.Results[0].Snippet, "[Thinking]")
			}
		})
	}
	_, err := d.getWriter().Exec(t.Context(), "UPDATE sessions SET display_name = 'alpha beta' WHERE id = 'classified'")
	require.NoError(t, err)
	page, err := d.Search(t.Context(), SearchFilter{Query: `"alpha beta"`, Project: "proj"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "classified", page.Results[0].SessionID)
	assert.Equal(t, -1, page.Results[0].Ordinal, "dialogue-only phrases must leave the name match visible")
}

func TestSearch(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)

	// Session s1: older ended_at, agent "claude"
	insertSession(t, d, "s1", "proj-a",
		func(s *Session) {
			s.Agent = "claude"
			s.FirstMessage = new("alpha beta gamma")
			s.StartedAt = new("2024-01-01T10:00:00Z")
			s.EndedAt = new("2024-01-01T11:00:00Z")
		},
	)
	// Session s2: newer ended_at, agent "codex"
	insertSession(t, d, "s2", "proj-b",
		func(s *Session) {
			s.Agent = "codex"
			s.FirstMessage = new("alpha delta epsilon")
			s.StartedAt = new("2024-01-02T10:00:00Z")
			s.EndedAt = new("2024-01-02T11:00:00Z")
		},
	)
	// Session s3: system messages only — should be excluded
	insertSession(t, d, "s3", "proj-c",
		func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-01-03T10:00:00Z")
			s.EndedAt = new("2024-01-03T11:00:00Z")
		},
	)

	// s1: two messages both containing "alpha" — should collapse to 1 result
	insertMessages(t, d,
		userMsg("s1", 0, "alpha beta gamma"),
		asstMsg("s1", 1, "alpha zeta unique-s1-1"),
	)
	// s2: one matching message
	insertMessages(t, d,
		userMsg("s2", 0, "alpha delta epsilon"),
	)
	// s3: system message — must be excluded
	sysMsg := userMsg("s3", 0, "alpha system hidden")
	sysMsg.IsSystem = true
	insertMessages(t, d, sysMsg)

	// Session s-sysonly-dn: only session_name matches, system messages only.
	insertSession(t, d, "s-sysonly-dn", "proj-sysonly",
		func(s *Session) {
			s.Agent = "claude"
			s.SessionName = new("sysonlydnterm unique display")
			s.FirstMessage = new("no match here")
			s.StartedAt = new("2024-01-04T10:00:00Z")
			s.EndedAt = new("2024-01-04T11:00:00Z")
		},
	)
	sysonlyDN := userMsg("s-sysonly-dn", 0, "irrelevant content")
	sysonlyDN.IsSystem = true
	insertMessages(t, d, sysonlyDN)

	// Session s-sysonly-fm: only first_message matches, system messages only.
	insertSession(t, d, "s-sysonly-fm", "proj-sysonly",
		func(s *Session) {
			s.Agent = "claude"
			s.FirstMessage = new("sysonlyfmterm unique first")
			s.StartedAt = new("2024-01-05T10:00:00Z")
			s.EndedAt = new("2024-01-05T11:00:00Z")
		},
	)
	sysonlyFM := userMsg("s-sysonly-fm", 0, "irrelevant content")
	sysonlyFM.IsSystem = true
	insertMessages(t, d, sysonlyFM)

	// Session s-prefixonly: only prefix-detected system messages (is_system=false).
	// Name branch must exclude this session since it has no visible messages.
	insertSession(t, d, "s-prefixonly", "proj-prefixonly",
		func(s *Session) {
			s.Agent = "claude"
			s.SessionName = new("prefixonlydnterm unique display")
			s.StartedAt = new("2024-01-06T10:00:00Z")
			s.EndedAt = new("2024-01-06T11:00:00Z")
		},
	)
	insertMessages(t, d, userMsg("s-prefixonly", 0,
		"This session is being continued from a previous conversation"))

	// Session s-reminderonly: only system-reminder prefix content (is_system=false).
	// Search fallback must exclude it the same way as other prefix-only sessions.
	insertSession(t, d, "s-reminderonly", "proj-prefixonly",
		func(s *Session) {
			s.Agent = "claude"
			s.SessionName = new("reminderonlydnterm unique display")
			s.StartedAt = new("2024-01-07T10:00:00Z")
			s.EndedAt = new("2024-01-07T11:00:00Z")
		},
	)
	insertMessages(t, d, userMsg("s-reminderonly", 0,
		"<system-reminder>remember this</system-reminder>"))

	insertSession(t, d, "s-reminderprompt", "proj-prefixonly",
		func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-01-08T10:00:00Z")
			s.EndedAt = new("2024-01-08T11:00:00Z")
		},
	)
	insertMessages(t, d, userMsg("s-reminderprompt", 0,
		"<system-reminder>remember this</system-reminder>\n\nreminderpromptterm real prompt"))

	t.Run("deduplication: two messages in same session → one result", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Limit: 10,
		})
		require.NoError(t, err, "Search")
		// s1 and s2 each have alpha matches; s3 is excluded (system msg)
		assert.Len(t, page.Results, 2, "one per session")
	})

	t.Run("agent field populated from sessions join", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha beta", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.NotEmpty(t, page.Results, "expected at least one result")
		assert.NotEmpty(t, page.Results[0].Agent, "Agent field empty")
		assert.Equal(t, "claude", page.Results[0].Agent, "Agent")
	})

	t.Run("session_ended_at populated from COALESCE(ended_at, started_at)", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha beta", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.NotEmpty(t, page.Results, "expected at least one result")
		assert.NotEmpty(t, page.Results[0].SessionEndedAt, "SessionEndedAt")
	})

	t.Run("sort recency: newer session appears first", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Limit: 10, Sort: "recency",
		})
		require.NoError(t, err, "Search")
		require.GreaterOrEqual(t, len(page.Results), 2, "want >= 2 results")
		// s2 has ended_at 2024-01-02, s1 has 2024-01-01 — s2 must be first
		assert.Equal(t, "s2", page.Results[0].SessionID, "recency sort: first result")
	})

	t.Run("system messages excluded from results", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "system hidden", Limit: 10,
		})
		require.NoError(t, err, "Search")
		assert.Empty(t, page.Results, "system-only session results")
	})

	t.Run("name branch excludes system-only sessions via session_name", func(t *testing.T) {
		// s-sysonly-dn has session_name matching "sysonlydnterm" but only
		// system messages. The EXISTS guard must prevent it from appearing.
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "sysonlydnterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		assert.Empty(t, page.Results,
			"system-only session via session_name")
	})

	t.Run("name branch excludes system-only sessions via first_message", func(t *testing.T) {
		// s-sysonly-fm has first_message matching "sysonlyfmterm" but only
		// system messages. The EXISTS guard must prevent it from appearing.
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "sysonlyfmterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		assert.Empty(t, page.Results,
			"system-only session via first_message")
	})

	t.Run("name branch excludes prefix-only sessions", func(t *testing.T) {
		// s-prefixonly has session_name matching "prefixonlydnterm" but only
		// prefix-detected system messages (is_system=false). The EXISTS guard
		// with prefix exclusion must prevent it from appearing.
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "prefixonlydnterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		assert.Empty(t, page.Results, "prefix-only session")
	})

	t.Run("name branch excludes system-reminder-only sessions", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "reminderonlydnterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		assert.Empty(t, page.Results, "system-reminder-only session")
	})

	t.Run("content branch keeps reminder-prefixed real prompts", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "reminderpromptterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.Len(t, page.Results, 1)
		assert.Equal(t, "s-reminderprompt", page.Results[0].SessionID)
	})

	t.Run("invalid sort value defaults to relevance (SQL injection guard)", func(t *testing.T) {
		// Must not return an error or panic — just treats as relevance
		_, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Limit: 10, Sort: "'; DROP TABLE sessions; --",
		})
		assert.NoError(t, err, "invalid Sort caused error")
	})

	t.Run("pagination at session level", func(t *testing.T) {
		// Limit 1 should return 1 session with a NextCursor
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Limit: 1,
		})
		require.NoError(t, err, "Search")
		assert.Len(t, page.Results, 1, "limit=1 results")
		assert.NotZero(t, page.NextCursor, "NextCursor (more results exist)")
	})

	t.Run("multi-word FTS query matches session name via plain text", func(t *testing.T) {
		// s6: display_name contains two-word phrase; search with a multi-word
		// query that prepareFTSQuery would wrap in quotes ("unique phrase").
		// The name branch must strip those quotes before LIKE matching.
		insertSession(t, d, "s6", "proj-f", func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-01-06T10:00:00Z")
		})
		require.NoError(t, d.RenameSession(t.Context(), "s6", new("unique phrase session")),
			"RenameSession")
		insertMessages(t, d, userMsg("s6", 0, "no match here"))

		// Simulate prepareFTSQuery wrapping: multi-word queries get quoted.
		page, err := d.Search(t.Context(), SearchFilter{
			Query: `"unique phrase"`, Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.Len(t, page.Results, 1, "quoted query results")
		assert.Equal(t, "s6", page.Results[0].SessionID, "session")
		assert.Equal(t, -1, page.Results[0].Ordinal, "ordinal (name-only match)")
	})

	t.Run("session name match via display_name", func(t *testing.T) {
		// s4: display_name contains "uniquename", no messages match
		insertSession(t, d, "s4", "proj-d", func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-01-04T10:00:00Z")
		})
		require.NoError(t, d.RenameSession(t.Context(), "s4", new("my uniquename session")),
			"RenameSession")
		// message that does NOT contain "uniquename"
		insertMessages(t, d, userMsg("s4", 0, "hello world"))

		page, err := d.Search(t.Context(), SearchFilter{
			Query: "uniquename", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.Len(t, page.Results, 1)
		assert.Equal(t, "s4", page.Results[0].SessionID, "session")
		assert.Equal(t, -1, page.Results[0].Ordinal, "ordinal (name-only match)")
	})

	t.Run("name field populated on message-content match", func(t *testing.T) {
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.NotEmpty(t, page.Results, "expected results")
		// s1 and s2 have no display_name — name should fall back to first_message
		for _, r := range page.Results {
			assert.NotEmpty(t, r.Name, "result %q has empty Name", r.SessionID)
		}
	})

	t.Run("snippet shows matching field when display_name set but first_message matches", func(t *testing.T) {
		// s7: display_name is set to something else; only first_message matches
		insertSession(t, d, "s7", "proj-g", func(s *Session) {
			s.Agent = "claude"
			s.FirstMessage = new("firstmsgonlyterm present here")
			s.StartedAt = new("2024-01-07T10:00:00Z")
		})
		require.NoError(t, d.RenameSession(t.Context(), "s7", new("unrelated display name")),
			"RenameSession")
		// message that does NOT contain the search term
		insertMessages(t, d, userMsg("s7", 0, "no match content"))

		page, err := d.Search(t.Context(), SearchFilter{
			Query: "firstmsgonlyterm", Limit: 10,
		})
		require.NoError(t, err, "Search")
		require.Len(t, page.Results, 1)
		r := page.Results[0]
		assert.Equal(t, "s7", r.SessionID, "session")
		assert.Equal(t, -1, r.Ordinal, "ordinal (name-only match)")
		// Snippet must be the first_message (the matching field), not display_name
		assert.Equal(t, "firstmsgonlyterm present here", r.Snippet,
			"snippet should be first_message")
	})

	t.Run("no duplicate when session matches both name and content", func(t *testing.T) {
		// s5: display_name AND message content both contain "doublehit"
		insertSession(t, d, "s5", "proj-e", func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-01-05T10:00:00Z")
		})
		require.NoError(t, d.RenameSession(t.Context(), "s5", new("doublehit session")),
			"RenameSession")
		insertMessages(t, d, userMsg("s5", 0, "doublehit in message too"))

		page, err := d.Search(t.Context(), SearchFilter{
			Query: "doublehit", Limit: 10,
		})
		require.NoError(t, err, "Search")
		seen := map[string]int{}
		for _, r := range page.Results {
			seen[r.SessionID]++
		}
		assert.Equal(t, 1, seen["s5"], "s5 occurrences")
		// When matched by both, FTS branch wins — ordinal should not be -1
		for _, r := range page.Results {
			if r.SessionID == "s5" {
				assert.NotEqual(t, -1, r.Ordinal,
					"expected real ordinal (message match)")
			}
		}
	})
}

// TestSearchEmptyQueryGuard verifies that Search returns an empty page
// (not an error) when the query is an empty FTS phrase such as `""`,
// mirroring the guard already present in the PostgreSQL Search path.
func TestSearchEmptyQueryGuard(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "s1", "proj")
	insertMessages(t, d, userMsg("s1", 0, "hello world"))

	for _, q := range []string{"", `""`} {
		page, err := d.Search(t.Context(), SearchFilter{Query: q, Limit: 10})
		require.NoError(t, err, "Search(%q)", q)
		assert.Empty(t, page.Results, "Search(%q) results", q)
	}
}

func TestSearchSnippetsAfterPaginationAndRecencyMatchPosition(t *testing.T) {
	for _, index := range []struct {
		name, query, content, snippet string
	}{
		{"standard", "alpha", "alpha message", "<mark>alpha</mark> message"},
		{"cjk", `"アルファ"`, "アルファ message", "<mark>アルファ</mark> message"},
	} {
		t.Run(index.name, func(t *testing.T) {
			if index.name == "cjk" && !simpleFTSRuntimeConfig.available() {
				t.Skip("simple FTS5 runtime is not installed for this test process")
			}
			d := testDB(t)
			requireFTS(t, d)
			for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
				insertSession(t, d, id, "project-a")
				insertMessages(t, d, userMsg(id, 0, index.content))
			}
			d.rawReader().SetMaxOpenConns(1)
			conn, err := d.getReader().Conn(t.Context())
			require.NoError(t, err)
			// FTS5 loads snippet bodies through its external-content view. Instrument
			// that boundary so this checks which bodies snippets read, and the output.
			reads := map[string]int{}
			contentLowerCalls := 0
			require.NoError(t, conn.Raw(func(driverConn any) error {
				register := driverConn.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc
				if err := register("agentsview_fold_text", func(value string) string {
					if value == index.content {
						contentLowerCalls++
					}
					return strings.ToLower(value)
				}, false); err != nil {
					return err
				}
				return register("snippet_body", func(id, content string) string {
					reads[id]++
					return content
				}, false)
			}))
			require.NoError(t, conn.Close())
			_, err = d.getWriter().Exec(t.Context(), `
		DROP VIEW message_search_content;
		CREATE VIEW message_search_content AS
		SELECT id, session_id, snippet_body(session_id, content) AS rendered,
			snippet_body(session_id, COALESCE(dialogue_text, content)) AS content
		FROM messages`)
			require.NoError(t, err)
			for _, sort := range []string{"relevance", "recency"} {
				for _, tc := range []struct {
					cursor, wantNext        int
					wantIDs, wantSnippetIDs []string
				}{
					{0, 2, []string{"a", "b"}, []string{"a", "b", "c"}},
					{4, 0, []string{"e", "f"}, []string{"e", "f"}},
				} {
					t.Run(fmt.Sprintf("%s/offset-%d", sort, tc.cursor), func(t *testing.T) {
						clear(reads)
						contentLowerCalls = 0
						page, err := d.Search(t.Context(), SearchFilter{Query: index.query, Sort: sort, Cursor: tc.cursor, Limit: 2})
						require.NoError(t, err)
						if sort == "recency" {
							assert.Zero(t, contentLowerCalls)
						} else {
							assert.Positive(t, contentLowerCalls)
						}
						for _, id := range tc.wantSnippetIDs {
							assert.Positive(t, reads[id])
							delete(reads, id)
						}
						if index.name == "cjk" {
							// The index availability probe may read one other row.
							assert.LessOrEqual(t, len(reads), 1)
						} else {
							assert.Empty(t, reads)
						}
						assert.Equal(t, tc.wantNext, page.NextCursor)
						var ids []string
						for _, hit := range page.Results {
							ids = append(ids, hit.SessionID)
							assert.Equal(t, index.snippet, hit.Snippet)
						}
						assert.Equal(t, tc.wantIDs, ids)
					})
				}
			}
		})
	}
}

func TestSearchPagedSnippetOutput(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	for _, fixture := range []struct {
		id, project, date, content string
	}{
		{"a", "project-a", "2024-06-01T12:00:00Z", "alpha tail"},
		{"b", "project-b", "2024-06-02T12:00:00Z", "lead alpha"},
		{"c", "project-a", "2024-06-03T12:00:00Z", "other text"},
	} {
		insertSession(t, d, fixture.id, fixture.project, func(s *Session) {
			s.StartedAt = new(fixture.date)
			s.EndedAt = new(fixture.date)
			s.SessionName = new("alpha session")
		})
		insertMessages(t, d, userMsg(fixture.id, 0, fixture.content))
	}
	for _, tc := range []struct {
		name   string
		filter SearchFilter
		ids    []string
		snips  []string
	}{
		{"relevance", SearchFilter{Query: "alpha"}, []string{"a", "b", "c"}, []string{"<mark>alpha</mark> tail", "lead <mark>alpha</mark>", "alpha session"}},
		{"recency", SearchFilter{Query: "alpha", Sort: "recency"}, []string{"c", "b", "a"}, []string{"alpha session", "lead <mark>alpha</mark>", "<mark>alpha</mark> tail"}},
		{"several projects", SearchFilter{Query: "alpha", Sort: "recency", Project: "project-a,project-b"}, []string{"c", "b", "a"}, []string{"alpha session", "lead <mark>alpha</mark>", "<mark>alpha</mark> tail"}},
		{"project", SearchFilter{Query: "alpha", Project: "project-a"}, []string{"a", "c"}, []string{"<mark>alpha</mark> tail", "alpha session"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := tc.filter
			filter.Limit = 1
			for i, id := range tc.ids {
				page, err := d.Search(t.Context(), filter)
				require.NoError(t, err)
				require.Len(t, page.Results, 1)
				hit := page.Results[0]
				assert.Equal(t, id, hit.SessionID)
				assert.Equal(t, tc.snips[i], hit.Snippet)
				filter.Cursor++
			}
		})
	}
}

func TestSearchRecencyFastPathPreservesAllResultKinds(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	fixtures := []struct {
		id, endedAt, content string
	}{
		{"content-old", "2026-06-02T00:00:00Z", "alpha old message"},
		{"content-mid", "2026-06-03T00:00:00Z", "alpha middle message"},
		{"content-new", "2026-06-05T00:00:00Z", "alpha new message"},
		{"image-only", "2026-06-04T00:00:00Z", "look at this image"},
		{"name-only", "2026-06-06T00:00:00Z", "message without the query"},
	}
	for _, fixture := range fixtures {
		insertSession(t, d, fixture.id, "project-a", func(s *Session) {
			s.StartedAt = new(fixture.endedAt)
			s.EndedAt = new(fixture.endedAt)
		})
		insertMessages(t, d, userMsg(fixture.id, 0, fixture.content))
	}
	require.NoError(t, d.RenameSession(t.Context(), "name-only", new("alpha session")))
	_, err := d.getWriter().ExecContext(t.Context(), `
		INSERT INTO tool_calls(message_id,session_id,tool_name,category)
		SELECT id,'image-only','tool','other' FROM messages WHERE session_id='image-only';
		INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text,succeeded)
		VALUES(-1,'recency-image','processor','provider','model','revision','alpha image text',1);
		INSERT INTO image_text_occurrences(session_id,call_id,image_index,image_hash)
		SELECT 'image-only',id,0,'recency-image' FROM tool_calls WHERE session_id='image-only';`)
	require.NoError(t, err)

	for _, filter := range []SearchFilter{
		{Query: "alpha", Sort: "recency", Limit: 2},
		{Query: "alpha", Sort: "recency", Limit: 2, Cursor: 2},
	} {
		want, _, _, err := d.searchAttempt(t.Context(), filter, false, 0)
		require.NoError(t, err)
		got, retry, _, err := d.searchAttempt(t.Context(), filter, false, recencySearchSessionLimit)
		require.NoError(t, err)
		assert.False(t, retry)
		assert.Equal(t, want, got)
	}
}

// shrinkRecencyWalk makes a first page of 2 try the newest 3 sessions, then
// the newest 8, and treats any matched word as common. Callers must not run in
// parallel.
func shrinkRecencyWalk(t *testing.T) {
	t.Helper()
	limit, walk, probe := recencySearchSessionLimit, recencyWalkSessions, wordRareProbeLimit
	messages := recencyWalkMaxMessages
	t.Cleanup(func() {
		recencySearchSessionLimit, recencyWalkSessions, wordRareProbeLimit = limit, walk, probe
		recencyWalkMaxMessages = messages
	})
	recencySearchSessionLimit, recencyWalkSessions, wordRareProbeLimit = 3, 8, 0
}

// recencyWalkFixture's newest three sessions don't match. The next five hold a
// transcript, image-only, title-only, and two tied transcript matches. Each
// session holds one message.
func recencyWalkFixture(t *testing.T) *DB {
	t.Helper()
	d := testDB(t)
	requireFTS(t, d)
	for _, id := range []string{"new1", "new2", "new3"} {
		insertNameBoundSession(t, d, id, 20, false)
	}
	insertNameBoundSession(t, d, "old", 1, false)
	insertNameBoundSession(t, d, "tie-b", 14, false)
	insertNameBoundSession(t, d, "tie-a", 14, false)
	insertNameBoundSession(t, d, "match", 17, false)
	insertNameBoundSession(t, d, "deleted", 18, false)
	insertNameBoundSession(t, d, "undated", 0, false)
	insertNameBoundSession(t, d, "title", 15, true)
	insertNameBoundImage(t, d, "image", 16)
	// new1 holds only a system message and new2 only a hook message.
	_, err := d.getWriter().ExecContext(t.Context(), `
		UPDATE messages SET is_system = session_id = 'new1',
			content = CASE session_id
				WHEN 'new1' THEN 'alpha injected'
				WHEN 'new2' THEN 'Stop hook feedback: alpha'
				ELSE 'unrelated'
			END
		WHERE session_id LIKE 'new%'`)
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "deleted"))
	return d
}

// recordBatchReads reports how often search reads the message batch tables.
func recordBatchReads(t *testing.T, d *DB) *readinessConnector {
	t.Helper()
	return recordReads(t, d, "page AS MATERIALIZED", "content_word_batch")
}

// recordReads reports how often a query holding every part is read.
func recordReads(t *testing.T, d *DB, parts ...string) *readinessConnector {
	t.Helper()
	recorder := &readinessConnector{
		dsn: makeDSN(d.Path(), true),
		match: func(q string, _ []driver.NamedValue) bool {
			return !slices.ContainsFunc(parts, func(part string) bool {
				return !strings.Contains(q, part)
			})
		},
	}
	reader := sql.OpenDB(recorder)
	original := d.reader.Swap(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		assert.NoError(t, reader.Close())
	})
	return recorder
}

func TestSearchRecencyWalkSecondShortlistMatchesArchive(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	f := SearchFilter{Query: "alpha", Project: "project-a", Sort: "recency", Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"match", "image"}, searchResultIDs(want.Results))
	recorder := recordBatchReads(t, d)

	_, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.True(t, walked)
	got, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencyWalkSessions)
	require.NoError(t, err)
	assert.False(t, retry)
	assert.True(t, walked)
	assert.Equal(t, want, got)

	// Title, tied-date, and undated matches sit behind the first two results.
	recencyWalkSessions, recencySearchSessionLimit, f.Limit = 20, 9, 8
	want, _, _, err = d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	require.Equal(t, []string{
		"match", "image", "title", "tie-a", "tie-b", "old", "undated",
	}, searchResultIDs(want.Results))
	f.Limit = 6
	want, _, _, err = d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	reads := recorder.reads.Load()
	got, err = d.search(t.Context(), f, false)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, reads+2, recorder.reads.Load())
}

func TestSearchRecencyWholeArchiveShortlistReadsOnce(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recencySearchSessionLimit = 20
	f := SearchFilter{Query: "alpha", Sort: "recency", Limit: 10}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	recorder := recordReads(t, d, "page AS MATERIALIZED")

	got, err := d.Search(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.EqualValues(t, 1, recorder.reads.Load())
}

func TestSearchRecencyOverBudgetShortlistSkipsWalk(t *testing.T) {
	shrinkRecencyWalk(t)
	d := testDB(t)
	requireFTS(t, d)
	for i := range 8 {
		id := fmt.Sprintf("s%d", i)
		insertNameBoundSession(t, d, id, 20-i, false)
		insertMessages(t, d, userMsg(id, 1, "unrelated"))
	}
	_, err := d.getWriter().ExecContext(t.Context(),
		`UPDATE sessions SET message_count = 2`)
	require.NoError(t, err)
	// The budget would cut the 3-session shortlist after its newest session.
	recencyWalkMaxMessages = 3
	f := SearchFilter{Query: "alpha", Sort: "recency", Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"s0", "s1"}, searchResultIDs(want.Results))
	_, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	assert.False(t, retry)
	assert.False(t, walked)
	pages := recordReads(t, d, "page AS MATERIALIZED")

	got, err := d.Search(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	// One read means the shortlist filled the page without the whole archive.
	assert.EqualValues(t, 1, pages.reads.Load())
}

func TestSearchRecencyWalkStopsAtMessageBudget(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	// Each session counts one message, so the 3-session shortlist fits and the
	// longer walk stops after five sessions.
	recencyWalkMaxMessages = 5
	// The longer shortlist holds every session before the budget cuts it.
	recencyWalkSessions = 20
	f := SearchFilter{Query: "alpha", Sort: "recency", Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	_, retry, walkMore, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.True(t, walkMore)
	_, retry, _, err = d.searchAttempt(t.Context(), f, false, recencyWalkSessions)
	require.NoError(t, err)
	assert.True(t, retry)
	walks := recordBatchReads(t, d)

	got, err := d.Search(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.EqualValues(t, 2, walks.reads.Load())
}

func TestSearchRecencyWalkSkipsOversizedNewestSession(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recencyWalkMaxMessages = 2
	_, err := d.getWriter().ExecContext(t.Context(),
		`UPDATE sessions SET message_count = 3 WHERE id = 'new1'`)
	require.NoError(t, err)
	f := SearchFilter{Query: "alpha", Sort: "recency", Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	// Loading a batch and walking it both read content_word_batch.
	batches := recordReads(t, d, "content_word_batch")

	_, retry, walkMore, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.False(t, walkMore)
	got, err := d.Search(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Zero(t, batches.reads.Load())
}

func TestSearchRecencyWalkSkipped(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recorder := recordBatchReads(t, d)
	for _, tc := range []struct {
		name   string
		probe  int
		filter SearchFilter
	}{
		{"rare word", 1024, SearchFilter{}},
		{"deep page", 0, SearchFilter{Cursor: 6, Limit: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wordRareProbeLimit, recencySearchSessionLimit = tc.probe, 6
			f := tc.filter
			f.Query, f.Sort = "alpha", "recency"
			f.Limit = max(f.Limit, 1)
			_, err := d.Search(t.Context(), f)
			require.NoError(t, err)
			assert.Zero(t, recorder.reads.Load())
		})
	}
}

func TestSearchRecencyWalkFilteredPagesMatchArchive(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recencySearchSessionLimit = 20
	// These timestamps straddle UTC dates despite their local dates.
	_, err := d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET
		started_at = '2026-06-15T23:30:00-02:00', ended_at = '2026-06-15T23:30:00-02:00'
		WHERE id = 'image'`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		filter SearchFilter
	}{
		{"all", SearchFilter{}},
		{"from", SearchFilter{DateFrom: "2026-06-15"}},
		{"to", SearchFilter{DateTo: "2026-06-16"}},
		{"range", SearchFilter{DateFrom: "2026-06-14", DateTo: "2026-06-16"}},
		{"project and range", SearchFilter{Project: "project-a", DateFrom: "2026-06-14", DateTo: "2026-06-17"}},
	} {
		for _, cursor := range []int{0, 4} {
			t.Run(fmt.Sprintf("%s/page-%d", tc.name, cursor/2+1), func(t *testing.T) {
				f := tc.filter
				f.Query, f.Sort, f.Limit, f.Cursor = "alpha", "recency", 2, cursor
				want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
				require.NoError(t, err)
				got, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
				require.NoError(t, err)
				assert.True(t, walked)
				assert.False(t, retry)
				assert.Equal(t, want, got)
			})
		}
	}
}

func TestSearchRecencyWalkFilteredBudgetFallback(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recencySearchSessionLimit, recencyWalkSessions, recencyWalkMaxMessages = 6, 20, 7
	f := SearchFilter{Query: "alpha", Sort: "recency", Project: "project-a", DateFrom: "2026-06-01", Cursor: 2, Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	_, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.True(t, walked)
	_, retry, walked, err = d.searchAttempt(t.Context(), f, false, recencyWalkSessions)
	require.NoError(t, err)
	assert.True(t, retry)
	assert.True(t, walked)
	got, err := d.search(t.Context(), f, false)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestSearchRecencyWalkFilteredSnapshot(t *testing.T) {
	shrinkRecencyWalk(t)
	d := recencyWalkFixture(t)
	recencySearchSessionLimit = 20
	f := SearchFilter{Query: "alpha", Sort: "recency", DateFrom: "2026-06-01", Cursor: 2, Limit: 2}
	want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	var writeErr error
	writes := 0
	recorder := &readinessConnector{dsn: makeDSN(d.Path(), true), match: func(q string, _ []driver.NamedValue) bool {
		if strings.Contains(q, "page AS MATERIALIZED") && writes == 0 {
			writes++
			_, writeErr = d.getWriter().ExecContext(t.Context(), `UPDATE messages SET content = 'changed' WHERE session_id = 'tie-a'`)
		}
		return false
	}}
	reader := sql.OpenDB(recorder)
	original := d.reader.Swap(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		assert.NoError(t, reader.Close())
	})
	got, retry, walked, err := d.searchAttempt(t.Context(), f, false, recencySearchSessionLimit)
	require.NoError(t, err)
	require.NoError(t, writeErr)
	assert.Equal(t, 1, writes)
	assert.True(t, walked)
	assert.False(t, retry)
	assert.Equal(t, want, got)
}

// insertNameBoundSession adds a session ending on the given June 2026 day, or
// undated when day is zero. A title makes "alpha" match its opening message;
// otherwise "alpha" matches its transcript.
func insertNameBoundSession(t *testing.T, d *DB, id string, day int, title bool) {
	t.Helper()
	content := "alpha message"
	insertSession(t, d, id, "project-a", func(s *Session) {
		if day != 0 {
			at := fmt.Sprintf("2026-06-%02dT00:00:00Z", day)
			s.StartedAt, s.EndedAt = &at, &at
		}
		if title {
			s.FirstMessage = new("alpha title " + id)
		}
	})
	if title {
		content = "unrelated"
	}
	insertMessages(t, d, userMsg(id, 0, content))
}

func fullRecencySearchIDs(t *testing.T, d *DB, f SearchFilter) []string {
	t.Helper()
	f.Query, f.Sort = "alpha", "recency"
	page, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
	require.NoError(t, err)
	return searchResultIDs(page.Results)
}

func nameBoundFixture(t *testing.T) *DB {
	t.Helper()
	d := testDB(t)
	requireFTS(t, d)
	for i, day := range []int{10, 8, 6, 4, 2} {
		insertNameBoundSession(t, d, fmt.Sprintf("m%d", i+1), day, false)
	}
	insertNameBoundSession(t, d, "title-new", 9, true)
	insertNameBoundSession(t, d, "title-tie", 6, true)
	insertNameBoundSession(t, d, "title-old", 1, true)
	insertNameBoundSession(t, d, "title-undated", 0, true)
	insertNameBoundImage(t, d, "image", 7)
	return d
}

// insertNameBoundImage adds a session ending on the given June 2026 day where
// "alpha" matches only the text of an image.
func insertNameBoundImage(t *testing.T, d *DB, id string, day int) {
	t.Helper()
	at := fmt.Sprintf("2026-06-%02dT00:00:00Z", day)
	insertSession(t, d, id, "project-a", func(s *Session) {
		s.StartedAt, s.EndedAt = &at, &at
	})
	insertMessages(t, d, userMsg(id, 0, "look at this"))
	for _, stmt := range []string{
		`INSERT INTO tool_calls(message_id,session_id,tool_name,category)
		SELECT id,session_id,'tool','other' FROM messages WHERE session_id=?1`,
		`INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text,succeeded)
		VALUES(-?2,?1,'processor','provider','model','revision','alpha image text',1)`,
		`INSERT INTO image_text_occurrences(session_id,call_id,image_index,image_hash)
		SELECT ?1,id,0,?1 FROM tool_calls WHERE session_id=?1`,
	} {
		_, err := d.getWriter().ExecContext(t.Context(), stmt, id, day)
		require.NoError(t, err)
	}
}

func TestSearchRecencyNameBoundResults(t *testing.T) {
	d := nameBoundFixture(t)
	ties := testDB(t)
	for _, id := range []string{"m1", "m2", "m3"} {
		insertNameBoundSession(t, ties, id, 6, false)
	}
	insertNameBoundSession(t, ties, "a-title", 6, true)
	undated := testDB(t)
	insertNameBoundSession(t, undated, "m-dated", 5, false)
	insertNameBoundSession(t, undated, "m-undated-1", 0, false)
	insertNameBoundSession(t, undated, "m-undated-2", 0, false)
	insertNameBoundSession(t, undated, "title-old", 1, true)

	for _, tc := range []struct {
		name   string
		db     *DB
		filter SearchFilter
		want   []string
	}{
		{"page 2", d, SearchFilter{Limit: 2, Cursor: 2}, []string{"m2", "image"}},
		{"negative cursor", d, SearchFilter{Limit: 2, Cursor: -5}, []string{"m1", "title-new"}},
		{"old and undated titles", d, SearchFilter{Limit: 4, Cursor: 7}, []string{"m5", "title-old", "title-undated"}},
		{"date filter page 2", d, SearchFilter{Limit: 1, Cursor: 1, DateTo: "2026-06-06"}, []string{"title-tie"}},
		{"ties at the cutoff", ties, SearchFilter{Limit: 2}, []string{"a-title", "m1"}},
		{"undated cutoff", undated, SearchFilter{Limit: 2}, []string{"m-dated", "title-old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fullRecencySearchIDs(t, tc.db, tc.filter))
		})
	}
}

// recordOpeningReads reports which values search matches with LIKE.
func recordOpeningReads(t *testing.T, d *DB) map[string]bool {
	t.Helper()
	d.rawReader().SetMaxOpenConns(1)
	conn, err := d.getReader().Conn(t.Context())
	require.NoError(t, err)
	read := map[string]bool{}
	require.NoError(t, conn.Raw(func(driverConn any) error {
		register := driverConn.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc
		// Replaces LIKE ... ESCAPE to see which opening messages are matched.
		return register("like", func(pattern string, value, _ any) bool {
			text, ok := value.(string)
			if !ok {
				return false
			}
			read[text] = true
			return strings.Contains(text, strings.Trim(pattern, "%"))
		}, false)
	}))
	require.NoError(t, conn.Close())
	return read
}

func TestSearchRecencyNameBoundSkipsOldOpenings(t *testing.T) {
	d := nameBoundFixture(t)
	// Image matches fill the page although transcript matches alone are too few.
	images := testDB(t)
	requireFTS(t, images)
	insertNameBoundSession(t, images, "m1", 9, false)
	for i, day := range []int{10, 8, 6, 4} {
		insertNameBoundImage(t, images, fmt.Sprintf("image%d", i+1), day)
	}
	insertNameBoundSession(t, images, "title-new", 7, true)
	insertNameBoundSession(t, images, "title-old", 1, true)
	// The same matches with enough other sessions that the title index is used.
	indexed := nameBoundFixture(t)
	for i := range 6 {
		insertSession(t, indexed, fmt.Sprintf("filler%02d", i), "project-a", func(s *Session) {
			s.FirstMessage = new("filler opening")
		})
	}
	read, imagesRead := recordOpeningReads(t, d), recordOpeningReads(t, images)
	indexedRead := recordOpeningReads(t, indexed)

	for _, tc := range []struct {
		name    string
		db      *DB
		read    map[string]bool
		filter  SearchFilter
		want    []string
		readNew bool
		readOld bool
	}{
		{
			"enough matches", d, read,
			SearchFilter{Limit: 2},
			[]string{"m1", "title-new"},
			true, false,
		},
		{
			"too few matches", d, read,
			SearchFilter{Limit: 2, Cursor: 4},
			[]string{"m3", "title-tie"},
			true, true,
		},
		{
			"project filter", d, read,
			SearchFilter{Limit: 2, Project: "project-a"},
			[]string{"m1", "title-new"},
			true, false,
		},
		{
			"title index, enough matches", indexed, indexedRead,
			SearchFilter{Limit: 2},
			[]string{"m1", "title-new"},
			true, false,
		},
		{
			"image matches", images, imagesRead,
			SearchFilter{Limit: 2},
			[]string{"image1", "m1"},
			false, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter
			f.Query, f.Sort = "alpha", "recency"
			// Without and with the newest-501 candidate list.
			for _, shortlist := range []int{0, recencySearchSessionLimit} {
				clear(tc.read)
				page, _, _, err := tc.db.searchAttempt(t.Context(), f, false, shortlist)
				require.NoError(t, err)
				assert.Equal(t, tc.want, searchResultIDs(page.Results))
				assert.Equal(t, f.Cursor+f.Limit, page.NextCursor)
				assert.Equal(t, tc.readNew, tc.read["alpha title title-new"])
				// A project-filtered search of the whole archive has no cutoff.
				readOld := tc.readOld || f.Project != "" && shortlist == 0
				assert.Equal(t, readOld, tc.read["alpha title title-old"])
				assert.Equal(t, readOld, tc.read["alpha title title-undated"])
			}
		})
	}
}

// newestSessionsWithoutMatch shrinks the recency candidates and fills them with
// sessions that don't match, so Search retries over every session. Callers must
// not run in parallel.
func newestSessionsWithoutMatch(t *testing.T) *DB {
	t.Helper()
	d := testDB(t)
	requireFTS(t, d)
	limit := recencySearchSessionLimit
	t.Cleanup(func() { recencySearchSessionLimit = limit })
	// The smallest limit that still takes the candidate path for a page of
	// Cursor 2 and Limit 2.
	recencySearchSessionLimit = 5
	for i := range recencySearchSessionLimit {
		insertNameBoundSession(t, d, fmt.Sprintf("filler%03d", i), 0, false)
	}
	_, err := d.getWriter().ExecContext(t.Context(), `
		UPDATE sessions SET ended_at = '2026-07-01T00:00:00Z';
		UPDATE messages SET content = 'unrelated';
		-- Leave the title index unbuilt so names come from a scan of sessions.
		UPDATE stats SET value = '1:0' WHERE key = 'session_name_index_ready';`)
	require.NoError(t, err)
	return d
}

// The newest sessions hold no match, so Search retries over all of them.
func TestSearchRecencyNameBoundAfterCandidateFallback(t *testing.T) {
	d := newestSessionsWithoutMatch(t)
	for i, day := range []int{10, 8, 6, 4, 3} {
		insertNameBoundSession(t, d, fmt.Sprintf("m%d", i+1), day, false)
	}
	insertNameBoundSession(t, d, "title-new", 9, true)
	insertNameBoundSession(t, d, "title-old", 1, true)
	read := recordOpeningReads(t, d)

	for _, project := range []string{"", "project-a"} {
		clear(read)
		page, err := d.Search(t.Context(), SearchFilter{
			Query: "alpha", Sort: "recency", Project: project, Limit: 2, Cursor: 2,
		})
		require.NoError(t, err)
		require.Len(t, page.Results, 2)
		assert.Equal(t, "m2", page.Results[0].SessionID)
		assert.Equal(t, "m3", page.Results[1].SessionID)
		assert.Equal(t, 4, page.NextCursor)
		assert.True(t, read["alpha title title-new"])
		// Only the unfiltered search has a cutoff here.
		assert.Equal(t, project != "", read["alpha title title-old"])
	}
}

// searchPlan runs a search and returns the query plan of its page query.
func searchPlan(t *testing.T, d *DB, f SearchFilter) []string {
	t.Helper()
	var query string
	var values []any
	recorder := &readinessConnector{
		dsn: makeDSN(d.Path(), true),
		match: func(q string, args []driver.NamedValue) bool {
			if !strings.Contains(q, "page AS MATERIALIZED") {
				return false
			}
			query, values = q, nil
			for _, a := range args {
				values = append(values, a.Value)
			}
			return true
		},
	}
	reader := sql.OpenDB(recorder)
	original := d.reader.Swap(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		assert.NoError(t, reader.Close())
	})
	_, err := d.Search(t.Context(), f)
	require.NoError(t, err)
	return explainQueryPlan(t, d, query, values...)
}

// Neither path lists every session: a candidate page that fills, and a
// project-filtered search that falls back to the project's sessions.
func TestSearchRecencyNameBoundNeverListsArchive(t *testing.T) {
	t.Parallel()
	d := nameBoundFixture(t)
	for _, f := range []SearchFilter{
		{Limit: 2},
		{Limit: 20, Project: "project-a"},
	} {
		f.Query, f.Sort = "alpha", "recency"
		plan := searchPlan(t, d, f)
		for _, step := range plan {
			assert.NotRegexp(t, `^SCAN (s|x)($| )`, step, strings.Join(plan, "\n"))
		}
	}
}

// Too few matches means no cutoff: names come from one scan of sessions, not
// from a rowid list of every session.
func TestSearchRecencyNameBoundScansArchiveWithoutRowidList(t *testing.T) {
	d := newestSessionsWithoutMatch(t)
	plan := searchPlan(t, d, SearchFilter{
		Query: "alpha", Sort: "recency", Limit: 2, Cursor: 2,
	})
	// The scan reads the rows themselves; a covering scan would list rowids.
	assert.Regexp(t, `(?m)^SCAN s($| USING INDEX )`, strings.Join(plan, "\n"))
}

func TestSearchRecencyIndexUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "search.db")
	d := testDBAtPath(t, path, "search archive")
	_, err := d.getWriter().ExecContext(t.Context(), "DROP INDEX idx_sessions_search_recency")
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var exists int
	require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `
		SELECT EXISTS(
			SELECT 1 FROM sqlite_master
			WHERE type='index' AND name='idx_sessions_search_recency'
		)`).Scan(&exists))
	assert.Equal(t, 1, exists)
}

func TestPrepareFTSQuery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty unchanged", raw: "", want: ""},
		{name: "whitespace only trimmed to empty", raw: "   ", want: ""},
		{name: "single word quoted", raw: "login", want: `"login"`},
		{name: "leading/trailing space trimmed", raw: "  login  ", want: `"login"`},
		{name: "multi-term AND of quoted terms", raw: "fix bug", want: `"fix" "bug"`},
		{name: "three terms AND", raw: "a b c", want: `"a" "b" "c"`},
		{name: "single hyphen token quoted literal", raw: "error-401", want: `"error-401"`},
		{name: "single colon token quoted literal", raw: "status:500", want: `"status:500"`},
		{name: "embedded quote doubled", raw: `say"hi`, want: `"say""hi"`},
		{name: "leading quote is passthrough phrase", raw: `"fix bug"`, want: `"fix bug"`},
		{name: "phrase and port", raw: `"connection refused" localhost:5432`, want: `"connection refused" "localhost:5432"`},
		{name: "readable prefix", raw: `"host"*`, want: `"host"*`},
		{name: "literal star before port", raw: `"host"* localhost:5432`, want: `"host" "*" "localhost:5432"`},
		{name: "spaced filter", raw: `"a" content :x`, want: `"a" content :x`},
		{name: "excluded column", raw: `"a" -content:x`, want: `"a" -content:x`},
		{name: "parentheses", raw: `"a" (b)`, want: `"a" "(b)"`},
		{name: "JSON", raw: `"name": "value"`, want: `"name" ":" "value"`},
		{name: "function", raw: `"x" AND main()`, want: `"x" AND "main()"`},
		{name: "literal near", raw: `"a" OR NEAR(b c) OR localhost:5432`, want: `"a" OR "NEAR(b" "c)" OR "localhost:5432"`},
		{name: "unfinished phrase", raw: `"connection refused`, want: `"connection refused"`},
		{name: "unfinished second phrase", raw: `"connection refused" "`, want: `"connection refused"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := PrepareFTSQuery(tt.raw)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, PrepareFTSQuery(got))
		})
	}
}

func TestFTSTerms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty", in: "", want: nil},
		{name: "whitespace only", in: "  ", want: nil},
		{name: "bare single word", in: "login", want: []string{"login"}},
		{name: "bare multi word", in: "fix bug", want: []string{"fix", "bug"}},
		{name: "AND of quoted terms", in: `"error" "401"`, want: []string{"error", "401"}},
		{name: "single quoted operator token", in: `"error-401"`, want: []string{"error-401"}},
		{name: "exact phrase is one term", in: `"fix bug"`, want: []string{"fix bug"}},
		{name: "doubled quote is literal quote", in: `"say""hi"`, want: []string{`say"hi`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, FTSTerms(tt.in))
		})
	}
}

func TestStripFTSQuotes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "no quotes unchanged", in: "login", want: "login"},
		{name: "bare multi word unchanged", in: "fix bug", want: "fix bug"},
		{name: "AND of quoted terms rejoined", in: `"error" "401"`, want: "error 401"},
		{name: "single quoted operator token", in: `"error-401"`, want: "error-401"},
		{name: "exact phrase rejoined", in: `"fix bug"`, want: "fix bug"},
		{name: "empty phrase collapses to empty", in: `""`, want: ""},
		{name: "doubled quote is literal quote", in: `"say""hi"`, want: `say"hi`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, StripFTSQuotes(tt.in))
		})
	}
}

// TestSearchOperatorTokenNoError is the regression for the FTS 500: a single
// token containing FTS5 operator characters (hyphen, colon) must, once run
// through PrepareFTSQuery as the HTTP handler does, match content and not raise
// a malformed-query error.
func TestSearchOperatorTokenNoError(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	insertSession(t, d, "s1", "proj", func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.StartedAt = new("2024-01-01T10:00:00Z")
	})
	insertMessages(t, d,
		userMsg("s1", 0, "encountered error-401 from the api"),
		asstMsg("s1", 1, "the status:500 response also appeared"),
	)

	tests := []struct {
		name string
		raw  string
	}{
		{name: "hyphen token", raw: "error-401"},
		{name: "colon token", raw: "status:500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, err := d.Search(t.Context(), SearchFilter{
				Query: PrepareFTSQuery(tt.raw), Limit: 10,
			})
			require.NoError(t, err, "Search(%q)", tt.raw)
			require.Len(t, page.Results, 1, "results for %q", tt.raw)
			assert.Equal(t, "s1", page.Results[0].SessionID, "session")
		})
	}
}

func TestSearchNormalizesRawOperatorToken(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	insertSession(t, d, "s1", "proj", func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 1
		s.StartedAt = new("2024-01-01T10:00:00Z")
	})
	insertMessages(t, d,
		userMsg("s1", 0, "encountered error-401 from the api"),
	)

	page, err := d.Search(t.Context(), SearchFilter{
		Query: "error-401", Limit: 10,
	})
	require.NoError(t, err, "Search should normalize raw FTS input")
	require.Len(t, page.Results, 1)
	assert.Equal(t, "s1", page.Results[0].SessionID)
}

// TestSearchMultiTermAND verifies multi-term queries match a session only when
// every term is present somewhere in its content (FTS5 implicit AND), not as a
// contiguous phrase.
func TestSearchMultiTermAND(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	insertSession(t, d, "both", "proj", func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.StartedAt = new("2024-01-01T10:00:00Z")
	})
	insertMessages(t, d, userMsg("both", 0, "the quick brown fox jumps"))

	insertSession(t, d, "one", "proj", func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.StartedAt = new("2024-01-02T10:00:00Z")
	})
	insertMessages(t, d, userMsg("one", 0, "only quick here"))

	page, err := d.Search(t.Context(), SearchFilter{
		Query: PrepareFTSQuery("quick fox"), Limit: 10,
	})
	require.NoError(t, err, "Search")
	require.Len(t, page.Results, 1, "only the session with both terms")
	assert.Equal(t, "both", page.Results[0].SessionID, "session")
}

// TestSearchContentFTSOperatorToken is the content-search counterpart of the
// FTS 500 regression: fts mode must accept a single hyphen/colon token.
func TestSearchContentFTSOperatorToken(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedSearchSession(t, d, "s1", "proj", [][2]string{
		{"user", "saw error-401 then a status:500 page"},
		{"assistant", "ack"},
	})

	for _, raw := range []string{"error-401", "status:500"} {
		got, err := d.SearchContent(t.Context(), ContentSearchFilter{
			Pattern: raw, Mode: "fts",
			Sources: []string{"messages"}, Limit: 50,
		})
		require.NoError(t, err, "SearchContent(%q)", raw)
		require.Len(t, got.Matches, 1, "matches for %q", raw)
		assert.Equal(t, "s1", got.Matches[0].SessionID, "session for %q", raw)
	}
}

// TestSearchDeduplicationManyMessages verifies that a session with many
// matching messages produces exactly one search result. The large message
// count forces FTS5 to maintain multiple internal index segments, which
// previously caused the outer JOIN to return one row per segment rather
// than one row per session.
func TestSearchDeduplicationManyMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	insertSession(t, d, "s1", "proj", func(s *Session) {
		s.Agent = "claude"
		s.StartedAt = new("2024-01-01T10:00:00Z")
		s.EndedAt = new("2024-01-01T11:00:00Z")
	})

	// Insert enough messages to force multiple FTS5 internal segments.
	const n = 150
	msgs := make([]Message, n)
	for i := range n {
		msgs[i] = userMsg("s1", i, fmt.Sprintf("needle content message number %d", i))
	}
	insertMessages(t, d, msgs...)

	// Optimize the FTS5 index to merge all existing segments into one, then
	// insert additional matching messages in a separate batch. This creates a
	// second segment, reproducing the multi-segment state that caused the outer
	// JOIN to return duplicate rows before the MATCH clause was added.
	_, err := d.getWriter().Exec(t.Context(),
		"INSERT INTO messages_fts(messages_fts) VALUES('optimize')",
	)
	require.NoError(t, err, "fts optimize")
	extra := make([]Message, 20)
	for i := range extra {
		extra[i] = userMsg("s1", n+i,
			fmt.Sprintf("needle extra post-optimize message %d", i))
	}
	insertMessages(t, d, extra...)

	page, err := d.Search(t.Context(), SearchFilter{
		Query: "needle", Limit: 10,
	})
	require.NoError(t, err, "Search")
	if !assert.Len(t, page.Results, 1,
		"single session with %d matching messages", n) {
		for i, r := range page.Results {
			t.Logf("  result[%d]: session_id=%q ordinal=%d", i, r.SessionID, r.Ordinal)
		}
	}
}

// TestSearchTieBreak verifies that when two messages in the same session have
// identical content (and therefore equal FTS5 rank), the ROW_NUMBER()
// tie-breaker consistently returns the message with the lower ordinal.
func TestSearchTieBreak(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	insertSession(t, d, "s1", "proj")
	// Insert ordinal=1 first so it gets the lower rowid. If the tie-breaker
	// were "rowid ASC" alone, ordinal=1 would win. The test asserts ordinal=0
	// wins, proving "ordinal ASC" takes precedence over "rowid ASC".
	insertMessages(t, d,
		userMsg("s1", 1, "tiebreak unique phrase alpha"),
	)
	insertMessages(t, d,
		userMsg("s1", 0, "tiebreak unique phrase alpha"),
	)

	page, err := d.Search(t.Context(), SearchFilter{
		Query: "tiebreak unique phrase alpha", Limit: 10,
	})
	require.NoError(t, err, "Search")
	require.Len(t, page.Results, 1)
	assert.Equal(t, 0, page.Results[0].Ordinal,
		"tie-break: lower ordinal wins")
}

func TestSearchSession(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	insertSession(t, d, "s1", "proj")
	insertSession(t, d, "s2", "proj")

	// Message at ordinal 4 has no match in its content but has a tool call
	// whose result_content contains a unique term ("uniquetooloutput").
	toolMsg := asstMsg("s1", 4, "I ran a tool here")
	toolMsg.HasToolUse = true
	toolMsg.ToolCalls = []ToolCall{
		{
			SessionID:     "s1",
			ToolName:      "Bash",
			Category:      "execution",
			ResultContent: "uniquetooloutput: the command succeeded",
		},
	}

	// System message in s1 — excluded from session search (hidden in UI).
	sysMsg := userMsg("s1", 5, "syssearchterm hidden system content")
	sysMsg.IsSystem = true

	// Prefix-detected system message with is_system=false (legacy data).
	prefixMsg := userMsg("s1", 6, "This session is being continued from prefixlegacyterm")

	// Leading-whitespace prefix message — frontend trims before checking.
	wsMsg := userMsg("s1", 7, "  \n This session is being continued wstrimterm")

	// Vertical tab / form feed prefix — exercises \v and \f in LTRIM.
	vfMsg := userMsg("s1", 8, "\v\f This session is being continued vftrimterm")

	// Non-breaking space (U+00A0) prefix — exercises Unicode whitespace in LTRIM.
	nbspMsg := userMsg("s1", 9, "\u00A0 This session is being continued nbsptrimterm")

	// BOM (U+FEFF) prefix — exercises BOM stripping in LTRIM.
	bomMsg := userMsg("s1", 10, "\uFEFF This session is being continued bomtrimterm")

	insertMessages(t, d,
		userMsg("s1", 0, "Hello world, this is a test message"),
		asstMsg("s1", 1, "Here is some Python code: import os; print(os.getcwd())"),
		userMsg("s1", 2, "Can you search for **bold markdown** syntax?"),
		asstMsg("s1", 3, "Another message with no special content"),
		userMsg("s2", 0, "This belongs to a different session entirely"),
		toolMsg,
		sysMsg,
		prefixMsg,
		wsMsg,
		vfMsg,
		nbspMsg,
		bomMsg,
	)

	tests := []struct {
		name      string
		sessionID string
		query     string
		want      []int // expected ordinals
	}{
		{
			name:      "simple substring match",
			sessionID: "s1",
			query:     "test",
			want:      []int{0},
		},
		{
			name:      "case insensitive",
			sessionID: "s1",
			query:     "HELLO",
			want:      []int{0},
		},
		{
			name:      "matches multiple messages",
			sessionID: "s1",
			query:     "message",
			want:      []int{0, 3},
		},
		{
			name:      "matches inside code content",
			sessionID: "s1",
			query:     "import os",
			want:      []int{1},
		},
		{
			name:      "matches raw markdown syntax",
			sessionID: "s1",
			query:     "bold markdown",
			want:      []int{2},
		},
		{
			name:      "no match returns empty",
			sessionID: "s1",
			query:     "nonexistent",
			want:      []int{},
		},
		{
			name:      "scoped to session — does not bleed across sessions",
			sessionID: "s1",
			query:     "different session",
			want:      []int{},
		},
		{
			name:      "other session scoped correctly",
			sessionID: "s2",
			query:     "different session",
			want:      []int{0},
		},
		{
			name:      "empty query returns nil",
			sessionID: "s1",
			query:     "",
			want:      []int{},
		},
		{
			name:      "LIKE special chars escaped — percent sign",
			sessionID: "s1",
			query:     "%",
			want:      []int{},
		},
		{
			name:      "LIKE special chars escaped — underscore",
			sessionID: "s1",
			query:     "_",
			want:      []int{},
		},
		{
			name:      "results ordered by ordinal ascending",
			sessionID: "s1",
			query:     "is",
			want:      []int{0, 1},
		},
		{
			name:      "match in tool result_content only — message content has no match",
			sessionID: "s1",
			query:     "uniquetooloutput",
			want:      []int{4},
		},
		{
			name:      "tool result match is scoped to correct session",
			sessionID: "s2",
			query:     "uniquetooloutput",
			want:      []int{},
		},
		{
			name:      "message with tool call not double-counted when both content and result match",
			sessionID: "s1",
			query:     "tool",
			want:      []int{4},
		},
		{
			name:      "system messages excluded from session search",
			sessionID: "s1",
			query:     "syssearchterm",
			want:      []int{},
		},
		{
			name:      "prefix-detected system messages excluded even with is_system=false",
			sessionID: "s1",
			query:     "prefixlegacyterm",
			want:      []int{},
		},
		{
			name:      "leading-whitespace prefix system message excluded",
			sessionID: "s1",
			query:     "wstrimterm",
			want:      []int{},
		},
		{
			name:      "vertical-tab and form-feed prefix system message excluded",
			sessionID: "s1",
			query:     "vftrimterm",
			want:      []int{},
		},
		{
			name:      "non-breaking space prefix system message excluded",
			sessionID: "s1",
			query:     "nbsptrimterm",
			want:      []int{},
		},
		{
			name:      "BOM prefix system message excluded",
			sessionID: "s1",
			query:     "bomtrimterm",
			want:      []int{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := d.SearchSession(t.Context(), tt.sessionID, tt.query)
			require.NoError(t, err, "SearchSession(%q, %q)", tt.sessionID, tt.query)
			if got == nil {
				got = []int{}
			}
			assert.Equal(t, tt.want, got,
				"SearchSession(%q, %q)", tt.sessionID, tt.query)
		})
	}
}

func TestSearchPaginationStability(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)

	// Three sessions with identical timestamps — ordering must be
	// deterministic via session_id tie-breaker.
	for _, id := range []string{"stab-a", "stab-b", "stab-c"} {
		insertSession(t, d, id, "proj-stab", func(s *Session) {
			s.Agent = "claude"
			s.StartedAt = new("2024-06-01T12:00:00Z")
			s.EndedAt = new("2024-06-01T13:00:00Z")
		})
		insertMessages(t, d, userMsg(id, 0, "stability test keyword"))
	}

	// Page through results one at a time.
	var allIDs []string
	cursor := 0
	for i := range 3 {
		page, err := d.Search(t.Context(), SearchFilter{
			Query:  "stability",
			Sort:   "recency",
			Limit:  1,
			Cursor: cursor,
		})
		require.NoError(t, err, "page %d", i)
		require.Len(t, page.Results, 1, "page %d", i)
		allIDs = append(allIDs, page.Results[0].SessionID)
		cursor = page.NextCursor
	}

	// Verify no duplicates and ascending session_id order (tie-breaker).
	for i := 1; i < len(allIDs); i++ {
		assert.NotEqual(t, allIDs[i-1], allIDs[i],
			"duplicate session at pages %d-%d: %s", i-1, i, allIDs[i])
		assert.GreaterOrEqual(t, allIDs[i], allIDs[i-1],
			"unstable order: page %d=%s, page %d=%s",
			i-1, allIDs[i-1], i, allIDs[i])
	}
}

func TestSearch_DateRange(t *testing.T) {
	store := testDB(t)
	require.True(t, store.HasFTS(t.Context()), "run with -tags fts5")
	fixtures := []struct{ id, start, end string }{
		{"early", "2024-06-01T10:00:00Z", "2024-06-01T11:00:00Z"},
		{"boundary", "2024-06-02T23:59:59Z", "2024-06-02T23:59:59Z"},
		{"late", "2024-06-03T00:00:00Z", "2024-06-03T01:00:00Z"},
		{"spanning", "2024-06-01T23:00:00Z", "2024-06-03T01:00:00Z"},
	}
	for _, f := range fixtures {
		insertSession(t, store, f.id, "project-a", func(s *Session) {
			s.StartedAt = new(f.start)
			s.EndedAt = new(f.end)
			s.SessionName = new("datefilter name")
		})
		insertMessages(t, store, userMsg(f.id, 0, "datefilter message"))
	}
	for _, tc := range []struct {
		name, from, to, timezone string
		want                     []string
	}{
		{"omitted", "", "", "", []string{"early", "boundary", "late", "spanning"}},
		{"lower only", "2024-06-02", "", "", []string{"boundary", "late", "spanning"}},
		{"upper only", "", "2024-06-02", "", []string{"early", "boundary", "spanning"}},
		{"same day", "2024-06-02", "2024-06-02", "", []string{"boundary", "spanning"}},
		{"local day", "2024-06-02", "2024-06-02", "America/Los_Angeles", []string{"boundary", "late", "spanning"}},
		{"no matches", "2024-06-04", "2024-06-04", "", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, query := range []string{"message", "name"} {
				filter := SearchFilter{
					Query: query, Project: "project-a", Limit: 1,
					DateFrom: tc.from, DateTo: tc.to, Timezone: tc.timezone,
				}
				var ids []string
				for range len(fixtures) + 1 {
					out, err := store.Search(t.Context(), filter)
					require.NoError(t, err)
					for _, hit := range out.Results {
						ids = append(ids, hit.SessionID)
					}
					if out.NextCursor == 0 {
						break
					}
					filter.Cursor = out.NextCursor
				}
				assert.ElementsMatch(t, tc.want, ids, "query %s", query)
			}
		})
	}
}

func TestSearchLongTokenSnippet(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "long-snippet", "project", func(s *Session) {
		s.EndedAt = new("2024-06-01T12:00:00Z")
	})
	insertMessages(t, d,
		userMsg("long-snippet", 0, "Find the marker"),
		userMsg("long-snippet", 1, "quartzmark "+strings.Repeat("x", 100000)+" tailmarker"),
	)
	for _, query := range []string{"quartzmark", "tailmarker"} {
		t.Run(query, func(t *testing.T) {
			page, err := d.Search(t.Context(), SearchFilter{Query: query, Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			hit := page.Results[0]
			assert.LessOrEqual(t, len(hit.Snippet), 512)
			assert.Contains(t, hit.Snippet, "<mark>"+query+"</mark>")
			assert.Equal(t, 1, hit.Ordinal)
			assert.True(t, utf8.ValidString(hit.Snippet))
			assert.Equal(t, 1, strings.Count(hit.Snippet, "<mark>"))
			assert.Equal(t, 1, strings.Count(hit.Snippet, "</mark>"))
			if query == "quartzmark" {
				assert.True(t, strings.HasSuffix(hit.Snippet, "..."))
			} else {
				assert.True(t, strings.HasPrefix(hit.Snippet, "..."))
			}
		})
	}
}

// A snippet shows the passage that best matches the query and marks the words
// the index matched there, including other forms of a typed word.
func TestSearchSnippetPassage(t *testing.T) {
	t.Parallel()
	filler := strings.Repeat("unrelated padding ", 110)
	for _, tc := range []struct{ name, query, content, contains string }{
		{"stem of a longer query", "connected", filler + "the connection dropped", "the <mark>connection</mark> dropped"},
		{"stem of an adverb", "generously", filler + "a generous offer", "a <mark>generous</mark> offer"},
		{"stem beside accents", "organization", filler + "Müller can organize it", "can <mark>organize</mark> it"},
		{"word inside a longer word", "generous", "ungenerous " + filler + "give generously", "give <mark>generous</mark>ly"},
		{"full phrase", "dinner menu", "lunch menu " + filler + "the dinner menu", "<mark>dinner</mark> <mark>menu</mark>"},
		{"most terms", "dinner menu", "lunch menu " + filler + "menu for dinner", "<mark>menu</mark> for <mark>dinner</mark>"},
		{"phrase join", `"dinner" + "menu"`, filler + "the dinner menu", "<mark>dinner menu</mark>"},
		{"column filter", `"dinner" AND CONTENT : menu`, filler + "the dinner menu", "<mark>dinner</mark> <mark>menu</mark>"},
		{"most stemmed terms", "connected dropping", "a connection " + filler + "it dropped the connection", "<mark>dropped</mark> the <mark>connection</mark>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			requireFTS(t, d)
			insertSession(t, d, "passage", "project")
			insertMessages(t, d, userMsg("passage", 0, tc.content))
			page, err := d.Search(t.Context(), SearchFilter{Query: tc.query, Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			assert.Contains(t, page.Results[0].Snippet, tc.contains)
			assert.LessOrEqual(t, len(page.Results[0].Snippet), 512)
		})
	}
}

func TestSearchContentBooleanSnippetFolded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedSearchSession(t, d, "boolean", "project", [][2]string{{"user", strings.Repeat("unrelated padding ", 40) + "Straße."}})
	for _, query := range []string{`"strasse"`, `"strasse" NOT absent`, `"missing" OR "strasse"`} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), ContentSearchFilter{Mode: "fts", Pattern: query, SessionID: "boolean", Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Contains(t, page.Matches[0].Snippet, "Straße")
		})
	}
}

func TestSearchSnippetLiteralMarkup(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "short", "project")
	insertMessages(t, d, userMsg("short", 0, "<mark> \x01OPEN\x02 literal shortmarker </mark>"))
	short, err := d.Search(t.Context(), SearchFilter{Query: "shortmarker", Limit: 1})
	require.NoError(t, err)
	require.Len(t, short.Results, 1)
	assert.Equal(t, "<mark> \x01OPEN\x02 literal <mark>shortmarker</mark> </mark>", short.Results[0].Snippet)
}

func TestSearchSnippetName(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "message", "project")
	insertMessages(t, d, userMsg("message", 0, "<mark> "+strings.Repeat("x", 1000)+" tailmarker"))
	name := strings.Repeat("x", 1000) + " tailmarker"
	insertSession(t, d, "name", "project", func(s *Session) { s.SessionName = &name })
	insertMessages(t, d, userMsg("name", 0, "unrelated message"))
	ordinals := make([]int, 0, 2)
	for cursor := range 2 {
		page, err := d.Search(t.Context(), SearchFilter{Query: "tailmarker", Limit: 1, Cursor: cursor})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		hit := page.Results[0]
		ordinals = append(ordinals, hit.Ordinal)
		if hit.Ordinal == -1 {
			assert.Equal(t, name, hit.Snippet)
		} else {
			assert.LessOrEqual(t, len(hit.Snippet), 512)
			assert.Contains(t, hit.Snippet, "<mark>tailmarker</mark>")
			assert.Equal(t, strings.Count(hit.Snippet, "<mark>"), strings.Count(hit.Snippet, "</mark>"))
		}
	}
	assert.ElementsMatch(t, []int{-1, 0}, ordinals)
}

func TestBoundSnippet(t *testing.T) {
	cases := []struct {
		name, input, contains string
		prefix, suffix        bool
		leading               string
	}{
		{"unicode", strings.Repeat("界", 200) + "<mark>hit</mark>" + strings.Repeat("界", 200), "<mark>hit</mark>", true, true, ""},
		{"second mark", "<mark>hit</mark>" + strings.Repeat("x", 450) + "<mark>" + strings.Repeat("y", 100) + "</mark>", "<mark>hit</mark>", false, true, ""},
		{"split delimiter", "<mark>hit</mark>" + strings.Repeat("x", 485) + "<mark>" + strings.Repeat("y", 50) + "</mark>", "<mark>hit</mark>", false, true, ""},
		{"omitted tail after closing mark", strings.Repeat("x", 70) + "<mark>" + strings.Repeat("y", 430) + "</mark>", "<mark>", true, true, ""},
		{"long mark", "<mark>" + strings.Repeat("界", 200) + "</mark>", "<mark>", false, true, ""},
		{"leading ellipsis 61", "..." + strings.Repeat("x", 58) + "<mark>hit</mark>" + strings.Repeat("y", 600), "<mark>hit</mark>", true, true, "..." + strings.Repeat("x", 58) + "<mark>"},
		{"leading ellipsis 63", "..." + strings.Repeat("x", 60) + "<mark>hit</mark>" + strings.Repeat("y", 600), "<mark>hit</mark>", true, true, "..." + strings.Repeat("x", 60) + "<mark>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.NewReplacer("<mark>", snippetOpen, "</mark>", snippetClose).Replace(tc.input)
			got := boundSnippet(input, strings.Index(input, snippetOpen))
			assert.LessOrEqual(t, len(got), 512)
			assert.True(t, utf8.ValidString(got))
			assert.Contains(t, got, tc.contains)
			assert.Equal(t, strings.Count(got, "<mark>"), strings.Count(got, "</mark>"))
			assert.Equal(t, tc.prefix, strings.HasPrefix(got, "..."))
			assert.Equal(t, tc.suffix, strings.HasSuffix(got, "..."))
			assert.NotContains(t, got, "......")
			if tc.leading != "" {
				assert.True(t, strings.HasPrefix(got, tc.leading))
			}
		})
	}
}

func TestSearchExactPhraseTieBeforePagination(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	for i := range 32 {
		id := fmt.Sprintf("phrase-%02d", i)
		insertSession(t, d, id, "proj")
		if i < 31 {
			insertMessages(t, d, userMsg(id, 11, "Replace violet with amber."))
		}
		if i >= 30 {
			insertMessages(t, d, userMsg(id, 31, "Replace amber with violet."))
		}
	}
	origMaxSessions := searchRankWalkMaxSessions
	t.Cleanup(func() { searchRankWalkMaxSessions = origMaxSessions })
	d.readOnly = true
	for _, limit := range []int{origMaxSessions, 0} {
		searchRankWalkMaxSessions = limit
		page, err := d.Search(t.Context(), SearchFilter{Query: "Replace amber with violet", Limit: 30})
		require.NoError(t, err)
		require.Len(t, page.Results, 30)
		found := map[string]int{}
		for _, result := range page.Results {
			found[result.SessionID] = result.Ordinal
		}
		assert.Equal(t, 31, found["phrase-30"])
		assert.Equal(t, 31, found["phrase-31"])
		assert.Contains(t, []string{"phrase-30", "phrase-31"}, page.Results[0].SessionID)
		assert.Contains(t, []string{"phrase-30", "phrase-31"}, page.Results[1].SessionID)
	}
}

func TestSearchExactPhraseUnicodeTie(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "unicode", "proj")
	insertMessages(t, d,
		userMsg("unicode", 11, "ÉTÉ violet amber"),
		userMsg("unicode", 31, "ÉTÉ amber violet"),
	)
	original := searchRankWalkMaxSessions
	t.Cleanup(func() { searchRankWalkMaxSessions = original })
	d.readOnly = true
	for _, limit := range []int{original, 0} {
		searchRankWalkMaxSessions = limit
		page, err := d.Search(t.Context(), SearchFilter{Query: "été amber violet", Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, 31, page.Results[0].Ordinal)
	}
}
