package clickhouse

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/vector"
)

// vectorProgressStride bounds how many sessions the delta scan examines
// between progress reports; every vector batch flush also reports.
const vectorProgressStride = 2000

// usageOnlyVectorsReason explains why a usage-only archive's push sends no
// vectors.
const usageOnlyVectorsReason = "usage-only archive keeps no vectors"

// vectorCompleteMarker is the vector_push_state session_id (never a real
// session id) recording this archive's clean generation-wide pass.
const vectorCompleteMarker = ""

// pushVectors replicates the local active embedding generation into the
// mirror for this archive: it pushes sessions whose aggregate document hash
// changed and evicts vector state for sessions the mirror no longer holds
// for this archive. It is a no-op (Skipped) when no source is attached or
// the local index has no active generation.
//
// Ownership is by source archive id, the same rule the session tables use:
// a session is pushed only when this archive's session row is resident in
// the mirror, and evicted when its state row outlives that residency. There
// are no per-row owner markers to adjudicate.
//
// scope, when non-nil, limits the reconciliation to those session ids (a
// change-triggered watch push); eviction and vector-only changes then wait
// for the next generation-wide push. A scoped push promotes itself to
// generation-wide until this archive has recorded one clean generation-wide
// pass over the generation (first push, tables recreated, or an earlier
// pass interrupted or deferred sessions), so a partial generation is always
// completed by the next push rather than only when its sessions change.
// fullSince, when nonzero, marks a full push: every session's vectors are
// re-sent, repairing state rows that wrongly report a session current, except
// sessions whose state row this push already wrote (version fullSince or
// later) with the current hash, so a resumed full push keeps its progress.
// repair re-sends only the sessions it names. failed names sessions whose
// session-phase push failed this run; their vectors are deferred so vector
// rows never run ahead of the session rows.
func (s *Sync) pushVectors(
	ctx context.Context, fullSince uint64, repair []string, scope []string,
	failed map[string]struct{}, onProgress func(storage.PushProgress),
) (storage.VectorPushResult, error) {
	var res storage.VectorPushResult
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return res, err
	} else if superseded {
		res.Skipped, res.SkippedReason = true, "superseded by a newer full push"
		return res, nil
	}
	if s.local.ArchiveContent().UsageOnly() {
		res.Skipped, res.SkippedReason = true, usageOnlyVectorsReason
		return res, s.clearUsageOnlyVectors(ctx)
	}
	if s.vectorSource == nil {
		res.Skipped, res.SkippedReason = true, "no vector source configured"
		return res, nil
	}
	if scope != nil && len(scope) == 0 {
		if len(s.evictedVectorSessions) > 0 {
			export, err := s.beginVectorExport(ctx, scope, &res)
			if err != nil {
				return res, vectorPhaseError(err)
			}
			gen := export.Generation()
			_ = export.Close()
			res.GenerationID = vectorGenerationID(gen.Fingerprint)
			res.SessionsEvicted = len(s.evictedVectorSessions[gen.Fingerprint])
		}
		log.Printf("clickhouse vector push: no changed sessions; deferring reconciliation to the next generation-wide push")
		return res, nil
	}
	export, err := s.beginVectorExport(ctx, scope, &res)
	if err != nil {
		return res, vectorPhaseError(err)
	}
	defer func() {
		if export != nil {
			_ = export.Close()
		}
	}()
	gen := export.Generation()
	res.GenerationID = vectorGenerationID(gen.Fingerprint)

	if scope != nil {
		completed, err := s.archiveCompletedGeneration(ctx, gen.Fingerprint)
		if err != nil {
			return res, err
		}
		if !completed {
			log.Printf("clickhouse vector push: this archive has not completed a generation-wide pass over %q; promoting scoped push to generation-wide reconciliation",
				gen.Fingerprint)
			_ = export.Close()
			scope = nil
			export, err = s.beginVectorExport(ctx, nil, &res)
			if err != nil {
				return res, vectorPhaseError(err)
			}
			gen = export.Generation()
		}
	}
	if scope == nil {
		if err := s.ensureVectorGeneration(ctx, gen); err != nil {
			return res, err
		}
	}

	local, err := export.SessionDocHashes(ctx, scope)
	if err != nil {
		return res, fmt.Errorf("reading local vector doc hashes: %w", err)
	}
	state, err := s.readVectorPushState(ctx, gen.Fingerprint, scope)
	if err != nil {
		return res, err
	}
	candidates := make([]string, 0, len(local)+len(state))
	for id := range local {
		candidates = append(candidates, id)
	}
	for id := range state {
		if _, inLocal := local[id]; !inLocal {
			candidates = append(candidates, id)
		}
	}
	resident, err := s.archiveResidentSessionIDs(ctx, candidates)
	if err != nil {
		return res, err
	}
	log.Printf("clickhouse vector push: comparing %d local session(s) against %d mirror state row(s) for generation %s",
		len(local), len(state), gen.Fingerprint)

	examined := 0
	report := func() {
		if onProgress == nil {
			return
		}
		onProgress(storage.PushProgress{
			Phase:               "vectors",
			VectorSessionsDone:  examined,
			VectorSessionsTotal: len(local),
			VectorChunksPushed:  res.ChunksPushed,
		})
	}
	batch := s.newVectorBatch(gen.Fingerprint)
	superseded := false
	flush := func() error {
		if batch.empty() {
			return nil
		}
		if err := s.flushVectorBatch(ctx, batch); err != nil {
			if errors.Is(err, errVectorRunSuperseded) {
				superseded = true
				batch.reset()
				return nil
			}
			return err
		}
		res.SessionsPushed += len(batch.sessions)
		res.DocsPushed += len(batch.docRows)
		res.ChunksPushed += len(batch.chunkRows)
		batch.reset()
		report()
		return nil
	}
	var evict []string
	evictObserved := make(map[string]uint64)
	changedExamined := 0
	for sessionID, agg := range local {
		examined++
		if examined%vectorProgressStride == 0 {
			report()
		}
		prev, hasState := state[sessionID]
		if !resident[sessionID] {
			// The session phase did not push this session (out of the
			// project scope, or never mirrored). Stale vector state for it
			// is evicted below; nothing new is written.
			if hasState {
				evict = append(evict, sessionID)
				evictObserved[sessionID] = prev.version
			}
			continue
		}
		if hasState && prev.hash == agg && !slices.Contains(repair, sessionID) &&
			(fullSince == 0 || prev.version >= fullSince) {
			res.SessionsUnchanged++
			continue
		}
		if _, isFailed := failed[sessionID]; isFailed {
			res.DeferSession(sessionID)
			continue
		}
		changedExamined++
		if changedExamined == 1 || changedExamined%vectorProgressStride == 0 {
			if isSup, err := s.isRunSuperseded(ctx); err != nil {
				return res, err
			} else if isSup {
				superseded = true
				break
			}
		}
		docs, exportHash, err := export.SessionDocs(ctx, sessionID)
		if err != nil {
			return res, fmt.Errorf("reading local docs for session %s: %w", sessionID, err)
		}
		// The export hash covers exactly the docs read above, in the same
		// local snapshot. A mismatch with the delta-scan hash means the
		// local index changed between the scan and this export (an
		// embeddings rebuild refilling the generation) and the docs may be
		// a partial view. Defer: the next push re-derives the delta from
		// the settled index.
		if exportHash != agg {
			res.DeferSession(sessionID)
			continue
		}
		batch.add(sessionID, agg, docs)
		batch.recordPrevStateVersion(sessionID, prev.version)
		// A full or repair push must send every row. A session without a
		// state row has at most what an interrupted first push left, so
		// reading the mirror for it would seldom save a write.
		if hasState && fullSince == 0 && !slices.Contains(repair, sessionID) {
			batch.compare = append(batch.compare, sessionID)
		}
		if batch.full() {
			if err := flush(); err != nil {
				return res, err
			}
			if superseded {
				break
			}
		}
	}
	if !superseded {
		if err := flush(); err != nil {
			return res, err
		}
	}
	if superseded {
		res.Skipped = true
		res.SkippedReason = "superseded by a newer push"
		log.Printf("clickhouse vector push: superseded by a newer push; skipping remaining embeddings and state updates")
		return res, nil
	}
	report()

	for sessionID, st := range state {
		if _, inLocal := local[sessionID]; inLocal {
			continue
		}
		if _, isFailed := failed[sessionID]; isFailed {
			res.DeferSession(sessionID)
			continue
		}
		evict = append(evict, sessionID)
		evictObserved[sessionID] = st.version
	}
	if isSup, err := s.isRunSuperseded(ctx); err != nil {
		return res, err
	} else if isSup {
		res.Skipped = true
		res.SkippedReason = "superseded by a newer full push"
		return res, nil
	}
	if err := s.evictVectorSessionsWithObserved(ctx, gen.Fingerprint, evict, evictObserved); err != nil {
		if errors.Is(err, errVectorRunSuperseded) {
			res.Skipped = true
			res.SkippedReason = "superseded by a newer full push"
			return res, nil
		}
		return res, err
	}
	evictedSet := make(map[string]struct{}, len(evict))
	for _, id := range evict {
		evictedSet[id] = struct{}{}
	}
	res.SessionsEvicted += len(evict)
	for id := range s.evictedVectorSessions[gen.Fingerprint] {
		if _, already := evictedSet[id]; !already {
			res.SessionsEvicted++
		}
	}
	if scope == nil && res.SessionsDeferred == 0 {
		if isSup, err := s.isRunSuperseded(ctx); err != nil {
			return res, err
		} else if isSup {
			res.Skipped = true
			res.SkippedReason = "superseded by a newer full push"
			return res, nil
		}
		if err := insertRows(ctx, s.conn, "vector_push_state", [][]any{{
			s.archiveID, gen.Fingerprint, vectorCompleteMarker, "", s.nextPushVersion(),
		}}); err != nil {
			return res, err
		}
	}
	log.Printf("clickhouse vector push: %d session(s) pushed, %d unchanged, %d deferred, %d evicted, %d chunks",
		res.SessionsPushed, res.SessionsUnchanged, res.SessionsDeferred,
		res.SessionsEvicted, res.ChunksPushed)
	return res, nil
}

