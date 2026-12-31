package service_test

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

type readinessVectorSearcher struct {
	conceptVectorSearcher
	status          db.SemanticReadiness
	countsRequested []bool
	blockCounts     bool
}

func (s *readinessVectorSearcher) SemanticReadiness(
	ctx context.Context, counts bool,
) (db.SemanticReadiness, error) {
	s.countsRequested = append(s.countsRequested, counts)
	if !counts {
		return db.SemanticReadiness{State: "unknown", Reason: "counts_unavailable"}, nil
	}
	if s.blockCounts {
		<-ctx.Done()
		return db.SemanticReadiness{}, ctx.Err()
	}
	return s.status, nil
}

func TestSearchContentDoesNotWaitForCoverageCounts(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedServiceSearchSession(t, d, "target", "proj", "marker")
	for _, mode := range []string{"hybrid", "semantic", "substring"} {
		t.Run(mode, func(t *testing.T) {
			searcher := &readinessVectorSearcher{blockCounts: true}
			searcher.hits = map[string][]db.VectorHit{"marker": {{SessionID: "target", Score: 0.9}}}
			searcher.ks = map[string][]int{}
			d.SetVectorSearcher(searcher)
			backend := service.NewDirectBackend(d, nil)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result, err := backend.SearchContent(ctx, service.ContentSearchRequest{Pattern: "marker", Mode: mode})
			require.NoError(t, err)
			assert.Equal(t, []bool{false}, searcher.countsRequested)
			require.NotEmpty(t, result.Matches)
			assert.Equal(t, "target", result.Matches[0].SessionID)
		})
	}
}

func TestDirectMemoryStatusOnlyCountsOnExplicitRequest(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	searcher := &readinessVectorSearcher{status: db.SemanticReadiness{
		State: "partial", Generation: "generation-a", Embedded: 9, Missing: 2,
		Reason: "index_incomplete",
	}}
	database.SetVectorSearcher(searcher)
	backend := service.NewDirectBackend(database, nil)

	status, err := service.GetMemoryStatus(t.Context(), backend)
	require.NoError(t, err)
	assert.Equal(t, service.MemoryPartial, status.Status)
	assert.Equal(t, "sqlite", status.Archive.Backend)
	assert.False(t, status.Archive.ReadOnly)
	assert.Equal(t, service.MemoryReady, status.Lexical.Status)
	assert.Equal(t, service.MemoryPartial, status.Semantic.Status)
	assert.Equal(t, service.MemoryUnknown, status.Sources.Status)
	assert.Equal(t, "source_telemetry_unavailable", status.Sources.Reason)

	search, err := backend.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "absent", Mode: "substring",
	})
	require.NoError(t, err)
	assert.Equal(t, "generation-a", status.Semantic.Generation)
	assert.EqualValues(t, 9, *status.Semantic.Embedded)
	assert.EqualValues(t, 2, *status.Semantic.Missing)
	assert.Equal(t, status.Lexical, search.Coverage.Lexical)
	assert.Equal(t, service.MemoryPartial, search.Coverage.Status)
	assert.Equal(t, service.MemoryVectorStatus{Status: service.MemoryUnknown, Reason: "counts_unavailable"}, search.Coverage.Semantic)
	_, err = backend.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "still absent", Mode: "substring",
	})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, false}, searcher.countsRequested)
}

func TestMemoryStatusUnsupportedServiceIsExplicit(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	legacy := struct{ service.SessionService }{
		SessionService: service.NewDirectBackend(database, nil),
	}

	status, err := service.GetMemoryStatus(t.Context(), legacy)
	require.NoError(t, err)
	assert.Equal(t, service.MemoryUnknown, status.Status)
	assert.Equal(t, "unsupported", status.Lexical.Reason)
	assert.Equal(t, "unsupported", status.Semantic.Reason)
}

func TestMemoryStatusSemanticCountPresence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status db.SemanticReadiness
		want   string
	}{
		{
			name:   "unmeasured counts",
			status: db.SemanticReadiness{State: "ready", Reason: "counts_unavailable"},
			want:   `{"status":"ready","reason":"counts_unavailable"}`,
		},
		{
			name:   "measured counts",
			status: db.SemanticReadiness{State: "partial", Generation: "gen-1", Embedded: 9, Missing: 2, Reason: "index_incomplete"},
			want:   `{"status":"partial","reason":"index_incomplete","generation":"gen-1","embedded":9,"missing":2}`,
		},
		{
			name:   "measured zero counts",
			status: db.SemanticReadiness{State: "ready", Generation: "gen-1"},
			want:   `{"status":"ready","generation":"gen-1","embedded":0,"missing":0}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			database.SetVectorSearcher(&readinessVectorSearcher{status: tc.status})
			backend := service.NewDirectBackend(database, nil)
			status, err := service.GetMemoryStatus(t.Context(), backend)
			require.NoError(t, err)
			encoded, err := json.Marshal(status.Semantic)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(encoded))
		})
	}
}
