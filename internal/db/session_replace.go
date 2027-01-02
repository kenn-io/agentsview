package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
)

const (
	replacedSessionMarker      = ":replaced:"
	replacedSessionTimeLayout  = "20060102T150405.000000000Z"
	replacedCopyMetadataPrefix = "replaced_copy:"
	replacedLiveIndexPrefix    = "replaced_live:"
)

func isReplacedSessionCopyID(id string) bool {
	_, ok := replacedSessionBaseID(id)
	return ok
}

func replacedSessionBaseID(id string) (string, bool) {
	idx := strings.LastIndex(id, replacedSessionMarker)
	if idx <= 0 {
		return "", false
	}
	suffix := id[idx+len(replacedSessionMarker):]
	if len(suffix) != len(replacedSessionTimeLayout) || suffix[15] != '.' || suffix[len(suffix)-1] != 'Z' {
		return "", false
	}
	if _, err := time.Parse(replacedSessionTimeLayout, suffix); err != nil {
		return "", false
	}
	return id[:idx], true
}

// ErrReplaceUnchanged reports a replacement whose messages already match the stored transcript.
var ErrReplaceUnchanged = errors.New("replacement matches the stored transcript")

// ReplaceSessionKeepingTrashedCopy replaces messages and keeps the previous row, messages, tools, name, and pins in Trash atomically; with KeepTrashedCopyOnlyOnPinLoss, it returns an empty ID when all pins survive.
func (db *DB) ReplaceSessionKeepingTrashedCopy(
	ctx context.Context, write SessionBatchWrite,
) (string, error) {
	if err := db.RequireWritable(); err != nil {
		return "", err
	}
	write.ReplaceMessages = true
	write.RejectMessageCountDecrease = false
	sanitized, err := SanitizeSessionBatchWriteContext(ctx, write)
	if err != nil {
		return "", err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	// Writers hold db.Mu, so the row read here matches the messages the transaction reads.
	db.Mu.Lock()
	defer db.Mu.Unlock()
	write = db.storageSessionBatchWrite(sanitized, db.ToolPayloadWriteCutoff(ctx))
	id := write.Session.ID
	src, err := db.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("session %s not found", id)
	}
	if src.DeletedAt != nil {
		return "", ErrSessionTrashed
	}
	images, err := db.ExpiredToolImageFiles(ctx, db.ToolPayloadWriteCutoff(ctx), id)
	if err != nil {
		return "", err
	}
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("beginning session replace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ctxTx := ContextTransaction{Ctx: ctx, Tx: tx}
	var pending RecallEvidenceRevocationEvents

	var active int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, id,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSessionTrashed
	}
	if err != nil {
		return "", fmt.Errorf("checking session %s: %w", id, err)
	}

	var prior sessionCopyData
	stored, err := prior.read(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if transcriptMessagesEqual(stored, write.Messages) && (!db.UsageOnlyStorage() || write.Session.MessageCount >= src.MessageCount) {
		return "", ErrReplaceUnchanged
	}

	// The batch writer replaces a session's usage events and plan usage, so keep the stored ones unless the import supplies its own.
	if len(write.UsageEvents) == 0 {
		write.UsageEvents = prior.events
	}
	if write.PlanUsage == nil {
		write.PlanUsage = prior.plan
	}
	var reconciledCopies []string
	if _, err := db.writeOneSessionBatchTx(
		ctx, tx, ctxTx, write, &pending, db.UsageOnlyStorage(), &prior, &reconciledCopies,
	); err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	keepCopy := !write.KeepTrashedCopyOnlyOnPinLoss
	if !keepCopy {
		var restored int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`, id).Scan(&restored); err != nil {
			return "", fmt.Errorf("counting restored pins: %w", err)
		}
		keepCopy = restored < len(prior.pins)
	}
	copyID := ""
	if keepCopy {
		copyID, err = db.writeTrashedSessionCopyTx(ctx, tx, ctxTx, *src, prior, &pending)
		if err != nil {
			return "", err
		}
	}

	if _, err := LinkSubagentSessionsForSessionsTx(ctx, tx, []string{id, copyID}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("committing session replace: %w", err)
	}
	db.RemoveExpiredToolImagesAfterCommit(ctx, images)
	changed := []string{id}
	if copyID != "" {
		changed = append(changed, copyID)
	}
	changed = append(changed, reconciledCopies...)
	db.NotifyUsageSessions(changed)
	pending.Flush()
	return copyID, nil
}

type sessionCopyData struct {
	loaded   bool
	messages []Message
	events   []UsageEvent
	plan     *SessionPlanUsage
	parent   SessionExternalParent
	pins     []savedPin
}

// read loads copy metadata only for replacements that may need a Trash copy.
func (prior *sessionCopyData) read(ctx context.Context, tx *sql.Tx, id string) ([]Message, error) {
	if prior == nil {
		return sessionMessagesTx(ctx, tx, id)
	}
	if prior.loaded {
		return prior.messages, nil
	}
	var err error
	if prior.messages, err = sessionMessagesTx(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.events, err = UsageEventsWithQuerier(ctx, tx, id, 0); err != nil {
		return nil, err
	}
	if prior.plan, err = SessionPlanUsageWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.parent, err = loadSessionExternalParent(ctx, tx, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	prior.loaded = true
	return prior.messages, nil
}

func (db *DB) writeTrashedSessionCopyTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, src Session, prior sessionCopyData, pending *RecallEvidenceRevocationEvents) (string, error) {
	return db.writeTrashedSessionCopyForLiveTx(ctx, tx, queries, src, src.ID, prior, pending)
}

type replacedCopyMessageUsage struct {
	Ordinal          int    `json:"o"`
	TokenUsage       string `json:"tu,omitempty"`
	OutputTokens     int    `json:"ot,omitempty"`
	HasOutputTokens  bool   `json:"hot,omitempty"`
	ContextTokens    int    `json:"ct,omitempty"`
	HasContextTokens bool   `json:"hct,omitempty"`
}

type replacedCopyUsageEvent struct {
	MessageOrdinal           *int   `json:"mo,omitempty"`
	Source                   string `json:"src,omitempty"`
	Model                    string `json:"m,omitempty"`
	ProviderID               string `json:"p,omitempty"`
	InputTokens              int    `json:"in,omitempty"`
	OutputTokens             int    `json:"out,omitempty"`
	CacheCreationInputTokens int    `json:"cc,omitempty"`
	CacheReadInputTokens     int    `json:"cr,omitempty"`
	ReasoningTokens          int    `json:"r,omitempty"`
	CostMicrodollars         *int64 `json:"cm,omitempty"`
	CostStatus               string `json:"cs,omitempty"`
	CostSource               string `json:"csrc,omitempty"`
	OccurredAt               string `json:"at,omitempty"`
	DedupKey                 string `json:"dk,omitempty"`
}

type replacedCopyProvenance struct {
	LiveSessionID        string                     `json:"live_session_id"`
	TotalOutputTokens    int                        `json:"total_output_tokens,omitempty"`
	HasTotalOutputTokens bool                       `json:"has_total_output_tokens,omitempty"`
	PeakContextTokens    int                        `json:"peak_context_tokens,omitempty"`
	HasPeakContextTokens bool                       `json:"has_peak_context_tokens,omitempty"`
	Messages             []replacedCopyMessageUsage `json:"messages,omitempty"`
	Events               []replacedCopyUsageEvent   `json:"events,omitempty"`
}

func buildReplacedCopyProvenance(liveID string, sess Session, msgs []Message, events []UsageEvent) replacedCopyProvenance {
	prov := replacedCopyProvenance{
		LiveSessionID:        liveID,
		TotalOutputTokens:    sess.TotalOutputTokens,
		HasTotalOutputTokens: sess.HasTotalOutputTokens,
		PeakContextTokens:    sess.PeakContextTokens,
		HasPeakContextTokens: sess.HasPeakContextTokens,
	}
	for _, m := range msgs {
		if !hasMessageUsage(m) {
			continue
		}
		prov.Messages = append(prov.Messages, replacedCopyMessageUsage{
			Ordinal:          m.Ordinal,
			TokenUsage:       string(m.TokenUsage),
			OutputTokens:     m.OutputTokens,
			HasOutputTokens:  m.HasOutputTokens,
			ContextTokens:    m.ContextTokens,
			HasContextTokens: m.HasContextTokens,
		})
	}
	if len(events) > 0 {
		prov.Events = make([]replacedCopyUsageEvent, len(events))
		for i, ev := range events {
			var ord *int
			if ev.MessageOrdinal != nil {
				v := *ev.MessageOrdinal
				ord = &v
			}
			var costMicro *int64
			if ev.Cost != nil {
				v := ev.Cost.Microdollars
				costMicro = &v
			}
			prov.Events[i] = replacedCopyUsageEvent{
				MessageOrdinal:           ord,
				Source:                   ev.Source,
				Model:                    ev.Model,
				ProviderID:               ev.ProviderID,
				InputTokens:              ev.InputTokens,
				OutputTokens:             ev.OutputTokens,
				CacheCreationInputTokens: ev.CacheCreationInputTokens,
				CacheReadInputTokens:     ev.CacheReadInputTokens,
				ReasoningTokens:          ev.ReasoningTokens,
				CostMicrodollars:         costMicro,
				CostStatus:               ev.CostStatus,
				CostSource:               ev.CostSource,
				OccurredAt:               ev.OccurredAt,
				DedupKey:                 ev.DedupKey,
			}
		}
	}
	return prov
}

func (p replacedCopyProvenance) usageEvents(copyID string) []UsageEvent {
	if len(p.Events) == 0 {
		return nil
	}
	out := make([]UsageEvent, len(p.Events))
	for i, ev := range p.Events {
		var ord *int
		if ev.MessageOrdinal != nil {
			v := *ev.MessageOrdinal
			ord = &v
		}
		var cost *money.Money
		if ev.CostMicrodollars != nil {
			m := money.Money{Microdollars: *ev.CostMicrodollars}
			cost = &m
		}
		out[i] = UsageEvent{
			SessionID:                copyID,
			MessageOrdinal:           ord,
			Source:                   ev.Source,
			Model:                    ev.Model,
			ProviderID:               ev.ProviderID,
			InputTokens:              ev.InputTokens,
			OutputTokens:             ev.OutputTokens,
			CacheCreationInputTokens: ev.CacheCreationInputTokens,
			CacheReadInputTokens:     ev.CacheReadInputTokens,
			ReasoningTokens:          ev.ReasoningTokens,
			Cost:                     cost,
			CostStatus:               ev.CostStatus,
			CostSource:               ev.CostSource,
			OccurredAt:               ev.OccurredAt,
			DedupKey:                 ev.DedupKey,
		}
	}
	return out
}

func replacedLiveIndexKey(liveID, copyID string) string {
	return replacedLiveIndexPrefix + liveID + "\x00" + copyID
}

func saveReplacedCopyProvenanceTx(ctx context.Context, tx *sql.Tx, copyID string, prov replacedCopyProvenance) error {
	raw, err := json.Marshal(prov)
	if err != nil {
		return fmt.Errorf("marshaling replaced copy provenance %s: %w", copyID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value, updated_at)
		VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		replacedCopyMetadataPrefix+copyID, string(raw),
	); err != nil {
		return fmt.Errorf("saving replaced copy provenance %s: %w", copyID, err)
	}
	if prov.LiveSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archive_metadata (key, value, updated_at)
			VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
			ON CONFLICT(key) DO UPDATE SET
				value = excluded.value,
				updated_at = excluded.updated_at`,
			replacedLiveIndexKey(prov.LiveSessionID, copyID), copyID,
		); err != nil {
			return fmt.Errorf("indexing replaced copy %s under %s: %w", copyID, prov.LiveSessionID, err)
		}
	}
	return nil
}

