package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// ConfigureUsageCache enables the persistent reader for a native PostgreSQL
// owner. Unsupported journals and borrowed or hosted views retain direct reads.
func (s *Store) ConfigureUsageCache(ctx context.Context, directory, targetURL, schema string) error {
	if s.readTx != nil || s.hostedRelations {
		return nil
	}
	fingerprint, err := pgTargetFingerprint(targetURL, schema)
	if err != nil {
		return err
	}
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return err
	}
	if err := s.trendsDisk.Open("postgres-trends", strings.ReplaceAll(fingerprint, ":", "-"), 128<<20, 256<<20); err != nil {
		log.Printf("opening trends cache: %v", err)
	} else {
		s.trendsDisk.Sweep(time.Now())
		s.trendsIdentity = fingerprint
		s.trendsVersion = column
	}
	if err := s.activityDisk.Open("postgres-activity", strings.ReplaceAll(fingerprint, ":", "-"), 256<<20, 256<<20); err != nil {
		log.Printf("opening activity cache: %v", err)
	} else {
		s.activityDisk.Sweep(time.Now())
	}
	if column != "xmin" {
		return nil
	}
	reader, err := usagedb.NewUsageCacheReader(filepath.Join(directory, "usage-postgres", strings.ReplaceAll(fingerprint, ":", "-")), &pgUsageCacheSource{Store: s, target: fingerprint})
	if err != nil {
		return err
	}
	// A read that would fill or rebuild much of the cache serves its direct
	// read instead, so a cold or stale cache never makes a report slower.
	if err := reader.LoadReadiness(ctx); err != nil {
		log.Printf("loading usage cache readiness: %v", err)
	}
	reader.DeferWork()
	s.usageCache = reader
	return nil
}

// WarmUsageCache queues launch-time fills for unready zones.
func (s *Store) WarmUsageCache(ctx context.Context) error {
	if s.usageCache == nil {
		return nil
	}
	return s.usageCache.WarmUnready(ctx)
}

type pgUsageCacheSource struct {
	*Store
	target string
}

