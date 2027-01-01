package filing

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"go.kenn.io/agentsview/internal/db/frictiondb"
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
	type recurOccurrence struct {
		date       string
		occurredAt time.Time
	}
	occurrences := make(map[string]recurOccurrence)
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		date := day.Format(time.DateOnly)
		digest, err := f.Store.GetFrictionDigest(ctx, date)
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
			fp := signal.Fingerprint()
			if !signal.OccurredAt.IsZero() && signal.OccurredAt.After(occurrences[fp].occurredAt) {
				occurrences[fp] = recurOccurrence{date: date, occurredAt: signal.OccurredAt}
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
			changed, err := f.reopenIfRecurred(ctx, p, occ.date, occ.occurredAt, since, latest, loc)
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

func (f *Filer) latestPostCloseOccurrence(ctx context.Context, date, fallbackDate, since, latestDate, fingerprint string, closedAt time.Time) (time.Time, string, bool, error) {
	check := func(d string) (time.Time, bool, error) {
		digest, err := f.Store.GetFrictionDigest(ctx, d)
		if err != nil || digest == nil {
			return time.Time{}, false, err
		}
		snapshot, err := review.DecodeSnapshot(digest.SnapshotJSON)
		if err != nil {
			return time.Time{}, false, err
		}
		var (
			latest time.Time
			found  bool
		)
		for _, sig := range snapshot.Signals {
			if sig.Fingerprint() == fingerprint && sig.OccurredAt.After(closedAt) {
				if !found || sig.OccurredAt.After(latest) {
					latest = sig.OccurredAt
					found = true
				}
			}
		}
		return latest, found, nil
	}
	if ts, ok, err := check(date); err != nil || ok {
		return ts, date, ok, err
	}
	if fallbackDate != "" && fallbackDate != date &&
		(since == "" || fallbackDate >= since) &&
		(latestDate == "" || fallbackDate <= latestDate) {
		if ts, ok, err := check(fallbackDate); err != nil || ok {
			return ts, fallbackDate, ok, err
		}
	}
	return time.Time{}, "", false, nil
}

func (f *Filer) reopenIfRecurred(ctx context.Context, p frictiondb.FrictionPattern, date string, occurred time.Time, since, latest string, loc *time.Location) (bool, error) {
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
	if errors.Is(err, ErrPatternNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.Issue == nil || current.Issue.IssueUID != p.Issue.IssueUID {
		return false, nil
	}
	liveOccurred, liveDate, stillLive, err := f.latestPostCloseOccurrence(ctx, date, current.LastSeenDate, since, latest, p.Fingerprint, *is.ClosedAt)
	if err != nil || !stillLive {
		return false, err
	}
	body := fmt.Sprintf("This pattern recurred on %s.", liveOccurred.In(loc).Format(time.DateOnly))
	key := "friction-recur-" + p.Issue.IssueUID + "-" + is.ClosedAt.UTC().Format(time.RFC3339Nano)
	if err := f.Kata.Comment(ctx, p.Issue.IssueUID, key, body); err != nil {
		apiErr, ok := errors.AsType[*kata.APIError](err)
		if !ok || apiErr.Code != "idempotency_mismatch" {
			return false, err
		}
	}
	liveOccurred, _, stillLive, err = f.latestPostCloseOccurrence(ctx, liveDate, current.LastSeenDate, since, latest, p.Fingerprint, *is.ClosedAt)
	if err != nil || !stillLive {
		return false, err
	}
	changed, err := f.Kata.Reopen(ctx, p.Issue.IssueUID)
	if err == nil && changed && f.EvaluatedOccurrences != nil {
		f.EvaluatedOccurrences[p.Issue.IssueUID] = liveOccurred
	}
	return changed, err
}
