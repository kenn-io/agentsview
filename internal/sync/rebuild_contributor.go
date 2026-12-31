package sync

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// ErrUnifiedRebuildAborted reports that the atomic local and HTTP rebuild was
// discarded without a narrower preparation or contributor error. Callers must
// treat the operation as unsuccessful even though the active archive remains
// intact.
var ErrUnifiedRebuildAborted = errors.New(
	"unified local and HTTP rebuild aborted",
)

// RebuildContributor adds another configured sync source to an atomic full
// rebuild. Contributors run sequentially against the same temporary database.
type RebuildContributor struct {
	Name       string
	Config     EngineConfig
	Run        func(context.Context, *Engine, *archivedb.DB, ProgressFunc) (SyncStats, error)
	IDPrefixes []string
	// ArchiveSources scopes discovery safety to selected accepted sources.
	// A non-nil empty slice represents an archive with no supported sources.
	ArchiveSources []db.ArchiveSourceProvenance

	// MayBeEmpty accepts a pass that discovers no files. Set it when the source
	// itself confirmed that it holds none, as a remote host does after its agent
	// deleted old transcripts. Its archived sessions are carried over.
	MayBeEmpty bool

	// ForceParse bypasses freshness gates for every contributor source. Remote
	// explicit-full imports use this to preserve their parsing contract while
	// participating in a unified replacement-database rebuild.
	ForceParse bool
	// ForceFullParseAfterCache preserves full-source parsing for work not
	// reached by an interrupted remote attempt while allowing its durable
	// failure-cache entries to suppress sources that were already attempted.
	ForceFullParseAfterCache bool

	Progress  func(Progress) Progress
	Started   func()
	Finished  func(SyncStats, error)
	AfterSync func(*Engine, *archivedb.DB) error
	// AfterFailure runs before an incomplete contributor's replacement
	// database is discarded. The database argument is the active archive, so
	// callers can preserve retry state produced by the failed attempt.
	AfterFailure func(*Engine, *archivedb.DB) error
}

// RebuildOptions configures optional sources for an atomic full rebuild.
type RebuildOptions struct {
	Contributors []RebuildContributor
	// UnavailableContributorIDPrefixes identifies configured contributor
	// namespaces that could not be prepared. Their history is excluded from
	// rebuild safety expectations and survives through orphan copying.
	UnavailableContributorIDPrefixes []string
	// includePhaseDiagnostics is enabled only by the options entrypoint. The
	// legacy ResyncAll wrapper keeps both returned and in-flight stats free of
	// options-only diagnostics.
	includePhaseDiagnostics bool
}

// RebuildPhaseStats records observable bulk-write diagnostics for one source
// participating in a rebuild.
type RebuildPhaseStats struct {
	Contributor    string `json:"contributor"`
	PrepNanos      int64  `json:"prep_nanos"`
	ScanNanos      int64  `json:"scan_nanos"`
	WriteNanos     int64  `json:"write_nanos"`
	Batches        int64  `json:"batches"`
	BatchedWrites  int64  `json:"batched_writes"`
	WriteBatchSize int64  `json:"write_batch_size"`
}

// RebuildContributorError identifies a contributor whose lifecycle hook
// prevented the atomic rebuild from completing.
type RebuildContributorError struct {
	Contributor string
	Err         error
}

func (e *RebuildContributorError) Error() string {
	return fmt.Sprintf("rebuild contributor %q: %v", e.Contributor, e.Err)
}

func (e *RebuildContributorError) Unwrap() error { return e.Err }

type rebuildOperations struct {
	rebuildFTS                        func(context.Context, *archivedb.DB) error
	rebuildUsageIndexes               func(context.Context, *archivedb.DB) error
	reopen                            func(func() error) error
	listActiveWorktreeMappingMachines func(context.Context, *archivedb.DB) ([]string, error)
	applyWorktreeMappings             func(context.Context, *archivedb.DB, string) (projectdb.ApplyWorktreeProjectMappingsResult, error)
}

