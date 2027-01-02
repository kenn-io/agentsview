package sync

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// SyncS3SubagentTranscriptsContext ingests the given s3:// Claude-compatible
// subagent transcript objects. The changed-path pipeline
// (SyncPathsContext) classifies by statting local files, so it cannot
// route s3:// objects; the on-demand subagent refresh behind `session
// usage` syncs them here instead, one process-and-write per object with
// the project, machine, and object-metadata hydration the s3 discovery
// path would apply. Work is bounded by the given objects, never by
// archive size. Objects that fail to sync are reported joined; the
// remaining objects still sync. parentSessionID preserves the stored
// parent's machine namespace when its original S3 root is no longer
// configured.
func (e *Engine) SyncS3SubagentTranscriptsContext(
	ctx context.Context, parentSessionID string, parentAgent parser.AgentType,
	paths []string,
) error {
	return e.syncS3SubagentTranscriptsContext(ctx, parentSessionID, parentAgent, paths, false)
}

func (e *Engine) syncS3SubagentTranscriptsContext(ctx context.Context, parentSessionID string, parentAgent parser.AgentType, paths []string, try bool) error {
	if e.files.SourceSyncErr != nil {
		return e.files.SourceSyncErr
	}
	if e.refuseWriteInForceParse("SyncS3SubagentTranscripts") {
		return nil
	}
	if !sourcefile.IsClaudeFormatAgent(parentAgent) {
		return fmt.Errorf("sync s3 subagent transcripts: unsupported parent agent %q", parentAgent)
	}
	if err := e.lockSync(ctx, try); err != nil {
		return err
	}
	synced := false
	sessionsChanged := false
	// Defers run LIFO: emit runs after syncMu.Unlock, matching the
	// other sync entry points.
	defer func() {
		if synced {
			e.emit("messages")
		}
		if sessionsChanged {
			e.emit("sessions")
		}
	}()
	defer e.syncMu.Unlock()

	parentMachine, _ := parser.StripHostPrefix(parentSessionID)
	parentProject := ""
	if parent, _ := e.writer.DB.GetSession(ctx, parentSessionID); parent != nil &&
		parent.Project != "" &&
		!parser.NeedsProjectReparse(parent.Project) {
		parentProject = parent.Project
	}
	var errs error
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return errors.Join(errs, err)
		}
		if !sessionwrite.IsS3SourcePath(p) {
			continue
		}
		file := parser.DiscoveredFile{
			Path: p, Agent: parentAgent, Machine: parentMachine,
		}
		childID := sourcefile.S3DiscoveredSessionID(file)
		if childID == "" {
			continue
		}
		e.files.HydrateS3DiscoveredFile(ctx, childID, &file)
		if file.Project == "" {
			file.Project = parentProject
		}
		preserved, sourceSessionsChanged, err := e.processAndWriteSessionFile(
			ctx, file, childID,
		)
		sessionsChanged = sessionsChanged || sourceSessionsChanged
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf(
				"sync subagent transcript %s: %w", p, err))
			continue
		}
		if !preserved {
			synced = true
		}
	}
	return errs
}
