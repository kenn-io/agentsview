package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// fullPushBackfillKeys is the frozen set of legacy backfill markers that still
// force a full push. New column or metadata backfills must use a targeted pass
// instead of adding to this list.
var fullPushBackfillKeys = []string{
	sessionAliasBackfillStateKey,
	sessionProvenanceBackfillStateKey,
	transcriptRevisionBackfillStateKey,
	messageDialogueBackfillStateKey,
	timestampNormalizationBackfillStateKey,
}

// targetedBackfillKeys lists backfill markers handled by targeted column or
// table updates instead of forcing a full archive push.
var targetedBackfillKeys = map[string]bool{
	externalParentBackfillStateKey:         true,
	relationshipProvenanceBackfillStateKey: true,
	commitLinksBackfillStateKey:            true,
	dialogueCopyBackfillStateKey:           true,
}

var targetedBackfillReasons = map[string]bool{
	"backfilling external parents":                true,
	"backfilling session relationship provenance": true,
	"backfilling commit links":                    true,
}

const (
	targetedBackfillChunkSize = 1000
	targetedBackfillReadChunk = 5000
	commitLinksWriteBatchSize = 500
)

func backfillNeeded(ctx context.Context, local syncStateStore, key string) (bool, error) {
	done, err := local.GetSyncState(ctx, key)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", key, err)
	}
	return done != "1", nil
}

// canRetireTargetedBackfillRun reports whether an interrupted full push
// recorded by an earlier release (such as 0.50.0) was started solely for
// backfills that now run as targeted passes, and can safely be retired on an
// unfiltered scope that still holds its push watermark and matches the same
// archive/target identity (allowing DataVersion upgrades). Filtered full pushes
// clear their watermark at start and still need a full push to reconcile.
func canRetireTargetedBackfillRun(
	run, current fullPushRun, full, requestedFull, filtered bool,
	lastPush, boundaryState string,
) bool {
	if full || requestedFull || filtered {
		return false
	}
	if lastPush == "" && boundaryState == "" {
		return false
	}
	if run.TargetFingerprint != current.TargetFingerprint ||
		run.ArchiveID != current.ArchiveID ||
		run.DatabaseGeneration != current.DatabaseGeneration ||
		run.MarkerID != current.MarkerID {
		return false
	}
	if !targetedBackfillReasons[run.Reason] || len(run.Backfills) == 0 {
		return false
	}
	for _, key := range run.Backfills {
		if !targetedBackfillKeys[key] {
			return false
		}
	}
	return true
}

func pgOwnerMatchSQL(alias string, markerParam, machineExpr, legacyParam string) string {
	return fmt.Sprintf(
		"(%s.owner_marker = %s OR (%s.owner_marker = '' AND (%s.machine = %s OR %s.machine IN ('', 'local') OR %s.machine = ANY(%s::text[]))))",
		alias, markerParam, alias, alias, machineExpr, alias, alias, legacyParam,
	)
}

func (s *Sync) appendPGProjectScope(alias string, where []string, args []any) ([]string, []any) {
	if len(s.projects) > 0 {
		args = append(args, s.projects)
		where = append(where, fmt.Sprintf("%s.project = ANY($%d::text[])", alias, len(args)))
	}
	if len(s.excludeProjects) > 0 {
		args = append(args, s.excludeProjects)
		where = append(where, fmt.Sprintf("%s.project <> ALL($%d::text[])", alias, len(args)))
	}
	return where, args
}

func normalizeLegacyMachinesArg(machines []string) []string {
	if machines == nil {
		return []string{}
	}
	return machines
}

func backfillSessionDescriptor(r db.ScopedRelationshipProvenance) db.Session {
	return db.Session{
		ID:       r.ID,
		Machine:  r.Machine,
		Agent:    r.Agent,
		FilePath: r.FilePath,
	}
}

