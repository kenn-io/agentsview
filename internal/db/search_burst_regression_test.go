package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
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
			requireFTS(t, d)
			seedSearchSession(t, d, "s1", "project", [][2]string{{"user", "needle"}})
			var searcher *fakeVectorSearcher
			var recorder *readinessConnector
			if tc.vectorScope {
				searcher = &fakeVectorSearcher{hits: []VectorHit{{SessionID: "s1"}}}
				d.SetVectorSearcher(searcher)
				recorder = &readinessConnector{
					dsn: makeDSN(d.Path(), true),
					match: func(string, []driver.NamedValue) bool {
						return searcher.calls > 0
					},
				}
				reader := sql.OpenDB(recorder)
				original := d.reader.Swap(reader)
				t.Cleanup(func() {
					d.reader.Store(original)
					require.NoError(t, reader.Close())
				})
			}
			synctest.Test(t, func(t *testing.T) {
				for range ftsSearchSlots {
					release, err := d.acquireFTSLane(t.Context())
					require.NoError(t, err)
					defer release()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type result struct {
					page ContentSearchPage
					err  error
				}
				done := make(chan result, 1)
				go func() {
					if tc.sessionSearch {
						_, err := d.Search(ctx, SearchFilter{Query: "needle"})
						done <- result{err: err}
						return
					}
					page, err := d.SearchContent(ctx, ContentSearchFilter{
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
						require.Zero(t, recorder.reads.Load(), "the vector scope read must wait for a search slot")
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
				require.Zero(t, d.ftsSearches.waitCount)
				require.Zero(t, d.ftsSearches.waitDuration)
			})
		})
	}
}

func TestAnalyticsSummaryRunsWhileContentScansFillTheirLane(t *testing.T) {
	for _, mode := range []string{"substring", "terms", "regex"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			seedSearchSession(t, d, "s1", "project", [][2]string{{"user", "needle"}, {"assistant", "answer"}})
			synctest.Test(t, func(t *testing.T) {
				for range contentScanSlots {
					release, err := d.acquireContentScanLane(t.Context())
					require.NoError(t, err)
					defer release()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				scanDone := make(chan error, 1)
				go func() {
					_, err := d.SearchContent(ctx, ContentSearchFilter{Mode: mode, Pattern: "needle"})
					scanDone <- err
				}()
				synctest.Wait()
				select {
				case err := <-scanDone:
					require.FailNow(t, "archive scan returned before lane admission", "%v", err)
				default:
				}

				summary, err := d.GetAnalyticsSummary(t.Context(), AnalyticsFilter{Timezone: "UTC"})
				require.NoError(t, err)
				require.Equal(t, 1, summary.TotalSessions)
				require.Equal(t, 1, summary.TotalMessages)
				require.Zero(t, d.bulkReads.waitCount)

				cancel()
				require.ErrorIs(t, <-scanDone, context.Canceled)
			})
		})
	}
}

func TestSessionScopedContentSearchDoesNotWaitForArchiveScanSlots(t *testing.T) {
	for _, mode := range []string{"substring", "terms", "regex"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			seedSearchSession(t, d, "s1", "project", [][2]string{{"user", "needle"}, {"assistant", "answer"}})
			synctest.Test(t, func(t *testing.T) {
				for range contentScanSlots {
					release, err := d.acquireContentScanLane(t.Context())
					require.NoError(t, err)
					defer release()
				}
				page, err := d.SearchContent(t.Context(), ContentSearchFilter{
					Mode: mode, Pattern: "needle", SessionID: "s1",
				})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
			})
		})
	}
}

func TestFTSAndSessionSearchRunWhileContentScansFillTheirLane(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedSearchSession(t, d, "s1", "project", [][2]string{{"user", "needle"}, {"assistant", "answer"}})
	synctest.Test(t, func(t *testing.T) {
		for range contentScanSlots {
			release, err := d.acquireContentScanLane(t.Context())
			require.NoError(t, err)
			defer release()
		}
		searchCtx, cancelSearch := context.WithCancel(t.Context())
		defer cancelSearch()
		contentCtx, cancelContent := context.WithCancel(t.Context())
		defer cancelContent()
		type searchResult struct {
			page SearchPage
			err  error
		}
		type contentResult struct {
			page ContentSearchPage
			err  error
		}
		searchDone := make(chan searchResult, 1)
		contentDone := make(chan contentResult, 1)
		go func() {
			page, err := d.Search(searchCtx, SearchFilter{Query: "needle"})
			searchDone <- searchResult{page: page, err: err}
		}()
		go func() {
			page, err := d.SearchContent(contentCtx, ContentSearchFilter{Mode: "fts", Pattern: "needle"})
			contentDone <- contentResult{page: page, err: err}
		}()
		synctest.Wait()
		select {
		case got := <-searchDone:
			require.NoError(t, got.err)
			require.Len(t, got.page.Results, 1)
		default:
			cancelSearch()
			got := <-searchDone
			require.NoError(t, got.err, "session search must not wait for the content-scan lane")
			require.Len(t, got.page.Results, 1)
		}
		select {
		case got := <-contentDone:
			require.NoError(t, got.err)
			require.Len(t, got.page.Matches, 1)
		default:
			cancelContent()
			got := <-contentDone
			require.NoError(t, got.err, "FTS content search must not wait for the content-scan lane")
			require.Len(t, got.page.Matches, 1)
		}
	})
}

func TestSearchEmptyFTSQueryDoesNotWaitForCapacity(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	synctest.Test(t, func(t *testing.T) {
		for range ftsSearchSlots {
			release, err := d.acquireFTSLane(t.Context())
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
			page, err := d.Search(ctx, SearchFilter{Query: `""`})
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
