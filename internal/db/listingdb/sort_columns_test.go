package listingdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestListSessions_SortAscDesc covers each sort key in both directions using an
// explicit absolute Descending so the default-direction logic is exercised
// separately (TestListSessions_SortDefaultDirection).
func TestListSessions_SortAscDesc(t *testing.T) {
	cases := []struct {
		name    string
		orderBy string
		setup   func(t *testing.T, d *Listing, project string)
		// wantAsc is the order with Descending=false; desc is its reverse.
		wantAsc []string
	}{
		{
			name:    "recent",
			orderBy: "recent",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "r-old", project, func(s *db.Session) { s.EndedAt = coretest.Ptr("2024-01-01T00:00:00Z") })
				coretest.InsertSession(t, d.DB, "r-mid", project, func(s *db.Session) { s.EndedAt = coretest.Ptr("2024-02-01T00:00:00Z") })
				coretest.InsertSession(t, d.DB, "r-new", project, func(s *db.Session) { s.EndedAt = coretest.Ptr("2024-03-01T00:00:00Z") })
			},
			wantAsc: []string{"r-old", "r-mid", "r-new"},
		},
		{
			name:    "started",
			orderBy: "started",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "s-old", project, func(s *db.Session) { s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z") })
				coretest.InsertSession(t, d.DB, "s-mid", project, func(s *db.Session) { s.StartedAt = coretest.Ptr("2024-02-01T00:00:00Z") })
				coretest.InsertSession(t, d.DB, "s-new", project, func(s *db.Session) { s.StartedAt = coretest.Ptr("2024-03-01T00:00:00Z") })
			},
			wantAsc: []string{"s-old", "s-mid", "s-new"},
		},
		{
			name:    "messages",
			orderBy: "messages",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "m1", project, func(s *db.Session) { s.MessageCount = 1 })
				coretest.InsertSession(t, d.DB, "m5", project, func(s *db.Session) { s.MessageCount = 5 })
				coretest.InsertSession(t, d.DB, "m9", project, func(s *db.Session) { s.MessageCount = 9 })
			},
			wantAsc: []string{"m1", "m5", "m9"},
		},
		{
			name:    "user-messages",
			orderBy: "user-messages",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "u1", project, func(s *db.Session) { s.UserMessageCount = 1 })
				coretest.InsertSession(t, d.DB, "u4", project, func(s *db.Session) { s.UserMessageCount = 4 })
				coretest.InsertSession(t, d.DB, "u8", project, func(s *db.Session) { s.UserMessageCount = 8 })
			},
			wantAsc: []string{"u1", "u4", "u8"},
		},
		{
			name:    "output-tokens",
			orderBy: "output-tokens",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "o100", project, func(s *db.Session) { s.TotalOutputTokens = 100 })
				coretest.InsertSession(t, d.DB, "o500", project, func(s *db.Session) { s.TotalOutputTokens = 500 })
				coretest.InsertSession(t, d.DB, "o900", project, func(s *db.Session) { s.TotalOutputTokens = 900 })
			},
			wantAsc: []string{"o100", "o500", "o900"},
		},
		{
			name:    "peak-context",
			orderBy: "peak-context",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "pc1", project, func(s *db.Session) { s.PeakContextTokens = 1000 })
				coretest.InsertSession(t, d.DB, "pc2", project, func(s *db.Session) { s.PeakContextTokens = 2000 })
				coretest.InsertSession(t, d.DB, "pc3", project, func(s *db.Session) { s.PeakContextTokens = 3000 })
			},
			wantAsc: []string{"pc1", "pc2", "pc3"},
		},
		{
			name:    "failures",
			orderBy: "failures",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "f0", project)
				coretest.InsertSession(t, d.DB, "f3", project)
				coretest.UpdateSignals(t, d.DB, "f3", db.SessionSignalUpdate{ToolFailureSignalCount: 3})
				coretest.InsertSession(t, d.DB, "f7", project)
				coretest.UpdateSignals(t, d.DB, "f7", db.SessionSignalUpdate{ToolFailureSignalCount: 7})
			},
			wantAsc: []string{"f0", "f3", "f7"},
		},
		{
			name:    "retries",
			orderBy: "retries",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "rt0", project)
				coretest.InsertSession(t, d.DB, "rt2", project)
				coretest.UpdateSignals(t, d.DB, "rt2", db.SessionSignalUpdate{ToolRetryCount: 2})
				coretest.InsertSession(t, d.DB, "rt6", project)
				coretest.UpdateSignals(t, d.DB, "rt6", db.SessionSignalUpdate{ToolRetryCount: 6})
			},
			wantAsc: []string{"rt0", "rt2", "rt6"},
		},
		{
			name:    "edit-churn",
			orderBy: "edit-churn",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "ec0", project)
				coretest.InsertSession(t, d.DB, "ec4", project)
				coretest.UpdateSignals(t, d.DB, "ec4", db.SessionSignalUpdate{EditChurnCount: 4})
				coretest.InsertSession(t, d.DB, "ec8", project)
				coretest.UpdateSignals(t, d.DB, "ec8", db.SessionSignalUpdate{EditChurnCount: 8})
			},
			wantAsc: []string{"ec0", "ec4", "ec8"},
		},
		{
			name:    "compactions",
			orderBy: "compactions",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "c0", project)
				coretest.InsertSession(t, d.DB, "c1", project)
				coretest.UpdateSignals(t, d.DB, "c1", db.SessionSignalUpdate{CompactionCount: 1})
				coretest.InsertSession(t, d.DB, "c5", project)
				coretest.UpdateSignals(t, d.DB, "c5", db.SessionSignalUpdate{CompactionCount: 5})
			},
			wantAsc: []string{"c0", "c1", "c5"},
		},
		{
			name:    "context-pressure",
			orderBy: "context-pressure",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "cp2", project)
				coretest.UpdateSignals(t, d.DB, "cp2", db.SessionSignalUpdate{ContextPressureMax: coretest.Ptr(0.2)})
				coretest.InsertSession(t, d.DB, "cp5", project)
				coretest.UpdateSignals(t, d.DB, "cp5", db.SessionSignalUpdate{ContextPressureMax: coretest.Ptr(0.5)})
				coretest.InsertSession(t, d.DB, "cp9", project)
				coretest.UpdateSignals(t, d.DB, "cp9", db.SessionSignalUpdate{ContextPressureMax: coretest.Ptr(0.9)})
			},
			wantAsc: []string{"cp2", "cp5", "cp9"},
		},
		{
			name:    "health",
			orderBy: "health",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "h20", project)
				coretest.UpdateSignals(t, d.DB, "h20", db.SessionSignalUpdate{HealthScore: coretest.Ptr(20)})
				coretest.InsertSession(t, d.DB, "h60", project)
				coretest.UpdateSignals(t, d.DB, "h60", db.SessionSignalUpdate{HealthScore: coretest.Ptr(60)})
				coretest.InsertSession(t, d.DB, "h95", project)
				coretest.UpdateSignals(t, d.DB, "h95", db.SessionSignalUpdate{HealthScore: coretest.Ptr(95)})
			},
			wantAsc: []string{"h20", "h60", "h95"},
		},
		{
			name:    "secrets",
			orderBy: "secrets",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "sec0", project)
				coretest.InsertSession(t, d.DB, "sec2", project)
				require.NoError(t, annotationdb.New(d.DB).ReplaceSessionSecretFindings(t.Context(), "sec2", nil, 2, "v1"))
				coretest.InsertSession(t, d.DB, "sec5", project)
				require.NoError(t, annotationdb.New(d.DB).ReplaceSessionSecretFindings(t.Context(), "sec5", nil, 5, "v1"))
			},
			wantAsc: []string{"sec0", "sec2", "sec5"},
		},
		{
			name:    "id",
			orderBy: "id",
			setup: func(t *testing.T, d *Listing, project string) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "id-a", project)
				coretest.InsertSession(t, d.DB, "id-b", project)
				coretest.InsertSession(t, d.DB, "id-c", project)
			},
			wantAsc: []string{"id-a", "id-b", "id-c"},
		},
	}

	d := testDB(t)
	caseProjects := make([]string, len(cases))
	for i, tc := range cases {
		project := fmt.Sprintf("sort-case-%02d", i)
		caseProjects[i] = project
		tc.setup(t, d, project)
	}

	for i, tc := range cases {
		project := caseProjects[i]
		t.Run(tc.name, func(t *testing.T) {
			gotAsc := listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
				f.Project = project
				f.OrderBy = tc.orderBy
				f.Descending = coretest.Ptr(false)
			}))
			assert.Equal(t, tc.wantAsc, gotAsc, "ascending order")

			wantDesc := coretest.Reversed(tc.wantAsc)
			gotDesc := listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
				f.Project = project
				f.OrderBy = tc.orderBy
				f.Descending = coretest.Ptr(true)
			}))
			assert.Equal(t, wantDesc, gotDesc, "descending order")
		})
	}
}

