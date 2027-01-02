package frictiondb

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/friction"
)

// Friction list paging defaults. The API clamps to the same bounds.
const (
	DefaultFrictionListLimit = 100
	MaxFrictionListLimit     = 1000
)

// FrictionReader reads stored Friction Log digests, findings and patterns.
// The SQLite archive and the PostgreSQL store implement it; mirrors that do
// not store friction tables do not.
type FrictionReader interface {
	GetFrictionDigest(ctx context.Context, date string) (*FrictionDigest, error)
	LatestFrictionDigestDate(ctx context.Context) (string, error)
	ListFrictionDigests(ctx context.Context, from, to string) ([]FrictionDigest, error)
	ListFrictionFindings(ctx context.Context, f FrictionFindingFilter) ([]db.FrictionFinding, string, error)
	ListFrictionPatterns(ctx context.Context, f FrictionPatternFilter) ([]FrictionPattern, string, error)
}

// FrictionPattern is one local recurrence row from friction_patterns.
type FrictionPattern struct {
	Fingerprint     string `json:"fingerprint"`
	Kind            string `json:"kind"`
	Title           string `json:"title"`
	FirstSeenDate   string `json:"first_seen_date"`
	LastSeenDate    string `json:"last_seen_date"`
	OccurrenceCount int    `json:"occurrence_count"`
	SessionCount    int    `json:"session_count"`
	LastSubjectID   string `json:"last_subject_id"`
	LastOrdinal     *int   `json:"last_ordinal"`
	// Issue is the linked Kata issue, or nil.
	Issue *FrictionIssueLink `json:"issue,omitempty"`
	// Filing is why automatic filing has not linked the pattern, or nil.
	Filing *FrictionFilingState `json:"filing,omitempty"`
	// SourceFinding holds the latest matching finding when available so
	// Masked() can redact pre-v12 pattern titles before the 80-rune cut.
	SourceFinding *db.FrictionFinding `json:"-"`
}

// Masked returns the pattern with detected secrets in its title masked. When
// SourceFinding is populated, masking runs on the finding's full text before
// the 80-rune title cut so a secret straddling that boundary in a pre-v12
// pattern row is not leaked.
func (p FrictionPattern) Masked() FrictionPattern {
	if p.SourceFinding != nil {
		f := *p.SourceFinding
		if f.Text != "" || f.Label != "" {
			p.Title = f.Masked().Title
			return p
		}
	}
	p.Title = friction.RedactTitle(p.Title)
	return p
}

// FrictionFindingFilter narrows ListFrictionFindings. Date selects the
// sessions recorded in that digest's membership (friction_digest_sessions).
type FrictionFindingFilter struct {
	Date        string
	Kind        string
	SessionID   string
	Fingerprint string
	Limit       int
	Cursor      string
}

// FrictionPatternFilter narrows ListFrictionPatterns. Since keeps patterns
// whose last_seen_date is on or after the given date. A non-nil Fingerprints
// keeps only those patterns; callers keep it within MaxFrictionFingerprints.
type FrictionPatternFilter struct {
	Kind         string
	Since        string
	Fingerprints []string
	// FilingState keeps patterns in this automatic filing state.
	FilingState string
	// MinSessions keeps patterns seen in at least this many sessions.
	MinSessions int
	Limit       int
	Cursor      string
}

// MaxFrictionFingerprints bounds one fingerprint filter, keeping SQLite and
// PostgreSQL bind parameters small.
const MaxFrictionFingerprints = 500

// NormalizeFrictionLimit maps an unset or out-of-range page size to the default.
func NormalizeFrictionLimit(n int) int {
	if n <= 0 || n > MaxFrictionListLimit {
		return DefaultFrictionListLimit
	}
	return n
}

// DecodeFrictionCursor parses the opaque offset cursor used by friction lists.
func DecodeFrictionCursor(c string) (int, error) {
	if c == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(c)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: friction cursor %q", listingdb.ErrInvalidCursor, c)
	}
	return n, nil
}

// EncodeFrictionCursor returns the cursor for offset, or "" at the start.
func EncodeFrictionCursor(offset int) string {
	if offset <= 0 {
		return ""
	}
	return strconv.Itoa(offset)
}

func parseFrictionTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing friction timestamp %q: %w", s, err)
	}
	return t, nil
}

func nullIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	return new(int(v.Int64))
}

// ListFrictionFindings returns stored findings for live sessions.
func (store *Friction) ListFrictionFindings(
	ctx context.Context, f FrictionFindingFilter,
) ([]db.FrictionFinding, string, error) {
	limit := NormalizeFrictionLimit(f.Limit)
	offset, err := DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	preds := []string{"s.deleted_at IS NULL"}
	var args []any
	add := func(p string, v any) { preds = append(preds, p); args = append(args, v) }
	if f.Date != "" {
		add(`ff.session_id IN (SELECT subject_id FROM friction_digest_sessions
			WHERE date = ? AND subject_kind = 'session')`, f.Date)
	}
	if f.Kind != "" {
		add("ff.kind = ?", f.Kind)
	}
	if f.SessionID != "" {
		add("ff.session_id = ?", f.SessionID)
	}
	if f.Fingerprint != "" {
		add("ff.fingerprint = ?", f.Fingerprint)
	}
	var (
		staleSet        map[int64]bool
		droppedSessions map[string]bool
	)
	if store.ReadOnly() {
		staleIDs, _, staleErr := db.StaleUnverifiedSQLiteFindings(ctx, store.Reader(), store.ArchiveContent(), f.SessionID)
		if staleErr != nil {
			return nil, "", staleErr
		}
		if len(staleIDs) > 0 && len(staleIDs) <= db.MaxSQLVars-16 {
			ph := strings.TrimSuffix(strings.Repeat("?,", len(staleIDs)), ",")
			preds = append(preds, "ff.id NOT IN ("+ph+")")
			for _, id := range staleIDs {
				args = append(args, id)
			}
		} else if len(staleIDs) > 0 {
			staleSet = make(map[int64]bool, len(staleIDs))
			for _, id := range staleIDs {
				staleSet[id] = true
			}
		}
		if f.Date != "" {
			staleAllowed, staleAllowedErr := db.StaleSQLiteDigestSignalSignatures(ctx, store.Reader(), nil, store.ArchiveContent())
			if staleAllowedErr != nil {
				return nil, "", staleAllowedErr
			}
			if len(staleAllowed) > 0 {
				var rawSnap string
				err := store.Reader().QueryRowContext(ctx,
					`SELECT snapshot_json FROM friction_digests WHERE date = ?`, f.Date,
				).Scan(&rawSnap)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, "", fmt.Errorf("reading friction digest %s for finding date filter: %w", f.Date, err)
				}
				if trimmed := strings.TrimSpace(rawSnap); trimmed != "" && trimmed != "{}" {
					snap, err := friction.DecodeStoredSnapshot([]byte(rawSnap))
					if err != nil {
						return nil, "", fmt.Errorf("decoding friction digest %s for finding date filter: %w", f.Date, err)
					}
					dropped := friction.DroppedStaleMemberIDs(snap, staleAllowed)
					if len(dropped) > 0 && len(dropped)+len(args) <= db.MaxSQLVars-16 {
						ph := strings.TrimSuffix(strings.Repeat("?,", len(dropped)), ",")
						preds = append(preds, "ff.session_id NOT IN ("+ph+")")
						for _, sid := range dropped {
							args = append(args, sid)
						}
					} else if len(dropped) > 0 {
						droppedSessions = make(map[string]bool, len(dropped))
						for _, sid := range dropped {
							droppedSessions[sid] = true
						}
					}
				}
			}
		}
	}
	retryCols, retryJoin := FrictionRetrySQL(true)
	pageLimit := "LIMIT ? OFFSET ?"
	if len(staleSet) > 0 || len(droppedSessions) > 0 {
		pageLimit = ""
	}
	query := `WITH page AS (
			SELECT ff.*, s.agent,
				(s.friction_rules_version <> '' AND s.friction_rules_version = ff.rules_version) AS finding_current
			FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
			WHERE ` + strings.Join(preds, " AND ") + `
			ORDER BY ff.session_id, ff.seq, ff.id ` + pageLimit + `
		)
		SELECT ff.id, ff.session_id, ff.kind, ff.detector, ff.message_ordinal,
			ff.call_index, ff.tool_name, ff.label, ff.text, ff.evidence,
			ff.title, ff.fingerprint, ff.occurred_at, ff.seq, ff.rules_version, ` + retryCols + `
		FROM page ff ` + retryJoin + `
		ORDER BY ff.session_id, ff.seq, ff.id`
	if len(staleSet) == 0 && len(droppedSessions) == 0 {
		args = append(args, limit+1, offset)
	}
	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction findings: %w", err)
	}
	defer rows.Close()
	out := make([]db.FrictionFinding, 0, limit+1)
	skipped := 0
	inMemoryFilter := len(staleSet) > 0 || len(droppedSessions) > 0
	for rows.Next() {
		var (
			rowID                    int64
			r                        db.FrictionFinding
			ordinal, callIndex       sql.NullInt64
			retryOrdinal, retryIndex sql.NullInt64
			occurred                 sql.NullString
		)
		if err := rows.Scan(&rowID, &r.SessionID, &r.Kind, &r.Detector, &ordinal,
			&callIndex, &r.ToolName, &r.Label, &r.Text, &r.Evidence,
			&r.Title, &r.Fingerprint, &occurred, &r.Seq, &r.RulesVersion, &retryOrdinal, &retryIndex); err != nil {
			return nil, "", fmt.Errorf("scanning friction finding: %w", err)
		}
		if staleSet[rowID] || droppedSessions[r.SessionID] {
			continue
		}
		if inMemoryFilter && skipped < offset {
			skipped++
			continue
		}
		r.MessageOrdinal = nullIntPtr(ordinal)
		r.CallIndex = nullIntPtr(callIndex)
		r.Retry = FrictionRetryPosition(retryOrdinal, retryIndex)
		if occurred.Valid && occurred.String != "" {
			ts, err := parseFrictionTime(occurred.String)
			if err != nil {
				return nil, "", err
			}
			r.OccurredAt = &ts
		}
		out = append(out, r)
		if inMemoryFilter && len(out) > limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction findings: %w", err)
	}
	if len(out) > limit {
		return out[:limit], EncodeFrictionCursor(offset + limit), nil
	}
	return out, "", nil
}

