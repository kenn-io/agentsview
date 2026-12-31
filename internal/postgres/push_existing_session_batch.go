package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// errPushExistingSessionBatch reports that a chunk's pipelined write of
// existing metadata-only sessions failed or hit a concurrent ownership or
// exclusion change. pushBatch then rewrites the chunk one statement at a time.
var errPushExistingSessionBatch = errors.New("batched write of existing sessions")

// pgRows adapts *sql.Rows and pgx.Rows so preload scanners can run either in a
// pipelined pgx.Batch or sequentially through database/sql.
type pgRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type pgxRowsAdapter struct {
	pgx.Rows
}

func (r pgxRowsAdapter) Close() error {
	r.Rows.Close()
	return nil
}

type pgBatchQuery struct {
	sql  string
	args []any
	scan func(pgRows) error
}

// runPGBatchQueries executes queries in one pipelined pgx.Batch round trip
// when conn is backed by pgx's stdlib driver, falling back to sequential
// tx.QueryContext calls otherwise.
func runPGBatchQueries(
	ctx context.Context, conn *sql.Conn, tx *sql.Tx, queries []pgBatchQuery,
) error {
	if len(queries) == 0 {
		return nil
	}
	if conn != nil {
		usedRaw := false
		rawErr := conn.Raw(func(driverConn any) (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("sending pg read batch: panic: %v", r)
				}
			}()
			stdConn, ok := driverConn.(*stdlib.Conn)
			if !ok {
				return nil
			}
			usedRaw = true
			batch := &pgx.Batch{}
			for _, q := range queries {
				batch.Queue(q.sql, q.args...)
			}
			results := stdConn.Conn().SendBatch(ctx, batch)
			for _, q := range queries {
				rows, qerr := results.Query()
				if qerr != nil {
					_ = results.Close()
					return qerr
				}
				serr := q.scan(pgxRowsAdapter{rows})
				rows.Close()
				if serr != nil {
					_ = results.Close()
					return serr
				}
			}
			return results.Close()
		})
		if usedRaw {
			return rawErr
		}
		if rawErr != nil {
			return rawErr
		}
	}
	for _, q := range queries {
		if err := runPGSequentialQuery(ctx, tx, q); err != nil {
			return err
		}
	}
	return nil
}

