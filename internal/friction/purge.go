package friction

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PurgeStore abstracts the transactional storage operations needed to scrub
// permanently deleted sessions from saved friction digests, membership rows,
// patterns, and saved friction_review insights. Both SQLite and PostgreSQL
// implement this interface so both backends execute identical purge logic.
type PurgeStore interface {
	// DigestMembersByDate returns the count of deleted session rows per digest
	// date in friction_digest_sessions.
	DigestMembersByDate(ctx context.Context, ids []string) (map[string]int, error)
	// PatternsByLastSubject returns fingerprint -> last_seen_date for patterns
	// whose last_subject_id is in ids.
	PatternsByLastSubject(ctx context.Context, ids []string) (map[string]string, error)
	// CheckWriteAccess verifies the caller has write privileges before any
	// mutation. Called only when at least one affected date or pattern exists.
	CheckWriteAccess(ctx context.Context) error
	// DeleteDigestMembers removes deleted session rows from friction_digest_sessions.
	DeleteDigestMembers(ctx context.Context, ids []string) error
	// SurvivingLiveMembersByDate counts remaining live (deleted_at IS NULL)
	// session members per digest date after DeleteDigestMembers.
	SurvivingLiveMembersByDate(ctx context.Context, dates []string) (map[string]int, error)
	// LoadDigestForPurge loads (snapshot_json, revision, found) for date.
	LoadDigestForPurge(ctx context.Context, date string) (snapshotJSON string, revision int, found bool, err error)
	// SavePurgedDigest writes the scrubbed digest row and increments revision.
	SavePurgedDigest(ctx context.Context, date string, sessionsScanned int, snapJSON, summaryJSON, markdown []byte, markdownSHA256 string, nextRevision int) error
	// DeleteFrictionReviewInsights removes saved friction_review summaries for
	// date. Implementations must return an error if matching rows exist and
	// cannot be deleted.
	DeleteFrictionReviewInsights(ctx context.Context, date string) error
	// LoadPatternRanges returns the existing subset of fingerprints plus the
	// min first_seen_date and max last_seen_date across them.
	LoadPatternRanges(ctx context.Context, fingerprints []string) (existing map[string]bool, minDate, maxDate string, err error)
	// LoadDigestSnapshotsInRange returns date -> raw snapshot_json for all
	// digests in [minDate, maxDate].
	LoadDigestSnapshotsInRange(ctx context.Context, minDate, maxDate string) (map[string]string, error)
	// ExistingSessionIDs returns the subset of ids still present in sessions
	// (including trashed rows so Trash restore preserves their frozen credits).
	ExistingSessionIDs(ctx context.Context, ids []string) (map[string]bool, error)
	// UpdateRecomputedPattern updates a surviving pattern row with rec.
	UpdateRecomputedPattern(ctx context.Context, fingerprint string, rec RecomputedPattern) error
	// DeleteEmptyPattern deletes a pattern with no surviving sessions and
	// clears non-paused filing state (preserving explicit state = 'paused').
	DeleteEmptyPattern(ctx context.Context, fingerprint string) error
}

// PurgeDeletedSessions removes permanently deleted sessions from saved
// friction digests, digest membership, patterns, and saved friction_review
// summaries inside the caller's transaction. Callers must invoke this after
// DELETE FROM sessions so surviving session lookups exclude deleted rows.
func PurgeDeletedSessions(ctx context.Context, store PurgeStore, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	deletedSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			deletedSet[id] = true
		}
	}
	if len(deletedSet) == 0 {
		return nil
	}
	uniqueIDs := slices.Sorted(maps.Keys(deletedSet))

	membersByDate, err := store.DigestMembersByDate(ctx, uniqueIDs)
	if err != nil {
		return err
	}
	patternsBySub, err := store.PatternsByLastSubject(ctx, uniqueIDs)
	if err != nil {
		return err
	}

	affectedDates := make(map[string]bool, len(membersByDate))
	for date := range membersByDate {
		affectedDates[date] = true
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

	if err := store.CheckWriteAccess(ctx); err != nil {
		return err
	}

	var survivingMembersByDate map[string]int
	if len(membersByDate) > 0 {
		if err := store.DeleteDigestMembers(ctx, uniqueIDs); err != nil {
			return err
		}
		survivingMembersByDate, err = store.SurvivingLiveMembersByDate(ctx, slices.Sorted(maps.Keys(membersByDate)))
		if err != nil {
			return err
		}
	}

	for _, date := range slices.Sorted(maps.Keys(affectedDates)) {
		snapshotJSON, revision, found, err := store.LoadDigestForPurge(ctx, date)
		if err != nil {
			return err
		}
		if !found || snapshotJSON == "" {
			continue
		}
		snap, err := DecodeStoredSnapshot([]byte(snapshotJSON))
		if err != nil {
			return fmt.Errorf("decoding friction digest %s for purge: %w", date, err)
		}
		removedScanned := 0
		if membersByDate[date] > 0 {
			removedScanned = max(0, snap.SessionsScanned-survivingMembersByDate[date])
		}
		updated, changed, deltas, _ := PurgeSessionsFromSnapshot(snap, deletedSet, removedScanned)
		for fp := range deltas {
			affectedFingerprints[fp] = true
		}
		if !changed {
			continue
		}
		newSnapJSON, err := EncodeStoredSnapshot(updated)
		if err != nil {
			return fmt.Errorf("encoding scrubbed friction digest %s: %w", date, err)
		}
		md := RenderMarkdown(updated.DigestSnapshot)
		summary := RenderSummaryJSON(updated.DigestSnapshot)
		sum := sha256.Sum256(md)
		if err := store.SavePurgedDigest(
			ctx, date, updated.SessionsScanned, newSnapJSON, summary, md,
			hex.EncodeToString(sum[:]), revision+1,
		); err != nil {
			return err
		}
		if err := store.DeleteFrictionReviewInsights(ctx, date); err != nil {
			return err
		}
	}

	if len(affectedFingerprints) == 0 {
		return nil
	}

	existingPatterns, minDate, maxDate, err := store.LoadPatternRanges(ctx, slices.Sorted(maps.Keys(affectedFingerprints)))
	if err != nil {
		return err
	}
	if len(existingPatterns) == 0 {
		return nil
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
					existingPatterns[sig.Fingerprint()] && sig.SubjectID != "" {
					referencedSessions[sig.SubjectID] = true
				}
			}
			for _, ps := range snap.Counted {
				if existingPatterns[ps.Fingerprint] && ps.SubjectID != "" {
					referencedSessions[ps.SubjectID] = true
				}
			}
		}
	}

	var survivingSessions map[string]bool
	if len(referencedSessions) > 0 {
		survivingSessions, err = store.ExistingSessionIDs(ctx, slices.Sorted(maps.Keys(referencedSessions)))
		if err != nil {
			return err
		}
	} else {
		survivingSessions = map[string]bool{}
	}

	recomputed := RecomputePatternsFromSnapshots(snapshots, existingPatterns, survivingSessions)
	for _, fp := range slices.Sorted(maps.Keys(existingPatterns)) {
		rec, ok := recomputed[fp]
		if !ok || rec.SessionCount == 0 {
			if err := store.DeleteEmptyPattern(ctx, fp); err != nil {
				return err
			}
			continue
		}
		if err := store.UpdateRecomputedPattern(ctx, fp, rec); err != nil {
			return err
		}
	}
	return nil
}
