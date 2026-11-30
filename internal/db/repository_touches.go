package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.kenn.io/agentsview/internal/export"
)

const repositoryTouchesVersion = 1

// repositoryTouches is the tool_calls.repository_touches envelope. It binds
// catalog-safe references to the archived call they were observed for, so a
// changed call at the same position never inherits them.
type repositoryTouches struct {
	Version    int                       `json:"version"`
	ToolUseID  string                    `json:"tool_use_id"`
	ToolName   string                    `json:"tool_name"`
	Digest     string                    `json:"digest"`
	References []export.ProjectReference `json:"references"`
}

type repositoryCallKey struct {
	id, name, digest string
}

func repositoryCallKeyFor(call ToolCall) repositoryCallKey {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s%d:%s", len(call.InputJSON), call.InputJSON, len(call.FilePath), call.FilePath)
	return repositoryCallKey{call.ToolUseID, call.ToolName, hex.EncodeToString(h.Sum(nil))}
}

// encodeRepositoryTouches returns the column value for a call, or nil when
// the call has no touched repository.
func encodeRepositoryTouches(call ToolCall) (any, error) {
	if len(call.RepositoryTouches) == 0 {
		return nil, nil
	}
	key := repositoryCallKeyFor(call)
	data, err := json.Marshal(repositoryTouches{Version: repositoryTouchesVersion, ToolUseID: key.id, ToolName: key.name, Digest: key.digest, References: call.RepositoryTouches})
	if err != nil {
		return nil, fmt.Errorf("encoding repository touches: %w", err)
	}
	return string(data), nil
}

