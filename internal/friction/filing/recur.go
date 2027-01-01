package filing

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/kata"
)

// Reopen reopens linked issues closed as done when a saved digest holds a later finding.
func (f *Filer) Reopen(ctx context.Context, since, latest string, loc *time.Location) (int, error) {
	if loc == nil {
		loc = time.UTC
	}
	start, err := time.Parse(time.DateOnly, since)
	if err != nil {
		return 0, err
	}
	end, err := time.Parse(time.DateOnly, latest)
	if err != nil {
		return 0, err
	}
	var (
		allSignals []friction.Signal
		sessionIDs []string
		seenIDs    = make(map[string]bool)
	)
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		digest, err := f.Store.GetFrictionDigest(ctx, day.Format(time.DateOnly))
		if err != nil {
			return 0, err
		}
		if digest == nil {
			continue
		}
		snapshot, err := review.DecodeSnapshot(digest.SnapshotJSON)
		if err != nil {
			return 0, err
		}
		for _, signal := range snapshot.Signals {
			if signal.OccurredAt.IsZero() {
				continue
			}
			allSignals = append(allSignals, signal)
			if signal.SubjectKind != friction.SubjectDiagnostic && !seenIDs[signal.SubjectID] {
				seenIDs[signal.SubjectID] = true
				sessionIDs = append(sessionIDs, signal.SubjectID)
			}
		}
	}
	var live map[string]bool
	if len(sessionIDs) > 0 {
		live, err = f.Store.LiveSessionIDs(ctx, sessionIDs)
		if err != nil {
			return 0, err
		}
	}
	type recurOccurrence struct {
		occurredAt  time.Time
		subjectID   string
		subjectKind string
	}
	occurrences := make(map[string]recurOccurrence)
	for _, signal := range allSignals {
		if signal.SubjectKind != friction.SubjectDiagnostic && !live[signal.SubjectID] {
			continue
		}
		fp := signal.Fingerprint()
		if signal.OccurredAt.After(occurrences[fp].occurredAt) {
			occurrences[fp] = recurOccurrence{
				occurredAt:  signal.OccurredAt,
				subjectID:   signal.SubjectID,
				subjectKind: signal.SubjectKind,
			}
		}
	}
	fingerprints := make([]string, 0, len(occurrences))
	for fp := range occurrences {
		fingerprints = append(fingerprints, fp)
	}
	count := 0
	for len(fingerprints) > 0 {
		n := min(len(fingerprints), frictiondb.MaxFrictionFingerprints)
		filter := frictiondb.FrictionPatternFilter{Fingerprints: fingerprints[:n], Limit: frictiondb.MaxFrictionFingerprints}
		rows, _, err := f.Store.ListFrictionPatterns(ctx, filter)
		if err != nil {
			return count, err
		}
		for _, p := range rows {
			if p.Issue == nil {
				continue
			}
			occ := occurrences[p.Fingerprint]
			if !occ.occurredAt.After(f.EvaluatedOccurrences[p.Issue.IssueUID]) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return count, err
			}
			changed, err := f.reopenIfRecurred(ctx, p, occ.occurredAt, occ.subjectID, occ.subjectKind, loc)
			if errors.Is(err, kata.ErrNotReady) || errors.Is(err, kata.ErrUnavailable) || kata.StatusOf(err) >= http.StatusInternalServerError {
				return count, nil
			}
			if err != nil {
				log.Printf("friction: reopen issue %s: %v", p.Issue.IssueUID, err)
				continue
			}
			if changed {
				count++
			}
		}
		fingerprints = fingerprints[n:]
	}
	return count, nil
}

func (f *Filer) reopenIfRecurred(ctx context.Context, p frictiondb.FrictionPattern, occurred time.Time, subjectID, subjectKind string, loc *time.Location) (bool, error) {
	is, err := f.Kata.GetIssue(ctx, p.Issue.IssueUID)
	if err != nil {
		return false, err
	}
	if is.Status != "closed" || is.ClosedReason != "done" || is.ClosedAt == nil || !occurred.After(*is.ClosedAt) {
		if f.EvaluatedOccurrences != nil {
			f.EvaluatedOccurrences[p.Issue.IssueUID] = occurred
		}
		return false, nil
	}
	current, err := f.pattern(ctx, p.Fingerprint)
	if err != nil {
		return false, err
	}
	if current.Issue == nil || current.Issue.IssueUID != p.Issue.IssueUID {
		return false, nil
	}
	// Re-check that the qualifying post-close occurrence's session is still
	// live after GetIssue returned so a concurrent trash cannot reopen an issue.
	if subjectKind != friction.SubjectDiagnostic && subjectID != "" {
		live, err := f.Store.LiveSessionIDs(ctx, []string{subjectID})
		if err != nil {
			return false, err
		}
		if !live[subjectID] {
			return false, nil
		}
	}
	body := fmt.Sprintf("This pattern recurred on %s.", occurred.In(loc).Format(time.DateOnly))
	key := "friction-recur-" + p.Issue.IssueUID + "-" + is.ClosedAt.UTC().Format(time.RFC3339Nano)
	if err := f.Kata.Comment(ctx, p.Issue.IssueUID, key, body); err != nil {
		apiErr, ok := errors.AsType[*kata.APIError](err)
		if !ok || apiErr.Code != "idempotency_mismatch" {
			return false, err
		}
	}
	if subjectKind != friction.SubjectDiagnostic && subjectID != "" {
		live, err := f.Store.LiveSessionIDs(ctx, []string{subjectID})
		if err != nil {
			return false, err
		}
		if !live[subjectID] {
			return false, nil
		}
	}
	changed, err := f.Kata.Reopen(ctx, p.Issue.IssueUID)
	if err == nil && changed && f.EvaluatedOccurrences != nil {
		f.EvaluatedOccurrences[p.Issue.IssueUID] = occurred
	}
	return changed, err
}
