//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

// TestPGTermsSearchParity checks that the PostgreSQL terms query returns the
// SQLite archive's exchanges for exchange shapes where finding an exchange's
// bounds from one term's hits could go wrong: branches interleaved in one
// session, user rows that are system messages, assistant rows before the
// first user message, a hit far from its exchange's start, and terms whose
// hit counts pick different anchors.
func TestPGTermsSearchParity(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview_terms_parity")
	type msg struct {
		role, text, dialogue          string
		sidechain, sys, emptyDialogue bool
	}
	seed := func(id, ended string, msgs []msg, opts ...func(*db.Session)) {
		t.Helper()
		dbtest.SeedSession(t, local, id, "terms-parity", append([]func(*db.Session){func(s *db.Session) {
			s.EndedAt = &ended
			s.MessageCount = len(msgs)
			s.UserMessageCount = 2
		}}, opts...)...)
		rows := make([]db.Message, len(msgs))
		for i, m := range msgs {
			rows[i] = db.Message{
				SessionID: id, Ordinal: i, Role: m.role, Content: m.text,
				Timestamp:   fmt.Sprintf("2026-05-20T10:%02d:00Z", i),
				IsSidechain: m.sidechain, IsSystem: m.sys,
			}
			if m.dialogue != "" || m.emptyDialogue {
				rows[i].DialogueText = &m.dialogue
			}
		}
		require.NoError(t, local.ReplaceSessionMessages(ctx, id, rows))
	}
	seed("interleaved", "2026-05-20T12:00:09Z", []msg{
		{role: "user", text: "alpha main question"},
		{role: "user", text: "beta side question", sidechain: true},
		{role: "assistant", text: "gamma side answer", sidechain: true},
		{role: "assistant", text: "beta main answer"},
		{role: "user", text: "<command-name>gamma</command-name>"},
		{role: "assistant", text: "gamma after a command row"},
		{role: "assistant", text: "delta flagged system", sys: true},
	})
	seed("prelude", "2026-05-20T12:00:08Z", []msg{
		{role: "assistant", text: "alpha beta before any user"},
		{role: "user", text: "delta asks"},
		{role: "assistant", text: "alpha replies"},
	})
	// kappa occurs only in rows that are not dialogue, so theta, the rarer
	// term, anchors and the kappa check must skip those rows.
	seed("hidden", "2026-05-20T12:00:10Z", []msg{
		{role: "user", text: "theta question"},
		{role: "assistant", text: "kappa flagged system", sys: true},
		{role: "user", text: "<command-name>kappa</command-name>"},
		{role: "assistant", text: "plain answer"},
	})
	// The assistant's content holds a tool rendering its dialogue text
	// omits; terms match dialogue text where a message has it.
	seed("dialogue", "2026-05-20T12:00:11Z", []msg{
		{role: "user", text: "plain question"},
		{role: "assistant", text: "spoken answer [tool: toolword]", dialogue: "spoken answer"},
		{role: "assistant", text: "[tool: silentword]", emptyDialogue: true},
	}, func(s *db.Session) {
		name := "Dialogue session"
		s.DisplayName = &name
	})
	long := []msg{{role: "user", text: "opening question"}}
	for i := range 30 {
		text := fmt.Sprintf("step %d", i)
		switch i {
		case 4:
			text += " alpha"
		case 28:
			text += " zeta"
		}
		long = append(long, msg{role: "assistant", text: text})
	}
	long = append(long, msg{role: "user", text: "zeta again"}, msg{role: "assistant", text: "no other term"})
	seed("long-run", "2026-05-20T12:00:07Z", long)
	for i := range 5 {
		seed(fmt.Sprintf("paged-%d", i), fmt.Sprintf("2026-05-20T12:00:0%dZ", i), []msg{
			{role: "user", text: "alpha"},
			{role: "assistant", text: "beta"},
			{role: "user", text: "Alpha again"},
			{role: "assistant", text: "BETA again"},
		})
	}
	parent := "paged-0"
	seed("child", "2026-05-20T12:00:06Z", []msg{
		{role: "user", text: "alpha from the parent"},
		{role: "assistant", text: "beta in the child"},
	}, func(s *db.Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = &parent
	})
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Machine is left out: push renames the local machine.
	type match struct {
		Session, Project, Agent      string
		Ordinal                      int
		Range                        [2]int
		Timestamp, Snippet           string
		Subordinate, Sidechain       bool
		Role, Location, Relationship string
		Parent                       string
		DisplayName                  *string
		TranscriptRevision           string
	}
	page := func(p db.ContentSearchPage) ([]match, int) {
		out := make([]match, len(p.Matches))
		for i, m := range p.Matches {
			out[i] = match{
				m.SessionID, m.Project, m.Agent, m.Ordinal, m.OrdinalRange,
				m.Timestamp, m.Snippet, m.Subordinate, m.Sidechain, m.Role, m.Location,
				m.Relationship, m.ParentSessionID, m.DisplayName, m.TranscriptRevision,
			}
		}
		return out, p.NextCursor
	}
	// direct runs the PostgreSQL query with a given plan, since the probe
	// picks one plan per search and this fixture's scope is small.
	direct := func(t *testing.T, f db.ContentSearchFilter, plan db.TermsPlanPG) db.ContentSearchPage {
		t.Helper()
		terms := db.ParseContentSearchTerms(f.Pattern)
		query, args := db.BuildTermsSearchSQLPG(f, terms, plan, store.sessionDialect())
		rows, err := store.DB().QueryContext(t.Context(), query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var timestamp *time.Time
		got, err := db.ScanTermsMatches(rows, f, terms, &timestamp, func() string {
			if timestamp == nil {
				return ""
			}
			return FormatISO8601(*timestamp)
		})
		require.NoError(t, err)
		return got
	}
	found := 0
	for _, pattern := range []string{
		"alpha beta", "beta alpha", "ALPHA Beta", "beta gamma", "alpha gamma",
		"gamma command", "alpha delta", "delta asks", "zeta alpha", "zeta opening",
		"alpha beta gamma", "alpha absent", "alpha", "theta kappa", "theta question",
		"plain toolword", "plain spoken", "plain silentword", "step opening", "step zeta", "step 4",
	} {
		for _, scope := range []string{"", "top", "subordinate", "all"} {
			for _, cursor := range []int{0, 2, 5} {
				f := db.ContentSearchFilter{
					Pattern: pattern, Mode: "terms", Project: "terms-parity",
					Scope: scope, Limit: 3, Cursor: cursor,
				}
				t.Run(fmt.Sprintf("%s/%s/%d", pattern, scope, cursor), func(t *testing.T) {
					want, err := local.SearchContent(t.Context(), f)
					require.NoError(t, err)
					wantMatches, wantNext := page(want)
					got, err := store.SearchContent(t.Context(), f)
					require.NoError(t, err)
					gotMatches, gotNext := page(got)
					assert.Equal(t, wantMatches, gotMatches)
					assert.Equal(t, wantNext, gotNext)
					// Every anchor and both ways of reading it return
					// the same rows.
					for anchor := range db.ParseContentSearchTerms(pattern) {
						for _, scan := range []bool{false, true} {
							plan := db.TermsPlanPG{Anchor: anchor, ScanScope: scan}
							gotMatches, gotNext := page(direct(t, f, plan))
							assert.Equal(t, wantMatches, gotMatches, "plan %+v", plan)
							assert.Equal(t, wantNext, gotNext, "plan %+v", plan)
						}
					}
					found += len(wantMatches)
				})
			}
		}
	}
	// Guard against a fixture that matches nothing on either backend.
	assert.Greater(t, found, 40)
}

// TestPGTermsSearchLeavesBorrowedTransactionSettings checks that a terms
// search inside a caller's read transaction, as hosted reads run it, restores
// the JIT setting it turns off for its own query.
func TestPGTermsSearchLeavesBorrowedTransactionSettings(t *testing.T) {
	t.Parallel()
	store := setupContentSearch(t)
	if store.cockroach {
		t.Skip("CockroachDB has no jit setting")
	}
	insertCSSession(t, store, "cs-terms-tx", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms-tx", 0, "user", "alpha", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms-tx", 1, "assistant", "beta", "2026-05-01T10:01:00Z", false)
	tx, err := store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), "SET LOCAL jit = on")
	require.NoError(t, err)

	got, err := store.readView(tx).SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	var jit string
	require.NoError(t, tx.QueryRowContext(t.Context(), "SHOW jit").Scan(&jit))
	assert.Equal(t, "on", jit)
}

