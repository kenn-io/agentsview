package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPruneFilterZeroValue(t *testing.T) {
	t.Parallel()
	f := db.PruneFilter{}

	assert.False(t, f.HasFilters(),
		"HasFilters() returned true for zero value")

	d := coretest.Open(t)

	coretest.InsertSession(t, d, "s1", "p", func(s *db.Session) {
		s.MessageCount = 0
	})
	coretest.InsertSession(t, d, "s2", "p", func(s *db.Session) {
		s.MessageCount = 5
	})

	_, err := d.FindPruneCandidates(t.Context(), f)
	require.ErrorContains(t, err, "at least one filter is required")
}

func TestFindPruneCandidatesRejectsInvalidBefore(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	coretest.InsertSession(t, d, "old", "proj", func(s *db.Session) {
		s.EndedAt = new("2025-01-05T12:00:00Z")
	})
	coretest.InsertSession(t, d, "recent", "proj", func(s *db.Session) {
		s.EndedAt = new("2026-12-20T12:00:00Z")
	})

	for _, tc := range []struct {
		name   string
		filter db.PruneFilter
	}{
		{"relative duration", db.PruneFilter{Before: "30d"}},
		{"slash date", db.PruneFilter{Before: "6/1/2025"}},
		{"nonsense", db.PruneFilter{Before: "nonsense"}},
		{"non-leap feb 29", db.PruneFilter{Before: "2026-02-29"}},
		{"unpadded date", db.PruneFilter{Before: "2025-6-1"}},
		{"timestamp", db.PruneFilter{Before: "2025-06-01T00:00:00Z"}},
		{"leading space", db.PruneFilter{Before: " 2025-06-01"}},
		{"combined with project", db.PruneFilter{Before: "30d", Project: "proj"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := d.FindPruneCandidates(t.Context(), tc.filter)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.filter.Before)
			assert.Contains(t, err.Error(), "YYYY-MM-DD")
			assert.Empty(t, got)
		})
	}

	got, err := d.FindPruneCandidates(t.Context(), db.PruneFilter{Before: "2025-06-01"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "old", got[0].ID)

	got, err = d.FindPruneCandidates(t.Context(), db.PruneFilter{Before: "2024-02-29"})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestGetMachinesExcludeOneShot(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	coretest.InsertSession(t, d, "s1", "proj", func(s *db.Session) {
		s.Machine = "laptop"
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d, "s2", "proj", func(s *db.Session) {
		s.Machine = "desktop"
		s.UserMessageCount = 5
	})

	all, err := d.GetMachines(t.Context(), false, false)
	require.NoError(t, err, "GetMachines includeAll")
	require.Len(t, all, 2, "includeAll machines")

	filtered, err := d.GetMachines(t.Context(), true, false)
	require.NoError(t, err, "GetMachines excludeOneShot")
	require.Len(t, filtered, 1, "excludeOneShot machines")
	assert.Equal(t, "desktop", filtered[0], "excludeOneShot machine")
}

func TestIsAutomatedSetOnUpsert(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	// Normal session.
	coretest.InsertSession(t, d, "normal", "proj", func(s *db.Session) {
		fm := "fix the login bug"
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	// Single-turn automated review session.
	coretest.InsertSession(t, d, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	// Multi-turn session with review prompt — NOT automated.
	coretest.InsertSession(t, d, "multi-review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	// Single-turn with roborev substring marker.
	coretest.InsertSession(t, d, "roborev-sub", "proj", func(s *db.Session) {
		fm := "IMPORTANT: You are being invoked by roborev to perform this review directly."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	ctx := t.Context()
	normal, err := d.GetSession(ctx, "normal")
	require.NoError(t, err, "get normal")
	assert.False(t, normal.IsAutomated,
		"normal session should not be automated")

	review, err := d.GetSession(ctx, "review")
	require.NoError(t, err, "get review")
	assert.True(t, review.IsAutomated,
		"single-turn review should be automated")

	multi, err := d.GetSession(ctx, "multi-review")
	require.NoError(t, err, "get multi-review")
	assert.False(t, multi.IsAutomated,
		"multi-turn review should not be automated")

	sub, err := d.GetSession(ctx, "roborev-sub")
	require.NoError(t, err, "get roborev-sub")
	assert.True(t, sub.IsAutomated,
		"single-turn roborev substring should be automated")
}

func TestIncrementalUpdateClearsAutomated(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	// Start as single-turn automated session.
	fm := "You are a code reviewer. Review the code."
	coretest.InsertSession(t, d, "s1", "proj", func(s *db.Session) {
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	ctx := t.Context()
	s, err := d.GetSession(ctx, "s1")
	require.NoError(t, err, "get before")
	require.True(t, s.IsAutomated, "should start as automated")

	// Simulate a second user turn via incremental update.
	err = callUpdateSessionIncrementalCompat(
		t,
		d,
		"s1",
		nil,
		6,
		2,
		100,
		12345,
		0,
		"",
		0,
		0,
		false,
		false,
	)
	require.NoError(t, err, "incremental update")

	s, err = d.GetSession(ctx, "s1")
	require.NoError(t, err, "get after")
	assert.False(t, s.IsAutomated,
		"should no longer be automated after second user turn")
}
