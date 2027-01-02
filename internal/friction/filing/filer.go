package filing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/kata"
)

var (
	// ErrPatternNotFound means no Friction Log pattern has the fingerprint.
	ErrPatternNotFound = errors.New("friction pattern not found")
	// ErrNotFileable means the pattern's kind is never filed to Kata.
	ErrNotFileable = errors.New("friction pattern kind is not filed to Kata")
	// ErrNotLinked means the pattern has no Kata issue link to remove.
	ErrNotLinked = errors.New("friction pattern has no Kata issue link")
	// ErrKataNotReady means the Kata connection is not ready; the error
	// carries its status message.
	ErrKataNotReady = errors.New("kata is not ready")
	// ErrKataDisabled means [kata] is not enabled.
	ErrKataDisabled = errors.New("kata is not configured; set [kata] enabled = true")
	// ErrNotHub means this process pushes its archive to a hub, which files
	// instead, so two machines never file the same pattern.
	ErrNotHub = errors.New("this instance pushes its archive to PostgreSQL; only the AgentsView hub files to Kata")
)

// CheckHub reports whether a Kata connection with cfg may file from here.
func CheckHub(cfg kata.Config) error {
	switch {
	case !cfg.Enabled:
		return ErrKataDisabled
	case !cfg.Hub:
		return ErrNotHub
	}
	return nil
}

// AmbiguousError means Kata already holds more than one issue that could be
// this pattern's. Filing stops so a person can link the right one.
type AmbiguousError struct {
	Candidates []kata.Issue
}

func (e *AmbiguousError) Error() string {
	refs := make([]string, 0, len(e.Candidates))
	for _, is := range e.Candidates {
		refs = append(refs, is.QualifiedID)
	}
	return fmt.Sprintf("more than one Kata issue may track this pattern (%s); link one with `agentsview friction link`",
		strings.Join(refs, ", "))
}

// Kata is the part of the Kata connection filing uses; *kata.Conn
// implements it.
type Kata interface {
	Status(ctx context.Context, fresh bool) kata.Status
	InstanceUID() string
	ProjectUID(ctx context.Context) (string, error)
	FindByMetadata(ctx context.Context, key, value string) ([]kata.Issue, error)
	CreateIssue(ctx context.Context, idempotencyKey string, req kata.CreateIssue) (kata.CreateResult, error)
	GetIssue(ctx context.Context, ref string) (kata.Issue, error)
	Reopen(ctx context.Context, ref string) (bool, error)
	Comment(ctx context.Context, ref, key, body string) error
}

var _ Kata = (*kata.Conn)(nil)

// Store reads patterns and their digests and records issue links.
type Store interface {
	frictiondb.FrictionReader
	frictiondb.FrictionIssueLinkWriter
}

// Filer files Friction Log patterns to Kata and keeps their links. Callers
// construct it only on the filing hub (EligibleHost).
type Filer struct {
	Kata  Kata
	Store Store
	// PublicURL is AgentsView's public URL including any base path. Issue
	// bodies link back to the session and digest only when it is set.
	PublicURL string
	Now       func() time.Time
	// Exclusive, when set, runs each link and filing-state write. The server passes its
	// archive write barrier, so a write that meets archive maintenance waits
	// for it instead of failing after Kata created the issue.
	Exclusive func(func() error) error
	// EvaluatedOccurrences tracks successful recurrence checks by issue UID.
	// A nil map disables caching; callers must serialize access to a shared map.
	EvaluatedOccurrences map[string]time.Time
}

// Result is the outcome of filing one pattern.
type Result struct {
	Link frictiondb.FrictionIssueLink `json:"link"`
	// Created is true when this call created the Kata issue; false when the
	// pattern was already linked or Kata already held its issue.
	Created bool `json:"created"`
}

