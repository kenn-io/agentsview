package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
)

// SyncCodexRetryLogs reads new retry warnings from every enabled local Codex
// home. The daemon calls it on a timer instead of watching logs_2.sqlite:
// Codex keeps rows for about an hour, and opening the database read-only
// creates WAL events of its own. It holds the archive lock so a read cannot
// overlap a rebuild or a source reconfiguration.
func (e *Engine) SyncCodexRetryLogs(ctx context.Context) error {
	return e.RunExclusiveCtx(ctx, "codex_retry_logs", func() error {
		return e.syncCodexRetryStores(ctx, e.codexRetryStores(nil))
	})
}

func (e *Engine) codexRetryStores(scope *rootSyncScope) []string {
	if !scope.matchesAgent(parser.AgentCodex) {
		return nil
	}
	sources := e.writer.Sources()
	if _, enabled := sources.ProviderFactories[parser.AgentCodex]; !enabled {
		return nil
	}
	if e.discovery.pending(parser.AgentCodex, sources.AgentDirs[parser.AgentCodex]) {
		// Codex discovery is blocked on an unresponsive root; the retry log
		// lives under it. Cursors persist, so the next pass resumes.
		return nil
	}
	metadata := e.writer.CodexMetadata()
	var stores []string
	for _, root := range sources.AgentDirs[parser.AgentCodex] {
		for _, store := range metadata.RetryLogFiles([]string{root}) {
			if scope.includes(root) || scope.includes(filepath.Dir(store)) {
				stores = watchAppendUniqueString(stores, cleanRootPath(store))
			}
		}
	}
	return stores
}

// syncCodexRetryStores runs under the engine sync lock. It is best-effort: a
// failed store keeps its cursor and is read again on the next pass without
// affecting rollout sync.
func (e *Engine) syncCodexRetryStores(ctx context.Context, stores []string) error {
	if len(stores) == 0 || e.writer.DB.ArchiveContent().OmitsToolContent() {
		return nil
	}
	var errs []error
	for _, store := range stores {
		if err := e.syncCodexRetryStore(ctx, store); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", store, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) syncCodexRetryStore(ctx context.Context, store string) error {
	digest := sha256.Sum256([]byte(e.writer.IDPrefix + "\x00" + store))
	key := hex.EncodeToString(digest[:])
	cursor, err := e.writer.DB.CodexRetryCursor(ctx, key)
	if err != nil {
		return fmt.Errorf("reading cursor: %w", err)
	}
	var allowsCwd func(string) bool
	if !e.writer.CwdFilter.Empty() {
		allowsCwd = e.writer.CwdFilter.Allows
	}
	awaitsRollout := false
	return codex.ReadCodexRetryLog(ctx, store, cursor, func(ctx context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
		release, err := HoldWriteTurn(ctx)
		if err != nil {
			return err
		}
		defer release()
		// Leave unresolved text in the rolling source. Keep reading the
		// remaining pages for admitted threads; saved event keys deduplicate
		// them when a later pass resumes from the pinned anchor.
		var advance *parser.CodexRetryLogCursor
		if !awaitsRollout {
			advance = &next
		}
		unresolved, err := e.writer.DB.SaveCodexRetryPage(ctx, key, e.writer.IDPrefix, events, advance, allowsCwd)
		awaitsRollout = awaitsRollout || unresolved
		return err
	})
}