func filterExcludedBackfillRows(
	ctx context.Context,
	q pgSessionQueryer,
	rows []db.ScopedRelationshipProvenance,
	markerID, machine string,
	legacyMarkerMachines []string,
) ([]db.ScopedRelationshipProvenance, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	eligible := make([]db.ScopedRelationshipProvenance, 0, len(rows))
	for offset := 0; offset < len(rows); offset += targetedBackfillChunkSize {
		end := min(offset+targetedBackfillChunkSize, len(rows))
		chunk := rows[offset:end]
		descs := make([]db.Session, len(chunk))
		for i, r := range chunk {
			descs[i] = backfillSessionDescriptor(r)
		}
		excludedIDs, err := readPGExcludedSessionIDs(
			ctx, q, slices.Values(descs), markerID, machine, legacyMarkerMachines,
		)
		if err != nil {
			return nil, err
		}
		for i, r := range chunk {
			if hasPGExcludedSessionID(pgSessionTombstoneIDs(descs[i]), excludedIDs) {
				continue
			}
			eligible = append(eligible, r)
		}
	}
	return eligible, nil
}

// runTargetedBackfills executes only the missing targeted upgrade backfills
// after an incremental push has already delivered new and changed sessions.
func (s *Sync) runTargetedBackfills(
	ctx context.Context,
	state syncStateStore,
	markerID string,
	legacyMarkerMachines []string,
	externalParentNeeded, relationshipProvenanceNeeded, commitLinksNeeded, dialogueCopyNeeded bool,
	onProgress func(storage.PushProgress),
) error {
	if !externalParentNeeded && !relationshipProvenanceNeeded && !commitLinksNeeded && !dialogueCopyNeeded {
		return nil
	}
	if onProgress != nil {
		onProgress(storage.PushProgress{Phase: "backfilling"})
	}
	localRows, err := s.local.ListScopedRelationshipProvenance(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	eligibleRows, err := filterExcludedBackfillRows(
		ctx, s.pg, localRows, markerID, s.machine, legacyMarkerMachines,
	)
	if err != nil {
		return err
	}
	eligibleByID := make(map[string]db.ScopedRelationshipProvenance, len(eligibleRows))
	for _, r := range eligibleRows {
		eligibleByID[r.ID] = r
	}

	if externalParentNeeded {
		if err := s.backfillExternalParents(ctx, markerID, legacyMarkerMachines, eligibleRows, onProgress); err != nil {
			return err
		}
		if err := markBackfillDone(ctx, state, externalParentBackfillStateKey); err != nil {
			return err
		}
	}
	if relationshipProvenanceNeeded {
		if err := s.backfillRelationshipProvenance(ctx, markerID, legacyMarkerMachines, eligibleRows, onProgress); err != nil {
			return err
		}
		if err := markBackfillDone(ctx, state, relationshipProvenanceBackfillStateKey); err != nil {
			return err
		}
	}
	if commitLinksNeeded {
		if err := s.backfillCommitLinks(ctx, markerID, legacyMarkerMachines, eligibleRows, eligibleByID, onProgress); err != nil {
			return err
		}
		if err := markBackfillDone(ctx, state, commitLinksBackfillStateKey); err != nil {
			return err
		}
	}
	if dialogueCopyNeeded {
		version, err := sessionVersionColumnPG(ctx, s.pg)
		if err != nil {
			return err
		}
		// PostgreSQL returns bytes. CockroachDB returns their hex encoding.
		digest := "sha256(convert_to(m.content, 'UTF8'))"
		if version == "crdb_internal_mvcc_timestamp" {
			digest = "decode(" + digest + ", 'hex')"
		}
		done := 0
		for chunk := range slices.Chunk(eligibleRows, targetedBackfillChunkSize) {
			if err := s.backfillDialogueCopies(ctx, markerID, legacyMarkerMachines, chunk, digest); err != nil {
				return fmt.Errorf("backfilling dialogue copies: %w", err)
			}
			done += len(chunk)
			if onProgress != nil {
				onProgress(storage.PushProgress{Phase: "backfilling", SessionsDone: done, SessionsTotal: len(eligibleRows)})
			}
		}
		return markBackfillDone(ctx, state, dialogueCopyBackfillStateKey)
	}
	return nil
}

// Older mirrors stored both unclassified messages and known copies as NULL.
// Only restore a copy when the archive identifies it and the text still matches.
func (s *Sync) backfillDialogueCopies(
	ctx context.Context, markerID string, legacyMachines []string,
	chunk []db.ScopedRelationshipProvenance, digest string,
) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := s.lockOwnedBackfillSessions(ctx, tx, chunk, markerID, legacyMachines)
	if err != nil {
		return err
	}
	copies, err := s.local.MessageDialogueCopies(ctx, ids)
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(copies, targetedBackfillReadChunk) {
		sessions := make([]string, len(batch))
		ordinals := make([]int, len(batch))
		hashes := make([][]byte, len(batch))
		for i := range batch {
			sessions[i], ordinals[i], hashes[i] = batch[i].SessionID, batch[i].Ordinal, batch[i].Hash[:]
		}
		_, err := tx.ExecContext(ctx, `UPDATE messages AS m SET dialogue_is_content = TRUE
			FROM unnest($1::text[], $2::int[], $3::bytea[]) AS v(session_id, ordinal, hash)
			WHERE m.session_id = v.session_id AND m.ordinal = v.ordinal
			  AND m.dialogue_text IS NULL AND NOT m.dialogue_is_content AND m.thinking_text = ''
			  AND `+digest+` = v.hash`, sessions, ordinals, hashes)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Sync) backfillExternalParents(
	ctx context.Context,
	markerID string,
	legacyMarkerMachines []string,
	eligibleRows []db.ScopedRelationshipProvenance,
	onProgress func(storage.PushProgress),
) error {
	start := time.Now()
	if len(eligibleRows) == 0 {
		log.Printf("pgsync: targeted external parent backfill: 0 session(s) to update (%s)", time.Since(start).Round(time.Millisecond))
		return nil
	}
	localParents, err := s.local.ListScopedSessionExternalParents(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	legacyArg := normalizeLegacyMachinesArg(legacyMarkerMachines)

	// Read owned in-scope PG rows that currently have a non-NULL external
	// parent (including empty strings so they normalize to NULL), scoped strictly
	// to eligible local sessions with each session's exact mirrored machine.
	pgParents := make(map[string]string)
	for offset := 0; offset < len(eligibleRows); offset += targetedBackfillReadChunk {
		end := min(offset+targetedBackfillReadChunk, len(eligibleRows))
		chunk := eligibleRows[offset:end]
		if err := func() error {
			ids := make([]string, len(chunk))
			machines := make([]string, len(chunk))
			for i, r := range chunk {
				ids[i] = r.ID
				machines[i] = db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine)
			}
			where := []string{
				pgOwnerMatchSQL("s", "$3", "v.pushed_machine", "$4"),
				"s.external_parent_session_id IS NOT NULL",
			}
			args := []any{ids, machines, markerID, legacyArg}
			where, args = s.appendPGProjectScope("s", where, args)
			rows, err := s.pg.QueryContext(ctx,
				`SELECT s.id, s.external_parent_session_id
				 FROM sessions s
				 JOIN unnest($1::text[], $2::text[]) AS v(id, pushed_machine) ON s.id = v.id
				 WHERE `+strings.Join(where, " AND "),
				args...,
			)
			if err != nil {
				return fmt.Errorf("reading pg external parents for backfill: %w", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id, parent string
				if err := rows.Scan(&id, &parent); err != nil {
					return fmt.Errorf("scanning pg external parent for backfill: %w", err)
				}
				pgParents[id] = parent
			}
			return rows.Err()
		}(); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(eligibleRows),
			})
		}
	}

	type parentUpdate struct {
		id            string
		parentID      string
		pushedMachine string
	}
	var updates []parentUpdate
	for _, r := range eligibleRows {
		want := sanitizePG(localParents[r.ID].ParentSessionID)
		got, hasPGNonNull := pgParents[r.ID]
		if want == "" && !hasPGNonNull {
			continue
		}
		if want != "" && hasPGNonNull && got == want {
			continue
		}
		updates = append(updates, parentUpdate{
			id:            r.ID,
			parentID:      want,
			pushedMachine: db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine),
		})
	}
	if len(updates) == 0 {
		log.Printf("pgsync: targeted external parent backfill: 0 session(s) to update (%s)", time.Since(start).Round(time.Millisecond))
		return nil
	}
	slices.SortFunc(updates, func(a, b parentUpdate) int {
		return strings.Compare(a.id, b.id)
	})

	var updated int64
	for offset := 0; offset < len(updates); offset += targetedBackfillChunkSize {
		end := min(offset+targetedBackfillChunkSize, len(updates))
		chunk := updates[offset:end]
		ids := make([]string, len(chunk))
		parents := make([]string, len(chunk))
		machines := make([]string, len(chunk))
		for i, u := range chunk {
			ids[i] = u.id
			parents[i] = u.parentID
			machines[i] = u.pushedMachine
		}
		where := []string{
			"s.id = v.id",
			pgOwnerMatchSQL("s", "$4", "v.pushed_machine", "$5"),
			"NOT EXISTS (SELECT 1 FROM excluded_sessions e WHERE e.id = s.id)",
			"s.external_parent_session_id IS DISTINCT FROM NULLIF(v.parent_id, '')",
		}
		args := []any{ids, parents, machines, markerID, legacyArg}
		where, args = s.appendPGProjectScope("s", where, args)
		query := `UPDATE sessions AS s
			SET external_parent_session_id = NULLIF(v.parent_id, ''),
			    updated_at = NOW()
			FROM unnest($1::text[], $2::text[], $3::text[]) AS v(id, parent_id, pushed_machine)
			WHERE ` + strings.Join(where, " AND ")
		res, err := s.pg.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("backfilling pg external parents: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			updated += n
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(updates),
			})
		}
	}
	log.Printf("pgsync: targeted external parent backfill updated %d/%d session(s) in %s",
		updated, len(updates), time.Since(start).Round(time.Millisecond))
	return nil
}

