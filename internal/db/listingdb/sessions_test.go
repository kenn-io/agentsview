package listingdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFindSessionIDsByPartial(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "abcdef-1111-2222", "proj")
	coretest.InsertSession(t, d.DB, "abcdef-3333-4444", "proj")
	coretest.InsertSession(t, d.DB, "fedcba-5555", "proj")

	ctx := t.Context()

	got, err := d.FindSessionIDsByPartial(ctx, "abcdef", 5)
	require.NoError(t, err, "FindSessionIDsByPartial")
	assert.Len(t, got, 2, "abcdef matches")

	got, err = d.FindSessionIDsByPartial(ctx, "fedcba", 5)
	require.NoError(t, err, "FindSessionIDsByPartial")
	assert.Equal(t, []string{"fedcba-5555"}, got, "fedcba matches")

	got, err = d.FindSessionIDsByPartial(ctx, "nope", 5)
	require.NoError(t, err, "FindSessionIDsByPartial")
	assert.Empty(t, got, "nope matches")

	got, err = d.FindSessionIDsByPartial(ctx, "", 5)
	require.NoError(t, err, "FindSessionIDsByPartial")
	assert.Nil(t, got, "empty input")
}

func TestFindSessionIDsByPartialLiteralCaseSensitive(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "abc_def", "proj")
	coretest.InsertSession(t, d.DB, "abcXdef", "proj")
	coretest.InsertSession(t, d.DB, "abc%def", "proj")
	coretest.InsertSession(t, d.DB, "ABCdef", "proj")

	ctx := t.Context()

	got, err := d.FindSessionIDsByPartial(ctx, "c_d", 10)
	require.NoError(t, err, "underscore lookup")
	assert.Equal(t, []string{"abc_def"}, got)

	got, err = d.FindSessionIDsByPartial(ctx, "c%d", 10)
	require.NoError(t, err, "percent lookup")
	assert.Equal(t, []string{"abc%def"}, got)

	got, err = d.FindSessionIDsByPartial(ctx, "abc", 10)
	require.NoError(t, err, "case-sensitive lookup")
	assert.ElementsMatch(t, []string{"abc_def", "abcXdef", "abc%def"}, got)
	assert.NotContains(t, got, "ABCdef")
}

func TestListSessions_OutcomeFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Insert sessions then set signals with different outcomes.
	for _, tc := range []struct {
		id      string
		outcome string
	}{
		{"out-1", "completed"},
		{"out-2", "abandoned"},
		{"out-3", "errored"},
		{"out-4", "completed"},
	} {
		coretest.InsertSession(t, d.DB, tc.id, "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
			s.EndedAt = new("2024-06-01T11:00:00Z")
			s.MessageCount = 5
			s.UserMessageCount = 3
		})
		err := d.UpdateSessionSignals(t.Context(), tc.id, db.SessionSignalUpdate{
			Outcome: tc.outcome,
		})
		require.NoError(t, err, "UpdateSessionSignals %s", tc.id)
	}

	// Single outcome.
	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.Outcome = []string{"abandoned"}
	}), []string{"out-2"})

	// Multiple outcomes.
	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.Outcome = []string{"completed", "errored"}
	}), []string{"out-1", "out-3", "out-4"})
}

func TestListSessions_HealthGradeFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for _, tc := range []struct {
		id    string
		grade string
		score int
	}{
		{"hg-1", "A", 95},
		{"hg-2", "C", 60},
		{"hg-3", "F", 20},
		{"hg-4", "A", 90},
	} {
		coretest.InsertSession(t, d.DB, tc.id, "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
			s.EndedAt = new("2024-06-01T11:00:00Z")
			s.MessageCount = 5
			s.UserMessageCount = 3
		})
		err := d.UpdateSessionSignals(t.Context(), tc.id, db.SessionSignalUpdate{
			HealthGrade: new(tc.grade),
			HealthScore: new(tc.score),
		})
		require.NoError(t, err, "UpdateSessionSignals %s", tc.id)
	}

	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.HealthGrade = []string{"A"}
	}), []string{"hg-1", "hg-4"})

	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.HealthGrade = []string{"C", "F"}
	}), []string{"hg-2", "hg-3"})
}

func TestListSessions_MinToolFailuresFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for _, tc := range []struct {
		id       string
		failures int
	}{
		{"tf-1", 0},
		{"tf-2", 3},
		{"tf-3", 7},
	} {
		coretest.InsertSession(t, d.DB, tc.id, "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
			s.EndedAt = new("2024-06-01T11:00:00Z")
			s.MessageCount = 5
			s.UserMessageCount = 3
		})
		err := d.UpdateSessionSignals(t.Context(), tc.id, db.SessionSignalUpdate{
			ToolFailureSignalCount: tc.failures,
		})
		require.NoError(t, err, "UpdateSessionSignals %s", tc.id)
	}

	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.MinToolFailures = new(3)
	}), []string{"tf-2", "tf-3"})

	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.MinToolFailures = new(5)
	}), []string{"tf-3"})

	// Zero threshold returns all.
	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.MinToolFailures = new(0)
	}), []string{"tf-1", "tf-2", "tf-3"})
}

func TestListSessionsTerminationFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	clean := "clean"
	pending := "tool_call_pending"
	truncated := "truncated"

	now := time.Now().UTC()
	mkTS := func(d time.Duration) string {
		return now.Add(-d).Format("2006-01-02T15:04:05.000Z")
	}

	insertAt := func(id string, age time.Duration, term *string) {
		ts := mkTS(age)
		s := db.Session{
			ID:                id,
			Project:           "p",
			Machine:           "local",
			Agent:             "claude",
			StartedAt:         &ts,
			EndedAt:           &ts,
			MessageCount:      1,
			UserMessageCount:  2,
			TerminationStatus: term,
		}
		require.NoError(t, d.UpsertSession(ctx, s), "upsert %s", id)
	}

	// Active (< 10 min idle): regardless of termination_status,
	// these are surfaced by ?termination=active.
	insertAt("active-clean", 1*time.Minute, &clean)
	insertAt("active-pending", 2*time.Minute, &pending)

	// Stale (10–60 min idle): surfaced by ?termination=stale.
	insertAt("stale-clean", 30*time.Minute, &clean)
	insertAt("stale-pending", 40*time.Minute, &pending)

	// Idle > 60 min: surfaced by ?termination=unclean only when
	// termination_status flags an issue.
	insertAt("old-clean", 2*time.Hour, &clean)
	insertAt("old-pending", 2*time.Hour, &pending)
	insertAt("old-truncated", 3*time.Hour, &truncated)
	insertAt("old-null", 2*time.Hour, nil)

	collect := func(f db.SessionFilter) []string {
		page, err := d.ListSessions(ctx, f)
		require.NoError(t, err, "list")
		ids := make([]string, len(page.Sessions))
		for i, s := range page.Sessions {
			ids[i] = s.ID
		}
		return ids
	}

	tests := []struct {
		name        string
		termination string
		wantIDs     []string
	}{
		{
			name:        "all (default)",
			termination: "",
			wantIDs: []string{
				"active-clean", "active-pending",
				"stale-clean", "stale-pending",
				"old-clean", "old-pending",
				"old-truncated", "old-null",
			},
		},
		{
			name:        "active",
			termination: "active",
			wantIDs:     []string{"active-clean", "active-pending"},
		},
		{
			// Yellow only fires for parser-flagged sessions —
			// stale-clean stays quiet, no false positive for
			// sessions that ended normally.
			name:        "stale",
			termination: "stale",
			wantIDs:     []string{"stale-pending"},
		},
		{
			name:        "unclean",
			termination: "unclean",
			wantIDs:     []string{"old-pending", "old-truncated"},
		},
		{
			// Multi-select: comma-separated values OR together,
			// so "stale,unclean" surfaces every parser-flagged
			// session past the active window.
			name:        "stale or unclean",
			termination: "stale,unclean",
			wantIDs:     []string{"stale-pending", "old-pending", "old-truncated"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collect(db.SessionFilter{Termination: tc.termination})
			coretest.AssertStringSetsEqual(t, got, tc.wantIDs)
		})
	}
}

func TestSessionIdentity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "sqlite-identity", "sqlite-identity", func(s *db.Session) {
		s.Agent = "claude"
		s.AgentLabel = "Claude Triage"
		s.Entrypoint = "sdk-cli"
		s.SessionKind = "bg"
		s.SessionName = coretest.Ptr("Agent Title")
		s.StartedAt = coretest.Ptr("2024-06-15T08:00:00Z")
		s.EndedAt = coretest.Ptr("2024-06-15T09:00:00Z")
		s.CreatedAt = "2024-06-15T08:00:00Z"
		s.UserMessageCount = 1
	})

	index, err := d.GetSidebarSessionIndex(ctx, db.SessionFilter{
		Project: "sqlite-identity",
	})
	require.NoError(t, err)
	require.Len(t, index.Sessions, 1)
	assert.Equal(t, "sqlite-identity", index.Sessions[0].ID)
	assert.Equal(t, "Claude Triage", index.Sessions[0].AgentLabel)
	assert.Equal(t, "sdk-cli", index.Sessions[0].Entrypoint)
	assert.Equal(t, "bg", index.Sessions[0].SessionKind)
	require.NotNil(t, index.Sessions[0].DisplayName)
	assert.Equal(t, "Agent Title", *index.Sessions[0].DisplayName)
}

func TestSessionIdentityAbsent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "sqlite-identity-absent", "sqlite-identity-absent", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2024-06-15T08:00:00Z")
		s.CreatedAt = "2024-06-15T08:00:00Z"
		s.UserMessageCount = 1
	})

	session, err := d.GetSession(ctx, "sqlite-identity-absent")
	require.NoError(t, err)
	assert.Empty(t, session.AgentLabel)
	assert.Empty(t, session.Entrypoint)

	index, err := d.GetSidebarSessionIndex(ctx, db.SessionFilter{
		Project: "sqlite-identity-absent",
	})
	require.NoError(t, err)
	require.Len(t, index.Sessions, 1)
	assert.Empty(t, index.Sessions[0].AgentLabel)
	assert.Empty(t, index.Sessions[0].Entrypoint)
	assert.Empty(t, index.Sessions[0].SessionKind)
}
