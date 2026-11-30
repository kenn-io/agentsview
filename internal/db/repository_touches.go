package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/export"
)

type repositoryCallKey struct {
	id, name, digest string
}

type repositoryCall struct {
	ordinal, index int
	key            repositoryCallKey
	evidence       *repositoryObservation
}

const repositoryObservationVersion = 1

type repositoryObservation struct {
	Version           int                                 `json:"version"`
	Identity          *export.ProjectIdentityObservation  `json:"identity,omitempty"`
	Reference         *export.ProjectReference            `json:"reference,omitempty"`
	ContextIdentities []export.ProjectIdentityObservation `json:"context_identities,omitempty"`
	ContextReferences []export.ProjectReference           `json:"context_references,omitempty"`
}

func encodeRepositoryEvidence(evidence *repositoryObservation) ([]byte, error) {
	evidence.Version = repositoryObservationVersion
	return json.Marshal(evidence)
}

func decodeRepositoryObservation(raw string) (repositoryObservation, error) {
	var stored repositoryObservation
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return stored, err
	}
	if stored.Version != repositoryObservationVersion {
		return stored, fmt.Errorf("unsupported repository observation version %d", stored.Version)
	}
	if (stored.Identity == nil) == (stored.Reference == nil) {
		return stored, fmt.Errorf("invalid repository evidence")
	}
	if stored.Identity != nil && (strings.TrimSpace(stored.Identity.Project) == "" || strings.TrimSpace(stored.Identity.Machine) == "" || strings.TrimSpace(stored.Identity.RootPath) == "") {
		return stored, fmt.Errorf("incomplete repository observation")
	}
	if stored.Reference != nil {
		if err := ValidateRepositoryReference(stored.Reference); err != nil {
			return stored, err
		}
	}
	if len(stored.ContextIdentities) > 0 && stored.Identity == nil || len(stored.ContextReferences) > 0 && stored.Reference == nil {
		return stored, fmt.Errorf("invalid repository context evidence")
	}
	for _, obs := range stored.ContextIdentities {
		if strings.TrimSpace(obs.Project) == "" || strings.TrimSpace(obs.Machine) == "" || strings.TrimSpace(obs.RootPath) == "" {
			return stored, fmt.Errorf("incomplete repository context observation")
		}
	}
	for i := range stored.ContextReferences {
		if err := ValidateRepositoryReference(&stored.ContextReferences[i]); err != nil {
			return stored, err
		}
	}
	return stored, nil
}

func checkRepositoryObservationVersion(raw string) error {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(raw), &header); err != nil {
		return err
	}
	if header.Version != repositoryObservationVersion {
		return fmt.Errorf("unsupported repository observation version %d", header.Version)
	}
	return nil
}

func repositoryEvidence(call ToolCall) *repositoryObservation {
	return &repositoryObservation{Identity: call.RepositoryTouch, Reference: call.RepositoryReference, ContextIdentities: call.RepositoryContextTouches, ContextReferences: call.RepositoryContextReferences}
}

// reportingTouchReference retains an opaque checkout key when the remote is
// ambiguous. The key separates checkouts without claiming a Git identity.
func reportingTouchReference(obs export.ProjectIdentityObservation, scope export.IdentityScope) export.ProjectReference {
	ref := export.ResolveProjectReferenceFromObservation(obs, scope)
	if ref.Resolution == export.ProjectResolutionAmbiguous {
		obs.GitRemote = ""
		obs.RemoteResolution = export.ProjectResolutionUnknown
		if obs.RepositoryPath == "" {
			obs.RepositoryPath = obs.RootPath
		}
		local := export.ResolveProjectReferenceFromObservation(obs, scope)
		ref.Identity = export.ProjectCatalogIdentity(local.Identity)
	}
	return ref
}