func (f *Filer) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// Preview returns the create request File would send, without contacting
// Kata. A pattern that is already linked still previews.
func (f *Filer) Preview(ctx context.Context, fingerprint string) (kata.CreateIssue, error) {
	if reconciler, ok := f.Store.(interface{ ReconcileFriction(context.Context) error }); ok {
		if err := reconciler.ReconcileFriction(ctx); err != nil {
			return kata.CreateIssue{}, err
		}
	}
	p, err := f.pattern(ctx, fingerprint)
	if err != nil {
		return kata.CreateIssue{}, err
	}
	sig, date, _, err := f.lastSignal(ctx, p, nil)
	if err != nil {
		return kata.CreateIssue{}, err
	}
	return buildIssue(sig, issueContext{Date: date, PublicURL: f.PublicURL, Pattern: p}), nil
}

// File links the pattern to its Kata issue, creating the issue only when
// Kata holds none for it. A pattern that is already linked returns its
// link, and so does one a person links while File waits on Kata: File only
// adds a link, never replaces one.
func (f *Filer) File(ctx context.Context, fingerprint string) (Result, error) {
	if reconciler, ok := f.Store.(interface{ ReconcileFriction(context.Context) error }); ok {
		if err := reconciler.ReconcileFriction(ctx); err != nil {
			return Result{}, err
		}
	}
	return f.file(ctx, fingerprint, false, nil, nil)
}

// errPaused reports that a person paused the pattern while automatic filing
// worked on it, so the automatic link was not saved.
var errPaused = errors.New("a person paused automatic filing for this pattern")

// errPausedBeforeCreate reports that a person paused the pattern before
// Kata issue creation was attempted.
var errPausedBeforeCreate = fmt.Errorf("%w (before create)", errPaused)

// errPatternGone reports that the pattern disappeared before Kata issue
// creation (its matching sessions were trashed or deleted).
var errPatternGone = fmt.Errorf("%w: no live sessions remain", ErrPatternNotFound)

// errPolicyNotMet reports that a concurrent trash or deletion dropped a
// pattern below the automatic filing policy before Kata issue creation.
var errPolicyNotMet = fmt.Errorf("%w: automatic filing policy no longer met", ErrPatternNotFound)

// errPatternChanged reports that concurrent session curation kept changing the
// pattern across reload attempts, so filing defers to the next pass rather
// than quoting a stale or trashed session.
var errPatternChanged = fmt.Errorf("%w: pattern changed concurrently during filing", ErrPatternNotFound)

// loadLivePatternSignal loads the pattern and its latest live signal. If a
// concurrent trash or deletion moved the pattern to an earlier digest date,
// changed its session count, or removed it between the pattern and digest
// reads, it reloads before failing so a still-eligible pattern is never marked
// needs_person and an ineligible pattern never files below MinSessions.
func (f *Filer) loadLivePatternSignal(
	ctx context.Context, fingerprint string, auto bool, policy *Policy, days dailySignals,
) (frictiondb.FrictionPattern, friction.Signal, string, error) {
	checkPattern := func(p frictiondb.FrictionPattern) error {
		if p.Issue != nil {
			return nil
		}
		if auto && p.Filing != nil && p.Filing.State == frictiondb.FrictionFilingPaused {
			return errPausedBeforeCreate
		}
		if policy != nil {
			if policy.MinSessions > 0 && p.SessionCount < policy.MinSessions {
				return errPolicyNotMet
			}
			if policy.Since != "" && p.LastSeenDate < policy.Since {
				return errPolicyNotMet
			}
		}
		return nil
	}
	for attempt := range 3 {
		p, err := f.pattern(ctx, fingerprint)
		if err != nil {
			if auto && errors.Is(err, ErrPatternNotFound) {
				return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternGone
			}
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", err
		}
		if p.Issue != nil {
			return p, friction.Signal{}, "", nil
		}
		if err := checkPattern(p); err != nil {
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", err
		}
		sig, date, daySessions, err := f.lastSignal(ctx, p, days)
		if err != nil {
			if auto && errors.Is(err, ErrPatternNotFound) {
				if attempt < 2 {
					continue
				}
				current, perr := f.pattern(ctx, fingerprint)
				if perr != nil {
					if errors.Is(perr, ErrPatternNotFound) {
						return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternGone
					}
					return frictiondb.FrictionPattern{}, friction.Signal{}, "", perr
				}
				if current.Issue != nil {
					return current, friction.Signal{}, "", nil
				}
				if cerr := checkPattern(current); cerr != nil {
					return frictiondb.FrictionPattern{}, friction.Signal{}, "", cerr
				}
				if patternChanged(current, p) {
					return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternChanged
				}
			}
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", err
		}
		// Re-check pattern state after reading the digest so a concurrent trash
		// or deletion during GetFrictionDigest cannot leave a stale SessionCount
		// that slips past MinSessions or quotes inflated counts to Kata.
		current, err := f.pattern(ctx, fingerprint)
		if err != nil {
			if auto && errors.Is(err, ErrPatternNotFound) {
				return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternGone
			}
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", err
		}
		if current.Issue != nil {
			return current, friction.Signal{}, "", nil
		}
		if err := checkPattern(current); err != nil {
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", err
		}
		if policy != nil && policy.MinSessions > 0 &&
			current.FirstSeenDate == current.LastSeenDate && current.LastSeenDate == date &&
			daySessions < policy.MinSessions {
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPolicyNotMet
		}
		if patternChanged(current, p) {
			if attempt < 2 {
				continue
			}
			return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternChanged
		}
		return current, sig, date, nil
	}
	return frictiondb.FrictionPattern{}, friction.Signal{}, "", errPatternChanged
}

