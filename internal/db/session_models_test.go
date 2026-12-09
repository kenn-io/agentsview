package db

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/usagefacts"

	"github.com/stretchr/testify/require"
)

func TestListSessionsModelFilterAndModels(t *testing.T) {
	d := testDB(t)
	for i, id := range []string{"s-sol", "s-mixed", "s-none"} {
		insertSession(t, d, id, "proj", func(s *Session) {
			s.EndedAt = new("2024-01-01T00:00:0" + string(rune('0'+i)) + "Z")
		})
	}
	withModel := func(sid string, ord int, model string) Message {
		m := asstMsg(sid, ord, "reply")
		m.Model = model
		return m
	}
	insertMessages(t, d,
		withModel("s-sol", 0, "gpt-6.1-sol"),
		withModel("s-sol", 1, "gpt-6.1-sol"),
		withModel("s-mixed", 0, "claude-opus-5-5"),
		withModel("s-mixed", 1, "gpt-6.1-sol"),
		asstMsg("s-none", 0, "reply"),
	)

	page, err := d.ListSessions(t.Context(), filterWith(func(f *SessionFilter) {
		f.Model = "gpt-6.1-sol"
	}))
	require.NoError(t, err)
	require.Equal(t, 2, page.Total)
	got := map[string][]string{}
	for _, s := range page.Sessions {
		got[s.ID] = s.Models
	}
	require.Equal(t, map[string][]string{
		"s-sol":   {"gpt-6.1-sol"},
		"s-mixed": {"claude-opus-5-5", "gpt-6.1-sol"},
	}, got)

	page, err = d.ListSessions(t.Context(), filterWith(func(f *SessionFilter) {
		f.Model = "no-such-model"
	}))
	require.NoError(t, err)
	require.Empty(t, page.Sessions)
}

func TestSessionModelFilterUsageEventsAndChildren(t *testing.T) {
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
	insertMessages(t, d,
		withModel("root-other", "other"),
		withModel("root-match", "target"),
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
}

func TestSessionModelsRequireEvidenceOfUse(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "answered", "p")
	insertSession(t, d, "interrupted", "p")
	insertSession(t, d, "cloud", "p")
	insertSession(t, d, "placeholders", "p")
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
	insertMessages(t, d, reply, prev, prompt, syn, unk, named)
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

// A message names a session model exactly when usage accounting counts it,
// apart from placeholder models.
func TestSessionModelsMatchUsageFactEligibility(t *testing.T) {
	for _, role := range []string{"user", "assistant"} {
		for _, usage := range []string{"", `{"input_tokens":1}`} {
			for _, model := range []string{"", SyntheticModel, "m"} {
				t.Run(role+"/"+usage+"/"+model, func(t *testing.T) {
					d := testDB(t)
					insertSession(t, d, "s", "p")
					m := asstMsg("s", 0, "x")
					m.Role = role
					m.TokenUsage = []byte(usage)
					m.Model = model
					insertMessages(t, d, m)
					_, eligible := usagefacts.FromMessage(usagefacts.MessageInput{
						Role: role, TokenUsage: usage, Model: model, Ordinal: 0,
					})
					page, err := d.ListSessions(t.Context(), SessionFilter{})
					require.NoError(t, err)
					require.Len(t, page.Sessions, 1)
					if eligible && model == "m" {
						require.Equal(t, []string{"m"}, page.Sessions[0].Models)
					} else {
						require.Empty(t, page.Sessions[0].Models)
					}
				})
			}
		}
	}
}

func TestSessionModelFilterSeeksDeferredModelIndex(t *testing.T) {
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
