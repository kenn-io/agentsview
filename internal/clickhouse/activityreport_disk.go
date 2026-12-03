package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/url"
	"os"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

func (s *Store) openActivityReportDisk(t Target) error {
	mirror, err := url.Parse(t.URL)
	if err != nil {
		return fmt.Errorf("parsing the clickhouse URL for the activity report cache: %w", err)
	}
	database, err := t.DatabaseName()
	if err != nil {
		return err
	}
	// The mirror is named by its host and database only; the URL's
	// credentials stay out of the path.
	mirrorID := sha256.Sum256([]byte(mirror.Host + "/" + database))
	id := hex.EncodeToString(mirrorID[:8])
	if err := s.reports.OpenDisk("clickhouse-activity-reports", id); err != nil {
		return err
	}
	return s.usageDisk.Open("clickhouse-usage", id, 128<<20, 256<<20)
}

func (s *Store) scheduleServeMaintenance(base serveBaseResult) {
	s.bgMu.Lock()
	s.serveMaintenanceNeeded = true
	s.serveMaintenanceBase = base
	s.usageBackfillPending.Store(base.usageBackfillPending)
	s.terminalBackfillPending.Store(base.terminalBackfillPending)
	s.bgMu.Unlock()
}

func (s *Store) checkUsageBackfillReady() error {
	if s.usageBackfillPending.Load() {
		return fmt.Errorf("%w: ClickHouse usage data is still being prepared; retry shortly", db.ErrDataPreparing)
	}
	return nil
}

func (s *Store) checkActivityBackfillsReady() error {
	if s.usageBackfillPending.Load() || s.terminalBackfillPending.Load() {
		return fmt.Errorf("%w: ClickHouse Activity data is still being prepared; retry shortly", db.ErrDataPreparing)
	}
	return nil
}

// StartBackground runs deferred ClickHouse schema maintenance, usage state
// warm-up, and report cleanup asynchronously so HTTP bind and readiness never
// block on ClickHouse table scans or mutations.
func (s *Store) StartBackground(ctx context.Context) {
	s.bgMu.Lock()
	if s.bgClosed || s.bgStarted {
		s.bgMu.Unlock()
		return
	}
	s.bgStarted = true
	runMaintenance := s.serveMaintenanceNeeded
	base := s.serveMaintenanceBase
	maintFn := s.backgroundMaintenanceFn
	retryBase := s.backgroundMaintenanceRetryBase
	if retryBase <= 0 {
		retryBase = 5 * time.Second
	}
	warmFn := s.backgroundWarmFn
	if warmFn == nil {
		warmFn = func(ctx context.Context) error {
			_, err := s.preparedUsageState(ctx)
			return err
		}
	}
	bgCtx, cancel := context.WithCancel(ctx)
	s.bgCancel = cancel
	s.bgWG.Add(1)
	s.bgMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		defer cancel()
		if runMaintenance {
			noticed := false
			if base.usageBackfillPending || base.terminalBackfillPending {
				noticed = true
				fmt.Fprintln(os.Stderr, "ClickHouse background maintenance started; usage and Activity views will unlock once derived tables finish preparing.")
			}
			warned := false
			backoff := retryBase
			const maxBackoff = 5 * time.Minute
			for {
				var err error
				if maintFn != nil {
					err = maintFn(bgCtx, s.conn, base)
					if err == nil {
						s.usageBackfillPending.Store(false)
						s.terminalBackfillPending.Store(false)
					}
				} else {
					err = runServeMaintenanceOnWithHooks(
						bgCtx, s.conn, base,
						func() { s.usageBackfillPending.Store(false) },
						func() { s.terminalBackfillPending.Store(false) },
					)
				}
				if err == nil {
					if noticed || warned {
						fmt.Fprintln(os.Stderr, "ClickHouse background maintenance completed.")
					}
					break
				}
				if bgCtx.Err() != nil {
					return
				}
				if IsPermissionError(err) {
					fmt.Fprintf(os.Stderr, "warning: ClickHouse background maintenance stopped (%v); run `agentsview replica clickhouse push` with a writable role, then restart agentsview to finish schema maintenance\n", err)
					break
				}
				log.Printf("clickhouse serve: background schema maintenance failed (retrying in %s): %v", backoff, err)
				if !warned {
					warned = true
					fmt.Fprintf(os.Stderr, "warning: ClickHouse background maintenance failed (%v); retrying in background\n", err)
				}
				timer := time.NewTimer(backoff)
				select {
				case <-bgCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				backoff = min(backoff*2, maxBackoff)
			}
		}
		if bgCtx.Err() != nil {
			return
		}
		if err := warmFn(bgCtx); err != nil && bgCtx.Err() == nil {
			log.Printf("clickhouse: preparing usage state in background: %v", err)
		}
	}()
	s.reports.StartSweep(ctx, s.usageDisk.Sweep)
}

func (s *Store) stopBackground() {
	s.bgMu.Lock()
	s.bgClosed = true
	cancel := s.bgCancel
	s.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.bgWG.Wait()
	s.reports.Close()
}
