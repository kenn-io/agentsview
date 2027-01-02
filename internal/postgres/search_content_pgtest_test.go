//go:build pgtest

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

// contentSearchSchema is an isolated schema for content-search tests so
// they don't interfere with other pgtest suites that reuse testSchema.
const contentSearchSchema = "agentsview_content_search_test"

func TestPGSearchContentNegativeCursor(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	_, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "invoice rounding", Cursor: -1,
	})
	var inputErr *db.SearchInputError
	require.ErrorAs(t, err, &inputErr)
}

func TestPGSearchContentWordBoundariesCLocale(t *testing.T) {
	t.Parallel()
	baseURL := testPGURL(t)
	server, _ := testPGServer(t)
	if server.cockroach {
		t.Skip("PostgreSQL only")
	}
	for _, encoding := range []string{"UTF8", "LATIN1"} {
		t.Run(encoding, func(t *testing.T) {
			name := pgDatabaseName(t, baseURL) + "_" + strings.ToLower(encoding)
			_, err := server.admin.ExecContext(t.Context(), `CREATE DATABASE `+name+` WITH TEMPLATE template0 ENCODING '`+encoding+`' LC_COLLATE 'C' LC_CTYPE 'C'`)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := server.admin.ExecContext(context.WithoutCancel(t.Context()), `DROP DATABASE `+name+` WITH (FORCE)`)
				assert.NoError(t, err)
			})
			url := mustParseURL(t, withPGDatabase(t, baseURL, name))
			params := url.Query()
			params.Set("client_encoding", "UTF8")
			url.RawQuery = params.Encode()
			pg, err := Open(t.Context(), url.String(), contentSearchSchema, true)
			require.NoError(t, err)
			require.NoError(t, EnsureSchema(t.Context(), pg, contentSearchSchema))
			require.NoError(t, pg.Close())
			store, err := NewStore(t.Context(), url.String(), contentSearchSchema, true)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })

			if encoding == "UTF8" {
				for _, tc := range []struct {
					name, body, pattern string
				}{
					{"cjk-after", "invoice漢", "invoice absentword"},
					{"cjk-before", "漢invoice", "invoice absentword"},
					{"cjk-phrase", "invoice漢rounding", `"invoice rounding" absentword`},
					{"accent-adjacent", "caféé", "café absentword"},
				} {
					t.Run(tc.name, func(t *testing.T) {
						insertCSSession(t, store, tc.name, tc.name, "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
						insertCSMessage(t, store, tc.name, 0, "user", tc.body, "2026-05-01T10:00:00Z", false)
						page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: tc.pattern, Mode: "fts", Project: tc.name, Sources: []string{"messages"}, Limit: 50})
						require.NoError(t, err)
						assert.Empty(t, page.Matches)
					})
				}
				for _, tc := range []struct {
					name, body, pattern string
					count               int
				}{
					{"partial-count", "invoice中 rounding", "invoice rounding absentword", 1},
					{"punctuation", "invoice—rounding", "invoice rounding absentword", 2},
					{"underscore", "invoice_rounding", "invoice rounding absentword", 2},
					{"unicode", "ошибка", "ошибка absentword", 1},
					{"phrase-punctuation", "policy quarterly—forecast", `policy "quarterly forecast"`, 3},
				} {
					t.Run(tc.name, func(t *testing.T) {
						insertCSSession(t, store, tc.name, tc.name, "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
						insertCSMessage(t, store, tc.name, 0, "user", tc.body, "2026-05-01T10:00:00Z", false)
						page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: tc.pattern, Mode: "fts", Project: tc.name, Sources: []string{"messages"}, Limit: 50})
						require.NoError(t, err)
						require.Len(t, page.Matches, 1)
						assert.Equal(t, tc.count, page.Matches[0].MatchedWords)
					})
				}
				return
			}

			for _, row := range []struct{ id, body string }{
				{"match", "invoice ready"},
				{"adjacent", "éinvoice ready"},
				{"adjacent-after", "invoiceé ready"},
			} {
				insertCSSession(t, store, row.id, "project", "claude", "2024-06-15T10:00:00Z", "2024-06-15T11:00:00Z")
				insertCSMessage(t, store, row.id, 0, "user", row.body, "2024-06-15T10:00:00Z", false)
			}
			t.Run("regex-unrepresentable", func(t *testing.T) {
				insertCSToolCall(t, store, "match", 0, 0, "Bash", "tool", "hello input", "hello result")
				for _, source := range []string{"messages", "thinking", "tool_input", "tool_result"} {
					for _, pattern := range []string{`\b你好`, `\bhello.*你好`} {
						page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: pattern, Mode: "regex", Project: "project", Sources: []string{source}, Limit: 10})
						require.NoError(t, err, "%s: %s", source, pattern)
						assert.Empty(t, page.Matches)
					}
				}
			})
			for _, mode := range []string{"substring", "fts"} {
				t.Run(mode, func(t *testing.T) {
					page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
						Pattern: "invoice absentword", Mode: mode, Limit: 10,
					})
					require.NoError(t, err)
					require.Len(t, page.Matches, 1)
					assert.Equal(t, "match", page.Matches[0].SessionID)
				})
			}
			t.Run("later-page-exclude-system", func(t *testing.T) {
				insertCSSession(t, store, "match-later", "project", "claude", "2024-06-15T10:00:00Z", "2024-06-15T11:00:00Z")
				insertCSMessage(t, store, "match-later", 0, "user", "invoice ready", "2024-06-15T10:00:00Z", false)
				page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
					Pattern: "invoice absentword", Project: "project", Cursor: 1, Limit: 1, ExcludeSystem: true,
				})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, "match-later", page.Matches[0].SessionID)
			})
		})
	}
}

type contentPageTracer struct{ rows int64 }

func (tracer *contentPageTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "SELECT session_id, project, agent, transcript_revision, location") {
		return context.WithValue(ctx, tracer, true)
	}
	return ctx
}

func (tracer *contentPageTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(tracer) == true {
		tracer.rows = data.CommandTag.RowsAffected()
	}
}

func tracedContentReader(t *testing.T, store *Store, tracer pgx.QueryTracer) *Store {
	t.Helper()
	conn, err := store.DB().Conn(t.Context())
	require.NoError(t, err)
	var config *pgx.ConnConfig
	err = conn.Raw(func(driver any) error { config = driver.(*stdlib.Conn).Conn().Config(); return nil })
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	config.Tracer = tracer
	pool := stdlib.OpenDB(*config)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	return &Store{pg: pool, ownedDB: pool, cockroach: store.cockroach, serverEncoding: store.serverEncoding}
}

func TestSearchContentSnapshotDuringUpdate(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	if store.cockroach {
		t.Skip("ranked search requires PostgreSQL")
	}
	insertCSSession(t, store, "snapshot", "snapshot", "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "snapshot", 0, "user", "invoice rounding", "2026-05-01T10:00:00Z", false)
	tracer := &hostedPendingSelectionTracer{argument: "snapshot"}
	reader := tracedContentReader(t, store, tracer)
	var updateErr error
	updated := false
	tracer.after = func() {
		tracer.after = nil
		_, updateErr = store.DB().ExecContext(t.Context(), "UPDATE messages SET content = $1 WHERE session_id = $2", "invoice only", "snapshot")
		updated = true
	}
	page, err := reader.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "invoice rounding", Project: "snapshot"})
	require.NoError(t, err)
	require.True(t, updated)
	require.NoError(t, updateErr)
	require.Len(t, page.Matches, 1)
	assert.Contains(t, page.Matches[0].Snippet, "invoice rounding")
}