func (s *Sync) backfillRelationshipProvenance(
	ctx context.Context,
	markerID string,
	legacyMarkerMachines []string,
	eligibleRows []db.ScopedRelationshipProvenance,
	onProgress func(storage.PushProgress),
) error {
	start := time.Now()
	if len(eligibleRows) == 0 {
		return nil
	}
	legacyArg := normalizeLegacyMachinesArg(legacyMarkerMachines)

	var updated int64
	for offset := 0; offset < len(eligibleRows); offset += targetedBackfillChunkSize {
		end := min(offset+targetedBackfillChunkSize, len(eligibleRows))
		chunk := eligibleRows[offset:end]
		ids := make([]string, len(chunk))
		parserRels := make([]string, len(chunk))
		inferred := make([]bool, len(chunk))
		spawnLinked := make([]bool, len(chunk))
		relTypes := make([]string, len(chunk))
		machines := make([]string, len(chunk))
		for i, r := range chunk {
			ids[i] = r.ID
			parserRels[i] = sanitizePG(r.ParserRelationshipType)
			inferred[i] = r.RelationshipInferred
			spawnLinked[i] = r.SpawnLinked
			relTypes[i] = sanitizePG(r.RelationshipType)
			machines[i] = db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine)
		}
		where := []string{
			"s.id = v.id",
			pgOwnerMatchSQL("s", "$7", "v.pushed_machine", "$8"),
			"NOT EXISTS (SELECT 1 FROM excluded_sessions e WHERE e.id = s.id)",
			`(s.parser_relationship_type IS DISTINCT FROM v.parser_relationship_type
			  OR s.relationship_inferred IS DISTINCT FROM v.relationship_inferred
			  OR s.spawn_linked IS DISTINCT FROM v.spawn_linked
			  OR s.relationship_type IS DISTINCT FROM v.relationship_type)`,
		}
		args := []any{ids, parserRels, inferred, spawnLinked, relTypes, machines, markerID, legacyArg}
		where, args = s.appendPGProjectScope("s", where, args)
		query := `UPDATE sessions AS s
			SET parser_relationship_type = v.parser_relationship_type,
			    relationship_inferred = v.relationship_inferred,
			    spawn_linked = v.spawn_linked,
			    relationship_type = v.relationship_type,
			    updated_at = NOW()
			FROM unnest($1::text[], $2::text[], $3::boolean[], $4::boolean[], $5::text[], $6::text[])
			     AS v(id, parser_relationship_type, relationship_inferred, spawn_linked, relationship_type, pushed_machine)
			WHERE ` + strings.Join(where, " AND ")
		res, err := s.pg.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("backfilling pg session relationship provenance: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			updated += n
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(eligibleRows),
			})
		}
	}
	log.Printf("pgsync: targeted relationship provenance backfill updated %d/%d session(s) in %s",
		updated, len(eligibleRows), time.Since(start).Round(time.Millisecond))
	return nil
}

