package storage

import (
	"encoding/json/jsontext"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/jsonutil"
)

// ParseUsagePosition returns zero when a position belongs to another archive generation.
func ParseUsagePosition(stored, databaseID string) (int64, error) {
	id, generation, ok := strings.Cut(stored, ":")
	if !ok || generation != databaseID {
		return 0, nil
	}
	return strconv.ParseInt(id, 10, 64)
}

// PushOptions controls a single replica push. The zero value is an
// incremental push with generation-wide vector reconciliation.
type PushOptions struct {
	// Full compares every in-scope session with the replica and removes
	// replica sessions missing locally. PostgreSQL resends every session;
	// ClickHouse resends only the sessions whose replica rows differ unless
	// RewriteUnchanged is also set.
	Full bool
	// RewriteUnchanged makes a full ClickHouse push rewrite every session,
	// including ones whose replica rows already match: the repair an explicit
	// --full asks for. It has no effect without Full.
	RewriteUnchanged bool
	// FullVectors bypasses unchanged-hash skips in the vector phase while
	// sessions stay incremental.
	FullVectors bool
	// FullVectorSessions bypasses unchanged-hash skips for these sessions
	// only, so a --full repair that a session deferred finishes once the
	// session can be pushed.
	FullVectorSessions []string
	// ScopeVectorsToChangedSessions limits the vector phase's local
	// hash read and replica state read to this push's changed relational
	// sessions, instead of reconciling the whole generation. Ignored
	// when FullVectors is set or the push runs (or is promoted to run) full, so
	// reset recovery and backfills keep generation-wide reconciliation.
	ScopeVectorsToChangedSessions bool
	// SkipIfUnchanged marks a push a watcher change triggered. When the
	// archive holds nothing new for the replica, a ClickHouse push then
	// writes nothing and leaves upkeep that does not depend on local
	// changes, such as repricing and machine labels, to the next push
	// without it. PostgreSQL ignores it.
	SkipIfUnchanged bool
	// LastReconciledVectorGeneration is the replica generation id the
	// caller last reconciled generation-wide. When a scoped push resolves
	// a different active generation id, the vector phase promotes itself
	// to a generation-wide read so a newly active or recreated generation
	// is never left partially populated. Zero on the first push, which
	// the reconcile bit already forces generation-wide.
	LastReconciledVectorGeneration int64
}

// PushProgress is reported after each batch during a replica push.
type PushProgress struct {
	// Phase is "preparing" while per-session push fingerprints are computed
	// (SessionsDone/SessionsTotal count candidate sessions fingerprinted; on
	// a full push this covers every local session and can run for minutes),
	// "" during the session/message push, and "vectors" during the vector
	// phase, whose progress is carried by the Vector* fields.
	// PushPhaseWaiting means a daemon push is waiting for another push to
	// finish, PushPhaseRebuilt that its sync rebuilt the archive, and
	// PushPhaseWaitingForSync that it is waiting for a local sync to finish.
	Phase            string
	SessionsDone     int
	SessionsTotal    int
	MessagesDone     int
	SkippedConflicts int
	Errors           int
	// VectorSessionsDone counts local sessions examined by the vector
	// phase's delta scan (most are unchanged and skipped cheaply);
	// VectorSessionsTotal is the local candidate count and
	// VectorChunksPushed the embedding chunks written so far.
	VectorSessionsDone  int
	VectorSessionsTotal int
	VectorChunksPushed  int
}

// PushResult summarizes a replica push.
//
//nolint:recvcheck // Value encoding and pointer decoding intentionally implement distinct interfaces.
type PushResult struct {
	SessionsPushed   int
	MessagesPushed   int
	SkippedConflicts int
	// SkippedUnchanged counts in-scope sessions whose fingerprint already
	// matched the replica. Backends that skip silently leave it zero.
	SkippedUnchanged int
	// SkippedResumed counts sessions a resumed full push left alone because
	// the unfinished run it continues already pushed them as they are now.
	SkippedResumed int
	// SessionRowsOnly counts pushed sessions whose other replica rows
	// already held the local content, so the push rewrote only the session
	// row. SessionsPushed includes them.
	SessionRowsOnly int
	// SessionsAppended counts pushed sessions that only grew, so the push
	// kept the replica rows of their earlier messages and wrote the rest.
	// SessionsPushed includes them, and MessagesPushed counts only the
	// messages written.
	SessionsAppended int
	// CommitLinksOnly counts sessions whose commit links alone a push
	// rewrote to bring them to the current format.
	CommitLinksOnly int
	// DeletedStale counts replica sessions removed because they no longer
	// exist locally or left the push scope.
	DeletedStale int
	Errors       int
	Duration     time.Duration
	// Full reports whether the push ran as a full push (see
	// PushOptions.Full), and FullReason says why when the caller did not ask
	// for it. A requested
	// full push that discarded an unfinished one says so in FullReason.
	Full       bool
	FullReason string
	// Vectors summarizes the vector phase. A backend without one reports
	// Skipped with an empty reason.
	Vectors VectorPushResult
}