// ValidateRepositoryReference checks the privacy-safe identity carried by an artifact.
func ValidateRepositoryReference(ref *export.ProjectReference) error {
	if ref == nil || ref.Identity == nil || (ref.Resolution != export.ProjectResolutionResolved && ref.Resolution != export.ProjectResolutionAmbiguous) || ref.ProjectKey != "" || ref.Worktree != (export.WorktreeReference{}) || ref.Checkout != (export.CheckoutReference{}) || !validRepositoryReferenceKey(ref.Identity.Key, "p1:sha256:") || !validRepositoryReferenceKey(ref.Identity.RepositoryKey, "repo1:sha256:") || ref.DisplayLabel == "" || export.SafeProjectDisplayLabel(ref.DisplayLabel) != ref.DisplayLabel {
		return fmt.Errorf("invalid repository reference")
	}
	switch ref.Identity.Kind {
	case export.ProjectKindGitRemote:
		if ref.Resolution != export.ProjectResolutionResolved {
			return fmt.Errorf("invalid repository remote resolution")
		}
		https, httpsOK := export.NormalizeGitRemote("https://" + ref.Identity.NormalizedRemote)
		ssh, sshOK := export.NormalizeGitRemote("ssh://" + ref.Identity.NormalizedRemote)
		if ((!httpsOK || https != ref.Identity.NormalizedRemote) && (!sshOK || ssh != ref.Identity.NormalizedRemote)) || ref.Identity.RootKey != "" {
			return fmt.Errorf("invalid repository remote")
		}
	case export.ProjectKindMachineRoot:
		if ref.DisplayLabel != "Local repository" || ref.Identity.NormalizedRemote != "" || !validRepositoryReferenceKey(ref.Identity.RootKey, "r1:sha256:") {
			return fmt.Errorf("invalid local repository reference")
		}
	default:
		return fmt.Errorf("invalid repository identity kind")
	}
	return nil
}

func validRepositoryReferenceKey(key, prefix string) bool {
	if !strings.HasPrefix(key, prefix) || len(key) != len(prefix)+sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(key, prefix))
	return err == nil
}

func repositoryCallDigest(input, path string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s%d:%s", len(input), input, len(path), path)
	return hex.EncodeToString(h.Sum(nil))
}

