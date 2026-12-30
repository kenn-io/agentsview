package usagedb

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/kept"
)

func newDailyUsageMemo() kept.Memo[DailyUsageResult] {
	return kept.Memo[DailyUsageResult]{Size: DailyUsageResult.Bytes}
}

// dailyUsageVersion reads the archive change tokens from one SQLite snapshot
// after the generation that pricing changes and reopens advance.
func (store *Usage) dailyUsageVersion(ctx context.Context) string {
	generation := store.CacheGeneration.Load()
	var id, usage, project string
	var cursor int64
	err := store.Reader().QueryRowContext(ctx, `SELECT
		COALESCE((SELECT value FROM archive_metadata WHERE key = ?), ''),
		COALESCE((SELECT value FROM archive_metadata WHERE key = ?), '0'),
		COALESCE((SELECT value FROM archive_metadata WHERE key = ?), '0'),
		COALESCE((SELECT MAX(id) FROM cursor_usage_events), 0)`,
		db.ArchiveMetadataDatabaseIDKey, db.ArchiveMetadataUsageChangeRevisionKey,
		projectdb.ArchiveMetadataProjectIdentityRevisionKey,
	).Scan(&id, &usage, &project, &cursor)
	if err != nil || strings.TrimSpace(id) == "" || cursor < 0 {
		return ""
	}
	for _, raw := range []string{usage, project} {
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || n < 0 {
			return ""
		}
	}
	return fmt.Sprintf("%q:%s:%s:%d:%d", id, usage, project, cursor, generation)
}

func (store *Usage) keptDailyUsage(ctx context.Context, filter UsageFilter) (DailyUsageResult, error) {
	slot := UsageSlot(filter, true)
	version := ""
	if slot != "" {
		version = store.dailyUsageVersion(ctx)
	}
	if err := ctx.Err(); err != nil {
		return DailyUsageResult{}, err
	}
	if version == "" {
		return store.GetDailyUsageUncached(ctx, filter)
	}
	// Reads.Do cannot guard the put by version, carry the request's window
	// memo into a flight, or bypass flights for progress streams.
	rows, ok := store.usageKept.Get(slot, version)
	if !ok {
		full := filter
		full.SkipSessionCounts = false
		full.PairwiseSides = filter.PairwiseSides || filter.Breakdowns
		build := func(ctx context.Context) (DailyUsageResult, error) {
			ctx = context.WithValue(ctx, usageWindowVersionKey{}, version)
			result, err := store.GetDailyUsageUncached(ctx, full)
			if err != nil {
				return DailyUsageResult{}, err
			}
			if !result.CatchingUp && store.dailyUsageVersion(ctx) == version {
				store.usageKept.Put(slot, version, []DailyUsageResult{result})
			}
			return result, nil
		}
		var result DailyUsageResult
		var err error
		if filter.Progress != nil || filter.Partial {
			// Progress and provisional reads must not share an exact caller's flight.
			result, err = build(ctx)
		} else {
			// The flight carries the starting request's memo, so concurrent
			// reads of one request still prepare each window once.
			memo, _ := ctx.Value(usageWindowMemoKey{}).(*usageWindowMemo)
			share := func() (DailyUsageResult, error) {
				return store.usageFlights.Do(ctx, version+"|"+slot, func(flightCtx context.Context) (DailyUsageResult, error) {
					if rows, ok := store.usageKept.Get(slot, version); ok {
						return rows[0], nil
					}
					if memo != nil {
						flightCtx = context.WithValue(flightCtx, usageWindowMemoKey{}, memo)
					}
					return build(flightCtx)
				})
			}
			// Another request's flight can cancel a memo entry this flight
			// waited on; retry until the caller leaves or a build succeeds.
			for {
				result, err = share()
				if !errors.Is(err, context.Canceled) || ctx.Err() != nil {
					break
				}
			}
		}
		if err != nil {
			return DailyUsageResult{}, err
		}
		rows = []DailyUsageResult{result}
	}
	result := rows[0].Clone()
	if filter.SkipSessionCounts {
		result.SessionCounts = UsageSessionCounts{}
	}
	return result, nil
}

// DailyUsage keeps full counts and returns an independent result for each caller.
func DailyUsage(ctx context.Context, reads *kept.Reads[DailyUsageResult], slot, version string, f UsageFilter, load func(context.Context, UsageFilter) (DailyUsageResult, error)) (DailyUsageResult, error) {
	result, err := reads.Do(ctx, slot, version, func(ctx context.Context) (DailyUsageResult, error) {
		full := f
		full.SkipSessionCounts = false
		return load(ctx, full)
	})
	result = result.Clone()
	if f.SkipSessionCounts {
		result.SessionCounts = UsageSessionCounts{}
	}
	return result, err
}

// PlanUsageCounts applies each caller's aliases to a shared raw summary.
func PlanUsageCounts(ctx context.Context, reads *kept.Reads[*PlanUsageCountSummary], slot, version string, f UsageFilter, load func(context.Context, UsageFilter) (*PlanUsageCountSummary, error)) (PlanUsageSessionCounts, error) {
	tally, err := reads.Do(ctx, slot, version, func(ctx context.Context) (*PlanUsageCountSummary, error) {
		raw := f
		raw.ModelAliases = nil
		return load(ctx, raw)
	})
	if err != nil {
		return PlanUsageSessionCounts{}, err
	}
	return tally.CountsFor(f.ModelAliases), nil
}

// TopSessionsBytes sizes a finished list for the kept read's memory bound.
func TopSessionsBytes(entries []TopSessionEntry) int64 {
	var size int64
	for _, entry := range entries {
		size += TopSessionBytes(entry)
	}
	return size
}
