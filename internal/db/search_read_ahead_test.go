package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingReadAheadQuerier struct {
	messageRowsQuerier
	queries int
}

func (q *countingReadAheadQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.queries++
	return q.messageRowsQuerier.QueryContext(ctx, query, args...)
}

func observeReadAhead(t *testing.T) *atomic.Int64 {
	t.Helper()
	var rows atomic.Int64
	readAheadFinished = func(n int64) { rows.Add(n) }
	t.Cleanup(func() { readAheadFinished, readAheadStarted = nil, nil })
	return &rows
}

func TestReadAheadSearchPages(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost, oldTier, oldMax := readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions
	readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions = 0, 40, 0
	t.Cleanup(func() { readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions = oldCost, oldTier, oldMax })
	d := testDB(t)
	for i := range 60 {
		id := fmt.Sprintf("search-%03d", i)
		insertSession(t, d, id, "project", func(s *Session) {
			if i != 0 {
				s.StartedAt = new("2026-05-01T00:00:00Z")
				s.EndedAt = new("2026-05-01T01:00:00Z")
			}
		})
		insertMessages(t, d, userMsg(id, 0, "common needle phrase"))
	}
	for _, sort := range []string{"recency", "relevance"} {
		for _, filtered := range []bool{false, true} {
			for _, cursor := range []int{0, 10} {
				f := SearchFilter{Query: `"needle phrase"`, Sort: sort, Limit: 5, Cursor: cursor}
				if filtered {
					f.Project, f.DateFrom = "project", "2026-01-01"
				}
				readAheadMinRowCost = time.Hour
				before := rowsRead.Load()
				want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
				require.NoError(t, err)
				assert.Equal(t, before, rowsRead.Load())
				readAheadMinRowCost = 0
				got, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
				require.NoError(t, err)
				assert.Equal(t, want, got)
				assert.Greater(t, rowsRead.Load(), before)
			}
		}
	}
}

func TestReadAheadLaneAndPause(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost := readAheadMinRowCost
	readAheadMinRowCost = 0
	t.Cleanup(func() { readAheadMinRowCost = oldCost })
	d := testDB(t)
	insertSession(t, d, "session", "project")
	msgs := make([]Message, 64)
	for i := range msgs {
		msgs[i] = userMsg("session", i, "needle")
	}
	insertMessages(t, d, msgs...)
	tx, err := d.getReader().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	const ids = "SELECT id FROM messages"
	var releases []func()
	for range readAheadSlots {
		release, ok := d.readAheads.tryAcquire(readAheadSlots)
		require.True(t, ok)
		releases = append(releases, release)
	}
	q := &countingReadAheadQuerier{messageRowsQuerier: tx}
	d.readAhead(t.Context(), q, ids)
	assert.Zero(t, q.queries)
	assert.Zero(t, rowsRead.Load())
	for _, release := range releases {
		release()
	}
	resume := d.pauseReadsLocked()
	d.readAhead(t.Context(), tx, ids)
	resume()
	assert.Zero(t, rowsRead.Load())
	var workers atomic.Int64
	readAheadStarted = func() { workers.Add(1) }
	d.readAhead(t.Context(), tx, ids)
	assert.Positive(t, rowsRead.Load())
	assert.EqualValues(t, 2, workers.Load())
	before := rowsRead.Load()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d.readAhead(ctx, tx, ids)
	assert.Equal(t, before, rowsRead.Load())
}

