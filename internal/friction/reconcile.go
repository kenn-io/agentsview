package friction

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/secrets"
)

// DigestRevisionFromProvenance extracts source_versions.friction_digest_revision
// from a canned insight's provenance JSON, if present and valid.
func DigestRevisionFromProvenance(provJSON string) (int, bool) {
	if strings.TrimSpace(provJSON) == "" {
		return 0, false
	}
	var prov struct {
		SourceVersions map[string]string `json:"source_versions"`
	}
	if err := json.Unmarshal([]byte(provJSON), &prov); err != nil {
		return 0, false
	}
	raw := strings.TrimSpace(prov.SourceVersions["friction_digest_revision"])
	if raw == "" {
		return 0, false
	}
	rev, err := strconv.Atoi(raw)
	if err != nil || rev <= 0 {
		return 0, false
	}
	return rev, true
}

// IsSkippedRulesVersion reports whether a session's stored
// friction_rules_version marks it as over-budget / skipped.
func IsSkippedRulesVersion(rv string) bool {
	return rv == SkippedRulesVersion || strings.HasSuffix(rv, ":skipped")
}

// PatternSubject pairs a pattern fingerprint with a subject ID that counted
// toward its recurrence row.
type PatternSubject struct {
	Fingerprint string `json:"fingerprint"`
	SubjectID   string `json:"subject_id"`
}

// StoredSnapshot freezes the renderer input of one daily digest at build time.
type StoredSnapshot struct {
	DigestSnapshot
	Counted      []PatternSubject
	Timezone     string
	RulesVersion string
}

// snapshotWire is the canonical frozen input of a digest (spec §5.4). Digests
// built by earlier versions also hold spend and archive_spend members, which
// decoding ignores.
type snapshotWire struct {
	Counted         []PatternSubject    `json:"counted,omitempty"`
	Date            string              `json:"date"`
	Timezone        string              `json:"timezone"`
	RulesVersion    string              `json:"rules_version"`
	Signals         []signalWire        `json:"signals"`
	P0Alerts        map[string][]string `json:"p0_alerts"`
	SessionsScanned int                 `json:"sessions_scanned"`
	SessionsSkipped []string            `json:"sessions_skipped,omitempty"`
}

