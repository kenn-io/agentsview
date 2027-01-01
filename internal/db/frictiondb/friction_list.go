package frictiondb

import (
	"cmp"
	"context"
	"database/sql"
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
	LiveSessionIDs(ctx context.Context, ids []string) (map[string]bool, error)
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
	// IncludeNonLive returns raw stored friction_patterns rows without
	// live-session recomputation. Reserved for internal digest rebuild
	// accounting so trashed sessions already counted remain tracked.
	IncludeNonLive bool
	Limit          int
	Cursor         string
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
	retryCols, retryJoin := FrictionRetrySQL(true)
	query := `WITH page AS (
			SELECT ff.*, s.agent,
				(s.friction_rules_version <> '' AND s.friction_rules_version = ff.rules_version) AS finding_current
			FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
			WHERE ` + strings.Join(preds, " AND ") + `
			ORDER BY ff.session_id, ff.seq, ff.id LIMIT ? OFFSET ?
		)
		SELECT ff.session_id, ff.kind, ff.detector, ff.message_ordinal,
			ff.call_index, ff.tool_name, ff.label, ff.text, ff.evidence,
			ff.title, ff.fingerprint, ff.occurred_at, ff.seq, ff.rules_version, ` + retryCols + `
		FROM page ff ` + retryJoin + `
		ORDER BY ff.session_id, ff.seq, ff.id`
	args = append(args, limit+1, offset)
	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction findings: %w", err)
	}
	defer rows.Close()
	out := make([]db.FrictionFinding, 0, limit+1)
	for rows.Next() {
		var (
			r                        db.FrictionFinding
			ordinal, callIndex       sql.NullInt64
			retryOrdinal, retryIndex sql.NullInt64
			occurred                 sql.NullString
		)
		if err := rows.Scan(&r.SessionID, &r.Kind, &r.Detector, &ordinal,
			&callIndex, &r.ToolName, &r.Label, &r.Text, &r.Evidence,
			&r.Title, &r.Fingerprint, &occurred, &r.Seq, &r.RulesVersion, &retryOrdinal, &retryIndex); err != nil {
			return nil, "", fmt.Errorf("scanning friction finding: %w", err)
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
	rows, err := store.listFrictionDigestRows(ctx, from, to)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return rows, nil
	}
	nonLiveByDate, err := store.nonLiveDigestedSessions(ctx)
	if err != nil {
		return nil, err
	}
	if err := AdjustLiveDigestCounts(ctx, store, rows, nonLiveByDate); err != nil {
		return nil, err
	}
	return rows, nil
}

func (store *Friction) listFrictionDigestRows(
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
	return out, nil
}

// ListFrictionPatterns returns local recurrence rows ranked by occurrences.
// When any digested session has been trashed or deleted, or a pattern's
// last_subject_id is no longer live, affected patterns are recomputed strictly
// from frozen digest snapshots before applying Since, MinSessions, ordering,
// and paging.
func (store *Friction) ListFrictionPatterns(
	ctx context.Context, f FrictionPatternFilter,
) ([]FrictionPattern, string, error) {
	limit := NormalizeFrictionLimit(f.Limit)
	offset, err := DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	var basePreds []string
	var baseArgs []any
	if f.Kind != "" {
		basePreds = append(basePreds, "p.kind = ?")
		baseArgs = append(baseArgs, f.Kind)
	}
	if f.FilingState != "" {
		basePreds = append(basePreds, "f.state = ?")
		baseArgs = append(baseArgs, f.FilingState)
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []FrictionPattern{}, "", nil
		}
		basePreds = append(basePreds, "p.fingerprint IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Fingerprints)), ",")+")")
		for _, fp := range f.Fingerprints {
			baseArgs = append(baseArgs, fp)
		}
	}

	var (
		nonLiveByDate map[string]map[string]bool
		nonLiveLast   map[string]bool
	)
	if !f.IncludeNonLive {
		nonLiveByDate, err = store.nonLiveDigestedSessions(ctx)
		if err != nil {
			return nil, "", err
		}
		nonLiveLast, err = store.nonLivePatternLastSubjects(ctx, basePreds, baseArgs)
		if err != nil {
			return nil, "", err
		}
	}

	if len(nonLiveByDate) == 0 && len(nonLiveLast) == 0 {
		preds := slices.Clone(basePreds)
		args := slices.Clone(baseArgs)
		if f.Since != "" {
			preds = append(preds, "p.last_seen_date >= ?")
			args = append(args, f.Since)
		}
		if f.MinSessions > 0 {
			preds = append(preds, "p.session_count >= ?")
			args = append(args, f.MinSessions)
		}
		where := ""
		if len(preds) > 0 {
			where = "WHERE " + strings.Join(preds, " AND ")
		}
		args = append(args, limit+1, offset)
		out, err := store.queryFrictionPatterns(ctx, `
			SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
				p.last_seen_date, p.occurrence_count, p.session_count,
				p.last_subject_id, p.last_ordinal, `+frictionIssueColumns+`
			FROM friction_patterns p `+frictionIssueJoins+` `+where+`
			ORDER BY p.occurrence_count DESC, p.last_seen_date DESC, p.fingerprint ASC
			LIMIT ? OFFSET ?`, args...)
		if err != nil {
			return nil, "", err
		}
		if len(out) > limit {
			return out[:limit], EncodeFrictionCursor(offset + limit), nil
		}
		return out, "", nil
	}

	where := ""
	if len(basePreds) > 0 {
		where = "WHERE " + strings.Join(basePreds, " AND ")
	}
	all, err := store.queryFrictionPatterns(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+frictionIssueColumns+`
		FROM friction_patterns p `+frictionIssueJoins+` `+where, baseArgs...)
	if err != nil {
		return nil, "", err
	}
	return RecomputeNonLivePatterns(ctx, store, all, nonLiveByDate, nonLiveLast, f, limit, offset)
}