// lockOwnedBackfillSessions locks the matching owned, in-scope, non-excluded
// sessions inside tx in deterministic ID order so concurrent purges or owner
// transfers cannot race with commit-link updates.
func (s *Sync) lockOwnedBackfillSessions(
	ctx context.Context,
	tx *sql.Tx,
	rows []db.ScopedRelationshipProvenance,
	markerID string,
	legacyMarkerMachines []string,
) ([]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]string, len(rows))
	machines := make([]string, len(rows))
	byID := make(map[string]db.ScopedRelationshipProvenance, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
		machines[i] = db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine)
		byID[r.ID] = r
	}
	legacyArg := normalizeLegacyMachinesArg(legacyMarkerMachines)
	where := []string{pgOwnerMatchSQL("s", "$3", "v.pushed_machine", "$4")}
	args := []any{ids, machines, markerID, legacyArg}
	where, args = s.appendPGProjectScope("s", where, args)
	var locked []db.ScopedRelationshipProvenance
	if err := func() error {
		qRows, err := tx.QueryContext(ctx,
			`SELECT s.id
			 FROM sessions s
			 JOIN unnest($1::text[], $2::text[]) AS v(id, pushed_machine) ON s.id = v.id
			 WHERE `+strings.Join(where, " AND ")+`
			 ORDER BY s.id
			 FOR UPDATE OF s`,
			args...,
		)
		if err != nil {
			return err
		}
		defer func() { _ = qRows.Close() }()
		for qRows.Next() {
			var id string
			if err := qRows.Scan(&id); err != nil {
				return err
			}
			if r, ok := byID[id]; ok {
				locked = append(locked, r)
			}
		}
		return qRows.Err()
	}(); err != nil {
		return nil, err
	}
	if len(locked) == 0 {
		return nil, nil
	}
	// Re-check exact, alias, and owner-scoped Codex exclusions under the row lock.
	eligible, err := filterExcludedBackfillRows(
		ctx, tx, locked, markerID, s.machine, legacyMarkerMachines,
	)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(eligible))
	for i, r := range eligible {
		out[i] = r.ID
	}
	return out, nil
}