func runPGSequentialQuery(ctx context.Context, tx *sql.Tx, q pgBatchQuery) error {
	rows, err := tx.QueryContext(ctx, q.sql, q.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	if err := q.scan(rows); err != nil {
		return err
	}
	return rows.Err()
}

type publishedSecretFinding struct {
	sessionID      string
	ruleName       string
	confidence     string
	locationKind   string
	messageOrdinal int
	callIndex      sql.NullInt64
	eventIndex     sql.NullInt64
	matchStart     int
	matchEnd       int
	matchIndex     int
	redactedMatch  string
	rulesVersion   string
}

func nullInt64FromIntPtr(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func compareNullInt64(a, b sql.NullInt64) int {
	if a.Valid != b.Valid {
		if a.Valid {
			return 1
		}
		return -1
	}
	return cmp.Compare(a.Int64, b.Int64)
}

func newPublishedSecretFinding(f db.SecretFinding) publishedSecretFinding {
	return publishedSecretFinding{
		sessionID:      f.SessionID,
		ruleName:       f.RuleName,
		confidence:     f.Confidence,
		locationKind:   f.LocationKind,
		messageOrdinal: f.MessageOrdinal,
		callIndex:      nullInt64FromIntPtr(f.CallIndex),
		eventIndex:     nullInt64FromIntPtr(f.EventIndex),
		matchStart:     f.MatchStart,
		matchEnd:       f.MatchEnd,
		matchIndex:     f.MatchIndex,
		redactedMatch:  sanitizePG(f.RedactedMatch),
		rulesVersion:   f.RulesVersion,
	}
}

func comparePublishedSecretFinding(a, b publishedSecretFinding) int {
	return cmp.Or(
		cmp.Compare(a.sessionID, b.sessionID),
		cmp.Compare(a.ruleName, b.ruleName),
		cmp.Compare(a.confidence, b.confidence),
		cmp.Compare(a.locationKind, b.locationKind),
		cmp.Compare(a.messageOrdinal, b.messageOrdinal),
		compareNullInt64(a.callIndex, b.callIndex),
		compareNullInt64(a.eventIndex, b.eventIndex),
		cmp.Compare(a.matchStart, b.matchStart),
		cmp.Compare(a.matchEnd, b.matchEnd),
		cmp.Compare(a.matchIndex, b.matchIndex),
		cmp.Compare(a.redactedMatch, b.redactedMatch),
		cmp.Compare(a.rulesVersion, b.rulesVersion),
	)
}

func secretFindingsMatch(pgRows []publishedSecretFinding, localRows []db.SecretFinding) bool {
	if len(pgRows) != len(localRows) {
		return false
	}
	if len(localRows) == 0 {
		return true
	}
	local := make([]publishedSecretFinding, len(localRows))
	for i, f := range localRows {
		local[i] = newPublishedSecretFinding(f)
	}
	slices.SortFunc(local, comparePublishedSecretFinding)
	return slices.Equal(pgRows, local)
}

func planUsageEqual(a, b *db.SessionPlanUsage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.HasPlanUsage == b.HasPlanUsage &&
		a.DataAsOf == b.DataAsOf &&
		a.DataStatus == b.DataStatus &&
		a.UsageSource == b.UsageSource &&
		float64PtrEqual(a.WeeklyPercent, b.WeeklyPercent) &&
		float64PtrEqual(a.FiveHourPercent, b.FiveHourPercent) &&
		stringPtrEqual(a.Credits, b.Credits) &&
		planUsageGroupsEqual(a.Groups, b.Groups) &&
		a.Final == b.Final &&
		a.OutcomeKind == b.OutcomeKind &&
		a.OutcomeAt == b.OutcomeAt &&
		a.CountedUnder == b.CountedUnder &&
		a.HasCoverage == b.HasCoverage &&
		a.LastCaptureAt == b.LastCaptureAt &&
		a.UncapturedTurns == b.UncapturedTurns
}

func float64PtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func stringPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func planUsageGroupsEqual(a, b []db.SessionPlanUsageGroup) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Model != b[i].Model ||
			a[i].ReasoningEffort != b[i].ReasoningEffort ||
			a[i].Speed != b[i].Speed ||
			a[i].ProductExperience != b[i].ProductExperience ||
			!float64PtrEqual(a[i].WeeklyPercent, b[i].WeeklyPercent) ||
			!float64PtrEqual(a[i].FiveHourPercent, b[i].FiveHourPercent) ||
			!stringPtrEqual(a[i].Credits, b[i].Credits) {
			return false
		}
	}
	return true
}

type existingSessionWrite struct {
	session db.Session
	upsert  int
}

// existingSessionBatch pipelines updates for sessions that already exist in
// PostgreSQL and whose transcripts and usage events already match PostgreSQL.
// During upgrades that touch only session metadata (such as quality_signal_version
// or data_version bumps), this collapses ~10 sequential round trips per session
// into a few pipelined round trips per batch.
type existingSessionBatch struct {
	sync                 *Sync
	tx                   *sql.Tx
	exec                 *pgBatchExecer
	comparisons          *pushMessageComparison
	markerID             string
	legacyMarkerMachines []string
	externalParents      map[string]string
	receivedByPush       map[string]bool
	sessionUsageFP       map[string]string
	eligible             map[string]bool

	pgAliases        map[string][]string
	pgSecretFindings map[string][]publishedSecretFinding
	pgCommitLinks    map[string]map[publishedCommitLink]struct{}
	pgImageText      map[string][]db.ImageTextRow
	pgPlanUsage      map[string]*db.SessionPlanUsage
	pgSessionTotalFP map[string]string

	localSecretFindings map[string][]db.SecretFinding
	localCommitLinks    map[string][]db.CommitLinkRow
	localImageText      map[string][]db.ImageTextRow
	localPlanUsageFP    map[string]string
	localSessionTotalFP map[string]string

	writes []existingSessionWrite
}

// wrapExistingSessionBatchPGErr classifies PG I/O errors from batched reads or
// writes as transient when applicable and falls back to sequential writes for
// non-transient PG errors (including corrupt JSON scanned from PG rows).
func wrapExistingSessionBatchPGErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errPushTransientPGConn) || isTransientPGConnectionError(ctx, err) {
		return wrapTransientPGConn(ctx, err)
	}
	return fmt.Errorf("%w: %w", errPushExistingSessionBatch, err)
}

