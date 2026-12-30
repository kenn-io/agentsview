package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

type analyticsReport interface {
	ToolsAnalyticsResponse | VelocityResponse | SignalsAnalyticsResponse | TrendsTermsResponse
}

// SavedPanel identifies the Dashboard reports retained across restarts.
func SavedPanel(panel string) bool {
	return panel == "tools" || panel == "velocity" || panel == "signals"
}

// SavedPanelVersion invalidates disk results when the velocity definition changes.
func SavedPanelVersion(version, panel string, f db.AnalyticsFilter) string {
	version += "|" + TrendsTimezoneKey(f)
	if panel == "velocity" {
		version += fmt.Sprintf("|%d", dashboardPartsVersion)
	}
	return version
}

func keptAnalytics[T analyticsReport](ctx context.Context, store *Analytics, panel string, f db.AnalyticsFilter, load func(context.Context, db.AnalyticsFilter) (T, error)) (T, error) {
	return keptAnalyticsWithIdentity(ctx, store, panel, f, func(ctx context.Context, f db.AnalyticsFilter, _ string) (T, error) {
		return load(ctx, f)
	})
}

func keptAnalyticsWithIdentity[T analyticsReport](ctx context.Context, store *Analytics, panel string, f db.AnalyticsFilter, load func(context.Context, db.AnalyticsFilter, string) (T, error)) (T, error) {
	if store.ReadOnly() || db.TerminationUsesTime(f.Termination) {
		return load(ctx, f, "")
	}
	key, err := json.Marshal(f, json.Deterministic(true))
	if err != nil {
		return load(ctx, f, "")
	}
	id, err := store.GetDatabaseID(ctx)
	if err != nil {
		return load(ctx, f, "")
	}
	slot := panel + "|" + string(key)
	var version, savedVersion string
	if SavedPanel(panel) {
		var common, panelToken, scope string
		err := store.Reader().QueryRowContext(ctx, `SELECT
 COALESCE((SELECT value FROM archive_metadata WHERE key='dashboard_common'), ''),
 COALESCE((SELECT value FROM archive_metadata WHERE key=?), ''),
 COALESCE((SELECT value FROM archive_metadata WHERE key='dashboard_scope'), '')`, "dashboard_"+panel).Scan(&common, &panelToken, &scope)
		if err != nil || common == "" || panelToken == "" || (DashboardUsesMessageScope(f) && scope == "") {
			return load(ctx, f, id)
		}
		version = id + "|" + common + "|" + panelToken
		if DashboardUsesMessageScope(f) {
			version += "|" + scope
		}
		if f.ActiveSince == "" {
			store.TrendsPartsDisk()
			savedVersion = SavedPanelVersion(version, panel, f)
		}
	} else {
		revision, err := store.UsageChangeRevision(ctx)
		if err != nil {
			return load(ctx, f, id)
		}
		analyticsRevision, err := store.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics change")
		if err != nil {
			return load(ctx, f, id)
		}
		version = fmt.Sprintf("%s|%d|%d", id, revision, analyticsRevision)
	}
	// "Recently active" sends a new time on every load, so no reload can
	// match a fill held for it.
	if f.ActiveSince != "" {
		ctx = kept.NoHold(ctx)
	}
	result, err := store.analyticsKept.DoSaved(ctx, &store.TrendsDisk, slot, version, savedVersion, func(value any) ([]byte, error) {
		return json.Marshal(value, json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true))
	}, func(data []byte) (any, error) {
		var value T
		err := json.Unmarshal(data, &value)
		return value, err
	}, func(ctx context.Context) (any, error) {
		return load(ctx, f, id)
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return result.(T), nil
}