func loadReplacedCopyProvenanceTx(ctx context.Context, tx *sql.Tx, copyID string) (replacedCopyProvenance, bool, error) {
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		replacedCopyMetadataPrefix+copyID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return replacedCopyProvenance{}, false, nil
	}
	if err != nil {
		return replacedCopyProvenance{}, false, fmt.Errorf("loading replaced copy provenance %s: %w", copyID, err)
	}
	var prov replacedCopyProvenance
	if err := json.Unmarshal([]byte(raw), &prov); err != nil {
		return replacedCopyProvenance{}, false, fmt.Errorf("decoding replaced copy provenance %s: %w", copyID, err)
	}
	return prov, true, nil
}

func deleteReplacedCopyProvenanceTx(ctx context.Context, tx *sql.Tx, copyID string) (string, bool, error) {
	prov, ok, err := loadReplacedCopyProvenanceTx(ctx, tx, copyID)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, replacedCopyMetadataPrefix+copyID); err != nil {
		return "", false, fmt.Errorf("deleting replaced copy provenance %s: %w", copyID, err)
	}
	if prov.LiveSessionID != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, replacedLiveIndexKey(prov.LiveSessionID, copyID)); err != nil {
			return "", false, fmt.Errorf("deleting replaced copy index %s: %w", copyID, err)
		}
	}
	return prov.LiveSessionID, true, nil
}

func isReplacedSessionCopyTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = ?)`,
		replacedCopyMetadataPrefix+id,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking replaced copy provenance %s: %w", id, err)
	}
	if exists != 0 {
		return true, nil
	}
	if !isReplacedSessionCopyID(id) {
		return false, nil
	}
	var hasFilePath int
	err := tx.QueryRowContext(ctx,
		`SELECT CASE WHEN COALESCE(file_path, '') != '' THEN 1 ELSE 0 END FROM sessions WHERE id = ?`,
		id,
	).Scan(&hasFilePath)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking replaced copy file_path %s: %w", id, err)
	}
	return hasFilePath == 0, nil
}

// RemapReplacedCopyProvenanceTx updates preserved replaced-copy live pointers
// when a rebuild remaps legacy Codex session IDs via _codex_page_metadata.
func RemapReplacedCopyProvenanceTx(ctx context.Context, tx *sql.Tx) error {
	var hasCodexMap int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_temp_master WHERE type IN ('table', 'view') AND name='_codex_page_metadata')`,
	).Scan(&hasCodexMap); err != nil {
		return fmt.Errorf("checking codex page remap table: %w", err)
	}
	if hasCodexMap == 0 {
		return nil
	}
	mapRows, err := tx.QueryContext(ctx, `SELECT source_id, target_id FROM _codex_page_metadata WHERE source_id != target_id`)
	if err != nil {
		return fmt.Errorf("reading codex page remaps: %w", err)
	}
	defer mapRows.Close()
	remaps := make(map[string]string)
	for mapRows.Next() {
		var src, dst string
		if err := mapRows.Scan(&src, &dst); err != nil {
			return fmt.Errorf("scanning codex page remap: %w", err)
		}
		remaps[src] = dst
	}
	if err := errors.Join(mapRows.Err(), mapRows.Close()); err != nil || len(remaps) == 0 {
		return err
	}
	for src, dst := range remaps {
		type idxEntry struct{ key, copyID string }
		entries, err := func() ([]idxEntry, error) {
			prefix := replacedLiveIndexPrefix + src + "\x00"
			upper := replacedLiveIndexPrefix + src + "\x01"
			idxRows, err := tx.QueryContext(ctx,
				`SELECT key, value FROM archive_metadata WHERE key >= ? AND key < ?`,
				prefix, upper,
			)
			if err != nil {
				return nil, fmt.Errorf("finding remapped replaced copies for %s: %w", src, err)
			}
			defer idxRows.Close()
			var entries []idxEntry
			for idxRows.Next() {
				var e idxEntry
				if err := idxRows.Scan(&e.key, &e.copyID); err != nil {
					return nil, fmt.Errorf("scanning remapped replaced copy for %s: %w", src, err)
				}
				entries = append(entries, e)
			}
			return entries, idxRows.Err()
		}()
		if err != nil {
			return err
		}
		for _, e := range entries {
			prov, ok, err := loadReplacedCopyProvenanceTx(ctx, tx, e.copyID)
			if err != nil {
				return err
			}
			if !ok || prov.LiveSessionID != src {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, e.key); err != nil {
				return fmt.Errorf("removing old replaced copy index %s: %w", e.key, err)
			}
			prov.LiveSessionID = dst
			if err := saveReplacedCopyProvenanceTx(ctx, tx, e.copyID, prov); err != nil {
				return err
			}
		}
	}
	return nil
}