func patternChanged(a, b frictiondb.FrictionPattern) bool {
	if a.SessionCount != b.SessionCount ||
		a.OccurrenceCount != b.OccurrenceCount ||
		a.FirstSeenDate != b.FirstSeenDate ||
		a.LastSeenDate != b.LastSeenDate ||
		a.LastSubjectID != b.LastSubjectID {
		return true
	}
	if (a.LastOrdinal == nil) != (b.LastOrdinal == nil) {
		return true
	}
	return a.LastOrdinal != nil && *a.LastOrdinal != *b.LastOrdinal
}

// file is File; automatic filing sets auto, so its link never undoes a
// pause a person set meanwhile. When policy is non-nil, automatic filing
// revalidates MinSessions and Since right before creating a Kata issue.
func (f *Filer) file(ctx context.Context, fingerprint string, auto bool, policy *Policy, days dailySignals) (Result, error) {
	p, _, _, err := f.loadLivePatternSignal(ctx, fingerprint, auto, policy, days)
	if err != nil {
		return Result{}, err
	}
	if p.Issue != nil {
		return Result{Link: *p.Issue}, nil
	}
	if err := f.ready(ctx); err != nil {
		return Result{}, err
	}
	matches, err := f.Kata.FindByMetadata(ctx, MetadataFingerprint, fingerprint)
	if err != nil {
		return Result{}, err
	}
	// Re-check pattern eligibility and reload the latest live signal right
	// after Kata metadata lookup so a session trashed or deleted while the
	// lookup ran cannot mark an ineligible pattern needs_person, link a stale
	// pattern, or slip past policy limits into a new issue.
	current, sig, date, err := f.loadLivePatternSignal(ctx, fingerprint, auto, policy, days)
	if err != nil {
		return Result{}, err
	}
	if current.Issue != nil {
		return Result{Link: *current.Issue}, nil
	}
	switch len(matches) {
	case 0:
	case 1:
		link, err := f.add(ctx, fingerprint, matches[0], frictiondb.FrictionIssueSourceFound, auto)
		return Result{Link: link}, err
	default:
		return Result{}, &AmbiguousError{Candidates: matches}
	}
	req := buildIssue(sig, issueContext{Date: date, PublicURL: f.PublicURL, Pattern: current})
	// The fingerprint names the pattern, so a retried create reuses the
	// issue the first attempt made.
	created, err := f.Kata.CreateIssue(ctx, "friction-"+fingerprint, req)
	if err != nil {
		return f.onCreateError(ctx, fingerprint, err, auto, policy, days)
	}
	source := frictiondb.FrictionIssueSourceCreated
	if created.Reused {
		source = frictiondb.FrictionIssueSourceFound
	}
	link, err := f.add(ctx, fingerprint, created.Issue, source, auto)
	return Result{Link: link, Created: !created.Reused && link.IssueUID == created.Issue.UID}, err
}