// wrapExistingSessionBatchErr wraps non-PG errors (such as local SQLite reads
// or verification mismatches) so they always fall back to sequential per-session
// handling, while preserving any errPushTransientPGConn already raised by an
// internal pgBatchExecer flush.
func wrapExistingSessionBatchErr(err error) error {
	if err == nil || errors.Is(err, errPushTransientPGConn) {
		return err
	}
	return fmt.Errorf("%w: %w", errPushExistingSessionBatch, err)
}

func (s *Sync) prepareExistingSessionBatch(
	ctx context.Context,
	conn *sql.Conn,
	tx *sql.Tx,
	batch []db.Session,
	comparisons *pushMessageComparison,
	markerID string,
	legacyMarkerMachines []string,
	externalParents map[string]string,
	receivedByPush map[string]bool,
	sessionUsageFP map[string]string,
) (*existingSessionBatch, error) {
	if s.local.ArchiveContent().UsageOnly() || comparisons == nil || len(comparisons.Owners) == 0 {
		return nil, nil
	}

	var candidates []db.Session
	for _, sess := range batch {
		owner, exists := comparisons.Owners[sess.ID]
		if !exists {
			continue
		}
		pushedMachine := db.MirroredSessionMachine(sess, s.machine)
		if !sameSessionOwner(owner.OwnerMarker, owner.Machine, markerID, pushedMachine, legacyMarkerMachines) {
			continue
		}
		candidates = append(candidates, sess)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	candidateIDs := make([]string, len(candidates))
	for i, sess := range candidates {
		candidateIDs[i] = sess.ID
	}

	excluded := make(map[string]bool)
	pgAliases := make(map[string][]string)
	pgSecretFindings := make(map[string][]publishedSecretFinding)
	pgCommitLinks := make(map[string]map[publishedCommitLink]struct{})
	pgImageText := make(map[string][]db.ImageTextRow)
	pgPlanUsage := make(map[string]*db.SessionPlanUsage)
	pgSessionTotalFP := make(map[string]string)

	queries := make([]pgBatchQuery, 0, 7)
	if exclQuery, exclArgs := pgExcludedSessionIDsQuery(
		slices.Values(candidates), markerID, s.machine, legacyMarkerMachines,
	); exclQuery != "" {
		queries = append(queries, pgBatchQuery{
			sql:  exclQuery,
			args: exclArgs,
			scan: func(rows pgRows) error {
				for rows.Next() {
					var id string
					var scoped bool
					if err := rows.Scan(&id, &scoped); err != nil {
						return fmt.Errorf("scanning pg excluded session: %w", err)
					}
					if prev, ok := excluded[id]; !ok || !scoped {
						excluded[id] = scoped && (!ok || prev)
					}
				}
				return rows.Err()
			},
		})
	}
	queries = append(queries,
		pgBatchQuery{
			sql:  `SELECT session_id, alias_id FROM session_aliases WHERE session_id = ANY($1) ORDER BY session_id, alias_id`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var sessionID, aliasID string
					if err := rows.Scan(&sessionID, &aliasID); err != nil {
						return fmt.Errorf("scanning pg session aliases: %w", err)
					}
					pgAliases[sessionID] = append(pgAliases[sessionID], aliasID)
				}
				return rows.Err()
			},
		},
		pgBatchQuery{
			sql: `SELECT session_id, rule_name, confidence, location_kind,
				message_ordinal, call_index, event_index,
				match_start, match_end, match_index,
				redacted_match, rules_version
				FROM secret_findings WHERE session_id = ANY($1)`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var f publishedSecretFinding
					if err := rows.Scan(
						&f.sessionID, &f.ruleName, &f.confidence, &f.locationKind,
						&f.messageOrdinal, &f.callIndex, &f.eventIndex,
						&f.matchStart, &f.matchEnd, &f.matchIndex,
						&f.redactedMatch, &f.rulesVersion,
					); err != nil {
						return fmt.Errorf("scanning pg secret findings: %w", err)
					}
					pgSecretFindings[f.sessionID] = append(pgSecretFindings[f.sessionID], f)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				for id := range pgSecretFindings {
					slices.SortFunc(pgSecretFindings[id], comparePublishedSecretFinding)
				}
				return nil
			},
		},
		pgBatchQuery{
			sql: `SELECT session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained
				FROM commit_links WHERE session_id = ANY($1)`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var l publishedCommitLink
					if err := rows.Scan(
						&l.sessionID, &l.sha, &l.branch, &l.subject, &l.repository,
						&l.origin, &l.messageOrdinal, &l.callIndex, &l.toolUseID,
						&l.committedAt, &l.turnOrdinal, &l.turnText, &l.project, &l.retained,
					); err != nil {
						return fmt.Errorf("scanning pg commit links: %w", err)
					}
					if pgCommitLinks[l.sessionID] == nil {
						pgCommitLinks[l.sessionID] = map[publishedCommitLink]struct{}{}
					}
					pgCommitLinks[l.sessionID][l] = struct{}{}
				}
				return rows.Err()
			},
		},
		pgBatchQuery{
			sql: `SELECT session_id,source_kind,message_ordinal,call_index,event_index,image_index,image_hash,processor,provider,model,revision,text
				FROM image_text WHERE session_id = ANY($1)
				ORDER BY session_id, source_kind COLLATE "C", message_ordinal, call_index, event_index, image_index, processor COLLATE "C"`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var r db.ImageTextRow
					if err := rows.Scan(
						&r.SessionID, &r.SourceKind, &r.MessageOrdinal, &r.CallIndex,
						&r.EventIndex, &r.ImageIndex, &r.ImageHash, &r.Processor,
						&r.Provider, &r.Model, &r.Revision, &r.Text,
					); err != nil {
						return fmt.Errorf("scanning pg image text: %w", err)
					}
					pgImageText[r.SessionID] = append(pgImageText[r.SessionID], r)
				}
				return rows.Err()
			},
		},
		pgBatchQuery{
			sql:  `SELECT session_id, ` + planUsageColumns + ` FROM session_plan_usage WHERE session_id = ANY($1)`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var sessionID string
					p, err := db.ScanSessionPlanUsage(func(dest ...any) error {
						return rows.Scan(append([]any{&sessionID}, dest...)...)
					})
					if err != nil {
						return fmt.Errorf("scanning pg plan usage: %w", err)
					}
					pgPlanUsage[sessionID] = p
				}
				return rows.Err()
			},
		},
		pgBatchQuery{
			sql:  `SELECT session_id, ` + sessionUsageTotalColumns + ` FROM session_usage_totals WHERE session_id = ANY($1)`,
			args: []any{candidateIDs},
			scan: func(rows pgRows) error {
				for rows.Next() {
					var sessionID string
					total, err := usagedb.ScanSessionUsageTotal(func(dest ...any) error {
						return rows.Scan(append([]any{&sessionID}, dest...)...)
					})
					if err != nil {
						return fmt.Errorf("scanning pg session total: %w", err)
					}
					fp, err := usagedb.SessionUsageTotalFingerprint(total)
					if err != nil {
						return fmt.Errorf("fingerprinting pg session total %s: %w", sessionID, err)
					}
					pgSessionTotalFP[sessionID] = fp
				}
				return rows.Err()
			},
		},
	)

	if err := runPGBatchQueries(ctx, conn, tx, queries); err != nil {
		return nil, wrapExistingSessionBatchPGErr(ctx, err)
	}

	eligible := make(map[string]bool, len(candidates))
	eligibleIDs := make([]string, 0, len(candidates))
	for _, sess := range candidates {
		if hasPGExcludedSessionID(pgSessionTombstoneIDs(sess), excluded) {
			continue
		}
		eligible[sess.ID] = true
		eligibleIDs = append(eligibleIDs, sess.ID)
	}
	if len(eligibleIDs) == 0 {
		return nil, nil
	}

	localSecretFindings, err := s.local.SessionSecretFindingsBySession(ctx, eligibleIDs)
	if err != nil {
		return nil, wrapExistingSessionBatchErr(fmt.Errorf("reading local secret findings: %w", err))
	}
	localCommitLinks, err := s.local.SessionCommitLinkRowsBySession(ctx, eligibleIDs)
	if err != nil {
		return nil, wrapExistingSessionBatchErr(fmt.Errorf("reading local commit links: %w", err))
	}
	localImageText, err := s.local.SessionImageTextRowsBySession(ctx, eligibleIDs)
	if err != nil {
		return nil, wrapExistingSessionBatchErr(fmt.Errorf("reading local image text: %w", err))
	}
	localPlanUsageFP, err := s.local.PlanUsageFingerprints(ctx, eligibleIDs)
	if err != nil {
		return nil, wrapExistingSessionBatchErr(fmt.Errorf("reading local plan usage fingerprints: %w", err))
	}
	localSessionTotalFP, err := s.local.SessionUsageTotalFingerprints(ctx, eligibleIDs)
	if err != nil {
		return nil, wrapExistingSessionBatchErr(fmt.Errorf("reading local session total fingerprints: %w", err))
	}

	if s.beforeExistingSessionBatch != nil {
		s.beforeExistingSessionBatch()
	}

	return &existingSessionBatch{
		sync:                 s,
		tx:                   tx,
		exec:                 &pgBatchExecer{conn: conn, batch: &pgx.Batch{}},
		comparisons:          comparisons,
		markerID:             markerID,
		legacyMarkerMachines: legacyMarkerMachines,
		externalParents:      externalParents,
		receivedByPush:       receivedByPush,
		sessionUsageFP:       sessionUsageFP,
		eligible:             eligible,
		pgAliases:            pgAliases,
		pgSecretFindings:     pgSecretFindings,
		pgCommitLinks:        pgCommitLinks,
		pgImageText:          pgImageText,
		pgPlanUsage:          pgPlanUsage,
		pgSessionTotalFP:     pgSessionTotalFP,
		localSecretFindings:  localSecretFindings,
		localCommitLinks:     localCommitLinks,
		localImageText:       localImageText,
		localPlanUsageFP:     localPlanUsageFP,
		localSessionTotalFP:  localSessionTotalFP,
	}, nil
}

