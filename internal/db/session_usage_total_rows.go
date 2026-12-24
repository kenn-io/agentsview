package db

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/money"
)

// SessionUsageTotal is one session's row in session_usage_totals: a usage
// total the agent recorded for the whole session, such as Claude Code's
// cost-state. It overlaps the session's usage rows and, with SubagentScope
// "included", its subagents' rows, so it is never summed with usage. Reads
// only show it next to AgentsView's own totals.
type SessionUsageTotal struct {
	Source string `json:"source"`
	// SubagentScope is "included", "excluded", or "" when unknown; see the
	// parser.SubagentScope constants.
	SubagentScope string       `json:"subagent_scope,omitempty"`
	Cost          *money.Money `json:"cost,omitempty"`
	// Incomplete reports that the agent could not price every model.
	Incomplete bool                     `json:"incomplete,omitzero"`
	Models     []SessionUsageTotalModel `json:"models"`
}

// SessionUsageTotalModel is one model's share of a SessionUsageTotal.
// OutputTokens includes ReasoningTokens.
type SessionUsageTotalModel struct {
	Model                    string       `json:"model"`
	InputTokens              int64        `json:"input_tokens"`
	OutputTokens             int64        `json:"output_tokens"`
	ReasoningTokens          int64        `json:"reasoning_tokens,omitzero"`
	CacheCreationInputTokens int64        `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64        `json:"cache_read_input_tokens"`
	WebSearchRequests        int64        `json:"web_search_requests,omitzero"`
	Cost                     *money.Money `json:"cost,omitempty"`
}

// SessionUsageTotalColumns lists session_usage_totals' value columns, after
// session_id, in the order SessionUsageTotalValues and ScanSessionUsageTotal
// use. Every backend's copy of the table has these columns.
const SessionUsageTotalColumns = `source, subagent_scope, cost_microdollars,
	incomplete, models_json`

// SessionUsageTotalValues returns t's values in SessionUsageTotalColumns
// order. An absent cost is nil so every backend stores NULL.
func SessionUsageTotalValues(t *SessionUsageTotal) ([]any, error) {
	models := t.Models
	if models == nil {
		models = []SessionUsageTotalModel{}
	}
	modelsJSON, err := json.Marshal(models, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encoding session total models: %w", err)
	}
	var cost any
	if t.Cost != nil {
		cost = t.Cost.Microdollars
	}
	return []any{t.Source, t.SubagentScope, cost, t.Incomplete, string(modelsJSON)}, nil
}

// ReplaceSessionUsageTotalTx writes or removes the row and, when either
// changed the table, bumps local_modified_at so push targets re-select the
// session, as a plan usage replace does.
func ReplaceSessionUsageTotalTx(
	tx transactionQueries, sessionID string, t *SessionUsageTotal,
	enqueueArtifact bool,
) error {
	if t == nil {
		res, err := tx.Exec(
			`DELETE FROM session_usage_totals WHERE session_id = ?`, sessionID,
		)
		if err != nil {
			return fmt.Errorf("deleting session total for %s: %w", sessionID, err)
		}
		removed, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting removed session total for %s: %w", sessionID, err)
		}
		if removed == 0 {
			return nil
		}
		return planUsageChangedTx(tx, sessionID, enqueueArtifact)
	}
	values, err := SessionUsageTotalValues(t)
	if err != nil {
		return fmt.Errorf("writing session total for %s: %w", sessionID, err)
	}
	if _, err := tx.Exec(`
		INSERT OR REPLACE INTO session_usage_totals (session_id, `+SessionUsageTotalColumns+`)
		VALUES (?, ?, ?, ?, ?, ?)`,
		append([]any{sessionID}, values...)...,
	); err != nil {
		return fmt.Errorf("writing session total for %s: %w", sessionID, err)
	}
	return planUsageChangedTx(tx, sessionID, enqueueArtifact)
}

// FinalizeSessionUsageAndDataVersion commits one session's parsed output
// total together with its agent-reported usage total and parser data_version
// in the same transaction. Pending-content upserts leave the previous output
// total in place, so a failed write keeps the old total and old version
// paired; readers of pre-fix sessions never subtract duplicate snapshots
// from an already corrected total.
func (db *DB) FinalizeSessionUsageAndDataVersion(
	ctx context.Context, sessionID string, totalOutputTokens int,
	hasTotalOutputTokens bool, t *SessionUsageTotal, dataVersion int,
) error {
	db.Mu.Lock()
	defer db.Mu.Unlock()

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning session usage finalization tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if err := ReplaceSessionUsageTotalTx(tx, sessionID, t, true); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET
			total_output_tokens = ?,
			has_total_output_tokens = ?,
			data_version = ?,
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?`,
		totalOutputTokens, hasTotalOutputTokens, dataVersion, sessionID,
	); err != nil {
		return fmt.Errorf(
			"setting total and data_version for %s: %w", sessionID, err,
		)
	}
	return tx.Commit()
}
