package analyticsdb

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// Increment when the stored ToolAnalyticsRow shape or meaning changes.
const toolsPartsVersion = 4

var (
	toolsPartsReadObserver          func([]string)
	toolsPartsAfterSessionsObserver func()
)

func toolsFingerprint(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return string(sum[:])
}

func toolsPartsSlot(f db.AnalyticsFilter) (string, error) {
	key, err := json.Marshal(db.AnalyticsFilter{
		Model: f.Model, ToolCategory: f.ToolCategory, ToolMetric: f.ToolMetric,
		DayOfWeek: f.DayOfWeek, Hour: f.Hour, WeekHours: f.WeekHours,
	}, json.Deterministic(true))
	return "tools-parts|" + TrendsTimezoneKey(f) + "|" + string(key), err
}

type toolsPart = kept.Part[[]ToolAnalyticsRow]

func (store *Analytics) toolsFromParts(ctx context.Context, identity string, f db.AnalyticsFilter) (ToolsAnalyticsResponse, bool, error) {
	var available bool
	err := store.Reader().QueryRowContext(ctx, `SELECT count(*) = 3 FROM archive_metadata WHERE key IN ('dashboard_common','dashboard_tools','dashboard_scope') AND value != ''`).Scan(&available)
	if err != nil || !available {
		return ToolsAnalyticsResponse{}, false, err
	}
	slot, err := toolsPartsSlot(f)
	if err != nil {
		return ToolsAnalyticsResponse{}, true, err
	}
	version := fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, db.CurrentQualitySignalVersion)
	parts := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version, kept.AcrossBuilds)
	// An empty file needs the date check for every session. Do it in the first scan.
	cold := len(parts) == 0
	sessions, err := store.toolSessions(ctx, f, nil, cold, true)
	if err != nil {
		return ToolsAnalyticsResponse{}, false, err
	}
	var missing []string
	for id, info := range sessions {
		part := parts[id]
		if info.fingerprint == "" || info.fingerprint != part.Fingerprint || part.Group > f.From {
			missing = append(missing, id)
			delete(parts, id)
		}
	}
	if !cold && len(missing) > 0 && (f.From != "" || f.To != "") {
		selected, err := store.toolSessions(ctx, f, missing, true, true)
		if err != nil {
			return ToolsAnalyticsResponse{}, true, err
		}
		maps.Copy(sessions, selected)
		missing = slices.AppendSeq(missing[:0], maps.Keys(selected))
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		if toolsPartsAfterSessionsObserver != nil {
			toolsPartsAfterSessionsObserver()
		}
		var dirty []string
		for _, id := range missing {
			if sessions[id].fingerprint == "" {
				dirty = append(dirty, id)
			}
		}
		if len(dirty) > 0 {
			stamped, err := store.stampToolsSessions(ctx, dirty)
			if err != nil {
				return ToolsAnalyticsResponse{}, false, err
			}
			maps.Copy(sessions, stamped)
		}
		if toolsPartsReadObserver != nil {
			toolsPartsReadObserver(missing)
		}
		// Read the version before the calls. A concurrent edit invalidates just
		// that session on the next load, even if this count finishes later.
		count := f
		count.To = ""
		rows, err := store.toolRowsFor(ctx, count, sessions, missing)
		if err != nil {
			return ToolsAnalyticsResponse{}, true, err
		}
		for _, id := range missing {
			parts[id] = toolsPart{ID: id, Fingerprint: sessions[id].fingerprint, Group: f.From}
		}
		for _, row := range rows {
			id := row.SessionID
			row.SessionID, row.Agent, row.Project, row.Ordinal = "", "", "", nil
			part := parts[id]
			part.Value = append(part.Value, row)
			parts[id] = part
		}
		store.saveToolsParts(slot, version, missing, parts)
	}
	var rows []ToolAnalyticsRow
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		for _, row := range parts[id].Value {
			if db.InDateRange(row.Date, f.From, f.To) {
				row.SessionID, row.Agent = id, sessions[id].agent
				rows = append(rows, row)
			}
		}
	}
	return BuildToolsAnalytics(rows), true, nil
}

func (store *Analytics) saveToolsParts(slot, version string, ids []string, parts map[string]toolsPart) {
	store.toolsSaveMu.Lock()
	defer store.toolsSaveMu.Unlock()
	latest := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version, kept.AcrossBuilds)
	changed := false
	for _, id := range ids {
		part, old := parts[id], latest[id]
		if part.Fingerprint == "" || (old.Fingerprint == part.Fingerprint && old.Group <= part.Group) {
			continue
		}
		latest[id] = part
		changed = true
	}
	if !changed {
		return
	}
	kept.SaveParts(&store.TrendsDisk, slot, version, slices.Collect(maps.Values(latest)), func(rows []ToolAnalyticsRow) int64 {
		var size int64
		for _, row := range rows {
			size += int64(32 + len(row.ToolName) + len(row.Category) + len(row.Date))
		}
		return size
	}, kept.AcrossBuilds)
}

// stampToolsSessions assigns a fresh token only to selected dirty sessions.
func (store *Analytics) stampToolsSessions(ctx context.Context, ids []string) (map[string]toolSessionInfo, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	tx, release, err := store.BeginCacheWrite(ctx)
	if errors.Is(err, db.ErrCacheWriteBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer release()
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET tools_generation=lower(hex(randomblob(16))) WHERE id IN (SELECT value FROM json_each(?)) AND tools_generation IS NULL`, string(encoded)); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(NULLIF(started_at, ''), created_at), agent, `+toolsSessionFingerprintSQL+` FROM sessions WHERE id IN (SELECT value FROM json_each(?)) AND tools_generation IS NOT NULL`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	stamped := make(map[string]toolSessionInfo, len(ids))
	for rows.Next() {
		var id, fingerprint string
		var info toolSessionInfo
		if err := rows.Scan(&id, &info.ts, &info.agent, &fingerprint); err != nil {
			return nil, err
		}
		info.fingerprint = toolsFingerprint(fingerprint)
		stamped[id] = info
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return stamped, nil
}
