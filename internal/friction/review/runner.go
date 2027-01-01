package review

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/timeutil"
)

// Store is the persistence the review needs (spec §26.5). Both primary
// backends implement it; read-only mirrors do not run reviews.
type Store interface {
	ReadOnly() bool
	FrictionPendingDates(ctx context.Context, first, last string, loc *time.Location) ([]string, error)
	FrictionSubjectsForDate(ctx context.Context, date string, loc *time.Location, includeDigested bool) ([]frictiondb.FrictionSubject, error)
	FrictionFindingsForSubjects(ctx context.Context, subjectIDs []string) ([]db.FrictionFinding, error)
	SaveFrictionDigest(ctx context.Context, d frictiondb.FrictionDigest, subjects []frictiondb.FrictionDigestSubject, patterns []frictiondb.FrictionPatternUpdate) error
	GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error)
	LatestFrictionDigestDate(ctx context.Context) (string, error)
	FrictionDigestDates(ctx context.Context, first, last string) ([]string, error)
	EarliestSessionDate(ctx context.Context, loc *time.Location) (string, error)
	UpdateFrictionDigestRender(ctx context.Context, date string, markdown, summaryJSON []byte, revision int) error
	ListFrictionPatterns(ctx context.Context, f frictiondb.FrictionPatternFilter) ([]frictiondb.FrictionPattern, string, error)
}

// DiagnosticSource yields generic diagnostic error signals dated on a local
// date (spec §11.4). Contract: SubjectID is the diagnostic identity, and the
// source never returns an identity already recorded in
// friction_digest_sessions for a different date.
type DiagnosticSource interface {
	DiagnosticSignalsForDate(ctx context.Context, date string, loc *time.Location) ([]friction.Signal, error)
}

// Runner builds digests from stored findings and optional diagnostics.
type Runner struct {
	Store        Store
	Diagnostics  DiagnosticSource
	Loc          *time.Location
	Now          func() time.Time
	BackfillDays int
	SeatPatterns []friction.SeatPattern

	// afterCatchUp runs after each scheduled catch-up; see SetAfterCatchUp.
	afterCatchUp atomic.Pointer[func(context.Context) error]
}

// SetAfterCatchUp installs work the hourly job runs after catching up, such
// as automatic filing. The server installs it once it has the Kata
// connection, which can be after the job's first run; that run skips it.
func (r *Runner) SetAfterCatchUp(f func(context.Context) error) {
	r.afterCatchUp.Store(&f)
}

func (r *Runner) runAfterCatchUp(ctx context.Context) error {
	if f := r.afterCatchUp.Load(); f != nil && *f != nil {
		return (*f)(ctx)
	}
	return nil
}

type BuildOptions struct{ Rebuild, DryRun bool }

type Report struct {
	Date     string
	Snapshot Snapshot
	Written  bool
	// Pending counts sessions a dry run left out because they still need review.
	Pending int
}

var (
	ErrIncompleteDate = errors.New("friction: date is not complete in the review time zone")
	ErrStaleSubjects  = errors.New("friction: findings not yet computed for some sessions")
)

func (r *Runner) loc() *time.Location {
	if r.Loc == nil {
		return time.UTC
	}
	return r.Loc
}

