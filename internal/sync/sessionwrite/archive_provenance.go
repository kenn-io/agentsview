package sessionwrite

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
)

func (w *Writer) SessionArchiveProvenance(session *db.Session, native string) (*db.ArchiveSessionProvenance, error) {
	if w.ArchiveWriteProvenance == nil {
		return nil, nil
	}
	p, err := w.ArchiveWriteProvenance(session, native)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (w *Writer) writeAttachedStaged(ctx context.Context, prepared preparedSessionWrite, pw PendingWrite, provenance *db.ArchiveSessionProvenance) error {
	observation, hasObservation := w.projectIdentityObservationForFullParse(ctx, pw, prepared.Session)
	snapshotProject := w.snapshotProjectForWrite(ctx, pw, prepared.Session)
	write := db.SessionBatchWrite{
		CodexForkState: prepared.codexForkState, StagedToolKeys: prepared.stagedToolKeys,
		UsageTurnAliases: prepared.usageTurnAliases, UsageTurnDigests: prepared.UsageTurnDigests, GptmeTimestampEvidence: prepared.gptmeEvidence,
		Session: prepared.Session, Messages: prepared.Messages, UsageEvents: prepared.UsageEvents, PlanUsage: prepared.PlanUsage,
		SessionTotal: prepared.SessionTotal, ReplaceSessionTotal: true,
		ToolResultImages: &prepared.imagePolicy, ArchiveProvenance: provenance,
		IdentityObservation: identityObservationOrZero(observation, hasObservation), IdentitySnapshotProject: &snapshotProject,
		ReplaceMessages: true, DataVersion: dataVersionForWrite(pw), SkipSignalUpdates: w.DisableSignalRecompute,
	}
	return w.writeStagedFullParse(ctx, prepared.Session, prepared.Messages, pw, &write)
}
