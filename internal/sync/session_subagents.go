package sync

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
)

// ErrSessionRefreshNotStarted means the parent refresh could not acquire the lock.
var ErrSessionRefreshNotStarted = errors.New("session refresh did not start")

var subagentTranscriptPaths = claude.ClaudeSubagentTranscriptPaths

// SyncSessionWithSubagentsContext refreshes one session and the candidate
// Claude subagent transcripts in its root tree. Child discovery still runs
// when the requested-session refresh fails so callers can retain archived data
// while ingesting any descendants that remain available.
func (e *Engine) SyncSessionWithSubagentsContext(
	ctx context.Context,
	sessionID string,
) error {
	return e.syncSessionWithSubagentsContext(ctx, sessionID, false, true)
}

// TrySyncSessionWithSubagentsContext refreshes without waiting for another sync.
func (e *Engine) TrySyncSessionWithSubagentsContext(ctx context.Context, sessionID string) error {
	return e.syncSessionWithSubagentsContext(ctx, sessionID, true, true)
}

// RefreshSessionWithSubagentsContext applies source changes without forcing a reparse.
func (e *Engine) RefreshSessionWithSubagentsContext(ctx context.Context, sessionID string) error {
	return e.syncSessionWithSubagentsContext(ctx, sessionID, false, false)
}

func (e *Engine) syncSessionWithSubagentsContext(ctx context.Context, sessionID string, try, force bool) error {
	parentErr := e.syncSingleSessionContext(ctx, sessionID, try, true, force)
	if errors.Is(parentErr, ErrSyncInProgress) {
		return parentErr
	}

	// The archive session ID carries its agent prefix (host prefixes are
	// stripped first), so the parent agent resolves without a row lookup and
	// stays correct even when the parent is soft-deleted.
	parentAgent := parser.AgentClaude
	if def, ok := parser.AgentByPrefix(sessionID); ok {
		parentAgent = def.Type
	}
	sourcePath := e.writer.DB.GetSessionFilePath(ctx, sessionID)
	if sourcePath == "" {
		sourcePath = e.FindSourceFile(ctx, sessionID)
	}
	paths := subagentTranscriptPaths(sourcePath)
	if len(paths) == 0 {
		return parentErr
	}

	var subagentErr error
	if strings.HasPrefix(sourcePath, "s3://") {
		subagentErr = e.syncS3SubagentTranscriptsContext(
			ctx, sessionID, parentAgent, paths, try)
	} else {
		subagentErr = e.syncPathsWithLockContext(ctx, paths, false, try, e.lockLiveSync)
	}
	return errors.Join(parentErr, subagentErr)
}
