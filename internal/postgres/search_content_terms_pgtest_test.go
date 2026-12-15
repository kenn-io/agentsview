//go:build pgtest

package postgres

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		role, text     string
		sidechain, sys bool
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

	type match struct {
		Session        string
		Ordinal        int
		Range          [2]int
		Snippet        string
		Subordinate    bool
		Sidechain      bool
		Role, Location string
	}
	page := func(p db.ContentSearchPage) ([]match, int) {
		out := make([]match, len(p.Matches))
		for i, m := range p.Matches {
			out[i] = match{m.SessionID, m.Ordinal, m.OrdinalRange, m.Snippet, m.Subordinate, m.Sidechain, m.Role, m.Location}
		}
		return out, p.NextCursor
	}
	found := 0
	for _, pattern := range []string{
		"alpha beta", "beta alpha", "ALPHA Beta", "beta gamma", "alpha gamma",
		"gamma command", "alpha delta", "delta asks", "zeta alpha", "zeta opening",
		"alpha beta gamma", "alpha absent", "alpha", "theta kappa", "theta question",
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
					got, err := store.SearchContent(t.Context(), f)
					require.NoError(t, err)
					wantMatches, wantNext := page(want)
					gotMatches, gotNext := page(got)
					assert.Equal(t, wantMatches, gotMatches)
					assert.Equal(t, wantNext, gotNext)
					found += len(wantMatches)
				})
			}
		}
	}
	// Guard against a fixture that matches nothing on either backend.
	assert.Greater(t, found, 40)
}