func (store *Friction) nonLiveDigestedSessions(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT ds.date, ds.subject_id
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.subject_kind = 'session'
		  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)`)
	if err != nil {
		return nil, fmt.Errorf("checking non-live digested friction sessions: %w", err)
	}
	defer rows.Close()
	byDate := map[string]map[string]bool{}
	for rows.Next() {
		var date, id string
		if err := rows.Scan(&date, &id); err != nil {
			return nil, fmt.Errorf("scanning non-live digested friction session: %w", err)
		}
		if byDate[date] == nil {
			byDate[date] = map[string]bool{}
		}
		byDate[date][id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking non-live digested friction sessions: %w", err)
	}
	return byDate, nil
}

func (store *Friction) nonLivePatternLastSubjects(
	ctx context.Context, basePreds []string, baseArgs []any,
) (map[string]bool, error) {
	preds := append(slices.Clone(basePreds),
		`NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = p.last_subject_id AND s.deleted_at IS NULL)`,
		`NOT EXISTS (SELECT 1 FROM friction_digest_sessions ds WHERE ds.subject_id = p.last_subject_id AND ds.subject_kind = 'diagnostic')`,
	)
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT p.fingerprint
		FROM friction_patterns p `+frictionIssueJoins+`
		WHERE `+strings.Join(preds, " AND "), baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("checking non-live friction pattern subjects: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, fmt.Errorf("scanning non-live friction pattern subject: %w", err)
		}
		out[fp] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking non-live friction pattern subjects: %w", err)
	}
	return out, nil
}

func (store *Friction) queryFrictionPatterns(
	ctx context.Context, query string, args ...any,
) ([]FrictionPattern, error) {
	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	out := []FrictionPattern{}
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
			return nil, fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = nullIntPtr(ordinal)
		if p.Issue, err = issue.link(p.Fingerprint); err != nil {
			return nil, err
		}
		if p.Filing, err = issue.filing(p.Fingerprint); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing friction patterns: %w", err)
	}
	return out, nil
}