// TestPGTermsSearchProbesOnlyWithTrigramIndex checks that a terms search over
// a large scope counts terms across the archive only when the trigram index
// can serve the counts; without it each count would read every message.
func TestPGTermsSearchProbesOnlyWithTrigramIndex(t *testing.T) {
	store := setupContentSearch(t)
	if store.cockroach {
		t.Skip("CockroachDB skips the probe")
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	insertCSSession(t, store, "cs-terms-probe", "proj", "claude",
		"2026-05-01T10:00:00Z", "2026-05-01T10:30:00Z")
	insertCSMessage(t, store, "cs-terms-probe", 0, "user", "alpha", "2026-05-01T10:00:00Z", false)
	insertCSMessage(t, store, "cs-terms-probe", 1, "assistant", "beta", "2026-05-01T10:01:00Z", false)
	// The scope's size comes from message_count, so a large count stands
	// in for a large archive.
	_, err := store.DB().ExecContext(t.Context(),
		`UPDATE sessions SET message_count = $1 WHERE id = 'cs-terms-probe'`, db.TermsRareHitsPG+1000)
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "alpha beta", Mode: "terms", Limit: 50, IncludeOneShot: true}
	probe := func() map[string]attribute.Value {
		t.Helper()
		recorder.Reset()
		got, err := store.SearchContent(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, got.Matches, 1)
		for _, span := range recorder.Ended() {
			if span.Name() == "postgres.search_content_terms.probe" {
				attrs := map[string]attribute.Value{}
				for _, kv := range span.Attributes() {
					attrs[string(kv.Key)] = kv.Value
				}
				return attrs
			}
		}
		require.Fail(t, "no probe span")
		return nil
	}

	_, err = store.DB().ExecContext(t.Context(), `DROP INDEX IF EXISTS idx_messages_dialogue_trgm`)
	require.NoError(t, err)
	without := probe()
	assert.False(t, without["search.trigram_index"].AsBool())
	assert.NotContains(t, without, "search.term_hits")

	if err := createContentSearchIndexesPG(t.Context(), store.DB()); err != nil {
		var hasExtension bool
		require.NoError(t, store.DB().QueryRowContext(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`,
		).Scan(&hasExtension))
		require.False(t, hasExtension, "index build failed with pg_trgm installed: %v", err)
		t.Skip("pg_trgm not installable on this instance; the index is best-effort")
	}
	with := probe()
	assert.True(t, with["search.trigram_index"].AsBool())
	assert.Equal(t, []int64{1, 1}, with["search.term_hits"].AsInt64Slice())

	// Under a row security policy, as on hosted mirrors, ILIKE cannot use
	// the index, so the scope query reports it unusable. Superusers bypass
	// policies, so a plain role reads it.
	role := fmt.Sprintf("terms_probe_%x", rand.Uint64())
	_, err = store.DB().ExecContext(t.Context(), `CREATE ROLE "`+role+`" NOSUPERUSER NOBYPASSRLS;
		GRANT USAGE ON SCHEMA `+contentSearchSchema+` TO "`+role+`";
		GRANT SELECT ON ALL TABLES IN SCHEMA `+contentSearchSchema+` TO "`+role+`";
		ALTER TABLE messages ENABLE ROW LEVEL SECURITY;
		CREATE POLICY terms_probe_test ON messages USING (true)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, err := store.DB().ExecContext(ctx, `DROP OWNED BY "`+role+`"`)
		assert.NoError(t, err)
		_, err = store.DB().ExecContext(ctx, `DROP ROLE "`+role+`"`)
		assert.NoError(t, err)
	})
	usable := func(asRole bool) bool {
		t.Helper()
		tx, err := store.DB().BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		if asRole {
			_, err = tx.ExecContext(t.Context(), `SET LOCAL ROLE "`+role+`"`)
			require.NoError(t, err)
		}
		query, args := db.BuildTermsScopeSizeSQLPG(f, store.sessionDialect())
		var scope, archive int64
		var indexed bool
		require.NoError(t, tx.QueryRowContext(t.Context(), query, args...).Scan(&scope, &archive, &indexed))
		return indexed
	}
	assert.True(t, usable(false), "the policy does not apply to the owner")
	assert.False(t, usable(true), "the policy applies to a plain role")

	// A term the probe finds nowhere ends the search with an empty page.
	recorder.Reset()
	missing, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "alpha zzzabsent", Mode: "terms", Limit: 50, IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, missing.Matches)
	assert.NotNil(t, missing.Matches)
	for _, span := range recorder.Ended() {
		assert.NotEqual(t, "postgres.search_content_terms.query", span.Name(),
			"the search query does not run")
	}
}