// onCreateError links the issue Kata names when an earlier create with the
// same key carried different text, and surfaces look-alike candidates.
func (f *Filer) onCreateError(
	ctx context.Context, fingerprint string, err error,
	auto bool, policy *Policy, days dailySignals,
) (Result, error) {
	apiErr, ok := errors.AsType[*kata.APIError](err)
	if !ok {
		return Result{}, err
	}
	switch apiErr.Code {
	case "idempotency_mismatch":
		if _, _, _, lerr := f.loadLivePatternSignal(ctx, fingerprint, auto, policy, days); lerr != nil {
			return Result{}, lerr
		}
		var data struct {
			UID string `json:"uid"`
		}
		if json.Unmarshal(apiErr.Data, &data) != nil || data.UID == "" {
			return Result{}, err
		}
		is, gerr := f.Kata.GetIssue(ctx, data.UID)
		if gerr != nil {
			return Result{}, gerr
		}
		link, serr := f.add(ctx, fingerprint, is, frictiondb.FrictionIssueSourceFound, auto)
		return Result{Link: link}, serr
	case "duplicate_candidates":
		if _, _, _, lerr := f.loadLivePatternSignal(ctx, fingerprint, auto, policy, days); lerr != nil {
			return Result{}, lerr
		}
		var data struct {
			Candidates []struct {
				UID         string `json:"uid"`
				QualifiedID string `json:"qualified_id"`
			} `json:"candidates"`
		}
		_ = json.Unmarshal(apiErr.Data, &data)
		amb := &AmbiguousError{}
		for _, c := range data.Candidates {
			amb.Candidates = append(amb.Candidates, kata.Issue{UID: c.UID, QualifiedID: c.QualifiedID})
		}
		return Result{}, amb
	}
	return Result{}, err
}

// Link records a person's choice of Kata issue for the pattern, replacing
// any existing link. ref is a qualified ID such as agentsview#f001, a short
// ID such as f001, or an issue UID.
func (f *Filer) Link(ctx context.Context, fingerprint, ref string) (frictiondb.FrictionIssueLink, error) {
	if _, err := f.pattern(ctx, fingerprint); err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	if err := f.ready(ctx); err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	is, err := f.Kata.GetIssue(ctx, strings.TrimSpace(ref))
	if err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	link, err := f.newLink(ctx, fingerprint, is, frictiondb.FrictionIssueSourceManual)
	if err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	return link, f.write(func() error { return f.Store.SaveFrictionIssueLink(ctx, link) })
}

// Unlink removes the local link and pauses automatic filing for the
// pattern, which would otherwise link the same issue again. Filing or
// linking it by hand clears the pause. The Kata issue is left as it is.
func (f *Filer) Unlink(ctx context.Context, fingerprint string) error {
	var removed bool
	err := f.write(func() (err error) {
		removed, err = f.Store.DeleteFrictionIssueLink(ctx, fingerprint)
		return err
	})
	if err != nil {
		return err
	}
	if !removed {
		return ErrNotLinked
	}
	return nil
}

func (f *Filer) ready(ctx context.Context) error {
	if st := f.Kata.Status(ctx, false); st.State != kata.StateReady {
		return fmt.Errorf("%w: %s: %s", ErrKataNotReady, st.State, st.Message)
	}
	return nil
}

func (f *Filer) newLink(ctx context.Context, fingerprint string, is kata.Issue, source string) (frictiondb.FrictionIssueLink, error) {
	project, err := f.Kata.ProjectUID(ctx)
	if err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	return frictiondb.FrictionIssueLink{
		Fingerprint: fingerprint, KataInstanceUID: f.Kata.InstanceUID(),
		KataProjectUID: project, IssueUID: is.UID, QualifiedID: is.QualifiedID,
		WebURL: is.WebURL, Source: source, LinkedAt: f.now().UTC(),
	}, nil
}

// add links the pattern to is unless it got a link meanwhile, and returns
// the pattern's link. An automatic add also leaves a paused pattern alone
// and returns errPaused.
func (f *Filer) add(ctx context.Context, fingerprint string, is kata.Issue, source string, auto bool) (frictiondb.FrictionIssueLink, error) {
	link, err := f.newLink(ctx, fingerprint, is, source)
	if err != nil {
		return frictiondb.FrictionIssueLink{}, err
	}
	var stored frictiondb.FrictionIssueLink
	err = f.write(func() (err error) {
		if !auto {
			stored, err = f.Store.AddFrictionIssueLink(ctx, link)
			return err
		}
		var linked bool
		stored, linked, err = f.Store.AddFrictionIssueLinkUnlessPaused(ctx, link)
		if err == nil && !linked {
			err = errPaused
		}
		return err
	})
	return stored, err
}

