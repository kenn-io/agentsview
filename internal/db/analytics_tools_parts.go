package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"

	"go.kenn.io/agentsview/internal/kept"
)

// Increment when the stored ToolAnalyticsRow shape or meaning changes.
const toolsPartsVersion = 3

var (
	toolsPartsReadObserver             func([]string)
	toolsPartsAfterSessionsObserver    func()
	toolsPartsBeforeValidationObserver func()
)

func (db *DB) toolsFromParts(ctx context.Context, identity string, f AnalyticsFilter) (ToolsAnalyticsResponse, bool, error) {
	// These tokens cover session selection and Tools inputs during the fill.
	readTokens := func() ([3]string, error) {
		var tokens [3]string
		err := db.getReader().QueryRowContext(ctx, `SELECT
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
	// A saved part holds all of a session's rows, so one slot serves every
	// window: sessions come from the window-free filter, and the window only
	// picks which sessions to fill and which rows to return.
	free := f.WithoutWindow()
	sessions, err := db.toolSessions(ctx, free, true)
	if err != nil {
		return ToolsAnalyticsResponse{}, false, err
	}
	windowSessions, err := db.toolSessions(ctx, f, false)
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
		fingerprints, err := db.stampToolsSessions(ctx, dirty)
		if err != nil {
			return ToolsAnalyticsResponse{}, false, err
		}
		if len(fingerprints) != len(dirty) {
			return ToolsAnalyticsResponse{}, false, nil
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
	key, err := json.Marshal(free, json.Deterministic(true))
	if err != nil {
		return ToolsAnalyticsResponse{}, true, err
	}
	slot := "tools-parts|" + TrendsTimezoneKey(f) + "|" + string(key)
	version := fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, CurrentQualitySignalVersion)
	parts := kept.LoadParts[[]ToolAnalyticsRow](&db.trendsDisk, slot, version)
	changed := kept.StaleParts(parts, versions)
	ids := make([]string, 0, len(changed))
	dropped := false
	for id := range changed {
		if _, saved := parts[id]; saved {
			dropped = true
		}
		delete(parts, id)
		if _, ok := windowSessions[id]; ok {
			if _, ok := versions[id]; ok {
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	filled := make([]kept.Part[[]ToolAnalyticsRow], 0, len(ids))
	if len(ids) > 0 {
		if toolsPartsReadObserver != nil {
			toolsPartsReadObserver(ids)
		}
		// Rows keep every date: the window picks rows only when the response is built.
		rows, err := db.toolRowsFor(ctx, free, sessions, ids)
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
		for _, id := range ids {
			filled = append(filled, parts[id])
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
	if len(filled) > 0 || dropped {
		for i := range filled {
			rows := slices.Clone(filled[i].Value)
			for j := range rows {
				rows[j].Project = ""
				rows[j].Ordinal = nil
			}
			filled[i].Value = rows
		}
		kept.UpdateParts(&db.trendsDisk, slot, version, versions, filled, func(rows []ToolAnalyticsRow) int64 {
			var size int64
			for _, row := range rows {
				size += int64(256 + len(row.SessionID) + len(row.Agent) + len(row.ToolName) + len(row.Category) + len(row.Date))
			}
			return size
		})
	}
	ids = ids[:0]
	for id := range windowSessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var rows []ToolAnalyticsRow
	for _, id := range ids {
		for _, row := range parts[id].Value {
			if InDateRange(row.Date, f.From, f.To) {
				rows = append(rows, row)
			}
		}
	}
	return BuildToolsAnalytics(rows), true, nil
}

// stampToolsSessions assigns a fresh token only to selected dirty sessions.
func (db *DB) stampToolsSessions(ctx context.Context, ids []string) (map[string]string, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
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
