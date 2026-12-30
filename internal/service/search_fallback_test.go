package service_test

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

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
			wantNote := "Search by meaning is unavailable: " + tc.reason + ". Returned hybrid keyword matches only."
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

type timedHybridSearcher struct {
	conceptVectorSearcher
	wait             time.Duration
	failure, unitErr error
}

func (s *timedHybridSearcher) PrepareSemanticSearch(ctx context.Context, query string) (db.VectorSearchPage, int, error) {
	select {
	case <-ctx.Done():
		time.Sleep(time.Second) // Model cleanup before the canceled lookup releases its reader.
		return nil, 0, ctx.Err()
	case <-time.After(s.wait):
	}
	if s.failure != nil {
		return nil, 0, s.failure
	}
	return s.conceptVectorSearcher.PrepareSemanticSearch(ctx, query)
}

func (s *timedHybridSearcher) ResolveMessageUnits(ctx context.Context, refs []db.MessageRef) ([]db.UnitRef, error) {
	if s.unitErr != nil {
		return nil, s.unitErr
	}
	return s.conceptVectorSearcher.ResolveMessageUnits(ctx, refs)
}

func TestHybridFallbackWithContext(t *testing.T) {
	t.Parallel()
	// Start the shared SQLite syntax checker outside the virtual clock.
	db.FTSSyntaxDB()
	hit := []db.VectorHit{{SessionID: "found"}}
	gone := []db.VectorHit{{SessionID: "found", Ordinal: 5, OrdinalStart: 5, OrdinalEnd: 5}}
	for _, tc := range []struct {
		name, expression            string
		wantErr                     error
		hits                        []db.VectorHit
		failure, unitErr            error
		emptyWords, strict, invalid bool
		words, meaning, want        int
		mode, note                  string
	}{
		{name: "invalid expression", expression: `"absent" OR`, invalid: true, hits: hit, words: 15},
		{name: "valid expression", expression: `"absent" OR "needle"`, hits: hit, words: 15, want: 10, mode: "hybrid_semantic"},
		{name: "word timeout before hit", hits: hit, words: 122, meaning: 121, want: 121, mode: "hybrid_semantic"},
		{name: "word timeout without hit", words: 122, meaning: 121, want: 121, wantErr: context.DeadlineExceeded},
		{name: "all word slots busy", hits: hit, words: 15, want: 10, mode: "hybrid_semantic", note: "word lookup took too long"},
		{name: "meaning blocked", meaning: 15, want: 11, mode: "hybrid_keyword", note: "longer than 10 seconds"},
		{name: "no meaning matches", words: 15, want: 15},
		{name: "message gone", hits: gone, words: 15, want: 15},
		{name: "failure after words", failure: db.ErrSemanticTransient, meaning: 5, want: 5, mode: "hybrid_keyword", note: db.SemanticTransientReason},
		{name: "failure after empty words", failure: db.ErrSemanticTransient, emptyWords: true, meaning: 5, want: 5, mode: "hybrid_keyword", note: db.SemanticTransientReason},
		{name: "failure before words", failure: db.ErrSemanticTransient, words: 8, meaning: 5, want: 8, mode: "hybrid_keyword", note: db.SemanticTransientReason},
		{name: "strict failure", failure: db.ErrSemanticTransient, strict: true, meaning: 5, want: 5},
		{name: "unavailable units", failure: db.ErrSemanticUnavailable, unitErr: db.ErrSemanticUnavailable, meaning: 5, want: 5, mode: "hybrid_keyword", note: "not set up"},
		{name: "slow meaning", hits: hit, emptyWords: true, meaning: 121, want: 121},
		{name: "strict slow meaning", hits: hit, emptyWords: true, strict: true, meaning: 121, want: 121},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			if !d.HasFTS(t.Context()) {
				t.Skip("fts5 not available")
			}
			seedServiceSearchSession(t, d, "found", "project", "needle")
			req := service.ContentSearchRequest{Pattern: "needle", Mode: "hybrid", KeywordFallback: !tc.strict, Context: 1}
			if tc.expression != "" {
				req.Pattern = tc.expression
			}
			if tc.emptyWords {
				req.Pattern = "absent"
			}
			if tc.meaning > 120 {
				req.Context = 0
			}
			d.SetVectorSearcher(&timedHybridSearcher{
				wait: time.Duration(tc.meaning) * time.Second, failure: tc.failure, unitErr: tc.unitErr,
				conceptVectorSearcher: conceptVectorSearcher{hits: map[string][]db.VectorHit{req.Pattern: tc.hits}, ks: make(map[string][]int)},
			})
			synctest.Test(t, func(t *testing.T) {
				holdSlots := func(seconds int) {
					for range db.FTSSearchSlots {
						release, ok := d.FTSSearches.TryAcquire(db.FTSSearchSlots)
						if assert.True(t, ok) {
							time.AfterFunc(time.Duration(seconds)*time.Second, release)
						}
					}
				}
				if tc.words > 0 {
					holdSlots(tc.words)
				} else if tc.failure != nil {
					// Occupy every slot after words finish so a retry would delay the answer.
					time.AfterFunc(time.Second, func() { holdSlots(30) })
				}
				start := time.Now()
				result, err := service.NewDirectBackend(d, nil).SearchContent(t.Context(), req)
				if tc.invalid {
					require.ErrorAs(t, err, new(*db.SearchInputError))
					return
				}
				assert.Equal(t, time.Duration(tc.want)*time.Second, time.Since(start))
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
					return
				}
				if tc.failure != nil && tc.strict {
					require.ErrorIs(t, err, tc.failure)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.mode, result.EffectiveMode)
				if tc.note != "" {
					assert.Contains(t, result.Note, tc.note)
				}
				if tc.emptyWords && tc.failure != nil {
					assert.Empty(t, result.Matches)
					return
				}
				require.Len(t, result.Matches, 1)
				assert.Equal(t, 0, result.Matches[0].Ordinal)
				if req.Context > 0 {
					require.Len(t, result.Matches[0].ContextAfter, 1)
					assert.Equal(t, "understood", result.Matches[0].ContextAfter[0].Content)
				}
			})
		})
	}
}