func TestSearchContentExactTierPaging(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	if store.cockroach {
		t.Skip("ranked search requires PostgreSQL")
	}
	for i := range 7 {
		id := fmt.Sprintf("page-%d", i)
		insertCSSession(t, store, id, "deep-page", "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
		insertCSMessage(t, store, id, 0, "user", "invoice rounding", "2026-05-01T10:00:00Z", false)
	}
	insertCSSession(t, store, "word-tier", "deep-page", "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "word-tier", 0, "user", "rounding invoice", "2026-05-01T10:00:00Z", false)
	tracer := &contentPageTracer{}
	reader := tracedContentReader(t, store, tracer)
	page, err := reader.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "invoice rounding", Project: "deep-page", Cursor: 4, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	assert.Equal(t, "page-4", page.Matches[0].SessionID)
	assert.Equal(t, "page-5", page.Matches[1].SessionID)
	assert.Equal(t, 6, page.NextCursor)
	assert.EqualValues(t, 3, tracer.rows)
	page, err = reader.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "invoice rounding", Project: "deep-page", Cursor: 6, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	assert.Equal(t, "page-6", page.Matches[0].SessionID)
	assert.Equal(t, "word-tier", page.Matches[1].SessionID)
	assert.Equal(t, 2, page.Matches[1].MatchedWords)
	assert.Zero(t, page.NextCursor)
}

func TestSearchContentExcludeActiveSince(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	for _, f := range []struct{ id, ended string }{
		{"active", "2024-06-15T11:59:00Z"},
		{"boundary", "2024-06-15T07:50:00-04:00"},
		{"idle", "2024-06-15T10:00:00Z"},
	} {
		insertCSSession(t, store, f.id, "project-a", "claude", "2024-06-15T10:00:00Z", f.ended)
		insertCSMessage(t, store, f.id, 0, "user", "needle", "2024-06-15T11:59:00Z", false)
	}
	for _, mode := range []string{"substring", "regex", "fts", "terms"} {
		t.Run(mode, func(t *testing.T) {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: "needle", Mode: mode, Limit: 2, ExcludeActiveSince: time.Date(2024, 6, 15, 11, 50, 0, 0, time.UTC),
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 2)
			assert.ElementsMatch(t, []string{"boundary", "idle"}, []string{page.Matches[0].SessionID, page.Matches[1].SessionID})
			page, err = store.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: "needle", Mode: mode, Limit: 2, ExcludeActiveSince: time.Unix(0, 0),
			})
			require.NoError(t, err)
			assert.Empty(t, page.Matches)
		})
	}
	store.SetVectorSearcher(&hybridFakeSearcher{hits: []db.VectorHit{
		{SessionID: "active"},
		{SessionID: "idle"},
	}})
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			filter := db.ContentSearchFilter{Pattern: "absent keyword", Mode: mode, Limit: 1, ExcludeActiveSince: time.Date(2024, 6, 15, 11, 50, 0, 0, time.UTC)}
			page, err := store.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "idle", page.Matches[0].SessionID)
			filter.ExcludeActiveSince = time.Unix(0, 0)
			page, err = store.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			assert.Empty(t, page.Matches)
		})
	}
}

// setupContentSearch creates a fresh schema and returns a *Store pointing
// at it plus a raw *sql.DB for direct inserts.
func setupContentSearch(t *testing.T) *Store {
	t.Helper()
	pgURL := testPGSchemaURL(t, contentSearchSchema)

	if !takeFreshSchemaCopy(t, pgURL, contentSearchSchema) {
		pg, err := Open(t.Context(), pgURL, contentSearchSchema, true)
		require.NoError(t, err, "Open")
		defer pg.Close()

		_, err = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+contentSearchSchema+` CASCADE`)
		require.NoError(t, err, "drop schema")
		require.NoError(t, EnsureSchema(t.Context(), pg, contentSearchSchema), "EnsureSchema")
	}

	store, err := NewStore(t.Context(), pgURL, contentSearchSchema, true)
	require.NoError(t, err, "NewStore")
	t.Cleanup(func() { store.Close() })
	return store
}

// insertCSSession inserts a session into the content-search schema via the
// store's raw DB handle. Sessions need user_message_count > 1 so that the
// one-shot exclusion does not hide them from the default filter.
func insertCSSession(
	t *testing.T, store *Store,
	id, project, agent, startedAt, endedAt string,
) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count, user_message_count)
		VALUES ($1, 'test-machine', $2, $3, 'seed',
			$4::timestamptz, $5::timestamptz, 10, 5)
		ON CONFLICT (id) DO NOTHING`,
		id, project, agent, startedAt, endedAt,
	)
	require.NoError(t, err, "insert session %s", id)
}

func setCSSessionBranch(t *testing.T, store *Store, id, branch string) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(),
		`UPDATE sessions SET git_branch = $1 WHERE id = $2`,
		branch, id,
	)
	require.NoError(t, err, "set session branch %s", id)
}

// insertCSMessage inserts a message; isSystem=true sets is_system.
func insertCSMessage(
	t *testing.T, store *Store,
	sessionID string, ordinal int, role, content, ts string, isSystem bool,
) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO messages
			(session_id, ordinal, role, content, timestamp,
			 content_length, is_system)
		VALUES ($1, $2, $3, $4, $5::timestamptz, $6, $7)
		ON CONFLICT DO NOTHING`,
		sessionID, ordinal, role, content, ts, len(content), isSystem,
	)
	require.NoError(t, err, "insert message ord=%d", ordinal)
}

// insertCSToolCall inserts a tool_call row.
func insertCSToolCall(
	t *testing.T, store *Store,
	sessionID string, messageOrdinal, callIndex int,
	toolName, toolUseID, inputJSON, resultContent string,
) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO tool_calls
			(session_id, message_ordinal, call_index, tool_name,
			 category, tool_use_id, input_json, result_content)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT DO NOTHING`,
		sessionID, messageOrdinal, callIndex, toolName,
		toolName, toolUseID, inputJSON, resultContent,
	)
	require.NoError(t, err, "insert tool_call")
}

// insertCSToolResultEvent inserts a tool_result_event row.
func insertCSToolResultEvent(
	t *testing.T, store *Store,
	sessionID string, messageOrdinal, callIndex, eventIndex int,
	toolUseID, content string,
) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, source, status, content, event_index)
		VALUES ($1, $2, $3, $4, 'stdout', 'ok', $5, $6)
		ON CONFLICT DO NOTHING`,
		sessionID, messageOrdinal, callIndex, toolUseID, content, eventIndex,
	)
	require.NoError(t, err, "insert tool_result_event")
}

// ---- tests ----

// TestPGSearchContentSubstringMessages verifies substring match in messages.
func TestPGSearchContentSubstringMessages(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-m1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-m1", 0, "user",
		"please find the DATABASE_URL value", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-m1", 1, "assistant",
		"no match here", "2026-05-01T10:00:01Z", false)

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "database_url", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches=%+v", got.Matches)
	m := got.Matches[0]
	assert.Equal(t, "cs-m1", m.SessionID)
	assert.Equal(t, "message", m.Location)
	assert.Equal(t, 0, m.Ordinal)
	assert.Equal(t, "user", m.Role)
	assert.Equal(t, "0", m.TranscriptRevision)
	assert.NotEmpty(t, m.Snippet)
	parsed, err := time.Parse(time.RFC3339Nano, m.Timestamp)
	require.NoError(t, err, "match timestamp must be RFC3339Nano, got %q", m.Timestamp)
	want, err := time.Parse(time.RFC3339Nano, "2026-05-01T10:00:00Z")
	require.NoError(t, err)
	assert.True(t, want.Equal(parsed),
		"match timestamp must equal the inserted instant, want %v got %v", want, parsed)
}

