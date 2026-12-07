package vector

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	kitvec "go.kenn.io/kit/vector"
)

type hybridTestSearcher struct {
	ix    *Index
	enc   kitvec.EncodeFunc
	fresh bool
	scans *[]int
}

func (s hybridTestSearcher) PrepareSemanticSearch(ctx context.Context, query string) (db.VectorSearchPage, int, error) {
	search, err := s.ix.prepareSearch(ctx, s.enc, query, 400, func(limit int, wide bool) {
		if wide {
			*s.scans = append(*s.scans, -limit)
		} else {
			*s.scans = append(*s.scans, limit)
		}
	}, nil)
	if err != nil {
		return nil, 0, err
	}
	return func(ctx context.Context, limit int) ([]db.VectorHit, bool, error) {
		var hits []Hit
		var exhausted bool
		var err error
		if s.fresh {
			hits, exhausted, err = s.ix.SearchPage(ctx, s.enc, query, limit)
		} else {
			hits, exhausted, err = search(ctx, limit)
		}
		if err != nil {
			return nil, false, err
		}
		out := make([]db.VectorHit, len(hits))
		for i, h := range hits {
			out[i] = db.VectorHit{SessionID: h.SessionID, Ordinal: h.Ordinal, OrdinalStart: h.OrdinalStart, OrdinalEnd: h.OrdinalEnd, Subordinate: h.Subordinate, Score: h.Score, Snippet: h.Snippet}
		}
		return out, exhausted, nil
	}, s.ix.MaxSearchCandidates(), nil
}

func (s hybridTestSearcher) ResolveMessageUnits(ctx context.Context, refs []db.MessageRef) ([]db.UnitRef, error) {
	return s.ix.ResolveMessageUnits(ctx, refs)
}

func TestHybridSearchReusesCertifiedWindow(t *testing.T) {
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	for _, f := range []struct {
		id, ended    string
		start, count int
	}{
		{"active", "2024-06-15T11:59:00Z", 1, 210},
		{"idle", "2024-06-15T10:00:00Z", 211, 195},
	} {
		msgs := make([]db.Message, f.count)
		for i := range msgs {
			msgs[i] = dbtest.UserMsg(f.id, i, fmt.Sprintf("topic %d", f.start+i))
		}
		dbtest.SeedSessionWithMessages(t, d, f.id, "project-a", msgs, dbtest.WithMessageCounts(f.count, f.count), func(s *db.Session) { s.EndedAt = &f.ended })
	}
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, text := range texts {
			var n int
			if strings.HasPrefix(text, "topic ") {
				fmt.Sscanf(text, "topic %d", &n)
			}
			out[i] = []float32{1, float32(n) / 1000, 0}
		}
		return out, nil
	}
	ix := openTestIndex(t)
	_, err := ix.Build(ctx, d, enc, fakeGeneration("fake-model"), BuildOptions{})
	require.NoError(t, err)
	filter := db.ContentSearchFilter{Pattern: "topic", Mode: "hybrid", Limit: 3, ExcludeActiveSince: time.Date(2024, 6, 15, 11, 50, 0, 0, time.UTC)}
	var scans []int
	d.SetVectorSearcher(hybridTestSearcher{ix: ix, enc: enc, fresh: true, scans: &scans})
	want, err := d.SearchContent(ctx, filter)
	require.NoError(t, err)
	require.Len(t, want.Matches, 3)
	d.SetVectorSearcher(hybridTestSearcher{ix: ix, enc: enc, scans: &scans})
	got, err := d.SearchContent(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, []int{200, -400}, scans)
}
