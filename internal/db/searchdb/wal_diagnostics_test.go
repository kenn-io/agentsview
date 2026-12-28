package searchdb

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestReaderLaneWaitDiagnostics(t *testing.T) {
	type waitCase struct {
		name          string
		cancel        bool
		wait          time.Duration
		wantLog       bool
		crossTick     bool
		checkDuration bool
	}
	type waitLane struct {
		name    string
		slots   int
		acquire func(*Searcher, context.Context) (func(), error)
		lane    func(*Searcher) *db.ReaderLane
		stats   func(*db.WalDiagnostics) *sql.DBStats
		cases   []waitCase
	}
	lanes := []waitLane{
		{
			name:  "bulk read",
			slots: db.BulkReadSlots,
			acquire: func(d *Searcher, ctx context.Context) (func(), error) {
				return d.AcquireBulkRead(ctx)
			},
			lane:  func(d *Searcher) *db.ReaderLane { return &d.BulkReads },
			stats: func(diag *db.WalDiagnostics) *sql.DBStats { return &diag.BulkStats },
			cases: []waitCase{
				{"admitted wait", false, 2 * time.Second, true, false, true},
				{"canceled wait", true, 2 * time.Second, true, false, true},
				{"below threshold", true, 500 * time.Millisecond, false, false, true}, //nolint:kennlint // deadlinetest: the case advances only the synctest clock to check absence of a wait diagnostic
				{"admitted wait crosses tick", false, 2 * time.Second, true, true, true},
				{"canceled wait crosses tick", true, 2 * time.Second, true, true, true},
			},
		},
		{
			name:  "content scan",
			slots: db.ContentScanSlots,
			acquire: func(d *Searcher, ctx context.Context) (func(), error) {
				return d.AcquireContentScanLane(ctx)
			},
			lane:  func(d *Searcher) *db.ReaderLane { return &d.ContentScans },
			stats: func(diag *db.WalDiagnostics) *sql.DBStats { return &diag.ContentStats },
			cases: []waitCase{{"canceled wait", true, 2 * time.Second, true, false, false}},
		},
		{
			name:  "fts search",
			slots: db.FTSSearchSlots,
			acquire: func(d *Searcher, ctx context.Context) (func(), error) {
				return d.AcquireFTSLane(ctx)
			},
			lane:  func(d *Searcher) *db.ReaderLane { return &d.FTSSearches },
			cases: []waitCase{{"admitted wait", false, 2 * time.Second, false, false, false}},
		},
	}
	for _, lane := range lanes {
		for _, tc := range lane.cases {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				d := testDB(t)
				var output bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&output)
				defer log.SetOutput(previous)
				var diag db.WalDiagnostics
				synctest.Test(t, func(t *testing.T) {
					var releases []func()
					for range lane.slots {
						release, err := lane.acquire(d, t.Context())
						require.NoError(t, err)
						releases = append(releases, release)
					}
					defer func() {
						for _, release := range releases {
							release()
						}
					}()
					ctx := t.Context()
					if lane.name != "bulk read" {
						ctx = WithContentScanBudget(ctx)
					}
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					done := make(chan error, 1)
					go func() {
						release, err := lane.acquire(d, ctx)
						if release != nil {
							release()
						}
						done <- err
					}()
					synctest.Wait()
					time.Sleep(tc.wait)
					if tc.crossTick {
						d.WalMaintenanceTick(t.Context(), &diag)
						stats := lane.stats(&diag)
						assert.Zero(t, stats.WaitCount)
						assert.Zero(t, stats.WaitDuration)
						assert.NotContains(t, output.String(), lane.name+" slots")
						output.Reset()
					}
					if tc.cancel {
						cancel()
						require.ErrorIs(t, <-done, context.Canceled)
					} else {
						releases[0]()
						releases = releases[1:]
						require.NoError(t, <-done)
					}
					if lane.name != "bulk read" {
						assert.Equal(t, tc.wait, ContentScanWait(ctx))
					}
					activeLane := lane.lane(d)
					activeLane.WaitMu.Lock()
					waitCount, waitDuration := activeLane.WaitCount, activeLane.WaitDuration
					activeLane.WaitMu.Unlock()
					if lane.name != "fts search" {
						assert.EqualValues(t, 1, waitCount)
					}
					if tc.checkDuration {
						assert.Equal(t, tc.wait, waitDuration)
					}
				})
				d.WalMaintenanceTick(t.Context(), &diag)
				slotDescription := fmt.Sprintf("one of %d %s slots", lane.slots, lane.name)
				if tc.wantLog {
					assert.Contains(t, output.String(), "sqlite reader pool: 1 requests waited")
					assert.Contains(t, output.String(), slotDescription)
					if tc.checkDuration {
						assert.Contains(t, output.String(), tc.wait.Round(time.Millisecond).String())
					}
				} else if lane.name != "fts search" {
					assert.NotContains(t, output.String(), slotDescription)
				}
				if lane.name == "bulk read" {
					output.Reset()
					d.WalMaintenanceTick(t.Context(), &diag)
					assert.NotContains(t, output.String(), slotDescription)
				}
			})
		}
	}
}