func TestPGSearchContentDateFilterUsesRequestedTimezone(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	for _, row := range []struct {
		id, started, ended string
	}{
		{"cs-new-york-previous-day", "2024-06-16T01:00:00Z", "2024-06-16T02:00:00Z"},
		{"cs-new-york-requested-day", "2024-06-16T05:00:00Z", "2024-06-16T06:00:00Z"},
	} {
		insertCSSession(t, store, row.id, "proj", "claude", row.started, row.ended)
		insertCSMessage(t, store, row.id, 0, "user",
			"TIMEZONE_NEEDLE", row.started, false)
	}

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "TIMEZONE_NEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Date: "2024-06-16",
		Timezone: "America/New_York", Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "cs-new-york-requested-day", got.Matches[0].SessionID)
}

// TestPGSearchContentRedactsStraddlingSecret pins the PG default (non-reveal)
// guarantee: a secret adjacent to the match that extends past the snippet
// window must not leak; reveal opts out and shows raw bytes.
func TestPGSearchContentRedactsStraddlingSecret(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	pem := "-----BEGIN RSA PRIVATE KEY-----\n" +
		strings.Repeat("MIIBSECRETKEYMATERIAL0123456789ABCDEF\n", 5) +
		"-----END RSA PRIVATE KEY-----"
	insertCSSession(t, store, "cs-sec", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-sec", 0, "user",
		"deploy with this attached key "+pem+" ok", "2026-05-01T10:00:00Z", false)

	ctx := t.Context()
	base := db.ContentSearchFilter{
		Pattern: "attached key", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50, IncludeOneShot: true,
	}
	got, err := store.SearchContent(ctx, base)
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches=%+v", got.Matches)
	assert.NotContains(t, got.Matches[0].Snippet, "SECRETKEYMATERIAL",
		"default snippet leaked key material")

	base.RevealSecrets = true
	rev, err := store.SearchContent(ctx, base)
	require.NoError(t, err, "SearchContent reveal")
	assert.Contains(t, rev.Matches[0].Snippet, "SECRETKEYMATERIAL",
		"reveal snippet should show raw bytes")
}

// TestPGSearchContentSubstringToolInput verifies substring match in tool_input.
func TestPGSearchContentSubstringToolInput(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-ti1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-ti1", 0, "assistant",
		"running it", "2026-05-01T10:00:00Z", false)
	insertCSToolCall(t, store, "cs-ti1", 0, 0,
		"Bash", "tu1", `{"command":"printenv"}`, "output here")

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "printenv", Mode: "substring",
		Sources: []string{"tool_input"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches=%+v", got.Matches)
	m := got.Matches[0]
	assert.Equal(t, "tool_input", m.Location)
	assert.Equal(t, "Bash", m.ToolName)
}

// TestPGSearchContentSubstringToolResult verifies substring match in tool_result
// result_content (no events -> result_content branch).
func TestPGSearchContentSubstringToolResult(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-tr1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-tr1", 0, "assistant",
		"running it", "2026-05-01T10:00:00Z", false)
	insertCSToolCall(t, store, "cs-tr1", 0, 0,
		"Bash", "tu1", `{"command":"ls"}`, "AWS_SECRET=topsecretvalue123")

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "topsecretvalue", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches=%+v", got.Matches)
	assert.Equal(t, "tool_result", got.Matches[0].Location)

	store.cockroach = true
	got, err = store.SearchContent(ctx, db.ContentSearchFilter{Pattern: `"topsecretvalue"`, Mode: "substring", Sources: []string{"tool_result"}, Limit: 50})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
}

// TestPGSearchContentToolResultEvents verifies that the tool_result_events
// branch is searched.
func TestPGSearchContentToolResultEvents(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-tre1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-tre1", 0, "assistant",
		"running it", "2026-05-01T10:00:00Z", false)
	// tool_call with no result_content but has a result event.
	insertCSToolCall(t, store, "cs-tre1", 0, 0,
		"Bash", "tu1", `{"command":"ls"}`, "")
	insertCSToolResultEvent(t, store, "cs-tre1", 0, 0, 0,
		"tu1", "EVENTNEEDLE in event output")

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "EVENTNEEDLE", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1, "matches=%+v", got.Matches)
	assert.Equal(t, "tool_result", got.Matches[0].Location)
}

func TestPGToolSearchInlineImages(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	ctx := t.Context()
	pg := store.DB()
	insertCSSession(t, store, "images", "project", "codex",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	image := "data:image/png;base64," + strings.Repeat("payloadA", 1<<17)
	content := "before (" + image + ") middle (" + image + ") after"
	short := "caption (data:image/png;base64," + strings.Repeat("payloadA", 50) + ")"
	insertCSMessage(t, store, "images", 0, "assistant", short, "2026-05-01T10:00:00Z", false)
	_, err := pg.ExecContext(ctx, "UPDATE messages SET thinking_text=$1, dialogue_text=content", short)
	require.NoError(t, err)
	insertCSToolCall(t, store, "images", 0, 0, "exec", "call", "{}", "")
	insertCSToolCall(t, store, "images", 0, 1, "exec", "summary", short, short)
	insertCSToolResultEvent(t, store, "images", 0, 0, 0, "call", content)
	search := func(mode, pattern string) []db.ContentMatch {
		t.Helper()
		page, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: pattern, Mode: mode, Sources: []string{"messages", "thinking", "tool_input", "tool_result"},
		})
		require.NoError(t, err)
		return page.Matches
	}
	require.Empty(t, search("substring", "payloadA"))
	require.NoError(t, RunServeMaintenance(ctx, pg, contentSearchSchema, serveBaseSchemaResult{}))
	for _, index := range toolSearchIndexesPG {
		require.False(t, pgIndexValid(ctx, pg, contentSearchSchema, index.name))
	}
	// Reproduce an existing installation, including the expression index
	// on dialogue. Background maintenance should replace all six in place.
	indexes := slices.Concat(contentSearchIndexesPG, toolSearchIndexesPG)
	for _, index := range indexes {
		_, err := pg.ExecContext(ctx, "DROP INDEX IF EXISTS "+index.name)
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, "CREATE INDEX "+index.name+" ON "+index.table+" USING gin (("+index.column+") gin_trgm_ops)")
		require.NoError(t, err)
	}
	require.NoError(t, RunServeMaintenance(ctx, pg, contentSearchSchema, serveBaseSchemaResult{}))
	for _, index := range indexes {
		ready, err := trigramIndexReady(ctx, pg, contentSearchSchema, index)
		require.NoError(t, err)
		require.True(t, ready, index.name)
	}
	for _, mode := range []string{"substring", "literal", "regex"} {
		assert.Empty(t, search(mode, "payloadA"), mode)
		// Message, thinking, tool input, and the separate call summary.
		require.Len(t, search(mode, "caption"), 4, mode)
		for _, word := range []string{"before", "middle", "after"} {
			matches := search(mode, word)
			require.Len(t, matches, 1, mode)
			assert.Contains(t, matches[0].Snippet, word)
			assert.NotContains(t, matches[0].Snippet, "payloadA")
		}
	}
	var stored string
	require.NoError(t, pg.QueryRowContext(ctx, "SELECT content FROM tool_result_events").Scan(&stored))
	assert.Equal(t, content, stored)
}

// TestPGSearchContentToolResultDedup verifies dedup: when a tool_use_id has
// result events, only the events branch matches, not result_content.
func TestPGSearchContentToolResultDedup(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-dup1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-dup1", 0, "assistant",
		"running it", "2026-05-01T10:00:00Z", false)
	// result_content also contains the needle — but the call has an event,
	// so the NOT EXISTS guard should suppress the result_content branch.
	insertCSToolCall(t, store, "cs-dup1", 0, 0,
		"Bash", "tu1", `{"command":"echo"}`,
		"DUPNEEDLE in result_content")
	insertCSToolResultEvent(t, store, "cs-dup1", 0, 0, 0,
		"tu1", "DUPNEEDLE in event")

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "DUPNEEDLE", Mode: "substring",
		Sources: []string{"tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	// Should be exactly 1 match (from the event, not result_content).
	require.Len(t, got.Matches, 1, "dedup: matches=%+v", got.Matches)
}