// decodeRepositoryTouches returns the references saved for call. It rejects
// an unsupported version before checking the binding, so a newer encoding is
// never mistaken for stale evidence. A binding mismatch returns nil.
func decodeRepositoryTouches(raw string, call ToolCall) ([]export.ProjectReference, error) {
	if raw == "" {
		return nil, nil
	}
	var stored repositoryTouches
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, fmt.Errorf("decoding repository touches: %w", err)
	}
	if stored.Version != repositoryTouchesVersion {
		return nil, fmt.Errorf("unsupported repository touches version %d", stored.Version)
	}
	if (repositoryCallKey{stored.ToolUseID, stored.ToolName, stored.Digest}) != repositoryCallKeyFor(call) {
		return nil, nil
	}
	for i := range stored.References {
		if err := ValidateRepositoryReference(&stored.References[i]); err != nil {
			return nil, err
		}
	}
	return stored.References, nil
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
		host, repoPath, ok := strings.Cut(ref.Identity.NormalizedRemote, "/")
		if !ok {
			return fmt.Errorf("invalid repository remote")
		}
		// Normalization removes one .git suffix, including when the original
		// repository name itself ends with .git.
		remote := url.URL{Scheme: "https", Host: host, Path: "/" + repoPath + ".git"}
		https, httpsOK := export.NormalizeGitRemote(remote.String())
		remote.Scheme = "ssh"
		ssh, sshOK := export.NormalizeGitRemote(remote.String())
		if ((!httpsOK || https != ref.Identity.NormalizedRemote) && (!sshOK || ssh != ref.Identity.NormalizedRemote)) || ref.Identity.RootKey != "" {
			return fmt.Errorf("invalid repository remote")
		}
	case export.ProjectKindMachineRoot:
		if ref.DisplayLabel != export.LocalRepositoryLabel || ref.Identity.NormalizedRemote != "" || !validRepositoryReferenceKey(ref.Identity.RootKey, "r1:sha256:") {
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

// RepositoryTouchScope returns the archive scope that sync uses to resolve
// touched repositories into catalog-safe references.
func (db *DB) RepositoryTouchScope(ctx context.Context) (export.IdentityScope, error) {
	id, salt, err := reportingArchiveScope(ctx, db.getReader())
	return export.IdentityScope{ArchiveID: id, ArchiveSalt: salt}, err
}

type savedRepositoryCall struct {
	key        repositoryCallKey
	references []export.ProjectReference
}

// uniqueRepositoryTouches maps each call key that occurs once among saved to
// its still-bound references.
func uniqueRepositoryTouches(saved []savedRepositoryCall) map[repositoryCallKey][]export.ProjectReference {
	counts := make(map[repositoryCallKey]int, len(saved))
	for _, call := range saved {
		counts[call.key]++
	}
	unique := make(map[repositoryCallKey][]export.ProjectReference)
	for _, call := range saved {
		if counts[call.key] == 1 && len(call.references) > 0 {
			unique[call.key] = call.references
		}
	}
	return unique
}

// carryRepositoryTouchesTx copies saved evidence onto uniquely matching calls
// before a session's transcript is replaced from fromOrdinal. Saved evidence
// fixes the repository observed while the checkout existed, so it wins over
// fresh discovery. A moved ordinal or reused tool ID alone matches nothing.
func carryRepositoryTouchesTx(tx transactionQueries, sessionID string, msgs []Message, fromOrdinal int) error {
	rows, err := tx.Query(`SELECT m.ordinal, COALESCE(t.tool_use_id,''), t.tool_name, COALESCE(t.input_json,''), COALESCE(t.file_path,''), COALESCE(t.repository_touches,'')
		FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=?`, sessionID)
	if err != nil {
		return err
	}
	var saved []savedRepositoryCall
	counts := make(map[repositoryCallKey]int)
	for rows.Next() {
		var ordinal int
		var call ToolCall
		var raw string
		if err := rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw); err != nil {
			rows.Close()
			return err
		}
		refs, err := decodeRepositoryTouches(raw, call)
		if err != nil {
			rows.Close()
			return err
		}
		key := repositoryCallKeyFor(call)
		saved = append(saved, savedRepositoryCall{key, refs})
		if ordinal < fromOrdinal {
			counts[key]++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	unique := uniqueRepositoryTouches(saved)
	if len(unique) == 0 {
		return nil
	}
	for _, m := range msgs {
		for _, call := range m.ToolCalls {
			counts[repositoryCallKeyFor(call)]++
		}
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			call := &msgs[i].ToolCalls[j]
			key := repositoryCallKeyFor(*call)
			if refs := unique[key]; refs != nil && counts[key] == 1 {
				call.RepositoryTouches = refs
			}
		}
	}
	return nil
}

// copyRepositoryTouchesTx carries saved evidence from the attached old archive
// onto uniquely matching calls in the rebuilt transcript, so a checkout that
// vanished before the rebuild keeps its repository.
func copyRepositoryTouchesTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasColumn(ctx, tx, "tool_calls", "repository_touches") {
		return nil
	}
	old := make(map[string][]savedRepositoryCall)
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(map.target_id,t.session_id),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),COALESCE(t.repository_touches,'')
		FROM old_db.tool_calls t LEFT JOIN _codex_session_ids map ON map.source_id=t.session_id
		WHERE t.session_id IN (SELECT session_id FROM old_db.tool_calls WHERE repository_touches IS NOT NULL)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var session, raw string
		var call ToolCall
		if err := rows.Scan(&session, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw); err != nil {
			rows.Close()
			return err
		}
		refs, err := decodeRepositoryTouches(raw, call)
		if err != nil {
			rows.Close()
			return err
		}
		old[session] = append(old[session], savedRepositoryCall{repositoryCallKeyFor(call), refs})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for session, saved := range old {
		unique := uniqueRepositoryTouches(saved)
		if len(unique) == 0 {
			continue
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,COALESCE(tool_use_id,''),tool_name,COALESCE(input_json,''),COALESCE(file_path,'') FROM tool_calls WHERE session_id=?`, session)
		if err != nil {
			return err
		}
		var current []ToolCall
		var ids []int64
		counts := make(map[repositoryCallKey]int)
		for rows.Next() {
			var id int64
			var call ToolCall
			if err := rows.Scan(&id, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath); err != nil {
				rows.Close()
				return err
			}
			current, ids = append(current, call), append(ids, id)
			counts[repositoryCallKeyFor(call)]++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i, call := range current {
			key := repositoryCallKeyFor(call)
			if unique[key] == nil || counts[key] != 1 {
				continue
			}
			call.RepositoryTouches = unique[key]
			value, err := encodeRepositoryTouches(call)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, ids[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

const repositoryBackfillCursorKey = "repository_touches_backfill_v1"

// ErrRepositoryTouchesPending reports that historical repository discovery
// has not finished, so a schema 8 export would undercount touched repositories.
var ErrRepositoryTouchesPending = errors.New("repository attribution is still being prepared; start the writable AgentsView daemon and retry")

func requireRepositoryTouchesReady(ctx context.Context, tx *sql.Tx) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "done" {
		return ErrRepositoryTouchesPending
	}
	return err
}

type RepositoryBackfillCall struct {
	ID      int64
	Session Session
	Call    ToolCall
}

// RepositoryBackfillCalls reads a bounded keyset of retained tool inputs.
func (db *DB) RepositoryBackfillCalls(ctx context.Context) ([]RepositoryBackfillCall, error) {
	var cursor string
	err := db.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if cursor == "done" {
		return nil, nil
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT t.id,s.id,s.agent,s.machine,s.cwd,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,'') FROM tool_calls t JOIN sessions s ON s.id=t.session_id WHERE t.id > CAST(? AS INTEGER) AND t.repository_touches IS NULL AND s.agent IN ('claude','codex') ORDER BY t.id LIMIT 100`, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []RepositoryBackfillCall
	for rows.Next() {
		var c RepositoryBackfillCall
		if err := rows.Scan(&c.ID, &c.Session.ID, &c.Session.Agent, &c.Session.Machine, &c.Session.Cwd, &c.Call.ToolUseID, &c.Call.ToolName, &c.Call.InputJSON, &c.Call.FilePath); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

// ApplyRepositoryBackfill saves evidence only on calls that still match the
// captured tuple and have none yet, and advances the cursor in the same
// transaction. An empty batch marks historical discovery complete.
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
		value, err := encodeRepositoryTouches(c.Call)
		if err != nil || value == nil {
			if err != nil {
				return err
			}
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=? AND repository_touches IS NULL AND COALESCE(tool_use_id,'')=? AND tool_name=? AND COALESCE(input_json,'')=? AND COALESCE(file_path,'')=?`, value, c.ID, c.Call.ToolUseID, c.Call.ToolName, c.Call.InputJSON, c.Call.FilePath)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return err
		} else if changed > 0 {
			changedSessions[c.Session.ID] = true
		}
	}
	for id := range changedSessions {
		if err := enqueueArtifactExportTx(contextTransaction{ctx, tx}, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats (key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, repositoryBackfillCursorKey, cursor); err != nil {
		return err
	}
	return tx.Commit()
}

// rebindStrippedRepositoryTouchesTx validates evidence against each original
// call, then binds the same references to the call as it will look once a
// content policy clears its input. It derives no new identity.
func rebindStrippedRepositoryTouchesTx(ctx context.Context, tx *sql.Tx, where string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,COALESCE(tool_use_id,''),tool_name,COALESCE(input_json,''),COALESCE(file_path,''),repository_touches FROM tool_calls WHERE repository_touches IS NOT NULL AND `+where)
	if err != nil {
		return err
	}
	updates := map[int64]any{}
	for rows.Next() {
		var id int64
		var call ToolCall
		var raw string
		if err := rows.Scan(&id, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw); err != nil {
			rows.Close()
			return err
		}
		if call.RepositoryTouches, err = decodeRepositoryTouches(raw, call); err != nil {
			rows.Close()
			return err
		}
		call.InputJSON = ""
		if updates[id], err = encodeRepositoryTouches(call); err != nil {
			rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for id, value := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, id); err != nil {
			return err
		}
	}
	return nil
}
