package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// Statement triggers mark each changed session pending with revision 0 in one
// set-based write. The empty session ID marks pricing, account, and identity changes.
const markUsageChangeFunctionBodyPG = `
BEGIN
    PERFORM set_config('agentsview.uc_stamped_' || 'usage_session_changes'::regclass::oid, '', true);
    IF TG_OP = 'DELETE' THEN
        INSERT INTO usage_session_changes(session_id, revision)
        SELECT DISTINCT %[1]s, 0 FROM old_rows WHERE %[2]s
        ON CONFLICT(session_id) DO UPDATE SET revision = 0;
    ELSIF TG_OP = 'UPDATE' THEN
        INSERT INTO usage_session_changes(session_id, revision)
        SELECT DISTINCT %[1]s, 0 FROM (
            (SELECT %[3]s FROM old_rows row_data EXCEPT SELECT %[3]s FROM new_rows row_data)
            UNION ALL (SELECT %[3]s FROM new_rows row_data EXCEPT SELECT %[3]s FROM old_rows row_data)
        ) changed WHERE %[2]s
        ON CONFLICT(session_id) DO UPDATE SET revision = 0;
    ELSE
        INSERT INTO usage_session_changes(session_id, revision)
        SELECT DISTINCT %[1]s, 0 FROM new_rows WHERE %[2]s
        ON CONFLICT(session_id) DO UPDATE SET revision = 0;
    END IF;
    RETURN NULL;
END;
`

// The deferred stamp takes the counter lock at commit and holds it through
// commit, so revisions follow commit order. A transaction-local flag lets later
// queued calls return without scanning dead index entries from the stamp update.
// Each mark clears it before writing, including after SET CONSTRAINTS IMMEDIATE.
// The table OID keeps flags separate when a transaction writes several schemas.
const stampUsageChangeFunctionBodyPG = `
DECLARE
    stamped bigint;
    stamp_key text := 'agentsview.uc_stamped_' || TG_RELID;
BEGIN
    IF current_setting(stamp_key, true) = 'on' THEN
        RETURN NULL;
    END IF;
    PERFORM set_config(stamp_key, 'on', true);
    IF NOT EXISTS (SELECT 1 FROM usage_session_changes WHERE revision = 0) THEN
        RETURN NULL;
    END IF;
    UPDATE sync_metadata SET value = (value::bigint + 1)::text
    WHERE key = 'usage_change_revision'
    RETURNING value::bigint INTO stamped;
    UPDATE usage_session_changes SET revision = stamped WHERE revision = 0;
    RETURN NULL;
END;
`

const usageChangeJournalVersionPG = 5

// Messages and plan usage reach the journal through the sessions.updated_at
// bump every released publisher writes with them.
var usageChangeTablesPG = []struct{ table, sessionColumn string }{
	{"sessions", "id"},
	{"usage_events", "session_id"},
	{"model_pricing", ""},
	{"model_pricing_bands", ""},
	{"genai_pricing", ""},
	{"cursor_usage_events", ""},
	{"source_archives", ""},
	{"source_project_identity_observations", ""},
	{"source_project_identity_observation_scopes", ""},
	{"source_session_project_identity_snapshots", ""},
	{"source_session_project_identity_snapshot_scopes", ""},
	{"source_worktree_project_mappings", ""},
	{"source_worktree_project_mapping_scopes", ""},
}

var dropUsageChangeJournalSQL = func() string {
	var ddl strings.Builder
	ddl.WriteString(`DROP TABLE IF EXISTS usage_session_changes;
 DROP FUNCTION IF EXISTS stamp_usage_change();
 DROP FUNCTION IF EXISTS checkpoint_usage_history() CASCADE;
 DROP FUNCTION IF EXISTS mark_activity_spawn() CASCADE;
 DO $cleanup$ BEGIN
 IF to_regclass('sync_metadata') IS NOT NULL THEN
     DELETE FROM sync_metadata WHERE key LIKE 'usage_history_checkpoint:%' OR key IN ('usage_change_revision', 'usage_change_journal_lock', 'usage_change_journal_version', 'usage_account_revision', 'usage_history_token', 'dashboard_common', 'dashboard_tools', 'dashboard_velocity', 'dashboard_signals', 'dashboard_scope');
 END IF;
 END $cleanup$;`)
	for _, table := range usageChangeTablesPG {
		ddl.WriteString("DROP FUNCTION IF EXISTS mark_usage_" + table.table + "() CASCADE;")
	}
	for _, table := range []string{"messages", "tool_calls"} {
		ddl.WriteString("DROP FUNCTION IF EXISTS mark_dashboard_" + table + "() CASCADE;")
	}
	return ddl.String()
}()

