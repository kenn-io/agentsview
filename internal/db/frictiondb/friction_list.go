package frictiondb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/secrets"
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
	// SourceFinding holds the unmasked text of the latest matching finding when
	// available so Masked() can redact before the 80-rune title cut.
	SourceFinding *db.FrictionFinding `json:"-"`
	// ambiguousMaskedTitle holds a conservatively masked title when multiple
	// distinct findings match a truncated pre-v12 pattern prefix, avoiding both
	// leaking the truncated secret tail and substituting another error's title.
	ambiguousMaskedTitle string
}

// Masked returns the pattern with detected secrets in its title masked. When
// SourceFinding is populated, masking runs on the full finding text before the
// 80-rune title cut so a secret straddling that boundary is not leaked.
func (p FrictionPattern) Masked() FrictionPattern {
	if p.SourceFinding != nil {
		f := *p.SourceFinding
		canonical := f.MaskedCanonicalTitle()
		if p.Title == f.CanonicalTitle() || titleMatchesMaskedPrefix(p.Title, canonical) {
			p.Title = canonical
			return p
		}
	}
	if p.ambiguousMaskedTitle != "" {
		p.Title = secrets.Redact(p.ambiguousMaskedTitle)
		return p
	}
	p.Title = secrets.Redact(p.Title)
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
func (store *Friction) ListFrictionPatterns(
	ctx context.Context, f FrictionPatternFilter,
) ([]FrictionPattern, string, error) {
	limit := NormalizeFrictionLimit(f.Limit)
	offset, err := DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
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
// so Masked() can redact secrets that straddle the 80-rune title cut.
func (store *Friction) attachPatternSources(ctx context.Context, patterns []FrictionPattern) error {
	if len(patterns) == 0 {
		return nil
	}
	sessionIDs, byFP, bySession := PatternSourceLookup(patterns)
	if len(sessionIDs) == 0 {
		return nil
	}
	for chunk := range slices.Chunk(sessionIDs, MaxFrictionFingerprints) {
		if err := store.attachPatternSourceChunk(ctx, chunk, patterns, byFP, bySession); err != nil {
			return err
		}
	}
	return nil
}

// PatternSourceLookup builds the session list and lookup indices used by
// SQLite and PostgreSQL to attach source findings to friction patterns.
func PatternSourceLookup(patterns []FrictionPattern) (sessionIDs []string, byFP, bySession map[string][]int) {
	sessionIDs = make([]string, 0, len(patterns))
	seenSess := make(map[string]bool, len(patterns))
	byFP = make(map[string][]int, len(patterns))
	bySession = make(map[string][]int, len(patterns))
	for i, p := range patterns {
		byFP[p.Fingerprint] = append(byFP[p.Fingerprint], i)
		if p.LastSubjectID != "" {
			bySession[p.LastSubjectID] = append(bySession[p.LastSubjectID], i)
			if !seenSess[p.LastSubjectID] {
				seenSess[p.LastSubjectID] = true
				sessionIDs = append(sessionIDs, p.LastSubjectID)
			}
		}
	}
	return sessionIDs, byFP, bySession
}

// AttachPatternSources matches candidate finding rows against patterns in three
// passes:
//  1. Exact (session_id, fingerprint) match.
//  2. Exact redacted-title match at the same (session_id, kind, message_ordinal),
//     handling pre-v12 patterns whose source finding changed fingerprint on v12
//     backfill without truncating the secret.
//  3. Unambiguous masked-prefix match at the same (session_id, kind,
//     message_ordinal) for pre-v12 patterns whose secret straddled the 80-rune
//     title cut. Ambiguous prefixes (matching distinct finding titles) are left
//     unmatched rather than substituting another failure's title.
func AttachPatternSources(patterns []FrictionPattern, findings []db.FrictionFinding, byFP, bySession map[string][]int) {
	if len(patterns) == 0 || len(findings) == 0 {
		return
	}
	for i := range findings {
		f := &findings[i]
		for _, idx := range byFP[f.Fingerprint] {
			if patterns[idx].SourceFinding == nil && patterns[idx].LastSubjectID == f.SessionID {
				copied := *f
				patterns[idx].SourceFinding = &copied
			}
		}
	}

	// Lazily compute each finding's canonical masked title only if needed for
	// still-unmatched patterns.
	maskedTitles := make([]string, len(findings))
	maskedReady := make([]bool, len(findings))
	maskedTitle := func(i int) string {
		if !maskedReady[i] {
			maskedTitles[i] = findings[i].MaskedCanonicalTitle()
			maskedReady[i] = true
		}
		return maskedTitles[i]
	}

	// Pass 2: complete redacted-title match at the same (session, kind, ordinal).
	redactedPatternTitles := make([]string, len(patterns))
	redactedReady := make([]bool, len(patterns))
	redactedPatternTitle := func(idx int) string {
		if !redactedReady[idx] {
			redactedPatternTitles[idx] = secrets.Redact(patterns[idx].Title)
			redactedReady[idx] = true
		}
		return redactedPatternTitles[idx]
	}
	for i := range findings {
		f := &findings[i]
		for _, idx := range bySession[f.SessionID] {
			p := &patterns[idx]
			if p.SourceFinding != nil || p.Kind != f.Kind || !sameOptionalInt(p.LastOrdinal, f.MessageOrdinal) {
				continue
			}
			if redactedPatternTitle(idx) == maskedTitle(i) {
				copied := *f
				p.SourceFinding = &copied
			}
		}
	}

	// Pass 3: unambiguous prefix match for truncated pre-v12 titles.
	findingsBySession := make(map[string][]int)
	for i := range findings {
		sid := findings[i].SessionID
		if len(bySession[sid]) > 0 {
			findingsBySession[sid] = append(findingsBySession[sid], i)
		}
	}
	for sid, patternIdxs := range bySession {
		candIdxs := findingsBySession[sid]
		if len(candIdxs) == 0 {
			continue
		}
		for _, idx := range patternIdxs {
			p := &patterns[idx]
			if p.SourceFinding != nil {
				continue
			}
			var matched *db.FrictionFinding
			var matchTitle string
			minCut := -1
			ambiguous := false
			for _, fi := range candIdxs {
				f := &findings[fi]
				if p.Kind != f.Kind || !sameOptionalInt(p.LastOrdinal, f.MessageOrdinal) {
					continue
				}
				mt := maskedTitle(fi)
				cut := maskedTitlePrefixCut(p.Title, mt)
				if cut < 0 {
					continue
				}
				if matched == nil {
					matched = f
					matchTitle = mt
					minCut = cut
				} else if mt != matchTitle {
					ambiguous = true
					if cut < minCut {
						minCut = cut
					}
				}
			}
			if matched != nil {
				if !ambiguous {
					copied := *matched
					p.SourceFinding = &copied
				} else {
					p.ambiguousMaskedTitle = p.Title[:minCut] + "…"
				}
			}
		}
	}
}

func sameOptionalInt(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	return a != nil && b != nil && *a == *b
}

func maskedTitlePrefixCut(storedTitle, maskedTitle string) int {
	cut := -1
	for _, marker := range []string{"…", "[redacted", "•"} {
		if i := strings.Index(maskedTitle, marker); i >= 0 && (cut < 0 || i < cut) {
			cut = i
		}
	}
	if cut > 0 && strings.HasPrefix(storedTitle, maskedTitle[:cut]) {
		return cut
	}
	return -1
}

func titleMatchesMaskedPrefix(storedTitle, maskedTitle string) bool {
	return maskedTitlePrefixCut(storedTitle, maskedTitle) > 0
}

func (store *Friction) attachPatternSourceChunk(
	ctx context.Context,
	sessionIDs []string,
	patterns []FrictionPattern,
	byFP, bySession map[string][]int,
) error {
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		args[i] = id
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT session_id, kind, message_ordinal, tool_name, label, text, fingerprint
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
		var ord sql.NullInt64
		if err := rows.Scan(&f.SessionID, &f.Kind, &ord, &f.ToolName, &f.Label, &f.Text, &f.Fingerprint); err != nil {
			return fmt.Errorf("scanning friction pattern source: %w", err)
		}
		if ord.Valid {
			v := int(ord.Int64)
			f.MessageOrdinal = &v
		}
		findings = append(findings, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	AttachPatternSources(patterns, findings, byFP, bySession)
	return nil
}

var _ FrictionReader = (*Friction)(nil)
