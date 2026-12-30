package searchdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// Pre-change baseline for content-search page fetches. CI's bench-gate
// workflow will compare these against a candidate once per-match citation
// derivation lands on top of SearchContent (see the conversation-unit
// citations design), so a regression in the derivation cost shows up as an
// ns/op or allocs/op delta on a PR instead of shipping silently.
//
// The corpus is built once per benchmark (outside the timed loop) to stress
// exactly what citation derivation has to walk: long assistant monologues,
// system rows breaking up a run without ending it, and sidechain stretches
// that do end a run. See seedContentSearchBench for the exact shape.
const (
	benchContentSessions = 40
	benchContentMessages = 300
	// benchContentRunStart and benchContentRunEnd bound the one long
	// assistant run per session (inclusive ordinals).
	benchContentRunStart = 10
	benchContentRunEnd   = 260
	// benchContentSegment is both the system-row cadence inside the run and
	// the sidechain-stretch width: every 50th ordinal inside the run (not at
	// its start or end) is a system row, and the assistant messages between
	// consecutive system rows alternate is_sidechain, so the run contains
	// multiple contiguous sidechain stretches rather than one flat run.
	benchContentSegment = 50
)

// seedContentSearchBench builds a corpus that stresses the citation
// derivation: long assistant runs (the monologue case), sidechain
// stretches, system rows inside runs, and a term that matches broadly.
// 40 sessions x 300 messages; in each session ordinals 10..260 form one
// assistant run (with a system row every 50 ordinals inside it), the rest
// alternate user/assistant. Every assistant message contains "needle";
// IN-RUN assistant messages additionally contain "runneedle", so the
// rank-ordered FTS benchmark can pin its page to the long-run region
// instead of filling with outside-run hits.
func seedContentSearchBench(b *testing.B, d *Searcher) {
	b.Helper()
	for i := range benchContentSessions {
		sessionID := fmt.Sprintf("bench-search-%03d", i)
		if err := d.UpsertSession(b.Context(), db.Session{
			ID: sessionID, Project: "bench", Machine: "local", Agent: "claude",
			// MessageCount > 0 so buildSessionFilter's base
			// "message_count > 0" predicate keeps the session; UserMessageCount
			// > 1 so the one-shot/automated exclusion in contentSessionFilter
			// does not drop it either.
			MessageCount:     benchContentMessages,
			UserMessageCount: 2,
		}); err != nil {
			require.NoErrorf(b, err, "seed session %s", sessionID)
		}
		msgs := benchContentSearchMessages(sessionID)
		if err := d.InsertMessages(b.Context(), msgs); err != nil {
			require.NoErrorf(b, err, "seed messages for %s", sessionID)
		}
	}
}

// benchContentSearchMessages builds the benchContentMessages-message
// timeline for one session per seedContentSearchBench's shape.
func benchContentSearchMessages(sessionID string) []db.Message {
	msgs := make([]db.Message, 0, benchContentMessages)
	for i := range benchContentMessages {
		msgs = append(msgs, benchContentSearchMessage(sessionID, i))
	}
	return msgs
}

// benchContentSearchMessage builds the single message at ordinal in
// sessionID: a system row or sidechain-tagged assistant turn inside the
// long run (benchContentRunStart..benchContentRunEnd), or an alternating
// user/assistant message outside it. Every assistant message contains
// "needle".
func benchContentSearchMessage(sessionID string, ordinal int) db.Message {
	ts := fmt.Sprintf("2026-06-%02dT10:00:00Z", 1+ordinal%28)
	if ordinal >= benchContentRunStart && ordinal <= benchContentRunEnd {
		return benchContentRunMessage(sessionID, ordinal, ts)
	}
	if ordinal%2 == 1 {
		content := fmt.Sprintf(
			"assistant reply %d contains needle outside the monologue run", ordinal,
		)
		return db.Message{
			SessionID: sessionID, Ordinal: ordinal, Role: "assistant",
			Content: content, Timestamp: ts, Model: "claude-bench-model",
			ContentLength: len(content),
		}
	}
	content := fmt.Sprintf("user message %d asking an unrelated question", ordinal)
	return db.Message{
		SessionID: sessionID, Ordinal: ordinal, Role: "user",
		Content: content, Timestamp: ts, ContentLength: len(content),
	}
}

