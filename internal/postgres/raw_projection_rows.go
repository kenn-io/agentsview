package postgres

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	rawSourceProofDeleteSQL = `DELETE FROM session_sources WHERE source_id=$1`
	rawSourceProofAttachSQL = `UPDATE session_sources p SET physical_session_id=b.session_id FROM raw_session_branches b WHERE b.branch_id=p.branch_id AND b.active AND b.session_id=$1`
	rawSourceProofDetachSQL = `UPDATE session_sources SET physical_session_id=NULL WHERE physical_session_id=$1`
	rawGroupContentsSQL     = `SELECT id,raw_content_revision FROM sessions WHERE raw_group_id=$1 AND raw_group_id<>'' UNION SELECT session_id,content_revision FROM raw_session_branches WHERE group_id=$1 AND active ORDER BY 1`
)

func rawGroupHasStaleFriction(
	ctx context.Context, tx *sql.Tx, group string,
) (bool, error) {
	var stale bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM (
			SELECT id FROM sessions WHERE raw_group_id=$1 AND raw_group_id<>''
			UNION
			SELECT session_id FROM raw_session_branches WHERE group_id=$1 AND active
		) AS raw_sessions
		JOIN sessions s ON s.id=raw_sessions.id
		WHERE s.friction_rules_version NOT IN ($2, $3)
	)`, group, friction.RulesVersion, friction.SkippedRulesVersion).Scan(&stale)
	return stale, err
}

// syncSelectedRawPRLinks refreshes materialized revisions selected by active
// branches, including longer retained captures whose source has departed.
func syncSelectedRawPRLinks(ctx context.Context, tx *sql.Tx, group string, dialogueChanges []string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT b.session_id,s.data_version FROM raw_session_branches b JOIN sessions s ON s.id=b.session_id WHERE b.group_id=$1 AND b.active AND (s.data_version<$2 OR b.session_id=ANY($3::text[]))`, group, db.CurrentMirrorDataVersion(), dialogueChanges)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var version int
		if err := rows.Scan(&id, &version); err != nil {
			return false, err
		}
		if version > db.CurrentDataVersion() {
			return false, &db.DataVersionTooNewError{DatabaseVersion: version, BinaryVersion: db.CurrentDataVersion()}
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	changed := false
	for _, id := range ids {
		payload, err := loadRawPayload(ctx, tx, id)
		if err != nil {
			return false, err
		}
		promptLinks, err := db.PromptPRLinksContext(ctx, payload.Messages)
		if err != nil {
			return false, err
		}
		toolLinks, err := db.ToolCallPRLinks(ctx, payload.Messages)
		if err != nil {
			return false, err
		}
		links := db.EncodePRLinks(parser.CombinePRLinks(payload.Session.PRLinks, promptLinks, toolLinks))
		var linksChanged bool
		err = tx.QueryRowContext(ctx, `WITH prior AS (
 SELECT pr_links FROM sessions WHERE id=$1 FOR UPDATE
), updated AS (
 UPDATE sessions SET pr_links=$2,data_version=GREATEST(data_version,$3)
 FROM prior WHERE id=$1 AND (sessions.pr_links IS DISTINCT FROM $2 OR data_version<$3)
 RETURNING prior.pr_links IS DISTINCT FROM $2 AS links_changed
)
SELECT COALESCE((SELECT links_changed FROM updated),false)`, id, links, db.CurrentMirrorDataVersion()).Scan(&linksChanged)
		if err != nil {
			return false, err
		}
		changed = changed || linksChanged
	}
	return changed, nil
}

// rawEmbeddingChange is a physical session whose embeddings must follow a
// materialization once that materialization has a corpus revision.
type rawEmbeddingChange struct{ session, revision, action string }

