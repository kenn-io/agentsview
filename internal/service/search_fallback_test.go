package service_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

type fallbackVectorSearcher struct {
	conceptVectorSearcher
	err error
}

func (s *fallbackVectorSearcher) PrepareSemanticSearch(context.Context, string) (db.VectorSearchPage, int, error) {
	return nil, 0, s.err
}

func TestDirectBackendHybridKeywordFallback(t *testing.T) {
	for _, tc := range []struct {
		name, mode, pattern, reason string
		cause, wantErr              error
		optIn                       bool
		empty                       bool
		wantSetup                   bool
	}{
		{name: "not configured", mode: "hybrid", optIn: true, reason: "not set up", wantSetup: true},
		{name: "building", mode: "hybrid", optIn: true, cause: fmt.Errorf("search unavailable: %w", db.NewSemanticUnavailableError("index is building: 40% complete")), reason: "index is building: 40% complete"},
		{name: "empty", mode: "hybrid", optIn: true, pattern: "absent", empty: true, reason: "not set up", wantSetup: true},
		{name: "no opt in", mode: "hybrid", wantErr: db.ErrSemanticUnavailable},
		{name: "semantic", mode: "semantic", optIn: true, wantErr: db.ErrSemanticUnavailable},
		{name: "transient", mode: "hybrid", optIn: true, cause: fmt.Errorf("%w: offline; log /example:\nserver output", db.ErrSemanticTransient), reason: db.SemanticTransientReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			if !d.HasFTS(t.Context()) {
				t.Skip("fts5 not available")
			}
			seedSearchSession(t, d, "found", "project", "needle")
			searcher := &fallbackVectorSearcher{err: tc.cause}
			if tc.cause != nil {
				d.SetVectorSearcher(searcher)
			}
			pattern := tc.pattern
			if pattern == "" {
				pattern = "needle"
			}
			result, err := service.NewDirectBackend(d, nil).SearchContent(t.Context(), service.ContentSearchRequest{Pattern: pattern, Mode: tc.mode, KeywordFallback: tc.optIn})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "hybrid_keyword", result.EffectiveMode)
			// SQLite keyword matches already include messages holding some of
			// the words, so the note suggests no shorter retry.
			wantNote := "Search by meaning is unavailable: " + tc.reason + ". Showing word matches only."
			if tc.wantSetup {
				wantNote += " To enable search by meaning, run `agentsview index embeddings build` or turn it on in Settings → Embeddings → Turn on."
			}
			assert.Equal(t, wantNote, result.Note)
			if tc.empty {
				assert.Empty(t, result.Matches)
			} else {
				require.Len(t, result.Matches, 1)
			}
		})
	}
}

func TestHTTPBackendHybridKeywordFallback(t *testing.T) {
	env := newHTTPBackendEnv(t, withHTTPStore(func(d *archivedb.DB) archivedb.Store { seedSearchSession(t, d, "found", "project", "needle"); return d }))
	result, err := env.Backend("", false).SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "needle", Mode: "hybrid", KeywordFallback: true})
	require.NoError(t, err)
	assert.Equal(t, "hybrid_keyword", result.EffectiveMode)
	assert.NotEmpty(t, result.Note)
}

func TestHybridFallbackWithContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, note string
		semanticErr      error
		empty            bool
	}{
		{name: "late words", mode: "hybrid_semantic", note: "Search by words is unavailable: it took too long or its index is rebuilding."},
		{name: "late meaning", semanticErr: db.NewSemanticUnavailableError("it took longer than 10 seconds"), mode: "hybrid_keyword", note: "longer than 10 seconds"},
		{name: "failure after words", semanticErr: db.ErrSemanticTransient, mode: "hybrid_keyword", note: db.SemanticTransientReason},
		{name: "failure after empty words", semanticErr: db.ErrSemanticTransient, empty: true, mode: "hybrid_keyword", note: db.SemanticTransientReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeContentStore{
				page:    db.ContentSearchPage{KeywordLate: tc.semanticErr == nil, SemanticErr: tc.semanticErr},
				windows: map[string][]db.Message{contextWindowKey("found", 5): contextWindowFixture("found", 5)[1:4]},
			}
			if !tc.empty {
				store.page.Matches = []db.ContentMatch{{SessionID: "found", Ordinal: 5}}
			}
			result, err := service.NewReadOnlyBackend(store).SearchContent(t.Context(), service.ContentSearchRequest{
				Pattern: "needle", Mode: "hybrid", KeywordFallback: true, Context: 1,
			})
			require.NoError(t, err)
			require.Len(t, store.filters, 1, "a completed word search must not be repeated")
			assert.True(t, store.filters[0].AllowPartial)
			assert.Equal(t, tc.mode, result.EffectiveMode)
			assert.Contains(t, result.Note, tc.note)
			if tc.empty {
				assert.Empty(t, result.Matches)
				return
			}
			require.Len(t, result.Matches, 1)
			require.Len(t, result.Matches[0].ContextAfter, 1)
			assert.Equal(t, "after1", result.Matches[0].ContextAfter[0].Content)
		})
	}
}