// canQueue reports whether sess is an eligible existing session whose local
// transcript and usage events already match PG, so only session metadata (and
// any differing child tables) need to be pipelined.
func (b *existingSessionBatch) canQueue(ctx context.Context, sess db.Session) (ok bool, err error) {
	if b == nil || !b.eligible[sess.ID] {
		return false, nil
	}
	snapshot, err := b.sync.local.BeginMessageSnapshot(ctx)
	if err != nil {
		return false, wrapExistingSessionBatchErr(err)
	}
	defer func() {
		if cerr := snapshot.Close(); cerr != nil {
			err = errors.Join(err, wrapExistingSessionBatchErr(cerr))
		}
	}()
	if b.sync.afterMessageSnapshot != nil {
		b.sync.afterMessageSnapshot()
	}
	_, transcriptChanged, err := pushSuffixBoundary(
		ctx, snapshot, sess.ID, b.comparisons.messageFields(sess.ID),
	)
	if err != nil {
		return false, wrapExistingSessionBatchErr(err)
	}
	if transcriptChanged {
		return false, nil
	}
	usageFP, known := b.sessionUsageFP[sess.ID]
	if !known {
		usageFP, err = localUsageEventPGFingerprint(ctx, snapshot, sess.ID)
		if err != nil {
			return false, wrapExistingSessionBatchErr(err)
		}
	}
	if usageFP != b.comparisons.UsageEventFingerprint[sess.ID] {
		return false, nil
	}
	return true, nil
}