// publishRawRevision issues the corpus revision for rows the caller has already
// written and queues their embedding work under it. It locks the corpus row,
// which manifest acceptance and every other publication also update, so
// nothing after it in the transaction may wait on another transaction's lock.
// The outbox rows record the selection revision read under that lock, which is
// the one the transaction commits with.
func publishRawRevision(ctx context.Context, tx *sql.Tx, identityChanged bool, changes []rawEmbeddingChange) error {
	var corpus int64
	err := tx.QueryRowContext(ctx, `INSERT INTO raw_corpus_state(singleton,corpus_revision,identity_revision) VALUES(1,1,CASE WHEN $1 THEN 1 ELSE 0 END) ON CONFLICT(singleton) DO UPDATE SET corpus_revision=raw_corpus_state.corpus_revision+1,identity_revision=raw_corpus_state.identity_revision+EXCLUDED.identity_revision RETURNING corpus_revision`, identityChanged).Scan(&corpus)
	if err != nil || len(changes) == 0 {
		return err
	}
	sessions := make([]string, len(changes))
	revisions := make([]string, len(changes))
	actions := make([]string, len(changes))
	for i, c := range changes {
		sessions[i], revisions[i], actions[i] = c.session, c.revision, c.action
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO raw_embedding_outbox(session_id,corpus_revision,content_revision,action,selection_revision) SELECT c.session_id,$2,c.content_revision,c.action,s.selection_revision FROM unnest($1::text[],$3::text[],$4::text[]) AS c(session_id,content_revision,action) CROSS JOIN raw_corpus_state s WHERE s.singleton=1 ON CONFLICT DO NOTHING`, sessions, corpus, revisions, actions)
	return err
}

// materializeGroup requires the caller to hold the group's row lock. It
// returns the embedding changes for the caller to pass to publishRawRevision.
func (s *RawProjectionStore) materializeGroup(ctx context.Context, tx *sql.Tx, group string, fresh map[string][]byte) ([]rawEmbeddingChange, error) {
	if err := reconcileRawPrefixes(ctx, tx, group); err != nil {
		return nil, err
	}
	branches, err := loadRawBranches(ctx, tx, "group_id", group)
	if err != nil {
		return nil, err
	}
	overlays, err := loadRawOverlays(ctx, tx, group)
	if err != nil {
		return nil, err
	}
	cohorts := map[string][]rawBranch{}
	for _, b := range branches {
		if b.Active && !overlays.boolean(b.ID, "excluded") {
			cohorts[b.Session] = append(cohorts[b.Session], b)
		}
	}
	rows, err := tx.QueryContext(ctx, rawGroupContentsSQL, group)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type content struct{ id, revision string }
	var contents []content
	var changes []rawEmbeddingChange
	for rows.Next() {
		var c content
		if err = rows.Scan(&c.id, &c.revision); err != nil {
			rows.Close()
			return nil, err
		}
		contents = append(contents, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, c := range contents {
		exists, err := rawPhysicalExists(ctx, tx, c.id)
		if err != nil {
			return nil, err
		}
		members := cohorts[c.id]
		action := "reconcile"
		if len(members) == 0 {
			if !exists {
				continue
			}
			if _, err = tx.ExecContext(ctx, rawSourceProofDetachSQL, c.id); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=$1`, c.id); err != nil {
				return nil, err
			}
			action = "remove"
		} else {
			if !exists {
				// Prefix reconciliation may select a retained revision instead of
				// the new capture. Reuse only the selected, freshly inserted row.
				encoded := fresh[c.id]
				delete(fresh, c.id)
				payload, err := loadRawPayloadBytes(ctx, tx, c.id, encoded)
				if err != nil {
					return nil, err
				}
				if err = s.writePayload(ctx, tx, c.id, group, c.revision, payload); err != nil {
					return nil, err
				}
			} else if err = s.refreshStaleRawFriction(
				ctx, tx, c.id, c.revision,
			); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, rawSourceProofAttachSQL, c.id); err != nil {
				return nil, err
			}
			if err = s.materializeCuration(ctx, tx, group, c.id, members); err != nil {
				return nil, err
			}
		}
		if !exists || action == "remove" {
			changes = append(changes, rawEmbeddingChange{session: c.id, revision: c.revision, action: action})
		}
	}
	return changes, recomputeRawRollout(ctx, tx, group)
}

func (s *RawProjectionStore) refreshStaleRawFriction(
	ctx context.Context, tx *sql.Tx, id, revision string,
) error {
	var storedVersion string
	if err := tx.QueryRowContext(ctx,
		`SELECT friction_rules_version FROM sessions WHERE id=$1 FOR UPDATE`, id,
	).Scan(&storedVersion); err != nil {
		return err
	}
	if storedVersion == friction.RulesVersion || storedVersion == friction.SkippedRulesVersion {
		return nil
	}
	p, err := loadRawPayload(ctx, tx, id)
	if err != nil {
		return err
	}
	p.Session.ID = id
	p.Session.FilePath = nil
	p.Session.Machine = "hosted"
	p.Session.TranscriptRevision = &revision
	p.Session.DataVersion = db.CurrentMirrorDataVersion()
	if err := ingest.RefreshFriction(&p, s.options.Content); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET friction_count=$2,
		friction_rules_version=$3,friction_hash=$4,updated_at=NOW() WHERE id=$1`,
		id, p.Session.FrictionCount, p.Session.FrictionRulesVersion,
		p.Session.FrictionHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM friction_findings WHERE session_id=$1`, id,
	); err != nil {
		return err
	}
	return insertPGFrictionFindings(ctx, tx, id, p.Friction.Findings)
}

