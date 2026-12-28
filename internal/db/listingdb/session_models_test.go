package listingdb

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/usagefacts"

	"github.com/stretchr/testify/require"
)

func TestSessionModelFilterUsageEventsAndChildren(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root-other", "proj")
	coretest.InsertSession(t, d.DB, "root-match", "proj")
	coretest.InsertSession(t, d.DB, "child-match", "proj", func(s *db.Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("root-other")
	})
	coretest.InsertSession(t, d.DB, "child-other", "proj", func(s *db.Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("root-match")
	})
	coretest.InsertSession(t, d.DB, "usage-only", "proj")
	withModel := func(sid, model string) db.Message {
		m := coretest.AsstMsg(sid, 0, "reply")
		m.Model = model
		return m
	}
	again := withModel("root-match", "target")
	again.Ordinal = 1
	coretest.InsertMessages(t, d.DB,
		withModel("root-other", "other"),
		withModel("root-match", "target"),
		again,
		withModel("child-match", "target"),
		withModel("child-other", "other"),
		withModel("usage-only", "listing-model"),
	)
	_, err := d.Writer().Exec(t.Context(),
		`INSERT INTO usage_events(session_id, source, model, input_tokens)
		 VALUES ('usage-only', 'session', 'actual-model', 5)`)
	require.NoError(t, err)

	ids := func(f db.SessionFilter) []string {
		page, err := d.ListSessions(t.Context(), f)
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Model: "actual-model"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, "usage-only", page.Sessions[0].ID)
	require.Equal(t, []string{"actual-model", "listing-model"}, page.Sessions[0].Models)

	require.ElementsMatch(t, []string{"root-match", "child-match"},
		ids(db.SessionFilter{Model: "target", IncludeChildren: true}))
	require.Equal(t, []string{"root-match"},
		ids(db.SessionFilter{Model: "target"}))

	page, err = d.ListSessions(t.Context(), db.SessionFilter{Model: "target"})
	require.NoError(t, err)
	require.Equal(t, []string{"target"}, page.Sessions[0].Models)
}

func TestSessionModelsRequireEvidenceOfUse(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "answered", "p")
	coretest.InsertSession(t, d.DB, "interrupted", "p")
	coretest.InsertSession(t, d.DB, "cloud", "p")
	coretest.InsertSession(t, d.DB, "placeholders", "p")
	coretest.InsertSession(t, d.DB, "user-usage", "p")
	reply := coretest.AsstMsg("answered", 0, "answer")
	reply.Model = "target"
	prev := coretest.AsstMsg("interrupted", 0, "previous response")
	prev.Model = "previous"
	prompt := coretest.UserMsg("interrupted", 1, "stopped before reply")
	prompt.Model = "target"
	syn := coretest.AsstMsg("placeholders", 0, "interrupted")
	syn.Model = db.SyntheticModel
	unk := coretest.AsstMsg("placeholders", 1, "unknown reply")
	unk.Model = usagefacts.UnknownModel
	named := coretest.AsstMsg("placeholders", 2, "reply")
	named.Model = "gpt-6.1-sol"
	counted := coretest.UserMsg("user-usage", 0, "prompt with usage")
	counted.TokenUsage = []byte(`{"input_tokens":1}`)
	counted.Model = "user-counted"
	coretest.InsertMessages(t, d.DB, reply, prev, prompt, syn, unk, named, counted)
	_, err := d.Writer().Exec(t.Context(), `INSERT INTO usage_events(session_id,source,model,input_tokens,cost_microdollars)
		VALUES ('cloud','session','`+usagefacts.UnknownModel+`',1,500000),
			('cloud','session','unknown',1,500000),
			('cloud','session','real-cloud',1,500000)`)
	require.NoError(t, err)

	match := func(model string) []string {
		page, err := d.ListSessions(t.Context(), db.SessionFilter{Model: model})
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}
	require.Equal(t, []string{"answered"}, match("target"))
	require.Empty(t, match(usagefacts.UnknownModel))
	require.Empty(t, match(db.SyntheticModel))
	require.Equal(t, []string{"placeholders"}, match("gpt-6.1-sol"))
	require.Empty(t, match("unknown"))
	require.Equal(t, []string{"cloud"}, match("real-cloud"))
	require.Equal(t, []string{"user-usage"}, match("user-counted"))

	page, err := d.ListSessions(t.Context(), db.SessionFilter{})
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
		coretest.InsertSession(t, d.DB, id, "proj")
		m := coretest.AsstMsg(id, 0, "reply")
		m.Model = "common"
		if i == 0 {
			m.Model = "rare"
		}
		coretest.InsertMessages(t, d.DB, m)
	}
	require.NoError(t, d.RunDeferredMaintenance(t.Context()))
	_, err := d.Writer().Exec(t.Context(), "ANALYZE")
	require.NoError(t, err)

	where, args := buildSessionFilter(db.SessionFilter{Model: "rare"})
	rows, err := d.Writer().Query(t.Context(),
		"EXPLAIN QUERY PLAN SELECT s.id FROM sessions s WHERE "+where, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	plan := strings.Join(coretest.ExplainQueryPlanDetails(t, rows), "\n")
	require.NoError(t, rows.Err())
	require.Contains(t, plan, "SEARCH m USING INDEX idx_messages_model_session (model=? AND session_id=?)", plan)
}

func TestSessionModelFilterSelectsSessionsByDateActivity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "spans-range", "proj", func(s *db.Session) {
		s.StartedAt = new("2026-01-01T09:00:00Z")
		s.EndedAt = new("2026-01-10T09:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "ended-before", "proj", func(s *db.Session) {
		s.StartedAt = new("2026-01-01T09:00:00Z")
		s.EndedAt = new("2026-01-02T09:00:00Z")
	})
	for _, sid := range []string{"spans-range", "ended-before"} {
		m := coretest.AsstMsgAt(sid, 0, "reply", "2026-01-01T09:30:00Z")
		m.Model = "target"
		coretest.InsertMessages(t, d.DB, m)
	}

	page, err := d.ListSessions(t.Context(), db.SessionFilter{
		Model:    "target",
		DateFrom: "2026-01-05",
		DateTo:   "2026-01-08",
	})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, "spans-range", page.Sessions[0].ID)
}
