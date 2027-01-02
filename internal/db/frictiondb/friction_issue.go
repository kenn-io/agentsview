package frictiondb

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// FrictionIssueLink ties a Friction Log pattern to the Kata issue filed or
// linked for it. Kata owns the issue's state, title and status; the archive
// keeps only enough to find and show the issue.
type FrictionIssueLink struct {
	Fingerprint     string    `json:"fingerprint"`
	KataInstanceUID string    `json:"kata_instance_uid"`
	KataProjectUID  string    `json:"kata_project_uid"`
	IssueUID        string    `json:"issue_uid"`
	QualifiedID     string    `json:"qualified_id"`
	WebURL          string    `json:"web_url"`
	Source          string    `json:"source"`
	LinkedAt        time.Time `json:"linked_at"`
}

// How a link was made: AgentsView created the issue, found one Kata already
// held for the pattern, or a person linked it by hand.
const (
	FrictionIssueSourceCreated = "created"
	FrictionIssueSourceFound   = "found"
	FrictionIssueSourceManual  = "manual"
)

// FrictionFilingState records why automatic filing has not linked a
// pattern yet. A linked pattern has none.
type FrictionFilingState struct {
	Fingerprint string `json:"fingerprint"`
	// State is FrictionFilingRetry, FrictionFilingNeedsPerson or
	// FrictionFilingPaused.
	State         string     `json:"state"`
	Attempts      int        `json:"attempts"`
	FirstFailedAt *time.Time `json:"first_failed_at,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// Automatic filing states: retry after NextAttemptAt; stop until a person
// files or links the pattern; or stop because a person removed its link.
const (
	FrictionFilingRetry       = "retry"
	FrictionFilingNeedsPerson = "needs_person"
	FrictionFilingPaused      = "paused"
)

// FrictionIssueLinkWriter records and removes pattern-to-issue links and the
// automatic filing state. Pattern reads return both with each pattern.
type FrictionIssueLinkWriter interface {
	// SaveFrictionIssueLink replaces any link, for a person's choice, and
	// clears the pattern's filing state.
	SaveFrictionIssueLink(ctx context.Context, l FrictionIssueLink) error
	// AddFrictionIssueLink records l only when the pattern has no link and
	// returns the pattern's link afterward: l, or the one saved first. Filing
	// uses it so it never replaces a link a person made meanwhile.
	AddFrictionIssueLink(ctx context.Context, l FrictionIssueLink) (FrictionIssueLink, error)
	// AddFrictionIssueLinkUnlessPaused is AddFrictionIssueLink for automatic
	// filing: it also leaves a pattern a person paused unlinked, and then
	// reports false.
	AddFrictionIssueLinkUnlessPaused(ctx context.Context, l FrictionIssueLink) (FrictionIssueLink, bool, error)
	// DeleteFrictionIssueLink removes the link and pauses automatic filing
	// for the pattern in one write. It reports whether a link existed.
	DeleteFrictionIssueLink(ctx context.Context, fingerprint string) (bool, error)
	// SaveFrictionFilingState records why automatic filing left the pattern
	// unlinked, unless a person linked or paused it meanwhile.
	SaveFrictionFilingState(ctx context.Context, st FrictionFilingState) error
}

// SaveFrictionIssueLink records l, replacing any link for its pattern, and
// clears the pattern's filing state.
func (store *Friction) SaveFrictionIssueLink(ctx context.Context, l FrictionIssueLink) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("saving friction issue link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM friction_filing_state WHERE fingerprint = ?`, l.Fingerprint); err != nil {
		return fmt.Errorf("clearing friction filing state: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO friction_issue_links (fingerprint, kata_instance_uid,
			kata_project_uid, issue_uid, qualified_id, web_url, source, linked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			kata_instance_uid = excluded.kata_instance_uid,
			kata_project_uid = excluded.kata_project_uid,
			issue_uid = excluded.issue_uid,
			qualified_id = excluded.qualified_id,
			web_url = excluded.web_url,
			source = excluded.source,
			linked_at = excluded.linked_at`,
		l.Fingerprint, l.KataInstanceUID, l.KataProjectUID, l.IssueUID,
		l.QualifiedID, l.WebURL, l.Source, l.LinkedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("saving friction issue link: %w", err)
	}
	return tx.Commit()
}

// SaveFrictionFilingState records st unless the pattern no longer exists,
// has a link, or a person paused it.
func (store *Friction) SaveFrictionFilingState(ctx context.Context, st FrictionFilingState) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	_, err := store.Writer().ExecContext(ctx, `
		INSERT INTO friction_filing_state (fingerprint, state, attempts,
			first_failed_at, next_attempt_at, last_error, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM friction_patterns WHERE fingerprint = ?)
		  AND NOT EXISTS (SELECT 1 FROM friction_issue_links WHERE fingerprint = ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			state = excluded.state, attempts = excluded.attempts,
			first_failed_at = excluded.first_failed_at,
			next_attempt_at = excluded.next_attempt_at,
			last_error = excluded.last_error, updated_at = excluded.updated_at
		WHERE friction_filing_state.state <> ?`,
		st.Fingerprint, st.State, st.Attempts, timeText(st.FirstFailedAt),
		timeText(st.NextAttemptAt), st.LastError, st.UpdatedAt.UTC().Format(time.RFC3339Nano),
		st.Fingerprint, st.Fingerprint, FrictionFilingPaused)
	if err != nil {
		return fmt.Errorf("saving friction filing state: %w", err)
	}
	return nil
}

// AddFrictionIssueLink records l unless its pattern is already linked,
// clearing the filing state when it does, and returns the stored link.
func (store *Friction) AddFrictionIssueLink(ctx context.Context, l FrictionIssueLink) (FrictionIssueLink, error) {
	link, _, err := store.addFrictionIssueLink(ctx, l, false)
	return link, err
}

// AddFrictionIssueLinkUnlessPaused adds l like AddFrictionIssueLink unless
// a person paused the pattern, and reports whether the pattern is linked.
func (store *Friction) AddFrictionIssueLinkUnlessPaused(ctx context.Context, l FrictionIssueLink) (FrictionIssueLink, bool, error) {
	return store.addFrictionIssueLink(ctx, l, true)
}

func (store *Friction) addFrictionIssueLink(ctx context.Context, l FrictionIssueLink, respectPause bool) (FrictionIssueLink, bool, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return FrictionIssueLink{}, false, fmt.Errorf("adding friction issue link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if respectPause {
		var paused int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM friction_filing_state
			WHERE fingerprint = ? AND state = ?`, l.Fingerprint, FrictionFilingPaused).Scan(&paused); err != nil {
			return FrictionIssueLink{}, false, fmt.Errorf("reading friction filing state: %w", err)
		}
		if paused > 0 {
			return FrictionIssueLink{}, false, nil
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO friction_issue_links (fingerprint, kata_instance_uid,
			kata_project_uid, issue_uid, qualified_id, web_url, source, linked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO NOTHING`,
		l.Fingerprint, l.KataInstanceUID, l.KataProjectUID, l.IssueUID,
		l.QualifiedID, l.WebURL, l.Source, l.LinkedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return FrictionIssueLink{}, false, fmt.Errorf("adding friction issue link: %w", err)
	}
	added, err := res.RowsAffected()
	if err != nil {
		return FrictionIssueLink{}, false, fmt.Errorf("adding friction issue link: %w", err)
	}
	if added > 0 {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM friction_filing_state WHERE fingerprint = ?`, l.Fingerprint); err != nil {
			return FrictionIssueLink{}, false, fmt.Errorf("clearing friction filing state: %w", err)
		}
	}
	stored := FrictionIssueLink{Fingerprint: l.Fingerprint}
	var linkedAt string
	if err := tx.QueryRowContext(ctx, `
		SELECT kata_instance_uid, kata_project_uid, issue_uid, qualified_id,
			web_url, source, linked_at
		FROM friction_issue_links WHERE fingerprint = ?`, l.Fingerprint).Scan(
		&stored.KataInstanceUID, &stored.KataProjectUID, &stored.IssueUID,
		&stored.QualifiedID, &stored.WebURL, &stored.Source, &linkedAt); err != nil {
		return FrictionIssueLink{}, false, fmt.Errorf("reading friction issue link: %w", err)
	}
	if stored.LinkedAt, err = time.Parse(time.RFC3339Nano, linkedAt); err != nil {
		return FrictionIssueLink{}, false, fmt.Errorf("parsing friction issue link time: %w", err)
	}
	return stored, true, tx.Commit()
}

func timeText(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// DeleteFrictionIssueLink removes the local link and pauses automatic
// filing for the pattern, which would otherwise link the same issue again.
// Both happen in one transaction. The Kata issue stays.
func (store *Friction) DeleteFrictionIssueLink(ctx context.Context, fingerprint string) (bool, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("deleting friction issue link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`DELETE FROM friction_issue_links WHERE fingerprint = ?`, fingerprint)
	if err != nil {
		return false, fmt.Errorf("deleting friction issue link: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("deleting friction issue link: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO friction_filing_state (fingerprint, state, attempts, last_error, updated_at)
		VALUES (?, ?, 0, '', ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			state = excluded.state, attempts = 0, first_failed_at = NULL,
			next_attempt_at = NULL, last_error = '', updated_at = excluded.updated_at`,
		fingerprint, FrictionFilingPaused, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return false, fmt.Errorf("pausing friction filing: %w", err)
	}
	return true, tx.Commit()
}

// frictionIssueColumns are the link and filing-state columns a pattern read
// selects through its LEFT JOINs; absent rows read as NULL.
const frictionIssueColumns = `l.kata_instance_uid, l.kata_project_uid,
	l.issue_uid, l.qualified_id, l.web_url, l.source, l.linked_at,
	f.state, f.attempts, f.first_failed_at, f.next_attempt_at, f.last_error,
	f.updated_at`

// frictionIssueJoins attach links and filing state to friction_patterns p.
const frictionIssueJoins = `LEFT JOIN friction_issue_links l ON l.fingerprint = p.fingerprint
	LEFT JOIN friction_filing_state f ON f.fingerprint = p.fingerprint`

type frictionIssueScan struct {
	instance, project, issue, qualified, url, source, linkedAt sql.NullString

	state, firstFailed, nextAttempt, lastError, updated sql.NullString
	attempts                                            sql.NullInt64
}

func (s *frictionIssueScan) targets() []any {
	return []any{
		&s.instance, &s.project, &s.issue, &s.qualified, &s.url, &s.source, &s.linkedAt,
		&s.state, &s.attempts, &s.firstFailed, &s.nextAttempt, &s.lastError, &s.updated,
	}
}

func (s *frictionIssueScan) filing(fingerprint string) (*FrictionFilingState, error) {
	if !s.state.Valid {
		return nil, nil
	}
	st := &FrictionFilingState{
		Fingerprint: fingerprint, State: s.state.String,
		Attempts: int(s.attempts.Int64), LastError: s.lastError.String,
	}
	var err error
	if st.FirstFailedAt, err = parseTimeText(s.firstFailed); err != nil {
		return nil, err
	}
	if st.NextAttemptAt, err = parseTimeText(s.nextAttempt); err != nil {
		return nil, err
	}
	updated, err := parseTimeText(s.updated)
	if err != nil {
		return nil, err
	}
	if updated != nil {
		st.UpdatedAt = *updated
	}
	return st, nil
}

func parseTimeText(s sql.NullString) (*time.Time, error) {
	if !s.Valid || s.String == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s.String)
	if err != nil {
		return nil, fmt.Errorf("parsing friction filing time: %w", err)
	}
	return &t, nil
}

func (s *frictionIssueScan) link(fingerprint string) (*FrictionIssueLink, error) {
	if !s.issue.Valid {
		return nil, nil
	}
	linkedAt, err := time.Parse(time.RFC3339Nano, s.linkedAt.String)
	if err != nil {
		return nil, fmt.Errorf("parsing friction issue link time: %w", err)
	}
	return &FrictionIssueLink{
		Fingerprint: fingerprint, KataInstanceUID: s.instance.String,
		KataProjectUID: s.project.String, IssueUID: s.issue.String,
		QualifiedID: s.qualified.String, WebURL: s.url.String,
		Source: s.source.String, LinkedAt: linkedAt,
	}, nil
}

var _ FrictionIssueLinkWriter = (*Friction)(nil)