// syncRawDialogue runs under Project's group locks and lease fence. It keeps
// retained and materialized dialogue current without changing content identity
// or embeddings, and reports changes for corpus revision publication. One
// statement compares in the database and writes only rows that differ, so an
// unchanged reprojection neither reads dialogue back nor locks retained rows.
func syncRawDialogue(ctx context.Context, tx *sql.Tx, id string, messages []db.Message) (bool, error) {
	ordinals := make([]int, 0, len(messages))
	dialogue := make([]string, 0, len(messages))
	isContent := make([]bool, 0, len(messages))
	for _, m := range messages {
		if m.DialogueText == nil {
			continue
		}
		// A copy of content is stored as an empty marked row, which
		// loadRawPayloadBytes restores from the payload's content.
		stored, copied := db.StoredDialogue(m.Content, m.ThinkingText, m.DialogueText)
		text := ""
		if stored != nil {
			text = sanitizePG(*stored)
		}
		ordinals = append(ordinals, m.Ordinal)
		dialogue = append(dialogue, text)
		isContent = append(isContent, copied)
	}
	var retained, materialized int
	err := tx.QueryRowContext(ctx, `WITH input AS (
 SELECT u.ordinal, u.dialogue, u.is_content,
  CASE WHEN u.is_content THEN NULL ELSE u.dialogue END AS materialized
 FROM unnest($2::int[],$3::text[],$5::bool[]) AS u(ordinal,dialogue,is_content)
), upserted AS (
 INSERT INTO raw_message_dialogue(session_id,ordinal,dialogue_text,is_content)
 SELECT $1,i.ordinal,i.dialogue,i.is_content FROM input i
 LEFT JOIN raw_message_dialogue r ON r.session_id=$1 AND r.ordinal=i.ordinal
 WHERE r.dialogue_text IS DISTINCT FROM i.dialogue OR r.is_content IS DISTINCT FROM i.is_content
 ON CONFLICT(tenant_id,session_id,ordinal) DO UPDATE SET dialogue_text=EXCLUDED.dialogue_text, is_content=EXCLUDED.is_content
 RETURNING 1
), pruned AS (
 DELETE FROM raw_message_dialogue WHERE session_id=$1 AND ordinal <> ALL($2::int[]) RETURNING 1
), updated AS (
 UPDATE messages AS m SET dialogue_text=i.materialized
 FROM messages cur LEFT JOIN input i ON i.ordinal=cur.ordinal
 WHERE cur.session_id=$1 AND m.session_id=$1 AND m.ordinal=cur.ordinal
  AND m.dialogue_text IS DISTINCT FROM i.materialized
 RETURNING 1
), versioned AS (
 UPDATE sessions SET data_version=$4
 WHERE id=$1 AND data_version<$4 AND EXISTS(SELECT 1 FROM updated)
)
SELECT (SELECT count(*) FROM upserted)+(SELECT count(*) FROM pruned),
 (SELECT count(*) FROM updated)`,
		id, ordinals, dialogue, db.CurrentMirrorDataVersion(), isContent).Scan(&retained, &materialized)
	if err != nil {
		return false, err
	}
	return retained+materialized > 0, nil
}