// TestListSessions_SecretsSortVersionGated checks that the secrets sort matches
// the displayed (version-gated) count, and that gating flows through the keyset
// cursor on a paginated request.
func TestListSessions_SecretsSortVersionGated(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "sec-cur", "p")
	require.NoError(t, annotationdb.New(d.DB).ReplaceSessionSecretFindings(t.Context(), "sec-cur", nil, 5, "v1"))
	coretest.InsertSession(t, d.DB, "sec-stale", "p")
	require.NoError(t, annotationdb.New(d.DB).ReplaceSessionSecretFindings(t.Context(), "sec-stale", nil, 9, "old"))
	coretest.InsertSession(t, d.DB, "sec-none", "p")

	// With active version v1: the stale count (9) gates to 0, so the
	// current-version session (5) ranks first descending.
	gated := listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.OrderBy = "secrets"
		f.Descending = coretest.Ptr(true)
		f.SecretsRulesVersions = []string{"v1"}
	}))
	require.Len(t, gated, 3)
	assert.Equal(t, "sec-cur", gated[0], "current-version session ranks first")

	// Without active versions: raw counts, so the stale 9 ranks first.
	raw := listSortedIDs(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.OrderBy = "secrets"
		f.Descending = coretest.Ptr(true)
	}))
	assert.Equal(t, "sec-stale", raw[0], "raw counts rank stale 9 first")

	// Paginated, gated: the cursor must carry the gated value so the
	// current-version session still leads and pages do not duplicate.
	var got []string
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := d.ListSessions(t.Context(), db.SessionFilter{
			Limit:                1,
			OrderBy:              "secrets",
			Descending:           coretest.Ptr(true),
			SecretsRulesVersions: []string{"v1"},
			Cursor:               cursor,
		})
		require.NoError(t, err)
		for _, s := range page.Sessions {
			require.False(t, seen[s.ID], "duplicate %s", s.ID)
			seen[s.ID] = true
			got = append(got, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, got, 3)
	assert.Equal(t, "sec-cur", got[0], "paginated gated order leads with current-version session")
}
