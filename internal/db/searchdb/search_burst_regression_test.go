package searchdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestArchiveFTSAndSessionSearchWaitForCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, mode, sessionID string
		sessionSearch         bool
		vectorScope           bool
		wantError             error
	}{
		{name: "archive fts", mode: "fts", wantError: context.Canceled},
		{name: "archive hybrid", mode: "hybrid", wantError: context.Canceled},
		{name: "scoped fts", mode: "fts", sessionID: "s1"},
		{name: "scoped hybrid", mode: "hybrid", sessionID: "s1"},
		{name: "archive hybrid vector scope", mode: "hybrid", vectorScope: true, wantError: context.Canceled},
		{name: "session search", sessionSearch: true, wantError: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.RequireFTS(t, d.DB)
			coretest.SeedSearchSession(t, d.DB, "s1", "project", [][2]string{{"user", "needle"}})
			var searcher *fakeVectorSearcher
			var recorder *coretest.ReadinessConnector
			if tc.vectorScope {
				searcher = &fakeVectorSearcher{hits: []db.VectorHit{{SessionID: "s1"}}}
				d.SetVectorSearcher(searcher)
				recorder = &coretest.ReadinessConnector{
					Dsn: db.MakeDSN(d.Path(), true),
					Match: func(string, []driver.NamedValue) bool {
						return searcher.calls > 0
					},
				}
				reader := sql.OpenDB(recorder)
				original := d.SwapReaderForTest(reader)
				t.Cleanup(func() {
					d.SwapReaderForTest(original)
					require.NoError(t, reader.Close())
				})
			}
			synctest.Test(t, func(t *testing.T) {
				for range db.FTSSearchSlots {
					release, err := d.AcquireFTSLane(t.Context())
					require.NoError(t, err)
					defer release()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type result struct {
					page db.ContentSearchPage
					err  error
				}
				done := make(chan result, 1)
				go func() {
					if tc.sessionSearch {
						_, err := d.Search(ctx, db.SearchFilter{Query: "needle"})
						done <- result{err: err}
						return
					}
					page, err := d.SearchContent(ctx, db.ContentSearchFilter{
						Mode: tc.mode, Pattern: "needle", SessionID: tc.sessionID,
						KeywordOnly: tc.mode == "hybrid" && !tc.vectorScope,
					})
					done <- result{page: page, err: err}
				}()
				synctest.Wait()
				if tc.wantError != nil {
					select {
					case got := <-done:
						require.FailNow(t, "search returned before admission", "%v", got.err)
					default:
					}
					if tc.vectorScope {
						require.Positive(t, searcher.calls, "vector search should run before the scope read waits")
						require.Zero(t, recorder.Reads.Load(), "the vector scope read must wait for a search slot")
					}
					cancel()
					got := <-done
					require.ErrorIs(t, got.err, tc.wantError)
				} else {
					select {
					case got := <-done:
						require.NoError(t, got.err)
						require.Len(t, got.page.Matches, 1)
					default:
						cancel()
						got := <-done
						require.NoError(t, got.err, "scoped search must not wait for an FTS slot")
						require.Len(t, got.page.Matches, 1)
					}
				}
				require.Zero(t, d.FTSSearches.WaitCount)
				require.Zero(t, d.FTSSearches.WaitDuration)
			})
		})
	}
}

func TestContentScanLaneIsolation(t *testing.T) {
	t.Run("archive scans queue while session scans run", func(t *testing.T) {
		for _, mode := range []string{"substring", "terms", "regex"} {
			t.Run(mode, func(t *testing.T) {
				d := testDB(t)
				coretest.SeedSearchSession(t, d.DB, "s1", "project", [][2]string{{"user", "needle"}})
				synctest.Test(t, func(t *testing.T) {
					for range db.ContentScanSlots {
						release, err := d.AcquireContentScanLane(t.Context())
						require.NoError(t, err)
						defer release()
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					scanDone := make(chan error, 1)
					go func() {
						_, err := d.SearchContent(ctx, db.ContentSearchFilter{Mode: mode, Pattern: "needle"})
						scanDone <- err
					}()
					synctest.Wait()

					page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
						Mode: mode, Pattern: "needle", SessionID: "s1",
					})
					require.NoError(t, err)
					require.Len(t, page.Matches, 1)

					cancel()
					require.ErrorIs(t, <-scanDone, context.Canceled)
				})
			})
		}
	})
}

func TestSearchEmptyFTSQueryDoesNotWaitForCapacity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	db.FTSSyntaxDB() // its connection goroutine must start outside the bubble
	synctest.Test(t, func(t *testing.T) {
		for range db.FTSSearchSlots {
			release, err := d.AcquireFTSLane(t.Context())
			require.NoError(t, err)
			defer release()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			page SearchPage
			err  error
		}
		done := make(chan result, 1)
		go func() {
			page, err := d.Search(ctx, db.SearchFilter{Query: `""`})
			done <- result{page: page, err: err}
		}()
		synctest.Wait()
		select {
		case got := <-done:
			require.NoError(t, got.err)
			require.Empty(t, got.page.Results)
		default:
			cancel()
			got := <-done
			require.NoError(t, got.err, "an empty query should return before acquiring an FTS slot")
			require.Empty(t, got.page.Results)
		}
	})
}