// benchContentRunMessage builds one message inside the long assistant run:
// a system row on interior segment boundaries, otherwise an assistant
// message tagged is_sidechain for alternating benchContentSegment-wide
// stretches.
func benchContentRunMessage(sessionID string, ordinal int, ts string) db.Message {
	offset := ordinal - benchContentRunStart
	runLen := benchContentRunEnd - benchContentRunStart
	if offset > 0 && offset < runLen && offset%benchContentSegment == 0 {
		content := fmt.Sprintf(
			"system notice at ordinal %d inside the assistant run", ordinal,
		)
		return db.Message{
			SessionID: sessionID, Ordinal: ordinal, Role: "system",
			Content: content, Timestamp: ts, IsSystem: true,
			ContentLength: len(content),
		}
	}
	content := fmt.Sprintf(
		"assistant monologue turn %d contains needle and runneedle for the search benchmark",
		ordinal,
	)
	return db.Message{
		SessionID: sessionID, Ordinal: ordinal, Role: "assistant",
		Content: content, Timestamp: ts, Model: "claude-bench-model",
		IsSidechain:   (offset/benchContentSegment)%2 == 1,
		ContentLength: len(content),
	}
}

// BenchmarkSearchContentSubstringPage measures a full 50-hit substring
// content-search page over benchContentSessions sessions, each with a
// "needle" in every assistant message -- the same broad-match, worst-case
// shape citation derivation has to walk per match.
func BenchmarkSearchContentSubstringPage(b *testing.B) {
	d := testDB(b)
	seedContentSearchBench(b, d)
	f := db.ContentSearchFilter{Pattern: "needle", Limit: 50}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		page, err := d.SearchContent(b.Context(), f)
		if err != nil || len(page.Matches) != 50 {
			require.NoError(b, err, "search")
			require.Len(b, page.Matches, 50, "search matches")
		}
	}
}

// BenchmarkSearchContentFTSPage is BenchmarkSearchContentSubstringPage's
// FTS-mode counterpart, over the identical corpus. It searches the run-only
// term "runneedle": FTS orders by rank, so a broad term would fill the
// 50-hit page with outside-run hits and never exercise the long-run
// derivation shape this benchmark exists to measure.
func BenchmarkSearchContentFTSPage(b *testing.B) {
	d := testDB(b)
	if !d.HasFTS(b.Context()) {
		b.Skip("fts5 not available")
	}
	seedContentSearchBench(b, d)
	f := db.ContentSearchFilter{Pattern: "runneedle", Mode: "fts", Limit: 50}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		page, err := d.SearchContent(b.Context(), f)
		if err != nil || len(page.Matches) != 50 {
			require.NoError(b, err, "search")
			require.Len(b, page.Matches, 50, "search matches")
		}
	}
}

// BenchmarkSearchContentTermsCommonWord searches terms mode for a word that
// appears in one user message of 800 of 2,000 sessions. Each session holds
// 30 exchanges of 1-3 KB messages, so most exchange text in the matching
// sessions does not contain the word.
func BenchmarkSearchContentTermsCommonWord(b *testing.B) {
	d := testDB(b)
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 1999)
		INSERT INTO sessions(id, project, agent, started_at, ended_at, created_at,
			message_count, user_message_count)
		SELECT printf('terms-%04d', i), 'project-' || (i % 20), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T00:00:00Z', printf('+%d minutes', i * 240)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T01:00:00Z', printf('+%d minutes', i * 240)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T00:00:00Z', printf('+%d minutes', i * 240)),
			60, 30
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 59)
		INSERT INTO messages(session_id, ordinal, role, content, content_length, timestamp)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			CASE WHEN n.i = 10 AND CAST(substr(s.id, 7) AS INTEGER) % 5 < 2
				THEN 'please deploy the service ' ELSE 'turn text ' END
				|| printf('%.*c', 1000 + (n.i * 397) % 2000, 'x'),
			1000 + (n.i * 397) % 2000,
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d seconds', n.i * 30))
		FROM sessions s CROSS JOIN n`,
		`ANALYZE`,
	} {
		_, err := d.Writer().Exec(b.Context(), stmt)
		require.NoError(b, err)
	}
	f := db.ContentSearchFilter{Pattern: "deploy", Mode: "terms", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 50)
	}
}

// BenchmarkSearchContentWordsInScope ranks a three-word search inside one of
// 20 projects. Across 4,000 sessions of 12 messages of about 4 KB, three in
// four messages hold one or two of the words. One session in five outside the
// chosen project holds a message with all three, so the archive has many
// all-words matches, the project has none, and word counts decide its page.
func BenchmarkSearchContentWordsInScope(b *testing.B) {
	d := testDB(b)
	if !d.HasFTS(b.Context()) {
		b.Skip("fts5 not available")
	}
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 3999)
		INSERT INTO sessions(id, project, agent, started_at, ended_at, created_at,
			message_count, user_message_count)
		SELECT printf('words-%04d', i), 'project-' || (i % 20), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T00:00:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T00:30:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-01-01T00:00:00Z', printf('+%d minutes', i * 60)),
			12, 6
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 11)
		INSERT INTO messages(session_id, ordinal, role, content, content_length, timestamp)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			CASE
				WHEN n.i = 3 AND CAST(substr(s.id, 7) AS INTEGER) % 5 = 1
					THEN 'the invoice ledger needed rounding fixes'
				WHEN n.i % 4 = 0 THEN 'checked the invoice totals against the export'
				WHEN n.i % 4 = 1 THEN 'rounding drift showed up in the ledger again'
				WHEN n.i % 4 = 2 THEN 'the ledger export finished'
				ELSE 'turn text about something else'
			END || printf(' %.*c', 4000, 'x'),
			4040,
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d seconds', n.i * 30))
		FROM sessions s CROSS JOIN n`,
		`ANALYZE`,
	} {
		_, err := d.Writer().Exec(b.Context(), stmt)
		require.NoError(b, err)
	}
	for _, tc := range []struct {
		mode    string
		sources []string
	}{
		{"substring", []string{"messages"}},
		{"fts", []string{"messages"}},
		{"hybrid", nil},
	} {
		b.Run(tc.mode, func(b *testing.B) {
			f := db.ContentSearchFilter{
				Pattern: "invoice rounding ledger", Mode: tc.mode, Sources: tc.sources,
				Project: "project-0", Limit: 20, KeywordOnly: tc.mode == "hybrid",
			}
			b.ReportAllocs()
			for b.Loop() {
				page, err := d.SearchContent(b.Context(), f)
				require.NoError(b, err)
				require.Len(b, page.Matches, 20)
			}
		})
	}
}

