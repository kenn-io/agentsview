package postgres

import (
	"context"
	"database/sql"
)

const frictionDDL = `
CREATE TABLE IF NOT EXISTS friction_findings (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind             TEXT NOT NULL,
    detector         TEXT NOT NULL,
    message_ordinal  INTEGER,
    call_index       INTEGER,
    tool_name        TEXT NOT NULL DEFAULT '',
    label            TEXT NOT NULL DEFAULT '',
    text             TEXT NOT NULL DEFAULT '',
    evidence         TEXT NOT NULL DEFAULT '',
    title            TEXT NOT NULL,
    fingerprint      TEXT NOT NULL,
    error_group_key  TEXT,
    occurred_at      TIMESTAMPTZ,
    seq              INTEGER NOT NULL,
    rules_version    TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_friction_findings_session
    ON friction_findings (session_id);
`

var hostedFrictionTables = []HostedTable{
	{Name: "diagnostic_events", Key: []string{"id"}},
	{Name: "friction_findings", Key: []string{"id"}, ForeignKeys: sessionHostedFK()},
	{Name: "friction_digests", Key: []string{"date"}},
	{Name: "friction_digest_sessions", Key: []string{"subject_id"}},
	{Name: "friction_digest_skipped_sessions", Key: []string{"subject_id", "date"}},
	{Name: "friction_patterns", Key: []string{"fingerprint"}},
	{Name: "friction_issue_links", Key: []string{"fingerprint"}},
	{Name: "friction_filing_state", Key: []string{"fingerprint"}},
}

// installHostedFrictionUpgrade adds missing derived tables and repairs their
// ordinary indexes before the hosted catalog is checked.
func installHostedFrictionUpgrade(ctx context.Context, tx *sql.Tx, schema, tenant string) error {
	missing := make([]HostedTable, 0, len(hostedFrictionTables))
	hadDigests := true
	missingSkipped := false
	for _, table := range hostedFrictionTables {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass(format('%I.%I',$1::text,$2::text)) IS NOT NULL`, schema, table.Name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			missing = append(missing, table)
			switch table.Name {
			case "friction_digests":
				hadDigests = false
			case "friction_digest_skipped_sessions":
				missingSkipped = true
			}
		}
	}
	if _, err := tx.ExecContext(ctx, frictionDDL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, frictionReviewDDL); err != nil {
		return err
	}
	if len(missing) > 0 {
		if err := InstallHostedTables(ctx, tx, schema, tenant, missing); err != nil {
			return err
		}
	}
	if hadDigests && missingSkipped {
		if err := backfillFrictionDigestSkippedTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}