type signalWire struct {
	Kind        string `json:"kind"`
	SubjectID   string `json:"subject_id"`
	SubjectKind string `json:"subject_kind"`
	Seat        string `json:"seat"`
	Agent       string `json:"agent"`
	Machine     string `json:"machine"`
	Persona     string `json:"persona"`
	Channel     string `json:"channel"`
	Detector    string `json:"detector"`
	Text        string `json:"text"`
	ToolName    string `json:"tool_name"`
	Label       string `json:"label"`
	Evidence    string `json:"evidence"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
	Ordinal     *int   `json:"ordinal"`
	CallIndex   *int   `json:"call_index"`
	OccurredAt  string `json:"occurred_at"`
	Seq         int    `json:"seq"`
}

// EncodeStoredSnapshot encodes s deterministically for storage in friction_digests.
func EncodeStoredSnapshot(s StoredSnapshot) ([]byte, error) {
	w := snapshotWire{
		Date: s.Date, Timezone: s.Timezone, RulesVersion: s.RulesVersion,
		Signals: make([]signalWire, 0, len(s.Signals)), P0Alerts: s.P0Alerts, SessionsScanned: s.SessionsScanned,
		SessionsSkipped: s.SessionsSkipped, Counted: s.Counted,
	}
	for _, sig := range s.Signals {
		sw := signalWire{
			Kind: string(sig.Kind), SubjectID: sig.SubjectID, SubjectKind: sig.SubjectKind,
			Seat:  sig.Dims.Seat,
			Agent: sig.Dims.Agent, Machine: sig.Dims.Machine, Persona: sig.Dims.Persona,
			Channel: sig.Dims.Channel, Detector: sig.Detector, Text: sig.Text,
			ToolName: sig.ToolName, Label: sig.Label, Evidence: sig.Evidence,
			Fingerprint: sig.StoredFingerprint,
			Truncated:   sig.Truncated,
			Ordinal:     sig.Ordinal, CallIndex: sig.CallIndex, Seq: sig.Seq,
		}
		if !sig.OccurredAt.IsZero() {
			sw.OccurredAt = sig.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
		w.Signals = append(w.Signals, sw)
	}
	b, err := json.Marshal(w, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encoding friction snapshot: %w", err)
	}
	return b, nil
}

// DecodeStoredSnapshot decodes a stored friction_digests.snapshot_json payload.
func DecodeStoredSnapshot(b []byte) (StoredSnapshot, error) {
	var w snapshotWire
	if err := json.Unmarshal(b, &w); err != nil {
		return StoredSnapshot{}, fmt.Errorf("decoding friction snapshot: %w", err)
	}
	s := StoredSnapshot{
		Counted:         w.Counted,
		Date:            w.Date,
		P0Alerts:        w.P0Alerts,
		SessionsScanned: w.SessionsScanned,
		SessionsSkipped: w.SessionsSkipped,
		Timezone:        w.Timezone,
		RulesVersion:    w.RulesVersion,
	}
	for _, sw := range w.Signals {
		sig := Signal{
			Kind: Kind(sw.Kind), SubjectID: sw.SubjectID, SubjectKind: sw.SubjectKind,
			Dims:     Dims{Seat: sw.Seat, Agent: sw.Agent, Machine: sw.Machine, Persona: sw.Persona, Channel: sw.Channel},
			Detector: sw.Detector, Text: sw.Text, ToolName: sw.ToolName, Label: sw.Label,
			Evidence: sw.Evidence, StoredFingerprint: sw.Fingerprint, Truncated: sw.Truncated,
			Ordinal: sw.Ordinal, CallIndex: sw.CallIndex, Seq: sw.Seq,
		}
		if sw.OccurredAt != "" {
			ts, err := time.Parse(time.RFC3339Nano, sw.OccurredAt)
			if err != nil {
				return StoredSnapshot{}, fmt.Errorf("snapshot occurred_at: %w", err)
			}
			sig.OccurredAt = ts.UTC()
		}
		s.Signals = append(s.Signals, sig)
	}
	return s, nil
}

// DigestMember holds the live session metadata needed to rebuild one digest
// date after a session is trashed, restored, or permanently deleted.
type DigestMember struct {
	SubjectID  string
	Machine    string
	FilePath   string
	Agent      string
	IsSubAgent bool
}

// RecomputedPattern holds the pattern recurrence fields derived strictly from
// live signals in stored digest snapshots.
type RecomputedPattern struct {
	Kind            string
	Title           string
	FirstSeenDate   string
	LastSeenDate    string
	OccurrenceCount int
	SessionCount    int
	LastSubjectID   string
	LastOrdinal     *int
}

// ReconcileStore abstracts the transactional storage operations needed to
// rebuild affected daily friction digests, patterns, and saved friction_review
// insights when sessions move into Trash, restore from Trash, or are
// permanently deleted. Both SQLite and PostgreSQL implement this interface.
type ReconcileStore interface {
	// DigestDatesForSessions returns distinct digest dates in
	// friction_digest_sessions referencing ids (subject_kind = 'session').
	DigestDatesForSessions(ctx context.Context, ids []string) ([]string, error)
	// PatternsByLastSubject returns fingerprint -> last_seen_date for patterns
	// whose last_subject_id is in ids.
	PatternsByLastSubject(ctx context.Context, ids []string) (map[string]string, error)
	// PatternsCoveringDates returns non-diagnostic pattern fingerprints whose
	// [first_seen_date, last_seen_date] spans any date in dates. Used when a
	// legacy digest lacks Counted metadata and its surviving signals do not
	// identify which fingerprints belonged to the changed session.
	PatternsCoveringDates(ctx context.Context, dates []string) ([]string, error)
	// CheckWriteAccess verifies the caller has write privileges before any
	// mutation. Called only when at least one affected date or pattern exists.
	// permanent indicates whether friction_digest_sessions rows will be deleted.
	CheckWriteAccess(ctx context.Context, permanent bool) error
	// DeleteDigestMembers removes permanently deleted session rows from
	// friction_digest_sessions.
	DeleteDigestMembers(ctx context.Context, ids []string) error
	// DeleteDigestMembersForDate removes session rows from
	// friction_digest_sessions for one digest date when all of those sessions'
	// signals on that date were invalidated.
	DeleteDigestMembersForDate(ctx context.Context, date string, ids []string) error
	// LoadDigestForReconcile locks date (including insight coordination on PG)
	// and loads (snapshot_json, revision, found).
	LoadDigestForReconcile(ctx context.Context, date string) (snapshotJSON string, revision int, found bool, err error)
	// LiveDigestMembers returns live (deleted_at IS NULL) session members
	// recorded in friction_digest_sessions for date, with machine labels applied.
	LiveDigestMembers(ctx context.Context, date string) (map[string]DigestMember, error)
	// LiveSessionIDs returns the subset of ids currently live (deleted_at IS NULL).
	LiveSessionIDs(ctx context.Context, ids []string) (map[string]bool, error)
	// LiveSkippedSessionIDsForDate returns the subset of ids that are currently
	// live, not reviewed in friction_digest_sessions on date, and either
	// explicitly recorded in friction_digest_skipped_sessions for date (even if
	// later reviewed on another date) or currently marked over-budget/skipped
	// with no membership on another date and last activity on date in timezone.
	LiveSkippedSessionIDsForDate(ctx context.Context, date, timezone string, ids []string) ([]string, error)
	// LoadRestoredSignals loads stored friction_findings for restored session
	// ids and builds Signal values using members.
	LoadRestoredSignals(ctx context.Context, members map[string]DigestMember, ids []string) ([]Signal, error)
	// SaveReconciledDigest writes the rebuilt digest row and increments revision.
	SaveReconciledDigest(ctx context.Context, date string, sessionsScanned int, snapJSON, summaryJSON, markdown []byte, markdownSHA256 string, nextRevision int) error
	// DeleteFrictionReviewInsights removes saved friction_review summaries for
	// date. When keepRevision > 0, only summaries whose provenance revision is
	// missing or differs from keepRevision are removed; when keepRevision <= 0,
	// all summaries for date are removed. Implementations must return an error
	// if matching rows exist and cannot be deleted.
	DeleteFrictionReviewInsights(ctx context.Context, date string, keepRevision int) error
	// LoadPatternRanges returns the existing subset of fingerprints plus the
	// min first_seen_date and max last_seen_date across them.
	LoadPatternRanges(ctx context.Context, fingerprints []string) (existing map[string]bool, minDate, maxDate string, err error)
	// LoadDigestSnapshotsInRange returns date -> raw snapshot_json for all
	// digests in [minDate, maxDate].
	LoadDigestSnapshotsInRange(ctx context.Context, minDate, maxDate string) (map[string]string, error)
	// UpsertRecomputedPattern inserts or updates a surviving pattern row.
	UpsertRecomputedPattern(ctx context.Context, fingerprint string, rec RecomputedPattern) error
	// DeleteEmptyPattern deletes a pattern with no surviving live sessions and
	// clears non-paused filing state (preserving explicit state = 'paused').
	DeleteEmptyPattern(ctx context.Context, fingerprint string) error
}

// ReconcileSessions updates only the affected daily digests, pattern rows, and
// saved friction_review insights inside the caller's transaction after sessions
// are trashed (permanent=false), restored from Trash (permanent=false), or
// permanently deleted (permanent=true).
//
// Membership rows in friction_digest_sessions stay intact across Trash and
// Restore so restoring a session returns it to its original digest date; only
// permanent deletion removes membership rows.
func ReconcileSessions(ctx context.Context, store ReconcileStore, ids []string, permanent bool) error {
	return ReconcileSessionsWithOptions(ctx, store, ids, permanent, false)
}

// ReconcileSessionsWithOptions runs ReconcileSessions and, when dropChanged is
// true, strips ids from saved digests and pattern counts even while their
// sessions rows remain live (for example, after replacing a session's messages
// with a new transcript).
func ReconcileSessionsWithOptions(
	ctx context.Context, store ReconcileStore, ids []string, permanent, dropChanged bool,
) error {
	return reconcileSessions(ctx, store, ids, permanent, dropChanged, nil)
}

// ReconcileStaleSignals prunes only stale digest signals for live sessions in
// allowedSignals while keeping surviving signals, digest membership, and
// pattern counts intact. When every signal for a session on a digest date is
// removed, that session's membership row for that date is deleted too.
func ReconcileStaleSignals(
	ctx context.Context, store ReconcileStore,
	allowedSignals map[string]map[FindingSignature]int,
) error {
	if len(allowedSignals) == 0 {
		return nil
	}
	return reconcileSessions(ctx, store, slices.Sorted(maps.Keys(allowedSignals)), false, false, allowedSignals)
}

func reconcileSessions(
	ctx context.Context, store ReconcileStore, ids []string,
	permanent, dropChanged bool,
	allowedSignals map[string]map[FindingSignature]int,
) error {
	if len(ids) == 0 {
		return nil
	}
	changedSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			changedSet[id] = true
		}
	}
	if len(changedSet) == 0 {
		return nil
	}
	uniqueIDs := slices.Sorted(maps.Keys(changedSet))

	memberDates, err := store.DigestDatesForSessions(ctx, uniqueIDs)
	if err != nil {
		return err
	}
	patternsBySub, err := store.PatternsByLastSubject(ctx, uniqueIDs)
	if err != nil {
		return err
	}

	affectedDates := make(map[string]bool, len(memberDates))
	for _, date := range memberDates {
		if date != "" {
			affectedDates[date] = true
		}
	}
	affectedFingerprints := make(map[string]bool, len(patternsBySub))
	for fp, lastDate := range patternsBySub {
		affectedFingerprints[fp] = true
		if lastDate != "" {
			affectedDates[lastDate] = true
		}
	}
	if len(affectedDates) == 0 && len(affectedFingerprints) == 0 {
		return nil
	}

	if err := store.CheckWriteAccess(ctx, permanent || len(allowedSignals) > 0); err != nil {
		return err
	}

	if permanent && len(memberDates) > 0 {
		if err := store.DeleteDigestMembers(ctx, uniqueIDs); err != nil {
			return err
		}
	}

	sortedDates := slices.Sorted(maps.Keys(affectedDates))
	var legacyUncoveredDates []string
	for _, date := range sortedDates {
		snapshotJSON, revision, found, err := store.LoadDigestForReconcile(ctx, date)
		if err != nil {
			return err
		}
		if !found || snapshotJSON == "" {
			continue
		}
		prior, err := DecodeStoredSnapshot([]byte(snapshotJSON))
		if err != nil {
			return fmt.Errorf("decoding friction digest %s for reconcile: %w", date, err)
		}
		liveMembers, err := store.LiveDigestMembers(ctx, date)
		if err != nil {
			return err
		}

		rebuilt, dropMemberIDs, changed, bumpRevision, touchedFPs, err := rebuildSnapshot(
			ctx, store, prior, liveMembers, changedSet, dropChanged, allowedSignals,
		)
		if err != nil {
			return fmt.Errorf("rebuilding friction digest %s: %w", date, err)
		}
		if len(dropMemberIDs) > 0 {
			if err := store.DeleteDigestMembersForDate(ctx, date, dropMemberIDs); err != nil {
				return err
			}
		}
		for fp := range touchedFPs {
			affectedFingerprints[fp] = true
		}
		if len(prior.Counted) == 0 && len(touchedFPs) == 0 {
			legacyUncoveredDates = append(legacyUncoveredDates, date)
		}
		if !changed {
			if err := store.DeleteFrictionReviewInsights(ctx, date, revision); err != nil {
				return err
			}
			continue
		}
		newSnapJSON, err := EncodeStoredSnapshot(rebuilt)
		if err != nil {
			return fmt.Errorf("encoding reconciled friction digest %s: %w", date, err)
		}
		md := RenderMarkdown(rebuilt.DigestSnapshot)
		summary := RenderSummaryJSON(rebuilt.DigestSnapshot)
		sum := sha256.Sum256(md)
		nextRevision := revision
		keepRevision := revision
		if bumpRevision {
			nextRevision = revision + 1
			keepRevision = 0
		}
		if err := store.SaveReconciledDigest(
			ctx, date, rebuilt.SessionsScanned, newSnapJSON, summary, md,
			hex.EncodeToString(sum[:]), nextRevision,
		); err != nil {
			return err
		}
		if err := store.DeleteFrictionReviewInsights(ctx, date, keepRevision); err != nil {
			return err
		}
	}

	if len(legacyUncoveredDates) > 0 {
		covered, err := store.PatternsCoveringDates(ctx, legacyUncoveredDates)
		if err != nil {
			return err
		}
		for _, fp := range covered {
			affectedFingerprints[fp] = true
		}
	}

	if len(affectedFingerprints) == 0 {
		return nil
	}

	fpList := slices.Sorted(maps.Keys(affectedFingerprints))
	existingPatterns, minDate, maxDate, err := store.LoadPatternRanges(ctx, fpList)
	if err != nil {
		return err
	}
	for _, date := range sortedDates {
		if minDate == "" || date < minDate {
			minDate = date
		}
		if maxDate == "" || date > maxDate {
			maxDate = date
		}
	}

	snapshots := map[string]StoredSnapshot{}
	referencedSessions := map[string]bool{}
	if minDate != "" && maxDate != "" {
		rawByDate, err := store.LoadDigestSnapshotsInRange(ctx, minDate, maxDate)
		if err != nil {
			return err
		}
		for _, date := range slices.Sorted(maps.Keys(rawByDate)) {
			raw := rawByDate[date]
			if raw == "" || strings.TrimSpace(raw) == "{}" {
				continue
			}
			snap, err := DecodeStoredSnapshot([]byte(raw))
			if err != nil {
				return fmt.Errorf("decoding friction digest %s for recompute: %w", date, err)
			}
			snapshots[date] = snap
			for _, sig := range snap.Signals {
				if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession &&
					affectedFingerprints[sig.Fingerprint()] && sig.SubjectID != "" {
					referencedSessions[sig.SubjectID] = true
				}
			}
		}
	}

	var liveSessions map[string]bool
	if len(referencedSessions) > 0 {
		liveSessions, err = store.LiveSessionIDs(ctx, slices.Sorted(maps.Keys(referencedSessions)))
		if err != nil {
			return err
		}
	} else {
		liveSessions = map[string]bool{}
	}
	if dropChanged {
		for id := range changedSet {
			delete(liveSessions, id)
		}
	}

	recomputed := RecomputePatternsFromSnapshots(snapshots, affectedFingerprints, liveSessions)
	for _, fp := range fpList {
		rec, ok := recomputed[fp]
		if !ok || rec.SessionCount == 0 {
			if existingPatterns[fp] {
				if err := store.DeleteEmptyPattern(ctx, fp); err != nil {
					return err
				}
			}
			continue
		}
		if err := store.UpsertRecomputedPattern(ctx, fp, rec); err != nil {
			return err
		}
	}
	return PruneStaleCountedForFingerprints(ctx, store, snapshots, affectedFingerprints)
}

// PruneStaleCountedForFingerprints strips Counted pairs belonging to
// affectedFingerprints from any digest in snapshots that no longer holds a
// matching live signal, advancing revision so a returning finding on a later
// rebuild is counted again instead of suppressed.
func PruneStaleCountedForFingerprints(
	ctx context.Context,
	store ReconcileStore,
	snapshots map[string]StoredSnapshot,
	affectedFingerprints map[string]bool,
) error {
	if len(affectedFingerprints) == 0 || len(snapshots) == 0 {
		return nil
	}
	for _, date := range slices.Sorted(maps.Keys(snapshots)) {
		snap := snapshots[date]
		if len(snap.Counted) == 0 {
			continue
		}
		livePairs := map[PatternSubject]bool{}
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && sig.SubjectID != "" {
				livePairs[PatternSubject{Fingerprint: sig.Fingerprint(), SubjectID: sig.SubjectID}] = true
			}
		}
		pruned := false
		for _, ps := range snap.Counted {
			if affectedFingerprints[ps.Fingerprint] && !livePairs[ps] {
				pruned = true
				break
			}
		}
		if !pruned {
			continue
		}
		rawSnap, revision, found, err := store.LoadDigestForReconcile(ctx, date)
		if err != nil {
			return err
		}
		if !found || rawSnap == "" {
			continue
		}
		lockedSnap, err := DecodeStoredSnapshot([]byte(rawSnap))
		if err != nil {
			return fmt.Errorf("decoding friction digest %s for counted cleanup: %w", date, err)
		}
		lockedLive := map[PatternSubject]bool{}
		for _, sig := range lockedSnap.Signals {
			if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && sig.SubjectID != "" {
				lockedLive[PatternSubject{Fingerprint: sig.Fingerprint(), SubjectID: sig.SubjectID}] = true
			}
		}
		var nextCounted []PatternSubject
		changedCounted := false
		for _, ps := range lockedSnap.Counted {
			if affectedFingerprints[ps.Fingerprint] && !lockedLive[ps] {
				changedCounted = true
				continue
			}
			nextCounted = append(nextCounted, ps)
		}
		if !changedCounted {
			continue
		}
		lockedSnap.Counted = nextCounted
		newSnapJSON, err := EncodeStoredSnapshot(lockedSnap)
		if err != nil {
			return fmt.Errorf("encoding friction digest %s for counted cleanup: %w", date, err)
		}
		md := RenderMarkdown(lockedSnap.DigestSnapshot)
		summary := RenderSummaryJSON(lockedSnap.DigestSnapshot)
		sum := sha256.Sum256(md)
		if err := store.SaveReconciledDigest(
			ctx, date, lockedSnap.SessionsScanned, newSnapJSON, summary, md,
			hex.EncodeToString(sum[:]), revision+1,
		); err != nil {
			return err
		}
		if err := store.DeleteFrictionReviewInsights(ctx, date, 0); err != nil {
			return err
		}
	}
	return nil
}

func rebuildSnapshot(
	ctx context.Context,
	store ReconcileStore,
	prior StoredSnapshot,
	liveMembers map[string]DigestMember,
	changedSet map[string]bool,
	dropChanged bool,
	allowedSignals map[string]map[FindingSignature]int,
) (StoredSnapshot, []string, bool, bool, map[string]bool, error) {
	// Collect any non-member session IDs referenced by prior (e.g. skipped
	// sessions or fixtures with partial membership) so we only drop sessions
	// that are actually trashed or deleted.
	extraCheckSet := map[string]bool{}
	for _, sig := range prior.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && sig.SubjectID != "" {
			if _, ok := liveMembers[sig.SubjectID]; !ok {
				extraCheckSet[sig.SubjectID] = true
			}
		}
	}
	for _, ps := range prior.Counted {
		if ps.SubjectID != "" {
			if _, ok := liveMembers[ps.SubjectID]; !ok {
				extraCheckSet[ps.SubjectID] = true
			}
		}
	}
	for _, id := range prior.SessionsSkipped {
		if id != "" {
			if _, ok := liveMembers[id]; !ok {
				extraCheckSet[id] = true
			}
		}
	}
	var extraLive map[string]bool
	if len(extraCheckSet) > 0 {
		var err error
		extraLive, err = store.LiveSessionIDs(ctx, slices.Sorted(maps.Keys(extraCheckSet)))
		if err != nil {
			return StoredSnapshot{}, nil, false, false, nil, err
		}
	}
	isLive := func(id string) bool {
		if dropChanged && changedSet[id] {
			return false
		}
		if _, ok := liveMembers[id]; ok {
			return true
		}
		return extraLive[id]
	}

	touchedFPs := map[string]bool{}
	sessionSignals := make([]Signal, 0, len(prior.Signals))
	diagnosticSignals := make([]Signal, 0)
	presentInPrior := map[string]bool{}
	remAllowed := map[string]map[FindingSignature]int{}
	hadAllowedSignal := map[string]bool{}
	keptAllowedSignal := map[string]bool{}
	droppedAllowedSignal := map[string]bool{}
	reloadedChanged := map[string]bool{}

	for _, sig := range prior.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession {
			diagnosticSignals = append(diagnosticSignals, sig)
			continue
		}
		if !isLive(sig.SubjectID) {
			touchedFPs[sig.Fingerprint()] = true
			continue
		}
		if !dropChanged && len(allowedSignals) == 0 && changedSet[sig.SubjectID] {
			// A session trashed on an earlier release can still sit in
			// prior.Signals when restored after upgrade; always reload and
			// verify its findings through LoadRestoredSignals instead of
			// trusting stale snapshot text.
			touchedFPs[sig.Fingerprint()] = true
			reloadedChanged[sig.SubjectID] = true
			continue
		}
		if allowed, ok := allowedSignals[sig.SubjectID]; ok {
			hadAllowedSignal[sig.SubjectID] = true
			rem, initialized := remAllowed[sig.SubjectID]
			if !initialized {
				rem = maps.Clone(allowed)
				remAllowed[sig.SubjectID] = rem
			}
			fSig := FindingSignatureFromSignal(sig)
			if rem[fSig] > 0 {
				rem[fSig]--
				keptAllowedSignal[sig.SubjectID] = true
			} else {
				touchedFPs[sig.Fingerprint()] = true
				droppedAllowedSignal[sig.SubjectID] = true
				continue
			}
		}
		sessionSignals = append(sessionSignals, sig)
		presentInPrior[sig.SubjectID] = true
	}
	var dropMemberIDs []string
	for sid := range hadAllowedSignal {
		if !keptAllowedSignal[sid] {
			dropMemberIDs = append(dropMemberIDs, sid)
			delete(liveMembers, sid)
		}
	}
	slices.Sort(dropMemberIDs)
	for _, ps := range prior.Counted {
		if ps.SubjectID != "" && (!isLive(ps.SubjectID) || droppedAllowedSignal[ps.SubjectID] || reloadedChanged[ps.SubjectID]) {
			touchedFPs[ps.Fingerprint] = true
		}
	}

	// Determine skipped membership first so Restore distinguishes sessions
	// recorded as skipped for this date from reviewed sessions that later grew
	// over budget without rebuilding this historical digest.
	skippedSet := map[string]bool{}
	var keptSkipped []string
	for _, id := range prior.SessionsSkipped {
		if isLive(id) && !skippedSet[id] {
			skippedSet[id] = true
			keptSkipped = append(keptSkipped, id)
		}
	}
	addedSkipped := false
	if !dropChanged && len(allowedSignals) == 0 {
		var checkSkipped []string
		for id := range changedSet {
			if !skippedSet[id] {
				checkSkipped = append(checkSkipped, id)
			}
		}
		if len(checkSkipped) > 0 {
			slices.Sort(checkSkipped)
			restoredSkipped, err := store.LiveSkippedSessionIDsForDate(ctx, prior.Date, prior.Timezone, checkSkipped)
			if err != nil {
				return StoredSnapshot{}, nil, false, false, nil, err
			}
			for _, id := range restoredSkipped {
				if !skippedSet[id] {
					skippedSet[id] = true
					keptSkipped = append(keptSkipped, id)
					addedSkipped = true
				}
			}
		}
	}
	if addedSkipped {
		slices.Sort(keptSkipped)
	}

	// Restored sessions are live non-skipped members in changedSet not already
	// present in prior.Signals. Load their findings from friction_findings and
	// merge them.
	var restoredIDs []string
	if !dropChanged && len(allowedSignals) == 0 {
		for id := range changedSet {
			if _, ok := liveMembers[id]; ok && !presentInPrior[id] && !skippedSet[id] {
				restoredIDs = append(restoredIDs, id)
			}
		}
	}
	slices.Sort(restoredIDs)
	if len(restoredIDs) > 0 {
		restoredSignals, err := store.LoadRestoredSignals(ctx, liveMembers, restoredIDs)
		if err != nil {
			return StoredSnapshot{}, nil, false, false, nil, err
		}
		if len(restoredSignals) > 0 {
			for _, sig := range restoredSignals {
				touchedFPs[sig.Fingerprint()] = true
			}
			sessionSignals = append(sessionSignals, restoredSignals...)
			sortSessionSignals(sessionSignals, liveMembers)
		}
	}

	allSignals := make([]Signal, 0, len(sessionSignals)+len(diagnosticSignals))
	allSignals = append(allSignals, sessionSignals...)
	allSignals = append(allSignals, diagnosticSignals...)

	var errorSignals []Signal
	for _, sig := range allSignals {
		if sig.Kind == KindError {
			errorSignals = append(errorSignals, sig)
		}
	}
	p0Alerts := DetectP0Alerts(errorSignals, func(id string) bool {
		return liveMembers[id].IsSubAgent
	})

	countedSet := map[PatternSubject]bool{}
	for _, ps := range prior.Counted {
		if ps.SubjectID != "" && isLive(ps.SubjectID) && !droppedAllowedSignal[ps.SubjectID] && !reloadedChanged[ps.SubjectID] && !touchedFPs[ps.Fingerprint] {
			countedSet[ps] = true
		}
	}
	for _, sig := range sessionSignals {
		countedSet[PatternSubject{Fingerprint: sig.Fingerprint(), SubjectID: sig.SubjectID}] = true
	}
	prunedLiveCounted := false
	for _, ps := range prior.Counted {
		if ps.SubjectID != "" && isLive(ps.SubjectID) && !countedSet[ps] {
			prunedLiveCounted = true
			break
		}
	}
	var counted []PatternSubject
	if len(countedSet) > 0 {
		counted = slices.SortedFunc(maps.Keys(countedSet), func(a, b PatternSubject) int {
			if a.Fingerprint != b.Fingerprint {
				return strings.Compare(a.Fingerprint, b.Fingerprint)
			}
			return strings.Compare(a.SubjectID, b.SubjectID)
		})
	}

	liveScanned := 0
	for id := range liveMembers {
		if !skippedSet[id] {
			liveScanned++
		}
	}
	sessionsScanned := max(liveScanned, distinctSessionSubjects(sessionSignals))

	rebuilt := StoredSnapshot{
		Counted:         counted,
		Date:            prior.Date,
		Signals:         allSignals,
		P0Alerts:        p0Alerts,
		SessionsScanned: sessionsScanned,
		SessionsSkipped: keptSkipped,
		Timezone:        prior.Timezone,
		RulesVersion:    prior.RulesVersion,
	}

	priorNormalized := prior
	if priorNormalized.P0Alerts == nil {
		priorNormalized.P0Alerts = map[string][]string{}
	}
	if len(priorNormalized.SessionsSkipped) == 0 {
		priorNormalized.SessionsSkipped = nil
	}
	priorCanon, err := EncodeStoredSnapshot(priorNormalized)
	if err != nil {
		return StoredSnapshot{}, nil, false, false, nil, err
	}
	rebuiltCanon, err := EncodeStoredSnapshot(rebuilt)
	if err != nil {
		return StoredSnapshot{}, nil, false, false, nil, err
	}
	changed := !bytes.Equal(priorCanon, rebuiltCanon)
	bumpRevision := false
	if changed {
		if prunedLiveCounted {
			bumpRevision = true
		} else {
			priorVis := priorNormalized
			priorVis.Counted = nil
			rebuiltVis := rebuilt
			rebuiltVis.Counted = nil
			priorVisCanon, err := EncodeStoredSnapshot(priorVis)
			if err != nil {
				return StoredSnapshot{}, nil, false, false, nil, err
			}
			rebuiltVisCanon, err := EncodeStoredSnapshot(rebuiltVis)
			if err != nil {
				return StoredSnapshot{}, nil, false, false, nil, err
			}
			bumpRevision = !bytes.Equal(priorVisCanon, rebuiltVisCanon)
		}
	}
	return rebuilt, dropMemberIDs, changed, bumpRevision, touchedFPs, nil
}

func sortSessionSignals(signals []Signal, members map[string]DigestMember) {
	sort.SliceStable(signals, func(i, j int) bool {
		a, b := signals[i], signals[j]
		ma, okA := members[a.SubjectID]
		mb, okB := members[b.SubjectID]
		machA, fileA := a.Dims.Machine, ""
		if okA {
			machA, fileA = ma.Machine, ma.FilePath
		}
		machB, fileB := b.Dims.Machine, ""
		if okB {
			machB, fileB = mb.Machine, mb.FilePath
		}
		if machA != machB {
			return machA < machB
		}
		if fileA != fileB {
			return fileA < fileB
		}
		if a.SubjectID != b.SubjectID {
			return a.SubjectID < b.SubjectID
		}
		return a.Seq < b.Seq
	})
}

func distinctSessionSubjects(signals []Signal) int {
	seen := map[string]bool{}
	for _, sig := range signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && sig.SubjectID != "" {
			seen[sig.SubjectID] = true
		}
	}
	return len(seen)
}

// RecomputePatternsFromSnapshots derives recurrence metadata for the requested
// fingerprints strictly from stored digest snapshots (keyed by digest date).
// When fingerprints is non-nil, only listed fingerprints are computed. When
// allowedSessions is non-nil, only non-diagnostic sessions present in
// allowedSessions are included.
func RecomputePatternsFromSnapshots(
	snapshots map[string]StoredSnapshot,
	fingerprints map[string]bool,
	allowedSessions map[string]bool,
) map[string]RecomputedPattern {
	type accum struct {
		firstDate string
		lastDate  string
		occCount  int
		sessions  map[string]bool
		bestDate  string
		bestSig   Signal
		hasBest   bool
	}
	accums := make(map[string]*accum)
	for _, date := range slices.Sorted(maps.Keys(snapshots)) {
		snap := snapshots[date]
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession {
				continue
			}
			fp := sig.Fingerprint()
			if fingerprints != nil && !fingerprints[fp] {
				continue
			}
			if allowedSessions != nil && !allowedSessions[sig.SubjectID] {
				continue
			}
			a := accums[fp]
			if a == nil {
				a = &accum{
					firstDate: date,
					lastDate:  date,
					sessions:  map[string]bool{},
				}
				accums[fp] = a
			}
			if date < a.firstDate {
				a.firstDate = date
			}
			if date > a.lastDate {
				a.lastDate = date
			}
			a.occCount++
			if sig.SubjectID != "" {
				a.sessions[sig.SubjectID] = true
			}
			if !a.hasBest || date > a.bestDate || (date == a.bestDate && !sig.OccurredAt.Before(a.bestSig.OccurredAt)) {
				a.bestDate = date
				a.bestSig = sig
				a.hasBest = true
			}
		}
	}
	out := make(map[string]RecomputedPattern, len(accums))
	for fp, a := range accums {
		var ord *int
		if a.bestSig.Ordinal != nil {
			v := *a.bestSig.Ordinal
			ord = &v
		}
		out[fp] = RecomputedPattern{
			Kind:            string(a.bestSig.Kind),
			Title:           a.bestSig.Title(),
			FirstSeenDate:   a.firstDate,
			LastSeenDate:    a.lastDate,
			OccurrenceCount: a.occCount,
			SessionCount:    len(a.sessions),
			LastSubjectID:   a.bestSig.SubjectID,
			LastOrdinal:     ord,
		}
	}
	return out
}

// StoredPatternSummary captures the stored recurrence fields of a
// non-diagnostic friction_patterns row for drift detection against saved
// digest snapshots.
type StoredPatternSummary struct {
	Fingerprint     string
	FirstSeenDate   string
	LastSeenDate    string
	OccurrenceCount int
	SessionCount    int
	LastSubjectID   string
}

// FindDriftedPatterns compares stored non-diagnostic friction_patterns rows
// against counts recomputed strictly from live session signals in saved digest
// snapshots. Patterns with no saved digest in [FirstSeenDate, LastSeenDate] or
// whose fingerprint belongs to a diagnostic signal are left untouched.
func FindDriftedPatterns(
	stored []StoredPatternSummary,
	snapshots map[string]StoredSnapshot,
	liveSessions map[string]bool,
) (toDelete []string, toUpsert map[string]RecomputedPattern) {
	if len(stored) == 0 || len(snapshots) == 0 {
		return nil, nil
	}
	diagnosticFPs := map[string]bool{}
	dates := make([]string, 0, len(snapshots))
	for date, snap := range snapshots {
		dates = append(dates, date)
		for _, sig := range snap.Signals {
			if sig.SubjectKind == SubjectDiagnostic {
				diagnosticFPs[sig.Fingerprint()] = true
			}
		}
	}
	slices.Sort(dates)

	checkedFPs := map[string]bool{}
	for _, p := range stored {
		if diagnosticFPs[p.Fingerprint] {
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
			checkedFPs[p.Fingerprint] = true
		}
	}
	if len(checkedFPs) == 0 {
		return nil, nil
	}

	recomputed := RecomputePatternsFromSnapshots(snapshots, checkedFPs, liveSessions)
	for _, p := range stored {
		if !checkedFPs[p.Fingerprint] {
			continue
		}
		rec, ok := recomputed[p.Fingerprint]
		if !ok || rec.SessionCount == 0 {
			toDelete = append(toDelete, p.Fingerprint)
			continue
		}
		if rec.SessionCount != p.SessionCount ||
			rec.OccurrenceCount != p.OccurrenceCount ||
			rec.FirstSeenDate != p.FirstSeenDate ||
			rec.LastSeenDate != p.LastSeenDate ||
			rec.LastSubjectID != p.LastSubjectID {
			if toUpsert == nil {
				toUpsert = map[string]RecomputedPattern{}
			}
			toUpsert[p.Fingerprint] = rec
		}
	}
	slices.Sort(toDelete)
	return toDelete, toUpsert
}

// SkippedSessionIDs extracts unique non-empty session IDs from the
// sessions_skipped array of a digest snapshot JSON payload.
func SkippedSessionIDs(snapshotJSON []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(snapshotJSON)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return nil, nil
	}
	var header struct {
		SessionsSkipped []string `json:"sessions_skipped"`
	}
	if err := json.Unmarshal(trimmed, &header); err != nil {
		return nil, err
	}
	if len(header.SessionsSkipped) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(header.SessionsSkipped))
	out := make([]string, 0, len(header.SessionsSkipped))
	for _, id := range header.SessionsSkipped {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// SanitizeSnapshotForReadOnly strips non-live session signals, skipped session
// IDs, and counted pairs from a stored digest snapshot in memory for read-only
// stores that could not run startup reconciliation. When allowedSignals is
// non-nil, live sessions present in allowedSignals are filtered per-signal
// against their allowed signature multiset so partial rewrites keep surviving
// signals and membership while full replacements drop the session. Clean
// digests are returned untouched so stored counts and rendered Markdown never
// drift.
func SanitizeSnapshotForReadOnly(
	snap StoredSnapshot,
	liveMembers map[string]bool,
	hasDirtyMember bool,
	isLive func(string) bool,
	isSubAgent func(string) bool,
	allowedSignals map[string]map[FindingSignature]int,
) (StoredSnapshot, bool) {
	dirty := false
	var (
		keptSignals   []Signal
		errorSignals  []Signal
		liveSignalID  = map[string]bool{}
		remAllowed    = map[string]map[FindingSignature]int{}
		hadSignal     = map[string]bool{}
		keptSignal    = map[string]bool{}
		droppedSignal = map[string]bool{}
	)
	for _, sig := range snap.Signals {
		isSession := cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession
		if isSession && !isLive(sig.SubjectID) {
			dirty = true
			continue
		}
		if isSession && len(allowedSignals) > 0 {
			if allowed, ok := allowedSignals[sig.SubjectID]; ok {
				hadSignal[sig.SubjectID] = true
				rem, initialized := remAllowed[sig.SubjectID]
				if !initialized {
					rem = maps.Clone(allowed)
					remAllowed[sig.SubjectID] = rem
				}
				fSig := FindingSignatureFromSignal(sig)
				if rem[fSig] > 0 {
					rem[fSig]--
					keptSignal[sig.SubjectID] = true
				} else {
					dirty = true
					droppedSignal[sig.SubjectID] = true
					continue
				}
			}
		}
		keptSignals = append(keptSignals, sig)
		if isSession && sig.SubjectID != "" {
			liveSignalID[sig.SubjectID] = true
		}
		if sig.Kind == KindError {
			errorSignals = append(errorSignals, sig)
		}
	}
	droppedAll := map[string]bool{}
	for sid := range hadSignal {
		if !keptSignal[sid] {
			droppedAll[sid] = true
			hasDirtyMember = true
		}
	}
	var keptSkipped []string
	skippedSet := map[string]bool{}
	for _, id := range snap.SessionsSkipped {
		if isLive(id) {
			keptSkipped = append(keptSkipped, id)
			skippedSet[id] = true
		} else {
			dirty = true
		}
	}
	var keptCounted []PatternSubject
	countedSeen := map[PatternSubject]bool{}
	for _, ps := range snap.Counted {
		if ps.SubjectID == "" || (isLive(ps.SubjectID) && !droppedSignal[ps.SubjectID]) {
			keptCounted = append(keptCounted, ps)
			countedSeen[ps] = true
		} else {
			dirty = true
		}
	}
	if len(droppedSignal) > 0 {
		addedCounted := false
		for _, sig := range keptSignals {
			if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession || !droppedSignal[sig.SubjectID] {
				continue
			}
			ps := PatternSubject{Fingerprint: sig.Fingerprint(), SubjectID: sig.SubjectID}
			if !countedSeen[ps] {
				countedSeen[ps] = true
				keptCounted = append(keptCounted, ps)
				addedCounted = true
			}
		}
		if addedCounted {
			slices.SortFunc(keptCounted, func(a, b PatternSubject) int {
				if a.Fingerprint != b.Fingerprint {
					return strings.Compare(a.Fingerprint, b.Fingerprint)
				}
				return strings.Compare(a.SubjectID, b.SubjectID)
			})
		}
	}
	liveScanned := 0
	for id := range liveMembers {
		if !skippedSet[id] && !droppedAll[id] {
			liveScanned++
		}
	}
	maxLiveScanned := max(liveScanned, len(liveSignalID))
	if hasDirtyMember && snap.SessionsScanned > maxLiveScanned {
		dirty = true
	}
	if !dirty {
		return snap, false
	}
	sessionsScanned := maxLiveScanned
	if snap.SessionsScanned > 0 {
		sessionsScanned = max(min(snap.SessionsScanned, liveScanned), len(liveSignalID))
	}
	if keptSignals == nil {
		keptSignals = []Signal{}
	}
	rebuilt := StoredSnapshot{
		Timezone:        snap.Timezone,
		RulesVersion:    snap.RulesVersion,
		Counted:         keptCounted,
		Date:            snap.Date,
		Signals:         keptSignals,
		P0Alerts:        DetectP0Alerts(errorSignals, isSubAgent),
		SessionsScanned: sessionsScanned,
		SessionsSkipped: keptSkipped,
	}
	return rebuilt, true
}

// FindingSignature identifies the observable finding content rendered into a
// saved digest signal so push reconciliation and startup repair can detect
// when a live session's current friction_findings no longer match what a saved
// digest captured (for example after replacing an imported transcript).
type FindingSignature struct {
	Kind           string
	Detector       string
	MessageOrdinal int
	CallIndex      int
	ToolName       string
	Label          string
	Text           string
	Evidence       string
}

// NormalizeFindingSignature redacts secrets in text/label/evidence so
// pre-v12 unmasked rows and v12 masked digest signals compare identically.
func NormalizeFindingSignature(sig FindingSignature) FindingSignature {
	kind := Kind(sig.Kind)
	sig.Label = secrets.Redact(sig.Label)
	sig.Text = RedactText(kind, sig.Text)
	sig.Evidence = RedactText(kind, sig.Evidence)
	return sig
}

// FindingSignatureFromSignal builds a FindingSignature from a digest signal.
func FindingSignatureFromSignal(sig Signal) FindingSignature {
	ord := -1
	if sig.Ordinal != nil {
		ord = *sig.Ordinal
	}
	callIdx := -1
	if sig.CallIndex != nil {
		callIdx = *sig.CallIndex
	}
	return NormalizeFindingSignature(FindingSignature{
		Kind:           string(sig.Kind),
		Detector:       sig.Detector,
		MessageOrdinal: ord,
		CallIndex:      callIdx,
		ToolName:       sig.ToolName,
		Label:          sig.Label,
		Text:           sig.Text,
		Evidence:       sig.Evidence,
	})
}

// AccumulateDigestSignalSignatures folds one saved digest's session signal
// multiplicities into dst by taking the per-digest maximum for each
// (session, FindingSignature) pair. Using per-digest maxima rather than sums
// across dates avoids false positives when one session appears in more than
// one daily digest while still requiring current friction_findings to satisfy
// every digest's signal multiplicity.
func AccumulateDigestSignalSignatures(
	dst map[string]map[FindingSignature]int,
	snap StoredSnapshot,
	include func(sessionID string) bool,
) {
	perDigest := map[string]map[FindingSignature]int{}
	for _, sig := range snap.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession || sig.SubjectID == "" {
			continue
		}
		if include != nil && !include(sig.SubjectID) {
			continue
		}
		if perDigest[sig.SubjectID] == nil {
			perDigest[sig.SubjectID] = map[FindingSignature]int{}
		}
		perDigest[sig.SubjectID][FindingSignatureFromSignal(sig)]++
	}
	for sid, counts := range perDigest {
		if dst[sid] == nil {
			dst[sid] = map[FindingSignature]int{}
		}
		for sig, n := range counts {
			if n > dst[sid][sig] {
				dst[sid][sig] = n
			}
		}
	}
}

// StaleSignalSessionIDs returns sorted session IDs present in digestSigs for
// which at least one saved digest signal is missing from currentSigs.
func StaleSignalSessionIDs(
	digestSigs, currentSigs map[string]map[FindingSignature]int,
) []string {
	var stale []string
	for sid, expected := range digestSigs {
		cur := currentSigs[sid]
		for sig, count := range expected {
			if cur[sig] < count {
				stale = append(stale, sid)
				break
			}
		}
	}
	slices.Sort(stale)
	return stale
}

// DroppedStaleMemberIDs returns sorted session IDs from allowedSignals that
// appear in snap's session signals and retain zero surviving signals after
// per-signal stale filtering. Read-only date-filtered finding queries use this
// to match writable reconciliation, which removes digest membership when all of
// a session's signals on that date are pruned.
func DroppedStaleMemberIDs(
	snap StoredSnapshot,
	allowedSignals map[string]map[FindingSignature]int,
) []string {
	if len(allowedSignals) == 0 {
		return nil
	}
	remAllowed := map[string]map[FindingSignature]int{}
	had := map[string]bool{}
	kept := map[string]bool{}
	for _, sig := range snap.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession || sig.SubjectID == "" {
			continue
		}
		allowed, ok := allowedSignals[sig.SubjectID]
		if !ok {
			continue
		}
		had[sig.SubjectID] = true
		rem, initialized := remAllowed[sig.SubjectID]
		if !initialized {
			rem = maps.Clone(allowed)
			remAllowed[sig.SubjectID] = rem
		}
		fSig := FindingSignatureFromSignal(sig)
		if rem[fSig] > 0 {
			rem[fSig]--
			kept[sig.SubjectID] = true
		}
	}
	var dropped []string
	for sid := range had {
		if !kept[sid] {
			dropped = append(dropped, sid)
		}
	}
	slices.Sort(dropped)
	return dropped
}