// TestPGSearchContentSourcesSelector verifies that searching only "messages"
// does not return tool_input or tool_result hits.
func TestPGSearchContentSourcesSelector(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-src1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-src1", 0, "assistant",
		"running it", "2026-05-01T10:00:00Z", false)
	insertCSToolCall(t, store, "cs-src1", 0, 0,
		"Bash", "tu1", `{"command":"SRCNEEDLE"}`, "SRCNEEDLE in result")

	ctx := t.Context()
	// Only messages — must not match tool_input or tool_result.
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "SRCNEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	assert.Empty(t, got.Matches,
		"messages-only source returned tool match")

	// Both tool sources — must match.
	all, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "SRCNEEDLE", Mode: "substring",
		Sources: []string{"tool_input", "tool_result"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent all")
	assert.NotEmpty(t, all.Matches,
		"expected matches when sources include tool_input/tool_result")
}

// TestPGSearchContentExcludeSystem verifies that is_system=true messages are
// excluded when ExcludeSystem=true.
func TestPGSearchContentExcludeSystem(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-sys1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	// is_system = true
	insertCSMessage(t, store, "cs-sys1", 0, "user",
		"SYSNEEDLE in a system message", "2026-05-01T10:00:00Z", true)

	ctx := t.Context()
	// Default (ExcludeSystem=false) should find it.
	with, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "SYSNEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent with system")
	assert.Len(t, with.Matches, 1)

	// ExcludeSystem=true should suppress it.
	without, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "SYSNEEDLE", Mode: "substring",
		Sources: []string{"messages"}, ExcludeSystem: true, Limit: 50,
	})
	require.NoError(t, err, "SearchContent exclude system")
	assert.Empty(t, without.Matches,
		"ExcludeSystem=true should suppress system messages")
}

// TestPGSearchContentExcludeSystemReminderFalseFlag executes the PostgreSQL
// system-prefix predicate against rows whose is_system flag is false. The
// reminder-only row is excluded, while a reminder followed by user content is
// retained, across every message search path that uses this predicate.
func TestPGSearchContentExcludeSystemReminderFalseFlag(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-sys-reminder", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-sys-reminder", 0, "user",
		"PGREMINDER ordinary user content", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-sys-reminder", 1, "user",
		"<system-reminder>PGREMINDER internal</system-reminder>",
		"2026-05-01T10:00:01Z", false)
	insertCSMessage(t, store, "cs-sys-reminder", 2, "user",
		"<system-reminder>PGREMINDER context</system-reminder>\n\nPGREMINDER prompt",
		"2026-05-01T10:00:02Z", false)

	ctx := t.Context()
	for _, mode := range []string{"substring", "fts", "regex"} {
		t.Run(mode, func(t *testing.T) {
			f := db.ContentSearchFilter{
				Pattern: "PGREMINDER", Mode: mode,
				Sources: []string{"messages"}, Limit: 50,
			}
			all, err := store.SearchContent(ctx, f)
			require.NoError(t, err, "SearchContent %s", mode)
			assert.ElementsMatch(t, []int{0, 1, 2}, messageOrdinals(all),
				"without ExcludeSystem")

			f.ExcludeSystem = true
			filtered, err := store.SearchContent(ctx, f)
			require.NoError(t, err, "SearchContent %s ExcludeSystem", mode)
			assert.ElementsMatch(t, []int{0, 2}, messageOrdinals(filtered),
				"reminder-only false-flag row must be excluded")
		})
	}
}

func TestPGSessionThinkingRegexExcludeSystem(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-thinking-system", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	contents := []string{
		"ordinary content", "\ufeff\u2003This session is being continued",
		"<system-reminder>context</system-reminder>",
		"<system-reminder>unfinished", "", "<system-reminder>context</system-reminder> prompt",
	}
	for i, content := range contents {
		insertCSMessage(t, store, "cs-thinking-system", i, "user", content, "2026-05-01T10:00:00Z", false)
	}
	_, err := store.DB().ExecContext(t.Context(), `UPDATE messages SET thinking_text = 'needle reasoning' WHERE session_id = $1`, "cs-thinking-system")
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "needle", Mode: "regex", Sources: []string{"thinking"}, SessionID: "cs-thinking-system", Limit: 50}
	all, err := store.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{0, 1, 2, 3, 4, 5}, messageOrdinals(all))
	f.ExcludeSystem = true
	filtered, err := store.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{0, 3, 4, 5}, messageOrdinals(filtered))
}

func messageOrdinals(page db.ContentSearchPage) []int {
	ordinals := make([]int, len(page.Matches))
	for i, match := range page.Matches {
		ordinals[i] = match.Ordinal
	}
	return ordinals
}

// TestPGSearchContentProjectFilter verifies the Project session filter.
func TestPGSearchContentProjectFilter(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-pf-a", "alpha", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-pf-a", 0, "user",
		"PROJNEEDLE alpha", "2026-05-01T10:00:00Z", false)
	insertCSSession(t, store, "cs-pf-b", "beta", "claude",
		"2026-05-01T11:00:00Z", "2026-05-01T11:30:00Z")
	insertCSMessage(t, store, "cs-pf-b", 0, "user",
		"PROJNEEDLE beta", "2026-05-01T11:00:00Z", false)

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "PROJNEEDLE", Mode: "substring",
		Sources: []string{"messages"},
		Project: "alpha",
		Limit:   50,
	})
	require.NoError(t, err, "SearchContent project filter")
	for _, m := range got.Matches {
		assert.Equal(t, "alpha", m.Project, "project filter leak")
	}
	assert.NotEmpty(t, got.Matches, "expected matches in alpha project")
}

func TestPGSearchContentGitBranchFilter(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-branch-alpha-main", "alpha", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	setCSSessionBranch(t, store, "cs-branch-alpha-main", "main")
	insertCSMessage(t, store, "cs-branch-alpha-main", 0, "user",
		"BRANCHNEEDLE alpha main", "2026-05-01T10:00:00Z", false)
	insertCSSession(t, store, "cs-branch-alpha-feature", "alpha", "claude",
		"2026-05-01T11:00:00Z", "2026-05-01T11:30:00Z")
	setCSSessionBranch(t, store, "cs-branch-alpha-feature", "feature")
	insertCSMessage(t, store, "cs-branch-alpha-feature", 0, "user",
		"BRANCHNEEDLE alpha feature", "2026-05-01T11:00:00Z", false)
	insertCSSession(t, store, "cs-branch-beta-main", "beta", "claude",
		"2026-05-01T12:00:00Z", "2026-05-01T12:30:00Z")
	setCSSessionBranch(t, store, "cs-branch-beta-main", "main")
	insertCSMessage(t, store, "cs-branch-beta-main", 0, "user",
		"BRANCHNEEDLE beta main", "2026-05-01T12:00:00Z", false)

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern:        "BRANCHNEEDLE",
		Mode:           "substring",
		Sources:        []string{"messages"},
		GitBranch:      db.EncodeBranchFilterToken("alpha", "main"),
		IncludeOneShot: true,
		Limit:          50,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "cs-branch-alpha-main", got.Matches[0].SessionID)
}

// TestPGSearchContentPagination verifies Limit+1 sentinel and NextCursor.
func TestPGSearchContentPagination(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-page", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	for i := 0; i < 3; i++ {
		insertCSMessage(t, store, "cs-page", i, "user",
			"PAGENEEDLE msg", "2026-05-01T10:00:0"+string(rune('0'+i))+"Z", false)
	}

	ctx := t.Context()
	first, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "PAGENEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Limit: 2,
	})
	require.NoError(t, err, "SearchContent page1")
	require.Len(t, first.Matches, 2)
	require.NotZero(t, first.NextCursor, "page1: expected NextCursor to be set")

	second, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "PAGENEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Limit: 2, Cursor: first.NextCursor,
	})
	require.NoError(t, err, "SearchContent page2")
	require.Len(t, second.Matches, 1)
	assert.Zero(t, second.NextCursor, "page2: last page")
}