// Journal installation is optional for both push and serve schema setup.
// It reports false when setup failed and a later attempt may succeed.
func ensureUsageChangeJournalPG(ctx context.Context, pg *sql.DB) (ok bool) {
	var err error
	defer func() {
		if err != nil {
			log.Printf("pg schema: usage change journal setup failed: %v", err)
		}
		ok = err == nil
	}()
	column, err := sessionVersionColumnPG(ctx, pg)
	if err != nil || column != "xmin" {
		return
	}
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	err = installUsageChangeJournalPG(ctx, tx)
	if err != nil {
		return
	}
	err = installUsageAccountRevisionPG(ctx, tx)
	if err != nil {
		return
	}
	err = installUsageHistoryTokenPG(ctx, tx)
	if err != nil {
		return
	}
	err = installDashboardJournalPG(ctx, tx)
	if err != nil {
		return
	}
	err = installSpawnJournalPG(ctx, tx)
	if err != nil {
		return
	}
	err = installPatchJournalPG(ctx, tx)
	if err != nil {
		return
	}
	err = installUsageHistoryCheckpointsPG(ctx, tx)
	if err != nil {
		return
	}
	err = installCursorConversationJournalPG(ctx, tx)
	if err != nil {
		return
	}
	err = tx.Commit()
	return
}

func installUsageAccountRevisionPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key = 'usage_change_journal_version'`).Scan(&version); err != nil {
		return err
	}
	if version != "1" && version != "2" {
		return nil
	}
	var installed, historyInstalled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sync_metadata WHERE key = 'usage_account_revision'), EXISTS (SELECT 1 FROM sync_metadata WHERE key = 'usage_history_token')`).Scan(&installed, &historyInstalled); err != nil {
		return err
	}
	if version != "1" && installed && historyInstalled {
		return nil
	}
	if !installed {
		// Drain account transactions using the old trigger before seeding the
		// marker; otherwise their commits would miss the account revision.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE cursor_usage_events IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	stamp := strings.Replace(stampUsageChangeFunctionBodyPG,
		`UPDATE usage_session_changes SET revision = stamped WHERE revision = 0;`,
		`UPDATE usage_session_changes SET revision = stamped WHERE revision = 0;
    UPDATE sync_metadata SET value = pg_catalog.gen_random_uuid()::text WHERE key = 'usage_history_token';
    IF current_setting('agentsview.uc_accounts_' || TG_RELID, true) = 'on' THEN
        UPDATE sync_metadata SET value = stamped::text WHERE key = 'usage_account_revision';
        PERFORM set_config('agentsview.uc_accounts_' || TG_RELID, '', true);
    END IF;`, 1)
	mark := fmt.Sprintf(`DECLARE
    changed boolean;
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT EXISTS (SELECT 1 FROM new_rows) INTO changed;
    ELSIF TG_OP = 'DELETE' THEN
        SELECT EXISTS (SELECT 1 FROM old_rows) INTO changed;
    ELSE
        SELECT EXISTS ((SELECT %[1]s FROM old_rows EXCEPT SELECT %[1]s FROM new_rows)
            UNION ALL (SELECT %[1]s FROM new_rows EXCEPT SELECT %[1]s FROM old_rows)) INTO changed;
    END IF;
    IF changed THEN
        PERFORM set_config('agentsview.uc_stamped_' || 'usage_session_changes'::regclass::oid, '', true);
        PERFORM set_config('agentsview.uc_accounts_' || 'usage_session_changes'::regclass::oid, 'on', true);
        INSERT INTO usage_session_changes(session_id, revision) VALUES ('', 0)
        ON CONFLICT(session_id) DO UPDATE SET revision = 0;
    END IF;
    RETURN NULL;
END;
`, pgCursorUsageCacheColumns)
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
 INSERT INTO sync_metadata(key,value)
 SELECT 'usage_account_revision', value FROM sync_metadata WHERE key='usage_change_revision'
 ON CONFLICT(key) DO NOTHING;
 CREATE OR REPLACE FUNCTION stamp_usage_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %[1]s, pg_temp AS $journal$%[2]s$journal$;
 CREATE OR REPLACE FUNCTION mark_usage_cursor_usage_events() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %[1]s, pg_temp AS $journal$%[3]s$journal$;`, quoted, stamp, mark))
	return err
}

// Version 2 binds every journaled state to a fresh token. The journal table
// lock drains older stamp triggers before the token and new function appear.
func installUsageHistoryTokenPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'`).Scan(&version); err != nil {
		return err
	}
	if version != "1" && version != "2" {
		return nil
	}
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sync_metadata WHERE key='usage_history_token')`).Scan(&installed); err != nil {
		return err
	}
	if version != "1" && installed {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE usage_session_changes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO sync_metadata(key,value) VALUES('usage_history_token',pg_catalog.gen_random_uuid()::text) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value;
 UPDATE sync_metadata SET value='%d' WHERE key='usage_change_journal_version'`, 2))
	return err
}

