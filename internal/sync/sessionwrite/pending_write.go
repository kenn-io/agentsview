package sessionwrite

import (
	"context"
	"fmt"
	"maps"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// TruncatedCopilotPolicy records the pre-write preserve decision for all
// sessions emitted by one incomplete rotated Copilot transcript so first
// imports write every subagent and already-archived transcripts preserve every
// descendant regardless of write order or nesting depth.
type TruncatedCopilotPolicy uint8

const (
	TruncatedCopilotUnset TruncatedCopilotPolicy = iota
	TruncatedCopilotAllow
	TruncatedCopilotPreserve
)

// PendingWrite is one parsed session together with what its source proved.
type PendingWrite struct {
	Sess        parser.ParsedSession
	Msgs        []parser.ParsedMessage
	UsageEvents []parser.ParsedUsageEvent
	// TruncatedCopilot carries the pre-write preservation decision for
	// incomplete rotated Copilot transcripts.
	TruncatedCopilot TruncatedCopilotPolicy
	// SourceBytes is the source span carried from the parse result;
	// collectAndBatch uses it to flush batches on estimated bytes as well as
	// session count.
	SourceBytes int64
	// checkpoint is the provider's persisted continuation cursor for a full
	// parse. The flush path persists it as a parser_checkpoints row after the
	// session rows commit, so later appends can resume without rescanning the
	// transcript prefix. Empty for providers without checkpoints.
	Checkpoint []byte
	// CheckpointHashState/checkpointAnchorDigest carry the single-pass
	// hash state and tail-anchor digest the parser captured while reading
	// the snapshot; persisting them avoids any second source read after a
	// full parse. Empty when the provider did not supply them.
	CheckpointHashState    []byte
	CheckpointAnchorDigest string
	// staged carries the scratch staging sink when this write came from a
	// streaming Codex full parse; the write path publishes tool-result rows
	// and summaries from it and the batch flush closes it.
	Staged       *CodexStagingSink
	NeedsRetry   bool
	ForceReplace bool
	OrdinalDrift bool
	// sourceIdentityUnverified marks a copy that shares a native session ID
	// without matching the stored machine, source path, or content hash. The
	// copy still follows native-ID deduplication, but it cannot borrow the
	// stored attribution for local filesystem identity discovery.
	sourceIdentityUnverified bool
	// sourceProjectResolved marks writes whose parser project has already
	// been reconciled with durable identity for an unavailable local cwd.
	sourceProjectResolved bool
	// BaselineEligible is set by collectAndBatch only when the complete source
	// outcome is safe to make deletion-eligible after this write succeeds.
	BaselineEligible bool
	// ProviderStatHash is set on the first allowed ParseResult of a
	// source whose processResult staged a per-component freshness digest.
	// SourceWriteCount tells the flush how many contiguous results must commit
	// before it may persist the digest. Claude uses the full DAG result count;
	// other digest-backed providers currently use one.
	ProviderStatHash         *PendingProviderStatHash
	SourceWriteCount         int
	RebuildMemberCount       int
	SourceCompletionEligible bool
	PromoteSourceOnComplete  bool
	// SourceCompletionSkipped marks a user-excluded or trashed member that
	// resolves source completeness without requiring a write or promotion.
	SourceCompletionSkipped bool
	SourceReserved          bool
	// StorageTrustPath/State/Snap promote the session's OpenCode
	// storage-gate trust after its batch is confirmed fully written.
	// Empty for everything else.
	StorageTrustPath    string
	StorageTrustState   string
	StorageTrustSnap    StorageTrustSnapshot
	SourceCwdResolution parser.SourceCwdResolution
	SourceCwdStored     string
	SourceCwdStoredOK   bool
	VerifiedCapture     VerifiedSourceCapture
	VerifiedMtime       int64
	VerifiedStateOK     bool
	UnresolvedForkEpoch uint64
}

type SessionWriteIdentityReader interface {
	ListSessionWriteIdentitiesByID(
		context.Context, []string,
	) (map[string]db.SessionWriteIdentity, error)
}

func (w *Writer) pendingWriteIdentity(pw PendingWrite) db.SessionWriteIdentity {
	return db.SessionWriteIdentity{
		Machine:  pw.Sess.Machine,
		Agent:    string(pw.Sess.Agent),
		FilePath: w.EffectiveSourcePath(pw.Sess.File.Path),
		FileHash: pw.Sess.File.Hash,
	}
}

func sessionWriteIdentitySupportsStoredAttribution(
	left, right db.SessionWriteIdentity,
) bool {
	if left.Agent != right.Agent {
		return false
	}
	if left.Machine == right.Machine {
		return true
	}
	if left.FilePath != "" && right.FilePath != "" &&
		SameReconciliationSourcePath(left.FilePath, right.FilePath) {
		return true
	}
	return left.FileHash != "" && right.FileHash != "" &&
		left.FileHash == right.FileHash
}

// normalizePendingWriteMachines resolves immutable attribution before any
// consumer can make a project, worktree, baseline, or persistence decision.
// Existing sessions keep the archive's machine. Native IDs continue to
// deduplicate across copied roots, while unverified copies cannot borrow the
// stored attribution for local filesystem identity discovery.
func (w *Writer) normalizePendingWriteMachines(
	ctx context.Context,
	batch []PendingWrite,
) ([]PendingWrite, error) {
	indexes := make(map[string][]int, len(batch))
	ids := make([]string, 0, len(batch))
	for i := range batch {
		if batch[i].SourceReserved || batch[i].Sess.ID == "" {
			continue
		}
		id := ApplyIDPrefixToID(w.IDPrefix, batch[i].Sess.ID)
		if _, exists := indexes[id]; !exists {
			ids = append(ids, id)
		}
		indexes[id] = append(indexes[id], i)
	}
	if len(ids) == 0 {
		return batch, nil
	}

	var archive any = w.DB
	if w.ArchiveStore != nil {
		archive = w.ArchiveStore
	}
	reader, ok := archive.(SessionWriteIdentityReader)
	if !ok {
		return batch, fmt.Errorf(
			"archive %T does not support session write identity lookup", archive,
		)
	}
	identities, err := reader.ListSessionWriteIdentitiesByID(ctx, ids)
	if err != nil {
		return batch, fmt.Errorf("load immutable session write identities: %w", err)
	}
	// A rebuild reads preexisting attribution from ArchiveStore while writing
	// into e.db. An ID first seen earlier in this rebuild is absent from the old
	// archive, so consult the replacement before treating it as a new ingestion.
	if w.ArchiveStore != nil {
		unresolved := make([]string, 0, len(ids))
		for _, id := range ids {
			if _, exists := identities[id]; !exists {
				unresolved = append(unresolved, id)
			}
		}
		if len(unresolved) > 0 {
			replacementIdentities, err := w.DB.ListSessionWriteIdentitiesByID(
				ctx, unresolved,
			)
			if err != nil {
				return batch, fmt.Errorf(
					"load replacement session write identities: %w", err,
				)
			}
			maps.Copy(identities, replacementIdentities)
		}
	}
	for _, id := range ids {
		matchingIndexes := indexes[id]
		if len(matchingIndexes) == 0 {
			continue
		}
		stored, exists := identities[id]
		if exists {
			for _, i := range matchingIndexes {
				incoming := w.pendingWriteIdentity(batch[i])
				batch[i].sourceIdentityUnverified = !sessionWriteIdentitySupportsStoredAttribution(stored, incoming)
				batch[i].Sess.Machine = stored.Machine
				// A rebuild writes into a fresh database, so the upsert cannot
				// preserve a title from the destination row. Carry the archived
				// nullable title into parses with no title signal; an explicitly
				// present blank remains authoritative and bypasses this path.
				if w.ArchiveStore != nil && parser.PreservesStoredSessionName(batch[i].Sess) {
					batch[i].Sess.SessionName = ""
					if stored.SessionName != nil {
						batch[i].Sess.SessionName = *stored.SessionName
					}
				}
			}
			continue
		}

		first := w.pendingWriteIdentity(batch[matchingIndexes[0]])
		for _, i := range matchingIndexes {
			batch[i].sourceIdentityUnverified = !sessionWriteIdentitySupportsStoredAttribution(
				first, w.pendingWriteIdentity(batch[i]),
			)
			batch[i].Sess.Machine = first.Machine
		}
	}
	return batch, nil
}

func dataVersionForWrite(pw PendingWrite) int {
	if !pw.NeedsRetry {
		return db.CurrentDataVersion()
	}
	if pw.TruncatedCopilot == TruncatedCopilotAllow {
		// Mark an in-progress first import of a multi-session incomplete
		// Copilot transcript with DataVersion 0 until all members succeed and
		// PromoteSourceOnComplete / atomicDAG promotes them to CurrentDataVersion.
		// This distinguishes interrupted first imports from established archives
		// (including prior-version upgrades with DataVersion >= 1).
		return 0
	}
	// Keep successfully written fallback content visible while
	// forcing the next sync to retry the higher-resolution source.
	v := db.CurrentDataVersion() - 1
	if v < 0 {
		return 0
	}
	return v
}