// TestPGSearchContentPaginationStableAcrossTies seeds one message ordinal that
// yields three hits tying on (session, ordinal): the message body, the tool
// input, and the tool result. The src/row_id tie-break must make page-by-page
// retrieval reproduce the single-page order with no duplicates or gaps.
func TestPGSearchContentPaginationStableAcrossTies(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-tie", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-tie", 0, "assistant",
		"FINDME in message body", "2026-05-01T10:00:00Z", false)
	insertCSToolCall(t, store, "cs-tie", 0, 0,
		"Bash", "tu1", `{"command":"FINDME"}`, "FINDME in result")

	ctx := t.Context()
	base := db.ContentSearchFilter{
		Pattern: "FINDME", Mode: "substring",
		Sources: []string{"messages", "tool_input", "tool_result"},
	}
	full := base
	full.Limit = 50
	all, err := store.SearchContent(ctx, full)
	require.NoError(t, err, "SearchContent full")
	require.Len(t, all.Matches, 3, "tied matches: %+v", all.Matches)
	wantOrder := []string{"message", "tool_input", "tool_result"}
	for i, loc := range wantOrder {
		assert.Equal(t, loc, all.Matches[i].Location, "match %d", i)
	}
	var paged []db.ContentMatch
	for cursor := 0; ; {
		p := base
		p.Limit = 1
		p.Cursor = cursor
		page, err := store.SearchContent(ctx, p)
		require.NoError(t, err, "SearchContent page at cursor %d", cursor)
		paged = append(paged, page.Matches...)
		if page.NextCursor == 0 {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, paged, len(all.Matches), "duplicates or gaps")
	for i := range all.Matches {
		assert.Equal(t, all.Matches[i].Location, paged[i].Location,
			"row %d: paged vs single-page", i)
	}
}

// TestPGSearchContentEmptyToolUseIDNotSuppressed mirrors the SQLite guard: an
// empty-tool_use_id call's result_content must not be suppressed because a
// different empty-ID call in the session has a result event.
func TestPGSearchContentEmptyToolUseIDNotSuppressed(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-empti", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-empti", 0, "assistant",
		"running tools", "2026-05-01T10:00:00Z", false)
	// Call 0: empty tool_use_id, result in result_content, no events.
	insertCSToolCall(t, store, "cs-empti", 0, 0,
		"Bash", "", `{"command":"a"}`, "FINDA in result")
	// Call 1: empty tool_use_id, result delivered as an event.
	insertCSToolCall(t, store, "cs-empti", 0, 1,
		"Bash", "", `{"command":"b"}`, "")
	insertCSToolResultEvent(t, store, "cs-empti", 0, 1, 0, "", "FINDB event")

	ctx := t.Context()
	for _, mode := range []string{"substring", "regex"} {
		got, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "FINDA", Mode: mode,
			Sources: []string{"tool_result"}, Limit: 50,
		})
		require.NoError(t, err, "SearchContent %s", mode)
		require.Len(t, got.Matches, 1,
			"%s: empty-ID result_content suppressed: %+v", mode, got.Matches)
		assert.Equal(t, "tool_result", got.Matches[0].Location)
	}
}

