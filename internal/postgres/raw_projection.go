package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
)

type rawBranch struct {
	ID, Source, Group, Member, Session, Revision, Manifest, Version string
	CapturedSession                                                 string
	Generation                                                      int64
	Active                                                          bool
	Payload                                                         []byte
}

func loadRawBranches(ctx context.Context, q hostedQuerier, where string, arg string) ([]rawBranch, error) {
	rows, err := q.QueryContext(ctx, `SELECT branch_id,source_id,group_id,member_id,session_id,content_revision,manifest_id,processing_version,projection_generation,active,prior_payload,captured_session_id FROM raw_session_branches WHERE `+where+`=$1 ORDER BY branch_id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var branches []rawBranch
	for rows.Next() {
		var b rawBranch
		if err = rows.Scan(&b.ID, &b.Source, &b.Group, &b.Member, &b.Session, &b.Revision, &b.Manifest, &b.Version, &b.Generation, &b.Active, &b.Payload, &b.CapturedSession); err != nil {
			return nil, err
		}
		branches = append(branches, b)
	}
	return branches, rows.Err()
}

func (s *RawProjectionStore) Project(ctx context.Context, lease rawderive.JobLease, m rawsync.CanonicalManifest, parsed rawderive.ParsedManifest) error {
	if err := s.validateManifest(m); err != nil {
		return err
	}
	if parsed.Tombstone != (m.Manifest.Kind == rawsync.ManifestTombstone) {
		return errors.New("raw projection tombstone mismatch")
	}
	if o := parsed.Outcome; parsed.Tombstone && (len(o.Results) > 0 || len(o.ExcludedSessionIDs) > 0 || len(o.SourceErrors) > 0 || o.ResultSetComplete || o.ForceReplace) {
		return errors.New("tombstone cannot carry a parse outcome")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = s.lockHead(ctx, tx, m); err != nil {
		return err
	}
	if err = s.lockLease(ctx, tx, m, lease); err != nil {
		return err
	}
	source := rawSourceID(m)
	prior, err := loadRawBranches(ctx, tx, "source_id", source)
	if err != nil {
		return err
	}
	groups := map[string]string{}
	keys := map[string]string{}
	priorByGroup := map[string]rawBranch{}
	for _, b := range prior {
		groups[b.Group] = ""
		priorByGroup[b.Group] = b
	}
	candidates := map[string]ingest.Candidate{}
	for _, r := range parsed.Outcome.Results {
		c, err := ingest.PrepareCandidate(ctx, r.Result, s.options.Content)
		if err != nil {
			return err
		}
		c.Messages = db.PublishUserImages(c.Messages, "")
		if slices.Contains(parsed.Outcome.ExcludedSessionIDs, c.Session.ID) {
			continue
		}
		if c.Session.ID == "" || c.Session.Agent == "" {
			return errors.New("raw projection member identity missing")
		}
		group, key := rawGroupID(m, c.Session)
		if c.Parsed.Session.HasOpenClawStrippedNavigation && len(c.Messages) == 0 {
			if _, exists := priorByGroup[group]; !exists {
				continue
			}
		}
		if _, duplicate := candidates[group]; duplicate {
			return errors.New("duplicate raw projection member")
		}
		groups[group] = rawBaseAlias(m, c.Session)
		keys[group] = key
		candidates[group] = c
	}
	ordered := make([]string, 0, len(groups))
	for group := range groups {
		ordered = append(ordered, group)
	}
	slices.Sort(ordered)
	// Lock known and newly introduced public aliases, plus outgoing spawn
	// targets, before sorted group locks. This includes first publication,
	// where legacy validation cannot lock a row, and serializes concurrent
	// launcher/worker imports and link removals in one lock order.
	aliases, err := queryStrings(ctx, tx, `SELECT alias_id FROM raw_session_public_aliases WHERE group_id=ANY($1) ORDER BY alias_id`, ordered)
	if err != nil {
		return err
	}
	priorTargets, err := queryStrings(ctx, tx, rawGroupSpawnTargetsSQL, ordered)
	if err != nil {
		return err
	}
	aliases = append(aliases, priorTargets...)
	for group, base := range groups {
		if base != "" {
			c := candidates[group]
			aliases = append(aliases, base, base+"~"+rawDigest("branch-v1", group, source), c.Session.ID)
			aliases = append(aliases, pgSessionAliasIDs(c.Session)...)
			aliases = append(aliases, rawCandidateSpawnTargets(c.Messages)...)
		}
	}
	if err = lockHostedAliases(ctx, tx, aliases); err != nil {
		return err
	}
	for _, group := range ordered {
		if base := groups[group]; base != "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO raw_session_groups(group_id,provider,logical_key,base_alias) VALUES($1,$2,$3,$4) ON CONFLICT(group_id) DO NOTHING`, group, candidates[group].Session.Agent, keys[group], base)
			if err != nil {
				return err
			}
		}
		var storedKey string
		err = tx.QueryRowContext(ctx, `SELECT logical_key FROM raw_session_groups WHERE group_id=$1 FOR UPDATE`, group).Scan(&storedKey)
		if err != nil {
			return err
		}
		if key, ok := keys[group]; ok && key != storedKey {
			return errors.New("raw logical identity digest collision")
		}
	}
	complete := parsed.Tombstone || parsed.Outcome.ResultSetComplete && len(parsed.Outcome.SourceErrors) == 0
	for _, r := range parsed.Outcome.Results {
		if r.DataVersion == parser.DataVersionNeedsRetry || r.RetryReason != "" {
			complete = false
		}
	}
	changed := false
	derivedChanged := false
	fresh := make(map[string][]byte)
	dialogueChanges := make([]string, 0)
	for _, group := range ordered {
		c, ok := candidates[group]
		if !ok {
			continue
		}
		previous, exists := priorByGroup[group]
		var old ingest.PreparedSession
		var history *ingest.PriorSession
		if exists {
			metadata, decodeErr := decodeRawPayload(previous.Payload)
			if decodeErr != nil {
				return decodeErr
			}
			old.Session = metadata.Session
		}
		oldLoaded := false
		loadOld := func(ctx context.Context) error {
			if oldLoaded {
				return nil
			}
			payload, loadErr := loadRawPayload(ctx, tx, previous.CapturedSession)
			if loadErr != nil {
				return loadErr
			}
			payload.Session = old.Session
			old = payload
			oldLoaded = true
			return nil
		}
		if exists {
			history = &ingest.PriorSession{
				Session: old.Session,
				LoadMessages: func(ctx context.Context) ([]db.Message, error) {
					if err := loadOld(ctx); err != nil {
						return nil, err
					}
					return old.Messages, nil
				},
			}
		}
		decision, err := ingest.ReconcileProviderHistory(ctx, c, history, s.options.Content)
		if err != nil {
			return err
		}
		var codexCloud *ingest.CodexCloudPrior
		if exists && c.Session.Agent == string(parser.AgentCodexCloud) {
			if err := loadOld(ctx); err != nil {
				return err
			}
			codexCloud = &ingest.CodexCloudPrior{Session: old.Session, UsageEvents: old.UsageEvents, PlanUsage: old.PlanUsage, Current: previous.Version == lease.ProcessingVersion}
			if ingest.CodexCloudKeepReason(len(c.Messages), *codexCloud) != "" {
				decision.Action = ingest.HistoryPreserve
				decision.PriorContributed = true
			}
		}
		if err = keepRetriedAntigravity(ctx, parsed, c, exists, loadOld, &old, &decision); err != nil {
			return err
		}
		var prepared ingest.PreparedSession
		var signalSession db.Session
		if decision.Action == ingest.HistoryPreserve {
			if err := loadOld(ctx); err != nil {
				return err
			}
			prepared = old
			if s.options.Content.ArchiveContent.OmitsToolContent() {
				prepared.Signals.ToolObservations = []db.ToolObservation{}
			} else if prepared.Signals.ToolObservations == nil {
				prepared.Signals.ToolObservations = ingest.ComputeToolObservations(prepared.Session, ingest.ExtractToolCallRows(prepared.Messages))
			}
			// Refresh preserved signals with current automation status under the
			// group lock while keeping prepared.Session, payload, and content
			// revision unchanged.
			signalSession = prepared.Session
			var currentAutomated bool
			err = tx.QueryRowContext(ctx, `SELECT is_automated FROM sessions WHERE id=$1`, previous.CapturedSession).Scan(&currentAutomated)
			if err == nil {
				signalSession.IsAutomated = currentAutomated
			} else if errors.Is(err, sql.ErrNoRows) {
				signalSession.IsAutomated = refreshRawSessionAutomation(
					prepared.Session, prepared.Messages, s.options.Content.ArchiveContent.UsageOnly(),
				)
			} else {
				return err
			}
		} else {
			if c.Parsed.Session.HasOpenClawStrippedNavigation && len(decision.Candidate.Messages) == 0 {
				continue
			}
			prepared, err = ingest.Finalize(ctx, decision.Candidate, s.options.Content)
			if err != nil {
				return err
			}
			if codexCloud != nil && ingest.CarryCodexCloudUsage(&prepared, *codexCloud) {
				decision.PriorContributed = true
				// Finalize derived the signals before the carry put back the
				// saved peak context, which the context signals read.
				prepared.Signals, prepared.Findings = ingest.ComputeSignalsAndSecrets(prepared.Session, prepared.Messages)
				if s.options.Content.ArchiveContent.OmitsToolContent() {
					prepared.Signals.ToolObservations = []db.ToolObservation{}
				}
			}
			signalSession = prepared.Session
		}
		prepared.Signals = ingest.RefreshSignalRecencyAt(signalSession, prepared.Messages, prepared.Signals, s.options.Now())
		revision, err := rawContentRevision(prepared)
		if err != nil {
			return err
		}
		sessionID := "raw-row-" + rawDigest("row-v1", group, revision)
		branchID := rawDigest("branch-v1", group, source)
		payload, err := encodeRawPayload(prepared)
		if err != nil {
			return err
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO raw_content_revisions(session_id,group_id,content_revision,payload) VALUES($1,$2,$3,$4) ON CONFLICT(session_id) DO NOTHING`, sessionID, group, revision, payload)
		if err != nil {
			return err
		}
		count, err := inserted.RowsAffected()
		if err != nil {
			return err
		}
		// Reuse only bytes inserted by this transaction. Conflicts retain
		// their stored payload and mutable derived state, except when a
		// re-projected subagent supplies updated relationship provenance.
		if count == 1 {
			fresh[sessionID] = payload
		} else {
			provChanged, err := syncRawRelationshipProvenance(ctx, tx, sessionID, prepared, payload)
			if err != nil {
				return err
			}
			changed = changed || provChanged
		}
		dialogueChanged, err := syncRawDialogue(ctx, tx, sessionID, prepared.Messages)
		if err != nil {
			return err
		}
		derivedChanged = derivedChanged || dialogueChanged
		if dialogueChanged {
			dialogueChanges = append(dialogueChanges, sessionID)
		}
		visibleChange, err := publishRawRecency(ctx, tx, sessionID, prepared.Signals)
		if err != nil {
			return err
		}
		derivedChanged = derivedChanged || visibleChange

		metadata, err := encodeRawPayload(ingest.PreparedSession{Session: prepared.Session})
		if err != nil {
			return err
		}
		observed, err := encodeRawPayload(ingest.PreparedSession{Session: c.Session})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO raw_session_branches(branch_id,source_id,group_id,member_id,session_id,content_revision,manifest_id,processing_version,projection_generation,active,prior_payload,captured_session_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$5)
 ON CONFLICT(branch_id) DO UPDATE SET
 session_id=CASE WHEN raw_session_branches.captured_session_id=EXCLUDED.captured_session_id THEN raw_session_branches.session_id ELSE EXCLUDED.session_id END,
 content_revision=CASE WHEN raw_session_branches.captured_session_id=EXCLUDED.captured_session_id THEN raw_session_branches.content_revision ELSE EXCLUDED.content_revision END,
 captured_session_id=EXCLUDED.captured_session_id,manifest_id=EXCLUDED.manifest_id,processing_version=EXCLUDED.processing_version,projection_generation=EXCLUDED.projection_generation,active=true,prior_payload=EXCLUDED.prior_payload`, branchID, source, group, c.Session.ID, sessionID, revision, m.ManifestID, lease.ProcessingVersion, lease.ProjectionGeneration, metadata)
		if err != nil {
			return err
		}
		if err = writeRawLinks(ctx, tx, branchID, prepared); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO raw_source_contributions(branch_id,manifest_id,payload,projection_generation,processing_version,prior_contributed) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(branch_id,manifest_id,projection_generation) DO NOTHING`, branchID, m.ManifestID, observed, lease.ProjectionGeneration, lease.ProcessingVersion, decision.PriorContributed)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO raw_session_public_aliases(alias_id,group_id,anchor_branch) VALUES($1,$2,''),($3,$2,$4) ON CONFLICT(alias_id,group_id) DO NOTHING`, groups[group], group, groups[group]+"~"+branchID, branchID)
		if err != nil {
			return err
		}

		// Keep parser IDs for source-owned relationships even when the public
		// base alias is scoped to a database with local row IDs.
		for _, alias := range append([]string{c.Session.ID}, pgSessionAliasIDs(c.Session)...) {
			_, err = tx.ExecContext(ctx, `INSERT INTO raw_session_public_aliases(alias_id,group_id,anchor_branch) VALUES($1,$2,'') ON CONFLICT(alias_id,group_id) DO NOTHING`, alias, group)
			if err != nil {
				return err
			}
		}
		changed = changed || !exists || !previous.Active || previous.CapturedSession != sessionID
	}
	// A complete archive snapshot can omit sessions that must remain retained.
	// A tombstone reports that the source left its device, not that the user
	// or the provider removed its sessions, so it withdraws no membership.
	replaceMembership := complete && parsed.Outcome.ForceReplace
	for _, b := range prior {
		_, present := candidates[b.Group]
		excluded := slices.Contains(parsed.Outcome.ExcludedSessionIDs, b.Member)
		if b.Active && (excluded || !present && replaceMembership) {
			_, err = tx.ExecContext(ctx, `UPDATE raw_session_branches SET active=false WHERE branch_id=$1`, b.ID)
			if err != nil {
				return err
			}
			changed = true
		}
	}
	for _, group := range ordered {
		linksChanged, err := syncSelectedRawPRLinks(ctx, tx, group, dialogueChanges)
		if err != nil {
			return err
		}
		derivedChanged = derivedChanged || linksChanged
	}
	staleFrictionGroups := make(map[string]bool)
	for _, group := range ordered {
		stale, staleErr := rawGroupHasStaleFriction(ctx, tx, group)
		if staleErr != nil {
			return staleErr
		}
		if stale {
			staleFrictionGroups[group] = true
		}
	}
	// Materialization is serialized per group by the group locks taken above.
	// The corpus row is shared with manifest acceptance and every other
	// projection, so it is locked only after every row write.
	var embeddings []rawEmbeddingChange
	if changed || len(staleFrictionGroups) > 0 {
		for _, group := range ordered {
			if !changed && !staleFrictionGroups[group] {
				continue
			}
			changes, err := s.materializeGroup(ctx, tx, group, fresh)
			if err != nil {
				return err
			}
			embeddings = append(embeddings, changes...)
		}
	}
	_, err = tx.ExecContext(ctx, rawSourceProofDeleteSQL, source)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_sources(branch_id,group_id,source_id,session_id,physical_session_id,manifest_id,content_revision,processing_version,projection_generation) SELECT b.branch_id,b.group_id,b.source_id,b.captured_session_id,s.id,b.manifest_id,c.content_revision,b.processing_version,b.projection_generation FROM raw_session_branches b JOIN raw_content_revisions c ON c.session_id=b.captured_session_id LEFT JOIN sessions s ON s.id=b.session_id WHERE b.source_id=$1 AND b.active`, source)
	if err != nil {
		return err
	}
	if changed {
		spawnChanged, err := reconcileRawSpawnLinks(ctx, tx, ordered, aliases)
		if err != nil {
			return err
		}
		derivedChanged = derivedChanged || spawnChanged
	}

	diagnostics := fmt.Sprintf("results=%d errors=%d complete=%t", len(parsed.Outcome.Results), len(parsed.Outcome.SourceErrors), complete)
	if parsed.Tombstone {
		diagnostics = "tombstone"
	}
	_, err = tx.ExecContext(ctx, `UPDATE raw_source_projections SET last_attempt_manifest_id=$2,successful_manifest_id=CASE WHEN $5 THEN $2 ELSE successful_manifest_id END,membership_complete=$3,diagnostics=$4 WHERE source_id=$1`, source, m.ManifestID, complete, diagnostics, complete || len(candidates) > 0)
	if err != nil {
		return err
	}
	if changed || derivedChanged || len(staleFrictionGroups) > 0 {
		if err = publishRawRevision(ctx, tx, changed, embeddings); err != nil {
			return err
		}
	}
	// The job row is already locked, so completing it cannot wait. Checking the
	// lease after the corpus row wait keeps an expired lease from committing.
	outcome, err := completeProjectionJob(ctx, tx, lease, complete, s.options.RetryPolicy)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if outcome != 0 {
		return outcome
	}
	return nil
}

// loadRawPayload is transaction-bound and does not use alias resolution.
// keepRetriedAntigravity keeps the hosted replies and usage of an Antigravity
// session whose new parse is marked for retry, as local sync does: the
// fallback parse is low fidelity and a later full capture replaces it. A
// first capture with nothing hosted still publishes the fallback.
func keepRetriedAntigravity(
	ctx context.Context, parsed rawderive.ParsedManifest, c ingest.Candidate, hasPrior bool,
	loadOld func(context.Context) error, old *ingest.PreparedSession, decision *ingest.HistoryResult,
) error {
	if !hasPrior || c.Session.Agent != string(parser.AgentAntigravityCLI) {
		return nil
	}
	retry := slices.ContainsFunc(parsed.Outcome.Results, func(r parser.ParseResultOutcome) bool {
		return r.Result.Session.ID == c.Session.ID && (r.DataVersion == parser.DataVersionNeedsRetry || r.RetryReason != "")
	})
	if !retry {
		return nil
	}
	if err := loadOld(ctx); err != nil {
		return err
	}
	if len(old.Messages) > 0 || len(old.UsageEvents) > 0 {
		decision.Action = ingest.HistoryPreserve
		decision.PriorContributed = true
	}
	return nil
}

func loadRawPayload(ctx context.Context, tx *sql.Tx, id string) (ingest.PreparedSession, error) {
	return loadRawPayloadBytes(ctx, tx, id, nil)
}

func rawCandidateSpawnTargets(messages []db.Message) []string {
	var targets []string
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			if tc.SubagentSessionID != "" {
				targets = append(targets, tc.SubagentSessionID)
			}
			for _, ev := range tc.ResultEvents {
				if ev.SubagentSessionID != "" {
					targets = append(targets, ev.SubagentSessionID)
				}
			}
		}
	}
	return targets
}

// syncRawRelationshipProvenance updates stored relationship provenance when a
// re-projected subagent has an unchanged content revision (for example, a Grok
// run that gains an explicit subagent summary marker without changing messages).
// Explicit child provenance (including conservative legacy Grok recoveries) is
// never downgraded back to an inferred worker role.
func syncRawRelationshipProvenance(
	ctx context.Context, tx *sql.Tx, sessionID string, prepared ingest.PreparedSession, payload []byte,
) (bool, error) {
	inRel, inInferred, ok := prepared.Session.RelationshipProvenance()
	if !ok || inRel != string(parser.RelSubagent) {
		return false, nil
	}
	var storedBytes []byte
	if err := tx.QueryRowContext(ctx,
		`SELECT payload FROM raw_content_revisions WHERE session_id=$1 FOR UPDATE`, sessionID,
	).Scan(&storedBytes); err != nil {
		return false, err
	}
	stored, err := decodeRawPayload(storedBytes)
	if err != nil {
		return false, err
	}
	storedRel := db.PersistedParserRelationship(stored.Session)
	storedInferred := db.SessionRelationshipInferred(stored.Session)
	if storedRel == inRel && (!storedInferred || inInferred) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE raw_content_revisions SET payload=$2 WHERE session_id=$1`, sessionID, payload,
	); err != nil {
		return false, err
	}
	effectiveRel := db.SessionRelationship(prepared.Session)
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET parser_relationship_type=$2,
		     relationship_inferred=$3,
		     relationship_type=CASE WHEN $3 THEN relationship_type ELSE $4 END,
		     updated_at=NOW()
		 WHERE id=$1
		   AND (parser_relationship_type IS DISTINCT FROM $2
		        OR relationship_inferred IS DISTINCT FROM $3
		        OR (NOT $3 AND relationship_type IS DISTINCT FROM $4))`,
		sessionID, inRel, inInferred, effectiveRel,
	); err != nil {
		return false, err
	}
	return true, nil
}

func loadRawPayloadBytes(ctx context.Context, tx *sql.Tx, id string, payload []byte) (ingest.PreparedSession, error) {
	var recency []byte
	var err error
	if payload == nil {
		err = tx.QueryRowContext(ctx, `SELECT payload,recency_state FROM raw_content_revisions WHERE session_id=$1`, id).Scan(&payload, &recency)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT recency_state FROM raw_content_revisions WHERE session_id=$1`, id).Scan(&recency)
	}
	if err != nil {
		return ingest.PreparedSession{}, err
	}
	// Fresh rows use the same gob representation and mutable overlays as
	// retained rows; gob can change optional zero values during decoding.
	p, err := decodeRawPayload(payload)
	if err != nil {
		return p, err
	}
	if string(recency) != "{}" {
		state, err := decodeRawRecency(recency)
		if err != nil {
			return p, err
		}
		state.apply(&p.Signals)
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal, dialogue_text, is_content FROM raw_message_dialogue WHERE session_id=$1`, id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	type storedDialogue struct {
		text      string
		isContent bool
	}
	dialogue := make(map[int]storedDialogue)
	for rows.Next() {
		var ordinal int
		var stored storedDialogue
		if err := rows.Scan(&ordinal, &stored.text, &stored.isContent); err != nil {
			return p, err
		}
		dialogue[ordinal] = stored
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	for i := range p.Messages {
		stored, ok := dialogue[p.Messages[i].Ordinal]
		switch {
		case !ok:
			p.Messages[i].DialogueText = nil
		case stored.isContent:
			p.Messages[i].DialogueText = new(p.Messages[i].Content)
		default:
			p.Messages[i].DialogueText = new(stored.text)
		}
	}
	return p, nil
}

func rawPhysicalExists(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var kind string
	err := tx.QueryRowContext(ctx, `SELECT provenance_kind FROM sessions WHERE id=$1`, id).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if kind != "raw" {
		return false, errors.New("raw physical identity conflicts with legacy proof")
	}
	return true, nil
}