func (f *Filer) write(work func() error) error {
	if f.Exclusive == nil {
		return work()
	}
	return f.Exclusive(work)
}

func (f *Filer) pattern(ctx context.Context, fingerprint string) (frictiondb.FrictionPattern, error) {
	rows, _, err := f.Store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{
		Fingerprints: []string{fingerprint}, Limit: 1,
	})
	if err != nil {
		return frictiondb.FrictionPattern{}, err
	}
	if len(rows) == 0 {
		return frictiondb.FrictionPattern{}, ErrPatternNotFound
	}
	return rows[0], nil
}

// lastSignal loads the signal a fileable pattern was last seen as, from the
// digest of its last-seen date, along with that date and the count of distinct
// sessions carrying the fingerprint in that day's digest.
func (f *Filer) lastSignal(ctx context.Context, p frictiondb.FrictionPattern, days dailySignals) (friction.Signal, string, int, error) {
	if !friction.Fileable(friction.Kind(p.Kind)) {
		return friction.Signal{}, "", 0, fmt.Errorf("%w: %s", ErrNotFileable, p.Kind)
	}
	signals, err := days.load(ctx, f.Store, p.LastSeenDate)
	if err != nil {
		return friction.Signal{}, "", 0, err
	}
	sig, ok := lastOccurrence(signals, p)
	if !ok {
		return friction.Signal{}, "", 0, fmt.Errorf("%w: not in the %s digest", ErrPatternNotFound, p.LastSeenDate)
	}
	daySessions := map[string]bool{}
	for _, s := range signals {
		if s.Fingerprint() == p.Fingerprint && s.SubjectID != "" {
			daySessions[s.SubjectID] = true
		}
	}
	return sig, p.LastSeenDate, len(daySessions), nil
}

// dailySignals reuses decoded signals until a pass sees a new build or
// reconciled revision of the day.
type dailySignals map[string]dailyBuild

type dailyBuild struct {
	runID        string
	revision     int
	snapshotJSON string
	signals      []friction.Signal
}

func (days dailySignals) load(ctx context.Context, store Store, date string) ([]friction.Signal, error) {
	d, err := store.GetFrictionDigest(ctx, date)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, fmt.Errorf("%w: no digest for %s", ErrPatternNotFound, date)
	}
	if build, ok := days[date]; ok && build.runID == d.RunID && build.revision == d.Revision && build.snapshotJSON == string(d.SnapshotJSON) {
		return build.signals, nil
	}
	snap, err := review.DecodeSnapshot(d.SnapshotJSON)
	if err != nil {
		return nil, err
	}
	if days != nil {
		days[date] = dailyBuild{
			runID:        d.RunID,
			revision:     d.Revision,
			snapshotJSON: string(d.SnapshotJSON),
			signals:      snap.Signals,
		}
	}
	return snap.Signals, nil
}

// lastOccurrence picks the signal p was last seen as. Error and workaround
// fingerprints span sessions, so a digest can hold several signals for one
// pattern. Recurrence records the subject and ordinal of the latest signal
// by time; when nothing matches both, prefer the subject, then the
// last signal with the fingerprint.
func lastOccurrence(sigs []friction.Signal, p frictiondb.FrictionPattern) (friction.Signal, bool) {
	var best friction.Signal
	bestScore := -1
	for _, sig := range sigs {
		if sig.Fingerprint() != p.Fingerprint {
			continue
		}
		score := 0
		if sig.SubjectID == p.LastSubjectID {
			score = 1
			if equalOrdinal(sig.Ordinal, p.LastOrdinal) {
				score = 2
			}
		}
		if score >= bestScore {
			best, bestScore = sig, score
		}
	}
	return best, bestScore >= 0
}

func equalOrdinal(a, b *int) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
