package db

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSemanticAllowedSessionIDsOverSQLiteVarLimit lowers the reader pool's
// SQLite bind-variable limit to just above one maxSQLVars chunk plus the
// filter's own arguments (tighter than SQLite's older 999 default some builds
// compile against; see forceReaderVarLimit in activityreport_test.go), then
// asks semanticAllowedSessionIDs to scope more session IDs than that limit
// allows, as a deep semantic overfetch (hits from thousands of distinct
// sessions) can. A single-shot IN (...) query would exceed the limit; the
// function must chunk the query and still return exactly the real,
// filter-passing sessions.
func TestSemanticAllowedSessionIDsOverSQLiteVarLimit(t *testing.T) {
	t.Parallel()
	const varLimit = maxSQLVars + 16
	d := testDB(t)
	ctx := t.Context()
	forceReaderVarLimit(t, d, varLimit)

	// Guard: prove the lowered limit is live on the pool, so a setup that
	// failed to constrain it cannot mask the regression checked below.
	overLimitPh, overLimitArgs := InPlaceholders(make([]string, varLimit+1))
	var probe int
	probeErr := d.getReader().QueryRowContext(
		ctx, "SELECT 1 WHERE '' IN "+overLimitPh, overLimitArgs...).Scan(&probe)
	require.Error(t, probeErr, "reader variable limit was not constrained")

	insertSession(t, d, "real-1", "proj")
	insertSession(t, d, "real-2", "proj")

	ids := []string{"real-1", "real-2"}
	for i := range varLimit {
		ids = append(ids, fmt.Sprintf("fake-%d", i))
	}

	f := ContentSearchFilter{IncludeOneShot: true, IncludeAutomated: true}
	allowed, err := d.semanticAllowedSessionIDs(ctx, f, ids)
	require.NoError(t, err)

	assert.True(t, allowed["real-1"])
	assert.True(t, allowed["real-2"])
	assert.Len(t, allowed, 2, "no nonexistent id should appear in the result")
}

// TestEnrichSemanticHitsOverSQLiteVarLimit lowers the reader pool's SQLite
// bind-variable limit to exactly one enrichHitsChunk of hits (2 params each in
// the VALUES CTE), then asks enrichSemanticHits to enrich more hits than one
// query can bind. It must chunk and still resolve exactly the hits with a
// real backing message/session row.
func TestEnrichSemanticHitsOverSQLiteVarLimit(t *testing.T) {
	t.Parallel()
	const varLimit = 2 * enrichHitsChunk
	d := testDB(t)
	ctx := t.Context()
	forceReaderVarLimit(t, d, varLimit)

	overLimitPh, overLimitArgs := InPlaceholders(make([]string, varLimit+1))
	var probe int
	probeErr := d.getReader().QueryRowContext(
		ctx, "SELECT 1 WHERE '' IN "+overLimitPh, overLimitArgs...).Scan(&probe)
	require.Error(t, probeErr, "reader variable limit was not constrained")

	insertSession(t, d, "real-sess", "proj")
	insertMessages(t, d,
		Message{
			SessionID: "real-sess", Ordinal: 0, Role: "user",
			Content: "hello there", ContentLength: len("hello there"),
			Timestamp: tsZero,
		},
		Message{
			SessionID: "real-sess", Ordinal: 1, Role: "assistant",
			Content: "hi back", ContentLength: len("hi back"),
			Timestamp: tsZeroS1,
		},
	)

	hits := []VectorHit{
		{SessionID: "real-sess", Ordinal: 0},
		{SessionID: "real-sess", Ordinal: 1},
	}
	for i := range enrichHitsChunk {
		hits = append(hits, VectorHit{
			SessionID: fmt.Sprintf("no-such-session-%d", i), Ordinal: i,
		})
	}

	meta, err := d.enrichSemanticHits(ctx, hits)
	require.NoError(t, err)

	require.Len(t, meta, 2)
	assert.Equal(t, "hello there",
		meta[semanticHitKey{"real-sess", 0}].content)
	assert.Equal(t, "hi back",
		meta[semanticHitKey{"real-sess", 1}].content)
}