func (r *Runner) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func sortSubjects(subjects []frictiondb.FrictionSubject) {
	sort.SliceStable(subjects, func(i, j int) bool {
		a, b := subjects[i], subjects[j]
		if a.Machine != b.Machine {
			return a.Machine < b.Machine
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		return a.SubjectID < b.SubjectID
	})
}

func signalFromFinding(f db.FrictionFinding, s frictiondb.FrictionSubject) friction.Signal {
	dims := friction.Dims{Agent: s.Agent, Machine: s.Machine}
	sig := friction.Signal{
		Kind: friction.Kind(f.Kind), SubjectID: f.SessionID, SubjectKind: s.SubjectKind, Dims: dims,
		Detector: f.Detector, Text: f.Text, ToolName: f.ToolName, Label: f.Label,
		Evidence: f.Evidence, Ordinal: f.MessageOrdinal, CallIndex: f.CallIndex, Seq: f.Seq,
	}
	if f.OccurredAt != nil {
		sig.OccurredAt = *f.OccurredAt
	}
	return sig
}

type countedKey struct {
	Fingerprint string
	SubjectID   string
}

// Already counted pairs refresh the example without adding occurrences.
func patternUpdates(date string, sigs []friction.Signal, counted map[countedKey]int) []frictiondb.FrictionPatternUpdate {
	idx := map[countedKey]int{}
	latest := map[string]friction.Signal{}
	out := []frictiondb.FrictionPatternUpdate{}
	for _, s := range sigs {
		if s.SubjectKind == friction.SubjectDiagnostic {
			continue
		}
		k := countedKey{Fingerprint: s.Fingerprint(), SubjectID: s.SubjectID}
		if best := latest[k.Fingerprint]; !s.OccurredAt.Before(best.OccurredAt) {
			latest[k.Fingerprint] = s
		}
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, frictiondb.FrictionPatternUpdate{
				Fingerprint: k.Fingerprint, Kind: string(s.Kind), Title: s.Title(), Date: date,
			})
		}
		if counted[k] == 0 {
			out[i].Occurrences++
		}
	}
	for k, i := range idx {
		if counted[k] == 0 {
			counted[k] = max(1, out[i].Occurrences)
		}
	}
	for i, u := range out {
		best := latest[u.Fingerprint]
		out[i].SubjectID, out[i].Ordinal = best.SubjectID, best.Ordinal
	}
	return out
}

// countedPairs returns the pairs earlier builds of the date counted, mapped to
// their credited occurrence counts. Older snapshots lack explicit per-pair
// occurrence credits, so missing counts are derived from matching signals in
// the prior snapshot (falling back to 1 only when no matching signals exist),
// while explicit positive credits are preserved verbatim.
func (r *Runner) countedPairs(ctx context.Context, prior *Snapshot) (map[countedKey]int, error) {
	counted := map[countedKey]int{}
	if prior == nil {
		return counted, nil
	}
	sigCounts := map[countedKey]int{}
	for _, s := range prior.Signals {
		if s.SubjectKind == friction.SubjectDiagnostic {
			continue
		}
		k := countedKey{Fingerprint: s.Fingerprint(), SubjectID: s.SubjectID}
		sigCounts[k]++
	}
	priorCounts := map[countedKey]int{}
	for _, ps := range prior.Counted {
		k := countedKey{Fingerprint: ps.Fingerprint, SubjectID: ps.SubjectID}
		n := ps.Occurrences
		if n <= 0 {
			n = max(1, sigCounts[k])
		}
		priorCounts[k] = max(priorCounts[k], n)
	}
	for k, n := range sigCounts {
		if _, ok := priorCounts[k]; !ok {
			priorCounts[k] = n
		}
	}
	fingerprints := make([]string, 0, len(priorCounts))
	for k := range priorCounts {
		fingerprints = append(fingerprints, k.Fingerprint)
	}
	recorded := map[string]bool{}
	for chunk := range slices.Chunk(fingerprints, frictiondb.MaxFrictionFingerprints) {
		// Rebuild accounting must inspect raw stored recurrence rows, including
		// patterns whose sessions are currently in Trash, so rebuilding a day
		// preserves prior Counted pairs instead of losing track of trashed
		// sessions already counted into friction_patterns.
		rows, _, err := r.Store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{
			Fingerprints:   chunk,
			Limit:          len(chunk),
			IncludeNonLive: true,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			recorded[row.Fingerprint] = row.FirstSeenDate <= prior.Date && prior.Date <= row.LastSeenDate
		}
	}
	for k, n := range priorCounts {
		if recorded[k.Fingerprint] {
			counted[k] = n
		}
	}
	return counted, nil
}