// dashboardChangeFlagPG returns PL/pgSQL that flags a dashboard group when the
// projected columns differ between the statement's old and new rows.
func dashboardChangeFlagPG(columns []string, group, extra string) string {
	return fmt.Sprintf(`IF TG_OP = 'INSERT' THEN
 SELECT EXISTS (SELECT 1 FROM new_rows) INTO changed;
 ELSIF TG_OP = 'DELETE' THEN
 SELECT EXISTS (SELECT 1 FROM old_rows) INTO changed;
 ELSE
 SELECT EXISTS ((SELECT %[1]s FROM old_rows EXCEPT ALL SELECT %[1]s FROM new_rows)
 UNION ALL (SELECT %[1]s FROM new_rows EXCEPT ALL SELECT %[1]s FROM old_rows)) INTO changed;
 END IF;
 IF changed THEN
 PERFORM set_config('agentsview.dashboard_%[2]s_' || 'usage_session_changes'::regclass::oid, 'on', true);
 %[3]s
 END IF;
`, strings.Join(columns, ", "), group, extra)
}

func installDashboardJournalPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'`).Scan(&version); err != nil {
		return err
	}
	if version != "2" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE sessions, messages, tool_calls, usage_session_changes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	groups := []string{"common", "tools", "velocity", "signals", "scope"}
	var ddl, stamp strings.Builder
	stamp.WriteString(`UPDATE usage_session_changes SET revision = stamped WHERE revision = 0;
    UPDATE sync_metadata SET value = pg_catalog.gen_random_uuid()::text WHERE key = 'usage_history_token';
    IF current_setting('agentsview.uc_accounts_' || TG_RELID, true) = 'on' THEN
        UPDATE sync_metadata SET value = stamped::text WHERE key = 'usage_account_revision';
        PERFORM set_config('agentsview.uc_accounts_' || TG_RELID, '', true);
    END IF;`)
	for _, group := range groups {
		fmt.Fprintf(&ddl, "INSERT INTO sync_metadata(key,value) VALUES('dashboard_%s', pg_catalog.gen_random_uuid()::text) ON CONFLICT(key) DO NOTHING;\n", group)
		fmt.Fprintf(&stamp, `
    IF current_setting('agentsview.dashboard_%[1]s_' || TG_RELID, true) = 'on' THEN
        INSERT INTO sync_metadata(key,value) VALUES('dashboard_%[1]s', pg_catalog.gen_random_uuid()::text)
        ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value;
        PERFORM set_config('agentsview.dashboard_%[1]s_' || TG_RELID, '', true);
    END IF;`, group)
	}
	stampBody := strings.Replace(stampUsageChangeFunctionBodyPG, `UPDATE usage_session_changes SET revision = stamped WHERE revision = 0;`, stamp.String(), 1)
	fmt.Fprintf(&ddl, `CREATE OR REPLACE FUNCTION stamp_usage_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %s, pg_temp AS $journal$%s$journal$;`, quoted, stampBody)
	// Keep the existing session journal write and set panel flags in the same trigger.
	sessionFlags := dashboardChangeFlagPG(db.DashboardSessionInputs, "common", "") +
		dashboardChangeFlagPG(db.DashboardToolsSessionInputs, "tools", "") +
		dashboardChangeFlagPG(db.DashboardSignalsSessionInputs, "signals", "")
	sessionBody := fmt.Sprintf(markUsageChangeFunctionBodyPG, `"id"`, "true", "id, to_jsonb(row_data) - 'automation_audit_hash'")
	sessionBody = strings.Replace(sessionBody, "BEGIN\n", "DECLARE changed boolean;\nBEGIN\n"+sessionFlags, 1)
	fmt.Fprintf(&ddl, `CREATE OR REPLACE FUNCTION mark_usage_sessions() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %s, pg_temp AS $journal$%s$journal$;`, quoted, sessionBody)
	for _, table := range []string{"messages", "tool_calls"} {
		function := "mark_dashboard_" + table
		ddl.WriteString(dashboardMarkFunctionPG(table, quoted))
		fmt.Fprintf(&ddl, "REVOKE ALL ON FUNCTION %s() FROM PUBLIC;", function)
		for _, trigger := range []struct{ event, referencing string }{
			{"INSERT", "NEW TABLE AS new_rows"}, {"UPDATE", "OLD TABLE AS old_rows NEW TABLE AS new_rows"}, {"DELETE", "OLD TABLE AS old_rows"},
		} {
			fmt.Fprintf(&ddl, "CREATE TRIGGER trg_dashboard_%s_%s AFTER %s ON %s REFERENCING %s FOR EACH STATEMENT EXECUTE FUNCTION %s();\n", table, strings.ToLower(trigger.event), trigger.event, table, trigger.referencing, function)
		}
	}
	ddl.WriteString("UPDATE sync_metadata SET value='3' WHERE key='usage_change_journal_version';")
	_, err = tx.ExecContext(ctx, ddl.String())
	if err != nil {
		return err
	}
	return installSpawnJournalPG(ctx, tx)
}