// RecomputeNonLivePatterns derives effective pattern metadata from frozen
// digest snapshots for every pattern touched by a trashed or deleted session,
// then applies Since, MinSessions, ordering, and offset pagination. Shared by
// SQLite and PostgreSQL so both backends compute identical live pattern views.
func RecomputeNonLivePatterns(
	ctx context.Context,
	fr FrictionReader,
	all []FrictionPattern,
	nonLiveByDate map[string]map[string]bool,
	nonLiveLastSubjects map[string]bool,
	f FrictionPatternFilter,
	limit, offset int,
) ([]FrictionPattern, string, error) {
	if len(all) == 0 {
		return []FrictionPattern{}, "", nil
	}
	byFP := make(map[string]FrictionPattern, len(all))
	for _, p := range all {
		byFP[p.Fingerprint] = p
	}
	affected := make(map[string]bool, len(nonLiveLastSubjects))
	for fp := range nonLiveLastSubjects {
		if _, ok := byFP[fp]; ok {
			affected[fp] = true
		}
	}
	decodedSnapshots := map[string]friction.StoredSnapshot{}
	for _, date := range slices.Sorted(maps.Keys(nonLiveByDate)) {
		d, err := fr.GetFrictionDigest(ctx, date)
		if err != nil {
			return nil, "", err
		}
		if d == nil || len(d.SnapshotJSON) == 0 || strings.TrimSpace(string(d.SnapshotJSON)) == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
		if err != nil {
			return nil, "", err
		}
		decodedSnapshots[date] = snap
		nonLiveIDs := nonLiveByDate[date]
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, friction.SubjectSession) != friction.SubjectSession {
				continue
			}
			if nonLiveIDs[sig.SubjectID] {
				fp := sig.Fingerprint()
				if _, ok := byFP[fp]; ok {
					affected[fp] = true
				}
			}
		}
		for _, ps := range snap.Counted {
			if nonLiveIDs[ps.SubjectID] {
				if _, ok := byFP[ps.Fingerprint]; ok {
					affected[ps.Fingerprint] = true
				}
			}
		}
	}

	var recomputed map[string]friction.RecomputedPattern
	if len(affected) > 0 {
		var minDate, maxDate string
		for fp := range affected {
			p := byFP[fp]
			if minDate == "" || (p.FirstSeenDate != "" && p.FirstSeenDate < minDate) {
				minDate = p.FirstSeenDate
			}
			if maxDate == "" || p.LastSeenDate > maxDate {
				maxDate = p.LastSeenDate
			}
		}
		snapshots := map[string]friction.StoredSnapshot{}
		referencedSessions := map[string]bool{}
		if minDate != "" && maxDate != "" {
			headers, err := fr.ListFrictionDigests(ctx, minDate, maxDate)
			if err != nil {
				return nil, "", err
			}
			for _, h := range headers {
				snap, ok := decodedSnapshots[h.Date]
				if !ok {
					d, err := fr.GetFrictionDigest(ctx, h.Date)
					if err != nil {
						return nil, "", err
					}
					if d == nil || len(d.SnapshotJSON) == 0 || strings.TrimSpace(string(d.SnapshotJSON)) == "{}" {
						continue
					}
					snap, err = friction.DecodeStoredSnapshot(d.SnapshotJSON)
					if err != nil {
						return nil, "", err
					}
				}
				snapshots[h.Date] = snap
				for _, sig := range snap.Signals {
					if cmp.Or(sig.SubjectKind, friction.SubjectSession) != friction.SubjectSession {
						continue
					}
					if affected[sig.Fingerprint()] && sig.SubjectID != "" {
						referencedSessions[sig.SubjectID] = true
					}
				}
				for _, ps := range snap.Counted {
					if affected[ps.Fingerprint] && ps.SubjectID != "" {
						referencedSessions[ps.SubjectID] = true
					}
				}
			}
		}
		liveIDs := map[string]bool{}
		if len(referencedSessions) > 0 {
			var err error
			liveIDs, err = fr.LiveSessionIDs(ctx, slices.Sorted(maps.Keys(referencedSessions)))
			if err != nil {
				return nil, "", err
			}
		}
		recomputed = friction.RecomputePatternsFromSnapshots(snapshots, affected, liveIDs)
	}

	filtered := make([]FrictionPattern, 0, len(all))
	for _, p := range all {
		if affected[p.Fingerprint] {
			rec, ok := recomputed[p.Fingerprint]
			if !ok || rec.SessionCount == 0 {
				continue
			}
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
		return cmp.Or(
			cmp.Compare(b.OccurrenceCount, a.OccurrenceCount),
			cmp.Compare(b.LastSeenDate, a.LastSeenDate),
			cmp.Compare(a.Fingerprint, b.Fingerprint),
		)
	})
	if offset >= len(filtered) {
		return []FrictionPattern{}, "", nil
	}
	page := filtered[offset:]
	if len(page) > limit {
		return page[:limit], EncodeFrictionCursor(offset + limit), nil
	}
	return page, "", nil
}