// errVectorPhaseSkipped marks a beginVectorExport miss that is not a
// failure: res is already marked Skipped and the phase returns cleanly.
var errVectorPhaseSkipped = errors.New("vector phase skipped")

// errVectorRunSuperseded reports that a concurrent same-archive push superseded
// this push while exporting or writing embeddings.
var errVectorRunSuperseded = errors.New("vector push superseded by a newer push")

// vectorPhaseError maps a skipped export to a clean return and passes any
// other error through.
func vectorPhaseError(err error) error {
	if errors.Is(err, errVectorPhaseSkipped) {
		return nil
	}
	return err
}

// beginVectorExport opens the local export for scope. It returns an error
// wrapping errVectorPhaseSkipped, with res marked Skipped, when the local
// index is not ready or has no active generation; the export is non-nil
// whenever the error is nil.
func (s *Sync) beginVectorExport(
	ctx context.Context, scope []string, res *storage.VectorPushResult,
) (storage.VectorExport, error) {
	export, hasGen, err := s.vectorSource.BeginExport(ctx, scope)
	if errors.Is(err, storage.ErrVectorSourceNotReady) {
		res.Skipped, res.SkippedReason = true, err.Error()
		log.Printf("clickhouse vector push: skipped: %v", err)
		return nil, errVectorPhaseSkipped
	}
	if err != nil {
		return nil, fmt.Errorf("resolving local vector generation: %w", err)
	}
	if !hasGen {
		res.Skipped, res.SkippedReason = true, "no active local generation"
		return nil, errVectorPhaseSkipped
	}
	if export == nil {
		return nil, errors.New("resolving local vector generation: BeginExport returned a nil export")
	}
	return export, nil
}

// vectorGenerationRegistered reports whether the mirror holds a
// vector_generations row for fingerprint.
func (s *Sync) vectorGenerationRegistered(ctx context.Context, fingerprint string) (bool, error) {
	return s.rowExists(ctx, "vector generation",
		`SELECT count() FROM vector_generations WHERE fingerprint = ?`, fingerprint)
}

// vectorGenerationID folds a generation fingerprint into the nonzero int64
// the watch orchestrator memoizes to decide whether a scoped push may stay
// scoped. ClickHouse keys generations by fingerprint, so the id is derived
// from it rather than allocated.
func vectorGenerationID(fingerprint string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(fingerprint))
	return int64(h.Sum64()>>1) | 1
}

// rowExists runs a count() query and reports whether it found any row.
func (s *Sync) rowExists(ctx context.Context, what, query string, args ...any) (bool, error) {
	var n int
	if err := s.conn.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("reading clickhouse %s: %w", what, err)
	}
	return n > 0, nil
}

// archiveCompletedGeneration reports whether this archive has recorded a
// clean generation-wide pass over the generation.
func (s *Sync) archiveCompletedGeneration(ctx context.Context, fingerprint string) (bool, error) {
	return s.rowExists(ctx, "vector completion marker", `
		SELECT count() FROM vector_push_state
		WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id = ?`,
		s.archiveID, fingerprint, vectorCompleteMarker)
}

// ensureVectorGeneration registers gen when the mirror does not hold it.
// Machines with matching embedding configs share one generation.
func (s *Sync) ensureVectorGeneration(ctx context.Context, gen storage.VectorGenerationInfo) error {
	registered, err := s.vectorGenerationRegistered(ctx, gen.Fingerprint)
	if err != nil || registered {
		return err
	}
	now := time.Now().UTC()
	return insertRows(ctx, s.conn, "vector_generations", [][]any{{
		gen.Fingerprint, gen.Model, int64(gen.Dimension), &now, newPushVersion(),
	}})
}

// clearUsageOnlyVectors removes every vector row this archive recorded, in
// every generation, once the local archive keeps usage only: the mirror
// must not keep serving transcript text the archive no longer holds. Rows
// another archive still records for the same session survive, as in any
// eviction, and this archive's completion markers go so a later push with
// vectors re-enabled starts generation-wide.
func (s *Sync) clearUsageOnlyVectors(ctx context.Context) error {
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return errVectorRunSuperseded
	}
	evict, err := s.archiveVectorSessions(ctx)
	if err != nil {
		return err
	}
	byGeneration := map[string][]string{}
	for _, o := range evict {
		byGeneration[o.fingerprint] = append(byGeneration[o.fingerprint], o.sessionID)
	}
	for fingerprint, sessionIDs := range byGeneration {
		if err := s.evictVectorSessions(ctx, fingerprint, sessionIDs); err != nil {
			return err
		}
	}
	// Documents outlive chunks when a push stopped after inserting them or
	// an eviction stopped between its two deletes; neither state nor chunks
	// lead back to them, so sweep only sessions currently owned by this
	// archive across sessions, usage_session_snapshots, and write claims.
	orphanCandidates, err := func() ([]string, error) {
		orphanRows, err := s.conn.QueryContext(ctx, `
			SELECT DISTINCT session_id FROM vector_documents
			WHERE session_id IN (SELECT id FROM sessions FINAL WHERE source_archive_id = ?)
			  AND session_id NOT IN (SELECT session_id FROM vector_chunks)`,
			s.archiveID)
		if err != nil {
			return nil, fmt.Errorf("listing clickhouse orphaned vector document sessions: %w", err)
		}
		defer orphanRows.Close()
		var ids []string
		for orphanRows.Next() {
			var id string
			if err := orphanRows.Scan(&id); err != nil {
				return nil, fmt.Errorf("scanning clickhouse orphaned vector document session: %w", err)
			}
			ids = append(ids, id)
		}
		if err := orphanRows.Err(); err != nil {
			return nil, fmt.Errorf("reading clickhouse orphaned vector document sessions: %w", err)
		}
		return ids, nil
	}()
	if err != nil {
		return err
	}
	if len(orphanCandidates) > 0 {
		resident, err := s.archiveResidentSessionIDs(ctx, orphanCandidates)
		if err != nil {
			return err
		}
		ownedOrphans := make([]string, 0, len(resident))
		for _, id := range orphanCandidates {
			if resident[id] {
				ownedOrphans = append(ownedOrphans, id)
			}
		}
		for batch := range idBatches(ownedOrphans) {
			placeholders, idArgs := inArgs(batch)
			keyPlaceholders, keyArgs := inArgs(claimKeys(batch))
			var maxDocVer uint64
			if err := s.conn.QueryRowContext(ctx,
				"SELECT coalesce(max(push_version), toUInt64(0)) FROM vector_documents WHERE session_id IN ("+placeholders+")",
				idArgs...,
			).Scan(&maxDocVer); err != nil {
				return fmt.Errorf("reading clickhouse orphaned vector document versions: %w", err)
			}
			if maxDocVer == 0 {
				continue
			}
			if superseded, err := s.isRunSuperseded(ctx); err != nil {
				return err
			} else if superseded {
				return errVectorRunSuperseded
			}
			guardSQL, guardArgs := runGuardPredicate(s.runGuard)
			if _, err := s.conn.ExecContext(ctx,
				"DELETE FROM vector_documents"+
					" WHERE session_id IN ("+placeholders+")"+
					" AND push_version <= ?"+
					" AND session_id NOT IN (SELECT session_id FROM vector_chunks WHERE session_id IN ("+placeholders+"))"+
					" AND session_id NOT IN (SELECT id FROM sessions FINAL WHERE id IN ("+placeholders+") AND source_archive_id != '' AND source_archive_id != ?)"+
					" AND session_id NOT IN (SELECT id FROM "+usageSessionSnapshotTable+" FINAL WHERE id IN ("+placeholders+") AND source_archive_id != '' AND source_archive_id != ?)"+
					" AND session_id NOT IN (SELECT substring(key, length('"+sessionClaimKeyPrefix+"') + 1) FROM sync_metadata FINAL WHERE key IN ("+keyPlaceholders+") AND value != '' AND splitByChar('\\t', value)[1] != ?)"+
					guardSQL,
				slices.Concat(
					idArgs, []any{maxDocVer},
					idArgs,
					idArgs, []any{s.archiveID},
					idArgs, []any{s.archiveID},
					keyArgs, []any{s.archiveID},
					guardArgs,
				)...); err != nil {
				return fmt.Errorf("clearing clickhouse orphaned vector documents: %w", err)
			}
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return errVectorRunSuperseded
	}
	guardSQL, guardArgs := runGuardPredicate(s.runGuard)
	if _, err := s.conn.ExecContext(ctx,
		"DELETE FROM vector_push_state WHERE source_archive_id = ? AND session_id = ?"+guardSQL,
		append([]any{s.archiveID, vectorCompleteMarker}, guardArgs...)...); err != nil {
		return fmt.Errorf("clearing clickhouse vector completion markers: %w", err)
	}
	if len(evict) > 0 {
		log.Printf("clickhouse vector push: usage-only archive; evicted vectors for %d session(s)", len(evict))
	}
	return nil
}