// SummarizeUsageChanges counts journal entries committed after a revision.
// Revision 0 marks entries a writer has not committed yet.
func (source *pgUsageCacheSource) SummarizeUsageChanges(ctx context.Context, afterRevision int64) (usagedb.UsageChangeSummary, error) {
	var summary usagedb.UsageChangeSummary
	err := source.pg.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_session_changes
 WHERE revision > $1 AND session_id <> ''`, afterRevision).Scan(&summary.Sessions)
	if isUndefinedTable(err) || isInsufficientPrivilege(err) {
		return summary, usagedb.ErrUsageSourceUnavailable
	}
	return summary, err
}

// UsageRefreshFits requires at least four live sessions per changed ID so
// a small archive still defers a full rebuild. Stop at the first row over
// budget. Both messages and standalone events have session-leading indexes.
func (source *pgUsageCacheSource) UsageRefreshFits(ctx context.Context, ids []string, maxRows int) (bool, error) {
	var fits bool
	err := source.pg.QueryRowContext(ctx, `SELECT EXISTS (
    SELECT 1 FROM sessions WHERE deleted_at IS NULL OFFSET $3
) AND NOT EXISTS (
    SELECT 1 FROM messages WHERE session_id = ANY($1::text[])
    UNION ALL
    SELECT 1 FROM usage_events WHERE session_id = ANY($1::text[])
    OFFSET $2
)`, ids, maxRows, 4*len(ids)-1).Scan(&fits)
	if isUndefinedTable(err) || isInsufficientPrivilege(err) {
		return false, usagedb.ErrUsageSourceUnavailable
	}
	return fits, err
}

func usageJournalOID(ctx context.Context, q storeExecutor) (uint32, error) {
	var oid uint32
	err := q.QueryRowContext(ctx, `SELECT 'usage_session_changes'::regclass::oid`).Scan(&oid)
	return oid, err
}

func (s *Store) activitySourceIdentity(ctx context.Context, target string) (string, error) {
	oid, err := usageJournalOID(ctx, s.pg)
	if isUndefinedTable(err) || isInsufficientPrivilege(err) {
		return "", usagedb.ErrUsageSourceUnavailable
	}
	if err != nil {
		return "", err
	}
	var systemID, timeline string
	err = s.pg.QueryRowContext(ctx, `SELECT (pg_control_system()).system_identifier::text,
 substring(pg_walfile_name(pg_current_wal_lsn()), 1, 8)
 WHERE NOT pg_is_in_recovery()`).Scan(&systemID, &timeline)
	if isInsufficientPrivilege(err) {
		s.runtimeState().usageIdentityDenied.Store(true)
	} else if err == nil {
		s.runtimeState().usageIdentityDenied.Store(false)
	}
	if errors.Is(err, sql.ErrNoRows) || isInsufficientPrivilege(err) {
		return "", usagedb.ErrUsageSourceUnavailable
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s|%d|%s|%s", target, oid, systemID, timeline), nil
}

func (source *pgUsageCacheSource) snapshot(ctx context.Context, view *Store) (usagedb.UsageSourceSnapshot, error) {
	snapshot := usagedb.UsageSourceSnapshot{MissingTimestampsLast: true}
	var err error
	snapshot.ChangeRevision, err = view.UsageChangeRevision(ctx)
	if err != nil {
		return snapshot, err
	}
	if snapshot.ChangeRevision == 0 {
		return snapshot, usagedb.ErrUsageSourceUnavailable
	}
	snapshot.DatabaseID, err = view.activitySourceIdentity(ctx, source.target)
	if err != nil {
		return snapshot, err
	}
	err = view.pg.QueryRowContext(ctx, `SELECT COALESCE((SELECT value::bigint FROM sync_metadata WHERE key='usage_account_revision'), 0)`).Scan(&snapshot.CursorHighWater)
	if isUndefinedTable(err) || isInsufficientPrivilege(err) {
		return snapshot, usagedb.ErrUsageSourceUnavailable
	}
	if err != nil {
		return snapshot, err
	}
	if snapshot.CursorHighWater == 0 {
		return snapshot, usagedb.ErrUsageSourceUnavailable
	}
	snapshot.PricingRows, err = view.loadPricingMap(ctx)
	return snapshot, err
}

func (source *pgUsageCacheSource) CaptureUsage(ctx context.Context, request usagedb.UsageSourceRequest) (usagedb.UsageSourceSnapshot, error) {
	tx, err := source.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return usagedb.UsageSourceSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	view := source.readView(tx)
	snapshot, err := source.snapshot(ctx, view)
	if err != nil {
		return snapshot, err
	}
	ids := request.IDs
	if request.AfterRevision != nil {
		_, changes, err := view.loadUsageChanges(ctx, *request.AfterRevision)
		if isInsufficientPrivilege(err) || isUndefinedTable(err) {
			return snapshot, fmt.Errorf("%w: %w", usagedb.ErrUsageSourceUnavailable, err)
		}
		if err != nil {
			return snapshot, err
		}
		snapshot.ChangeIDs = changes
		selected := slices.Clone(changes)
		if ids != nil {
			selected = append(selected, (*ids)...)
		}
		slices.Sort(selected)
		selected = slices.Compact(selected)
		ids = &selected
	}
	if ids == nil {
		selected, err := pgUsageCacheCandidates(ctx, view, request.Filter)
		if err != nil {
			return snapshot, err
		}
		ids = &selected
	}
	if err := pgCaptureUsageMetadata(ctx, view, *ids, request.Filter, &snapshot); err != nil {
		return snapshot, err
	}
	return snapshot, tx.Commit()
}

func pgUsageCacheCandidates(ctx context.Context, view *Store, filter usagedb.UsageFilter) ([]string, error) {
	pb := &paramBuilder{}
	bounds := pgUsageBoundsForFilter(pb, filter)
	var query string
	if !bounds.bounded() {
		query = `SELECT id FROM sessions s WHERE s.deleted_at IS NULL ORDER BY id`
	} else {
		// Include session starts for facts whose timestamp falls back to them.
		// Eligibility and exact local-day bounds stay in the shared fact reader.
		query = `SELECT DISTINCT session_id FROM (
SELECT session_id FROM messages WHERE ` + appendPGUsageColumnBounds("TRUE", "timestamp", bounds) + `
UNION ALL SELECT session_id FROM usage_events WHERE ` + appendPGUsageColumnBounds("TRUE", "occurred_at", bounds) + `
UNION ALL SELECT id AS session_id FROM sessions WHERE ` + appendPGUsageColumnBounds("TRUE", "started_at", bounds) + `) candidates ORDER BY session_id`
	}
	rows, err := view.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("discovering PostgreSQL usage candidates: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func pgCaptureUsageMetadata(ctx context.Context, view *Store, ids []string, filter usagedb.UsageFilter, snapshot *usagedb.UsageSourceSnapshot) error {
	snapshot.Sessions = slices.Grow(snapshot.Sessions, len(ids))
	snapshot.Versions = slices.Grow(snapshot.Versions, len(ids))
	for batch := range slices.Chunk(ids, 512) {
		if err := func() error {
			pb := &paramBuilder{}
			passes := appendPGUsageSessionFilterClauses("TRUE", pb, filter, view.sessionDialect())
			params := make([]string, len(batch))
			for i, id := range batch {
				params[i] = pb.add(id)
			}
			query := `SELECT s.id, s.project, s.machine, s.agent, COALESCE(s.group_key,''), COALESCE(s.session_name,''), COALESCE(s.git_branch,''), s.created_at, s.started_at, s.ended_at,
   COALESCE(NULLIF(COALESCE(s.display_name,s.session_name),''),NULLIF(s.first_message,''),NULLIF(s.project,''),s.id), s.user_message_count, s.total_output_tokens, s.peak_context_tokens, COALESCE(s.has_total_output_tokens,false), COALESCE(s.has_peak_context_tokens,false), COALESCE(s.is_automated,false), COALESCE(s.termination_status,''), COALESCE((` + passes + `), false), s.xmin::text, COALESCE(c.revision,0)::text
   FROM sessions s LEFT JOIN usage_session_changes c ON c.session_id=s.id WHERE s.deleted_at IS NULL AND s.id IN (` + strings.Join(params, ",") + `) ORDER BY s.id`
			rows, err := view.pg.QueryContext(ctx, query, pb.args...)
			if isInsufficientPrivilege(err) || isUndefinedTable(err) {
				return fmt.Errorf("%w: capturing PostgreSQL usage metadata: %w", usagedb.ErrUsageSourceUnavailable, err)
			}
			if err != nil {
				return fmt.Errorf("capturing PostgreSQL usage metadata: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var session usagedb.UsageSourceSession
				var version usagedb.UsageSourceVersion
				var created, started, ended sql.NullTime
				if err := rows.Scan(&session.ID, &session.Project, &session.Machine, &session.Agent, &session.GroupKey, &session.SessionName, &session.GitBranch, &created, &started, &ended, &session.DisplayName, &session.UserMessageCount, &session.TotalOutputTokens, &session.PeakContextTokens, &session.HasTotalOutput, &session.HasPeakContext, &session.IsAutomated, &session.TerminationStatus, &session.PassesFilter, &version.SyncMarker, &version.UsageEventFingerprint); err != nil {
					_ = rows.Close()
					return err
				}
				session.CreatedAt, session.StartedAt, session.EndedAt = pgUsageCacheTime(created), pgUsageCacheTime(started), pgUsageCacheTime(ended)
				session.StartedAtMillis, _, _ = usagefacts.ParseTimestamp(session.StartedAt)
				session.StartedAtNanos = usagefacts.ParseTimestampNanos(session.StartedAt)
				version.SessionID = session.ID
				snapshot.Sessions = append(snapshot.Sessions, session)
				snapshot.Versions = append(snapshot.Versions, version)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
}

func pgUsageCacheTime(value sql.NullTime) string {
	if !value.Valid {
		return ""
	}
	return value.Time.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func (source *pgUsageCacheSource) StreamUsage(ctx context.Context, ids []string, emit func(string, usagefacts.Fact) error) (usagedb.UsageSourceSnapshot, error) {
	tx, err := source.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return usagedb.UsageSourceSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	view := source.readView(tx)
	snapshot, err := source.snapshot(ctx, view)
	if err != nil {
		return snapshot, err
	}
	if err := pgCaptureUsageMetadata(ctx, view, ids, usagedb.UsageFilter{}, &snapshot); err != nil {
		return snapshot, err
	}
	for batch := range slices.Chunk(ids, 256) {
		if err := func() error {
			pb := &paramBuilder{}
			params := make([]string, len(batch))
			for i, id := range batch {
				params[i] = pb.add(id)
			}
			selected := strings.Join(params, ",")
			rowsSQL := pgDailyUsageRowsSQLWithColumns(pgUsageMessageEligibility+` AND m.session_id IN (`+selected+`)`, pgUsageEventEligibility+` AND ue.session_id IN (`+selected+`)`, ", m.role = 'assistant' AS activity_eligible", ", true AS activity_eligible")
			extraColumns := ", (" + pgSnapshotOutputTokensSQL() + ")::bigint, u.activity_eligible"
			query := pgDailyUsageRowSelectFromRowsWithSession(rowsSQL, true, "u.session_id", false, false, extraColumns) + ` ORDER BY u.session_id, u.ts ASC NULLS FIRST, COALESCE(u.message_ordinal,-1), u.usage_dedup_key`
			rows, err := view.pg.QueryContext(ctx, query, pb.args...)
			if err != nil {
				return fmt.Errorf("extracting PostgreSQL usage facts: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var rankingOutput int64
				var activityEligible bool
				// Keep this conversion aligned with readDailyUsage's scanner.
				row, err := scanPGDailyUsageRowWithMachine(rows, true, &rankingOutput, &activityEligible)
				if err != nil {
					_ = rows.Close()
					return err
				}
				fact := pgDailyUsageRowFact(row)
				fact.Source, fact.Model, fact.ProviderID = row.usageSource, row.model, row.providerID
				fact.RawTimestamp, fact.UsesSessionStart = pgUsageCacheTime(row.pricingTS), !row.pricingTS.Valid
				fact.RankingOutputTokens, fact.CostSource, fact.CostStatus = &rankingOutput, row.costSource, row.costStatus
				fact.ClaudeMessageID, fact.ClaudeRequestID, fact.SourceUUID, fact.UsageDedupKey = row.claudeMessageID, row.claudeRequestID, row.sourceUUID, row.usageDedupKey
				fact.TokenEligible, fact.ActivityEligible = true, activityEligible
				fact.TimestampMillis, _, _ = usagefacts.ParseTimestamp(fact.RawTimestamp)
				fact.TimestampNanos = usagefacts.ParseTimestampNanos(fact.RawTimestamp)
				if row.messageOrdinal.Valid {
					ordinal := int(row.messageOrdinal.Int64)
					fact.MessageOrdinal = &ordinal
				}
				if row.cost.Valid {
					cost := row.cost.Int64
					fact.ReportedCostMicrodollars = &cost
				}
				if err := emit(row.sessionID, fact); err != nil {
					_ = rows.Close()
					return err
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			activityRows, err := view.pg.QueryContext(ctx, `SELECT m.session_id,m.ordinal,m.timestamp,m.model,m.provider_id FROM messages m WHERE m.session_id IN (`+selected+`) AND `+pgUsageMatchingMessageSourceEligibility+` AND NOT (`+pgUsageMessageSourceEligibility+`) ORDER BY m.session_id,m.ordinal`, pb.args...)
			if err != nil {
				return err
			}
			defer activityRows.Close()
			for activityRows.Next() {
				var id string
				var input usagefacts.MessageInput
				var timestamp sql.NullTime
				input.Role = "assistant"
				if err := activityRows.Scan(&id, &input.Ordinal, &timestamp, &input.Model, &input.ProviderID); err != nil {
					_ = activityRows.Close()
					return err
				}
				input.Timestamp = pgUsageCacheTime(timestamp)
				fact, _ := usagefacts.FromMessage(input)
				if err := emit(id, fact); err != nil {
					_ = activityRows.Close()
					return err
				}
			}
			if err := errors.Join(activityRows.Err(), activityRows.Close()); err != nil {
				return err
			}
			return nil
		}(); err != nil {
			return snapshot, err
		}
	}
	return snapshot, tx.Commit()
}

const pgCursorUsageCacheColumns = `id,agent,occurred_at,model,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,charged_microdollars,is_headless,dedup_key`

func (source *pgUsageCacheSource) StreamUsageAccounts(ctx context.Context, emit func(usagedb.UsageSourceAccount) error) (string, int64, error) {
	tx, err := source.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()
	snapshot, err := source.snapshot(ctx, source.readView(tx))
	if err != nil {
		return "", 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT row_number() OVER (ORDER BY kind, id), agent, occurred_at, model, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, charged_microdollars, is_headless, dedup_key FROM (SELECT 0 AS kind, `+pgCursorUsageCacheColumns+` FROM cursor_usage_events cu WHERE `+usagedb.CursorUsageMirrorPredicate("")+` UNION ALL SELECT 1 AS kind, `+pgCursorUsageCacheColumns+` FROM cursor_usage_conversations) accounts ORDER BY kind, id`)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var account usagedb.UsageSourceAccount
		var timestamp sql.NullTime
		if err := rows.Scan(&account.ID, &account.Agent, &timestamp, &account.Model, &account.InputTokens, &account.OutputTokens, &account.CacheWriteTokens, &account.CacheReadTokens, &account.ChargedMicrodollars, &account.Headless, &account.DedupKey); err != nil {
			return "", 0, err
		}
		account.Timestamp = pgUsageCacheTime(timestamp)
		if account.Model == "" {
			account.Model = "<unknown>"
		}
		if err := emit(account); err != nil {
			return "", 0, err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", 0, err
	}
	return snapshot.DatabaseID, snapshot.CursorHighWater, tx.Commit()
}