// dashboardMarkFunctionPG defines the trigger function that flags the
// Dashboard groups a messages or tool_calls statement changes.
func dashboardMarkFunctionPG(table, quotedSchema string) string {
	columns := map[string]map[string][]string{
		"messages":   {"tools": db.DashboardToolsMessageInputs, "velocity": db.DashboardVelocityMessageInputs, "signals": db.DashboardSignalsMessageInputs, "scope": db.DashboardScopeMessageInputs},
		"tool_calls": {"tools": append([]string{"message_ordinal"}, db.DashboardToolsCallInputs...), "velocity": append([]string{"message_ordinal"}, db.DashboardVelocityCallInputs...)},
	}[table]
	var body strings.Builder
	body.WriteString("DECLARE changed boolean; any_changed boolean := false;\nBEGIN\n")
	for _, group := range []string{"tools", "velocity", "signals", "scope"} {
		if inputs, ok := columns[group]; ok {
			body.WriteString(dashboardChangeFlagPG(inputs, group, "any_changed := true;"))
		}
	}
	body.WriteString(`IF any_changed THEN
 PERFORM set_config('agentsview.uc_stamped_' || 'usage_session_changes'::regclass::oid, '', true);
 IF TG_OP = 'INSERT' THEN
 INSERT INTO usage_session_changes(session_id,revision) SELECT DISTINCT session_id,0 FROM new_rows ON CONFLICT(session_id) DO UPDATE SET revision=0;
 ELSIF TG_OP = 'DELETE' THEN
 INSERT INTO usage_session_changes(session_id,revision) SELECT DISTINCT session_id,0 FROM old_rows ON CONFLICT(session_id) DO UPDATE SET revision=0;
 ELSE
 INSERT INTO usage_session_changes(session_id,revision) SELECT session_id,0 FROM (SELECT session_id FROM old_rows UNION SELECT session_id FROM new_rows) changed_rows ON CONFLICT(session_id) DO UPDATE SET revision=0;
 END IF;
 END IF;
 RETURN NULL;
 END;`)
	return fmt.Sprintf(`CREATE OR REPLACE FUNCTION mark_dashboard_%s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, %s, pg_temp AS $dashboard$%s$dashboard$;
`, table, quotedSchema, body.String())
}

// installPatchJournalPG replaces a tool_calls trigger function that does not
// watch the columns identifying a multi-file patch.
func installPatchJournalPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'`).Scan(&version); err != nil {
		return err
	}
	if version != "4" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE tool_calls, usage_session_changes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, dashboardMarkFunctionPG("tool_calls", quoted)+
		`UPDATE sync_metadata SET value='5' WHERE key='usage_change_journal_version';`)
	return err
}