// TestPGContentSearchTrigramIndex verifies EnsureSchema installs the pg_trgm
// extension and the messages.content trigram index that keeps ILIKE content
// search off a sequential scan. Index creation is best-effort, so the check is
// skipped on an instance where pg_trgm cannot be installed.
func TestPGContentSearchTrigramIndex(t *testing.T) {
	t.Parallel()
	// An empty database, so setupContentSearch's own EnsureSchema builds the
	// schema under test instead of reusing a template copy.
	testPGURL(t)
	store := setupContentSearch(t)
	ctx := t.Context()

	var hasExt bool
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`,
	).Scan(&hasExt), "query pg_extension")
	if !hasExt {
		t.Skip("pg_trgm not installable on this instance; index is best-effort")
	}

	var hasIdx bool
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname = $1 AND indexname = 'idx_messages_content_trgm'
		)`, contentSearchSchema,
	).Scan(&hasIdx), "query pg_indexes")
	assert.True(t, hasIdx,
		"idx_messages_content_trgm missing after EnsureSchema")

	// fastupdate=off must be set so the pending list cannot grow
	// unbounded under continuous ingest. The schema bootstrap applies
	// this on every boot (including stores upgraded from an earlier
	// schema that created the index with the default fastupdate=on).
	var fastupdateOff bool
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1
			  FROM pg_class c
			  JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = $1
			   AND c.relname = 'idx_messages_content_trgm'
			   AND 'fastupdate=off' = ANY(c.reloptions)
		)`, contentSearchSchema,
	).Scan(&fastupdateOff), "query pg_class.reloptions")
	assert.True(t, fastupdateOff,
		"idx_messages_content_trgm must have fastupdate=off")
}

// TestPGContentSearchTrigramIndexUpgrade verifies the upgrade path: a store
// whose trigram index was created by an earlier schema with the default
// fastupdate=on gets fastupdate=off reapplied on the next EnsureSchema run.
func TestPGContentSearchTrigramIndexUpgrade(t *testing.T) {
	t.Parallel()
	// An empty database, so setupContentSearch's own EnsureSchema builds the
	// schema under test instead of reusing a template copy.
	testPGURL(t)
	store := setupContentSearch(t)
	ctx := t.Context()

	hasFastupdateOff := func() bool {
		var off bool
		require.NoError(t, store.DB().QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1
				  FROM pg_class c
				  JOIN pg_namespace n ON n.oid = c.relnamespace
				 WHERE n.nspname = $1
				   AND c.relname = 'idx_messages_content_trgm'
				   AND 'fastupdate=off' = ANY(c.reloptions)
			)`, contentSearchSchema,
		).Scan(&off), "query pg_class.reloptions")
		return off
	}

	var hasIdx bool
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname = $1 AND indexname = 'idx_messages_content_trgm'
		)`, contentSearchSchema,
	).Scan(&hasIdx), "query pg_indexes")
	if !hasIdx {
		t.Skip("trigram index not created on this instance; index is best-effort")
	}

	// Simulate an index left behind by the pre-#606 schema, which created
	// it with the PostgreSQL default fastupdate=on.
	_, err := store.DB().ExecContext(ctx,
		`ALTER INDEX idx_messages_content_trgm SET (fastupdate = on)`)
	require.NoError(t, err, "reset index to fastupdate=on")
	require.False(t, hasFastupdateOff(),
		"precondition: index should report fastupdate=on")

	require.NoError(t, EnsureSchema(ctx, store.DB(), contentSearchSchema),
		"rerun EnsureSchema")
	assert.True(t, hasFastupdateOff(),
		"EnsureSchema must reapply fastupdate=off to a pre-existing index")
}

// TestPGSearchContentRegex verifies regex mode.
func TestPGSearchContentRegex(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-re1", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-re1", 0, "user",
		"key AKIA"+"7QHWN2DKR4FYPLJM here", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-re1", 1, "user",
		"no secrets in this line", "2026-05-01T10:00:01Z", false)

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: `AKIA[0-9A-Z]{16}`, Mode: "regex",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent regex")
	require.Len(t, got.Matches, 1)
	assert.Equal(t, 0, got.Matches[0].Ordinal)
}

// TestPGSearchContentRegexInvalid verifies that an invalid pattern returns a
// SearchInputError.
func TestPGSearchContentRegexInvalid(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	ctx := t.Context()
	_, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: `(unclosed`, Mode: "regex",
		Sources: []string{"messages"},
	})
	require.Error(t, err, "expected error for invalid regex")
	var inputErr *db.SearchInputError
	assert.True(t, errors.As(err, &inputErr),
		"expected *SearchInputError, got %T: %v", err, err)
}

func TestPGSearchContentTermsAcrossExchangeAndLiterals(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-terms", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms", 0, "user",
		"deploy alpha%_\\ marker", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms", 1, "assistant",
		"the beta setting is required", "2026-05-01T10:01:00Z", false)
	insertCSMessage(t, store, "cs-terms", 2, "user",
		"alpha appears again", "2026-05-01T10:02:00Z", false)
	insertCSMessage(t, store, "cs-terms", 3, "assistant",
		"gamma only", "2026-05-01T10:03:00Z", false)

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, [2]int{0, 1}, got.Matches[0].OrdinalRange)
	assert.Contains(t, got.Matches[0].Snippet, "alpha")
	assert.Contains(t, got.Matches[0].Snippet, "beta")

	literal, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `alpha%_\ beta`, Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, literal.Matches, 1, "wildcard characters must be literal")

	missing, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha missing", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, missing.Matches)
}

func TestPGSearchContentTermsRequiresOneExchange(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-terms-split", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms-split", 0, "user",
		"first mentions alpha", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms-split", 1, "assistant",
		"plain reply", "2026-05-01T10:01:00Z", false)
	insertCSMessage(t, store, "cs-terms-split", 2, "user",
		"second mentions beta", "2026-05-01T10:02:00Z", false)

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, got.Matches,
		"terms in different exchanges of one session must not match")
}

func TestPGSearchContentTermsIgnoresAssistantPrelude(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-terms-prelude", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms-prelude", 0, "assistant",
		"prelude alpha", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms-prelude", 1, "assistant",
		"carries beta too", "2026-05-01T10:01:00Z", false)
	insertCSMessage(t, store, "cs-terms-prelude", 2, "user",
		"asks about alpha", "2026-05-01T10:02:00Z", false)
	insertCSMessage(t, store, "cs-terms-prelude", 3, "assistant",
		"plain answer", "2026-05-01T10:03:00Z", false)

	// An exchange is a user message plus its ensuing assistant run, so the
	// assistant rows before the first user message form no exchange even when
	// every term occurs among them.
	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, got.Matches,
		"assistant messages before the first user message must not match")

	anchored, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha asks", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, anchored.Matches, 1, "the user-anchored exchange still matches")
	assert.Equal(t, 2, anchored.Matches[0].Ordinal)
}

func TestPGSearchContentTermsSnippetStaysBoundedForDistantTerms(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-terms-long", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms-long", 0, "user",
		"alpha "+strings.Repeat("filler ", 400), "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms-long", 1, "assistant",
		strings.Repeat("padding ", 400)+"beta", "2026-05-01T10:01:00Z", false)

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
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

func TestPGSearchContentTermsScopeExactFiltersAndPaging(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	for _, session := range []struct {
		id, project, branch, ended string
		sidechain                  bool
	}{
		{"cs-terms-top-new", "proj", "feature/memory", "2026-05-01T12:00:00Z", false},
		{"cs-terms-side-newest", "proj", "feature/memory", "2026-05-01T13:00:00Z", true},
		{"cs-terms-top-old", "proj", "main", "2026-05-01T11:00:00Z", false},
	} {
		insertCSSession(t, store, session.id, session.project, "claude",
			"2026-05-01T10:00:00Z", session.ended)
		setCSSessionBranch(t, store, session.id, session.branch)
		insertCSMessage(t, store, session.id, 0, "user", "alpha", session.ended, false)
		insertCSMessage(t, store, session.id, 1, "assistant", "beta", session.ended, false)
		if session.sidechain {
			_, err := store.DB().ExecContext(t.Context(),
				`UPDATE messages SET is_sidechain = TRUE WHERE session_id = $1`, session.id)
			require.NoError(t, err)
		}
	}

	all, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "all", Limit: 50,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, all.Matches, 3)
	assert.Equal(t, []string{"cs-terms-top-new", "cs-terms-top-old", "cs-terms-side-newest"},
		[]string{all.Matches[0].SessionID, all.Matches[1].SessionID, all.Matches[2].SessionID})

	exact, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "top", Limit: 1,
		SessionID: "cs-terms-top-new", GitBranchExact: "feature/memory",
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, exact.Matches, 1)
	assert.Equal(t, "cs-terms-top-new", exact.Matches[0].SessionID)

	first, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "top", Limit: 1,
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.NotZero(t, first.NextCursor)
	second, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Scope: "top", Limit: 1,
		Cursor: first.NextCursor, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, second.Matches, 1)
	assert.Equal(t, "cs-terms-top-old", second.Matches[0].SessionID)
}

// TestPGSearchContentUnknownSource verifies that an unknown source name
// returns a SearchInputError.
func TestPGSearchContentUnknownSource(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	ctx := t.Context()
	_, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "x", Mode: "substring",
		Sources: []string{"messages", "bogus"},
	})
	require.Error(t, err, "expected error for unknown source name")
	var inputErr *db.SearchInputError
	assert.True(t, errors.As(err, &inputErr),
		"expected *SearchInputError, got %T: %v", err, err)
}

// TestPGSearchContentSnippetPresent verifies that the snippet field is
// populated with content surrounding the match.
func TestPGSearchContentSnippetPresent(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "cs-snip", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-snip", 0, "user",
		"the secret key is SNIPNEEDLE and nothing more", "2026-05-01T10:00:00Z", false)

	ctx := t.Context()
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "SNIPNEEDLE", Mode: "substring",
		Sources: []string{"messages"}, Limit: 50,
	})
	require.NoError(t, err, "SearchContent")
	require.Len(t, got.Matches, 1)
	assert.NotEmpty(t, got.Matches[0].Snippet)
}

// insertCSChildSession inserts a child session (relationship_type=subagent)
// linked to parentID. message_count and user_message_count > 1 avoid one-shot
// exclusion when the filter requires it.
func insertCSChildSession(
	t *testing.T, store *Store,
	id, project, agent, parentID, startedAt, endedAt string,
) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 parent_session_id, relationship_type,
			 started_at, ended_at, message_count, user_message_count)
		VALUES ($1, 'test-machine', $2, $3, 'child-seed',
			$4, 'subagent',
			$5::timestamptz, $6::timestamptz, 10, 5)
		ON CONFLICT (id) DO NOTHING`,
		id, project, agent, parentID, startedAt, endedAt,
	)
	require.NoError(t, err, "insert child session %s", id)
}