// archiveVectorSession is one (generation, session) pair this archive has
// recorded in vector_push_state.
type archiveVectorSession struct{ fingerprint, sessionID string }

// archiveVectorSessions lists every (generation, session) pair this archive
// is answerable for: pairs it recorded in vector_push_state, plus pairs that
// hold chunks for a session whose row this archive pushed. The second set
// catches a session push interrupted after its chunks landed but before its
// state row, which no later push would otherwise revisit once the archive
// keeps usage only.
func (s *Sync) archiveVectorSessions(ctx context.Context) ([]archiveVectorSession, error) {
	rows, err := s.conn.QueryContext(ctx, `
		SELECT generation_fingerprint, session_id FROM vector_push_state
		WHERE source_archive_id = ? AND session_id <> ?
		UNION DISTINCT
		SELECT c.generation_fingerprint, c.session_id FROM vector_chunks c
		WHERE c.session_id IN (SELECT id FROM sessions WHERE source_archive_id = ?)`,
		s.archiveID, vectorCompleteMarker, s.archiveID)
	if err != nil {
		return nil, fmt.Errorf("listing clickhouse archive vector sessions: %w", err)
	}
	defer rows.Close()
	var out []archiveVectorSession
	for rows.Next() {
		var o archiveVectorSession
		if err := rows.Scan(&o.fingerprint, &o.sessionID); err != nil {
			return nil, fmt.Errorf("scanning clickhouse archive vector session: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// vectorSessionState is one session's vector_push_state row.
type vectorSessionState struct {
	hash    string
	version uint64
}

// readVectorPushState returns this archive's per-session aggregate hashes
// and their push versions for the generation, limited to scope when non-nil.
// The completion marker row is not a session and is excluded.
func (s *Sync) readVectorPushState(
	ctx context.Context, fingerprint string, scope []string,
) (map[string]vectorSessionState, error) {
	state := map[string]vectorSessionState{}
	read := func(where string, args []any) error {
		rows, err := s.conn.QueryContext(ctx, `
			SELECT session_id, doc_agg_hash, push_version FROM vector_push_state
			WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id <> ?`+where,
			append([]any{s.archiveID, fingerprint, vectorCompleteMarker}, args...)...)
		if err != nil {
			return fmt.Errorf("reading clickhouse vector push state: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var st vectorSessionState
			if err := rows.Scan(&id, &st.hash, &st.version); err != nil {
				return fmt.Errorf("scanning clickhouse vector push state: %w", err)
			}
			state[id] = st
		}
		return rows.Err()
	}
	if scope == nil {
		return state, read("", nil)
	}
	for batch := range idBatches(uniqueIDs(scope)) {
		placeholders, args := inArgs(batch)
		if err := read(" AND session_id IN ("+placeholders+")", args); err != nil {
			return nil, err
		}
	}
	return state, nil
}

// archiveResidentSessionIDs reports which of ids are effectively owned by this
// archive in the mirror (accounting for newer foreign usage snapshots and
// active write claims in sync_metadata, not just the sessions table).
//
// The filter cannot use the sessions sorting key, and a batch of ids in map
// order spreads over nearly every granule, so each batched read scans almost
// the whole table. When ids need more than one batch, as on a
// generation-wide pass, one read of the archive's ids and versions costs about
// as much as a single batch, followed by one lightweight foreign snapshot/claim
// check with no transcript summaries loaded.
func (s *Sync) archiveResidentSessionIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	ids = uniqueIDs(ids)
	resident := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return resident, nil
	}
	query, args := "SELECT id, push_version FROM sessions FINAL WHERE source_archive_id = ?", []any{s.archiveID}
	if len(ids) <= idBatchSize {
		placeholders, idArgs := inArgs(ids)
		query += " AND id IN (" + placeholders + ")"
		args = append(args, idArgs...)
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	rows, err := s.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse vector resident sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sessVersions := make(map[string]uint64, len(ids))
	candidates := make([]string, 0, len(ids))
	for rows.Next() {
		var id string
		var sessVer uint64
		if err := rows.Scan(&id, &sessVer); err != nil {
			return nil, fmt.Errorf("scanning clickhouse vector resident session: %w", err)
		}
		if wanted[id] {
			sessVersions[id] = sessVer
			candidates = append(candidates, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading clickhouse vector resident sessions: %w", err)
	}
	if len(candidates) == 0 {
		return resident, nil
	}

	// Check in one lightweight query whether any candidate has a higher-version
	// foreign usage_session_snapshots row or sync_metadata write claim. Because
	// sessions outranks snapshots and claims on equal push_version, only a
	// strictly higher foreign push_version can override our sessions row.
	var overrideQuery string
	var overrideArgs []any
	if len(candidates) <= idBatchSize {
		placeholders, idArgs := inArgs(candidates)
		keyPlaceholders, keyArgs := inArgs(claimKeys(candidates))
		overrideQuery = "SELECT id, max(push_version) FROM (" +
			"SELECT id, push_version FROM " + usageSessionSnapshotTable + " FINAL" +
			" WHERE id IN (" + placeholders + ") AND source_archive_id != '' AND source_archive_id != ?" +
			" UNION ALL " +
			"SELECT substring(key, length('" + sessionClaimKeyPrefix + "') + 1) AS id, push_version" +
			" FROM sync_metadata FINAL" +
			" WHERE key IN (" + keyPlaceholders + ") AND value != '' AND splitByChar('\\t', value)[1] != ?" +
			") GROUP BY id"
		overrideArgs = slices.Concat(idArgs, []any{s.archiveID}, keyArgs, []any{s.archiveID})
	} else {
		overrideQuery = "SELECT id, max(push_version) FROM (" +
			"SELECT id, push_version FROM " + usageSessionSnapshotTable + " FINAL" +
			" WHERE source_archive_id != '' AND source_archive_id != ?" +
			" UNION ALL " +
			"SELECT substring(key, length('" + sessionClaimKeyPrefix + "') + 1) AS id, push_version" +
			" FROM sync_metadata FINAL" +
			" WHERE startsWith(key, ?) AND value != '' AND splitByChar('\\t', value)[1] != ?" +
			") GROUP BY id"
		overrideArgs = []any{s.archiveID, sessionClaimKeyPrefix, s.archiveID}
	}
	foreignMaxVer := make(map[string]uint64)
	if err := func() error {
		ovRows, err := s.conn.QueryContext(ctx, overrideQuery, overrideArgs...)
		if err != nil {
			return fmt.Errorf("reading clickhouse vector foreign ownership overrides: %w", err)
		}
		defer func() { _ = ovRows.Close() }()
		for ovRows.Next() {
			var id string
			var ver uint64
			if err := ovRows.Scan(&id, &ver); err != nil {
				return fmt.Errorf("scanning clickhouse vector foreign ownership override: %w", err)
			}
			if _, ok := sessVersions[id]; ok {
				foreignMaxVer[id] = ver
			}
		}
		return ovRows.Err()
	}(); err != nil {
		return nil, err
	}

	var maybeOverridden []string
	for _, id := range candidates {
		if foreignVer, overridden := foreignMaxVer[id]; overridden && foreignVer > sessVersions[id] {
			maybeOverridden = append(maybeOverridden, id)
			continue
		}
		resident[id] = true
	}
	// Resolve any rare foreign-override candidates against the full precedence
	// rules in case this archive also holds an even higher-version claim.
	if len(maybeOverridden) > 0 {
		owned, foreign, err := s.classifyResidentSessions(ctx, maybeOverridden)
		if err != nil {
			return nil, err
		}
		for _, id := range maybeOverridden {
			if owned[id] && !foreign[id] {
				resident[id] = true
			}
		}
	}
	return resident, nil
}

// vectorBatchSessions bounds the sessions one vector flush covers. Their ids
// appear in the flush's IN lists, so the bound keeps those statements under
// max_query_size.
const vectorBatchSessions = idBatchSize

// vectorBatchBytes bounds the estimated document text and embedding payload
// one flush holds in memory. A single session larger than the bound flushes
// alone.
const vectorBatchBytes = 32 << 20

// vectorBatch accumulates the rows of several sessions so one flush writes
// them with a fixed number of statements.
type vectorBatch struct {
	fingerprint  string
	maxSessions  int
	sessions     []string
	stateHashes  []string
	prevStateVer map[string]uint64
	// compare names the sessions whose rows the flush checks against the
	// mirror, to send only those that differ.
	compare   []string
	docRows   []vectorDocRow
	chunkRows []vectorChunkRow
	// keys holds the key of every document and chunk the sessions hold,
	// whether or not the flush sends its row, for the flush's DELETEs to
	// spare.
	keys  []vectorFlushKey
	bytes int
}

// vectorDocIdentity is a vector_documents row without its content, which
// contentHash stands for. Two rows with equal identities store the same
// values.
type vectorDocIdentity struct {
	docKey, sessionID, sourceUUID string
	ordinal, ordinalEnd           int64
	subordinate                   bool
	offsets, contentHash          string
}

type vectorDocRow struct {
	vectorDocIdentity
	content string
}

type vectorChunkRow struct {
	docKey     string
	chunkIndex int64
	sessionID  string
	embedding  []float32
}

// vectorChunkIdentity is a vector_chunks row of one generation with its
// embedding replaced by the embedding's hash.
type vectorChunkIdentity struct {
	docKey        string
	chunkIndex    int64
	sessionID     string
	embeddingHash string
}

func (r vectorChunkRow) identity() vectorChunkIdentity {
	return vectorChunkIdentity{r.docKey, r.chunkIndex, r.sessionID, vectorEmbeddingHash(r.embedding)}
}

// vectorEmbeddingHashSQL hashes the embedding column as vectorEmbeddingHash
// does. hex writes a Float32 as its four little-endian bytes, zeros included.
const vectorEmbeddingHashSQL = "hex(SHA256(arrayStringConcat(arrayMap(x -> hex(x), embedding))))"

func vectorEmbeddingHash(embedding []float32) string {
	// Append fails only for types without a fixed size.
	raw, _ := binary.Append(nil, binary.LittleEndian, embedding)
	return fmt.Sprintf("%X", sha256.Sum256(fmt.Appendf(nil, "%X", raw)))
}

// vectorFlushKey is the key of one row a flush's sessions hold: a document's when
// chunk is -1, else one of its chunks'. Sorted by (docKey, chunk), a
// document's key comes just before its chunks' keys.
type vectorFlushKey struct {
	docKey    string
	chunk     int
	sessionID string
}

func compareVectorFlushKeys(a, b vectorFlushKey) int {
	return cmp.Or(strings.Compare(a.docKey, b.docKey), cmp.Compare(a.chunk, b.chunk))
}

// literal returns k as an element of the flush's vector_flushed_docs or
// vector_flushed_chunks parameter.
func (k vectorFlushKey) literal() string {
	if k.chunk < 0 {
		return "(" + chStringLiteral(k.sessionID) + "," + chStringLiteral(k.docKey) + ")"
	}
	return "(" + chStringLiteral(k.docKey) + "," + strconv.Itoa(k.chunk) + ")"
}

func (s *Sync) newVectorBatch(fingerprint string) *vectorBatch {
	maxSessions := vectorBatchSessions
	if s.vectorBatchSessions > 0 {
		maxSessions = s.vectorBatchSessions
	}
	return &vectorBatch{
		fingerprint:  fingerprint,
		maxSessions:  maxSessions,
		prevStateVer: make(map[string]uint64),
	}
}

// add queues one session's documents and chunks.
func (b *vectorBatch) add(sessionID, aggHash string, docs []storage.VectorPushDoc) {
	b.sessions = append(b.sessions, sessionID)
	b.stateHashes = append(b.stateHashes, aggHash)
	for _, doc := range docs {
		offsets := doc.OffsetsJSON
		if offsets == "" {
			offsets = "[]"
		}
		b.docRows = append(b.docRows, vectorDocRow{
			docKey: doc.DocKey, sessionID: doc.SessionID, sourceUUID: doc.SourceUUID,
			ordinal: int64(doc.Ordinal), ordinalEnd: int64(doc.OrdinalEnd),
			subordinate: doc.Subordinate, offsets: offsets, contentHash: doc.ContentHash,
			content: doc.Content,
		})
		b.keys = append(b.keys, vectorFlushKey{docKey: doc.DocKey, chunk: -1, sessionID: doc.SessionID})
		b.bytes += len(doc.DocKey) + len(doc.SessionID) + len(doc.SourceUUID) +
			len(offsets) + len(doc.Content) + len(doc.ContentHash)
		for _, chunk := range doc.Chunks {
			b.chunkRows = append(b.chunkRows, vectorChunkRow{
				docKey: doc.DocKey, chunkIndex: int64(chunk.ChunkIndex),
				sessionID: sessionID, embedding: chunk.Embedding,
			})
			b.keys = append(b.keys, vectorFlushKey{docKey: doc.DocKey, chunk: chunk.ChunkIndex, sessionID: sessionID})
			b.bytes += len(doc.DocKey) + len(sessionID) + 4*len(chunk.Embedding)
		}
	}
}

func (b *vectorBatch) recordPrevStateVersion(sessionID string, prevVer uint64) {
	if b.prevStateVer == nil {
		b.prevStateVer = make(map[string]uint64)
	}
	b.prevStateVer[sessionID] = prevVer
}

func (b *vectorBatch) empty() bool { return len(b.sessions) == 0 }

func (b *vectorBatch) full() bool {
	return len(b.sessions) >= b.maxSessions || b.bytes >= vectorBatchBytes
}

func (b *vectorBatch) reset() {
	b.sessions, b.stateHashes, b.compare = b.sessions[:0], b.stateHashes[:0], b.compare[:0]
	clear(b.prevStateVer)
	b.docRows, b.chunkRows = nil, nil
	b.keys = nil
	b.bytes = 0
}

// filter retains only sessions present in keep and returns any dropped IDs.
func (b *vectorBatch) filter(keep map[string]bool) []string {
	var dropped []string
	keptSessions := b.sessions[:0]
	keptHashes := b.stateHashes[:0]
	for i, id := range b.sessions {
		if keep[id] {
			keptSessions = append(keptSessions, id)
			keptHashes = append(keptHashes, b.stateHashes[i])
		} else {
			dropped = append(dropped, id)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	b.sessions = keptSessions
	b.stateHashes = keptHashes
	b.compare = slices.DeleteFunc(b.compare, func(id string) bool { return !keep[id] })
	b.docRows = slices.DeleteFunc(b.docRows, func(r vectorDocRow) bool { return !keep[r.sessionID] })
	b.chunkRows = slices.DeleteFunc(b.chunkRows, func(r vectorChunkRow) bool { return !keep[r.sessionID] })
	b.keys = slices.DeleteFunc(b.keys, func(k vectorFlushKey) bool { return !keep[k.sessionID] })
	return dropped
}

// dropMirroredVectorRows removes from b every document and chunk row of its
// compare sessions that the mirror already holds with the same values. It
// compares stored values, not push state or versions, because the rows may be
// from an interrupted flush or another archive: a document can be current
// while this generation's chunks still embed its old text. b.keys keeps the
// dropped rows' keys, so the flush's DELETEs spare the mirror's copies.
//
// The filters are in PREWHERE because final = 1 otherwise reads the embedding
// of every row in the key range before filtering. That is safe under FINAL:
// doc_key names the session, so every version of a row passes or fails alike.
func (s *Sync) dropMirroredVectorRows(ctx context.Context, b *vectorBatch) error {
	if len(b.compare) == 0 {
		return nil
	}
	keys, params := vectorKeyCondition(b.compare)
	params["vector_compare_sessions"] = chStringArrayLiteral(b.compare)
	params["vector_compare_fingerprint"] = chParamString(b.fingerprint)
	ctx = chdriver.Context(ctx, chdriver.WithParameters(params))

	docs, err := readVectorIdentities(ctx, s.conn, `
		SELECT doc_key, session_id, source_uuid, ordinal, ordinal_end, subordinate, offsets, content_hash, push_version
		FROM vector_documents
		PREWHERE session_id IN {vector_compare_sessions:Array(String)} AND `+keys,
		func(d *vectorDocIdentity, ver *uint64) []any {
			return []any{
				&d.docKey, &d.sessionID, &d.sourceUUID, &d.ordinal, &d.ordinalEnd,
				&d.subordinate, &d.offsets, &d.contentHash, ver,
			}
		},
		func(d vectorDocIdentity, ver uint64) bool {
			prevVer := b.prevStateVer[d.sessionID]
			return prevVer > 0 && ver <= prevVer
		})
	if err != nil {
		return fmt.Errorf("comparing clickhouse vector documents for %d session(s): %w", len(b.compare), err)
	}
	chunks, err := readVectorIdentities(ctx, s.conn, `
		SELECT doc_key, chunk_index, session_id, `+vectorEmbeddingHashSQL+`, push_version
		FROM vector_chunks
		PREWHERE generation_fingerprint = {vector_compare_fingerprint:String}
		  AND session_id IN {vector_compare_sessions:Array(String)} AND `+keys,
		func(c *vectorChunkIdentity, ver *uint64) []any {
			return []any{&c.docKey, &c.chunkIndex, &c.sessionID, &c.embeddingHash, ver}
		},
		func(c vectorChunkIdentity, ver uint64) bool {
			prevVer := b.prevStateVer[c.sessionID]
			return prevVer > 0 && ver <= prevVer
		})
	if err != nil {
		return fmt.Errorf("comparing clickhouse vector chunks for %d session(s): %w", len(b.compare), err)
	}
	b.docRows = slices.DeleteFunc(b.docRows, func(r vectorDocRow) bool {
		return docs[r.vectorDocIdentity]
	})
	if len(chunks) > 0 {
		b.chunkRows = slices.DeleteFunc(b.chunkRows, func(r vectorChunkRow) bool {
			return chunks[r.identity()]
		})
	}
	return nil
}

// readVectorIdentities returns the set of rows query selects that satisfy
// accept, each scanned into the fields that fields returns alongside its
// push_version.
func readVectorIdentities[T comparable](
	ctx context.Context, conn *sql.DB, query string,
	fields func(*T, *uint64) []any, accept func(T, uint64) bool,
) (map[T]bool, error) {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[T]bool{}
	for rows.Next() {
		var row T
		var ver uint64
		if err := rows.Scan(fields(&row, &ver)...); err != nil {
			return nil, err
		}
		if accept(row, ver) {
			held[row] = true
		}
	}
	return held, rows.Err()
}

// flushVectorBatch brings the mirror's documents, chunks, and push state for
// the batch's sessions up to date under one push version. Rows the mirror
// already holds are dropped first (dropMirroredVectorRows). The rest are
// inserted, then the rows the sessions no longer hold are deleted, then the
// state rows land, so an interrupted flush leaves every batch session's state
// row behind and the next push repeats those sessions instead of trusting
// half-written ones.
func (s *Sync) retractVectorRowsAtVersion(ctx context.Context, sessionIDs []string, version uint64) error {
	for batch := range idBatches(uniqueIDs(sessionIDs)) {
		placeholders, idArgs := inArgs(batch)
		args := slices.Concat([]any{version}, idArgs)
		for _, table := range []string{"vector_chunks", "vector_documents"} {
			if _, err := s.conn.ExecContext(ctx,
				"DELETE FROM "+table+" WHERE push_version = ? AND session_id IN ("+placeholders+")",
				args...); err != nil {
				return fmt.Errorf("retracting conflicted clickhouse %s rows: %w", table, err)
			}
		}
	}
	return nil
}

func (s *Sync) deleteOwnVectorPushState(ctx context.Context, fingerprint string, sessionIDs []string) error {
	for batch := range idBatches(uniqueIDs(sessionIDs)) {
		placeholders, idArgs := inArgs(batch)
		args := slices.Concat([]any{s.archiveID, fingerprint}, idArgs)
		if _, err := s.conn.ExecContext(ctx,
			"DELETE FROM vector_push_state WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id IN ("+placeholders+")",
			args...); err != nil {
			return fmt.Errorf("deleting stale clickhouse vector push state: %w", err)
		}
	}
	return nil
}

func (s *Sync) filterSupersededVectorSessions(ctx context.Context, b *vectorBatch) ([]string, error) {
	if b.empty() {
		return nil, nil
	}
	currentState, err := s.readVectorPushState(ctx, b.fingerprint, b.sessions)
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(b.sessions))
	for _, id := range b.sessions {
		prevVer := b.prevStateVer[id]
		cur, ok := currentState[id]
		if prevVer > 0 && (!ok || cur.version > prevVer) {
			continue
		}
		if prevVer == 0 && ok && cur.version > 0 {
			continue
		}
		keep[id] = true
	}
	return b.filter(keep), nil
}

func (s *Sync) flushVectorBatch(ctx context.Context, b *vectorBatch) error {
	if s.hooks != nil && s.hooks.beforeVectorFlush != nil {
		if err := s.hooks.beforeVectorFlush(b.sessions); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return errVectorRunSuperseded
	}
	// Drop any session whose vector_push_state already advanced under a
	// concurrent same-archive push since our delta scan so an older export
	// never overwrites newer embeddings or change summaries.
	supersededBefore, err := s.filterSupersededVectorSessions(ctx, b)
	if err != nil {
		return err
	}
	// Re-check effective ownership right before touching the mirror: ownership
	// can transfer during SessionDocs export before the batch flushes.
	owned, err := s.archiveResidentSessionIDs(ctx, b.sessions)
	if err != nil {
		return err
	}
	if lost := b.filter(owned); len(lost) > 0 {
		if err := s.deleteOwnVectorPushState(ctx, b.fingerprint, lost); err != nil {
			return err
		}
	}
	if b.empty() {
		if len(supersededBefore) > 0 {
			return errVectorRunSuperseded
		}
		return nil
	}
	if err := s.dropMirroredVectorRows(ctx, b); err != nil {
		return err
	}
	version := s.nextPushVersion()
	if err := s.persistVersionFloorIfNeeded(ctx, version); err != nil {
		return err
	}
	docRows := make([][]any, len(b.docRows))
	for i, r := range b.docRows {
		docRows[i] = []any{
			r.docKey, r.sessionID, r.sourceUUID, r.ordinal, r.ordinalEnd,
			r.subordinate, r.offsets, r.content, r.contentHash, version,
		}
	}
	chunkRows := make([][]any, len(b.chunkRows))
	for i, r := range b.chunkRows {
		chunkRows[i] = []any{b.fingerprint, r.docKey, r.chunkIndex, r.sessionID, r.embedding, version}
	}
	if err := insertRows(ctx, s.conn, "vector_documents", docRows); err != nil {
		return err
	}
	if err := insertRows(ctx, s.conn, "vector_chunks", chunkRows); err != nil {
		return err
	}
	if s.hooks != nil && s.hooks.afterVectorInsert != nil {
		if err := s.hooks.afterVectorInsert(b.sessions); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractVectorRowsAtVersion(ctx, b.sessions, version); err != nil {
			return err
		}
		return errVectorRunSuperseded
	}
	if supersededAfterInsert, err := s.filterSupersededVectorSessions(ctx, b); err != nil {
		return err
	} else if len(supersededAfterInsert) > 0 {
		if err := s.retractVectorRowsAtVersion(ctx, supersededAfterInsert, version); err != nil {
			return err
		}
		supersededBefore = append(supersededBefore, supersededAfterInsert...)
	}
	// Verify ownership immediately after inserting and before deleting older
	// rows so a concurrent ownership transfer never loses its chunks or has
	// its documents overwritten by this archive's stale batch.
	stillOwned, err := s.archiveResidentSessionIDs(ctx, b.sessions)
	if err != nil {
		return err
	}
	if lost := b.filter(stillOwned); len(lost) > 0 {
		if err := s.retractVectorRowsAtVersion(ctx, lost, version); err != nil {
			return err
		}
		if err := s.deleteOwnVectorPushState(ctx, b.fingerprint, lost); err != nil {
			return err
		}
	}
	if b.empty() {
		if len(supersededBefore) > 0 {
			return errVectorRunSuperseded
		}
		return nil
	}
	// Older rows these sessions no longer hold are now stale: this
	// generation's chunks whose key is not in b.keys, every
	// generation's chunks for documents that vanished locally (a document is
	// shared across generations, so a vanished doc's rows are stale
	// everywhere), and documents whose key is not in b.keys. b.keys also
	// names the unchanged rows the flush did not send, so those survive. Rows
	// the flush rewrote under the same key are left to ReplacingMergeTree,
	// which keeps the newest version on merge and on every final=1 read.
	// Deleting them too would write a patch row per rewritten row, and every
	// later read of the table applies those patches until merges fold them
	// in. The flush's keys travel as query parameters, so each DELETE reads
	// its own table once. The vanished-doc check pairs doc_key with
	// session_id, so a doc that moved to another session still counts as
	// vanished from its old one. Rows at or above this version belong to
	// this flush or to a later push and are never deleted. The doc_key
	// condition holds for every row of the batch sessions and lets the primary
	// key skip other sessions' key ranges when the batch is small. A batch
	// with more keys than one statement carries splits its keys into ranges
	// with a pair of DELETEs each (vectorFlushRanges).
	limit, err := s.vectorFlushKeysLimit()
	if err != nil {
		return err
	}
	keys, params := withVectorFlushParams(b, version, s.archiveID)
	ownershipGuard := foreignOwnershipGuardClause(
		"session_id",
		"{vector_flush_sessions:Array(String)}",
		"{vector_flush_claim_keys:Array(String)}",
		"{vector_flush_archive:String}",
	) + runGuardParamPredicate(s.runGuard, params)
	slices.SortFunc(b.keys, compareVectorFlushKeys)
	for _, r := range vectorFlushRanges(b.keys, limit) {
		docRange, chunkRange, paramCtx := r.withParams(ctx, params)
		if _, err := s.conn.ExecContext(paramCtx, `
			DELETE FROM vector_chunks
			WHERE session_id IN {vector_flush_sessions:Array(String)} AND `+keys+` AND `+chunkRange+`
			  AND push_version < {vector_flush_version:UInt64} AND (
				(session_id, doc_key) NOT IN (`+vectorFlushedDocsSQL+`)
				OR (generation_fingerprint = {vector_flush_fingerprint:String}
				    AND (doc_key, chunk_index) NOT IN (`+vectorFlushedChunksSQL+`)))`+ownershipGuard); err != nil {
			return fmt.Errorf("deleting stale clickhouse vector chunks for %d session(s): %w", len(b.sessions), err)
		}
		if _, err := s.conn.ExecContext(paramCtx, `
			DELETE FROM vector_documents
			WHERE session_id IN {vector_flush_sessions:Array(String)} AND `+keys+` AND `+docRange+`
			  AND push_version < {vector_flush_version:UInt64}
			  AND doc_key NOT IN (SELECT tupleElement(k, 2) FROM (SELECT arrayJoin(
				{vector_flushed_docs:Array(Tuple(String, String))}) AS k))`+ownershipGuard); err != nil {
			return fmt.Errorf("deleting stale clickhouse vector documents for %d session(s): %w", len(b.sessions), err)
		}
	}
	if s.hooks != nil && s.hooks.beforeVectorState != nil {
		if err := s.hooks.beforeVectorState(b.sessions); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractVectorRowsAtVersion(ctx, b.sessions, version); err != nil {
			return err
		}
		return errVectorRunSuperseded
	}
	if supersededBeforeState, err := s.filterSupersededVectorSessions(ctx, b); err != nil {
		return err
	} else if len(supersededBeforeState) > 0 {
		if err := s.retractVectorRowsAtVersion(ctx, supersededBeforeState, version); err != nil {
			return err
		}
		supersededBefore = append(supersededBefore, supersededBeforeState...)
	}
	postOwned, err := s.archiveResidentSessionIDs(ctx, b.sessions)
	if err != nil {
		return err
	}
	if lost := b.filter(postOwned); len(lost) > 0 {
		if err := s.retractVectorRowsAtVersion(ctx, lost, version); err != nil {
			return err
		}
		if err := s.deleteOwnVectorPushState(ctx, b.fingerprint, lost); err != nil {
			return err
		}
	}
	if b.empty() {
		if len(supersededBefore) > 0 {
			return errVectorRunSuperseded
		}
		return nil
	}
	stateRows := make([][]any, len(b.sessions))
	for i, sessionID := range b.sessions {
		stateRows[i] = []any{s.archiveID, b.fingerprint, sessionID, b.stateHashes[i], version}
	}
	if err := insertRows(ctx, s.conn, "vector_push_state", stateRows); err != nil {
		return err
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		for batchIDs := range idBatches(uniqueIDs(b.sessions)) {
			placeholders, idArgs := inArgs(batchIDs)
			args := slices.Concat([]any{s.archiveID, b.fingerprint, version}, idArgs)
			if _, err := s.conn.ExecContext(ctx,
				"DELETE FROM vector_push_state WHERE source_archive_id = ? AND generation_fingerprint = ? AND push_version = ? AND session_id IN ("+placeholders+")",
				args...); err != nil {
				return fmt.Errorf("retracting superseded clickhouse vector_push_state: %w", err)
			}
		}
		if err := s.retractVectorRowsAtVersion(ctx, b.sessions, version); err != nil {
			return err
		}
		return errVectorRunSuperseded
	}
	if len(supersededBefore) > 0 {
		return errVectorRunSuperseded
	}
	return nil
}

// vectorFlushedDocsSQL and vectorFlushedChunksSQL select the (session_id,
// doc_key) and (doc_key, chunk_index) keys a flush's sessions hold, from the query
// parameters vectorFlushRange.withParams attaches.
const (
	vectorFlushedDocsSQL   = "SELECT untuple(arrayJoin({vector_flushed_docs:Array(Tuple(String, String))}))"
	vectorFlushedChunksSQL = "SELECT untuple(arrayJoin({vector_flushed_chunks:Array(Tuple(String, Int64))}))"
)

// withVectorFlushParams returns the doc_key condition and the query parameters
// every flush DELETE reads: the condition's values and the flush's sessions,
// generation, and version. The held keys come per range from
// vectorFlushRange.withParams. Under the default lightweight_delete_mode a
// DELETE runs as a mutation, which cannot see the query's external tables;
// ClickHouse substitutes parameters before it runs or stores a statement, so a
// mutation sees them. A parameter is not query text, so its size does not count
// against max_query_size. The driver skips positional binding when a statement
// has parameters, so every value the flush DELETEs use travels here.
func withVectorFlushParams(b *vectorBatch, version uint64, archiveID string) (string, chdriver.Parameters) {
	keys, params := vectorKeyCondition(b.sessions)
	params["vector_flush_sessions"] = chStringArrayLiteral(b.sessions)
	params["vector_flush_claim_keys"] = chStringArrayLiteral(claimKeys(b.sessions))
	params["vector_flush_archive"] = chParamString(archiveID)
	params["vector_flush_fingerprint"] = chParamString(b.fingerprint)
	params["vector_flush_version"] = strconv.FormatUint(version, 10)
	return keys, params
}

// vectorFlushKeysBytes bounds the URL-encoded size of each held-key
// parameter of one flush DELETE over HTTP. The driver sends parameters in the
// request URL, and the server rejects a field over http_max_field_value_size
// (128 KiB by default, counted before decoding) and a URL over
// http_max_uri_size (1 MiB). Two parameters at this bound leave room for the
// session list and the doc_key condition's prefixes.
const vectorFlushKeysBytes = 96 << 10

// vectorFlushKeysLimit returns the bound vectorFlushRanges splits a flush's
// keys by, or 0 for none. The native protocol carries parameters in a packet
// with no such limit, and every extra range costs a pair of DELETEs: a
// 500-session flush under lightweight_update took five times as long split.
func (s *Sync) vectorFlushKeysLimit() (int, error) {
	if s.vectorFlushKeysBytes > 0 {
		return s.vectorFlushKeysBytes, nil
	}
	opt, err := parseDSN(s.target.URL)
	if err != nil {
		return 0, fmt.Errorf("parsing clickhouse url: %w", err)
	}
	if opt.Protocol == chdriver.HTTP {
		return vectorFlushKeysBytes, nil
	}
	return 0, nil
}

// vectorFlushRange is one span of a flush's sorted keys, from lo up to but not
// including hi. A nil bound leaves that side open, so the ranges of one flush
// cover every key. docs holds the parameter elements of the documents a chunk
// in the span can belong to, and chunks those of the span's chunks.
type vectorFlushRange struct {
	lo, hi *vectorFlushKey
	docs   []string
	chunks []string
}

// vectorFlushRanges splits keys, sorted by compareVectorFlushKeys, into ranges
// whose parameters each stay under limit bytes, or returns one unbounded range
// when limit is 0. One unbounded range's DELETEs are those of an unsplit flush.
// A range may start inside a document's chunks, so it also lists that
// document: the chunk DELETE spares a chunk only while its document is listed.
func vectorFlushRanges(keys []vectorFlushKey, limit int) []vectorFlushRange {
	var ranges []vectorFlushRange
	var cur vectorFlushRange
	var docBytes, chunkBytes, added int
	var doc vectorFlushKey
	for i, k := range keys {
		lit := k.literal()
		if k.chunk < 0 {
			doc = k
		}
		size, over := 0, false
		if limit > 0 {
			// The driver's url.Values.Encode escapes with QueryEscape; a
			// comma joins elements and encodes to 3 bytes.
			size = len(url.QueryEscape(lit)) + 3
			over = docBytes+size > limit
			if k.chunk >= 0 {
				over = chunkBytes+size > limit
			}
		}
		if over && added > 0 {
			cur.hi = &keys[i]
			ranges = append(ranges, cur)
			cur = vectorFlushRange{lo: &keys[i]}
			docBytes, chunkBytes, added = 0, 0, 0
			if k.chunk >= 0 {
				docLit := doc.literal()
				cur.docs = append(cur.docs, docLit)
				docBytes = len(url.QueryEscape(docLit)) + 3
			}
		}
		if k.chunk < 0 {
			cur.docs = append(cur.docs, lit)
			docBytes += size
		} else {
			cur.chunks = append(cur.chunks, lit)
			chunkBytes += size
		}
		added++
	}
	return append(ranges, cur)
}

// withParams adds the range's keys and bounds to the flush's shared params and
// returns the range's conditions on document and chunk rows with the context.
// A document row belongs to the range when its key, sorted as
// compareVectorFlushKeys sorts (doc_key, -1), falls in it; a chunk row when
// (doc_key, chunk_index) does.
func (r vectorFlushRange) withParams(
	ctx context.Context, shared chdriver.Parameters,
) (docRange, chunkRange string, _ context.Context) {
	params := maps.Clone(shared)
	params["vector_flushed_docs"] = "[" + strings.Join(r.docs, ",") + "]"
	params["vector_flushed_chunks"] = "[" + strings.Join(r.chunks, ",") + "]"
	docTerms, chunkTerms := []string{"true"}, []string{"true"}
	if r.lo != nil {
		params["vector_flush_lo_key"] = chParamString(r.lo.docKey)
		if r.lo.chunk < 0 {
			docTerms = append(docTerms, "doc_key >= {vector_flush_lo_key:String}")
			chunkTerms = append(chunkTerms, "doc_key >= {vector_flush_lo_key:String}")
		} else {
			params["vector_flush_lo_chunk"] = strconv.Itoa(r.lo.chunk)
			docTerms = append(docTerms, "doc_key > {vector_flush_lo_key:String}")
			chunkTerms = append(chunkTerms, "(doc_key > {vector_flush_lo_key:String}"+
				" OR (doc_key = {vector_flush_lo_key:String} AND chunk_index >= {vector_flush_lo_chunk:Int64}))")
		}
	}
	if r.hi != nil {
		params["vector_flush_hi_key"] = chParamString(r.hi.docKey)
		if r.hi.chunk < 0 {
			docTerms = append(docTerms, "doc_key < {vector_flush_hi_key:String}")
			chunkTerms = append(chunkTerms, "doc_key < {vector_flush_hi_key:String}")
		} else {
			params["vector_flush_hi_chunk"] = strconv.Itoa(r.hi.chunk)
			docTerms = append(docTerms, "doc_key <= {vector_flush_hi_key:String}")
			chunkTerms = append(chunkTerms, "(doc_key < {vector_flush_hi_key:String}"+
				" OR (doc_key = {vector_flush_hi_key:String} AND chunk_index < {vector_flush_hi_chunk:Int64}))")
		}
	}
	return strings.Join(docTerms, " AND "), strings.Join(chunkTerms, " AND "),
		chdriver.Context(ctx, chdriver.WithParameters(params))
}

// vectorKeyConditionSessions is the largest batch vectorKeyCondition narrows.
// The server evaluates the condition's terms for every row it reads, and a
// mutation for every row of a part it rewrites, while more scattered sessions
// leave fewer ranges to skip. BenchmarkVectorPush on a 31,656-session mirror
// shows a 100-session eviction using half the CPU under lightweight_update and
// about 1.5 CPU-seconds more under the default lightweight_delete_mode. At 500
// sessions an eviction gains nothing under lightweight_update and uses 9 times
// the CPU under the default.
const vectorKeyConditionSessions = 100

// vectorKeyCondition returns a condition on doc_key that every document and
// chunk key of sessions satisfies, and the query parameters it reads. Neither
// vector table sorts by session_id, so a statement filtering on session_id
// alone reads the whole table; ANDed with that filter, this condition lets the
// primary key skip the key ranges other sessions hold. Callers keep their
// session_id filter. A batch over vectorKeyConditionSessions gets a condition
// that is always true.
//
// The primary key uses a startsWith only when its prefix is constant, so each
// prefix is its own String parameter, which also keeps the prefixes out of the
// statement text. Over HTTP each parameter is a URL field, and the server
// rejects a request with more than http_max_fields (1000) by default.
func vectorKeyCondition(sessions []string) (string, chdriver.Parameters) {
	params := chdriver.Parameters{}
	if len(sessions) > vectorKeyConditionSessions {
		return "true", params
	}
	terms := make([]string, 0, 4*len(sessions))
	for _, id := range sessions {
		for _, prefix := range vector.DocKeySessionPrefixes(id) {
			name := "k" + strconv.Itoa(len(terms))
			terms = append(terms, "startsWith(doc_key,{"+name+":String})")
			params[name] = chParamString(prefix)
		}
	}
	return "(" + strings.Join(terms, " OR ") + ")", params
}

// chParamString encodes v as the value of a String query parameter. The
// server reads a parameter value in its escaped text format, so a backslash,
// tab, or newline in v would otherwise decode to something else.
func chParamString(v string) string {
	return chParamStringEscaper.Replace(v)
}

var chParamStringEscaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

// evictVectorSessions drops this archive's push state for sessionIDs in one
// generation, a batch of up to idBatchSize sessions per statement. A
// session's chunks, and its document rows once no generation references
// them, go only when no other archive still records the session for this
// generation: after an ownership handoff the new owner's rows must survive
// the former owner's reconciliation. Each vector-table statement reads the
// doc_key ranges of a small batch's sessions (vectorKeyCondition) and the whole
// table for a larger batch, so batching keeps the statement count proportional
// to batches instead of sessions. State
// rows go last so a failure midway leaves the batch discoverable for the
// next push to finish.
func (s *Sync) evictVectorSessions(ctx context.Context, fingerprint string, sessionIDs []string) error {
	return s.evictVectorSessionsWithObserved(ctx, fingerprint, sessionIDs, nil)
}

func (s *Sync) evictVectorSessionsWithObserved(
	ctx context.Context, fingerprint string, sessionIDs []string, observedVersions map[string]uint64,
) error {
	supersededAny := false
	for batch := range idBatches(uniqueIDs(sessionIDs)) {
		if s.hooks != nil && s.hooks.beforeVectorEvict != nil {
			if err := s.hooks.beforeVectorEvict(batch); err != nil {
				return err
			}
		}
		if superseded, err := s.isRunSuperseded(ctx); err != nil {
			return err
		} else if superseded {
			return errVectorRunSuperseded
		}
		activeBatch := batch
		var obsCap map[string]uint64
		if observedVersions != nil {
			curState, err := s.readVectorPushState(ctx, fingerprint, batch)
			if err != nil {
				return err
			}
			activeBatch = make([]string, 0, len(batch))
			obsCap = make(map[string]uint64, len(batch))
			for _, id := range batch {
				obsVer := observedVersions[id]
				cur, ok := curState[id]
				if !ok {
					continue
				}
				if cur.version > obsVer {
					supersededAny = true
					continue
				}
				activeBatch = append(activeBatch, id)
				obsCap[id] = obsVer
			}
			if len(activeBatch) == 0 {
				continue
			}
		}
		bounds, err := s.vectorEvictionBounds(ctx, fingerprint, activeBatch)
		if err != nil {
			return err
		}
		if obsCap != nil {
			for id, bVer := range bounds {
				if obsVer := obsCap[id]; bVer > obsVer {
					bounds[id] = obsVer
				}
			}
		}
		docBounds := make(map[string]uint64, len(bounds))
		if len(bounds) > 0 {
			if obsCap != nil {
				for id := range bounds {
					if obsVer := obsCap[id]; obsVer > 0 {
						docBounds[id] = obsVer
					}
				}
			} else {
				ids := slices.Collect(maps.Keys(bounds))
				keys, params := vectorKeyCondition(ids)
				params["vector_evict_sessions"] = chStringArrayLiteral(ids)
				if err := func() error {
					rows, err := s.conn.QueryContext(chdriver.Context(ctx, chdriver.WithParameters(params)), `
						SELECT session_id, coalesce(max(push_version), toUInt64(0)) FROM vector_documents
						WHERE session_id IN {vector_evict_sessions:Array(String)} AND `+keys+`
						GROUP BY session_id`)
					if err != nil {
						return fmt.Errorf("reading clickhouse vector document bounds for %d session(s): %w", len(ids), err)
					}
					defer rows.Close()
					for rows.Next() {
						var id string
						var maxVer uint64
						if err := rows.Scan(&id, &maxVer); err != nil {
							return fmt.Errorf("scanning clickhouse vector document bound: %w", err)
						}
						if maxVer > 0 {
							docBounds[id] = maxVer
						}
					}
					return rows.Err()
				}(); err != nil {
					return err
				}
			}
		}
		if err := s.deleteVectorChunksThrough(ctx, fingerprint, bounds, obsCap); err != nil {
			return err
		}
		if len(docBounds) > 0 {
			ids := make([]string, 0, len(docBounds))
			docVersions := make([]string, 0, len(docBounds))
			for id, ver := range docBounds {
				ids = append(ids, id)
				docVersions = append(docVersions, strconv.FormatUint(ver, 10))
			}
			keys, params := vectorKeyCondition(ids)
			params["vector_evict_sessions"] = chStringArrayLiteral(ids)
			params["vector_evict_keys"] = chStringArrayLiteral(claimKeys(ids))
			params["vector_evict_archive"] = chParamString(s.archiveID)
			params["vector_evict_doc_versions"] = "[" + strings.Join(docVersions, ",") + "]"
			stateGuard := ""
			if obsCap != nil {
				obsVersions := make([]string, len(ids))
				for i, id := range ids {
					obsVersions[i] = strconv.FormatUint(obsCap[id], 10)
				}
				params["vector_evict_fingerprint"] = chParamString(fingerprint)
				params["vector_evict_obs_versions"] = "[" + strings.Join(obsVersions, ",") + "]"
				stateGuard = `
				  AND session_id NOT IN (
					SELECT session_id FROM vector_push_state FINAL
					WHERE source_archive_id = {vector_evict_archive:String}
					  AND generation_fingerprint = {vector_evict_fingerprint:String}
					  AND session_id IN {vector_evict_sessions:Array(String)}
					  AND push_version > transform(session_id, {vector_evict_sessions:Array(String)},
						{vector_evict_obs_versions:Array(UInt64)}, 0))`
			}
			evictRunGuard := runGuardParamPredicate(s.runGuard, params)
			if _, err := s.conn.ExecContext(chdriver.Context(ctx, chdriver.WithParameters(params)), `
				DELETE FROM vector_documents
				WHERE session_id IN {vector_evict_sessions:Array(String)} AND `+keys+`
				  AND push_version <= transform(session_id, {vector_evict_sessions:Array(String)},
					{vector_evict_doc_versions:Array(UInt64)}, 0)
				  AND session_id NOT IN (
					SELECT session_id FROM vector_chunks
					WHERE session_id IN {vector_evict_sessions:Array(String)} AND `+keys+`)
				  AND session_id NOT IN (
					SELECT id FROM sessions FINAL
					WHERE id IN {vector_evict_sessions:Array(String)} AND source_archive_id != '' AND source_archive_id != {vector_evict_archive:String})
				  AND session_id NOT IN (
					SELECT id FROM `+usageSessionSnapshotTable+` FINAL
					WHERE id IN {vector_evict_sessions:Array(String)} AND source_archive_id != '' AND source_archive_id != {vector_evict_archive:String})
				  AND session_id NOT IN (
					SELECT substring(key, length('`+sessionClaimKeyPrefix+`') + 1) FROM sync_metadata FINAL
					WHERE key IN {vector_evict_keys:Array(String)} AND value != '' AND splitByChar('\t', value)[1] != {vector_evict_archive:String})`+stateGuard+evictRunGuard); err != nil {
				return fmt.Errorf("evicting clickhouse vector documents for %d session(s): %w", len(ids), err)
			}
		}
		if obsCap != nil {
			obsVersions := make([]string, len(activeBatch))
			for i, id := range activeBatch {
				obsVersions[i] = strconv.FormatUint(obsCap[id], 10)
			}
			params := chdriver.Parameters{
				"vector_evict_archive":        chParamString(s.archiveID),
				"vector_evict_fingerprint":    chParamString(fingerprint),
				"vector_evict_state_sessions": chStringArrayLiteral(activeBatch),
				"vector_evict_state_versions": "[" + strings.Join(obsVersions, ",") + "]",
			}
			evictRunGuard := runGuardParamPredicate(s.runGuard, params)
			if _, err := s.conn.ExecContext(chdriver.Context(ctx, chdriver.WithParameters(params)), `
				DELETE FROM vector_push_state
				WHERE source_archive_id = {vector_evict_archive:String}
				  AND generation_fingerprint = {vector_evict_fingerprint:String}
				  AND session_id IN {vector_evict_state_sessions:Array(String)}
				  AND push_version <= transform(session_id, {vector_evict_state_sessions:Array(String)},
					{vector_evict_state_versions:Array(UInt64)}, 0)`+evictRunGuard); err != nil {
				return fmt.Errorf("evicting clickhouse vector push state for %d session(s): %w", len(activeBatch), err)
			}
		} else {
			placeholders, ids := inArgs(activeBatch)
			runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
			if _, err := s.conn.ExecContext(ctx, `
				DELETE FROM vector_push_state
				WHERE source_archive_id = ? AND generation_fingerprint = ? AND session_id IN (`+placeholders+`)`+runGuardSQL,
				slices.Concat([]any{s.archiveID, fingerprint}, ids, runGuardArgs)...); err != nil {
				return fmt.Errorf("evicting clickhouse vector push state for %d session(s): %w", len(ids), err)
			}
		}
	}
	if supersededAny {
		return errVectorRunSuperseded
	}
	return nil
}

// vectorEvictionBounds returns, for each session in batch that no other
// archive owns, the newest chunk version it holds in the generation (0 when
// it holds none). Another archive owns a session through its state row or
// through the highest-(push_version, rank) ownership record across sessions,
// usage_session_snapshots, and sync_metadata write claims. Ownership records
// and chunk versions come from one statement (reading sessions once), and the
// caller deletes only through the version seen here so later inserts survive.
func (s *Sync) vectorEvictionBounds(
	ctx context.Context, fingerprint string, batch []string,
) (map[string]uint64, error) {
	if len(batch) == 0 {
		return map[string]uint64{}, nil
	}
	keys, params := vectorKeyCondition(batch)
	params["vector_evict_sessions"] = chStringArrayLiteral(batch)
	params["vector_evict_keys"] = chStringArrayLiteral(claimKeys(batch))
	params["vector_evict_fingerprint"] = chParamString(fingerprint)
	params["vector_evict_archive"] = chParamString(s.archiveID)
	rows, err := s.conn.QueryContext(chdriver.Context(ctx, chdriver.WithParameters(params)), `
		SELECT
			b.id,
			coalesce(max(c.push_version), toUInt64(0)),
			any(ifNull(ms.source_archive_id, '')),
			any(ifNull(ms.machine, '')),
			any(ifNull(ms.push_version, toUInt64(0))),
			any(ifNull(ms.present, toUInt8(0))),
			any(ifNull(mu.source_archive_id, '')),
			any(ifNull(mu.push_version, toUInt64(0))),
			any(ifNull(mc.value, '')),
			any(ifNull(mc.push_version, toUInt64(0)))
		FROM (SELECT arrayJoin({vector_evict_sessions:Array(String)}) AS id) AS b
		LEFT JOIN (
			SELECT session_id, push_version FROM vector_chunks
			WHERE generation_fingerprint = {vector_evict_fingerprint:String}
			  AND session_id IN {vector_evict_sessions:Array(String)} AND `+keys+`
		) AS c ON c.session_id = b.id
		LEFT JOIN (
			SELECT id, source_archive_id, machine, push_version, toUInt8(1) AS present
			FROM sessions FINAL
			WHERE id IN {vector_evict_sessions:Array(String)}
		) AS ms ON ms.id = b.id
		LEFT JOIN (
			SELECT id, source_archive_id, push_version
			FROM `+usageSessionSnapshotTable+` FINAL
			WHERE id IN {vector_evict_sessions:Array(String)}
		) AS mu ON mu.id = b.id
		LEFT JOIN (
			SELECT substring(key, length('`+sessionClaimKeyPrefix+`') + 1) AS id, value, push_version
			FROM sync_metadata FINAL
			WHERE key IN {vector_evict_keys:Array(String)} AND value != ''
		) AS mc ON mc.id = b.id
		WHERE b.id NOT IN (
			SELECT session_id FROM vector_push_state
			WHERE generation_fingerprint = {vector_evict_fingerprint:String}
			  AND source_archive_id <> {vector_evict_archive:String}
			  AND session_id IN {vector_evict_sessions:Array(String)})
		GROUP BY b.id
		SETTINGS join_use_nulls = 1`)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse vector owners for %d session(s): %w", len(batch), err)
	}
	defer rows.Close()
	type candidateBound struct {
		id     string
		newest uint64
		mirror mirrorSession
	}
	candidates := make([]candidateBound, 0, len(batch))
	var legacyIDs []string
	for rows.Next() {
		var (
			id, sessArchive, sessMachine, snapArchive, claimVal string
			newest, sessVer, snapVer, claimVer                  uint64
			sessPresent                                         uint8
		)
		if err := rows.Scan(
			&id, &newest,
			&sessArchive, &sessMachine, &sessVer, &sessPresent,
			&snapArchive, &snapVer,
			&claimVal, &claimVer,
		); err != nil {
			return nil, fmt.Errorf("scanning clickhouse vector owner: %w", err)
		}
		m := mirrorSession{
			archiveID:         sessArchive,
			machine:           sessMachine,
			sessionVersion:    sessVer,
			hasSession:        sessPresent != 0,
			snapshotArchiveID: snapArchive,
			snapshotVersion:   snapVer,
		}
		if claimArchive, claimMachine, ok := decodeSessionClaim(claimVal); ok {
			m.claimArchiveID = claimArchive
			m.claimVersion = claimVer
			if m.machine == "" {
				m.machine = claimMachine
			}
		}
		if m.hasSession && m.effectiveArchiveID() == "" {
			legacyIDs = append(legacyIDs, id)
		}
		candidates = append(candidates, candidateBound{id: id, newest: newest, mirror: m})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var localMachines, deletedMachines map[string]string
	if len(legacyIDs) > 0 {
		localMachines, err = s.local.SessionMachinesByIDs(ctx, legacyIDs)
		if err != nil {
			return nil, err
		}
		var missingLocal []string
		for _, id := range legacyIDs {
			if _, ok := localMachines[id]; !ok {
				missingLocal = append(missingLocal, id)
			}
		}
		if len(missingLocal) > 0 {
			deletedMachines, err = s.local.DeletedSessionMachinesByIDs(ctx, missingLocal)
			if err != nil {
				return nil, err
			}
		}
	}
	bounds := make(map[string]uint64, len(candidates))
	for _, c := range candidates {
		owner := c.mirror.effectiveArchiveID()
		pushedMachine := s.machine
		if owner == "" {
			rawMachine, ok := localMachines[c.id]
			if !ok {
				rawMachine = deletedMachines[c.id]
			}
			pushedMachine = db.MirroredSessionMachine(db.Session{Machine: rawMachine}, s.machine)
		}
		if c.mirror.hasSession || owner != "" {
			if isForeignSessionOwner(owner, c.mirror.machine, s.archiveID, pushedMachine) {
				continue
			}
		}
		bounds[c.id] = c.newest
	}
	return bounds, nil
}

// deleteVectorChunksThrough removes each session's chunks in the generation
// at or below its bound. Sessions bound at 0 hold no chunks and are skipped.
func (s *Sync) deleteVectorChunksThrough(
	ctx context.Context, fingerprint string, bounds map[string]uint64, obsCap map[string]uint64,
) error {
	var sessions, versions, obsVersions []string
	for id, newest := range bounds {
		if newest > 0 {
			sessions = append(sessions, id)
			versions = append(versions, strconv.FormatUint(newest, 10))
			if obsCap != nil {
				obsVersions = append(obsVersions, strconv.FormatUint(obsCap[id], 10))
			}
		}
	}
	if len(sessions) == 0 {
		return nil
	}
	keys, params := vectorKeyCondition(sessions)
	params["vector_evict_sessions"] = chStringArrayLiteral(sessions)
	params["vector_evict_versions"] = "[" + strings.Join(versions, ",") + "]"
	params["vector_evict_fingerprint"] = chParamString(fingerprint)
	stateGuard := ""
	if obsCap != nil {
		params["vector_evict_archive"] = chParamString(s.archiveID)
		params["vector_evict_obs_versions"] = "[" + strings.Join(obsVersions, ",") + "]"
		stateGuard = `
		  AND session_id NOT IN (
			SELECT session_id FROM vector_push_state FINAL
			WHERE source_archive_id = {vector_evict_archive:String}
			  AND generation_fingerprint = {vector_evict_fingerprint:String}
			  AND session_id IN {vector_evict_sessions:Array(String)}
			  AND push_version > transform(session_id, {vector_evict_sessions:Array(String)},
				{vector_evict_obs_versions:Array(UInt64)}, 0))`
	}
	evictRunGuard := runGuardParamPredicate(s.runGuard, params)
	if _, err := s.conn.ExecContext(chdriver.Context(ctx, chdriver.WithParameters(params)), `
		DELETE FROM vector_chunks
		WHERE generation_fingerprint = {vector_evict_fingerprint:String}
		  AND session_id IN {vector_evict_sessions:Array(String)} AND `+keys+`
		  AND push_version <= transform(session_id, {vector_evict_sessions:Array(String)},
			{vector_evict_versions:Array(UInt64)}, 0)`+stateGuard+evictRunGuard); err != nil {
		return fmt.Errorf("evicting clickhouse vector chunks for %d session(s): %w", len(sessions), err)
	}
	return nil
}