// installSpawnJournalPG records the children whose launcher eligibility changes
// when a tool-call spawn edge is inserted, changed, or removed.
func installSpawnJournalPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'`).Scan(&version); err != nil {
		return err
	}
	if version != "3" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE tool_calls, usage_session_changes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
CREATE OR REPLACE FUNCTION mark_activity_spawn() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, %s, pg_temp AS $spawn$
BEGIN
 PERFORM set_config('agentsview.uc_stamped_' || 'usage_session_changes'::regclass::oid, '', true);
 IF TG_OP = 'INSERT' THEN
  INSERT INTO usage_session_changes(session_id, revision)
  SELECT DISTINCT subagent_session_id, 0 FROM new_rows
  WHERE subagent_session_id <> '' AND subagent_session_id <> session_id
  ON CONFLICT(session_id) DO UPDATE SET revision=0;
 ELSIF TG_OP = 'DELETE' THEN
  INSERT INTO usage_session_changes(session_id, revision)
  SELECT DISTINCT subagent_session_id, 0 FROM old_rows
  WHERE subagent_session_id <> '' AND subagent_session_id <> session_id
  ON CONFLICT(session_id) DO UPDATE SET revision=0;
 ELSE
  INSERT INTO usage_session_changes(session_id, revision)
  SELECT DISTINCT subagent_session_id, 0 FROM (
   (SELECT session_id, subagent_session_id FROM old_rows EXCEPT SELECT session_id, subagent_session_id FROM new_rows)
   UNION
   (SELECT session_id, subagent_session_id FROM new_rows EXCEPT SELECT session_id, subagent_session_id FROM old_rows)
  ) changed WHERE subagent_session_id <> '' AND subagent_session_id <> session_id
  ON CONFLICT(session_id) DO UPDATE SET revision=0;
 END IF;
 RETURN NULL;
END $spawn$;
REVOKE ALL ON FUNCTION mark_activity_spawn() FROM PUBLIC;
CREATE TRIGGER trg_activity_spawn_insert AFTER INSERT ON tool_calls REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_activity_spawn();
CREATE TRIGGER trg_activity_spawn_update AFTER UPDATE ON tool_calls REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_activity_spawn();
CREATE TRIGGER trg_activity_spawn_delete AFTER DELETE ON tool_calls REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_activity_spawn();
UPDATE sync_metadata SET value='4' WHERE key='usage_change_journal_version';`, quoted))
	if err != nil {
		return err
	}
	return installPatchJournalPG(ctx, tx)
}

func installUsageHistoryCheckpointsPG(ctx context.Context, tx *sql.Tx) error {
	var version string
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'), ''), EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='sync_metadata'::regclass AND tgname='trg_usage_history_checkpoint' AND NOT tgisinternal)`).Scan(&version, &installed); err != nil {
		return err
	}
	if version != strconv.Itoa(usageChangeJournalVersionPG) {
		return nil
	}
	if installed {
		_, err := tx.ExecContext(ctx, `REVOKE ALL ON FUNCTION checkpoint_usage_history() FROM PUBLIC`)
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
 CREATE OR REPLACE FUNCTION checkpoint_usage_history() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %s, pg_temp AS $checkpoint$
 DECLARE revision bigint;
 BEGIN
   SELECT value::bigint INTO revision FROM sync_metadata WHERE key='usage_change_revision';
   INSERT INTO sync_metadata(key,value) VALUES ('usage_history_checkpoint:' || revision, NEW.value)
   ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value;
   DELETE FROM sync_metadata WHERE key LIKE 'usage_history_checkpoint:%%'
     AND substring(key from length('usage_history_checkpoint:') + 1)::bigint <= revision - 128;
   RETURN NEW;
 END $checkpoint$;
 REVOKE ALL ON FUNCTION checkpoint_usage_history() FROM PUBLIC;
 DROP TRIGGER IF EXISTS trg_usage_history_checkpoint ON sync_metadata;
 CREATE TRIGGER trg_usage_history_checkpoint AFTER UPDATE ON sync_metadata
 FOR EACH ROW WHEN (NEW.key = 'usage_history_token') EXECUTE FUNCTION checkpoint_usage_history();
 INSERT INTO sync_metadata(key,value)
 SELECT 'usage_history_checkpoint:' || revision.value, token.value FROM sync_metadata revision, sync_metadata token
 WHERE revision.key='usage_change_revision' AND token.key='usage_history_token'
 ON CONFLICT(key) DO NOTHING;`, quoted))
	return err
}

// Conversation rows use the same account revision as the original table.
func installCursorConversationJournalPG(ctx context.Context, tx *sql.Tx) error {
	var installed bool
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM sync_metadata WHERE key='usage_change_journal_version'), ''), EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='cursor_usage_conversations'::regclass AND tgname='trg_uc_cursor_conversations_insert' AND NOT tgisinternal)`).Scan(&version, &installed); err != nil {
		return err
	}
	if installed || version != strconv.Itoa(usageChangeJournalVersionPG) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