// TestPGSearchContentIncludeChildren verifies that IncludeChildren=true
// surfaces tool_input and tool_result matches from child (subagent) sessions,
// while IncludeChildren=false excludes them. The scoped CTE wraps only the
// sessions table, so id is unambiguous in the tool-table JOINs.
func TestPGSearchContentIncludeChildren(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)

	// Parent session (non-child, passes root filter).
	insertCSSession(t, store, "ic-parent", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "ic-parent", 0, "assistant",
		"parent running tool", "2026-05-01T10:00:00Z", false)

	// Child session linked to the parent.
	insertCSChildSession(t, store, "ic-child", "proj", "claude",
		"ic-parent", "2026-05-01T10:05:00Z", "2026-05-01T10:25:00Z")
	// Message needed so the JOIN in tool branches can resolve the timestamp.
	insertCSMessage(t, store, "ic-child", 0, "assistant",
		"child running tool", "2026-05-01T10:05:00Z", false)
	insertCSToolCall(t, store, "ic-child", 0, 0,
		"Bash", "child-tu1",
		`{"command":"CHILDNEEDLE"}`, "CHILDNEEDLE in result")

	// Also add a tool_result_events row for the child to cover that branch.
	insertCSChildSession(t, store, "ic-child2", "proj", "claude",
		"ic-parent", "2026-05-01T10:10:00Z", "2026-05-01T10:20:00Z")
	insertCSMessage(t, store, "ic-child2", 0, "assistant",
		"child2 running tool", "2026-05-01T10:10:00Z", false)
	insertCSToolCall(t, store, "ic-child2", 0, 0,
		"Bash", "child2-tu1", `{"command":"ls"}`, "")
	insertCSToolResultEvent(t, store, "ic-child2", 0, 0, 0,
		"child2-tu1", "CHILDNEEDLE in event output")

	ctx := t.Context()

	// --- IncludeChildren=true: child tool_input match must be found ---
	withChildren, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern:         "CHILDNEEDLE",
		Mode:            "substring",
		Sources:         []string{"tool_input", "tool_result"},
		Limit:           50,
		IncludeChildren: true,
		IncludeOneShot:  true,
	})
	require.NoError(t, err, "SearchContent IncludeChildren=true")

	var foundToolInput, foundToolResult bool
	for _, m := range withChildren.Matches {
		if m.SessionID == "ic-child" && m.Location == "tool_input" {
			foundToolInput = true
		}
		if m.SessionID == "ic-child2" && m.Location == "tool_result" {
			foundToolResult = true
		}
	}
	assert.True(t, foundToolInput,
		"IncludeChildren=true: child tool_input match not found; matches=%+v",
		withChildren.Matches)
	assert.True(t, foundToolResult,
		"IncludeChildren=true: child tool_result event match not found; matches=%+v",
		withChildren.Matches)

	// --- IncludeChildren=false: child matches must be absent ---
	withoutChildren, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern:         "CHILDNEEDLE",
		Mode:            "substring",
		Sources:         []string{"tool_input", "tool_result"},
		Limit:           50,
		IncludeChildren: false,
		IncludeOneShot:  true,
	})
	require.NoError(t, err, "SearchContent IncludeChildren=false")
	for _, m := range withoutChildren.Matches {
		assert.NotContains(t, []string{"ic-child", "ic-child2"}, m.SessionID,
			"IncludeChildren=false: child session %q appeared in results", m.SessionID)
	}
}

func TestPGSearchContentExactSessionIncludesChild(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "exact-parent", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSChildSession(t, store, "exact-child", "proj", "claude",
		"exact-parent", "2026-05-01T10:05:00Z", "2026-05-01T10:25:00Z")
	setCSSessionBranch(t, store, "exact-child", "feature/memory")
	insertCSMessage(t, store, "exact-child", 0, "user",
		"EXACTCHILDNEEDLE", "2026-05-01T10:05:00Z", false)

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "EXACTCHILDNEEDLE", Mode: "substring",
		Sources: []string{"messages"}, SessionID: "exact-child",
		GitBranchExact: "feature/memory", IncludeOneShot: true, Limit: 50,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "exact-child", got.Matches[0].SessionID)
}

func TestPGSearchContentExcludeSession(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	insertCSSession(t, store, "keep", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSSession(t, store, "drop", "proj", "claude",
		"2026-05-01T11:00:00Z", "2026-05-01T11:30:00Z")
	insertCSMessage(t, store, "keep", 0, "user",
		"needle in keep", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "drop", 0, "user",
		"needle in drop", "2026-05-01T11:00:00Z", false)

	got, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "needle", Mode: "substring",
		Sources: []string{"messages"}, Limit: 1,
		ExcludeSessionIDs: []string{"drop"},
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1, "excluded id must not consume the page")
	assert.Equal(t, "keep", got.Matches[0].SessionID)
}

func TestSearch_DateRange(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	fixtures := []struct{ id, start, end string }{
		{"early", "2024-06-01T10:00:00Z", "2024-06-01T11:00:00Z"},
		{"boundary", "2024-06-02T23:59:59Z", "2024-06-02T23:59:59Z"},
		{"late", "2024-06-03T00:00:00Z", "2024-06-03T01:00:00Z"},
		{"spanning", "2024-06-01T23:00:00Z", "2024-06-03T01:00:00Z"},
	}
	for _, f := range fixtures {
		insertCSSession(t, store, f.id, "project-a", "codex", f.start, f.end)
		insertCSMessage(t, store, f.id, 0, "user", "datefilter message", f.start, false)
		_, err := store.DB().ExecContext(t.Context(), "UPDATE sessions SET display_name = 'datefilter name' WHERE id = $1", f.id)
		require.NoError(t, err)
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
				filter := db.SearchFilter{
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

func TestPGSearchContentLongFoldedRegex(t *testing.T) {
	store := setupContentSearch(t)
	for _, project := range []string{"project-a", "project-b"} {
		insertCSSession(t, store, project, project, "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
		insertCSMessage(t, store, project, 0, "user", "short message", "2026-05-01T10:00:00Z", false)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	page, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: `(?i)` + strings.Repeat("a", 70000), Mode: "regex", Project: "project-a", Sources: []string{"messages"}, Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}

func TestPGToolSearchInputPatterns(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	for _, session := range []string{"tool-scope-a", "tool-scope-b"} {
		insertCSSession(t, store, session, "tool-project", "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
		for ordinal := range 2 {
			insertCSMessage(t, store, session, ordinal, "assistant", "running", "2026-05-01T10:00:00Z", false)
			insertCSToolCall(t, store, session, ordinal, 0, "Bash", fmt.Sprintf("%s-%d", session, ordinal), `{"command":"needle search 123 ab !!!"}`, "")
		}
	}
	_, err := store.DB().ExecContext(t.Context(), `UPDATE messages SET is_sidechain = true WHERE session_id='tool-scope-a' AND ordinal=1`)
	require.NoError(t, err)
	for _, query := range []struct{ mode, pattern string }{{"substring", "needle"}, {"substring", "ne"}, {"substring", "!!!"}, {"regex", "!!!"}, {"regex", "needle"}, {"regex", "ab"}, {"regex", "[0-9]+"}} {
		t.Run(query.mode+"/"+query.pattern, func(t *testing.T) {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: query.pattern, Mode: query.mode, Sources: []string{"tool_input"}, SessionID: "tool-scope-a", Scope: "top", Limit: 50})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "tool-scope-a", page.Matches[0].SessionID)
			assert.Equal(t, 0, page.Matches[0].Ordinal)
			assert.Contains(t, page.Matches[0].Snippet, "needle search")
		})
	}
	for _, query := range []struct{ mode, pattern string }{{"substring", "needle"}, {"substring", "!!!"}, {"regex", "needle"}, {"regex", "ab"}, {"regex", "!!!"}} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: query.pattern, Mode: query.mode, Sources: []string{"tool_input"}, Limit: 50})
		require.NoError(t, err)
		require.Len(t, page.Matches, 4)
	}
}