// BenchmarkSearchContentWordsRareAndCommon models issue #3394: two common
// words ("ask" in ~25% of messages, "opus" in ~15%) combined with one rare
// word ("fable" in 3 messages) across 2,000 sessions of 50 messages spanning
// a year, searched with a 30-day window and across the full archive.
func BenchmarkSearchContentWordsRareAndCommon(b *testing.B) {
	d := testDB(b)
	if !d.HasFTS(b.Context()) {
		b.Skip("fts5 not available")
	}
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 1999)
		INSERT INTO sessions(id, project, agent, started_at, ended_at, created_at,
			message_count, user_message_count)
		SELECT printf('rc-%04d', i), 'project-' || (i % 20), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2025-12-01T00:00:00Z', printf('+%d minutes', i * 260)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2025-12-01T00:30:00Z', printf('+%d minutes', i * 260)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2025-12-01T00:00:00Z', printf('+%d minutes', i * 260)),
			50, 25
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 49)
		INSERT INTO messages(session_id, ordinal, role, content, content_length, timestamp)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			CASE
				WHEN s.id = 'rc-1850' AND n.i = 10 THEN 'please ask opus and fable about this issue'
				WHEN s.id IN ('rc-1900', 'rc-1950') AND n.i = 5 THEN 'remember the fable from earlier'
				WHEN (CAST(substr(s.id, 4) AS INTEGER) + n.i) % 20 = 0 THEN 'let us ask opus to check the build'
				WHEN (CAST(substr(s.id, 4) AS INTEGER) + n.i) % 4 = 0 THEN 'can you ask about the test output'
				WHEN (CAST(substr(s.id, 4) AS INTEGER) + n.i) % 7 = 0 THEN 'running opus on the repository changes'
				ELSE 'regular transcript turn with filler words'
			END || printf(' %.*c', 400, 'x'),
			450,
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d seconds', n.i * 30))
		FROM sessions s CROSS JOIN n`,
		`INSERT INTO tool_calls(message_id, session_id, tool_name, category, result_content)
		SELECT m.id, m.session_id, 'Bash', 'Bash',
			CASE WHEN m.ordinal = 1 THEN 'please ask opus and fable about this issue' ELSE 'regular tool output' END
		FROM messages m WHERE m.ordinal < 10`,
		`ANALYZE`,
	} {
		_, err := d.Writer().Exec(b.Context(), stmt)
		require.NoError(b, err)
	}
	for _, tc := range []struct {
		name     string
		mode     string
		dateFrom string
		sources  []string
	}{
		{"30d-substring", "substring", "2026-10-30", nil},
		{"all-substring", "substring", "", nil},
		{"30d-fts", "fts", "2026-10-30", []string{"messages"}},
		{"30d-hybrid", "hybrid", "2026-10-30", nil},
		{"30d-tool-substring", "substring", "2026-10-30", []string{"tool_result"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			f := db.ContentSearchFilter{
				Pattern:     "ask opus and fable",
				Mode:        tc.mode,
				DateFrom:    tc.dateFrom,
				Sources:     tc.sources,
				Limit:       20,
				KeywordOnly: tc.mode == "hybrid",
			}
			b.ReportAllocs()
			for b.Loop() {
				page, err := d.SearchContent(b.Context(), f)
				require.NoError(b, err)
				require.Len(b, page.Matches, 20)
			}
		})
	}
}