func bulkInsertCommitLinks(ctx context.Context, exec pgSessionExecer, links []publishedCommitLink) error {
	if len(links) == 0 {
		return nil
	}
	n := len(links)
	sessionIDs := make([]string, n)
	shas := make([]string, n)
	branches := make([]string, n)
	subjects := make([]string, n)
	repos := make([]string, n)
	origins := make([]string, n)
	msgOrdinals := make([]int, n)
	callIndices := make([]int, n)
	toolUseIDs := make([]string, n)
	committedAts := make([]string, n)
	hasTurnOrdinals := make([]bool, n)
	turnOrdinals := make([]int, n)
	turnTexts := make([]string, n)
	projects := make([]string, n)
	retaineds := make([]bool, n)
	for i, l := range links {
		sessionIDs[i] = l.sessionID
		shas[i] = l.sha
		branches[i] = l.branch
		subjects[i] = l.subject
		repos[i] = l.repository
		origins[i] = l.origin
		msgOrdinals[i] = l.messageOrdinal
		callIndices[i] = l.callIndex
		toolUseIDs[i] = l.toolUseID
		committedAts[i] = l.committedAt
		hasTurnOrdinals[i] = l.turnOrdinal.Valid
		turnOrdinals[i] = int(l.turnOrdinal.Int64)
		turnTexts[i] = l.turnText
		projects[i] = l.project
		retaineds[i] = l.retained
	}
	_, err := exec.ExecContext(ctx,
		`INSERT INTO commit_links (
			session_id, sha, branch, subject, repository, origin,
			message_ordinal, call_index, tool_use_id, committed_at,
			turn_ordinal, turn_text, project, retained
		)
		SELECT
			v.session_id, v.sha, v.branch, v.subject, v.repository, v.origin,
			v.message_ordinal, v.call_index, v.tool_use_id, v.committed_at,
			CASE WHEN v.has_turn_ordinal THEN v.turn_ordinal ELSE NULL END,
			v.turn_text, v.project, v.retained
		FROM unnest(
			$1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[],
			$7::int[], $8::int[], $9::text[], $10::text[],
			$11::boolean[], $12::int[], $13::text[], $14::text[], $15::boolean[]
		) AS v(
			session_id, sha, branch, subject, repository, origin,
			message_ordinal, call_index, tool_use_id, committed_at,
			has_turn_ordinal, turn_ordinal, turn_text, project, retained
		)`,
		sessionIDs, shas, branches, subjects, repos, origins,
		msgOrdinals, callIndices, toolUseIDs, committedAts,
		hasTurnOrdinals, turnOrdinals, turnTexts, projects, retaineds,
	)
	return err
}

