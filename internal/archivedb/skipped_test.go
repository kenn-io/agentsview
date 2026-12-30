package archivedb_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSkippedFiles_RoundTrip(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)

	// Initially empty.
	loaded, err := d.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "LoadSkippedFiles")
	require.Empty(t, loaded)

	// Persist some entries.
	entries := map[string]int64{
		"/a/b/c.jsonl": 100,
		"/d/e/f.jsonl": 200,
		"/g/h/i.jsonl": 300,
	}
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), entries))

	// Load them back.
	loaded, err = d.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "LoadSkippedFiles")
	assert.True(t, maps.Equal(loaded, entries),
		"loaded map %v, want %v", loaded, entries)
}

func TestSkippedFiles_ReplaceOverwrites(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)

	first := map[string]int64{
		"/a.jsonl": 100,
		"/b.jsonl": 200,
	}
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), first))

	// Replace with different entries.
	second := map[string]int64{
		"/c.jsonl": 300,
	}
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), second))

	loaded, err := d.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "LoadSkippedFiles")
	require.Len(t, loaded, 1)
	assert.Equal(t, int64(300), loaded["/c.jsonl"])
}

func TestSkippedFiles_DeleteSingle(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)

	entries := map[string]int64{
		"/a.jsonl": 100,
		"/b.jsonl": 200,
	}
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), entries))

	require.NoError(t, d.DeleteSkippedFile(t.Context(), "/a.jsonl"))

	loaded, err := d.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "LoadSkippedFiles")
	require.Len(t, loaded, 1)
	_, ok := loaded["/a.jsonl"]
	assert.False(t, ok, "/a.jsonl should have been deleted")
	assert.Equal(t, int64(200), loaded["/b.jsonl"])
}

func TestSkippedFiles_EmptyReplace(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)

	entries := map[string]int64{"/a.jsonl": 100}
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), entries))

	// Replace with empty map clears the table.
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), map[string]int64{}))

	loaded, err := d.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "LoadSkippedFiles")
	require.Empty(t, loaded)
}

func TestDeleteSkippedFileAndPrefix(t *testing.T) {
	const (
		path   = "/Archive/100%_done/a.jsonl"
		prefix = path + "?source_hash="
	)
	d := dbtest.OpenTestDB(t)
	kept := map[string]int64{
		// Keys on either side of the prefix range.
		path + "?source_hash":   1,
		path + "?source_hash<a": 2,
		path + "?source_hash>":  3,
		// A sibling session and another provider's entry.
		path + ".bak":          4,
		path + "?agent=claude": 5,
		// Letter case is significant.
		"/archive/100%_done/a.jsonl?source_hash=a": 6,
		// Would match if % and _ were wildcards.
		"/Archive/100x/ydone/a.jsonl?source_hash=a": 7,
	}
	entries := map[string]int64{
		path:           10,
		prefix:         11,
		prefix + "abc": 12,
		prefix + "xyz": 13,
	}
	maps.Copy(entries, kept)
	require.NoError(t, d.ReplaceSkippedFiles(t.Context(), entries))

	require.NoError(t, d.DeleteSkippedFileAndPrefix(t.Context(), path, prefix))

	got, err := d.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.Equal(t, kept, got)
}
