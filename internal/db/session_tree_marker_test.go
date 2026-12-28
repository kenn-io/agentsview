package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionTreeMarkerEncoding(t *testing.T) {
	t.Parallel()
	entries := []db.SessionTreeEntry{{ID: "parent<&>\u2028\u2029", State: &db.SessionTreeState{State: "resolved"}}}
	marker, err := db.SessionTreeMarker(entries)
	require.NoError(t, err)
	assert.Equal(t, "v1:4a6ef312923f252f76741a84b54256fcacea57204128b6fc8374843823250177", marker)
}

func TestSessionTreeMarkerMatchesSessionVersions(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "parent", "project")
	coretest.InsertSession(t, d, "child", "project", func(s *db.Session) { s.ParentSessionID = new("parent") })
	check := func() string {
		t.Helper()
		entries := make([]db.SessionTreeEntry, 0, 2)
		for _, id := range []string{"parent", "child"} {
			count, version, ok := d.GetSessionVersion(t.Context(), id)
			require.True(t, ok)
			entries = append(entries, db.SessionTreeEntry{ID: id, Count: count, Version: version})
		}
		want, err := db.SessionTreeMarker(entries)
		require.NoError(t, err)
		got, err := d.GetSessionTreeMarker(t.Context(), "parent")
		require.NoError(t, err)
		assert.Equal(t, want, got.Marker)
		assert.Equal(t, entries[0].Count, got.ParentCount)
		assert.Equal(t, entries[0].Version, got.ParentVersion)
		return got.Marker
	}
	before := check()
	_, err := d.SetSessionLabels(t.Context(), "child", []string{"review"})
	require.NoError(t, err)
	assert.NotEqual(t, before, check())
}