func (s *RawProjectionStore) writePayload(ctx context.Context, tx *sql.Tx, id, group, revision string, p ingest.PreparedSession) error {
	// Capture parser provenance while p.Session.ID still holds the original
	// identifier (such as agent-*), before replacing it with the hosted row ID.
	if _, _, ok := p.Session.RelationshipProvenance(); !ok {
		p.Session.RecordParserRelationship()
	}
	p.Session.ID = id
	p.Session.FilePath = nil
	p.Session.Machine = "hosted"
	p.Session.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	p.Session.TranscriptRevision = &revision
	p.Session.DataVersion = db.CurrentMirrorDataVersion()
	p.Session.IsAutomated = refreshRawSessionAutomation(
		p.Session, p.Messages, s.options.Content.ArchiveContent.UsageOnly(),
	)
	p.Session.RelationshipType = db.SessionRelationship(p.Session)
	if !s.options.Content.ArchiveContent.UsageOnly() {
		priorPending := p.Signals.SignalsPendingSince
		p.Signals = ingest.RefreshSignalRecencyAt(p.Session, p.Messages, p.Signals, s.options.Now())
		if priorPending != nil && p.Signals.SignalsPendingSince != nil {
			p.Signals.SignalsPendingSince = priorPending
		}
	}
	if err := ingest.RefreshFriction(&p, s.options.Content); err != nil {
		return err
	}
	// Full shared preparation computes signals independently of Session. Copy
	// matching scalar fields, then the quality scalar fields expected by the
	// existing SQL kernel. This does not encode public JSON or omit hidden fields.
	copyRawSignalFields(&p.Session, p.Signals)
	db.ApplyToolObservations(p.Messages, p.Signals.ToolObservations)
	for i := range p.UsageEvents {
		p.UsageEvents[i].SessionID = id
	}
	for i := range p.Findings {
		p.Findings[i].SessionID = id
	}
	promptLinks, err := db.PromptPRLinksContext(ctx, p.Messages)
	if err != nil {
		return err
	}
	toolLinks, err := db.ToolCallPRLinks(ctx, p.Messages)
	if err != nil {
		return err
	}
	p.Session.PRLinks = parser.CombinePRLinks(p.Session.PRLinks, promptLinks, toolLinks)
	if err := writePGSession(ctx, tx, p.Session, "raw-projection:"+group, nil, pgSessionWriteOptions{Machine: "hosted", UsageOnly: s.options.Content.ArchiveContent.UsageOnly(), SkipAliases: true}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET provenance_kind='raw',raw_group_id=$2,raw_content_revision=$3 WHERE id=$1`, id, group, revision); err != nil {
		return err
	}
	if err := bulkInsertMessages(ctx, tx, id, p.Messages); err != nil {
		return err
	}
	if err := bulkInsertToolCalls(ctx, tx, id, p.Messages); err != nil {
		return err
	}
	if err := bulkInsertToolResultEvents(ctx, tx, id, p.Messages); err != nil {
		return err
	}
	if err := bulkInsertUsageEvents(ctx, tx, p.UsageEvents); err != nil {
		return err
	}
	// counted_under keeps the source session ID; hosted reads map it to a
	// public ID through the usage_root link that writeRawLinks records.
	if p.PlanUsage != nil {
		if err := insertPlanUsage(ctx, tx, id, p.PlanUsage); err != nil {
			return err
		}
	}
	if p.SessionTotal != nil {
		if err := insertSessionUsageTotal(ctx, tx, id, p.SessionTotal); err != nil {
			return err
		}
	}
	if err := bulkInsertSecretFindings(ctx, tx, id, p.Findings); err != nil {
		return err
	}
	if !s.options.Content.ArchiveContent.UsageOnly() {
		if _, err := publishRawRecency(ctx, tx, id, p.Signals); err != nil {
			return err
		}
	}
	return insertPGFrictionFindings(ctx, tx, id, p.Friction.Findings)
}

func refreshRawSessionAutomation(s db.Session, messages []db.Message, usageOnly bool) bool {
	if db.IsAutomatedSessionMetadata(s.SessionKind, s.Entrypoint) {
		return true
	}
	if usageOnly || !rawPayloadHasPromptText(s, messages) {
		return s.IsAutomated
	}
	return db.IsAutomatedTranscript(s.UserMessageCount, messages, s.FirstMessage)
}

func rawPayloadHasPromptText(s db.Session, messages []db.Message) bool {
	if s.FirstMessage != nil && strings.TrimSpace(*s.FirstMessage) != "" {
		return true
	}
	_, ok := db.FirstUserMessageContent(messages)
	return ok
}

func copyRawSignalFields(session *db.Session, signals db.SessionSignalUpdate) {
	target := reflect.ValueOf(session).Elem()
	for _, source := range []reflect.Value{reflect.ValueOf(signals), reflect.ValueOf(signals.QualitySignals)} {
		for i := range source.NumField() {
			name := source.Type().Field(i).Name
			if name == "Version" {
				name = "QualitySignalVersion"
			}
			field := target.FieldByName(name)
			if field.IsValid() && field.CanSet() && field.Type() == source.Field(i).Type() {
				field.Set(source.Field(i))
			}
		}
	}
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
