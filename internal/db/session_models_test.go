package db

import (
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

	page, err = d.ListSessions(t.Context(), SessionFilter{})
	require.NoError(t, err)
	for _, s := range page.Sessions {
		if s.ID == "s-none" {
			require.Empty(t, s.Models)
		}
	}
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

	require.Equal(t, []string{"usage-only"}, ids(SessionFilter{Model: "actual-model"}))
	page, err := d.ListSessions(t.Context(), SessionFilter{Model: "actual-model"})
	require.NoError(t, err)
	require.Equal(t, []string{"actual-model", "listing-model"}, page.Sessions[0].Models)

	require.ElementsMatch(t, []string{"root-match", "child-match"},
		ids(SessionFilter{Model: "target", IncludeChildren: true}))
	require.Equal(t, []string{"root-match"},
		ids(SessionFilter{Model: "target"}))
}

func TestSessionModelsExcludeSyntheticMarker(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s-syn", "proj")
	syn := asstMsg("s-syn", 0, "interrupted")
	syn.Model = SyntheticModel
	real := asstMsg("s-syn", 1, "reply")
	real.Model = "gpt-6.1-sol"
	insertMessages(t, d, syn, real)

	page, err := d.ListSessions(t.Context(), SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, []string{"gpt-6.1-sol"}, page.Sessions[0].Models)

	page, err = d.ListSessions(t.Context(), filterWith(func(f *SessionFilter) {
		f.Model = SyntheticModel
	}))
	require.NoError(t, err)
	require.Empty(t, page.Sessions)
}

func TestSessionModelsRequireEvidenceOfUse(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "answered", "p")
	insertSession(t, d, "interrupted", "p")
	insertSession(t, d, "cloud", "p")
	reply := asstMsg("answered", 0, "answer")
	reply.Model = "target"
	prev := asstMsg("interrupted", 0, "previous response")
	prev.Model = "previous"
	prompt := userMsg("interrupted", 1, "stopped before reply")
	prompt.Model = "target"
	insertMessages(t, d, reply, prev, prompt)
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
}