// diagnosticSignals returns the date's diagnostic signals in occurrence order,
// forcing SubjectKind. On a rebuild, identities recorded
// by the earlier build are kept even if the source no longer returns them.
// A source error fails the build (the poller retries): skipping would drop
// those diagnostics from a date that is then never rebuilt.
func (r *Runner) diagnosticSignals(
	ctx context.Context, date string, loc *time.Location, prior *Snapshot,
) ([]friction.Signal, error) {
	var out []friction.Signal
	if r.Diagnostics != nil {
		sigs, err := r.Diagnostics.DiagnosticSignalsForDate(ctx, date, loc)
		if err != nil {
			return nil, fmt.Errorf("friction diagnostics for %s: %w", date, err)
		}
		out = append(out, sigs...)
	}
	fresh := map[string]bool{}
	for _, s := range out {
		fresh[s.SubjectID] = true
	}
	if prior != nil {
		for _, s := range prior.Signals {
			if s.SubjectKind == friction.SubjectDiagnostic && !fresh[s.SubjectID] {
				out = append(out, s)
			}
		}
	}
	for i := range out {
		out[i].SubjectKind = friction.SubjectDiagnostic
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].OccurredAt.Before(out[j].OccurredAt)
		}
		if !out[i].OccurredAt.IsZero() {
			return false
		}
		if out[i].SubjectID != out[j].SubjectID {
			return out[i].SubjectID < out[j].SubjectID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

// BuildDate ports run_review for one completed local date (spec §8.3).
func (r *Runner) BuildDate(ctx context.Context, date string, opts BuildOptions) (Report, error) {
	// Reload inputs once when a concurrent builder claims membership or a push
	// changes a selected session; leave further contention to the next pass.
	rep, err := backoff.Retry(ctx, func() (Report, error) {
		rep, err := r.buildDate(ctx, date, opts)
		if err != nil && !errors.Is(err, frictiondb.ErrFrictionMembershipConflict) && !errors.Is(err, frictiondb.ErrFrictionSubjectsChanged) {
			return rep, backoff.Permanent(err)
		}
		return rep, err
	}, backoff.WithBackOff(&backoff.ZeroBackOff{}), backoff.WithMaxTries(2), backoff.WithMaxElapsedTime(0))
	if err != nil {
		return rep, errors.Join(backoff.AsRetryError(err).LastErr, context.Cause(ctx))
	}
	return rep, nil
}

// reviewable separates over-budget session IDs from reviewed subjects. It returns
// ErrStaleSubjects when a writable store holds sessions saved under other
// rules, saying to upgrade when they came from a newer AgentsView.
func (r *Runner) reviewable(all []frictiondb.FrictionSubject, date string) ([]frictiondb.FrictionSubject, []string, int, error) {
	var skipped []string
	subjects := make([]frictiondb.FrictionSubject, 0, len(all))
	stale, newer := 0, 0
	for _, s := range all {
		switch {
		case s.RulesVersion == friction.SkippedRulesVersion,
			r.Store.ReadOnly() && strings.HasSuffix(s.RulesVersion, ":skipped"):
			skipped = append(skipped, s.SubjectID)
		case r.Store.ReadOnly() && s.RulesVersion == "":
			// A replica cannot review sessions whose source has review disabled.
		case !r.Store.ReadOnly() && s.RulesVersion != friction.RulesVersion:
			if friction.RulesVersionCurrent(s.RulesVersion) {
				newer++
			} else {
				stale++
			}
		default:
			subjects = append(subjects, s)
		}
	}
	slices.Sort(skipped)
	if newer > 0 {
		return subjects, skipped, stale + newer, fmt.Errorf("%w: %d session(s) on %s were saved by a newer AgentsView; upgrade it", ErrStaleSubjects, newer, date)
	}
	if stale > 0 {
		return subjects, skipped, stale, fmt.Errorf("%w: %d session(s) on %s", ErrStaleSubjects, stale, date)
	}
	return subjects, skipped, 0, nil
}

func (r *Runner) buildDate(ctx context.Context, date string, opts BuildOptions) (Report, error) {
	loc := r.loc()
	if !timeutil.IsValidDate(date) {
		return Report{}, fmt.Errorf("friction: invalid date %q (want YYYY-MM-DD)", date)
	}
	if date >= localDate(r.now(), loc) && !opts.DryRun {
		return Report{}, fmt.Errorf("%w: %s", ErrIncompleteDate, date)
	}
	existing, err := r.Store.GetFrictionDigest(ctx, date)
	if err != nil {
		return Report{}, err
	}
	if existing != nil && !opts.Rebuild && !opts.DryRun {
		if fr, ok := r.Store.(frictiondb.FrictionReader); ok {
			snap, _, _, _, err := frictiondb.LiveDigestView(ctx, fr, existing)
			if err != nil {
				return Report{}, err
			}
			return Report{Date: date, Snapshot: snap}, nil
		}
		snap, err := DecodeSnapshot(existing.SnapshotJSON)
		if err != nil {
			return Report{}, err
		}
		return Report{Date: date, Snapshot: snap}, nil
	}

	all, err := r.Store.FrictionSubjectsForDate(ctx, date, loc, opts.Rebuild)
	if err != nil {
		return Report{}, err
	}
	sortSubjects(all)
	subjects, skipped, pending, err := r.reviewable(all, date)
	if err != nil && !opts.DryRun {
		return Report{}, err
	}

	ids := make([]string, len(subjects))
	for i, s := range subjects {
		ids[i] = s.SubjectID
	}
	findings, err := r.Store.FrictionFindingsForSubjects(ctx, ids)
	if err != nil {
		return Report{}, err
	}
	bySubject := map[string][]db.FrictionFinding{}
	for _, f := range findings {
		bySubject[f.SessionID] = append(bySubject[f.SessionID], f)
	}
	subAgent := map[string]bool{}
	var signals, errorSignals []friction.Signal
	for _, s := range subjects {
		subAgent[s.SubjectID] = s.IsSubAgent
		rows := bySubject[s.SubjectID]
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
		sigs := make([]friction.Signal, 0, len(rows))
		for _, f := range rows {
			sig := signalFromFinding(f, s)
			sig.Dims.Seat = friction.SeatFromPath(s.FilePath, r.SeatPatterns)
			sigs = append(sigs, sig)
			if sig.Kind == friction.KindError {
				errorSignals = append(errorSignals, sig)
			}
		}
		signals = append(signals, sigs...)
	}

	// Diagnostic subjects come last, ordered by occurrence.
	// A rebuild keeps the diagnostic members the first build recorded.
	var prior *Snapshot
	if existing != nil {
		snap, err := DecodeSnapshot(existing.SnapshotJSON)
		if err != nil {
			return Report{}, err
		}
		prior = &snap
	}
	diagnostics, err := r.diagnosticSignals(ctx, date, loc, prior)
	if err != nil {
		return Report{}, err
	}
	diagIDs := []string{}
	seenDiagnostics := map[string]bool{}
	for _, sig := range diagnostics {
		if !seenDiagnostics[sig.SubjectID] {
			diagIDs = append(diagIDs, sig.SubjectID)
			seenDiagnostics[sig.SubjectID] = true
		}
	}
	signals = append(signals, diagnostics...)

	scannedSessions := make([]string, 0, len(subjects))
	for _, s := range subjects {
		if cmp.Or(s.SubjectKind, friction.SubjectSession) == friction.SubjectSession && s.SubjectID != "" {
			scannedSessions = append(scannedSessions, s.SubjectID)
		}
	}
	slices.Sort(scannedSessions)
	scannedSessions = slices.Compact(scannedSessions)

	snap := Snapshot{
		Date: date, Signals: signals,
		P0Alerts:        friction.DetectP0Alerts(errorSignals, func(id string) bool { return subAgent[id] }),
		SessionsScanned: len(subjects),
		SessionsSkipped: skipped,
		ScannedSessions: scannedSessions,
		Timezone:        loc.String(), RulesVersion: friction.RulesVersion,
	}
	if opts.DryRun {
		return Report{Date: date, Snapshot: snap, Pending: pending}, nil
	}

	md := friction.RenderMarkdown(snap.DigestSnapshot)
	summary := friction.RenderSummaryJSON(snap.DigestSnapshot)
	counted, err := r.countedPairs(ctx, prior)
	if err != nil {
		return Report{}, err
	}
	updates := patternUpdates(date, signals, counted)
	keys := slices.SortedFunc(maps.Keys(counted), func(a, b countedKey) int {
		if a.Fingerprint != b.Fingerprint {
			return strings.Compare(a.Fingerprint, b.Fingerprint)
		}
		return strings.Compare(a.SubjectID, b.SubjectID)
	})
	snap.Counted = make([]patternSubject, 0, len(keys))
	for _, k := range keys {
		snap.Counted = append(snap.Counted, patternSubject{
			Fingerprint: k.Fingerprint,
			SubjectID:   k.SubjectID,
			Occurrences: counted[k],
		})
	}
	snapJSON, err := EncodeSnapshot(snap)
	if err != nil {
		return Report{}, err
	}
	runID := uuid.NewV7()
	revision := 1
	if existing != nil {
		revision = existing.Revision + 1
	}
	sum := sha256.Sum256(md)
	digest := frictiondb.FrictionDigest{
		Date: date, Timezone: loc.String(), RulesVersion: friction.RulesVersion,
		BuiltAt: r.now().UTC(), Revision: revision, SessionsScanned: snap.SessionsScanned,
		SnapshotJSON: snapJSON, SummaryJSON: summary, Markdown: md,
		MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: runID.String(),
	}
	members := make([]frictiondb.FrictionDigestSubject, 0, len(subjects)+len(diagIDs))
	for _, s := range subjects {
		members = append(members, frictiondb.FrictionDigestSubject{SubjectID: s.SubjectID, Date: date, SubjectKind: s.SubjectKind, SessionVersion: s.SessionVersion})
	}
	for _, id := range diagIDs {
		members = append(members, frictiondb.FrictionDigestSubject{SubjectID: id, Date: date, SubjectKind: friction.SubjectDiagnostic})
	}
	err = r.Store.SaveFrictionDigest(ctx, digest, members, updates)
	if errors.Is(err, frictiondb.ErrFrictionDigestConflict) {
		log.Printf("friction review: %s: another builder wrote this digest first", date)
		return Report{Date: date, Snapshot: snap}, nil
	}
	if err != nil {
		return Report{}, err
	}
	return Report{Date: date, Snapshot: snap, Written: true}, nil
}

var ErrDigestNotFound = errors.New("friction: no digest for date")

func (r *Runner) backfillDays() int {
	if r.BackfillDays < 1 {
		return 7
	}
	return r.BackfillDays
}

// CatchUp builds missing days and revisits days with unrecorded sessions within
// the backfill window. Pending local reviews defer their date without blocking
// other dates. Each build rechecks subjects under the caller's sync barrier.
func (r *Runner) CatchUp(ctx context.Context) ([]Report, error) {
	var reports []Report
	err := r.catchUp(ctx, nil, nil, func(rep Report) { reports = append(reports, rep) })
	return reports, err
}

// reviewDate reviews the sessions a build of date would read that have no
// rules version or an older one. Findings stamped by a newer rules version are
// left alone, so a downgrade never overwrites them. A single date without a
// rebuild returns its saved digest unchanged, so nothing is reviewed for it.
// Each session takes exclusive separately, so sync waits for at most one review.
func (r *Runner) reviewDate(
	ctx context.Context, date string, includeDigested bool,
	exclusive func(func() error) error,
	reviewSession func(context.Context, string) error,
) error {
	var subjects []frictiondb.FrictionSubject
	skip := false
	err := runExclusive(exclusive, func() error {
		if !includeDigested {
			existing, err := r.Store.GetFrictionDigest(ctx, date)
			if err != nil || existing != nil {
				skip = err == nil
				return err
			}
		}
		var err error
		subjects, err = r.Store.FrictionSubjectsForDate(ctx, date, r.loc(), includeDigested)
		return err
	})
	if err != nil || skip {
		return err
	}
	for _, s := range subjects {
		if friction.RulesVersionCurrent(s.RulesVersion) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := runExclusive(exclusive, func() error { return reviewSession(ctx, s.SubjectID) })
		if err != nil {
			return fmt.Errorf("reviewing sessions for %s: %w", date, err)
		}
	}
	return nil
}

// catchUp passes each written report to onBuilt. The scheduled job passes nil
// so each snapshot is dropped once its digest is saved; a long backfill does
// not hold every day's findings in memory.
//
// With reviewSession, each day is reviewed before it is built, and a day that
// still has stale sessions is reported after the later days are built. Without
// it, such a day is deferred to a later pass.
func (r *Runner) catchUp(
	ctx context.Context, exclusive func(func() error) error,
	reviewSession func(context.Context, string) error, onBuilt func(Report),
) error {
	loc := r.loc()
	today := localDate(r.now(), loc)
	yesterday := addDays(today, -1)
	latest, err := r.Store.LatestFrictionDigestDate(ctx)
	if err != nil {
		return err
	}
	start := addDays(today, -r.backfillDays())
	var diagnosticDates []string
	if pending, ok := r.Diagnostics.(interface {
		FrictionPendingDiagnosticDates(context.Context, string, *time.Location) ([]string, error)
	}); ok {
		diagnosticDates, err = pending.FrictionPendingDiagnosticDates(ctx, yesterday, loc)
		if err != nil {
			return err
		}
	}
	if latest == "" {
		// Only the initial pass needs the archive's beginning. Once a digest
		// exists, the bounded pending-date query discovers late arrivals.
		earliest, err := r.Store.EarliestSessionDate(ctx, loc)
		if err != nil {
			return err
		}
		if (earliest == "" || earliest > yesterday) && len(diagnosticDates) == 0 {
			return nil
		}
	}
	if start > yesterday {
		return nil
	}
	pending, err := r.Store.FrictionPendingDates(ctx, start, yesterday, loc)
	if err != nil {
		return err
	}
	// Check every date in the bounded window: later digests do not imply
	// that earlier dates finished review. Even an empty, budget-skipped day
	// must be completed once its pending reviews are resolved.
	dates := map[string]bool{}
	for date := start; date <= yesterday; date = addDays(date, 1) {
		dates[date] = true
	}
	if latest != "" {
		built, err := r.Store.FrictionDigestDates(ctx, start, yesterday)
		if err != nil {
			return err
		}
		for _, date := range built {
			delete(dates, date)
		}
	}
	for _, date := range pending {
		dates[date] = true
	}
	for _, date := range diagnosticDates {
		dates[date] = true
	}
	var unbuilt []error
	for _, date := range slices.Sorted(maps.Keys(dates)) {
		if reviewSession != nil {
			if err := r.reviewDate(ctx, date, true, exclusive, reviewSession); err != nil {
				return err
			}
		}
		work := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			rep, err := r.BuildDate(ctx, date, BuildOptions{Rebuild: true})
			if errors.Is(err, ErrStaleSubjects) {
				if reviewSession != nil {
					unbuilt = append(unbuilt, err)
					return nil
				}
				log.Printf("friction review: deferring %s: %v", date, err)
				return nil
			}
			if err != nil {
				return fmt.Errorf("building friction digest %s: %w", date, err)
			}
			if rep.Written && onBuilt != nil {
				onBuilt(rep)
			}
			return nil
		}
		if err := runExclusive(exclusive, work); err != nil {
			return err
		}
	}
	return errors.Join(unbuilt...)
}

// Rerender rebuilds a digest's Markdown and summary JSON from its frozen
// snapshot and bumps revision when either changed (spec §8.6).
func (r *Runner) Rerender(ctx context.Context, date string) error {
	existing, err := r.Store.GetFrictionDigest(ctx, date)
	if err != nil {
		return err
	}
	if existing == nil {
		return fmt.Errorf("%w: %s", ErrDigestNotFound, date)
	}
	snap, err := DecodeSnapshot(existing.SnapshotJSON)
	if err != nil {
		return err
	}
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	summary := friction.RenderSummaryJSON(snap.DigestSnapshot)
	if bytes.Equal(md, existing.Markdown) && bytes.Equal(summary, existing.SummaryJSON) {
		return nil
	}
	return r.Store.UpdateFrictionDigestRender(ctx, date, md, summary, existing.Revision+1)
}
