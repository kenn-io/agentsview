package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
)

type activityKept struct {
	usage        *activityKeptUsage
	report       kept.Report
	size         int64
	revision     int64
	read, labels []string
}

type activityKeptUsage struct {
	rows       []activity.UsageRow
	pricing    *export.PricingBlock
	from, next time.Time
}

func activityUsageSelection(f db.AnalyticsFilter, q activity.Query) string {
	q.EffectiveEnd = q.RangeEnd
	return "usage|" + kept.Selection(f, q)
}

func newActivityKeptMemo() kept.Memo[activityKept] {
	return kept.Memo[activityKept]{
		Size:     func(e activityKept) int64 { return e.size },
		MaxBytes: 128 << 20,
	}
}

func activityKeptSize(e activityKept) int64 {
	size := int64(cap(e.read)) * 16
	if e.usage == nil {
		size += activity.EstimatedArtifactBytes(e.report.Artifacts)
	} else {
		size += int64(unsafe.Sizeof(activityKeptUsage{})) + int64(cap(e.usage.rows))*int64(unsafe.Sizeof(activity.UsageRow{}))
		for _, row := range e.usage.rows {
			size += int64(len(row.SessionID) + len(row.SourceSessionID) + len(row.Model) + len(row.ProviderID) + len(row.Timestamp) + len(row.Project) + len(row.Machine) + len(row.UsageSource) + len(row.Agent) + len(row.ClaudeMessageID) + len(row.ClaudeRequestID) + len(row.SourceUUID) + len(row.UsageDedupKey) + len(row.CostSource))
			if row.SessionCost != nil {
				size += int64(unsafe.Sizeof(*row.SessionCost))
			}
		}
		size += kept.JSONBytes(e.usage.pricing)
	}
	for _, id := range e.read {
		size += int64(len(id))
	}
	for _, label := range e.labels {
		size += int64(len(label))
	}
	return size
}

func (store *Analytics) activityKeptVersion(ctx context.Context) (string, int64, error) {
	// In-memory pricing setters run before writable reports are kept or on
	// read-only handles, which skip this cache.
	databaseID, pricingRevision, err := store.DatabaseIDAndUsagePricingRevision(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("reading kept activity version: %w", err)
	}
	revision, err := store.UsageChangeRevision(ctx)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%s|%d", databaseID, pricingRevision), revision, nil
}

func (store *Analytics) keptActivityReport(
	ctx context.Context,
	selection, version string,
	revision int64,
	filter db.AnalyticsFilter,
	q activity.Query,
) (kept.Report, bool, error) {
	entries, ok := store.activityKept.Get(selection, version)
	if !ok {
		return kept.Report{}, false, nil
	}
	entry := entries[0]
	candidateIDs := make([]string, len(entry.report.Artifacts.Sessions))
	for i, session := range entry.report.Artifacts.Sessions {
		candidateIDs[i] = session.SessionID
	}
	valid, err := store.keptActivityChangesValid(ctx, entry.revision, entry.read, candidateIDs, filter, q)
	if err != nil {
		return kept.Report{}, false, err
	}
	if !valid {
		return kept.Report{}, false, nil
	}
	projects, err := store.BuildProjectIdentityMap(ctx, entry.labels)
	if err != nil {
		return kept.Report{}, false, err
	}
	if !reflect.DeepEqual(export.ProjectMapForWire(projects), entry.report.Artifacts.Report.Projects) {
		return kept.Report{}, false, nil
	}
	if revision > entry.revision {
		entry.revision = revision
		store.activityKept.Put(selection, version, []activityKept{entry})
	}
	return entry.report, true, nil
}

// keptActivityChangesValid checks the usage journal and snapshot peers read by a kept result.
func (store *Analytics) keptActivityChangesValid(ctx context.Context, oldRevision int64, read, candidateIDs []string, filter db.AnalyticsFilter, q activity.Query) (bool, error) {
	changed, err := store.LoadUsageChanges(ctx, oldRevision, math.MaxInt64)
	if err != nil {
		return false, err
	}
	for _, id := range changed {
		if _, found := slices.BinarySearch(read, id); found {
			return false, nil
		}
	}
	if len(changed) > 0 {
		changedJSON, err := json.Marshal(changed)
		if err != nil {
			return false, err
		}
		rangeStartUTC, rangeEndUTC := ActivityReportRangeBoundsUTC(q)
		usageLowerBound := usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14)
		usageUpperBound := usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14)
		where, args := activityReportSessionSelectionWhere(
			filter, rangeStartUTC, rangeEndUTC,
		)
		if !q.Partial {
			evidenceWhere, evidenceArgs := activityReportSessionSelectionWhere(db.AnalyticsFilter{Timezone: filter.Timezone, IncludeSubagents: true, IncludeForks: true}, rangeStartUTC, rangeEndUTC)
			where = "(" + where + ") OR ((" + evidenceWhere + ") AND " + db.ActivityLaunchedSQL() + ")"
			args = append(args, evidenceArgs...)
		}
		args = append(args, string(changedJSON))
		var eligible bool
		err = store.Reader().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM sessions s
			WHERE (`+where+`)
				AND s.id IN (SELECT value FROM json_each(?)))`, args...).Scan(&eligible)
		if err != nil {
			return false, fmt.Errorf("checking kept activity session changes: %w", err)
		}
		if eligible {
			return false, nil
		}

		candidateIDsJSON, err := json.Marshal(candidateIDs)
		if err != nil {
			return false, err
		}
		var peerMatches bool
		err = store.Reader().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1
			FROM json_each(?) changed
			JOIN messages m ON m.session_id = changed.value
			JOIN sessions s ON s.id = m.session_id
			WHERE `+usagedb.UsageMessageEligibility+`
				AND COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') >= ?
				AND COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') <= ?
				AND `+activityReportClaudePeerPredicate("(SELECT value FROM json_each(?))")+`)`,
			string(changedJSON), usageLowerBound,
			usageUpperBound, string(candidateIDsJSON), usageLowerBound,
			usageUpperBound).Scan(&peerMatches)
		if err != nil {
			return false, fmt.Errorf("checking kept activity Claude peers: %w", err)
		}
		if peerMatches {
			return false, nil
		}
	}
	return true, nil
}