func TestReadAheadContentPages(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost, oldBatch, oldNarrow := readAheadMinRowCost, substringWalkFirstBatch, substringWalkNarrowBatches
	substringWalkFirstBatch, substringWalkNarrowBatches = 1, 1
	t.Cleanup(func() {
		readAheadMinRowCost, substringWalkFirstBatch, substringWalkNarrowBatches = oldCost, oldBatch, oldNarrow
	})
	d := testDB(t)
	for i := range 64 {
		id := fmt.Sprintf("content-%03d", i)
		ended := "2026-01-01T00:00:00Z"
		if i < 4 {
			ended = "2026-06-01T00:00:00Z"
		}
		insertSession(t, d, id, "project", func(s *Session) { s.StartedAt, s.EndedAt = &ended, &ended })
		var msgs []Message
		for j := range 5 {
			content := "ordinary filler"
			if i >= 4 && j == 0 {
				content = "old needle phrase"
			}
			msgs = append(msgs, userMsg(id, j, content))
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, msgs))
	}
	_, err := d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET message_count = 5, user_message_count = 5`)
	require.NoError(t, err)
	for _, mode := range []string{"substring", "regex"} {
		for _, filtered := range []bool{false, true} {
			for _, cursor := range []int{0, 10} {
				f := ContentSearchFilter{Pattern: "needle", Mode: mode, Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true, Limit: 5, Cursor: cursor}
				if filtered {
					f.Project, f.DateFrom = "project", "2026-01-01"
				}
				readAheadMinRowCost = time.Hour
				before := rowsRead.Load()
				want, err := d.SearchContent(t.Context(), f)
				require.NoError(t, err)
				assert.Equal(t, before, rowsRead.Load())
				readAheadMinRowCost = 0
				got, err := d.SearchContent(t.Context(), f)
				require.NoError(t, err)
				assert.Equal(t, want, got)
				assert.Greater(t, rowsRead.Load(), before)
			}
		}
	}
}

func TestReadAheadDrainsForSwap(t *testing.T) {
	observeReadAhead(t)
	oldCost := readAheadMinRowCost
	readAheadMinRowCost = 0
	t.Cleanup(func() { readAheadMinRowCost = oldCost })
	d := testDB(t)
	insertSession(t, d, "session", "project")
	msgs := make([]Message, 64)
	for i := range msgs {
		msgs[i] = userMsg("session", i, "needle")
	}
	insertMessages(t, d, msgs...)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	readAheadStarted = func() { once.Do(func() { close(started); <-release }) }
	searchDone := make(chan error, 1)
	go func() {
		_, _, _, err := d.searchAttempt(t.Context(), SearchFilter{Query: "needle", Sort: "recency", Limit: 5}, false, 0)
		searchDone <- err
	}()
	<-started
	swapPaused := make(chan struct{})
	swapDone := make(chan error, 1)
	go func() {
		swapDone <- d.WithArchiveSwap(t.Context(), func(s *ArchiveSwap) error {
			close(swapPaused)
			if err := s.Close(t.Context()); err != nil {
				return err
			}
			return s.Reopen()
		})
	}()
	<-swapPaused
	close(release)
	require.NoError(t, <-searchDone)
	require.NoError(t, <-swapDone)
}

func TestReadAheadSearchCancellation(t *testing.T) {
	observeReadAhead(t)
	oldCost := readAheadMinRowCost
	readAheadMinRowCost = 0
	t.Cleanup(func() { readAheadMinRowCost = oldCost })
	d := testDB(t)
	insertSession(t, d, "session", "project")
	msgs := make([]Message, 64)
	for i := range msgs {
		msgs[i] = userMsg("session", i, "needle")
	}
	insertMessages(t, d, msgs...)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	readAheadStarted = func() { once.Do(func() { close(started); <-release }) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.searchAttempt(ctx, SearchFilter{Query: "needle", Sort: "recency", Limit: 5}, false, 0)
		done <- err
	}()
	<-started
	cancel()
	close(release)
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestReadAheadFilteredRelevanceFallbackWarmsOnce(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost, oldTier, oldMax := readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions
	readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions = 0, 40, 0
	t.Cleanup(func() { readAheadMinRowCost, searchTierMatches, searchRankWalkMaxSessions = oldCost, oldTier, oldMax })
	d := testDB(t)
	for i := range 60 {
		id := fmt.Sprintf("fallback-%03d", i)
		project := "other"
		if i < 10 {
			project = "eligible"
		}
		insertSession(t, d, id, project)
		insertMessages(t, d, userMsg(id, 0, "needle"))
	}
	page, _, _, err := d.searchAttempt(t.Context(), SearchFilter{Query: "needle", Sort: "relevance", Project: "eligible", Limit: 5, Cursor: 5}, false, 0)
	require.NoError(t, err)
	assert.Len(t, page.Results, 5)
	assert.EqualValues(t, searchTierMatches+1, rowsRead.Load())
}