// LiveSessionIDs returns the subset of ids that currently exist as non-trashed
// sessions in the archive.
func (store *Friction) LiveSessionIDs(
	ctx context.Context, ids []string,
) (map[string]bool, error) {
	live := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return live, nil
	}
	err := db.QueryChunked(ids, func(chunk []string) error {
		ph, args := db.InPlaceholders(chunk)
		rows, err := store.Reader().QueryContext(ctx,
			`SELECT id FROM sessions WHERE id IN `+ph+` AND deleted_at IS NULL`,
			args...)
		if err != nil {
			return fmt.Errorf("checking live friction sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("scanning live friction session: %w", err)
			}
			live[id] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return live, nil
}

// AdjustLiveDigestCounts updates SessionsScanned on any digest header whose
// date references trashed or deleted sessions, keeping digest list endpoints
// consistent with GetFrictionDigest / LiveDigestView while avoiding snapshot
// decoding when no non-live sessions exist.
func AdjustLiveDigestCounts(
	ctx context.Context,
	fr FrictionReader,
	digests []FrictionDigest,
	nonLiveByDate map[string]map[string]bool,
) error {
	if len(digests) == 0 || len(nonLiveByDate) == 0 {
		return nil
	}
	for i := range digests {
		if len(nonLiveByDate[digests[i].Date]) == 0 {
			continue
		}
		full, err := fr.GetFrictionDigest(ctx, digests[i].Date)
		if err != nil {
			return err
		}
		if full == nil {
			continue
		}
		snap, _, _, _, err := LiveDigestView(ctx, fr, full)
		if err != nil {
			return err
		}
		digests[i].SessionsScanned = snap.SessionsScanned
	}
	return nil
}

// LiveDigestView filters trashed and deleted sessions out of d for outward
// reads without mutating the stored digest row (preserving restoration from
// Trash). When all referenced sessions are still live, it returns the stored
// summary and Markdown untouched.
func LiveDigestView(
	ctx context.Context, fr FrictionReader, d *FrictionDigest,
) (snap friction.StoredSnapshot, summary, markdown []byte, filtered bool, err error) {
	if len(d.SnapshotJSON) == 0 || strings.TrimSpace(string(d.SnapshotJSON)) == "{}" {
		return friction.StoredSnapshot{}, d.SummaryJSON, d.Markdown, false, nil
	}
	snap, err = friction.DecodeStoredSnapshot(d.SnapshotJSON)
	if err != nil {
		return friction.StoredSnapshot{}, nil, nil, false, err
	}
	sessionSet := make(map[string]bool)
	scannedSet := make(map[string]bool)
	for _, sig := range snap.Signals {
		if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession {
			sessionSet[sig.SubjectID] = true
			scannedSet[sig.SubjectID] = true
		}
	}
	for _, ps := range snap.Counted {
		if ps.SubjectID != "" {
			sessionSet[ps.SubjectID] = true
		}
	}
	for _, id := range snap.ScannedSessions {
		if id != "" {
			sessionSet[id] = true
			scannedSet[id] = true
		}
	}
	for _, id := range snap.SessionsSkipped {
		sessionSet[id] = true
	}
	for _, subjects := range snap.P0Alerts {
		for _, id := range subjects {
			sessionSet[id] = true
			scannedSet[id] = true
		}
	}
	if len(sessionSet) == 0 {
		return snap, d.SummaryJSON, d.Markdown, false, nil
	}
	live, err := fr.LiveSessionIDs(ctx, slices.Sorted(maps.Keys(sessionSet)))
	if err != nil {
		return friction.StoredSnapshot{}, nil, nil, false, err
	}
	nonLive := make(map[string]bool)
	removedScanned := 0
	for id := range sessionSet {
		if !live[id] {
			nonLive[id] = true
			if scannedSet[id] {
				removedScanned++
			}
		}
	}
	if len(nonLive) == 0 {
		return snap, d.SummaryJSON, d.Markdown, false, nil
	}
	updated, changed, _, _ := friction.PurgeSessionsFromSnapshot(snap, nonLive, removedScanned)
	if !changed {
		return snap, d.SummaryJSON, d.Markdown, false, nil
	}
	return updated, friction.RenderSummaryJSON(updated.DigestSnapshot), friction.RenderMarkdown(updated.DigestSnapshot), true, nil
}

var _ FrictionReader = (*Friction)(nil)
