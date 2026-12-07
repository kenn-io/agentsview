// ABOUTME: end-to-end semantic search tests wiring a real internal/vector
// ABOUTME: index into db.SearchContent, pinning anchor-local snippet centering.
package db_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/vector"
	kitvec "go.kenn.io/kit/vector"
)

// vectorIndexSearcher adapts a real *vector.Index to db.VectorSearcher for
// tests, mirroring the production searcherAdapter in cmd/agentsview without
// its staleness gate.
type vectorIndexSearcher struct {
	ix    *vector.Index
	enc   kitvec.EncodeFunc
	fresh bool
}

func (s vectorIndexSearcher) PrepareSemanticSearch(
	ctx context.Context, query string,
) (db.VectorSearchPage, int, error) {
	search, err := s.ix.PrepareSearch(ctx, s.enc, query)
	if err != nil {
		return nil, 0, err
	}
	return func(ctx context.Context, limit int) ([]db.VectorHit, bool, error) {
		page := search
		if s.fresh {
			page = func(ctx context.Context, limit int) ([]vector.Hit, bool, error) {
				return s.ix.SearchPage(ctx, s.enc, query, limit)
			}
		}
		hits, exhausted, err := page(ctx, limit)
		if err != nil {
			return nil, false, err
		}
		out := make([]db.VectorHit, len(hits))
		for i, h := range hits {
			out[i] = db.VectorHit{
				SessionID:    h.SessionID,
				Ordinal:      h.Ordinal,
				OrdinalStart: h.OrdinalStart,
				OrdinalEnd:   h.OrdinalEnd,
				Subordinate:  h.Subordinate,
				Score:        h.Score,
				Snippet:      h.Snippet,
			}
		}
		return out, exhausted, nil
	}, s.ix.MaxSearchCandidates(), nil
}

func TestSearchContentExpandedRealVectorPage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		idleCount int
		distinct  bool
	}{
		{"tied", 3, false},
		{"distinct", 195, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := dbtest.OpenTestDB(t)
			for _, f := range []struct {
				id, ended    string
				start, count int
			}{
				{"active", "2024-06-15T11:59:00Z", 1, 210},
				{"idle", "2024-06-15T10:00:00Z", 211, tc.idleCount},
			} {
				msgs := make([]db.Message, f.count)
				for i := range msgs {
					msgs[i] = dbtest.UserMsg(f.id, i, fmt.Sprintf("%s topic %d", f.id, f.start+i))
				}
				dbtest.SeedSessionWithMessages(t, d, f.id, "project-a", msgs, dbtest.WithMessageCounts(f.count, f.count), func(s *db.Session) { s.EndedAt = &f.ended })
			}
			enc := func(_ context.Context, texts []string) ([][]float32, error) {
				out := make([][]float32, len(texts))
				for i, text := range texts {
					if tc.distinct {
						var id string
						var n int
						fmt.Sscanf(text, "%s topic %d", &id, &n)
						out[i] = []float32{1, float32(n) / 1000, 0}
					} else if strings.Contains(text, "idle") {
						out[i] = []float32{0, 1, 0}
					} else {
						out[i] = []float32{1, 0, 0}
					}
				}
				return out, nil
			}
			ix, err := vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ix.Close()) })
			_, err = ix.Build(ctx, d, enc, kitvec.Generation{Model: "fake-model", Dimensions: 3}, vector.BuildOptions{})
			require.NoError(t, err)
			for _, mode := range []string{"semantic", "hybrid"} {
				t.Run(mode, func(t *testing.T) {
					filter := db.ContentSearchFilter{Pattern: "topic", Mode: mode, Limit: 3, ExcludeActiveSince: time.Date(2024, 6, 15, 11, 50, 0, 0, time.UTC)}
					d.SetVectorSearcher(vectorIndexSearcher{ix: ix, enc: enc, fresh: true})
					want, err := d.SearchContent(ctx, filter)
					require.NoError(t, err)
					require.Len(t, want.Matches, 3)
					d.SetVectorSearcher(vectorIndexSearcher{ix: ix, enc: enc})
					got, err := d.SearchContent(ctx, filter)
					require.NoError(t, err)
					assert.Equal(t, want, got)
				})
			}
		})
	}
}

func (s vectorIndexSearcher) ResolveMessageUnits(
	ctx context.Context, refs []db.MessageRef,
) ([]db.UnitRef, error) {
	return s.ix.ResolveMessageUnits(ctx, refs)
}

// TestSearchContentSemanticCrossMemberChunkCentersOnAnchorMessage is the
// end-to-end regression test for run-chunk snippet mislocation: a run whose
// matched chunk spans two assistant messages must produce a ContentMatch
// whose snippet centers on the ANCHOR message's content. Before the fix, the
// vector layer returned the whole cross-member chunk as the snippet; the db
// layer could not locate that text inside the anchor message's content and
// fell back to centering on the query pattern (absent here), i.e. the start
// of the message — losing the matched region entirely.
func TestSearchContentSemanticCrossMemberChunkCentersOnAnchorMessage(t *testing.T) {
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)

	memberA := "a short first assistant step"
	// The distinctive matched text sits past the snippet window's 60-byte
	// radius from the start of the anchor message, so a start-of-content
	// fallback cannot accidentally include it.
	memberB := strings.Repeat("background context sentence. ", 4) +
		"the particles remain entangled across any distance"
	msgs := []db.Message{
		dbtest.UserMsg("s1", 0, "please explain the experiment results"),
		dbtest.AsstMsg("s1", 1, memberA),
		dbtest.AsstMsg("s1", 2, memberB),
	}
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", msgs,
		dbtest.WithMessageCounts(3, 2))

	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, text := range texts {
			if strings.Contains(text, "entangled") || strings.Contains(text, "quantum") {
				out[i] = []float32{1, 0, 0}
			} else {
				out[i] = []float32{0, 1, 0}
			}
		}
		return out, nil
	}

	ix, err := vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
	require.NoError(t, err)
	defer func() { require.NoError(t, ix.Close()) }()
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 3}
	_, err = ix.Build(ctx, d, enc, gen, vector.BuildOptions{})
	require.NoError(t, err)

	d.SetVectorSearcher(vectorIndexSearcher{ix: ix, enc: enc})

	// The query shares no literal token with the anchor message, so a
	// pattern-based fallback cannot rescue a mislocated snippet.
	page, err := d.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "quantum superposition", Mode: "semantic", Limit: 10,
	})
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches)

	m := page.Matches[0]
	assert.Equal(t, "s1", m.SessionID)
	assert.Equal(t, 2, m.Ordinal,
		"anchor: the member containing the matched chunk's center")
	assert.Contains(t, m.Snippet, "entangled",
		"snippet must center on the anchor message's matched content")
	assert.NotContains(t, m.Snippet, memberA,
		"snippet must not carry text from a different run member")
}
