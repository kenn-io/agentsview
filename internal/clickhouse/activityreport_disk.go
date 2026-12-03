package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/url"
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
	s.serveMaintenancePending.Store(true)
	s.bgMu.Unlock()
}

// serveMaintenancePending reports whether deferred ClickHouse schema
// maintenance queued at startup is still pending or running.
func (s *Store) serveMaintenancePendingState() bool {
	return s.serveMaintenancePending.Load()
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
	if maintFn == nil {
		maintFn = RunServeMaintenanceOn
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
			if err := maintFn(bgCtx, s.conn, base); err != nil && bgCtx.Err() == nil {
				if !IsPermissionError(err) {
					log.Printf("clickhouse serve: background schema maintenance failed: %v", err)
				}
			}
			s.serveMaintenancePending.Store(false)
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

// waitBackground blocks until the background startup goroutine completes.
func (s *Store) waitBackground() {
	s.bgWG.Wait()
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
