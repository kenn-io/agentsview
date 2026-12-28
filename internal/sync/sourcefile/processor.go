// Package sourcefile reads one session source at a time. It decides from stored
// fingerprints, checkpoints, and freshness gates whether a source must be read
// again, parses it locally or from S3, and reports what the parse proved. It
// does not discover sources and does not write sessions; the sync engine does
// the first and package sessionwrite the second.
package sourcefile

import (
	"os"
	gosync "sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/failurecache"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// Processor decides whether a session file must be read again and parses it.
type Processor struct {
	Writer        *sessionwrite.Writer
	SourceSyncErr error
	Lstat         func(string) (os.FileInfo, error)
	// SourceClaims maps a full session id to the file that took it before
	// its row is written, so a second file in the same pass derives its own.
	SourceClaimsMu    gosync.Mutex
	SourceClaims      map[string]string
	DeferredSourceCwd *sourceCwdReconciliationBatch
	// StagedCodexMin is the resolved full-parse size above which Codex
	// sources take the staged streaming path.
	StagedCodexMin int64
	// StagedCodexDir is the scratch directory for staged Codex parses.
	StagedCodexDir string
	// failures remembers sources whose parse failed and will keep failing
	// until the file changes. It is separate from skipCache: a failure is
	// recorded by a pass that did not complete, and skipCache persists only
	// after a complete one.
	Failures failurecache.Cache
	// PiebaldFailureMemo suppresses repeated ordinary parse failures per virtual source.
	PiebaldFailureMemo map[string]PiebaldFailureMemoEntry
	s3CodexIndexMu     gosync.Mutex
	S3CodexIndexCache  map[string]S3CodexIndexSnapshot
	// CheckpointAudit, when set, bypasses the checkpoint stat-trust gate so
	// the provider's full-source fingerprint verifies content. The periodic
	// archive audit sets it to catch same-stat in-place rewrites that
	// append-trust would otherwise keep stale.
	CheckpointAudit atomic.Bool
	// idPrefix and PathRewriter support remote sync:
	// prefix all session IDs to avoid collisions, rewrite
	// temp paths to "host:/remote/path" form.
	Ephemeral              bool
	StableSourceSnapshots  bool
	StoredPathResolver     func(string) (string, bool)
	CompleteSourceMirror   bool
	ProviderMigrationModes map[parser.AgentType]parser.ProviderMigrationMode
	// StagedProviderStatHashes is a test observability seam that
	// counts every successful staging of pr.ProviderStatHash in
	// applyProviderFilePathPolicies. Tests assert against a
	// post-sync snapshot via ResetStagedProviderStatHashes /
	// StagedProviderStatHashes to verify the per-component digest
	// staging block actually ran, distinct from proving the parse
	// path ran at all (which is the counting wrapper's job). Without
	// this counter a regression that drops the staging call while
	// keeping provider.Fingerprint intact would still satisfy any
	// hasStored==false assertion because flushPending's nil check
	// is a no-op on absent digests. atomic.Int64 is a zero-value
	// type so the field does not need explicit initialization.
	StagedProviderStatHashes atomic.Int64
	// ParseAdmissionObserver is a cardinality-test seam; result admission
	// reports results seen and still held for the current source.
	ParseAdmissionObserver func(yielded, retained int)
	// codexStagedEventHook is a test seam called after a staged Codex parse
	// stores a result event row; nil in production.
	codexStagedEventHook func()
	// ForceFullParse keeps explicit full-pass intent engine-wide. Full discovery
	// also marks files ForceParse, but provider-specific paths must still bypass
	// every freshness gate if that per-file bit is not carried forward.
	ForceFullParse bool
	// ForceFullParseAllowsCache retains the complete-parse requirement while
	// allowing a durable error-skip entry to prove that a source was already
	// attempted. Remote journal replay uses this after cache invalidation was
	// durably consumed.
	ForceFullParseAllowsCache bool
	// ContainerMu guards the OpenCode-family shared-SQLite freshness
	// gate (see opencode_container_gate.go). trustedSQLiteContainers
	// maps a container DB path to its state at the end of the last
	// completed pass; DigestVerifiedAt records when that container last
	// completed a full composite listing. ContainerPass is the bookkeeping
	// for the pass currently running (nil outside passes). Persisted sync state
	// restores recent verification after a restart without renewing its age.
	ContainerMu             gosync.Mutex
	trustedSQLiteContainers map[string]trustedSQLiteContainer
	DigestVerifiedAt        map[string]time.Time
	ContainerPass           *SqliteContainerPass
	// StorageTrustMu guards the per-session freshness gate for
	// OpenCode-family file-backed storage sessions (see
	// opencode_storage_gate.go). TrustedStorageSessions maps a session
	// JSON path to the stat signature captured before archive verification
	// or a parse whose outcome the archive absorbed (results dropped as
	// already stored, or confirmed written). storageTrustGens counts each
	// session's invalidations and storageTrustEpoch counts full clears,
	// so a promotion whose pre-parse snapshot predates an invalidation
	// is discarded instead of resurrecting the invalidated trust. All
	// in-memory only: a restart re-verifies once.
	StorageTrustMu         gosync.Mutex
	TrustedStorageSessions map[string]string
	storageTrustGens       map[string]uint64
	storageTrustEpoch      uint64
	// verifiedSourceMu guards the local source stat/ctime trust gate (see
	// verified_source_gate.go). Each path has one compact record containing
	// its trusted signature, invalidation generation, and last full pass seen.
	// The epoch vetoes promotions captured before a global clear. State is
	// memory-only, so process startup always deep-verifies sources once.
	verifiedSourceMu         gosync.Mutex
	VerifiedSources          map[sessionwrite.VerifiedSourceKey]verifiedSourceRecord
	verifiedSourceEpoch      uint64
	verifiedSourcePass       uint64
	verifiedSourceActivePass uint64
	// ContentChecks and ContentCheckBytes count sources whose content a
	// freshness check or provider fingerprint read because their stats alone
	// could not prove them unchanged. Changed-path passes log the per-pass
	// delta, so a user can see when watcher events force those reads.
	ContentChecks     atomic.Int64
	ContentCheckBytes atomic.Int64
}