// reconcileRepositoryTouchesTx carries evidence only across uniquely matched
// tool calls. Saved evidence fixes the repository observed at call time.
func reconcileRepositoryTouchesTx(tx transactionQueries, sessionID string, msgs []Message, from int, replace bool) error {
	if !replace {
		for _, m := range msgs {
			for i, tc := range m.ToolCalls {
				if tc.RepositoryTouch == nil && tc.RepositoryReference == nil {
					continue
				}
				data, err := encodeRepositoryEvidence(repositoryEvidence(tc))
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT OR REPLACE INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?)`, sessionID, m.Ordinal, i, tc.ToolUseID, tc.ToolName, repositoryCallDigest(tc.InputJSON, tc.FilePath), string(data)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	rows, err := tx.Query(`SELECT m.ordinal, COALESCE(t.call_index, 0), COALESCE(t.tool_use_id, ''), t.tool_name, COALESCE(t.input_json, ''), COALESCE(t.file_path, ''), COALESCE(r.observation, ''), COALESCE(r.call_digest, ''), COALESCE(r.tool_use_id, ''), COALESCE(r.tool_name, '')
		FROM messages m JOIN tool_calls t ON t.message_id = m.id
		LEFT JOIN session_repository_touches r ON r.session_id=m.session_id AND r.message_ordinal=m.ordinal AND r.call_index=COALESCE(t.call_index,0)
		WHERE m.session_id=?`, sessionID)
	if err != nil {
		return err
	}
	var old []repositoryCall
	for rows.Next() {
		var c repositoryCall
		var input, path, observation, digest, savedID, savedName string
		if err := rows.Scan(&c.ordinal, &c.index, &c.key.id, &c.key.name, &input, &path, &observation, &digest, &savedID, &savedName); err != nil {
			rows.Close()
			return err
		}
		c.key.digest = repositoryCallDigest(input, path)
		if observation != "" {
			if err := checkRepositoryObservationVersion(observation); err != nil {
				rows.Close()
				return err
			}
		}
		if observation != "" && digest == c.key.digest && savedID == c.key.id && savedName == c.key.name {
			obs, err := decodeRepositoryObservation(observation)
			if err != nil {
				rows.Close()
				return err
			}
			c.evidence = &obs
		}
		old = append(old, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	oldCount := make(map[repositoryCallKey]int)
	oldEvidence := make(map[repositoryCallKey]*repositoryObservation)
	var next []repositoryCall
	for _, c := range old {
		oldCount[c.key]++
		if c.evidence != nil {
			oldEvidence[c.key] = c.evidence
		}
		if !replace || c.ordinal < from {
			next = append(next, c)
		}
	}
	for _, m := range msgs {
		for i, tc := range m.ToolCalls {
			var evidence *repositoryObservation
			if tc.RepositoryTouch != nil || tc.RepositoryReference != nil {
				evidence = repositoryEvidence(tc)
			}
			next = append(next, repositoryCall{ordinal: m.Ordinal, index: i, key: repositoryCallKey{tc.ToolUseID, tc.ToolName, repositoryCallDigest(tc.InputJSON, tc.FilePath)}, evidence: evidence})
		}
	}
	counts := make(map[repositoryCallKey]int)
	for _, c := range next {
		counts[c.key]++
	}
	if _, err := tx.Exec(`DELETE FROM session_repository_touches WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	for _, c := range next {
		obs := c.evidence
		if oldCount[c.key] == 1 && counts[c.key] == 1 && oldEvidence[c.key] != nil {
			obs = oldEvidence[c.key]
		}
		if obs == nil {
			continue
		}
		data, err := encodeRepositoryEvidence(obs)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?)`, sessionID, c.ordinal, c.index, c.key.id, c.key.name, c.key.digest, string(data)); err != nil {
			return err
		}
	}
	return nil
}

type repositoryCopyKey struct {
	session string
	call    repositoryCallKey
}

// copyRepositoryTouchesTx maps saved evidence onto uniquely matching calls in
// the rebuilt transcript. The attached old archive stays authoritative when a
// checkout vanished before the rebuild.
func copyRepositoryTouchesTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasTable(ctx, tx, "session_repository_touches") {
		return nil
	}
	type saved struct {
		count       int
		observation string
	}
	old := make(map[repositoryCopyKey]saved)
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(map.target_id,t.session_id),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),COALESCE(r.observation,''),COALESCE(r.call_digest,''),COALESCE(r.tool_use_id,''),COALESCE(r.tool_name,'')
		FROM old_db.tool_calls t JOIN old_db.messages m ON m.id=t.message_id
		LEFT JOIN _codex_session_ids map ON map.source_id=t.session_id
		LEFT JOIN old_db.session_repository_touches r ON r.session_id=t.session_id AND r.message_ordinal=m.ordinal AND r.call_index=COALESCE(t.call_index,0)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key repositoryCopyKey
		var input, path, observation, digest, savedID, savedName string
		if err := rows.Scan(&key.session, &key.call.id, &key.call.name, &input, &path, &observation, &digest, &savedID, &savedName); err != nil {
			rows.Close()
			return err
		}
		key.call.digest = repositoryCallDigest(input, path)
		if observation != "" {
			if err := checkRepositoryObservationVersion(observation); err != nil {
				rows.Close()
				return err
			}
		}
		value := old[key]
		value.count++
		if observation != "" && digest == key.call.digest && savedID == key.call.id && savedName == key.call.name {
			value.observation = observation
		}
		old[key] = value
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	type destination struct{ ordinal, index, count int }
	dest := make(map[repositoryCopyKey]destination)
	rows, err = tx.QueryContext(ctx, `SELECT t.session_id,m.ordinal,COALESCE(t.call_index,0),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key repositoryCopyKey
		var input, path string
		var ordinal, index int
		if err := rows.Scan(&key.session, &ordinal, &index, &key.call.id, &key.call.name, &input, &path); err != nil {
			rows.Close()
			return err
		}
		key.call.digest = repositoryCallDigest(input, path)
		if _, ok := old[key]; !ok {
			continue
		}
		value := dest[key]
		value.count++
		value.ordinal, value.index = ordinal, index
		dest[key] = value
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for key, evidence := range old {
		to := dest[key]
		if evidence.count != 1 || to.count != 1 || evidence.observation == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?) ON CONFLICT(session_id,message_ordinal,call_index) DO UPDATE SET tool_use_id=excluded.tool_use_id,tool_name=excluded.tool_name,call_digest=excluded.call_digest,observation=excluded.observation`, key.session, to.ordinal, to.index, key.call.id, key.call.name, key.call.digest, evidence.observation); err != nil {
			return err
		}
	}
	return nil
}

const repositoryBackfillCursorKey = "repository_touches_backfill_v1"

type RepositoryBackfillCall struct {
	ID      int64
	Session Session
	Ordinal int
	Call    ToolCall
}

// RepositoryBackfillCalls reads a bounded keyset of retained tool inputs.
func (db *DB) RepositoryBackfillCalls(ctx context.Context) ([]RepositoryBackfillCall, error) {
	var cursor string
	err := db.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&cursor)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if cursor == "done" {
		return nil, nil
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT t.id,s.id,s.agent,s.machine,s.cwd,m.ordinal,COALESCE(t.call_index,0),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,'') FROM tool_calls t JOIN sessions s ON s.id=t.session_id JOIN messages m ON m.id=t.message_id WHERE t.id > CAST(? AS INTEGER) AND s.agent IN ('claude','codex') ORDER BY t.id LIMIT 100`, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []RepositoryBackfillCall
	for rows.Next() {
		var c RepositoryBackfillCall
		if err := rows.Scan(&c.ID, &c.Session.ID, &c.Session.Agent, &c.Session.Machine, &c.Session.Cwd, &c.Ordinal, &c.Call.CallIndex, &c.Call.ToolUseID, &c.Call.ToolName, &c.Call.InputJSON, &c.Call.FilePath); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

// ApplyRepositoryBackfill persists only calls that still match the captured
// tuple and advances the cursor in the same transaction.
func (db *DB) ApplyRepositoryBackfill(ctx context.Context, calls []RepositoryBackfillCall) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cursor := "done"
	changedSessions := make(map[string]bool)
	for _, c := range calls {
		cursor = fmt.Sprint(c.ID)
		if c.Call.RepositoryTouch == nil {
			continue
		}
		data, err := encodeRepositoryEvidence(repositoryEvidence(c.Call))
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation)
			SELECT t.session_id,m.ordinal,COALESCE(t.call_index,0),?,?,?,? FROM tool_calls t JOIN messages m ON m.id=t.message_id
			WHERE t.id=? AND t.session_id=? AND m.ordinal=? AND COALESCE(t.call_index,0)=? AND COALESCE(t.tool_use_id,'')=? AND t.tool_name=? AND COALESCE(t.input_json,'')=? AND COALESCE(t.file_path,'')=?`, c.Call.ToolUseID, c.Call.ToolName, repositoryCallDigest(c.Call.InputJSON, c.Call.FilePath), string(data), c.ID, c.Session.ID, c.Ordinal, c.Call.CallIndex, c.Call.ToolUseID, c.Call.ToolName, c.Call.InputJSON, c.Call.FilePath)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed > 0 {
			changedSessions[c.Session.ID] = true
		}
	}
	for id := range changedSessions {
		if err := enqueueArtifactExportTx(contextTransaction{ctx, tx}, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO stats (key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, repositoryBackfillCursorKey, cursor)
	if err != nil {
		return err
	}
	return tx.Commit()
}
