package sessionwrite

import (
	"context"
	"errors"
	"os"

	"go.kenn.io/agentsview/internal/parser"
)

func (w *Writer) localClaudeSubagentSources(pw PendingWrite) []string {
	// Remote materializations may use temporary paths or another machine's
	// source keys. Only local ingests can retain filesystem provenance.
	if pw.Sess.Agent != parser.AgentClaude || IsS3SourcePath(pw.Sess.File.Path) ||
		w.PathRewriter != nil || w.IDPrefix != "" ||
		!w.isLocalMachineAttribution(pw.Sess.Machine) {
		return nil
	}
	return pw.Sess.ClaudeSubagentSources
}

type claudeSubagentSourceReader interface {
	GetClaudeSubagentSources(context.Context, string) ([]string, error)
}

func (w *Writer) recordedClaudeSubagentSources(ctx context.Context, sessionID string) ([]string, error) {
	var reader claudeSubagentSourceReader = w.DB
	if archived, ok := w.ArchiveStore.(claudeSubagentSourceReader); ok {
		reader = archived
	}
	paths, err := reader.GetClaudeSubagentSources(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 && w.ArchiveStore != nil {
		paths, err = w.DB.GetClaudeSubagentSources(ctx, sessionID)
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (w *Writer) claudeSubagentWriteSources(ctx context.Context, pw PendingWrite) ([]string, error) {
	paths := w.localClaudeSubagentSources(pw)
	if paths == nil || len(paths) > 1 {
		return paths, nil
	}
	stored, err := w.recordedClaudeSubagentSources(ctx, ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID))
	if err != nil || len(stored) == 0 {
		return nil, err
	}
	return paths, nil
}

func (w *Writer) missingClaudeSubagentSource(ctx context.Context, sessionID string) (bool, error) {
	paths, err := w.recordedClaudeSubagentSources(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}
