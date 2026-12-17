package t3code

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// SessionAttachmentIDs returns attachment IDs belonging to threads for sessionID.
func SessionAttachmentIDs(ctx context.Context, statePath, sessionID string, agent parser.AgentType) (map[string]bool, error) {
	ids := make(map[string]bool)
	if statePath == "" {
		return ids, nil
	}
	if _, err := os.Stat(statePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ids, nil
		}
		return nil, err
	}
	def, ok := parser.AgentByType(agent)
	if !ok {
		return ids, nil
	}
	raw := parser.ProviderRawSessionIDFromFull(def, sessionID)
	if raw == "" {
		return ids, nil
	}
	db, err := parser.OpenSQLiteReadOnly(statePath, busyTimeoutMS)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var count int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('orchestration_v2_projection_provider_threads','orchestration_v2_projection_messages')`).Scan(&count)
	if err != nil || count != 2 {
		return ids, err
	}
	rows, err := db.QueryContext(ctx, `SELECT pt.payload_json, m.payload_json FROM orchestration_v2_projection_provider_threads pt JOIN orchestration_v2_projection_messages m ON m.thread_id = pt.thread_id WHERE json_valid(pt.payload_json) AND (lower(json_extract(pt.payload_json, '$.nativeThreadRef.nativeId')) = lower(?) OR instr(lower(?), lower(json_extract(pt.payload_json, '$.nativeThreadRef.nativeId')) || '-') = 1)`, raw, raw)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var thread, message string
		if err := rows.Scan(&thread, &message); err != nil {
			return nil, err
		}
		native := gjson.Get(thread, "nativeThreadRef.nativeId").String()
		driver := gjson.Get(thread, "nativeThreadRef.driver").String()
		mapped, ok := parser.T3SessionID(ctx, driver, native)
		if !ok || !(strings.EqualFold(mapped, sessionID) || strings.HasPrefix(strings.ToLower(sessionID), strings.ToLower(mapped)+"-")) {
			continue
		}
		gjson.Get(message, "attachments").ForEach(func(_, attachment gjson.Result) bool {
			if id := attachment.Get("id").String(); id != "" {
				ids[id] = true
			}
			return true
		})
	}
	return ids, rows.Err()
}