func TestPGToolSearchScopedInputWork(t *testing.T) {
	store := setupContentSearch(t)
	pg := store.DB()
	ctx := t.Context()
	require.NoError(t, BuildToolSearchIndexes(ctx, pg, contentSearchSchema, true))
	_, err := pg.ExecContext(ctx, `INSERT INTO sessions(id,machine,project,agent,started_at,message_count,user_message_count)
		SELECT 'scoped-'||n,'machine','project','claude',now(),200,2 FROM generate_series(1,200) n;
		INSERT INTO messages(session_id,ordinal,role,content)
		SELECT 'scoped-'||s,n,'assistant','message' FROM generate_series(1,200) s CROSS JOIN generate_series(1,200) n;
		INSERT INTO tool_calls(session_id,message_ordinal,call_index,tool_name,category,input_json)
		SELECT 'scoped-'||s,n,0,'Read','Read','commonneedle' FROM generate_series(1,200) s CROSS JOIN generate_series(1,200) n;
		ANALYZE sessions; ANALYZE messages; ANALYZE tool_calls`)
	require.NoError(t, err)
	for _, mode := range []string{"substring", "regex"} {
		t.Run(mode, func(t *testing.T) {
			filter := db.ContentSearchFilter{Pattern: "commonneedle", Mode: mode, SessionID: "scoped-1"}
			pb := &paramBuilder{n: 1, args: []any{filter.SessionID}}
			var branch string
			if mode == "regex" {
				branch = pgToolInputCandidateBranch(filter, []db.RegexText{{Text: filter.Pattern}}, pb)
			} else {
				branch = pgToolInputBranch(filter, escapeLike(filter.Pattern), pb)
			}
			var encoded []byte
			err := pg.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) WITH scoped AS (SELECT id FROM sessions WHERE id=$1) SELECT * FROM (`+branch+`) q`, pb.args...).Scan(&encoded)
			require.NoError(t, err)
			var nodes func(json.RawMessage) float64
			nodes = func(data json.RawMessage) float64 {
				var node struct {
					Relation       string            `json:"Relation Name"`
					Rows           float64           `json:"Actual Rows"`
					Filtered       float64           `json:"Rows Removed by Filter"`
					RecheckRemoved float64           `json:"Rows Removed by Index Recheck"`
					Loops          float64           `json:"Actual Loops"`
					Plans          []json.RawMessage `json:"Plans"`
				}
				require.NoError(t, json.Unmarshal(data, &node))
				total := 0.0
				if node.Relation == "tool_calls" {
					total += (node.Rows + node.Filtered + node.RecheckRemoved) * node.Loops
				}
				for _, child := range node.Plans {
					total += nodes(child)
				}
				return total
			}
			var raw []struct {
				Plan json.RawMessage `json:"Plan"`
			}
			require.NoError(t, json.Unmarshal(encoded, &raw))
			require.Len(t, raw, 1)
			require.Less(t, nodes(raw[0].Plan), 1000.0, "scoped search should not read every tool call")
		})
	}
}

func TestPGKeywordIndexes(t *testing.T) {
	t.Setenv("AGENTSVIEW_PG_CJK", "1")
	store := setupContentSearch(t)
	if store.cockroach {
		t.Skip("PostgreSQL only")
	}
	ctx := t.Context()
	pg := store.DB()
	insertCSSession(t, store, "keywords", "project", "claude", "2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	for i, body := range []string{"color correction", "discoloration", "数据库搜索 foo.bar xa検索by", "東京都", "한국어검색 हिन्दीinvoice"} {
		insertCSMessage(t, store, "keywords", i, "user", body, "2026-05-01T10:00:00Z", false)
	}
	check := func(pattern string, ordinal int) {
		t.Helper()
		page, err := store.SearchContent(ctx, db.ContentSearchFilter{Mode: "fts", Pattern: pattern, Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1, pattern)
		assert.Equal(t, ordinal, page.Matches[0].Ordinal, pattern)
	}
	check("color", 0)
	check("invoice", 4)
	check("搜索", 2)
	_, err := pg.ExecContext(ctx, `INSERT INTO messages(session_id, ordinal, role, content)
		SELECT 'keywords', 5, 'user', string_agg(md5(i::text),' ') || ' tailkeyword'
		FROM generate_series(1,40000) i`)
	require.NoError(t, err)
	check("tailkeyword", 5)
	insertCSMessage(t, store, "keywords", 6, "user", "captiondata:image/png;base64,"+strings.Repeat("A", 200), "2026-05-01T10:00:00Z", false)
	check("caption", 6)
	_, err = pg.ExecContext(ctx, "DROP INDEX "+wordIndex)
	require.NoError(t, err)
	check("tailkeyword", 5)
	check("caption", 6)
	_, err = pg.ExecContext(ctx, `CREATE INDEX idx_messages_keyword_fts ON messages USING gin (
		to_tsvector('simple', CASE WHEN octet_length(COALESCE(dialogue_text, content)) > 262144
		THEN 'oversizekeyworddocument' ELSE regexp_replace(COALESCE(dialogue_text, content)
		COLLATE "C", '[^a-zA-Z0-9]+', ' ', 'g') END))`)
	require.NoError(t, err)
	check("caption", 6)
	syncer := newCacheTestSync(t, testPGURL(t), contentSearchSchema, openResumeArchive(t))
	require.NoError(t, syncer.EnsureSchema(ctx))
	var retired bool
	require.NoError(t, pg.QueryRowContext(ctx, "SELECT to_regclass('idx_messages_keyword_fts') IS NULL").Scan(&retired))
	assert.True(t, retired)
	_, words, _ := searchdb.RouteContentWords(db.ContentSearchFilter{Mode: "fts", Pattern: "color correction"})
	ready, err := store.wordIndexReady(ctx, words)
	require.NoError(t, err)
	require.True(t, ready)
	check("tailkeyword", 5)
	check("caption", 6)
	t.Run("PGroonga", func(t *testing.T) {
		var available bool
		require.NoError(t, pg.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_available_extensions WHERE name='pgroonga')").Scan(&available))
		if !available {
			t.Skip("PGroonga is not available on this server")
		}
		_, err := pg.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS pgroonga WITH SCHEMA public")
		require.NoError(t, err)
		require.True(t, ensureKeywordIndexes(ctx, pg, contentSearchSchema))
		op, err := store.cjkOperator(ctx, "搜索")
		require.NoError(t, err)
		require.NotEmpty(t, op)
		check("搜索", 2)
		check("索", 2)
		check(`"搜索" AND "o.b"`, 2)
		check(`"a検索b"`, 2)
		hits, err := store.fetchHybridKeywordBatchPG(ctx, db.ContentSearchFilter{
			Mode: "hybrid", Pattern: `"搜索" NOT "absent"`,
		}, searchdb.ContentWords{}, false, 10, 0)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, 2, hits[0].ordinal)
		check("京都", 3)
		check("검색", 4)
		page, err := store.SearchContent(ctx, db.ContentSearchFilter{Mode: "substring", Pattern: "color", Sources: []string{"messages"}})
		require.NoError(t, err)
		require.Len(t, page.Matches, 2)
		_, err = pg.ExecContext(ctx, "DROP INDEX idx_messages_dialogue_pgroonga")
		require.NoError(t, err)
		op, err = store.cjkOperator(ctx, "搜索")
		require.NoError(t, err)
		require.Empty(t, op)
		check("搜索", 2)
	})
}

// Every trigram of the absent hex token occurs in each 2 MiB image.
func BenchmarkPGToolSearchInlineImages(b *testing.B) {
	for _, images := range []int{2, 16} {
		b.Run(fmt.Sprintf("images=%d", images), func(b *testing.B) {
			ctx := b.Context()
			_, store := prepareUsageSchema(b, contentSearchSchema)
			pg := store.DB()
			_, err := pg.ExecContext(ctx, `
				INSERT INTO sessions(id,machine,project,agent,started_at,message_count,user_message_count)
				VALUES ('images','machine','project','codex',now(),20000,2);
				INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,source,status,content)
				SELECT 'images',n,'stdout','ok','ordinary output '||n FROM generate_series(1,20000) n`)
			require.NoError(b, err)
			_, err = pg.ExecContext(ctx, `
				INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,source,status,content)
				SELECT 'images',20000+n,'stdout','ok','data:image/png;base64,'||payload
				FROM generate_series(1,$1::int) n CROSS JOIN
				(SELECT string_agg(md5(i::text),'') AS payload FROM generate_series(1,65536) i) img`, images)
			require.NoError(b, err)
			require.NoError(b, BuildToolSearchIndexes(ctx, pg, contentSearchSchema, true))
			_, err = pg.ExecContext(ctx, `ANALYZE sessions, tool_result_events`)
			require.NoError(b, err)
			filter := db.ContentSearchFilter{Pattern: "abcdef9876543210", Mode: "substring", Sources: []string{"tool_result"}}
			for b.Loop() {
				page, err := store.SearchContent(ctx, filter)
				require.NoError(b, err)
				require.Empty(b, page.Matches)
			}
		})
	}
}