func (source *pgUsageCacheSource) UsageSessionNames(ctx context.Context, ids []string) (map[string][2]string, error) {
	metadata, err := source.loadPGTopSessionMetadata(ctx, ids)
	names := make(map[string][2]string, len(metadata))
	for id, meta := range metadata {
		names[id] = [2]string{meta.displayName, meta.sessionName}
	}
	return names, err
}

func directUsageRequired(ctx context.Context, cache *usagedb.UsageCacheReader, err error) bool {
	return err != nil && ctx.Err() == nil && logUsageFallback(cache, err)
}

func cachedUsage[T any](ctx context.Context, cache *usagedb.UsageCacheReader, read func(*usagedb.UsageCacheReader) (T, error)) (result T, release func(), handled bool, err error) {
	if cache == nil {
		return result, func() {}, false, nil
	}
	result, err = read(cache)
	if !directUsageRequired(ctx, cache, err) {
		return result, func() {}, true, err
	}
	return result, cache.HoldWarm(), false, nil
}

func logUsageFallback(cache *usagedb.UsageCacheReader, err error) bool {
	if !errors.Is(err, usagedb.ErrUsageCacheWarming) && !errors.Is(err, usagedb.ErrUsageSourceUnavailable) {
		cache.Logger().Printf("postgres usage cache: falling back to direct read: %v", err)
	}
	return true
}
