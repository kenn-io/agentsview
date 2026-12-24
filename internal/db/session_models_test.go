package db

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/usagefacts"

	"github.com/stretchr/testify/require"
)

func TestSessionModelFilterUsageEventsAndChildren(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "root-other", "proj")
	insertSession(t, d, "root-match", "proj")
	insertSession(t, d, "child-match", "proj", func(s *Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("root-other")
	})
	insertSession(t, d, "child-other", "proj", func(s *Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("root-match")
	})
	insertSession(t, d, "usage-only", "proj")
	withModel := func(sid, model string) Message {
		m := asstMsg(sid, 0, "reply")
		m.Model = model
		return m
	}
	again := withModel("root-match", "target")
	again.Ordinal = 1
	insertMessages(t, d,
		withModel("root-other", "other"),
		withModel("root-match", "target"),
		again,
		withModel("child-match", "target"),
		withModel("child-other", "other"),
		withModel("usage-only", "listing-model"),
	)
	_, err := d.getWriter().Exec(t.Context(),
		`INSERT INTO usage_events(session_id, source, model, input_tokens)
		 VALUES ('usage-only', 'session', 'actual-model', 5)`)
	require.NoError(t, err)

	ids := func(f SessionFilter) []string {
		page, err := d.ListSessions(t.Context(), f)
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}

	page, err := d.ListSessions(t.Context(), SessionFilter{Model: "actual-model"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, "usage-only", page.Sessions[0].ID)
	require.Equal(t, []string{"actual-model", "listing-model"}, page.Sessions[0].Models)

	require.ElementsMatch(t, []string{"root-match", "child-match"},
		ids(SessionFilter{Model: "target", IncludeChildren: true}))
	require.Equal(t, []string{"root-match"},
		ids(SessionFilter{Model: "target"}))

	page, err = d.ListSessions(t.Context(), SessionFilter{Model: "target"})
	require.NoError(t, err)
	require.Equal(t, []string{"target"}, page.Sessions[0].Models)
}

func TestSessionModelsRequireEvidenceOfUse(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "answered", "p")
	insertSession(t, d, "interrupted", "p")
	insertSession(t, d, "cloud", "p")
	insertSession(t, d, "placeholders", "p")
	insertSession(t, d, "user-usage", "p")
	reply := asstMsg("answered", 0, "answer")
	reply.Model = "target"
	prev := asstMsg("interrupted", 0, "previous response")
	prev.Model = "previous"
	prompt := userMsg("interrupted", 1, "stopped before reply")
	prompt.Model = "target"
	syn := asstMsg("placeholders", 0, "interrupted")
	syn.Model = SyntheticModel
	unk := asstMsg("placeholders", 1, "unknown reply")
	unk.Model = usagefacts.UnknownModel
	named := asstMsg("placeholders", 2, "reply")
	named.Model = "gpt-6.1-sol"
	counted := userMsg("user-usage", 0, "prompt with usage")
	counted.TokenUsage = []byte(`{"input_tokens":1}`)
	counted.Model = "user-counted"
	insertMessages(t, d, reply, prev, prompt, syn, unk, named, counted)
	_, err := d.getWriter().Exec(t.Context(), `INSERT INTO usage_events(session_id,source,model,input_tokens,cost_microdollars)
		VALUES ('cloud','session','`+usagefacts.UnknownModel+`',1,500000),
			('cloud','session','unknown',1,500000),
			('cloud','session','real-cloud',1,500000)`)
	require.NoError(t, err)

	match := func(model string) []string {
		page, err := d.ListSessions(t.Context(), SessionFilter{Model: model})
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}
	require.Equal(t, []string{"answered"}, match("target"))
	require.Empty(t, match(usagefacts.UnknownModel))
	require.Empty(t, match(SyntheticModel))
	require.Equal(t, []string{"placeholders"}, match("gpt-6.1-sol"))
	require.Empty(t, match("unknown"))
	require.Equal(t, []string{"cloud"}, match("real-cloud"))
	require.Equal(t, []string{"user-usage"}, match("user-counted"))

	page, err := d.ListSessions(t.Context(), SessionFilter{})
	require.NoError(t, err)
	got := map[string][]string{}
	for _, s := range page.Sessions {
		got[s.ID] = s.Models
	}
	require.Equal(t, []string{"previous"}, got["interrupted"])
	require.Equal(t, []string{"real-cloud"}, got["cloud"])
	require.Equal(t, []string{"gpt-6.1-sol"}, got["placeholders"])
}

func TestSessionModelFilterSeeksDeferredModelIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for i := range 30 {
		id := fmt.Sprintf("s%02d", i)
		insertSession(t, d, id, "proj")
		m := asstMsg(id, 0, "reply")
		m.Model = "common"
		if i == 0 {
			m.Model = "rare"
		}
		insertMessages(t, d, m)
	}
	require.NoError(t, d.RunDeferredMaintenance(t.Context()))
	_, err := d.getWriter().Exec(t.Context(), "ANALYZE")
	require.NoError(t, err)

	where, args := buildSessionFilter(SessionFilter{Model: "rare"})
	rows, err := d.getWriter().Query(t.Context(),
		"EXPLAIN QUERY PLAN SELECT s.id FROM sessions s WHERE "+where, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
	require.Contains(t, plan, "SEARCH m USING INDEX idx_messages_model_session (model=? AND session_id=?)", plan)
}

func TestSessionModelFilterSelectsSessionsByDateActivity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "spans-range", "proj", func(s *Session) {
		s.StartedAt = new("2026-01-01T09:00:00Z")
		s.EndedAt = new("2026-01-10T09:00:00Z")
	})
	insertSession(t, d, "ended-before", "proj", func(s *Session) {
		s.StartedAt = new("2026-01-01T09:00:00Z")
		s.EndedAt = new("2026-01-02T09:00:00Z")
	})
	for _, sid := range []string{"spans-range", "ended-before"} {
		m := asstMsgAt(sid, 0, "reply", "2026-01-01T09:30:00Z")
		m.Model = "target"
		insertMessages(t, d, m)
	}

	page, err := d.ListSessions(t.Context(), SessionFilter{
		Model:    "target",
		DateFrom: "2026-01-05",
		DateTo:   "2026-01-08",
	})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, "spans-range", page.Sessions[0].ID)
}