func (s *Sync) backfillCommitLinks(
	ctx context.Context,
	markerID string,
	legacyMarkerMachines []string,
	eligibleRows []db.ScopedRelationshipProvenance,
	eligibleByID map[string]db.ScopedRelationshipProvenance,
	onProgress func(storage.PushProgress),
) error {
	start := time.Now()
	if len(eligibleRows) == 0 {
		log.Printf("pgsync: targeted commit links backfill cleaned 0 legacy session(s) and updated 0 session(s) in %s",
			time.Since(start).Round(time.Millisecond))
		return nil
	}
	legacyArg := normalizeLegacyMachinesArg(legacyMarkerMachines)

	// 1. Discover eligible owned in-scope sessions that carry legacy
	// transcript-scraped or non-full-SHA commit_links, then clean them in
	// bounded, row-locked transactions.
	var legacyCandidateIDs []string
	for offset := 0; offset < len(eligibleRows); offset += targetedBackfillReadChunk {
		end := min(offset+targetedBackfillReadChunk, len(eligibleRows))
		chunk := eligibleRows[offset:end]
		if err := func() error {
			ids := make([]string, len(chunk))
			machines := make([]string, len(chunk))
			for i, r := range chunk {
				ids[i] = r.ID
				machines[i] = db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine)
			}
			where := []string{
				"NOT c.retained",
				"(c.call_index <> -1 OR length(c.sha) NOT IN (40, 64) OR c.sha !~ '^[0-9a-f]+$')",
				pgOwnerMatchSQL("s", "$3", "v.pushed_machine", "$4"),
			}
			args := []any{ids, machines, markerID, legacyArg}
			where, args = s.appendPGProjectScope("s", where, args)
			rows, err := s.pg.QueryContext(ctx,
				`SELECT DISTINCT c.session_id
				 FROM commit_links c
				 JOIN sessions s ON s.id = c.session_id
				 JOIN unnest($1::text[], $2::text[]) AS v(id, pushed_machine) ON s.id = v.id
				 WHERE `+strings.Join(where, " AND "),
				args...,
			)
			if err != nil {
				return fmt.Errorf("finding legacy pg commit links for backfill: %w", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning legacy pg commit link session id: %w", err)
				}
				legacyCandidateIDs = append(legacyCandidateIDs, id)
			}
			return rows.Err()
		}(); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(eligibleRows),
			})
		}
	}
	slices.Sort(legacyCandidateIDs)

	cleanedSessions := 0
	for offset := 0; offset < len(legacyCandidateIDs); offset += commitLinksWriteBatchSize {
		end := min(offset+commitLinksWriteBatchSize, len(legacyCandidateIDs))
		batchIDs := legacyCandidateIDs[offset:end]
		batchRows := make([]db.ScopedRelationshipProvenance, 0, len(batchIDs))
		for _, id := range batchIDs {
			if r, ok := eligibleByID[id]; ok {
				batchRows = append(batchRows, r)
			}
		}
		cleaned, err := func() (int, error) {
			tx, err := s.pg.BeginTx(ctx, nil)
			if err != nil {
				return 0, fmt.Errorf("beginning pg commit links backfill cleanup: %w", err)
			}
			defer func() { _ = tx.Rollback() }()
			lockedIDs, err := s.lockOwnedBackfillSessions(ctx, tx, batchRows, markerID, legacyMarkerMachines)
			if err != nil {
				return 0, fmt.Errorf("locking pg sessions for legacy commit links cleanup: %w", err)
			}
			if len(lockedIDs) == 0 {
				return 0, nil
			}
			touchedSet := make(map[string]struct{})
			if err := func() error {
				delRows, err := tx.QueryContext(ctx,
					`DELETE FROM commit_links
					 WHERE NOT retained
					   AND (call_index <> -1 OR length(sha) NOT IN (40, 64) OR sha !~ '^[0-9a-f]+$')
					   AND session_id = ANY($1::text[])
					 RETURNING session_id`,
					lockedIDs,
				)
				if err != nil {
					return fmt.Errorf("deleting legacy pg commit links: %w", err)
				}
				defer func() { _ = delRows.Close() }()
				for delRows.Next() {
					var id string
					if err := delRows.Scan(&id); err != nil {
						return fmt.Errorf("scanning deleted legacy pg commit link session id: %w", err)
					}
					touchedSet[id] = struct{}{}
				}
				return delRows.Err()
			}(); err != nil {
				return 0, err
			}
			if len(touchedSet) > 0 {
				touchedIDs := make([]string, 0, len(touchedSet))
				for id := range touchedSet {
					touchedIDs = append(touchedIDs, id)
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE sessions SET updated_at = NOW() WHERE id = ANY($1::text[])`,
					touchedIDs,
				); err != nil {
					return 0, fmt.Errorf("bumping updated_at after legacy commit link cleanup: %w", err)
				}
			}
			if err := tx.Commit(); err != nil {
				return 0, fmt.Errorf("committing legacy pg commit links cleanup: %w", err)
			}
			return len(touchedSet), nil
		}()
		if err != nil {
			return err
		}
		cleanedSessions += cleaned
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(legacyCandidateIDs),
			})
		}
	}

	// 2. Read local in-scope trailer commit links and remaining PG commit links
	// (including any stray retained=true rows on live sessions, matching
	// publishedCommitLinks) for eligible owned in-scope sessions.
	localLinks, err := s.local.ListScopedCommitLinkRows(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	pgLinks := make(map[string]map[publishedCommitLink]struct{})
	for offset := 0; offset < len(eligibleRows); offset += targetedBackfillReadChunk {
		end := min(offset+targetedBackfillReadChunk, len(eligibleRows))
		chunk := eligibleRows[offset:end]
		if err := func() error {
			ids := make([]string, len(chunk))
			machines := make([]string, len(chunk))
			for i, r := range chunk {
				ids[i] = r.ID
				machines[i] = db.MirroredSessionMachine(backfillSessionDescriptor(r), s.machine)
			}
			where := []string{pgOwnerMatchSQL("s", "$3", "v.pushed_machine", "$4")}
			args := []any{ids, machines, markerID, legacyArg}
			where, args = s.appendPGProjectScope("s", where, args)
			pgRows, err := s.pg.QueryContext(ctx,
				`SELECT c.session_id,c.sha,c.branch,c.subject,c.repository,c.origin,
				        c.message_ordinal,c.call_index,c.tool_use_id,c.committed_at,
				        c.turn_ordinal,c.turn_text,c.project,c.retained
				 FROM commit_links c
				 JOIN sessions s ON s.id = c.session_id
				 JOIN unnest($1::text[], $2::text[]) AS v(id, pushed_machine) ON s.id = v.id
				 WHERE `+strings.Join(where, " AND "),
				args...,
			)
			if err != nil {
				return fmt.Errorf("reading pg commit links for backfill: %w", err)
			}
			defer func() { _ = pgRows.Close() }()
			for pgRows.Next() {
				var l publishedCommitLink
				if err := pgRows.Scan(
					&l.sessionID, &l.sha, &l.branch, &l.subject, &l.repository, &l.origin,
					&l.messageOrdinal, &l.callIndex, &l.toolUseID, &l.committedAt,
					&l.turnOrdinal, &l.turnText, &l.project, &l.retained,
				); err != nil {
					return fmt.Errorf("scanning pg commit link for backfill: %w", err)
				}
				if pgLinks[l.sessionID] == nil {
					pgLinks[l.sessionID] = make(map[publishedCommitLink]struct{})
				}
				pgLinks[l.sessionID][l] = struct{}{}
			}
			return pgRows.Err()
		}(); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(eligibleRows),
			})
		}
	}

	var toUpdate []db.ScopedRelationshipProvenance
	for _, r := range eligibleRows {
		if commitLinksMatch(pgLinks[r.ID], localLinks[r.ID]) {
			continue
		}
		toUpdate = append(toUpdate, r)
	}
	slices.SortFunc(toUpdate, func(a, b db.ScopedRelationshipProvenance) int {
		return strings.Compare(a.ID, b.ID)
	})

	updatedSessions := 0
	for offset := 0; offset < len(toUpdate); offset += commitLinksWriteBatchSize {
		end := min(offset+commitLinksWriteBatchSize, len(toUpdate))
		chunk := toUpdate[offset:end]
		wtx, err := s.pg.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("beginning pg commit links backfill batch: %w", err)
		}
		lockedIDs, err := s.lockOwnedBackfillSessions(ctx, wtx, chunk, markerID, legacyMarkerMachines)
		if err != nil {
			_ = wtx.Rollback()
			return fmt.Errorf("locking pg sessions for commit links backfill: %w", err)
		}
		if len(lockedIDs) > 0 {
			if _, err := wtx.ExecContext(ctx,
				`DELETE FROM commit_links WHERE session_id = ANY($1::text[])`,
				lockedIDs,
			); err != nil {
				_ = wtx.Rollback()
				return fmt.Errorf("deleting pg commit links for backfill batch: %w", err)
			}
			var insertRows []publishedCommitLink
			for _, id := range lockedIDs {
				for _, r := range localLinks[id] {
					insertRows = append(insertRows, newPublishedCommitLink(r, false))
				}
			}
			if err := bulkInsertCommitLinks(ctx, wtx, insertRows); err != nil {
				_ = wtx.Rollback()
				return fmt.Errorf("inserting pg commit links for backfill batch: %w", err)
			}
			if _, err := wtx.ExecContext(ctx,
				`UPDATE sessions SET updated_at = NOW() WHERE id = ANY($1::text[])`,
				lockedIDs,
			); err != nil {
				_ = wtx.Rollback()
				return fmt.Errorf("bumping updated_at after commit links backfill: %w", err)
			}
			updatedSessions += len(lockedIDs)
		}
		if err := wtx.Commit(); err != nil {
			return fmt.Errorf("committing pg commit links backfill batch: %w", err)
		}
		if onProgress != nil {
			onProgress(storage.PushProgress{
				Phase:         "backfilling",
				SessionsDone:  end,
				SessionsTotal: len(toUpdate),
			})
		}
	}

	log.Printf("pgsync: targeted commit links backfill cleaned %d legacy session(s) and updated %d session(s) in %s",
		cleanedSessions, updatedSessions, time.Since(start).Round(time.Millisecond))
	return nil
}
