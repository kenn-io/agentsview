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

// fingerprint hashes starred ids and pin id/note state so a note-only edit
// still refreshes.
func (snap curationSnapshot) fingerprint() (string, error) {
	pinned := make([]annotationdb.PinCurationEntry, 0, len(snap.pinsBySession))
	for _, pins := range snap.pinsBySession {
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
	payload := struct {
		Starred []string
		Pinned  []annotationdb.PinCurationEntry
	}{Starred: db.SortedCopy(snap.starred), Pinned: pinned}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding curation fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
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
// for this archive when the local in-scope curation state differs from
// what the last refresh wrote, or when a full push or newly pushed curated
// session may have transferred ownership to this archive. The stored
// fingerprint covers owned and foreign-owned resident sessions so unchanged
// foreign sessions stay idle on watch pushes, while unlanded sessions stay
// mismatched so the next push retries once they land.
func (s *Sync) refreshCurationIfChanged(ctx context.Context, version uint64, pushedIDs map[string]struct{}, full bool) error {
	snap, err := s.loadCurationSnapshot(ctx)
	if err != nil {
		return err
	}
	fingerprint, err := snap.fingerprint()
	if err != nil {
		return err
	}
	key := s.archiveKey(curationFingerprintKeyBase)
	stored, err := readMetadata(ctx, s.conn, key)
	if err != nil {
		return err
	}
	if stored[key] == fingerprint && !full && !snap.overlaps(pushedIDs) {
		return nil
	}
	written, err := s.replaceCuration(ctx, snap, version)
	if err != nil {
		return err
	}
	return writeMetadataVersion(ctx, s.conn, map[string]string{key: written}, version)
}

func (s *Sync) replaceCuration(
	ctx context.Context, snap curationSnapshot, version uint64,
) (string, error) {
	pinnedSessions := make([]string, 0, len(snap.pinsBySession))
	for id := range snap.pinsBySession {
		pinnedSessions = append(pinnedSessions, id)
	}
	owned, foreign, err := s.classifyResidentSessions(ctx, append(append([]string(nil), snap.starred...), pinnedSessions...))
	if err != nil {
		return "", err
	}
	// Record both owned rows (which this push writes) and foreign-owned rows
	// (which this archive cannot write) in the converged fingerprint, while
	// leaving unlanded sessions out so the next push retries once they land.
	written := curationSnapshot{pinsBySession: map[string][]db.PinnedMessage{}}
	var starRows, pinRows [][]any
	now := time.Now().UTC()
	for _, id := range db.SortedCopy(snap.starred) {
		if !owned[id] && !foreign[id] {
			continue
		}
		written.starred = append(written.starred, id)
		if owned[id] {
			starRows = append(starRows, []any{id, &now, version})
		}
	}
	for _, id := range db.SortedCopy(pinnedSessions) {
		if !owned[id] && !foreign[id] {
			continue
		}
		written.pinsBySession[id] = snap.pinsBySession[id]
		if owned[id] {
			for _, pin := range snap.pinsBySession[id] {
				pinRows = append(pinRows, pinnedMessageRow(pin, version))
			}
		}
	}
	fingerprint, err := written.fingerprint()
	if err != nil {
		return "", err
	}
	if err := insertRows(ctx, s.conn, "starred_sessions", starRows); err != nil {
		return "", err
	}
	if err := insertRows(ctx, s.conn, "pinned_messages", pinRows); err != nil {
		return "", err
	}
	for _, table := range []string{"starred_sessions", "pinned_messages"} {
		if _, err := s.conn.ExecContext(ctx,
			"DELETE FROM "+table+" WHERE push_version < ? AND session_id IN "+
				"(SELECT id FROM sessions FINAL WHERE source_archive_id = ?)",
			version, s.archiveID); err != nil {
			return "", fmt.Errorf("deleting older clickhouse %s rows: %w", table, err)
		}
	}
	return fingerprint, nil
}