func (b *existingSessionBatch) queue(ctx context.Context, sess db.Session) error {
	imageRows := b.localImageText[sess.ID]
	mirrored := sess
	mirrored.DataVersion = db.MirrorDataVersion(sess.DataVersion, len(imageRows) > 0)
	query, args, err := pgSessionUpsert(mirrored, b.markerID, b.legacyMarkerMachines, pgSessionWriteOptions{
		ExternalParent:     b.externalParents[sess.ID],
		ReceivedByPush:     b.receivedByPush[sess.ID],
		Machine:            b.sync.machine,
		ArchiveID:          b.sync.archiveID,
		DatabaseGeneration: b.sync.databaseGeneration,
		UsageOnly:          false,
		InsertOnly:         false,
	})
	if err != nil {
		return wrapExistingSessionBatchErr(fmt.Errorf("session %s: %w", sess.ID, err))
	}
	write := existingSessionWrite{session: sess, upsert: b.exec.position()}
	if _, err := b.exec.ExecContext(ctx, query, args...); err != nil {
		return wrapExistingSessionBatchErr(fmt.Errorf("session %s: %w", sess.ID, err))
	}

	if !slices.Equal(b.pgAliases[sess.ID], pgSessionAliasIDs(sess)) {
		if err := replacePGSessionAliases(ctx, b.exec, sess); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("session %s: %w", sess.ID, err))
		}
	}

	childChanged := false

	localFindings := b.localSecretFindings[sess.ID]
	if !secretFindingsMatch(b.pgSecretFindings[sess.ID], localFindings) {
		if _, err := b.exec.ExecContext(ctx, `DELETE FROM secret_findings WHERE session_id = $1`, sess.ID); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("secret findings %s: %w", sess.ID, err))
		}
		if len(localFindings) > 0 {
			if err := bulkInsertSecretFindings(ctx, b.exec, sess.ID, localFindings); err != nil {
				return wrapExistingSessionBatchErr(fmt.Errorf("secret findings %s: %w", sess.ID, err))
			}
		}
		childChanged = true
	}

	localLinks := b.localCommitLinks[sess.ID]
	if !commitLinksMatch(b.pgCommitLinks[sess.ID], localLinks) {
		if err := writeCommitLinks(ctx, b.exec, sess.ID, localLinks); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("commit links %s: %w", sess.ID, err))
		}
		childChanged = true
	}

	imageChanged, err := replaceImageText(ctx, b.exec, sess.ID, imageRows, b.pgImageText[sess.ID])
	if err != nil {
		return wrapExistingSessionBatchErr(fmt.Errorf("image text %s: %w", sess.ID, err))
	}
	childChanged = childChanged || imageChanged

	prevFriction, hasFriction := b.comparisons.Friction[sess.ID]
	frictionUnchanged := hasFriction && prevFriction == (pushFrictionComparison{
		Count:        sess.FrictionCount,
		RulesVersion: sess.FrictionRulesVersion,
		Hash:         sess.FrictionHash,
	})
	if !frictionUnchanged {
		if _, err := b.exec.ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = $1`, sess.ID); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("friction findings %s: %w", sess.ID, err))
		}
		frictionRows, err := b.sync.local.SessionFrictionFindings(ctx, sess.ID)
		if err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("friction findings %s: %w", sess.ID, err))
		}
		if len(frictionRows) > 0 {
			if err := insertPGFrictionFindings(ctx, b.exec, sess.ID, frictionRows, true); err != nil {
				return wrapExistingSessionBatchErr(fmt.Errorf("friction findings %s: %w", sess.ID, err))
			}
			childChanged = true
		} else if prevFriction.Count > 0 {
			childChanged = true
		}
	}

	pgPlan := b.pgPlanUsage[sess.ID]
	if pgPlan != nil || b.localPlanUsageFP[sess.ID] != "" {
		localPlan, err := b.sync.local.GetSessionPlanUsage(ctx, sess.ID)
		if err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("plan usage %s: %w", sess.ID, err))
		}
		if !planUsageEqual(pgPlan, localPlan) {
			if _, err := b.exec.ExecContext(ctx, `DELETE FROM session_plan_usage WHERE session_id = $1`, sess.ID); err != nil {
				return wrapExistingSessionBatchErr(fmt.Errorf("plan usage %s: %w", sess.ID, err))
			}
			if localPlan != nil {
				if err := insertPlanUsage(ctx, b.exec, sess.ID, localPlan); err != nil {
					return wrapExistingSessionBatchErr(fmt.Errorf("plan usage %s: %w", sess.ID, err))
				}
			}
			childChanged = true
		}
	}

	if b.pgSessionTotalFP[sess.ID] != b.localSessionTotalFP[sess.ID] {
		localTotal, err := b.sync.local.GetSessionUsageTotal(ctx, sess.ID)
		if err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("session total %s: %w", sess.ID, err))
		}
		if _, err := b.exec.ExecContext(ctx, `DELETE FROM session_usage_totals WHERE session_id = $1`, sess.ID); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("session total %s: %w", sess.ID, err))
		}
		if localTotal != nil {
			if err := insertSessionUsageTotal(ctx, b.exec, sess.ID, localTotal); err != nil {
				return wrapExistingSessionBatchErr(fmt.Errorf("session total %s: %w", sess.ID, err))
			}
		}
		childChanged = true
	}

	if childChanged {
		if _, err := b.exec.ExecContext(ctx, `UPDATE sessions SET updated_at = NOW() WHERE id = $1`, sess.ID); err != nil {
			return wrapExistingSessionBatchErr(fmt.Errorf("bumping updated_at %s: %w", sess.ID, err))
		}
	}

	b.writes = append(b.writes, write)
	return nil
}

func (b *existingSessionBatch) send(ctx context.Context) error {
	if b == nil {
		return nil
	}
	return wrapExistingSessionBatchPGErr(ctx, b.exec.send(ctx))
}

// finish flushes remaining statements and verifies that no exclusion raced in
// and that every 0-row upsert was an unchanged owned row rather than a
// concurrent ownership conflict or deletion.
func (b *existingSessionBatch) finish(ctx context.Context) ([]existingSessionWrite, error) {
	if b == nil || len(b.writes) == 0 {
		return nil, b.send(ctx)
	}
	sessions := make([]db.Session, len(b.writes))
	for i, w := range b.writes {
		sessions[i] = w.session
	}
	excludedQuery, excludedArgs := pgExcludedSessionIDsQuery(
		slices.Values(sessions), b.markerID, b.sync.machine, b.legacyMarkerMachines,
	)
	excludedPos := b.exec.position()
	if _, err := b.exec.ExecContext(ctx, excludedQuery, excludedArgs...); err != nil {
		return nil, wrapExistingSessionBatchErr(err)
	}
	if err := b.send(ctx); err != nil {
		return nil, err
	}
	if b.exec.tags[excludedPos].RowsAffected() != 0 {
		return nil, wrapExistingSessionBatchErr(errors.New("an exclusion applies to a batched existing session"))
	}

	var zeroAffected []existingSessionWrite
	for _, w := range b.writes {
		if b.exec.tags[w.upsert].RowsAffected() == 0 {
			zeroAffected = append(zeroAffected, w)
		}
	}
	if len(zeroAffected) > 0 {
		ids := make([]string, len(zeroAffected))
		for i, w := range zeroAffected {
			ids[i] = w.session.ID
		}
		rows, err := b.tx.QueryContext(ctx,
			`SELECT id, machine, owner_marker FROM sessions WHERE id = ANY($1)`, ids,
		)
		if err != nil {
			return nil, wrapExistingSessionBatchPGErr(ctx, fmt.Errorf("re-checking ownership after batched existing upsert: %w", err))
		}
		defer rows.Close()
		currentOwners := make(map[string]pushSessionOwner, len(ids))
		for rows.Next() {
			var id string
			var machine, ownerMarker sql.NullString
			if err := rows.Scan(&id, &machine, &ownerMarker); err != nil {
				return nil, wrapExistingSessionBatchPGErr(ctx, fmt.Errorf("scanning ownership after batched existing upsert: %w", err))
			}
			currentOwners[id] = pushSessionOwner{
				Machine:     machine.String,
				OwnerMarker: ownerMarker.String,
			}
		}
		if err := rows.Err(); err != nil {
			return nil, wrapExistingSessionBatchPGErr(ctx, err)
		}
		for _, w := range zeroAffected {
			owner, ok := currentOwners[w.session.ID]
			if !ok {
				return nil, wrapExistingSessionBatchErr(fmt.Errorf("existing session %s vanished during batched upsert", w.session.ID))
			}
			pushedMachine := db.MirroredSessionMachine(w.session, b.sync.machine)
			if !sameSessionOwner(owner.OwnerMarker, owner.Machine, b.markerID, pushedMachine, b.legacyMarkerMachines) {
				return nil, wrapExistingSessionBatchErr(fmt.Errorf("existing session %s ownership changed during batched upsert", w.session.ID))
			}
		}
	}
	return b.writes, nil
}
