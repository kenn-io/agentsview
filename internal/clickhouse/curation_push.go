package clickhouse

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
)

// curationSnapshot is the local in-scope star and pin state.
type curationSnapshot struct {
	starred       []string
	pinsBySession map[string][]db.PinnedMessage
}

func (s *Sync) loadCurationSnapshot(ctx context.Context) (curationSnapshot, error) {
	starred, err := s.local.ListStarredSessionIDsForScope(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return curationSnapshot{}, fmt.Errorf("loading starred sessions: %w", err)
	}
	pinnedSessions, err := s.local.ListPinnedSessionIDsForScope(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return curationSnapshot{}, fmt.Errorf("loading pinned session ids: %w", err)
	}
	pinsBySession, err := s.local.PinnedMessagesBySession(ctx, pinnedSessions)
	if err != nil {
		return curationSnapshot{}, fmt.Errorf("loading pinned messages: %w", err)
	}
	return curationSnapshot{starred: starred, pinsBySession: pinsBySession}, nil
}

func sortedPinCurationEntries(pinsBySession map[string][]db.PinnedMessage) []annotationdb.PinCurationEntry {
	pinned := make([]annotationdb.PinCurationEntry, 0, len(pinsBySession))
	for _, pins := range pinsBySession {
		for _, p := range pins {
			entry := annotationdb.PinCurationEntry{ID: p.ID, MessageID: p.MessageID, CreatedAt: p.CreatedAt}
			if p.Note != nil {
				entry.Note = *p.Note
				entry.HasNote = true
			}
			pinned = append(pinned, entry)
		}
	}
	slices.SortFunc(pinned, func(a, b annotationdb.PinCurationEntry) int {
		if c := cmp.Compare(a.MessageID, b.MessageID); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return pinned
}

// curationOwnershipFingerprint hashes owned, foreign-owned, and mirror-absent
// curation state separately so any ownership change (absent -> owned,
// foreign -> owned, or owned -> absent) invalidates the stored fingerprint
// while consecutive unchanged pushes with absent sessions stay idempotent.
func curationOwnershipFingerprint(owned, foreign, absent curationSnapshot) (string, error) {
	payload := struct {
		OwnedStarred   []string
		OwnedPinned    []annotationdb.PinCurationEntry
		ForeignStarred []string
		ForeignPinned  []annotationdb.PinCurationEntry
		AbsentStarred  []string
		AbsentPinned   []annotationdb.PinCurationEntry
	}{
		OwnedStarred:   db.SortedCopy(owned.starred),
		OwnedPinned:    sortedPinCurationEntries(owned.pinsBySession),
		ForeignStarred: db.SortedCopy(foreign.starred),
		ForeignPinned:  sortedPinCurationEntries(foreign.pinsBySession),
		AbsentStarred:  db.SortedCopy(absent.starred),
		AbsentPinned:   sortedPinCurationEntries(absent.pinsBySession),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding curation fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// curationLocalFingerprint hashes only the local in-scope star and pin state
// without querying the remote mirror, keeping idle change-triggered pushes free
// of ClickHouse session lookups.
func curationLocalFingerprint(snap curationSnapshot) (string, error) {
	payload := struct {
		Starred []string
		Pinned  []annotationdb.PinCurationEntry
	}{
		Starred: db.SortedCopy(snap.starred),
		Pinned:  sortedPinCurationEntries(snap.pinsBySession),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding local curation fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (snap curationSnapshot) sessionIDs() []string {
	ids := make([]string, 0, len(snap.starred)+len(snap.pinsBySession))
	ids = append(ids, snap.starred...)
	for id := range snap.pinsBySession {
		ids = append(ids, id)
	}
	return ids
}

func desiredCurationFingerprintFromClassification(
	snap curationSnapshot, owned, foreign map[string]bool,
) (string, error) {
	desiredOwned := curationSnapshot{pinsBySession: map[string][]db.PinnedMessage{}}
	desiredForeign := curationSnapshot{pinsBySession: map[string][]db.PinnedMessage{}}
	desiredAbsent := curationSnapshot{pinsBySession: map[string][]db.PinnedMessage{}}
	for _, id := range db.SortedCopy(snap.starred) {
		switch {
		case owned[id]:
			desiredOwned.starred = append(desiredOwned.starred, id)
		case foreign[id]:
			desiredForeign.starred = append(desiredForeign.starred, id)
		default:
			desiredAbsent.starred = append(desiredAbsent.starred, id)
		}
	}
	for id, pins := range snap.pinsBySession {
		switch {
		case owned[id]:
			desiredOwned.pinsBySession[id] = pins
		case foreign[id]:
			desiredForeign.pinsBySession[id] = pins
		default:
			desiredAbsent.pinsBySession[id] = pins
		}
	}
	return curationOwnershipFingerprint(desiredOwned, desiredForeign, desiredAbsent)
}

func (c curationSnapshot) overlaps(ids map[string]struct{}) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range c.starred {
		if _, ok := ids[id]; ok {
			return true
		}
	}
	for id := range c.pinsBySession {
		if _, ok := ids[id]; ok {
			return true
		}
	}
	return false
}

// refreshCurationIfChanged rewrites starred_sessions and pinned_messages
// for this archive when the local in-scope curation state or session ownership
// differs from what the last refresh wrote, or on a full push or newly pushed
// curated session.
func (s *Sync) refreshCurationIfChanged(ctx context.Context, version uint64, pushedIDs map[string]struct{}, full bool) error {
	snap, err := s.loadCurationSnapshot(ctx)
	if err != nil {
		return err
	}
	localFP, err := curationLocalFingerprint(snap)
	if err != nil {
		return err
	}
	owned, foreign, err := s.classifyResidentSessions(ctx, snap.sessionIDs())
	if err != nil {
		return err
	}
	fingerprint, err := desiredCurationFingerprintFromClassification(snap, owned, foreign)
	if err != nil {
		return err
	}
	key := s.archiveKey(curationFingerprintKeyBase)
	localKey := s.archiveKey(curationLocalFingerprintKeyBase)
	stored, err := readMetadata(ctx, s.conn, key, localKey)
	if err != nil {
		return err
	}
	if stored[key] == fingerprint && stored[localKey] == localFP && !full && !s.pinsWritten && !snap.overlaps(pushedIDs) {
		return nil
	}
	// Mark curation reconciliation as incomplete before inserting any stars or
	// pins so an interruption followed by reverting the local change still
	// forces cleanup on the next watch or periodic push. Advance the curation
	// write/cleanup version strictly past both the metadata marker and any
	// existing mirror star/pin versions so clock rollbacks never leave stale
	// stars or pins behind after an unstar or pin edit.
	pendingVersion, err := writeMetadataMonotonic(ctx, s.conn, map[string]string{key: ""}, version)
	if err != nil {
		return err
	}
	maxOwnedVer, err := s.maxOwnedCurationVersionToReplace(ctx, snap)
	if err != nil {
		return err
	}
	curationVersion := max(newPushVersion(), pendingVersion+1, maxOwnedVer+1)
	written, err := s.replaceCuration(ctx, snap, curationVersion)
	if err != nil {
		return err
	}
	_, err = writeMetadataMonotonic(ctx, s.conn, map[string]string{
		key:      written,
		localKey: localFP,
	}, curationVersion+1)
	return err
}

// maxOwnedCurationVersionToReplace returns the highest push_version among
// mirror starred_sessions and pinned_messages rows effectively owned by this
// archive that need removal or replacement under snap. Scoping the version
// floor to this archive's own changing rows preserves clock-rollback cleanup
// without letting another archive's ahead-of-wall-clock stars or pins advance
// this archive's pin versions.
func (s *Sync) maxOwnedCurationVersionToReplace(ctx context.Context, snap curationSnapshot) (uint64, error) {
	rows, err := s.conn.QueryContext(ctx,
		"SELECT DISTINCT session_id FROM ("+
			"SELECT session_id FROM starred_sessions FINAL "+
			"UNION ALL "+
			"SELECT session_id FROM pinned_messages FINAL"+
			") WHERE session_id IN ("+
			"SELECT id FROM sessions FINAL WHERE source_archive_id = ? OR source_archive_id = '' "+
			"UNION ALL "+
			"SELECT id FROM "+usageSessionSnapshotTable+" FINAL WHERE source_archive_id = ? "+
			"UNION ALL "+
			"SELECT substring(key, length('"+sessionClaimKeyPrefix+"') + 1) AS id "+
			"FROM sync_metadata FINAL "+
			"WHERE startsWith(key, ?) AND value != '' AND splitByChar('\\t', value)[1] = ?"+
			")",
		s.archiveID, s.archiveID, sessionClaimKeyPrefix, s.archiveID)
	if err != nil {
		return 0, fmt.Errorf("listing owned clickhouse curation sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("scanning owned clickhouse curation session: %w", err)
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	owned, foreign, err := s.classifyResidentSessions(ctx, candidates)
	if err != nil {
		return 0, err
	}
	var ownedIDs []string
	for _, id := range candidates {
		if owned[id] && !foreign[id] {
			ownedIDs = append(ownedIDs, id)
		}
	}
	if len(ownedIDs) == 0 {
		return 0, nil
	}
	desiredStars := make(map[string]bool, len(snap.starred))
	for _, id := range snap.starred {
		desiredStars[id] = true
	}
	type pinKey struct {
		id        int64
		messageID int64
		ordinal   int64
		hasNote   bool
		note      string
	}
	desiredPins := make(map[string]map[pinKey]bool, len(snap.pinsBySession))
	for sessID, pins := range snap.pinsBySession {
		m := make(map[pinKey]bool, len(pins))
		for _, p := range pins {
			k := pinKey{id: p.ID, messageID: p.MessageID, ordinal: int64(p.Ordinal)}
			if p.Note != nil {
				k.hasNote = true
				k.note = *p.Note
			}
			m[k] = true
		}
		desiredPins[sessID] = m
	}
	var maxVer uint64
	for batch := range idBatches(ownedIDs) {
		placeholders, args := inArgs(batch)
		if err := func() error {
			starRows, err := s.conn.QueryContext(ctx,
				"SELECT session_id, push_version FROM starred_sessions FINAL WHERE session_id IN ("+placeholders+")",
				args...)
			if err != nil {
				return fmt.Errorf("reading owned clickhouse starred_sessions versions: %w", err)
			}
			defer func() { _ = starRows.Close() }()
			for starRows.Next() {
				var id string
				var ver uint64
				if err := starRows.Scan(&id, &ver); err != nil {
					return fmt.Errorf("scanning owned clickhouse starred_sessions version: %w", err)
				}
				if !desiredStars[id] && ver > maxVer {
					maxVer = ver
				}
			}
			return starRows.Err()
		}(); err != nil {
			return 0, err
		}
		if err := func() error {
			pinRows, err := s.conn.QueryContext(ctx,
				"SELECT session_id, id, message_id, ordinal, note, push_version FROM pinned_messages FINAL WHERE session_id IN ("+placeholders+")",
				args...)
			if err != nil {
				return fmt.Errorf("reading owned clickhouse pinned_messages versions: %w", err)
			}
			defer func() { _ = pinRows.Close() }()
			for pinRows.Next() {
				var sessID string
				var id, messageID, ordinal int64
				var note *string
				var ver uint64
				if err := pinRows.Scan(&sessID, &id, &messageID, &ordinal, &note, &ver); err != nil {
					return fmt.Errorf("scanning owned clickhouse pinned_messages version: %w", err)
				}
				k := pinKey{id: id, messageID: messageID, ordinal: ordinal}
				if note != nil {
					k.hasNote = true
					k.note = *note
				}
				if !desiredPins[sessID][k] && ver > maxVer {
					maxVer = ver
				}
			}
			return pinRows.Err()
		}(); err != nil {
			return 0, err
		}
	}
	return maxVer, nil
}

func (s *Sync) replaceCuration(
	ctx context.Context, snap curationSnapshot, version uint64,
) (string, error) {
	// Re-classify current ownership right before inserting so a concurrent
	// takeover of a legacy unowned session cannot receive this archive's stars
	// or pins.
	owned, foreign, err := s.classifyResidentSessions(ctx, snap.sessionIDs())
	if err != nil {
		return "", err
	}
	pinnedSessions := make([]string, 0, len(snap.pinsBySession))
	for id := range snap.pinsBySession {
		pinnedSessions = append(pinnedSessions, id)
	}
	var starRows, pinRows [][]any
	var insertedIDs []string
	now := time.Now().UTC()
	for _, id := range db.SortedCopy(snap.starred) {
		if owned[id] {
			starRows = append(starRows, []any{id, &now, version})
			insertedIDs = append(insertedIDs, id)
		}
	}
	for _, id := range db.SortedCopy(pinnedSessions) {
		if owned[id] {
			insertedIDs = append(insertedIDs, id)
			for _, pin := range snap.pinsBySession[id] {
				pinRows = append(pinRows, pinnedMessageRow(pin, version))
			}
		}
	}
	if err := insertRows(ctx, s.conn, "starred_sessions", starRows); err != nil {
		return "", err
	}
	if err := insertRows(ctx, s.conn, "pinned_messages", pinRows); err != nil {
		return "", err
	}
	if s.hooks != nil && s.hooks.afterCurationInsert != nil {
		if err := s.hooks.afterCurationInsert(); err != nil {
			return "", err
		}
	}
	// Verify ownership immediately after insert and retract any row at version
	// whose session transferred to another archive concurrently.
	if len(insertedIDs) > 0 {
		postOwned, postForeign, err := s.classifyResidentSessions(ctx, insertedIDs)
		if err != nil {
			return "", err
		}
		var retract []string
		for _, id := range uniqueIDs(insertedIDs) {
			if postForeign[id] || !postOwned[id] {
				retract = append(retract, id)
				delete(owned, id)
				if postForeign[id] {
					foreign[id] = true
				}
			}
		}
		for batch := range idBatches(retract) {
			placeholders, idArgs := inArgs(batch)
			args := slices.Concat([]any{version}, idArgs)
			for _, table := range []string{"starred_sessions", "pinned_messages"} {
				if _, err := s.conn.ExecContext(ctx,
					"DELETE FROM "+table+" WHERE push_version = ? AND session_id IN ("+placeholders+")",
					args...); err != nil {
					return "", fmt.Errorf("retracting conflicted clickhouse %s rows: %w", table, err)
				}
			}
		}
	}
	fingerprint, err := desiredCurationFingerprintFromClassification(snap, owned, foreign)
	if err != nil {
		return "", err
	}
	// Clear older stars and pins only for sessions effectively owned by this
	// archive under the full (sessions, usage_session_snapshots, claims)
	// precedence so a newer competing claim or snapshot from another archive
	// never loses its stars or pins before its sessions row lands.
	if err := s.deleteOlderOwnedCuration(ctx, version); err != nil {
		return "", err
	}
	return fingerprint, nil
}

func (s *Sync) deleteOlderOwnedCuration(ctx context.Context, version uint64) error {
	rows, err := s.conn.QueryContext(ctx,
		"SELECT DISTINCT session_id FROM ("+
			"SELECT session_id FROM starred_sessions FINAL WHERE push_version < ? "+
			"UNION ALL "+
			"SELECT session_id FROM pinned_messages FINAL WHERE push_version < ?"+
			") WHERE session_id IN ("+
			"SELECT id FROM sessions FINAL WHERE source_archive_id = ? OR source_archive_id = '' "+
			"UNION ALL "+
			"SELECT id FROM "+usageSessionSnapshotTable+" FINAL WHERE source_archive_id = ? "+
			"UNION ALL "+
			"SELECT substring(key, length('"+sessionClaimKeyPrefix+"') + 1) AS id "+
			"FROM sync_metadata FINAL "+
			"WHERE startsWith(key, ?) AND value != '' AND splitByChar('\\t', value)[1] = ?"+
			")",
		version, version, s.archiveID, s.archiveID, sessionClaimKeyPrefix, s.archiveID)
	if err != nil {
		return fmt.Errorf("listing older owned clickhouse curation sessions: %w", err)
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scanning older owned clickhouse curation session: %w", err)
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(candidates) == 0 {
		return nil
	}
	owned, foreign, err := s.classifyResidentSessions(ctx, candidates)
	if err != nil {
		return err
	}
	var remove []string
	for _, id := range candidates {
		if owned[id] && !foreign[id] {
			remove = append(remove, id)
		}
	}
	for batch := range guardedIDBatches(remove, 3, sqlStringWorstBytes(sessionClaimKeyPrefix)+16) {
		placeholders, idArgs := inArgs(batch)
		keyPlaceholders, keyArgs := inArgs(claimKeys(batch))
		deleteArgs := slices.Concat(
			[]any{version},
			idArgs,
			foreignOwnershipGuardArgs(idArgs, keyArgs, s.archiveID),
		)
		where := " WHERE push_version < ? AND session_id IN (" + placeholders + ")" +
			foreignOwnershipGuardSQL("session_id", placeholders, keyPlaceholders)
		for _, table := range []string{"starred_sessions", "pinned_messages"} {
			if _, err := s.conn.ExecContext(ctx, "DELETE FROM "+table+where, deleteArgs...); err != nil {
				return fmt.Errorf("deleting older clickhouse %s rows: %w", table, err)
			}
		}
	}
	return nil
}