type pushResultJSON PushResult

func (r PushResult) MarshalJSONTo(out *jsontext.Encoder) error {
	return jsonutil.MarshalDurationFields(out, pushResultJSON(r))
}

func (r *PushResult) UnmarshalJSONFrom(in *jsontext.Decoder) error {
	var decoded pushResultJSON
	if err := jsonutil.UnmarshalDurationFields(in, &decoded); err != nil {
		return err
	}
	*r = PushResult(decoded)
	return nil
}

// VectorPushResult summarizes the vector push phase. Skipped is set (with a
// human reason) when the phase cannot run: no source, no active generation,
// or no vector extension on the replica. The counters describe what changed
// on the replica.
//
// DocsDeleted counts vector document rows removed: on eviction of a whole
// session and when a doc vanished from a re-pushed session (its shared row is
// removed only when no other generation still embeds it). Conflicts counts
// sessions this pusher left untouched because the replica owner marker names
// a different machine, on the push path (a locally changed session the
// replica says another machine owns) and on the evict path (an owned-elsewhere
// session absent from local, kept rather than evicted).
type VectorPushResult struct {
	Skipped           bool
	SkippedReason     string
	SessionsPushed    int
	SessionsUnchanged int
	// SessionsDeferred counts sessions whose vector reconciliation was
	// withheld this run: a failed session-phase push, an export hash
	// that diverged mid-push, or an eviction abandoned because the local
	// generation changed. The delta state is untouched, so the next
	// generation-wide reconciliation sends them.
	SessionsDeferred int
	// DeferredSessionIDs names the sessions counted in SessionsDeferred.
	DeferredSessionIDs []string
	DocsPushed         int
	ChunksPushed       int
	DocsDeleted        int
	SessionsEvicted    int
	Conflicts          int
	// SessionsUncleared counts sessions that left the push scope and were
	// deleted from the replica, but whose vectors the push role may not
	// remove. It is set even when the phase was skipped.
	SessionsUncleared int
	// GenerationID is the replica id of the generation this phase
	// reconciled, zero when the phase was skipped or found no active
	// generation. The watch orchestrator records it after a clean
	// generation-wide pass so a later push against a different generation
	// id (a re-embed, or a reset/drop that recreated the row under any
	// machine) promotes the next scoped push to a generation-wide
	// reconciliation instead of writing only the changed sessions' chunks.
	GenerationID int64
}

// ValidateProjectFilters rejects ambiguous include/exclude project filters.
func ValidateProjectFilters(projects, excludeProjects []string) error {
	return config.ValidateProjectFilters(projects, excludeProjects)
}

// DeferSession records that sessionID's vector reconciliation was deferred.
func (r *VectorPushResult) DeferSession(sessionID string) {
	r.SessionsDeferred++
	r.DeferredSessionIDs = append(r.DeferredSessionIDs, sessionID)
}

// PushPhaseWaiting is the progress phase a daemon push reports while it
// waits for another push to finish. The daemon runs one push at a time.
const PushPhaseWaiting = "waiting"

// PushNotStartedError marks a push error from before the push recorded a
// full push it could resume. A watch keeps its --full request after one; any
// other failed push resumes its recorded full push instead.
type PushNotStartedError struct{ Err error }

func (e PushNotStartedError) Error() string { return e.Err.Error() }
func (e PushNotStartedError) Unwrap() error { return e.Err }

// PushPhaseRebuilt is the progress phase a daemon push reports as soon as its
// sync has rebuilt the archive. Every replica pushes in full after a rebuild,
// so a client whose stream ends after this report need not ask for --full
// again. A client whose stream ends without it keeps its --full request.
const PushPhaseRebuilt = "rebuilt"

// PushPhaseWaitingForSync is the progress phase a daemon push reports when it
// has waited a few seconds for a local sync to hand the archive writer back.
// The push resumes once the sync finishes.
const PushPhaseWaitingForSync = "waiting_for_sync"
