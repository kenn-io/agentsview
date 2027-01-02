// Package sessionwrite turns parsed sessions into archive rows and writes them.
// It converts messages and usage, settles what the archive already holds,
// records project identity and repository touches, keeps signals current, and
// stages large Codex transcripts. The sync engine decides what to parse and
// when; this package decides what a parsed session becomes in the archive.
package sessionwrite

import (
	"context"
	"os"
	gosync "sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

// Writer turns parsed sessions into archive rows and writes them. Its owner
// serializes writes: fields without a lock of their own are protected by the
// engine's sync lock. During a rebuild the owner points DB at the replacement
// archive and ArchiveStore at the original.
type Writer struct {
	DB   *archivedb.DB
	Stat func(string) (os.FileInfo, error)
	// ArchiveStore is the database holding previously archived
	// sessions for the preserve guards in PrepareSessionWrite.
	// During a resync/rebuild it points at the original DB while
	// DB points at the fresh one; nil means DB is the archive.
	ArchiveStore archivedb.Store
	// LongerArchived collects the IDs of sessions that a rebuild wrote from a
	// shorter copy than the archived one; see restoreLongerCopies.
	LongerArchived *gosync.Map
	// ArchiveRebuildIndex snapshots source ownership in the original archive
	// for one rebuild; nil outside a rebuild, where DB is queried instead.
	ArchiveRebuildIndex *ArchiveRebuildIndex
	// SourceSet holds the provider set and session roots that the engine
	// discovers from. ReconfigureSources replaces it as one snapshot.
	SourceSet               atomic.Pointer[SourceSet]
	Machine                 string
	BlockedResultCategories map[string]bool
	ToolResultImages        config.ToolResultImages
	T3StatePath             string
	CwdFilter               cwdPrefixFilter
	// ScanProtectedPaths, HomeDir, and Goos gate passive probing of macOS
	// TCC-protected locations. HomeDir is empty when the home directory
	// cannot be resolved, which disables the gate rather than guessing.
	// Goos mirrors runtime.GOOS so the gate is testable off-darwin.
	ScanProtectedPaths  bool
	HomeDir             string
	Goos                string
	SubagentLinkPending bool // protected by syncMu; retains failed global linking
	// SkipCache tracks paths that should be skipped on
	// subsequent syncs, keyed by path with the file mtime
	// at time of caching. Covers parse errors and
	// non-interactive sessions (nil result). The file is
	// retried when its mtime changes. S3 entries also keep an
	// in-memory source fingerprint when one is available.
	SkipMu    gosync.RWMutex
	SkipCache map[string]int64
	// SkipCacheDirty is protected by SkipMu and cleared only for a persistence attempt.
	SkipCacheDirty   bool
	SkipFingerprints map[string]string
	// SkipHashKeys maps a source base path to its one current
	// ?source_hash= cache key. It is built once when the cache loads so a
	// watcher mutation never scans unrelated archive entries.
	SkipHashKeys            map[string]string
	DiscardWritesOnCancel   bool
	DisableSignalRecompute  bool
	DisableProjectDiscovery bool
	OriginMetadata          OriginMetadataProvider
	ArchiveSessionPolicy    func(context.Context, *db.Session, string) (bool, error)
	ArchiveWriteProvenance  func(*db.Session, string) (db.ArchiveSessionProvenance, error)
	IDPrefix                string
	PathRewriter            func(string) string
	// SourceIdentities holds the identity files named by filesystem
	// session sources, reloaded when a file changes.
	SourceIdentities              sourceIdentityCache
	ProjectIdentityMu             gosync.Mutex
	ProjectIdentityCache          map[string]ProjectIdentityCacheEntry
	ProjectIdentityWritten        map[string]ProjectIdentityWrittenEntry
	ProjectIdentityCheckoutRemote map[string]string
	// WorkerCountOverride is a test seam for exercising the production worker
	// floor and cap independently of the host CPU count.
	WorkerCountOverride int
	// IncrementalCommittedHook is a test seam called after an incremental
	// session write commits; nil in production.
	IncrementalCommittedHook         func(sessionID string)
	UnresolvedCodexForks             unresolvedCodexForkTracker
	toolCallSubagentLinkMu           gosync.Mutex
	pendingToolCallSubagentLinks     []pendingToolCallSubagentLink
	pendingCopilotShutdownCovers     []pendingCopilotShutdownCover
	pendingCopilotChildReportedCosts []pendingCopilotChildReportedCost
	pendingCopilotLaunchRepairs      []pendingCopilotLaunchRepair
	pendingCopilotPromotions         []string
	parseRetentionOnce               gosync.Once
	ParseRetentionBudget             *ParseRetentionBudget
	// ActiveRetention points at the budget the in-flight pass admits parses
	// through. Bulk archive passes (full sync, resync rebuild, remote import)
	// install the byte-weighted bulk budget for their duration; when nil,
	// incremental paths (watcher, scoped/periodic syncs, reconciliation
	// pages, single-session syncs) use the bounded default budget.
	ActiveRetention atomic.Pointer[ParseRetentionBudget]
	// ForceParse disables every stored-state skip (skip cache,
	// size/mtime/data_version checks, incremental JSONL deltas) so
	// parse-diff fully re-parses every discovered file. Normal sync
	// never sets it; behavior must be identical when false.
	ForceParse bool
	// PhaseStats accumulates per-phase wall-clock time inside the bulk
	// write path. Exposed via PhaseStats() so a CLI driver can log the
	// totals after a sync pass completes.
	PhaseStats PhaseStats
	// Anomalies accumulates per-run parser/sanitizer anomaly signals
	// recorded at the write seam (PrepareSessionWrite, WriteIncremental,
	// ToDBUsageEvents). Reset at the start of each sync run and folded
	// into the returned SyncStats before the run completes.
	Anomalies AnomalyAccumulator
	// SignalSched debounces the O(session history) signal/secret
	// recompute triggered by incremental writes, so streaming
	// sessions don't rescan their whole history on every appended
	// line. Close flushes and stops it.
	SignalSched *SignalScheduler
}