var productionRebuildOperations = rebuildOperations{
	rebuildFTS: func(ctx context.Context, database *archivedb.DB) error { return database.RebuildFTS(ctx) },
	rebuildUsageIndexes: func(ctx context.Context, database *archivedb.DB) error {
		return database.RebuildBulkImportIndexes(ctx)
	},
	reopen: func(reopen func() error) error { return reopen() },
	listActiveWorktreeMappingMachines: func(
		ctx context.Context, database *archivedb.DB,
	) ([]string, error) {
		return database.ListActiveWorktreeProjectMappingMachines(ctx)
	},
	applyWorktreeMappings: func(
		ctx context.Context, database *archivedb.DB, machine string,
	) (projectdb.ApplyWorktreeProjectMappingsResult, error) {
		return database.ApplyWorktreeProjectMappingsFromSync(ctx, machine)
	},
}

func (ops rebuildOperations) withDefaults() rebuildOperations {
	if ops.rebuildFTS == nil {
		ops.rebuildFTS = productionRebuildOperations.rebuildFTS
	}
	if ops.rebuildUsageIndexes == nil {
		ops.rebuildUsageIndexes = productionRebuildOperations.rebuildUsageIndexes
	}
	if ops.reopen == nil {
		ops.reopen = productionRebuildOperations.reopen
	}
	if ops.listActiveWorktreeMappingMachines == nil {
		ops.listActiveWorktreeMappingMachines = productionRebuildOperations.listActiveWorktreeMappingMachines
	}
	if ops.applyWorktreeMappings == nil {
		ops.applyWorktreeMappings = productionRebuildOperations.applyWorktreeMappings
	}
	return ops
}

func phaseSnapshot(name string, stats *sessionwrite.PhaseStats) RebuildPhaseStats {
	return RebuildPhaseStats{
		Contributor:    name,
		PrepNanos:      stats.PrepNanos.Load(),
		ScanNanos:      stats.ScanNanos.Load(),
		WriteNanos:     stats.WriteNanos.Load(),
		Batches:        stats.Batches.Load(),
		BatchedWrites:  stats.BatchedWrites.Load(),
		WriteBatchSize: stats.WriteBatchSize.Load(),
	}
}

func mergeSyncStats(dst *SyncStats, src SyncStats) {
	dst.TotalSessions += src.TotalSessions
	dst.Synced += src.Synced
	dst.CwdUpdated += src.CwdUpdated
	dst.TitlesUpdated += src.TitlesUpdated
	dst.LinksUpdated += src.LinksUpdated
	dst.Skipped += src.Skipped
	dst.Failed += src.Failed
	dst.OrphanedCopied += src.OrphanedCopied
	dst.Tombstoned += src.Tombstoned
	dst.placeholdersDeleted += src.placeholdersDeleted
	dst.Warnings = append(dst.Warnings, src.Warnings...)
	dst.S3ListingErrors = append(dst.S3ListingErrors, src.S3ListingErrors...)
	dst.Aborted = dst.Aborted || src.Aborted
	dst.mergeCauses(src)
	dst.RebuildPhases = append(dst.RebuildPhases, src.RebuildPhases...)
	dst.Anomalies.Merge(src.Anomalies)
	dst.filesOK += src.filesOK
	dst.filesDiscovered += src.filesDiscovered
	dst.nonContainerDiscovered += src.nonContainerDiscovered
	dst.messagesIndexed += src.messagesIndexed
	dst.parserExcludedFiles += src.parserExcludedFiles
	dst.sessionPushReservedFiles += src.sessionPushReservedFiles
	dst.deferredPreservedFiles += src.deferredPreservedFiles
	dst.preservedRetryFailures += src.preservedRetryFailures
	dst.deferredPreservedIDs = append(dst.deferredPreservedIDs, src.deferredPreservedIDs...)
	dst.parserExcludedIDs = append(dst.parserExcludedIDs, src.parserExcludedIDs...)
	dst.sourceMissingArchiveMembers = append(
		dst.sourceMissingArchiveMembers, src.sourceMissingArchiveMembers...,
	)
	dst.cwdFilteredSessions += src.cwdFilteredSessions
	dst.cwdFilteredFiles += src.cwdFilteredFiles
	if !dst.deferredRetryOverflow {
		if src.deferredRetryOverflow {
			dst.deferredRetryOverflow = true
			dst.deferredRetryPaths = nil
		} else {
			for _, path := range src.deferredRetryPaths {
				dst.retainDeferredRetryPath(path)
			}
		}
	}
	dst.Deferred += src.Deferred
}

// Merge combines source-level counters, including discovery safety accounting.
func (s *SyncStats) Merge(other SyncStats) { mergeSyncStats(s, other) }