// ListFrictionDigests returns digest metadata, newest first, without the
// snapshot, summary and Markdown blobs.
func (store *Friction) ListFrictionDigests(
	ctx context.Context, from, to string,
) ([]FrictionDigest, error) {
	var preds []string
	var args []any
	if from != "" {
		preds = append(preds, "date >= ?")
		args = append(args, from)
	}
	if to != "" {
		preds = append(preds, "date <= ?")
		args = append(args, to)
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT date, timezone, rules_version, built_at, revision,
			sessions_scanned, markdown_sha256, run_id
		FROM friction_digests `+where+`
		ORDER BY date DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	defer rows.Close()
	out := []FrictionDigest{}
	for rows.Next() {
		var (
			d     FrictionDigest
			built string
		)
		if err := rows.Scan(&d.Date, &d.Timezone, &d.RulesVersion, &built,
			&d.Revision, &d.SessionsScanned, &d.MarkdownSHA256, &d.RunID); err != nil {
			return nil, fmt.Errorf("scanning friction digest: %w", err)
		}
		if d.BuiltAt, err = parseFrictionTime(built); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	if store.ReadOnly() && len(out) > 0 {
		staleAllowed, err := db.StaleSQLiteDigestSignalSignatures(ctx, store.Reader(), nil, store.ArchiveContent())
		if err != nil {
			return nil, err
		}
		dates := make([]string, len(out))
		for i, d := range out {
			dates[i] = d.Date
		}
		liveByDate := map[string]map[string]bool{}
		dirtyDates := map[string]bool{}
		for chunk := range slices.Chunk(dates, db.MaxSQLVars) {
			if err := func() error {
				args := make([]any, len(chunk))
				for i, date := range chunk {
					args[i] = date
				}
				ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
				liveRows, err := store.Reader().QueryContext(ctx, `
					SELECT ds.date, ds.subject_id,
					       (s.id IS NOT NULL AND s.deleted_at IS NULL) AS live
					FROM friction_digest_sessions ds
					LEFT JOIN sessions s ON s.id = ds.subject_id
					WHERE ds.date IN (`+ph+`) AND ds.subject_kind = 'session'`, args...)
				if err != nil {
					return fmt.Errorf("checking live friction digest counts: %w", err)
				}
				defer liveRows.Close()
				for liveRows.Next() {
					var (
						date, id string
						live     bool
					)
					if err := liveRows.Scan(&date, &id, &live); err != nil {
						return err
					}
					if live {
						if liveByDate[date] == nil {
							liveByDate[date] = map[string]bool{}
						}
						liveByDate[date][id] = true
						if _, isStale := staleAllowed[id]; isStale {
							dirtyDates[date] = true
						}
					} else {
						dirtyDates[date] = true
					}
				}
				return liveRows.Err()
			}(); err != nil {
				return nil, err
			}
		}
		if len(dirtyDates) > 0 {
			scannedByDate := map[string]int{}
			dirtyList := slices.Sorted(maps.Keys(dirtyDates))
			for chunk := range slices.Chunk(dirtyList, db.MaxSQLVars) {
				if err := func() error {
					args := make([]any, len(chunk))
					for i, date := range chunk {
						args[i] = date
					}
					ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
					snapRows, err := store.Reader().QueryContext(ctx,
						`SELECT date, snapshot_json FROM friction_digests WHERE date IN (`+ph+`)`, args...)
					if err != nil {
						return fmt.Errorf("checking skipped friction digest sessions: %w", err)
					}
					defer snapRows.Close()
					for snapRows.Next() {
						var date, rawSnap string
						if err := snapRows.Scan(&date, &rawSnap); err != nil {
							return err
						}
						trimmed := strings.TrimSpace(rawSnap)
						if trimmed == "" || trimmed == "{}" {
							scannedByDate[date] = len(liveByDate[date])
							continue
						}
						snap, err := friction.DecodeStoredSnapshot([]byte(rawSnap))
						if err != nil {
							return fmt.Errorf("decoding friction digest sessions for %s: %w", date, err)
						}
						liveSet := liveByDate[date]
						rebuilt, _ := friction.SanitizeSnapshotForReadOnly(
							snap, liveSet, true,
							func(id string) bool { return liveSet[id] },
							func(string) bool { return false },
							staleAllowed,
						)
						scannedByDate[date] = rebuilt.SessionsScanned
					}
					return snapRows.Err()
				}(); err != nil {
					return nil, err
				}
			}
			for i := range out {
				if !dirtyDates[out[i].Date] {
					continue
				}
				if scanned, ok := scannedByDate[out[i].Date]; ok && scanned < out[i].SessionsScanned {
					out[i].SessionsScanned = scanned
				}
			}
		}
	}
	return out, nil
}

// ListFrictionPatterns returns local recurrence rows ranked by occurrences.
func (store *Friction) ListFrictionPatterns(
	ctx context.Context, f FrictionPatternFilter,
) ([]FrictionPattern, string, error) {
	limit := NormalizeFrictionLimit(f.Limit)
	offset, err := DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	if store.ReadOnly() {
		dirty, err := store.hasDirtyFrictionPatternsReadOnly(ctx)
		if err != nil {
			return nil, "", err
		}
		if dirty {
			return store.listFrictionPatternsReadOnly(ctx, f, offset, limit)
		}
	}
	var preds []string
	var args []any
	if f.Kind != "" {
		preds = append(preds, "p.kind = ?")
		args = append(args, f.Kind)
	}
	if f.Since != "" {
		preds = append(preds, "p.last_seen_date >= ?")
		args = append(args, f.Since)
	}
	if f.FilingState != "" {
		preds = append(preds, "f.state = ?")
		args = append(args, f.FilingState)
	}
	if f.MinSessions > 0 {
		preds = append(preds, "p.session_count >= ?")
		args = append(args, f.MinSessions)
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []FrictionPattern{}, "", nil
		}
		preds = append(preds, "p.fingerprint IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Fingerprints)), ",")+")")
		for _, fp := range f.Fingerprints {
			args = append(args, fp)
		}
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	args = append(args, limit+1, offset)
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+frictionIssueColumns+`
		FROM friction_patterns p `+frictionIssueJoins+` `+where+`
		ORDER BY p.occurrence_count DESC, p.last_seen_date DESC, p.fingerprint ASC
		LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	out := make([]FrictionPattern, 0, limit+1)
	for rows.Next() {
		var (
			p       FrictionPattern
			ordinal sql.NullInt64
			issue   frictionIssueScan
		)
		if err := rows.Scan(append([]any{
			&p.Fingerprint, &p.Kind, &p.Title, &p.FirstSeenDate,
			&p.LastSeenDate, &p.OccurrenceCount, &p.SessionCount,
			&p.LastSubjectID, &ordinal,
		}, issue.targets()...)...); err != nil {
			return nil, "", fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = nullIntPtr(ordinal)
		if p.Issue, err = issue.link(p.Fingerprint); err != nil {
			return nil, "", err
		}
		if p.Filing, err = issue.filing(p.Fingerprint); err != nil {
			return nil, "", err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = EncodeFrictionCursor(offset + limit)
	}
	if err := store.attachPatternSources(ctx, out); err != nil {
		return nil, "", err
	}
	return out, nextCursor, nil
}

// attachPatternSources loads one matching finding's full text/label per
// pattern from friction_findings (indexed by session_id via last_subject_id)
// so Masked() can redact pre-v12 titles whose secret straddles the 80-rune cut.
func (store *Friction) attachPatternSources(ctx context.Context, patterns []FrictionPattern) error {
	if len(patterns) == 0 {
		return nil
	}
	sessionIDs, byFP := PatternSourceLookup(patterns)
	if len(sessionIDs) == 0 {
		return nil
	}
	for chunk := range slices.Chunk(sessionIDs, MaxFrictionFingerprints) {
		if err := store.attachPatternSourceChunk(ctx, chunk, patterns, byFP); err != nil {
			return err
		}
	}
	return nil
}

// PatternSourceLookup builds the session list and fingerprint index used by
// SQLite and PostgreSQL to attach source findings to friction patterns.
func PatternSourceLookup(patterns []FrictionPattern) (sessionIDs []string, byFP map[string][]int) {
	sessionIDs = make([]string, 0, len(patterns))
	seenSess := make(map[string]bool, len(patterns))
	byFP = make(map[string][]int, len(patterns))
	for i, p := range patterns {
		if p.LastSubjectID == "" {
			continue
		}
		byFP[p.Fingerprint] = append(byFP[p.Fingerprint], i)
		if !seenSess[p.LastSubjectID] {
			seenSess[p.LastSubjectID] = true
			sessionIDs = append(sessionIDs, p.LastSubjectID)
		}
	}
	return sessionIDs, byFP
}

// AttachPatternSources pairs each pattern with the latest finding from its
// last_subject_id that shares its exact fingerprint. Fingerprints always hash
// the unmasked title, so pre-v12 and v12 findings match directly without
// prefix guessing or cross-pattern substitution.
func AttachPatternSources(patterns []FrictionPattern, findings []db.FrictionFinding, byFP map[string][]int) {
	for i := range findings {
		f := &findings[i]
		for _, idx := range byFP[f.Fingerprint] {
			if patterns[idx].SourceFinding == nil && patterns[idx].LastSubjectID == f.SessionID {
				copied := *f
				patterns[idx].SourceFinding = &copied
			}
		}
	}
}

func (store *Friction) attachPatternSourceChunk(
	ctx context.Context,
	sessionIDs []string,
	patterns []FrictionPattern,
	byFP map[string][]int,
) error {
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		args[i] = id
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT session_id, kind, tool_name, label, text, title, fingerprint
		FROM friction_findings
		WHERE session_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(sessionIDs)), ",")+`)
		ORDER BY id DESC`, args...)
	if err != nil {
		return fmt.Errorf("loading friction pattern sources: %w", err)
	}
	defer rows.Close()
	var findings []db.FrictionFinding
	for rows.Next() {
		var f db.FrictionFinding
		if err := rows.Scan(&f.SessionID, &f.Kind, &f.ToolName, &f.Label, &f.Text, &f.Title, &f.Fingerprint); err != nil {
			return fmt.Errorf("scanning friction pattern source: %w", err)
		}
		findings = append(findings, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	AttachPatternSources(patterns, findings, byFP)
	return nil
}

func (store *Friction) hasDirtyFrictionPatternsReadOnly(ctx context.Context) (bool, error) {
	var hasDigests bool
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM friction_digests)`,
	).Scan(&hasDigests); err != nil {
		return false, fmt.Errorf("checking friction digests for read-only patterns: %w", err)
	}
	if !hasDigests {
		return false, nil
	}
	var dirty bool
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM friction_digest_sessions ds
			LEFT JOIN sessions s ON s.id = ds.subject_id
			WHERE ds.subject_kind = 'session'
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
		) OR EXISTS (
			SELECT 1 FROM friction_patterns p
			LEFT JOIN sessions s ON s.id = p.last_subject_id
			WHERE p.kind <> 'diagnostic' AND p.last_subject_id <> ''
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
		) OR EXISTS (
			SELECT 1 FROM friction_digests
			WHERE snapshot_json <> '' AND snapshot_json <> '{}'
			  AND snapshot_json NOT LIKE '%"counted"%'
		)`).Scan(&dirty); err != nil {
		return false, fmt.Errorf("checking dirty friction patterns: %w", err)
	}
	if dirty {
		return true, nil
	}
	staleSignals, err := db.StaleSQLiteDigestSignalSignatures(ctx, store.Reader(), nil, store.ArchiveContent())
	if err != nil {
		return false, err
	}
	return len(staleSignals) > 0, nil
}

func (store *Friction) listFrictionPatternsReadOnly(
	ctx context.Context, f FrictionPatternFilter, offset, limit int,
) ([]FrictionPattern, string, error) {
	var preds []string
	var args []any
	if f.Kind != "" {
		preds = append(preds, "p.kind = ?")
		args = append(args, f.Kind)
	}
	if f.FilingState != "" {
		preds = append(preds, "f.state = ?")
		args = append(args, f.FilingState)
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []FrictionPattern{}, "", nil
		}
		preds = append(preds, "p.fingerprint IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Fingerprints)), ",")+")")
		for _, fp := range f.Fingerprints {
			args = append(args, fp)
		}
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+frictionIssueColumns+`
		FROM friction_patterns p `+frictionIssueJoins+` `+where, args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	var candidates []FrictionPattern
	for rows.Next() {
		var (
			p       FrictionPattern
			ordinal sql.NullInt64
			issue   frictionIssueScan
		)
		if err := rows.Scan(append([]any{
			&p.Fingerprint, &p.Kind, &p.Title, &p.FirstSeenDate,
			&p.LastSeenDate, &p.OccurrenceCount, &p.SessionCount,
			&p.LastSubjectID, &ordinal,
		}, issue.targets()...)...); err != nil {
			return nil, "", fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = nullIntPtr(ordinal)
		if p.Issue, err = issue.link(p.Fingerprint); err != nil {
			return nil, "", err
		}
		if p.Filing, err = issue.filing(p.Fingerprint); err != nil {
			return nil, "", err
		}
		candidates = append(candidates, p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	if len(candidates) == 0 {
		return []FrictionPattern{}, "", nil
	}

	snapRows, err := store.Reader().QueryContext(ctx, `SELECT date, snapshot_json FROM friction_digests`)
	if err != nil {
		return nil, "", fmt.Errorf("loading friction digests for read-only patterns: %w", err)
	}
	defer snapRows.Close()
	snapshots := map[string]friction.StoredSnapshot{}
	referenced := map[string]bool{}
	for snapRows.Next() {
		var date, raw string
		if err := snapRows.Scan(&date, &raw); err != nil {
			return nil, "", err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(raw))
		if err != nil {
			return nil, "", fmt.Errorf("decoding friction digest %s: %w", date, err)
		}
		snapshots[date] = snap
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sig.SubjectID != "" {
				referenced[sig.SubjectID] = true
			}
		}
	}
	if err := snapRows.Err(); err != nil {
		return nil, "", err
	}
	if err := snapRows.Close(); err != nil {
		return nil, "", err
	}
	liveSessions, err := store.liveSessionIDsReadOnly(ctx, slices.Sorted(maps.Keys(referenced)))
	if err != nil {
		return nil, "", fmt.Errorf("checking live sessions for read-only patterns: %w", err)
	}
	digestSigs := map[string]map[friction.FindingSignature]int{}
	for _, snap := range snapshots {
		friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(sid string) bool {
			return liveSessions[sid]
		})
	}
	if len(digestSigs) > 0 {
		currentSigs, err := db.LoadSQLiteFindingSignatures(ctx, store.Reader(), slices.Sorted(maps.Keys(digestSigs)), store.ArchiveContent())
		if err != nil {
			return nil, "", fmt.Errorf("checking friction signal freshness for read-only patterns: %w", err)
		}
		if staleIDs := friction.StaleSignalSessionIDs(digestSigs, currentSigs); len(staleIDs) > 0 {
			staleAllowed := make(map[string]map[friction.FindingSignature]int, len(staleIDs))
			for _, staleID := range staleIDs {
				staleAllowed[staleID] = currentSigs[staleID]
			}
			for date, snap := range snapshots {
				rebuilt, dirty := friction.SanitizeSnapshotForReadOnly(
					snap, liveSessions, false,
					func(id string) bool { return liveSessions[id] },
					func(string) bool { return false },
					staleAllowed,
				)
				if dirty {
					snapshots[date] = rebuilt
				}
			}
		}
	}
	paged, nextCursor := FilterRecomputedPatterns(candidates, snapshots, liveSessions, f, offset, limit)
	if err := store.attachPatternSources(ctx, paged); err != nil {
		return nil, "", err
	}
	return paged, nextCursor, nil
}

// FilterRecomputedPatterns recomputes non-diagnostic pattern recurrence rows
// strictly from live session signals in snapshots, re-applies Since and
// MinSessions filters, sorts in canonical order, and paginates.
func FilterRecomputedPatterns(
	candidates []FrictionPattern,
	snapshots map[string]friction.StoredSnapshot,
	liveSessions map[string]bool,
	f FrictionPatternFilter,
	offset, limit int,
) ([]FrictionPattern, string) {
	diagnosticFPs := map[string]bool{}
	dates := make([]string, 0, len(snapshots))
	for date, snap := range snapshots {
		dates = append(dates, date)
		for _, sig := range snap.Signals {
			if sig.SubjectKind == friction.SubjectDiagnostic {
				diagnosticFPs[sig.Fingerprint()] = true
			}
		}
	}
	want := make(map[string]bool, len(candidates))
	checked := make(map[string]bool, len(candidates))
	for _, p := range candidates {
		if p.Kind == friction.SubjectDiagnostic || diagnosticFPs[p.Fingerprint] {
			continue
		}
		hasDigest := false
		for _, d := range dates {
			if d >= p.FirstSeenDate && d <= p.LastSeenDate {
				hasDigest = true
				break
			}
		}
		if hasDigest {
			want[p.Fingerprint] = true
			checked[p.Fingerprint] = true
		}
	}
	recomputed := friction.RecomputePatternsFromSnapshots(snapshots, want, liveSessions)
	filtered := make([]FrictionPattern, 0, len(candidates))
	for _, p := range candidates {
		if checked[p.Fingerprint] {
			rec, ok := recomputed[p.Fingerprint]
			if !ok || rec.SessionCount == 0 {
				continue
			}
			p.Kind = rec.Kind
			p.Title = rec.Title
			p.FirstSeenDate = rec.FirstSeenDate
			p.LastSeenDate = rec.LastSeenDate
			p.OccurrenceCount = rec.OccurrenceCount
			p.SessionCount = rec.SessionCount
			p.LastSubjectID = rec.LastSubjectID
			p.LastOrdinal = rec.LastOrdinal
		}
		if f.Since != "" && p.LastSeenDate < f.Since {
			continue
		}
		if f.MinSessions > 0 && p.SessionCount < f.MinSessions {
			continue
		}
		filtered = append(filtered, p)
	}
	slices.SortFunc(filtered, func(a, b FrictionPattern) int {
		if c := cmp.Compare(b.OccurrenceCount, a.OccurrenceCount); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LastSeenDate, a.LastSeenDate); c != 0 {
			return c
		}
		return cmp.Compare(a.Fingerprint, b.Fingerprint)
	})
	if offset >= len(filtered) {
		return []FrictionPattern{}, ""
	}
	paged := filtered[offset:]
	if len(paged) > limit {
		return paged[:limit], EncodeFrictionCursor(offset + limit)
	}
	return paged, ""
}

var _ FrictionReader = (*Friction)(nil)