func (db *DB) writeTrashedSessionCopyForLiveTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, src Session, liveID string, prior sessionCopyData, pending *RecallEvidenceRevocationEvents) (string, error) {
	if liveID == "" {
		liveID = src.ID
	}
	copyID := replacedSessionCopyID(src.ID, time.Now())
	// Keep the complete prior messages and usage events while the copy is in
	// Trash, and persist non-destructive provenance keyed to the resolved live
	// session ID so later restores, rewinds, trashing, and rebuilds can always
	// recompute copy usage from the original facts without permanent loss.
	copyEvents := slices.Clone(prior.events)
	for i := range copyEvents {
		copyEvents[i].ID, copyEvents[i].SessionID = 0, copyID
	}

	priorMsgs := prior.messages
	if db.UsageOnlyStorage() {
		salt := db.CachedArchiveSalt()
		if salt == "" {
			_ = tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, ArchiveMetadataArchiveSaltKey).Scan(&salt)
		}
		if salt != "" {
			// Derive usage-turn identities under liveID before sessionCopyWrite
			// rekeys messages to copyID so shared undated replies match the live
			// session when the copy is later restored.
			priorMsgs = PrepareUsageTurnIdentities(priorMsgs, liveID, salt)
		}
	}

	copyWrite := db.storageSessionBatchWrite(sessionCopyWrite(src, copyID, priorMsgs), db.ToolPayloadWriteCutoff(ctx))
	if db.UsageOnlyStorage() && len(prior.pins) > 0 {
		copyWrite.Messages = retainPinnedPlaceholdersForUsageOnlyCopy(copyWrite.Messages, priorMsgs, prior.pins, copyID)
	}
	copyWrite.UsageEvents = copyEvents
	copyWrite.PlanUsage = prior.plan
	if _, err := db.writeOneSessionBatchTx(ctx, tx, queries, copyWrite, pending, db.UsageOnlyStorage(), nil, nil); err != nil {
		return "", fmt.Errorf("writing replaced session copy: %w", err)
	}
	if externalParent := prior.parent; externalParent.SessionID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_external_parents (session_id, parent_session_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, copyID, externalParent.ParentSessionID, externalParent.CreatedAt, externalParent.UpdatedAt); err != nil {
			return "", fmt.Errorf("copying replaced session parent: %w", err)
		}
	}
	displayName := src.DisplayName
	if db.UsageOnlyStorage() {
		displayName = nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET display_name = ?, deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`, displayName, copyID); err != nil {
		return "", fmt.Errorf("trashing replaced session copy: %w", err)
	}
	if err := copySessionPinsTx(ctx, tx, prior.pins, copyID, db.UsageOnlyStorage()); err != nil {
		return "", err
	}
	prov := buildReplacedCopyProvenance(liveID, copyWrite.Session, copyWrite.Messages, copyEvents)
	if err := saveReplacedCopyProvenanceTx(ctx, tx, copyID, prov); err != nil {
		return "", err
	}
	return copyID, nil
}

func messageUsageEqual(a, b Message) bool {
	return string(a.TokenUsage) == string(b.TokenUsage) &&
		a.OutputTokens == b.OutputTokens &&
		a.HasOutputTokens == b.HasOutputTokens &&
		a.ContextTokens == b.ContextTokens &&
		a.HasContextTokens == b.HasContextTokens
}

func usageEventsEqual(a, b []UsageEvent) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.SessionID != y.SessionID ||
			x.Source != y.Source ||
			x.Model != y.Model ||
			x.ProviderID != y.ProviderID ||
			x.InputTokens != y.InputTokens ||
			x.OutputTokens != y.OutputTokens ||
			x.CacheCreationInputTokens != y.CacheCreationInputTokens ||
			x.CacheReadInputTokens != y.CacheReadInputTokens ||
			x.ReasoningTokens != y.ReasoningTokens ||
			x.CostStatus != y.CostStatus ||
			x.CostSource != y.CostSource ||
			x.OccurredAt != y.OccurredAt ||
			x.DedupKey != y.DedupKey {
			return false
		}
		if (x.MessageOrdinal == nil) != (y.MessageOrdinal == nil) ||
			(x.MessageOrdinal != nil && *x.MessageOrdinal != *y.MessageOrdinal) {
			return false
		}
		if (x.Cost == nil) != (y.Cost == nil) ||
			(x.Cost != nil && x.Cost.Microdollars != y.Cost.Microdollars) {
			return false
		}
	}
	return true
}

func applyReplacedCopyProvenanceMessages(curMsgs []Message, prov replacedCopyProvenance) []Message {
	orig := slices.Clone(curMsgs)
	byOrd := make(map[int]replacedCopyMessageUsage, len(prov.Messages))
	for _, u := range prov.Messages {
		byOrd[u.Ordinal] = u
	}
	for i := range orig {
		if u, ok := byOrd[orig[i].Ordinal]; ok {
			if u.TokenUsage != "" {
				orig[i].TokenUsage = []byte(u.TokenUsage)
			} else {
				orig[i].TokenUsage = nil
			}
			orig[i].OutputTokens = u.OutputTokens
			orig[i].HasOutputTokens = u.HasOutputTokens
			orig[i].ContextTokens = u.ContextTokens
			orig[i].HasContextTokens = u.HasContextTokens
		} else {
			orig[i].TokenUsage = nil
			orig[i].OutputTokens = 0
			orig[i].HasOutputTokens = false
			orig[i].ContextTokens = 0
			orig[i].HasContextTokens = false
		}
	}
	return orig
}

func (db *DB) resolveReplacedFamilyLiveIDTx(ctx context.Context, tx *sql.Tx, memberID string) (string, error) {
	if prov, ok, err := loadReplacedCopyProvenanceTx(ctx, tx, memberID); err != nil {
		return "", err
	} else if ok && prov.LiveSessionID != "" {
		return prov.LiveSessionID, nil
	}
	if base, ok := replacedSessionBaseID(memberID); ok {
		isCopy, err := isReplacedSessionCopyTx(ctx, tx, memberID)
		if err != nil {
			return "", err
		}
		if isCopy {
			return base, nil
		}
	}
	return memberID, nil
}

// reconcileReplacedFamiliesTx resolves each changed memberID to its live
// session family and reconciles every active replaced copy in each family.
func (db *DB) reconcileReplacedFamiliesTx(ctx context.Context, tx *sql.Tx, memberIDs []string) ([]string, error) {
	if len(memberIDs) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(memberIDs))
	var changed []string
	for _, id := range memberIDs {
		if id == "" {
			continue
		}
		liveID, err := db.resolveReplacedFamilyLiveIDTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if liveID == "" || seen[liveID] {
			continue
		}
		seen[liveID] = true
		familyChanged, err := db.reconcileReplacedFamilyTx(ctx, tx, liveID)
		if err != nil {
			return nil, err
		}
		changed = append(changed, familyChanged...)
	}
	return changed, nil
}

// ReconcileAllActiveReplacedFamiliesTx reconciles every active replaced copy
// family in the database (used after full archive rebuilds).
func (db *DB) ReconcileAllActiveReplacedFamiliesTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	var memberIDs []string
	metaRows, err := tx.QueryContext(ctx, `
		SELECT s.id
		FROM archive_metadata am
		JOIN sessions s ON s.id = substr(am.key, ?) AND s.deleted_at IS NULL
		WHERE am.key >= ? AND am.key < ?
		ORDER BY s.id`,
		len(replacedCopyMetadataPrefix)+1, replacedCopyMetadataPrefix, "replaced_copy;",
	)
	if err != nil {
		return nil, fmt.Errorf("listing provenance-backed active replaced copies: %w", err)
	}
	metaIDs, err := ScanStrings(metaRows)
	if err != nil {
		return nil, fmt.Errorf("scanning provenance-backed active replaced copies: %w", err)
	}
	memberIDs = append(memberIDs, metaIDs...)

	legacyRows, err := tx.QueryContext(ctx, `
		SELECT id FROM sessions
		WHERE deleted_at IS NULL
			AND COALESCE(file_path, '') = ''
			AND id LIKE '%:replaced:%'
		ORDER BY id`,
	)
	if err != nil {
		return nil, fmt.Errorf("listing legacy active replaced copies: %w", err)
	}
	legacyIDs, err := ScanStrings(legacyRows)
	if err != nil {
		return nil, fmt.Errorf("scanning legacy active replaced copies: %w", err)
	}
	for _, id := range legacyIDs {
		if isReplacedSessionCopyID(id) {
			memberIDs = append(memberIDs, id)
		}
	}
	return db.reconcileReplacedFamiliesTx(ctx, tx, memberIDs)
}

// reconcileReplacedFamilyTx recomputes every active (non-trashed) replaced copy
// belonging to liveID from its preserved original usage provenance against the
// active live session (if present) and earlier active copies. Turns present on
// the live session or an earlier active copy are suppressed; turns that are no
// longer present on any higher-priority active session are re-hydrated.
func (db *DB) reconcileReplacedFamilyTx(ctx context.Context, tx *sql.Tx, liveID string) ([]string, error) {
	if liveID == "" {
		return nil, nil
	}
	copySet := make(map[string]bool)
	// Fast PK range scan on archive_metadata index (captures remapped Codex
	// copies whose IDs do not share liveID's prefix).
	idxPrefix := replacedLiveIndexPrefix + liveID + "\x00"
	idxUpper := replacedLiveIndexPrefix + liveID + "\x01"
	idxRows, err := tx.QueryContext(ctx, `
		SELECT s.id
		FROM archive_metadata am
		JOIN sessions s ON s.id = am.value AND s.deleted_at IS NULL
		WHERE am.key >= ? AND am.key < ?
		ORDER BY s.id`,
		idxPrefix, idxUpper,
	)
	if err != nil {
		return nil, fmt.Errorf("listing indexed replaced copies for %s: %w", liveID, err)
	}
	indexedIDs, err := ScanStrings(idxRows)
	if err != nil {
		return nil, fmt.Errorf("scanning indexed replaced copies for %s: %w", liveID, err)
	}
	for _, id := range indexedIDs {
		copySet[id] = true
	}

	// PK range scan on sessions.id for legacy copies without provenance yet.
	// Generated replaced copies clear file_path, so requiring an empty
	// file_path avoids misclassifying real file-backed sessions whose literal
	// ID contains ":replaced:<timestamp>".
	prefixRows, err := tx.QueryContext(ctx, `
		SELECT id FROM sessions
		WHERE id > ? AND id < ?
			AND deleted_at IS NULL
			AND COALESCE(file_path, '') = ''
		ORDER BY id`,
		liveID+replacedSessionMarker, liveID+":replaced;",
	)
	if err != nil {
		return nil, fmt.Errorf("listing active replaced copies for %s: %w", liveID, err)
	}
	prefixIDs, err := ScanStrings(prefixRows)
	if err != nil {
		return nil, fmt.Errorf("scanning active replaced copies for %s: %w", liveID, err)
	}
	for _, id := range prefixIDs {
		base, ok := replacedSessionBaseID(id)
		if !ok || base != liveID {
			continue
		}
		if !copySet[id] {
			prov, hasProv, err := loadReplacedCopyProvenanceTx(ctx, tx, id)
			if err != nil {
				return nil, err
			}
			if hasProv && prov.LiveSessionID != "" && prov.LiveSessionID != liveID {
				continue
			}
			copySet[id] = true
		}
	}
	if len(copySet) == 0 {
		return nil, nil
	}
	copyIDs := make([]string, 0, len(copySet))
	for id := range copySet {
		copyIDs = append(copyIDs, id)
	}
	slices.Sort(copyIDs)

	type reconcileSibling struct {
		id          string
		agent       string
		dataVersion int
		msgs        []Message
		events      []UsageEvent
	}
	var activeSiblings []reconcileSibling

	var liveAgent string
	var liveDV int
	err = tx.QueryRowContext(ctx, `
		SELECT agent, data_version
		FROM sessions
		WHERE id = ? AND deleted_at IS NULL`, liveID,
	).Scan(&liveAgent, &liveDV)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reading active live session %s: %w", liveID, err)
	}
	if err == nil {
		liveMsgs, err := sessionMessageRowsTx(ctx, tx, liveID)
		if err != nil {
			return nil, fmt.Errorf("reading live messages %s: %w", liveID, err)
		}
		liveEvents, err := UsageEventsWithQuerier(ctx, tx, liveID, 0)
		if err != nil {
			return nil, fmt.Errorf("reading live usage events %s: %w", liveID, err)
		}
		activeSiblings = append(activeSiblings, reconcileSibling{
			id:          liveID,
			agent:       liveAgent,
			dataVersion: liveDV,
			msgs:        liveMsgs,
			events:      liveEvents,
		})
	}

	omitContent := db.UsageOnlyStorage()
	var changed []string
	for _, copyID := range copyIDs {
		var copySess Session
		err := tx.QueryRowContext(ctx, `
			SELECT id, agent, data_version,
				total_output_tokens, has_total_output_tokens,
				peak_context_tokens, has_peak_context_tokens
			FROM sessions WHERE id = ? AND deleted_at IS NULL`, copyID,
		).Scan(
			&copySess.ID, &copySess.Agent, &copySess.DataVersion,
			&copySess.TotalOutputTokens, &copySess.HasTotalOutputTokens,
			&copySess.PeakContextTokens, &copySess.HasPeakContextTokens,
		)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading replaced copy %s: %w", copyID, err)
		}
		curMsgs, err := sessionMessageRowsTx(ctx, tx, copyID)
		if err != nil {
			return nil, fmt.Errorf("reading messages for copy %s: %w", copyID, err)
		}
		curEvents, err := UsageEventsWithQuerier(ctx, tx, copyID, 0)
		if err != nil {
			return nil, fmt.Errorf("reading usage events for copy %s: %w", copyID, err)
		}
		prov, hasProv, err := loadReplacedCopyProvenanceTx(ctx, tx, copyID)
		if err != nil {
			return nil, err
		}
		if !hasProv {
			prov = buildReplacedCopyProvenance(liveID, copySess, curMsgs, curEvents)
			if err := saveReplacedCopyProvenanceTx(ctx, tx, copyID, prov); err != nil {
				return nil, err
			}
		}

		origMsgs := applyReplacedCopyProvenanceMessages(curMsgs, prov)
		origEvents := prov.usageEvents(copyID)
		origSess := copySess
		origSess.TotalOutputTokens = prov.TotalOutputTokens
		origSess.HasTotalOutputTokens = prov.HasTotalOutputTokens
		origSess.PeakContextTokens = prov.PeakContextTokens
		origSess.HasPeakContextTokens = prov.HasPeakContextTokens

		desiredMsgs := slices.Clone(origMsgs)
		desiredEvents := slices.Clone(origEvents)
		totalStripped := 0
		anyEventDropped := false
		for _, sib := range activeSiblings {
			mig := usageMigrationContext{
				agent:            copySess.Agent,
				priorDataVersion: copySess.DataVersion,
				liveDataVersion:  sib.dataVersion,
			}
			var stripped int
			desiredMsgs, stripped = stripSharedMessageUsage(desiredMsgs, sib.msgs, sib.events, omitContent, mig)
			totalStripped += stripped
			var evDropped bool
			desiredEvents, evDropped = filterSharedCopyUsageEvents(desiredEvents, sib.events, copyID, mig)
			if evDropped {
				anyEventDropped = true
			}
		}

		var desiredOut int
		var desiredHasOut bool
		var desiredPeak int
		var desiredHasPeak bool
		if totalStripped == 0 && !anyEventDropped {
			desiredOut = origSess.TotalOutputTokens
			desiredHasOut = origSess.HasTotalOutputTokens
			desiredPeak = origSess.PeakContextTokens
			desiredHasPeak = origSess.HasPeakContextTokens
		} else {
			desiredOut, desiredHasOut = remainingOutputTokens(origSess, origMsgs, origEvents, desiredMsgs, desiredEvents)
			desiredPeak, desiredHasPeak = remainingPeakContext(desiredMsgs, desiredEvents)
		}

		msgChanged := false
		for i := range desiredMsgs {
			if !messageUsageEqual(curMsgs[i], desiredMsgs[i]) {
				msgChanged = true
				break
			}
		}
		eventsChanged := !usageEventsEqual(curEvents, desiredEvents)
		totalsChanged := desiredOut != copySess.TotalOutputTokens ||
			desiredHasOut != copySess.HasTotalOutputTokens ||
			desiredPeak != copySess.PeakContextTokens ||
			desiredHasPeak != copySess.HasPeakContextTokens

		if msgChanged {
			if err := func() error {
				stmt, err := tx.PrepareContext(ctx, `
					UPDATE messages
					SET token_usage = ?,
						output_tokens = ?,
						has_output_tokens = ?,
						context_tokens = ?,
						has_context_tokens = ?,
						usage_output_tokens = ?,
						usage_web_search_requests = ?
					WHERE id = ?`)
				if err != nil {
					return fmt.Errorf("preparing message usage reconcile for %s: %w", copyID, err)
				}
				defer stmt.Close()
				for i := range desiredMsgs {
					if messageUsageEqual(curMsgs[i], desiredMsgs[i]) {
						continue
					}
					m := desiredMsgs[i]
					tu := string(m.TokenUsage)
					uOut, uWeb := storedMessageUsageCounters(tu)
					if _, err := stmt.ExecContext(ctx,
						tu, m.OutputTokens, m.HasOutputTokens,
						m.ContextTokens, m.HasContextTokens,
						uOut, uWeb, m.ID,
					); err != nil {
						return fmt.Errorf("reconciling message usage id=%d for %s: %w", m.ID, copyID, err)
					}
				}
				return nil
			}(); err != nil {
				return nil, err
			}
		}
		if eventsChanged {
			if err := ReplaceSessionUsageEventsTx(
				ContextTransaction{Ctx: ctx, Tx: tx}, copyID, desiredEvents, false,
			); err != nil {
				return nil, fmt.Errorf("reconciling usage events for %s: %w", copyID, err)
			}
		}
		if msgChanged || eventsChanged || totalsChanged {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET total_output_tokens = ?,
					has_total_output_tokens = ?,
					peak_context_tokens = ?,
					has_peak_context_tokens = ?,
					local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
				WHERE id = ?`,
				desiredOut, desiredHasOut, desiredPeak, desiredHasPeak, copyID,
			); err != nil {
				return nil, fmt.Errorf("updating reconciled totals for %s: %w", copyID, err)
			}
			if err := BumpTranscriptRevisionTx(ContextTransaction{Ctx: ctx, Tx: tx}, copyID); err != nil {
				return nil, fmt.Errorf("bumping transcript revision for %s: %w", copyID, err)
			}
			changed = append(changed, copyID)
		}

		activeSiblings = append(activeSiblings, reconcileSibling{
			id:          copyID,
			agent:       copySess.Agent,
			dataVersion: copySess.DataVersion,
			msgs:        desiredMsgs,
			events:      desiredEvents,
		})
	}
	return changed, nil
}

