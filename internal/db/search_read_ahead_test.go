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
	oldCost, oldSamples, oldTier, oldMax := readAheadMinRowCost, readAheadSamples, searchTierMatches, searchRankWalkMaxSessions
	readAheadMinRowCost, readAheadSamples, searchTierMatches, searchRankWalkMaxSessions = 0, 4, 12, 0
	t.Cleanup(func() {
		readAheadMinRowCost, readAheadSamples, searchTierMatches, searchRankWalkMaxSessions = oldCost, oldSamples, oldTier, oldMax
	})
	d := testDB(t)
	for i := range 22 {
		id := fmt.Sprintf("search-%03d", i)
		project := "other"
		if i < 10 {
			project = "eligible"
		}
		insertSession(t, d, id, project)
		insertMessages(t, d, userMsg(id, 0, "needle"))
	}
	t.Run("recency", func(t *testing.T) {
		f := SearchFilter{Query: "needle", Sort: "recency", Limit: 5}
		readAheadMinRowCost = time.Hour
		want, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
		require.NoError(t, err)
		readAheadMinRowCost = 0
		before := rowsRead.Load()
		got, _, _, err := d.searchAttempt(t.Context(), f, false, 0)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Greater(t, rowsRead.Load(), before)
	})
	t.Run("filtered relevance fallback", func(t *testing.T) {
		before := rowsRead.Load()
		page, _, _, err := d.searchAttempt(t.Context(), SearchFilter{Query: "needle", Sort: "relevance", Project: "eligible", Limit: 5, Cursor: 5}, false, 0)
		require.NoError(t, err)
		assert.Len(t, page.Results, 5)
		assert.EqualValues(t, searchTierMatches+1, rowsRead.Load()-before)
	})
}

func TestReadAheadLaneAndPause(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost, oldSamples := readAheadMinRowCost, readAheadSamples
	readAheadMinRowCost, readAheadSamples = 0, 4
	t.Cleanup(func() { readAheadMinRowCost, readAheadSamples = oldCost, oldSamples })
	d := testDB(t)
	insertSession(t, d, "session", "project")
	msgs := make([]Message, 8)
	for i := range msgs {
		msgs[i] = userMsg("session", i, "needle")
	}
	insertMessages(t, d, msgs...)
	const ids = "SELECT id FROM messages"
	t.Run("lane and pause", func(t *testing.T) {
		tx, err := d.getReader().BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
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
		readAheadMinRowCost = time.Hour
		d.readAhead(t.Context(), tx, ids)
		assert.Zero(t, rowsRead.Load())
		readAheadMinRowCost = 0
		var workers atomic.Int64
		readAheadStarted = func() { workers.Add(1) }
		d.readAhead(t.Context(), tx, ids)
		assert.Positive(t, rowsRead.Load())
		assert.EqualValues(t, 2, workers.Load())
		readAheadStarted = nil
	})
	t.Run("drain for swap", func(t *testing.T) {
		before := rowsRead.Load()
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
		assert.Zero(t, rowsRead.Load()-before)
	})
}

func TestReadAheadContentPages(t *testing.T) {
	rowsRead := observeReadAhead(t)
	oldCost, oldSamples, oldBatch, oldNarrow := readAheadMinRowCost, readAheadSamples, substringWalkFirstBatch, substringWalkNarrowBatches
	readAheadSamples, substringWalkFirstBatch, substringWalkNarrowBatches = 4, 1, 1
	t.Cleanup(func() {
		readAheadMinRowCost, readAheadSamples, substringWalkFirstBatch, substringWalkNarrowBatches = oldCost, oldSamples, oldBatch, oldNarrow
	})
	d := testDB(t)
	for i := range 12 {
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
			f := ContentSearchFilter{Pattern: "needle", Mode: mode, Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true, Limit: 5}
			if filtered {
				f.Project, f.DateFrom = "project", "2026-01-01"
			}
			var want ContentSearchPage
			if mode == "substring" && !filtered {
				readAheadMinRowCost = time.Hour
				var err error
				want, err = d.SearchContent(t.Context(), f)
				require.NoError(t, err)
			}
			readAheadMinRowCost = 0
			before := rowsRead.Load()
			got, err := d.SearchContent(t.Context(), f)
			require.NoError(t, err)
			if mode == "substring" && !filtered {
				assert.Equal(t, want, got)
			}
			assert.Greater(t, rowsRead.Load(), before)
		}
	}
}

func TestReadAheadSkillPages(t *testing.T) {
	read := observeReadAhead(t)
	oldCost, oldSamples := readAheadMinRowCost, readAheadSamples
	readAheadMinRowCost, readAheadSamples = time.Hour, 4
	t.Cleanup(func() { readAheadMinRowCost, readAheadSamples = oldCost, oldSamples })
	d := testDB(t)
	insertSession(t, d, "session", "project")
	for i := range 12 {
		msg := asstMsgAt("session", i, "call", "2024-06-01T09:00:00Z")
		msg.ToolCalls = []ToolCall{{SessionID: "session", ToolName: "Skill", Category: "Skill", SkillName: "review"}}
		insertMessages(t, d, msg)
		if i == 2 {
			readAheadMinRowCost = 0
			_, err := d.GetAnalyticsSkills(t.Context(), baseFilter(), "week")
			require.NoError(t, err)
			assert.Zero(t, read.Load())
			readAheadMinRowCost = time.Hour
		}
	}
	_, err := d.getWriter().ExecContext(t.Context(), `UPDATE messages SET timestamp = NULL, model = '' WHERE id = (SELECT message_id FROM tool_calls ORDER BY id LIMIT 1)`)
	require.NoError(t, err)
	ids, err := d.getReader().QueryContext(t.Context(), analyticsSkillRowIDsSQL)
	require.NoError(t, err)
	var all []int64
	for ids.Next() {
		var id int64
		require.NoError(t, ids.Scan(&id))
		all = append(all, id)
	}
	require.NoError(t, ids.Err())
	require.NoError(t, ids.Close())
	require.Len(t, all, 12)
	for _, id := range all {
		rows, err := d.getReader().QueryContext(t.Context(), analyticsSkillReadAheadSQL, id)
		require.NoError(t, err)
		require.True(t, rows.Next())
		assert.False(t, rows.Next())
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	want, err := d.GetAnalyticsSkills(t.Context(), baseFilter(), "week")
	require.NoError(t, err)
	readAheadMinRowCost = 0
	got, err := d.GetAnalyticsSkills(t.Context(), baseFilter(), "week")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.EqualValues(t, 12, read.Load())
	f := baseFilter()
	f.Project = "project"
	_, err = d.GetAnalyticsSkills(t.Context(), f, "week")
	require.NoError(t, err)
	assert.EqualValues(t, 12, read.Load())
}