CREATE TRIGGER trg_uc_cursor_conversations_insert AFTER INSERT ON cursor_usage_conversations REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_usage_cursor_usage_events();
CREATE TRIGGER trg_uc_cursor_conversations_update AFTER UPDATE ON cursor_usage_conversations REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_usage_cursor_usage_events();
CREATE TRIGGER trg_uc_cursor_conversations_delete AFTER DELETE ON cursor_usage_conversations REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION mark_usage_cursor_usage_events();`)
	return err
}

func usageHistoryCheckpoints(ctx context.Context, q storeExecutor, current, previous int64) (string, string, error) {
	var currentToken, previousToken string
	err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM sync_metadata WHERE key = $1), ''), COALESCE((SELECT value FROM sync_metadata WHERE key = $2), '')`, "usage_history_checkpoint:"+strconv.FormatInt(current, 10), "usage_history_checkpoint:"+strconv.FormatInt(previous, 10)).Scan(&currentToken, &previousToken)
	return currentToken, previousToken, err
}

func installUsageChangeJournalPG(ctx context.Context, tx *sql.Tx) error {
	if err := lockSyncMetadataRow(ctx, tx, "usage_change_journal_lock"); err != nil {
		return err
	}
	// Any recorded version, including a newer binary's, stays untouched.
	var version string
	err := tx.QueryRowContext(ctx, `SELECT value FROM sync_metadata WHERE key = 'usage_change_journal_version'`).Scan(&version)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	quoted, err := quoteIdentifier(schema)
	if err != nil {
		return err
	}
	var ddl strings.Builder
	ddl.WriteString(`CREATE TABLE IF NOT EXISTS usage_session_changes(session_id TEXT PRIMARY KEY, revision BIGINT NOT NULL);
 CREATE INDEX IF NOT EXISTS idx_usage_session_changes_revision ON usage_session_changes(revision);
 INSERT INTO sync_metadata(key, value) VALUES('usage_change_revision', (extract(epoch FROM clock_timestamp()) * 1000000)::bigint::text) ON CONFLICT(key) DO NOTHING;
`)
	fmt.Fprintf(&ddl, `CREATE OR REPLACE FUNCTION stamp_usage_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %s, pg_temp AS $journal$%s$journal$;
 REVOKE ALL ON FUNCTION stamp_usage_change() FROM PUBLIC;
`, quoted, stampUsageChangeFunctionBodyPG)
	ddl.WriteString(`CREATE CONSTRAINT TRIGGER trg_uc_stamp AFTER INSERT OR UPDATE ON usage_session_changes
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.revision = 0) EXECUTE FUNCTION stamp_usage_change();
`)
	for _, table := range usageChangeTablesPG {
		sessionKey, filter := "''", "true"
		columns := "*"
		if table.table == "sessions" {
			// Audit stamps don't change report inputs. Compare every other
			// column, including columns added after journal installation.
			columns = "id, to_jsonb(row_data) - 'automation_audit_hash'"
		}
		if table.sessionColumn != "" {
			sessionKey, err = quoteIdentifier(table.sessionColumn)
			if err != nil {
				return err
			}
		}
		function := "mark_usage_" + table.table
		fmt.Fprintf(&ddl, `CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path = pg_catalog, %s, pg_temp AS $journal$%s$journal$;
 REVOKE ALL ON FUNCTION %s() FROM PUBLIC;
`, function, quoted, fmt.Sprintf(markUsageChangeFunctionBodyPG, sessionKey, filter, columns), function)
		for _, trigger := range []struct{ event, referencing string }{
			{"INSERT", "NEW TABLE AS new_rows"},
			{"UPDATE", "OLD TABLE AS old_rows NEW TABLE AS new_rows"},
			{"DELETE", "OLD TABLE AS old_rows"},
		} {
			fmt.Fprintf(&ddl, "CREATE TRIGGER trg_uc_%s_%s AFTER %s ON %s REFERENCING %s FOR EACH STATEMENT EXECUTE FUNCTION %s();\n",
				table.table, strings.ToLower(trigger.event), trigger.event, table.table, trigger.referencing, function)
		}
	}
	ddl.WriteString(`DO $grants$ DECLARE reader text; BEGIN
 FOR reader IN
     SELECT DISTINCT CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(acl.grantee)) END
     FROM pg_class c, LATERAL aclexplode(coalesce(c.relacl, acldefault('r', c.relowner))) acl
     WHERE c.oid = 'sessions'::regclass AND acl.privilege_type = 'SELECT'
 LOOP
     EXECUTE 'GRANT SELECT ON usage_session_changes TO ' || reader;
 END LOOP;
 END $grants$;`)
	if _, err = tx.ExecContext(ctx, ddl.String()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_metadata(key,value) VALUES('usage_change_journal_version','2')`)
	return err
}

const usageChangeRevisionSQL = `coalesce((
 SELECT value::bigint FROM sync_metadata WHERE key = 'usage_change_revision'
 AND EXISTS (SELECT 1 FROM sync_metadata WHERE key = 'usage_change_journal_version' AND value = $1)
), 0)`

const supportedUsageChangeRevisionSQL = `coalesce((
 SELECT value::bigint FROM sync_metadata WHERE key = 'usage_change_revision'
 AND EXISTS (SELECT 1 FROM sync_metadata WHERE key = 'usage_change_journal_version' AND value IN ('1', '2', '3', '4', $1))
), 0)`

// UsageChangeRevision returns the current revision, or 0 when the journal is
// unavailable. See LoadUsageChanges.
func (s *Store) UsageChangeRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.pg.QueryRowContext(ctx, `SELECT `+usageChangeRevisionSQL, strconv.Itoa(usageChangeJournalVersionPG)).Scan(&revision)
	if isInsufficientPrivilege(err) || isUndefinedTable(err) {
		return 0, nil
	}
	return revision, err
}

// directUsageChangeRevision supports reuse when a version 1 journal has no history token.
func (s *Store) directUsageChangeRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.pg.QueryRowContext(ctx, `SELECT coalesce((SELECT value::bigint FROM sync_metadata WHERE key = 'usage_change_revision' AND EXISTS (SELECT 1 FROM sync_metadata WHERE key = 'usage_change_journal_version' AND value = '1')), 0)`).Scan(&revision)
	if isInsufficientPrivilege(err) || isUndefinedTable(err) {
		return 0, nil
	}
	return revision, err
}

// LoadUsageChanges returns the current revision and sessions changed after
// afterRevision from one snapshot, including hard-deleted sessions. Pricing
// and project identity changes only advance the revision. A write committed
// after this snapshot appears in the next call when the caller uses the
// returned revision. Revision 0 means the journal is absent, unreadable, or
// in another version. A rebuilt schema seeds a newer clock value, so the
// revision cannot identify a reset. Readers must start fresh after a reset.
func (s *Store) LoadUsageChanges(ctx context.Context, afterRevision int64) (int64, []string, error) {
	revision, ids, err := s.loadUsageChanges(ctx, afterRevision)
	if isInsufficientPrivilege(err) || isUndefinedTable(err) {
		return 0, nil, nil
	}
	return revision, ids, err
}

func (s *Store) loadUsageChanges(ctx context.Context, afterRevision int64) (int64, []string, error) {
	rows, err := s.pg.QueryContext(ctx, `SELECT r.revision, c.session_id
 FROM (SELECT `+supportedUsageChangeRevisionSQL+` AS revision) r
 LEFT JOIN usage_session_changes c ON r.revision > 0 AND c.revision > $2 AND c.revision <= r.revision AND c.session_id <> ''
 ORDER BY c.revision, c.session_id`, strconv.Itoa(usageChangeJournalVersionPG), afterRevision)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var revision int64
	var ids []string
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&revision, &id); err != nil {
			return 0, nil, err
		}
		if id.Valid {
			ids = append(ids, id.String)
		}
	}
	return revision, ids, rows.Err()
}