func billedMessageTotals(msgs []Message) (out int, hasOut bool, peak int, hasPeak bool) {
	var snapshots usagefacts.ClaudeOutput
	for _, m := range msgs {
		if len(m.TokenUsage) == 0 {
			continue
		}
		if m.HasOutputTokens {
			hasOut = true
			output := m.OutputTokens
			if m.ClaudeMessageID != "" {
				if snapshots == nil {
					snapshots = make(usagefacts.ClaudeOutput)
				}
				output = snapshots.Add(m.SessionID, m.ClaudeMessageID, m.ClaudeRequestID,
					int(usagefacts.ClampPlausibleTokens(int64(output))))
			}
			out += output
		}
		if m.HasContextTokens {
			hasPeak = true
			if m.ContextTokens > peak {
				peak = m.ContextTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

func messageCounterTotals(msgs []Message) (out int, hasOut bool, peak int, hasPeak bool) {
	var snapshots usagefacts.ClaudeOutput
	for _, m := range msgs {
		if m.HasOutputTokens {
			hasOut = true
			output := m.OutputTokens
			if m.ClaudeMessageID != "" {
				if snapshots == nil {
					snapshots = make(usagefacts.ClaudeOutput)
				}
				output = snapshots.Add(m.SessionID, m.ClaudeMessageID, m.ClaudeRequestID,
					int(usagefacts.ClampPlausibleTokens(int64(output))))
			}
			out += output
		}
		if m.HasContextTokens {
			hasPeak = true
			if m.ContextTokens > peak {
				peak = m.ContextTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

// usageEventCountsForPeakContext reports whether ev represents a single model
// request whose input tokens reflect a single context window rather than a
// multi-request session, shutdown, or tool aggregate.
func usageEventCountsForPeakContext(ev UsageEvent) bool {
	return ev.Source != "session" &&
		ev.Source != "shutdown" &&
		ev.Source != "transcript-output-remainder"
}

func usageEventTotals(events []UsageEvent) (out int, hasOut bool, peak int, hasPeak bool) {
	for _, ev := range events {
		hasOut = true
		out += ev.OutputTokens
		if !usageEventCountsForPeakContext(ev) {
			continue
		}
		ctxTokens := ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
		if ctxTokens > 0 {
			hasPeak = true
			if ctxTokens > peak {
				peak = ctxTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

func remainingOutputTokens(src Session, priorMsgs []Message, priorEvents []UsageEvent, copyMsgs []Message, copyEvents []UsageEvent) (int, bool) {
	msgOut, msgHas, _, _ := billedMessageTotals(copyMsgs)
	evOut, evHas, _, _ := usageEventTotals(copyEvents)
	switch {
	case !msgHas && !evHas:
		allOut, allHas, _, _ := messageCounterTotals(copyMsgs)
		if allHas {
			return allOut, true
		}
		return 0, false
	case !msgHas:
		return evOut, true
	case !evHas:
		return msgOut, true
	default:
		// If the original session summed both message and event outputs, sum the
		// remaining rows; if they overlapped (for example a summary event
		// mirroring message totals), keep the larger remaining source.
		priorMsgOut, _, _, _ := billedMessageTotals(priorMsgs)
		priorEvOut, _, _, _ := usageEventTotals(priorEvents)
		if src.HasTotalOutputTokens && src.TotalOutputTokens < priorMsgOut+priorEvOut {
			return max(msgOut, evOut), true
		}
		return msgOut + evOut, true
	}
}

func remainingPeakContext(msgs []Message, events []UsageEvent) (int, bool) {
	_, _, msgPeak, msgHas := billedMessageTotals(msgs)
	_, _, evPeak, evHas := usageEventTotals(events)
	if !msgHas && !evHas {
		_, _, allPeak, allHas := messageCounterTotals(msgs)
		if allHas {
			return allPeak, true
		}
		return 0, false
	}
	return max(msgPeak, evPeak), true
}

func isPositionalDedupKey(key string) bool {
	return strings.HasPrefix(key, "gptme:") && strings.Contains(key, ":message:")
}

// piToolUsageKeyID extracts the durable tool-result SourceUUID from Pi's
// "pi:tool:<sourceUUID>:<ordinal>" dedup key so removing an earlier turn
// keeps shifted tool usage matched with its live counterpart.
func piToolUsageKeyID(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "pi:tool:")
	if !ok {
		return "", false
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 || idx == len(rest)-1 {
		return "", false
	}
	if _, err := strconv.Atoi(rest[idx+1:]); err != nil {
		return "", false
	}
	return rest[:idx], true
}

// grokSessionUsageKeyParts parses Grok's "session:grok:<sessionID>:<turnOrPrompt>:<model>"
// key (with an optional "legacy:" prefix added during unified migration).
func grokSessionUsageKeyParts(key string) (sessionID, turnPart, model string, legacyPrefix, ok bool) {
	if trimmed, had := strings.CutPrefix(key, "legacy:"); had {
		legacyPrefix = true
		key = trimmed
	}
	rest, ok := strings.CutPrefix(key, "session:grok:")
	if !ok {
		return "", "", "", false, false
	}
	lastColon := strings.LastIndexByte(rest, ':')
	if lastColon <= 0 || lastColon == len(rest)-1 {
		return "", "", "", false, false
	}
	model = rest[lastColon+1:]
	beforeModel := rest[:lastColon]
	turnColon := strings.LastIndexByte(beforeModel, ':')
	if turnColon <= 0 || turnColon == len(beforeModel)-1 {
		return "", "", "", false, false
	}
	return beforeModel[:turnColon], beforeModel[turnColon+1:], model, legacyPrefix, true
}

func isGrokTurnNumberKey(part string) bool {
	rest, ok := strings.CutPrefix(part, "turn-")
	if !ok || rest == "" {
		return false
	}
	_, err := strconv.Atoi(rest)
	return err == nil
}

func usageDedupKeysCompatible(priorKey, liveKey string) bool {
	if priorKey == "" || liveKey == "" || priorKey == liveKey {
		return true
	}
	if isPositionalDedupKey(priorKey) && isPositionalDedupKey(liveKey) {
		return true
	}
	if "legacy:"+priorKey == liveKey || "legacy:"+liveKey == priorKey {
		return true
	}
	if pSess, pTurn, pModel, pLegacy, ok := grokSessionUsageKeyParts(priorKey); ok {
		if lSess, lTurn, lModel, lLegacy, ok := grokSessionUsageKeyParts(liveKey); ok && pSess == lSess && pModel == lModel {
			// Legacy Grok updates.jsonl keys turns by prompt_id while migrated
			// usage.json keys them by turn-N (with or without the "legacy:"
			// prefix). Allow matching across that key-format migration while
			// refusing to merge two distinct prompt_ids or two distinct turn-Ns.
			if isGrokTurnNumberKey(pTurn) != isGrokTurnNumberKey(lTurn) || pLegacy != lLegacy && pTurn == lTurn {
				return true
			}
		}
	}
	if priorID, ok := piToolUsageKeyID(priorKey); ok {
		if liveID, ok := piToolUsageKeyID(liveKey); ok && priorID == liveID {
			return true
		}
	}
	return false
}

type usageEventValueKey struct {
	source, model, providerID string
	input, output             int
	cacheCreation, cacheRead  int
	reasoning                 int
	hasCost                   bool
	costMicrodollars          int64
	costStatus, costSource    string
	occurredAt                string
}

type usageMigrationContext struct {
	agent            string
	priorDataVersion int
	liveDataVersion  int
}

func (m usageMigrationContext) gptmeTimezoneDirection() int {
	if m.agent != string(parser.AgentGptme) || m.priorDataVersion <= 0 || m.liveDataVersion <= 0 {
		return 0
	}
	if m.priorDataVersion < 262 && m.liveDataVersion >= 262 {
		return 1
	}
	if m.liveDataVersion < 262 && m.priorDataVersion >= 262 {
		return -1
	}
	return 0
}

func (m usageMigrationContext) isGptmeTimezoneUpgrade() bool {
	return m.gptmeTimezoneDirection() != 0
}

func (m usageMigrationContext) matchesGptmeTimezone(priorTS, liveTS string) bool {
	switch m.gptmeTimezoneDirection() {
	case 1:
		return gptmePre262MatchesLiveTimestamp(priorTS, liveTS)
	case -1:
		return gptmePre262MatchesLiveTimestamp(liveTS, priorTS)
	default:
		return false
	}
}

func (m usageMigrationContext) isGptmeModelSuffixUpgrade() bool {
	return m.agent == string(parser.AgentGptme) &&
		m.priorDataVersion > 0 && m.liveDataVersion > 0 &&
		(m.priorDataVersion < 247) != (m.liveDataVersion < 247)
}

func (m usageMigrationContext) isOpenCodePreV100Upgrade() bool {
	return m.agent == string(parser.AgentOpenCode) &&
		m.priorDataVersion > 0 && m.liveDataVersion > 0 &&
		(m.priorDataVersion < 100) != (m.liveDataVersion < 100)
}

func (m usageMigrationContext) normalizeModel(model string) string {
	if !m.isGptmeModelSuffixUpgrade() {
		return model
	}
	if at := strings.LastIndex(model, "@"); at > strings.LastIndex(model, "/") {
		return model[:at]
	}
	return model
}

// gptmePre262MatchesLiveTimestamp reports whether priorTS (a pre-v262 gptme
// timestamp whose naive local wall-clock time was parsed as UTC) converts in
// time.Local to the exact UTC instant recorded in liveTS (v262+).
func gptmePre262MatchesLiveTimestamp(priorTS, liveTS string) bool {
	if priorTS == "" || liveTS == "" || priorTS == liveTS {
		return false
	}
	tp, errP := time.Parse(time.RFC3339Nano, priorTS)
	tl, errL := time.Parse(time.RFC3339Nano, liveTS)
	if errP != nil || errL != nil {
		return false
	}
	converted := time.Date(
		tp.Year(), tp.Month(), tp.Day(),
		tp.Hour(), tp.Minute(), tp.Second(), tp.Nanosecond(),
		time.Local, //nolint:forbidigo // gptme v262 interprets naive timestamps in time.Local.
	).UTC()
	return converted.Equal(tl.UTC())
}

func isGrokMigratedKeyPair(priorKey, liveKey string) bool {
	pSess, pTurn, pModel, _, ok := grokSessionUsageKeyParts(priorKey)
	if !ok {
		return false
	}
	lSess, lTurn, lModel, _, ok := grokSessionUsageKeyParts(liveKey)
	if !ok || pSess != lSess || pModel != lModel {
		return false
	}
	return isGrokTurnNumberKey(pTurn) != isGrokTurnNumberKey(lTurn)
}

func makeUsageEventValueKey(ev UsageEvent, mig usageMigrationContext, includeTimestamp bool) usageEventValueKey {
	ts := ""
	if includeTimestamp {
		ts = ev.OccurredAt
	}
	k := usageEventValueKey{
		source:        ev.Source,
		model:         mig.normalizeModel(ev.Model),
		providerID:    ev.ProviderID,
		input:         ev.InputTokens,
		output:        ev.OutputTokens,
		cacheCreation: ev.CacheCreationInputTokens,
		cacheRead:     ev.CacheReadInputTokens,
		reasoning:     ev.ReasoningTokens,
		costStatus:    ev.CostStatus,
		costSource:    ev.CostSource,
		occurredAt:    ts,
	}
	if ev.Cost != nil {
		k.hasCost = true
		k.costMicrodollars = ev.Cost.Microdollars
	}
	return k
}

// filterSharedCopyUsageEvents returns the prior usage events that are no longer
// present on the live session, rekeyed for copyID. Usage events are scoped by
// session_id during usage aggregation, so keeping events shared with the live
// session would double-count them if the trashed copy is later restored.
//
// Two events are treated as shared only when their full usage values match AND
// their dedup keys are compatible (equal, or at least one side is keyless):
//   - Positional dedup keys (such as gptme's per-ordinal key) can repeat across
//     different replies after an undo, so equal keys with differing tokens, cost,
//     or timestamps are kept rather than dropped.
//   - Distinct non-empty dedup keys name distinct provider events and are never
//     merged even when their counters and timestamps happen to match.
//   - Verified provider migrations reconcile exact known format differences:
//     gptme pre-v262 naive-local timestamps converted to UTC, and Grok
//     updates.jsonl -> usage.json cacheCreationTokens subtracted from InputTokens.
//
// Providers store both per-turn events and whole-session totals with
// Source="session" under overlapping DedupKey formats, so changed session-level
// totals are not guessed or suppressed here; suppressing them safely requires
// an explicit parser-declared event scope.
func filterSharedCopyUsageEvents(prior, live []UsageEvent, copyID string, mig usageMigrationContext) ([]UsageEvent, bool) {
	if len(prior) == 0 {
		return nil, false
	}
	if len(live) == 0 {
		kept := slices.Clone(prior)
		for i := range kept {
			kept[i].ID, kept[i].SessionID = 0, copyID
		}
		return kept, false
	}
	type keyedValue struct {
		value    usageEventValueKey
		dedupKey string
	}
	type grokMigKey struct {
		source, model, providerID string
		output, cacheRead         int
		reasoning                 int
		hasCost                   bool
		costMicrodollars          int64
		costStatus, costSource    string
		occurredAt                string
	}
	makeGrokMigKey := func(ev UsageEvent) grokMigKey {
		k := grokMigKey{
			source:     ev.Source,
			model:      ev.Model,
			providerID: ev.ProviderID,
			output:     ev.OutputTokens,
			cacheRead:  ev.CacheReadInputTokens,
			reasoning:  ev.ReasoningTokens,
			costStatus: ev.CostStatus,
			costSource: ev.CostSource,
			occurredAt: ev.OccurredAt,
		}
		if ev.Cost != nil {
			k.hasCost = true
			k.costMicrodollars = ev.Cost.Microdollars
		}
		return k
	}

	gptmeTZ := mig.isGptmeTimezoneUpgrade()
	liveUsed := make([]bool, len(live))
	liveExact := make(map[keyedValue][]int)
	liveByVal := make(map[usageEventValueKey][]int)
	liveNoTS := make(map[usageEventValueKey][]int)
	liveGrokMig := make(map[grokMigKey][]int)
	liveGrokLegacy := make(map[grokMigKey][]int)
	for i, ev := range live {
		vk := makeUsageEventValueKey(ev, mig, true)
		liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}] = append(
			liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}], i,
		)
		liveByVal[vk] = append(liveByVal[vk], i)
		if gptmeTZ && ev.OccurredAt != "" {
			ntk := makeUsageEventValueKey(ev, mig, false)
			liveNoTS[ntk] = append(liveNoTS[ntk], i)
		}
		if strings.Contains(ev.DedupKey, "session:grok:") {
			gk := makeGrokMigKey(ev)
			if ev.CacheCreationInputTokens > 0 {
				liveGrokMig[gk] = append(liveGrokMig[gk], i)
			} else {
				liveGrokLegacy[gk] = append(liveGrokLegacy[gk], i)
			}
		}
	}

	omitted := make([]bool, len(prior))
	changed := false

	// For cross-version gptme timezone comparisons, resolve unambiguous forced
	// matches first so shifted naive-local timestamps (e.g. 10:00Z->14:00Z and
	// 14:00Z->18:00Z in UTC-4) never collide with raw timestamps of later
	// identical replies while preserving explicit-TZ timestamps.
	if gptmeTZ {
		findRaw := func(ev UsageEvent) int {
			vk := makeUsageEventValueKey(ev, mig, true)
			for _, idx := range liveByVal[vk] {
				if !liveUsed[idx] && usageDedupKeysCompatible(ev.DedupKey, live[idx].DedupKey) {
					return idx
				}
			}
			return -1
		}
		findConv := func(ev UsageEvent) int {
			if ev.OccurredAt == "" {
				return -1
			}
			ntk := makeUsageEventValueKey(ev, mig, false)
			for _, idx := range liveNoTS[ntk] {
				if !liveUsed[idx] && usageDedupKeysCompatible(ev.DedupKey, live[idx].DedupKey) &&
					mig.matchesGptmeTimezone(ev.OccurredAt, live[idx].OccurredAt) {
					return idx
				}
			}
			return -1
		}
		for {
			progressed := false
			for i, ev := range prior {
				if omitted[i] {
					continue
				}
				convIdx := findConv(ev)
				if convIdx >= 0 && findRaw(ev) < 0 {
					liveUsed[convIdx] = true
					omitted[i] = true
					changed = true
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
		for {
			progressed := false
			for i, ev := range prior {
				if omitted[i] {
					continue
				}
				rawIdx := findRaw(ev)
				if rawIdx >= 0 && findConv(ev) < 0 {
					liveUsed[rawIdx] = true
					omitted[i] = true
					changed = true
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
		for i, ev := range prior {
			if omitted[i] {
				continue
			}
			if convIdx := findConv(ev); convIdx >= 0 {
				liveUsed[convIdx] = true
				omitted[i] = true
				changed = true
			}
		}
	}

	// Pass 1: exact (value + dedupKey) match so keyed events consume their own
	// exact live counterpart first.
	for i, ev := range prior {
		if omitted[i] {
			continue
		}
		kv := keyedValue{value: makeUsageEventValueKey(ev, mig, true), dedupKey: ev.DedupKey}
		for len(liveExact[kv]) > 0 {
			idx := liveExact[kv][0]
			liveExact[kv] = liveExact[kv][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			omitted[i] = true
			changed = true
			break
		}
	}

	// Pass 2: allow keyless, shifted positional keys, or verified migration
	// transforms without merging distinct provider IDs.
	var kept []UsageEvent
	for i, ev := range prior {
		if omitted[i] {
			continue
		}
		matched := false
		vk := makeUsageEventValueKey(ev, mig, true)
		for _, idx := range liveByVal[vk] {
			if liveUsed[idx] {
				continue
			}
			if !usageDedupKeysCompatible(ev.DedupKey, live[idx].DedupKey) {
				continue
			}
			liveUsed[idx] = true
			changed = true
			matched = true
			break
		}
		if !matched && gptmeTZ && ev.OccurredAt != "" {
			ntk := makeUsageEventValueKey(ev, mig, false)
			for _, idx := range liveNoTS[ntk] {
				if liveUsed[idx] {
					continue
				}
				if !usageDedupKeysCompatible(ev.DedupKey, live[idx].DedupKey) {
					continue
				}
				if !mig.matchesGptmeTimezone(ev.OccurredAt, live[idx].OccurredAt) {
					continue
				}
				liveUsed[idx] = true
				changed = true
				matched = true
				break
			}
		}
		if !matched && strings.Contains(ev.DedupKey, "session:grok:") {
			gk := makeGrokMigKey(ev)
			if ev.CacheCreationInputTokens == 0 {
				for _, idx := range liveGrokMig[gk] {
					if liveUsed[idx] {
						continue
					}
					if !isGrokMigratedKeyPair(ev.DedupKey, live[idx].DedupKey) {
						continue
					}
					// Legacy Grok updates.jsonl did not subtract cacheCreationTokens
					// from InputTokens; migrated usage.json sets
					// CacheCreationInputTokens = creation and InputTokens = max(input - creation, 0).
					if max(ev.InputTokens-live[idx].CacheCreationInputTokens, 0) != live[idx].InputTokens {
						continue
					}
					liveUsed[idx] = true
					changed = true
					matched = true
					break
				}
			} else {
				for _, idx := range liveGrokLegacy[gk] {
					if liveUsed[idx] {
						continue
					}
					if !isGrokMigratedKeyPair(ev.DedupKey, live[idx].DedupKey) {
						continue
					}
					if max(live[idx].InputTokens-ev.CacheCreationInputTokens, 0) != ev.InputTokens {
						continue
					}
					liveUsed[idx] = true
					changed = true
					matched = true
					break
				}
			}
		}
		if matched {
			continue
		}
		ev.ID, ev.SessionID = 0, copyID
		kept = append(kept, ev)
	}
	return kept, changed
}

type normalizedTokenUsage struct {
	hasUsage        bool
	input           int64
	output          int64
	cacheCreation   int64
	cacheCreation1h int64
	cacheRead       int64
	reasoning       int64
	hasRecordedCost bool
	recordedCost    int64
}

func normalizeTokenUsageJSON(raw []byte) normalizedTokenUsage {
	if len(raw) == 0 {
		return normalizedTokenUsage{}
	}
	parsed := usagefacts.ParseUncappedTokenUsage(string(raw))
	u := normalizedTokenUsage{
		hasUsage:        true,
		input:           parsed.InputTokens,
		output:          parsed.OutputTokens,
		cacheCreation:   parsed.CacheCreationTokens,
		cacheCreation1h: parsed.CacheCreation1hTokens,
		cacheRead:       parsed.CacheReadTokens,
		reasoning:       parsed.ReasoningTokens,
	}
	if parsed.RecordedCostMicrodollars != nil {
		u.hasRecordedCost = true
		u.recordedCost = *parsed.RecordedCostMicrodollars
	}
	return u
}

func normalizeUsageEventAsTokenUsage(ev UsageEvent) normalizedTokenUsage {
	return normalizedTokenUsage{
		hasUsage:      true,
		input:         int64(ev.InputTokens),
		output:        int64(ev.OutputTokens),
		cacheCreation: int64(ev.CacheCreationInputTokens),
		cacheRead:     int64(ev.CacheReadInputTokens),
		reasoning:     int64(ev.ReasoningTokens),
	}
}

type messageUsageKey struct {
	role, model, providerID, timestamp, content string
	usage                                       normalizedTokenUsage
	outputTokens, contextTokens                 int
	hasOutputTokens, hasContextTokens           bool
}

func hasMessageUsage(m Message) bool {
	return len(m.TokenUsage) > 0 || m.HasOutputTokens || m.HasContextTokens
}

// stripSharedMessageUsage clears token usage and message token counters on
// prior messages whose turn is still present on the live session, so restoring
// the trashed copy never double-counts shared turns in Daily Usage or Analytics
// (including model-filtered Analytics, which reads messages.output_tokens
// directly without cross-session source_uuid deduplication).
//
// Pass 0 strips messages matched by durable provider IDs (ClaudeMessageID /
// SourceUUID). Pass 1 matches remaining keyless messages using normalized token
// usage counters (ignoring omitted zero JSON fields, handling messages whose
// billing moved into provider-priced usage_events, and reconciling pre-v100
// OpenCode rows that lacked reasoning_tokens). Pass 2 matches remaining keyless
// timestamped messages ignoring mutable content (for example, editing a pinned
// gptme reply preserves its timestamp and usage metadata while changing its
// text). Pass 3 matches verified pre-v262 gptme naive-local timestamps against
// their exact time.Local -> UTC conversion (first matching content, then
// metadata-only for edited replies).
func stripSharedMessageUsage(prior, live []Message, liveEvents []UsageEvent, omitContent bool, mig usageMigrationContext) ([]Message, int) {
	if len(prior) == 0 {
		return nil, 0
	}
	gptmeTZ := mig.isGptmeTimezoneUpgrade()
	openCodePre100 := mig.isOpenCodePreV100Upgrade()
	liveEventByOrdinal := make(map[int]UsageEvent)
	for _, ev := range liveEvents {
		if ev.MessageOrdinal != nil && usageEventCountsForPeakContext(ev) {
			liveEventByOrdinal[*ev.MessageOrdinal] = ev
		}
	}
	effectiveLiveUsage := func(m Message) (normalizedTokenUsage, UsageEvent, bool) {
		if len(m.TokenUsage) > 0 {
			return normalizeTokenUsageJSON(m.TokenUsage), UsageEvent{}, false
		}
		if ev, ok := liveEventByOrdinal[m.Ordinal]; ok {
			return normalizeUsageEventAsTokenUsage(ev), ev, true
		}
		return normalizedTokenUsage{}, UsageEvent{}, false
	}
	makeKeyWithUsage := func(m Message, usage normalizedTokenUsage, includeContent, includeTimestamp bool) messageUsageKey {
		content := ""
		if includeContent {
			content = m.Content
		}
		ts := ""
		if includeTimestamp {
			ts = m.Timestamp
		}
		if openCodePre100 {
			// Pre-v100 OpenCode archives did not persist reasoning_tokens on
			// messages.token_usage while keeping the same output_tokens total.
			usage.reasoning = 0
		}
		return messageUsageKey{
			role:             m.Role,
			model:            mig.normalizeModel(m.Model),
			providerID:       m.ProviderID,
			timestamp:        ts,
			content:          content,
			usage:            usage,
			outputTokens:     m.OutputTokens,
			contextTokens:    m.ContextTokens,
			hasOutputTokens:  m.HasOutputTokens,
			hasContextTokens: m.HasContextTokens,
		}
	}
	makeKey := func(m Message, includeContent bool) messageUsageKey {
		return makeKeyWithUsage(m, normalizeTokenUsageJSON(m.TokenUsage), includeContent, true)
	}
	type claudeKey struct{ msgID, reqID string }
	type uuidUsageKey struct {
		uuid  string
		usage messageUsageKey
	}
	type uuidRoleKey struct{ uuid, role string }

	liveUsed := make([]bool, len(live))
	liveClaude := make(map[claudeKey]bool)
	liveUUIDExact := make(map[uuidUsageKey][]int)
	liveUUIDRole := make(map[uuidRoleKey][]int)
	liveExact := make(map[messageUsageKey][]int)
	liveMeta := make(map[messageUsageKey][]int)
	liveTZ := make(map[messageUsageKey][]int)
	liveTZMeta := make(map[messageUsageKey][]int)
	hasLive := false
	for i, m := range live {
		effUsage, ev, fromEvent := effectiveLiveUsage(m)
		if !hasMessageUsage(m) && !fromEvent {
			continue
		}
		hasLive = true
		if m.ClaudeMessageID != "" {
			liveClaude[claudeKey{m.ClaudeMessageID, m.ClaudeRequestID}] = true
			continue
		}
		type usageVariant struct {
			msg   Message
			usage normalizedTokenUsage
		}
		var variants []usageVariant
		rawUsage := normalizeTokenUsageJSON(m.TokenUsage)
		variants = append(variants, usageVariant{msg: m, usage: rawUsage})
		if fromEvent {
			evMsg := m
			if !evMsg.HasOutputTokens {
				evMsg.OutputTokens = ev.OutputTokens
				evMsg.HasOutputTokens = true
			}
			if !evMsg.HasContextTokens {
				evCtx := ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
				if evCtx > 0 {
					evMsg.ContextTokens = evCtx
					evMsg.HasContextTokens = true
				}
			}
			variants = append(variants, usageVariant{msg: evMsg, usage: effUsage})
		}
		for _, v := range variants {
			if v.msg.SourceUUID != "" {
				uk := uuidUsageKey{uuid: v.msg.SourceUUID, usage: makeKeyWithUsage(v.msg, v.usage, false, true)}
				liveUUIDExact[uk] = append(liveUUIDExact[uk], i)
				rk := uuidRoleKey{uuid: v.msg.SourceUUID, role: v.msg.Role}
				liveUUIDRole[rk] = append(liveUUIDRole[rk], i)
			}
			ek := makeKeyWithUsage(v.msg, v.usage, !omitContent, true)
			liveExact[ek] = append(liveExact[ek], i)
			if !omitContent && v.msg.Timestamp != "" {
				mk := makeKeyWithUsage(v.msg, v.usage, false, true)
				liveMeta[mk] = append(liveMeta[mk], i)
			}
			if gptmeTZ && v.msg.Timestamp != "" {
				tk := makeKeyWithUsage(v.msg, v.usage, !omitContent, false)
				liveTZ[tk] = append(liveTZ[tk], i)
				if !omitContent {
					tmk := makeKeyWithUsage(v.msg, v.usage, false, false)
					liveTZMeta[tmk] = append(liveTZMeta[tmk], i)
				}
			}
		}
	}
	if !hasLive {
		return prior, 0
	}

	out := slices.Clone(prior)
	stripped := make([]bool, len(out))
	strippedCount := 0
	strip := func(i int) {
		m := &out[i]
		stripped[i] = true
		strippedCount++
		m.TokenUsage = nil
		m.OutputTokens = 0
		m.HasOutputTokens = false
		m.ContextTokens = 0
		m.HasContextTokens = false
	}

	// Pass 0a: Claude streaming snapshots sharing (ClaudeMessageID, ClaudeRequestID)
	// and UUID-bearing messages matching both UUID and usage counters.
	for i := range out {
		m := &out[i]
		if !hasMessageUsage(*m) {
			continue
		}
		if m.ClaudeMessageID != "" {
			if liveClaude[claudeKey{m.ClaudeMessageID, m.ClaudeRequestID}] {
				strip(i)
			}
			continue
		}
		if m.SourceUUID == "" {
			continue
		}
		uk := uuidUsageKey{uuid: m.SourceUUID, usage: makeKey(*m, false)}
		for len(liveUUIDExact[uk]) > 0 {
			idx := liveUUIDExact[uk][0]
			liveUUIDExact[uk] = liveUUIDExact[uk][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// Pass 0b: remaining UUID-bearing messages whose (SourceUUID, Role) is
	// still present on live (for example, a completed reply whose counters grew).
	for i := range out {
		if stripped[i] {
			continue
		}
		m := &out[i]
		if !hasMessageUsage(*m) || m.ClaudeMessageID != "" || m.SourceUUID == "" {
			continue
		}
		rk := uuidRoleKey{uuid: m.SourceUUID, role: m.Role}
		for len(liveUUIDRole[rk]) > 0 {
			idx := liveUUIDRole[rk][0]
			liveUUIDRole[rk] = liveUUIDRole[rk][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// For cross-version gptme timezone comparisons, resolve unambiguous forced
	// matches before general raw timestamp matching so shifted naive-local
	// replies (e.g. 10:00Z->14:00Z and 14:00Z->18:00Z in UTC-4) do not collide
	// with raw timestamps of later identical replies while still preserving
	// explicit-TZ timestamps.
	if gptmeTZ {
		runGptmeTZStage := func(includeContent bool) {
			findRaw := func(m Message) int {
				key := makeKeyWithUsage(m, normalizeTokenUsageJSON(m.TokenUsage), includeContent, true)
				list := liveMeta[key]
				if includeContent || omitContent {
					list = liveExact[key]
				}
				for _, idx := range list {
					if !liveUsed[idx] {
						return idx
					}
				}
				return -1
			}
			findConv := func(m Message) int {
				key := makeKeyWithUsage(m, normalizeTokenUsageJSON(m.TokenUsage), includeContent, false)
				list := liveTZMeta[key]
				if includeContent || omitContent {
					list = liveTZ[key]
				}
				for _, idx := range list {
					if !liveUsed[idx] && mig.matchesGptmeTimezone(m.Timestamp, live[idx].Timestamp) {
						return idx
					}
				}
				return -1
			}
			for {
				progressed := false
				for i := range out {
					if stripped[i] {
						continue
					}
					m := out[i]
					if !hasMessageUsage(m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
						continue
					}
					if convIdx := findConv(m); convIdx >= 0 && findRaw(m) < 0 {
						liveUsed[convIdx] = true
						strip(i)
						progressed = true
					}
				}
				if !progressed {
					break
				}
			}
			for {
				progressed := false
				for i := range out {
					if stripped[i] {
						continue
					}
					m := out[i]
					if !hasMessageUsage(m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
						continue
					}
					if rawIdx := findRaw(m); rawIdx >= 0 && findConv(m) < 0 {
						liveUsed[rawIdx] = true
						strip(i)
						progressed = true
					}
				}
				if !progressed {
					break
				}
			}
			for i := range out {
				if stripped[i] {
					continue
				}
				m := out[i]
				if !hasMessageUsage(m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
					continue
				}
				if convIdx := findConv(m); convIdx >= 0 {
					liveUsed[convIdx] = true
					strip(i)
				}
			}
		}
		runGptmeTZStage(!omitContent)
		if !omitContent {
			runGptmeTZStage(false)
		}
	}

	// Pass 1: keyless exact match (including content in full-text archives).
	for i := range out {
		if stripped[i] {
			continue
		}
		m := &out[i]
		if !hasMessageUsage(*m) || m.SourceUUID != "" || m.ClaudeMessageID != "" {
			continue
		}
		ek := makeKey(*m, !omitContent)
		for len(liveExact[ek]) > 0 {
			idx := liveExact[ek][0]
			liveExact[ek] = liveExact[ek][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// Pass 2: keyless timestamped match ignoring mutable content (e.g., edited reply).
	if !omitContent {
		for i := range out {
			if stripped[i] {
				continue
			}
			m := &out[i]
			if !hasMessageUsage(*m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
				continue
			}
			mk := makeKey(*m, false)
			for len(liveMeta[mk]) > 0 {
				idx := liveMeta[mk][0]
				liveMeta[mk] = liveMeta[mk][1:]
				if liveUsed[idx] {
					continue
				}
				liveUsed[idx] = true
				strip(i)
				break
			}
		}
	}
	return out, strippedCount
}

// TrashLostPinsOnResyncTx keeps the original session in Trash when a rewind or parser upgrade drops a pinned message.
func (db *DB) TrashLostPinsOnResyncTx(ctx context.Context, tx *sql.Tx, sourcePath string) error {
	// Start from sessions that actually hold pins in old_db, and honor Codex
	// page remapping when _codex_page_metadata is present so a successfully
	// remapped pin does not create a spurious Trash copy.
	var hasCodexMap int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_temp_master WHERE type IN ('table', 'view') AND name='_codex_page_metadata')`,
	).Scan(&hasCodexMap); err != nil {
		return fmt.Errorf("checking codex page remap table: %w", err)
	}
	oldActive := "1=1"
	if OldDBHasColumn(ctx, tx, "sessions", "deleted_at") {
		oldActive = "o.deleted_at IS NULL"
	}
	mapJoin := ""
	targetExpr := "o.id"
	if hasCodexMap != 0 {
		mapJoin = "LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = o.id"
		targetExpr = "COALESCE(mapped.target_id, o.id)"
	}
	query := `
		WITH prior AS (
			SELECT o.id AS old_id, n.id AS target_id, p.note, p.created_at,
				COUNT(*) OVER (PARTITION BY o.id, p.note, p.created_at) AS expected
			FROM old_db.pinned_messages p
			JOIN old_db.messages m ON m.id = p.message_id AND m.session_id = p.session_id
			JOIN old_db.sessions o ON o.id = p.session_id
			` + mapJoin + `
			JOIN main.sessions n ON n.id = ` + targetExpr + `
			WHERE ` + oldActive + ` AND n.deleted_at IS NULL
		)
		SELECT DISTINCT old_id, target_id FROM prior
		WHERE NOT EXISTS (
			SELECT 1 FROM main.pinned_messages np
			JOIN main.messages nm ON nm.id = np.message_id
			JOIN main.sessions ns ON ns.id = np.session_id
			WHERE np.note IS prior.note AND np.created_at = prior.created_at
			AND (
				np.session_id = prior.target_id
				OR (
					COALESCE(ns.file_path, '') = ''
					AND (
						(np.session_id > prior.target_id || ':replaced:' AND np.session_id < prior.target_id || ':replaced;')
						OR (np.session_id > prior.old_id || ':replaced:' AND np.session_id < prior.old_id || ':replaced;')
					)
					AND np.session_id NOT IN (SELECT id FROM old_db.sessions)
				)
			)
			GROUP BY np.session_id
			HAVING COUNT(*) >= prior.expected
		)`
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("finding lost pins: %w", err)
	}
	defer rows.Close()
	type lostPinSession struct{ oldID, targetID string }
	var pairs []lostPinSession
	for rows.Next() {
		var pair lostPinSession
		if err := rows.Scan(&pair.oldID, &pair.targetID); err != nil {
			return fmt.Errorf("scanning lost pins: %w", err)
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Err(); err != nil || len(pairs) == 0 {
		return err
	}
	old, err := OpenReadOnly(ctx, sourcePath)
	if err != nil {
		return err
	}
	defer old.Close()
	for _, pair := range pairs {
		if _, err := db.copyPriorSessionForLiveTx(ctx, tx, old, pair.oldID, pair.targetID, &RecallEvidenceRevocationEvents{}); err != nil {
			return fmt.Errorf("keeping pinned session %s: %w", pair.oldID, err)
		}
	}
	return nil
}

// replacedSessionCopyID names the trashed copy after its source and the replacement time.
func replacedSessionCopyID(id string, now time.Time) string {
	return id + ":replaced:" + now.UTC().Format("20060102T150405.000000000Z")
}

// sessionCopyWrite rekeys a stored session and its messages under copyID without the source file's identity.
func sessionCopyWrite(src Session, copyID string, msgs []Message) SessionBatchWrite {
	sess := src
	sess.ID = copyID
	sess.FilePath, sess.FileSize, sess.FileMtime = nil, nil, nil
	sess.FileInode, sess.FileDevice, sess.FileHash = nil, nil, nil
	rows := make([]Message, len(msgs))
	for i, m := range msgs {
		m.ID, m.SessionID = 0, copyID
		m.ToolCalls = copiedToolCalls(m.ToolCalls, copyID)
		rows[i] = m
	}
	return SessionBatchWrite{
		Session:           sess,
		Messages:          rows,
		DataVersion:       src.DataVersion,
		SkipSignalUpdates: true,
		ResultsFiltered:   true,
	}
}

func copiedToolCalls(calls []ToolCall, copyID string) []ToolCall {
	copies := slices.Clone(calls)
	for i := range copies {
		call := &copies[i]
		call.SessionID, call.MessageID = copyID, 0
		// A historical call must not claim the live child on link repair.
		call.SubagentSessionID = ""
		call.ResultEvents = slices.Clone(call.ResultEvents)
		for j := range call.ResultEvents {
			call.ResultEvents[j].SubagentSessionID = ""
		}
	}
	return copies
}

// retainPinnedPlaceholdersForUsageOnlyCopy ensures that every pinned message
// discarded by UsageOnlyMessages (such as user prompts for agents without
// reply boundaries) keeps a content-free placeholder row at its original
// ordinal so copySessionPinsTx never drops a valid pin.
func retainPinnedPlaceholdersForUsageOnlyCopy(
	projected, priorMsgs []Message, pins []savedPin, copyID string,
) []Message {
	present := make(map[int]bool, len(projected))
	for _, m := range projected {
		present[m.Ordinal] = true
	}
	priorByOrd := make(map[int]Message, len(priorMsgs))
	for _, m := range priorMsgs {
		priorByOrd[m.Ordinal] = m
	}
	var added []Message
	seen := make(map[int]bool)
	for _, pin := range pins {
		if pin.messageFound == 0 || present[pin.ordinal] || seen[pin.ordinal] {
			continue
		}
		orig, ok := priorByOrd[pin.ordinal]
		if !ok {
			continue
		}
		seen[pin.ordinal] = true
		added = append(added, Message{
			SessionID:  copyID,
			Ordinal:    orig.Ordinal,
			Role:       orig.Role,
			Timestamp:  orig.Timestamp,
			SourceUUID: orig.SourceUUID,
			SourceType: UsageReplyBoundarySource,
		})
	}
	if len(added) == 0 {
		return projected
	}
	merged := append(slices.Clone(projected), added...)
	slices.SortFunc(merged, func(a, b Message) int {
		return a.Ordinal - b.Ordinal
	})
	return merged
}

// copySessionPinsTx copies pins to the message at the same ordinal in another session.
func copySessionPinsTx(ctx context.Context, tx *sql.Tx, pins []savedPin, toID string, usageOnly bool) error {
	for _, pin := range pins {
		note := pin.note
		if usageOnly {
			note = nil
		}
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO pinned_messages (session_id, message_id, ordinal, note, created_at)
		SELECT ?, cm.id, cm.ordinal, ?, ? FROM messages cm
		WHERE cm.session_id = ? AND cm.ordinal = ?`, toID, note, pin.createdAt, toID, pin.ordinal,
		); err != nil {
			return fmt.Errorf("copying pins to %s: %w", toID, err)
		}
	}
	return nil
}

func (db *DB) copyPriorSessionForLiveTx(ctx context.Context, tx *sql.Tx, source *DB, id, liveID string, pending *RecallEvidenceRevocationEvents) (string, error) {
	src, err := source.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("missing pinned session %s", id)
	}
	old, err := source.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = old.Rollback() }()
	var prior sessionCopyData
	if _, err := prior.read(ctx, old, id); err != nil {
		return "", err
	}
	prior.pins, err = savePinsTx(old, id, nil)
	if err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	return db.writeTrashedSessionCopyForLiveTx(ctx, tx, ContextTransaction{Ctx: ctx, Tx: tx}, *src, liveID, prior, pending)
}
