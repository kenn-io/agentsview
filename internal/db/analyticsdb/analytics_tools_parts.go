package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// Increment when the stored ToolAnalyticsRow shape or meaning changes.
const toolsPartsVersion = 3

var (
	toolsPartsReadObserver             func([]string)
	toolsPartsAfterSessionsObserver    func()
	toolsPartsBeforeValidationObserver func()
)

func (store *Analytics) toolsFromParts(ctx context.Context, identity string, f db.AnalyticsFilter) (ToolsAnalyticsResponse, bool, error) {
	// These tokens cover session selection and Tools inputs during the fill.
	readTokens := func() ([3]string, error) {
		var tokens [3]string
		err := store.Reader().QueryRowContext(ctx, `SELECT
 COALESCE((SELECT value FROM archive_metadata WHERE key='dashboard_common'), ''),
 COALESCE((SELECT value FROM archive_metadata WHERE key='dashboard_tools'), ''),
 COALESCE((SELECT value FROM archive_metadata WHERE key='dashboard_scope'), '')`).Scan(&tokens[0], &tokens[1], &tokens[2])
		return tokens, err
	}
	before, err := readTokens()
	if err != nil {
		return ToolsAnalyticsResponse{}, false, err
	}
	if before[0] == "" || before[1] == "" || before[2] == "" {
		return ToolsAnalyticsResponse{}, false, nil
	}
	sessions, err := store.toolSessions(ctx, f, true)
	if err != nil {
		return ToolsAnalyticsResponse{}, false, err
	}
	if toolsPartsAfterSessionsObserver != nil {
		toolsPartsAfterSessionsObserver()
	}
	var dirty []string
	for id, session := range sessions {
		if session.toolsGeneration == nil {
			dirty = append(dirty, id)
		}
	}
	if len(dirty) > 0 {
		fingerprints, err := store.stampToolsSessions(ctx, dirty)
		if err != nil {
			return ToolsAnalyticsResponse{}, false, err
		}
		for _, id := range dirty {
			session := sessions[id]
			session.fingerprint = fingerprints[id]
			sessions[id] = session
		}
	}
	versions := make(map[string]string, len(sessions))
	for id, session := range sessions {
		versions[id] = session.fingerprint
	}
	key, err := json.Marshal(f, json.Deterministic(true))
	if err != nil {
		return ToolsAnalyticsResponse{}, true, err
	}
	slot := "tools-parts|" + TrendsTimezoneKey(f) + "|" + string(key)
	version := fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, db.CurrentQualitySignalVersion)
	parts := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version)
	changed := kept.StaleParts(parts, versions)
	ids := make([]string, 0, len(changed))
	for id := range changed {
		delete(parts, id)
		if _, ok := versions[id]; ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		if toolsPartsReadObserver != nil {
			toolsPartsReadObserver(ids)
		}
		rows, err := store.toolRowsFor(ctx, f, sessions, ids)
		if err != nil {
			return ToolsAnalyticsResponse{}, true, err
		}
		for _, id := range ids {
			parts[id] = kept.Part[[]ToolAnalyticsRow]{ID: id, Fingerprint: versions[id]}
		}
		for _, row := range rows {
			part := parts[row.SessionID]
			part.Value = append(part.Value, row)
			parts[row.SessionID] = part
		}
	}
	if toolsPartsBeforeValidationObserver != nil {
		toolsPartsBeforeValidationObserver()
	}
	latest, err := readTokens()
	if err != nil {
		return ToolsAnalyticsResponse{}, false, err
	}
	if before != latest {
		return ToolsAnalyticsResponse{}, false, nil
	}
	if len(changed) > 0 {
		saved := make([]kept.Part[[]ToolAnalyticsRow], 0, len(parts))
		for _, part := range parts {
			for i := range part.Value {
				part.Value[i].Project = ""
				part.Value[i].Ordinal = nil
			}
			saved = append(saved, part)
		}
		kept.SaveParts(&store.TrendsDisk, slot, version, saved, func(rows []ToolAnalyticsRow) int64 {
			var size int64
			for _, row := range rows {
				size += int64(256 + len(row.SessionID) + len(row.Agent) + len(row.ToolName) + len(row.Category) + len(row.Date))
			}
			return size
		})
	}
	ids = ids[:0]
	for id := range versions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var rows []ToolAnalyticsRow
	for _, id := range ids {
		rows = append(rows, parts[id].Value...)
	}
	return BuildToolsAnalytics(rows), true, nil
}

// stampToolsSessions assigns a fresh token only to selected dirty sessions.
func (store *Analytics) stampToolsSessions(ctx context.Context, ids []string) (map[string]string, error) {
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
	rows, err := tx.QueryContext(ctx, `SELECT id, `+toolsSessionFingerprintSQL+` FROM sessions WHERE id IN (SELECT value FROM json_each(?)) AND tools_generation IS NOT NULL`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	fingerprints := make(map[string]string, len(ids))
	for rows.Next() {
		var id, fingerprint string
		if err := rows.Scan(&id, &fingerprint); err != nil {
			return nil, err
		}
		fingerprints[id] = fingerprint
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
	return fingerprints, nil
}
