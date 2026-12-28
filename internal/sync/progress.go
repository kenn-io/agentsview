package sync

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	gosync "sync"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
)

// Phase describes the current sync phase.
type Phase string

const (
	PhaseIdle             Phase = "idle"
	PhaseOpeningDatabase  Phase = "opening_database"
	PhaseDiscovering      Phase = "discovering"
	PhasePreparingResync  Phase = "preparing_resync"
	PhaseSyncing          Phase = "syncing"
	PhaseFinalizing       Phase = "finalizing"
	PhaseCopyingMetadata  Phase = "copying_metadata"
	PhaseCopyingOrphans   Phase = "copying_orphans"
	PhaseReclassifying    Phase = "reclassifying"
	PhaseRebuildingSearch Phase = "rebuilding_search"
	PhaseSwappingDatabase Phase = "swapping_database"
	PhaseDone             Phase = "done"
)

const defaultProgressStallAfter = 5 * time.Minute

// Progress reports sync progress to listeners.
type Progress struct {
	Phase             Phase     `json:"phase"`
	Detail            string    `json:"detail,omitempty"`
	Hint              string    `json:"hint,omitempty"`
	Resync            bool      `json:"resync,omitempty"`
	StartedAt         time.Time `json:"started_at,omitzero"`
	UpdatedAt         time.Time `json:"updated_at,omitzero"`
	Stalled           bool      `json:"stalled,omitempty"`
	CurrentProject    string    `json:"current_project,omitempty"`
	ProjectsTotal     int       `json:"projects_total"`
	ProjectsDone      int       `json:"projects_done"`
	SessionsTotal     int       `json:"sessions_total"`
	SessionsDone      int       `json:"sessions_done"`
	MessagesIndexed   int       `json:"messages_indexed"`
	BytesDone         int64     `json:"bytes_done,omitempty"`
	BytesTotal        int64     `json:"bytes_total,omitempty"`
	FallbackProviders int       `json:"fallback_providers,omitempty"`
	FallbackSources   int       `json:"fallback_sources,omitempty"`
}

// SyncResult describes the outcome of syncing a single session.
type SyncResult struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	Skipped   bool   `json:"skipped"`
	Messages  int    `json:"messages"`
}

// SyncStats summarizes a full sync run.
//
// TotalSessions counts discovered files plus DB-backed sessions.
// Synced counts sessions (one file can produce multiple via fork
// detection; DB-backed agents add sessions directly). Failed counts
// files with hard parse/stat errors. filesOK counts files that
// produced at least one session — used by ResyncAll to compare
// against Failed on the same unit.
type SyncStats struct {
	TotalSessions     int    `json:"total_sessions"`
	Synced            int    `json:"synced"`
	Skipped           int    `json:"skipped"`
	Failed            int    `json:"failed"`
	RebuildRefused    string `json:"rebuild_refused,omitempty"` // Reason for falling back to an ordinary sync.
	FileFailure       string `json:"-"`                         // First local file error, carried separately by the rebuild worker.
	fileFailures      int
	fileRetryPaths    []string
	fileRetryOverflow bool
	// Deferred counts provider results retained for a later retry. It is
	// run-local completion state, not a durable or API field.
	Deferred        int      `json:"-"`
	OrphanedCopied  int      `json:"orphaned_copied,omitempty"`
	S3ListingErrors []string `json:"s3_listing_errors,omitempty" hidden:"true"`
	Warnings        []string `json:"warnings,omitempty"`
	Aborted         bool     `json:"aborted,omitempty"`
	// ChangesOnly marks a sync that applied only the changes the daemon's
	// file watchers collected. It runs no discovery pass, so it leaves the
	// session counts unset.
	ChangesOnly   bool                `json:"changes_only,omitempty"`
	RebuildPhases []RebuildPhaseStats `json:"rebuild_phases,omitempty"`
	// Tombstoned is the legacy protocol name for committed source-missing state
	// changes that are not ordinary sync writes. It remains meaningful on a
	// partially failed or aborted pass: a later retry will skip an already-marked
	// row, so this first transition is the one that must notify clients.
	Tombstoned int `json:"tombstoned,omitempty"`
	// CwdUpdated counts durable source workspace (Cwd) reconciliations that
	// changed rows without an ordinary session write. It is exported and
	// serialized because worker-process passes marshal SyncStats back to the
	// daemon, which must still emit "sessions" for cwd-only changes.
	CwdUpdated int `json:"cwd_updated,omitempty"`
	// TitlesUpdated counts native title changes copied onto stored sessions
	// without a reparse; workers carry it back so the daemon notifies clients.
	TitlesUpdated int `json:"titles_updated,omitempty"`
	// LinksUpdated counts parent-link repairs and stored or changed trailer links.
	// A pending retry can update parent_session_id while the poll's
	// sync stats and tombstone count stay zero. Workers carry the count back
	// to the daemon so it can notify clients about link-only repairs.
	LinksUpdated int `json:"links_updated,omitempty"`
	// LinksPending is the worker's terminal snapshot of unfinished linking.
	// The daemon retains it for its next poll when the worker exits.
	LinksPending bool `json:"links_pending,omitempty"`

	// Anomalies aggregates per-run parser/sanitizer anomaly signals
	// surfaced in the CLI sync summary. These are live per-run counters
	// (reset each sync), not persisted state. A zero value means a clean
	// run and is omitted from the summary.
	Anomalies AnomalyStats `json:"anomalies,omitzero"`

	vanishedSources []db.SessionSourcePath
	filesOK         int // unexported: file-level success counter
	// Rebuild retries must count a source once even when both passes parse it.
	rebuildSuccessfulSources map[machineSessionSource]struct{}
	rebuildExcludedSources   map[machineSessionSource]struct{}
	// sourceMissingArchiveMembers carries members discovered in the original
	// archive while a full resync writes into its replacement. Orphan copy must
	// materialize them before the rebuild can apply the same guarded source-state
	// transition used by an in-place sync.
	sourceMissingArchiveMembers []sourceMissingMember
	filesDiscovered             int // file-based total, excludes DB-backed agents
	// nonContainerDiscovered counts discovered files that are not part of
	// a self-preserving container store (OpenCode-format storage and its
	// SQLite virtual paths). The resync empty-discovery guard uses it so a
	// container store's discovery does not mask the disappearance of plain
	// file-backed sessions whose directories went empty.
	nonContainerDiscovered     int
	messagesIndexed            int // unexported: progress message counter
	parserExcludedFiles        int // file-level intentional parser exclusions
	sessionPushReservedFiles   int // source files fenced by immutable pushed snapshots
	parserExcludedIDs          []string
	providerFailures           int // provider discovery or source processing failures
	providerProcessingFailures int // failures after a source was discovered
	providerFailureDetails     []string
	providerFailureAgents      []string
	deferredRetryPaths         []string
	deferredRetryOverflow      bool
	deferredPathCounts         map[string]int
	deferredPreservedIDs       []string
	deferredPreservedFiles     int
	// preservedRetryFailures counts the Failed entries that are preserved
	// Antigravity CLI fallbacks, whose saved rows a rebuild restores.
	preservedRetryFailures int
	deferredRetryScheduled bool
	fileRetryScheduled     bool
	// retryCauses keeps the first retryCauseLimit provider results held for
	// retry this pass; retryCauseCount counts all of them.
	retryCauses     []retryCause
	retryCauseCount int
	// abortCause names the condition that set Aborted when no error or
	// cancellation reports it.
	abortCause string
	// ArchiveRebuilt records a completed full-resync database swap. A rebuild
	// can preserve/copy durable corpus rows while syncing zero session files,
	// so downstream refresh consumers cannot infer it from Synced. It is not
	// serialized in sync API responses; parent-side worker coordination sets it
	// only after the replacement archive has been installed successfully.
	ArchiveRebuilt bool `json:"-"`
	// cwdFilteredSessions counts sessions vetoed by the
	// sync_include_cwd_prefixes allow-list. The resync abort guard uses
	// it so a run where every discovered session is filtered reads as
	// an intentional result rather than an unsafe empty rebuild.
	cwdFilteredSessions int
	// cwdFilteredFiles counts files whose every parsed session was
	// vetoed by the allow-list. Together with parserExcludedFiles it
	// must account for all of filesOK before the resync abort guard
	// treats a zero-write run as intentional.
	cwdFilteredFiles int
	// placeholdersDeleted counts committed empty-placeholder row deletions
	// during in-place sync so cleanup-only passes still notify UI listeners.
	placeholdersDeleted int
}

// PlaceholdersDeleted reports how many verified empty placeholder rows were
// deleted during this sync pass.
func (s *SyncStats) PlaceholdersDeleted() int {
	return s.placeholdersDeleted
}

// SetPlaceholdersDeleted restores the worker-reported placeholder deletion count.
func (s *SyncStats) SetPlaceholdersDeleted(n int) {
	s.placeholdersDeleted = n
}

func (s *SyncStats) shouldEmitSync() bool {
	return s.Tombstoned > 0 || s.LinksUpdated > 0 || s.placeholdersDeleted > 0 ||
		(!s.Aborted && (s.hasSessionChanges() || s.ArchiveRebuilt))
}

// ChangedArchive reports whether the pass wrote session state to the archive,
// including a pass that stopped early after some writes.
func (s *SyncStats) ChangedArchive() bool {
	return s.hasSessionChanges() || s.ArchiveRebuilt
}

func (s *SyncStats) hasSessionChanges() bool {
	return s.Synced > 0 || s.CwdUpdated > 0 || s.TitlesUpdated > 0 || s.Tombstoned > 0 || s.LinksUpdated > 0 || s.placeholdersDeleted > 0
}

// AnomalyStats aggregates parser-output anomaly signals observed during a
// single sync run. It surfaces numbers that already exist or are already
// computed but were previously discarded: per-agent parser malformed-line
// counts (parser_malformed_lines) and the per-category counts returned by
// the central validateAndSanitize pass. It is a per-run summary only; no
// new persisted columns back it.
type AnomalyStats struct {
	UnsupportedSourceLayoutsByAgent map[string]int `json:"unsupported_source_layouts_by_agent,omitempty"`
	UnsupportedSourceLayoutsTotal   int            `json:"unsupported_source_layouts_total,omitempty"`
	// MalformedLinesByAgent maps an agent type to the total number of
	// parser malformed lines reported by sessions of that agent in this
	// run. Only non-zero agents are present.
	MalformedLinesByAgent map[string]int `json:"malformed_lines_by_agent,omitempty"`
	// MalformedLinesTotal is the grand total across all agents.
	MalformedLinesTotal int `json:"malformed_lines_total,omitempty"`

	// UnknownSchemaSessionsByAgent maps an agent type to the number of
	// sessions written this run that were decoded from an unrecognized
	// (newer) Antigravity schema -- source_version carries an "agy-schema:"
	// marker, so the heuristic decode may be incomplete or wrong. Unlike the
	// malformed-line counter this counts whole SESSIONS, not lines. Only
	// non-zero agents are present.
	UnknownSchemaSessionsByAgent map[string]int `json:"unknown_schema_sessions_by_agent,omitempty"`
	// UnknownSchemaSessionsTotal is the grand total across all agents.
	UnknownSchemaSessionsTotal int `json:"unknown_schema_sessions_total,omitempty"`

	// GenMetadataWithoutUsageByAgent maps an agent type to the number of
	// Antigravity sessions written this run that carried gen_metadata rows
	// but decoded into zero usage events -- an early warning that a newer agy
	// build changed the gen_metadata wire format the token-block heuristic
	// depends on. Like the unknown-schema counter this counts whole SESSIONS.
	// Only non-zero agents are present.
	GenMetadataWithoutUsageByAgent map[string]int `json:"gen_metadata_without_usage_by_agent,omitempty"`
	// GenMetadataWithoutUsageTotal is the grand total across all agents.
	GenMetadataWithoutUsageTotal int `json:"gen_metadata_without_usage_total,omitempty"`

	// Sanitize aggregates the central validation/sanitization fix counts
	// across every session, message, and usage event written this run.
	Sanitize SanitizeStats `json:"sanitize,omitzero"`
}

// SanitizeStats mirrors the per-category fix counts produced by the central
// validateAndSanitize pass, accumulated across a full sync run. It is the
// exported, summary-facing form of the internal validationStats so the CLI
// summary can render it.
type SanitizeStats struct {
	ControlCharsStripped int `json:"control_chars_stripped,omitempty"`
	ModelClamped         int `json:"model_clamped,omitempty"`
	TokensClamped        int `json:"tokens_clamped,omitempty"`
	RoleCoerced          int `json:"role_coerced,omitempty"`
	TimestampsBlanked    int `json:"timestamps_blanked,omitempty"`
}

// Total returns the sum of all sanitize fix counts.
func (s SanitizeStats) Total() int {
	return s.ControlCharsStripped + s.ModelClamped + s.TokensClamped +
		s.RoleCoerced + s.TimestampsBlanked
}

// IsZero reports whether no sanitize fixes were recorded.
func (s SanitizeStats) IsZero() bool {
	return s.Total() == 0
}

// IsZero reports whether the run observed no anomalies at all, so the CLI
// summary can omit the anomaly section entirely on clean runs.
func (a *AnomalyStats) IsZero() bool {
	return a.UnsupportedSourceLayoutsTotal == 0 &&
		a.MalformedLinesTotal == 0 &&
		a.UnknownSchemaSessionsTotal == 0 &&
		a.GenMetadataWithoutUsageTotal == 0 &&
		a.Sanitize.IsZero()
}

func (a *AnomalyStats) RecordUnsupportedSourceLayouts(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.UnsupportedSourceLayoutsByAgent == nil {
		a.UnsupportedSourceLayoutsByAgent = make(map[string]int)
	}
	a.UnsupportedSourceLayoutsByAgent[agent] += n
	a.UnsupportedSourceLayoutsTotal += n
}

// RecordMalformedLines attributes n parser malformed lines to the given
// agent and updates the grand total. A zero count is ignored so clean
// agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordMalformedLines(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.MalformedLinesByAgent == nil {
		a.MalformedLinesByAgent = make(map[string]int)
	}
	a.MalformedLinesByAgent[agent] += n
	a.MalformedLinesTotal += n
}

// RecordUnknownSchemaSessions attributes n unrecognized-schema sessions to the
// given agent and updates the grand total. A non-positive count is ignored so
// clean agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordUnknownSchemaSessions(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.UnknownSchemaSessionsByAgent == nil {
		a.UnknownSchemaSessionsByAgent = make(map[string]int)
	}
	a.UnknownSchemaSessionsByAgent[agent] += n
	a.UnknownSchemaSessionsTotal += n
}

// RecordGenMetadataWithoutUsage attributes n gen_metadata-without-usage
// sessions to the given agent and updates the grand total. A non-positive
// count is ignored so clean agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordGenMetadataWithoutUsage(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.GenMetadataWithoutUsageByAgent == nil {
		a.GenMetadataWithoutUsageByAgent = make(map[string]int)
	}
	a.GenMetadataWithoutUsageByAgent[agent] += n
	a.GenMetadataWithoutUsageTotal += n
}

// addSanitize accumulates the per-category counts from one
// validateAndSanitize pass into the aggregate.
func (a *AnomalyStats) addSanitize(v validationStats) {
	a.Sanitize.ControlCharsStripped += v.ControlCharsStripped
	a.Sanitize.ModelClamped += v.ModelClamped
	a.Sanitize.TokensClamped += v.TokensClamped
	a.Sanitize.RoleCoerced += v.RoleCoerced
	a.Sanitize.TimestampsBlanked += v.TimestampsBlanked
}

// merge folds another AnomalyStats into the receiver.
func (a *AnomalyStats) merge(o AnomalyStats) {
	for agent, n := range o.UnsupportedSourceLayoutsByAgent {
		a.RecordUnsupportedSourceLayouts(agent, n)
	}
	for agent, n := range o.MalformedLinesByAgent {
		a.RecordMalformedLines(agent, n)
	}
	for agent, n := range o.UnknownSchemaSessionsByAgent {
		a.RecordUnknownSchemaSessions(agent, n)
	}
	for agent, n := range o.GenMetadataWithoutUsageByAgent {
		a.RecordGenMetadataWithoutUsage(agent, n)
	}
	a.Sanitize.ControlCharsStripped += o.Sanitize.ControlCharsStripped
	a.Sanitize.ModelClamped += o.Sanitize.ModelClamped
	a.Sanitize.TokensClamped += o.Sanitize.TokensClamped
	a.Sanitize.RoleCoerced += o.Sanitize.RoleCoerced
	a.Sanitize.TimestampsBlanked += o.Sanitize.TimestampsBlanked
}

// anomalyAccumulator is the engine's per-run, concurrency-safe sink for
// anomaly signals recorded at the write seam (prepareSessionWrite,
// writeIncremental, and the usage-event conversion path). It mirrors the
// phaseStats accumulator pattern: reset at the start of a sync run and
// folded into the returned SyncStats before the run completes. Although the
// write path is serialized under syncMu today, the mutex keeps recording
// safe if a future caller writes from multiple goroutines.
type anomalyAccumulator struct {
	mu    gosync.Mutex
	stats AnomalyStats
	// malformedFiles tracks source paths whose malformed-line count has
	// already been recorded this run, so a file that forks into several
	// sessions counts its malformed lines once. Reset each run.
	malformedFiles     map[string]bool
	unsupportedSources map[string]bool
}

// reset clears the accumulator at the start of a sync run.
func (a *anomalyAccumulator) reset() {
	a.mu.Lock()
	a.stats = AnomalyStats{}
	a.malformedFiles = nil
	a.unsupportedSources = nil
	a.mu.Unlock()
}

// anomalySnapshot is a pass's accumulated anomalies, set aside while a nested
// pass runs.
type anomalySnapshot struct {
	stats              AnomalyStats
	malformedFiles     map[string]bool
	unsupportedSources map[string]bool
}

// swap installs next as the accumulated anomalies and returns the previous ones.
func (a *anomalyAccumulator) swap(next anomalySnapshot) anomalySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := anomalySnapshot{a.stats, a.malformedFiles, a.unsupportedSources}
	a.stats, a.malformedFiles, a.unsupportedSources = next.stats, next.malformedFiles, next.unsupportedSources
	return prev
}

func (a *anomalyAccumulator) recordUnsupportedSourceLayout(agent, source string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unsupportedSources == nil {
		a.unsupportedSources = make(map[string]bool)
	}
	if a.unsupportedSources[source] {
		return
	}
	a.unsupportedSources[source] = true
	a.stats.RecordUnsupportedSourceLayouts(agent, 1)
}

// recordMalformedLines accumulates an agent's parser malformed-line count for
// one source file. A single source file can fork into several sessions (e.g.
// Claude subagents) that each carry the same source-level count, so the count
// is recorded once per non-empty source path to avoid multiplying a single
// malformed line across the fork. Sessions with no source path (DB-backed
// agents) are recorded as-is.
func (a *anomalyAccumulator) recordMalformedLines(
	agent, sourcePath string, n int,
) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if sourcePath != "" {
		if a.malformedFiles[sourcePath] {
			return
		}
		if a.malformedFiles == nil {
			a.malformedFiles = make(map[string]bool)
		}
		a.malformedFiles[sourcePath] = true
	}
	a.stats.RecordMalformedLines(agent, n)
}

// recordUnknownSchemaSession attributes one unrecognized-schema session to the
// given agent. Unlike malformed lines this counts whole sessions, so it is not
// deduplicated per source path: a source that forks into several sessions
// records each fork.
func (a *anomalyAccumulator) recordUnknownSchemaSession(agent string) {
	a.mu.Lock()
	a.stats.RecordUnknownSchemaSessions(agent, 1)
	a.mu.Unlock()
}

// recordGenMetadataWithoutUsageSession attributes one
// gen_metadata-without-usage session to the given agent. Like the
// unknown-schema counter it counts whole sessions, so a source that forks
// into several sessions records each fork.
func (a *anomalyAccumulator) recordGenMetadataWithoutUsageSession(agent string) {
	a.mu.Lock()
	a.stats.RecordGenMetadataWithoutUsage(agent, 1)
	a.mu.Unlock()
}

// recordSanitize accumulates one validateAndSanitize pass's fix counts.
func (a *anomalyAccumulator) recordSanitize(v validationStats) {
	if (v == validationStats{}) {
		return
	}
	a.mu.Lock()
	a.stats.addSanitize(v)
	a.mu.Unlock()
}

// applyTo folds the accumulated anomalies into the given SyncStats.
func (a *anomalyAccumulator) applyTo(s *SyncStats) {
	a.mu.Lock()
	s.Anomalies.merge(a.stats)
	a.mu.Unlock()
}

// RecordSkip increments the skipped session counter.
func (s *SyncStats) RecordSkip() {
	s.Skipped++
}

// RecordSynced adds n to the synced session counter.
func (s *SyncStats) RecordSynced(n int) {
	s.Synced += n
}

// RecordCwdUpdated records a durable source workspace reconciliation.
func (s *SyncStats) RecordCwdUpdated(n int) {
	s.CwdUpdated += n
}

// RecordLinksUpdated records link rows changed without an ordinary
// session write. Zero and negative counts are ignored.
func (s *SyncStats) RecordLinksUpdated(n int) {
	if n > 0 {
		s.LinksUpdated += n
	}
}

// RecordFailed increments the hard-failure counter.
func (s *SyncStats) RecordFailed() {
	s.Failed++
}

// RebuildError reports a refused rebuild even when its fallback succeeded.
func (s *SyncStats) RebuildError() error {
	if s.RebuildRefused != "" {
		return errors.New("full rebuild refused: " + s.RebuildRefused)
	}
	return nil
}

// FileReadError identifies a failed sync with a known unreadable source.
type FileReadError struct{ message string }

func (e *FileReadError) Error() string { return e.message }

func (s *SyncStats) sourceFailureError(message string) error {
	message = withFileFailure(s.FileFailure, message+": "+countNoun(s.Failed, "source or archive failure", "source or archive failures"))
	if s.FileFailure != "" && s.OnlyFileFailures() {
		return &FileReadError{message: message}
	}
	return errors.New(message)
}

func withFileFailure(detail, message string) string {
	if detail != "" {
		return message + " (first failed file: " + detail + ")"
	}
	return message
}

// ProcessingError describes a pass whose processing check failed.
func (s *SyncStats) ProcessingError() error {
	if err := s.RebuildFileError(); err != nil {
		return err
	}
	message := withFileFailure(s.FileFailure, "local sync processing incomplete")
	if s.FileFailure != "" {
		return &FileReadError{message: message}
	}
	return errors.New(message)
}

// RebuildFileError reports unreadable files in an installed rebuild, even when queued for retry.
func (s *SyncStats) RebuildFileError() error {
	if s.ArchiveRebuilt && s.Failed > 0 && s.FileFailure != "" {
		if s.Failed > 1 {
			return fmt.Errorf("the archive was rebuilt with %d failures, including %s", s.Failed, s.FileFailure)
		}
		return errors.New("the archive was rebuilt with 1 failure: " + s.FileFailure)
	}
	return nil
}

// OnlyFileFailures reports whether every failure can be retried as a file.
func (s *SyncStats) OnlyFileFailures() bool {
	return s.Failed > 0 && s.Failed == s.fileFailures
}

func (s *SyncStats) recordProviderProcessingFailure() {
	s.providerFailures++
	s.providerProcessingFailures++
	s.RecordFailed()
}

func (s *SyncStats) recordDeferred(path string) {
	s.Deferred++
	s.retainDeferredRetryPath(path)
	if path == "" || s.deferredRetryOverflow {
		s.deferredPathCounts = nil
		return
	}
	if s.deferredPathCounts == nil {
		s.deferredPathCounts = make(map[string]int)
	}
	s.deferredPathCounts[path]++
}

// retryCauseLimit bounds the retry causes a pass logs one by one and keeps
// for its summary. The summary reports the rest as a count.
const retryCauseLimit = 20

// retryCauseSampleSize bounds the causes quoted in a summary, warning, or
// error message.
const retryCauseSampleSize = 5

// retryCause records one provider result held for retry and why.
type retryCause struct {
	sessionID string
	path      string
	reason    string
}

func (c retryCause) String() string {
	reason := c.reason
	if reason == "" {
		reason = "no reason given"
	}
	if c.sessionID == "" {
		return fmt.Sprintf("%s: %s", c.path, reason)
	}
	return fmt.Sprintf("%s (%s): %s", c.sessionID, c.path, reason)
}

// recordRetryCause counts a result held for retry and logs it while the pass
// is under retryCauseLimit.
func (s *SyncStats) recordRetryCause(c retryCause) {
	s.retryCauseCount++
	if len(s.retryCauses) >= retryCauseLimit {
		return
	}
	s.retryCauses = append(s.retryCauses, c)
	log.Printf("sync: session needs retry: %s", c)
}

// mergeCauses keeps the first abort cause and the bounded retry causes of a
// merged pass.
func (s *SyncStats) mergeCauses(src SyncStats) {
	if s.abortCause == "" {
		s.abortCause = src.abortCause
	}
	s.retryCauseCount += src.retryCauseCount
	room := max(retryCauseLimit-len(s.retryCauses), 0)
	s.retryCauses = append(s.retryCauses, src.retryCauses[:min(room, len(src.retryCauses))]...)
	for _, detail := range src.providerFailureDetails {
		if !slices.Contains(s.providerFailureDetails, detail) {
			s.providerFailureDetails = append(s.providerFailureDetails, detail)
		}
	}
	for _, agent := range src.providerFailureAgents {
		if !slices.Contains(s.providerFailureAgents, agent) {
			s.providerFailureAgents = append(s.providerFailureAgents, agent)
		}
	}
}

func (s *SyncStats) addUniqueWarning(warning string) {
	if warning == "" || slices.Contains(s.Warnings, warning) {
		return
	}
	s.Warnings = append(s.Warnings, warning)
}

func formatProviderPermissionWarning(agent parser.AgentType, scopes []parser.DiscoveryScope, err error) string {
	location := ""
	if len(scopes) > 0 && scopes[0].Path != "" {
		location = " (" + scopes[0].Path + ")"
	}
	return fmt.Sprintf(
		"skipping %s%s: %v (grant permission or add %q to disabled_agents in config.toml)",
		agent, location, err, string(agent),
	)
}

func (s *SyncStats) recordPermissionDeniedProvider(agent parser.AgentType, scopes []parser.DiscoveryScope, err error) {
	if err == nil {
		return
	}
	s.addUniqueWarning(formatProviderPermissionWarning(agent, scopes, err))
}

func (s *SyncStats) recordProviderDiscoveryFailure(agent parser.AgentType, err error) {
	s.providerFailures++
	s.RecordFailed()
	if err == nil {
		return
	}
	detail := fmt.Sprintf("%s: %v", agent, err)
	if !slices.Contains(s.providerFailureDetails, detail) {
		s.providerFailureDetails = append(s.providerFailureDetails, detail)
	}
	if name := string(agent); name != "" && !slices.Contains(s.providerFailureAgents, name) {
		s.providerFailureAgents = append(s.providerFailureAgents, name)
	}
	s.addUniqueWarning(fmt.Sprintf(
		"%s could not list session files: %v (add %q to disabled_agents in config.toml to skip)",
		agent, err, string(agent),
	))
}

func formatDisabledAgentsHint(agents []string) string {
	if len(agents) == 0 {
		return ""
	}
	quoted := make([]string, len(agents))
	for i, agent := range agents {
		quoted[i] = fmt.Sprintf("%q", agent)
	}
	return fmt.Sprintf(" (add %s to disabled_agents in config.toml to skip)", strings.Join(quoted, ", "))
}

// retryCauseSample lists up to retryCauseSampleSize retry causes and how many
// more the pass held. It is empty when the pass recorded none.
func (s *SyncStats) retryCauseSample() string {
	if s.retryCauseCount == 0 {
		return ""
	}
	shown := s.retryCauses[:min(retryCauseSampleSize, len(s.retryCauses))]
	parts := make([]string, 0, len(shown)+1)
	for _, c := range shown {
		parts = append(parts, c.String())
	}
	if more := s.retryCauseCount - len(shown); more > 0 {
		parts = append(parts, fmt.Sprintf("%d more", more))
	}
	return strings.Join(parts, "; ")
}

// logRetrySummary writes one line per pass that held results for retry.
func (s *SyncStats) logRetrySummary(prefix string) {
	if s.retryCauseCount == 0 {
		return
	}
	log.Printf("%s: %s retry: %s", prefix, countNoun(s.retryCauseCount, "session needs", "sessions need"), s.retryCauseSample())
}

// abort marks the pass aborted and keeps the first cause reported for it.
func (s *SyncStats) abort(cause string) {
	s.Aborted = true
	if s.abortCause == "" {
		s.abortCause = cause
	}
}

// AbortCause names why an aborted pass stopped when neither an error nor
// cancellation reports it. It is empty when the pass did not record a cause.
func (s *SyncStats) AbortCause() string {
	return s.abortCause
}

// IncompleteCause describes the unfinished work of a pass that completed
// without an error but did not process every source.
func (s *SyncStats) IncompleteCause() string {
	var parts []string
	if s.Failed > 0 {
		parts = append(parts, withFileFailure(s.FileFailure, countNoun(s.Failed, "session file", "session files")+" could not be read"))
	}
	if s.Deferred > 0 {
		parts = append(parts, countNoun(s.Deferred, "session waits", "sessions wait")+" for a retry")
	}
	if listingFailures := s.providerFailures - s.providerProcessingFailures; listingFailures > 0 {
		part := countNoun(listingFailures, "agent", "agents") + " could not list their session files"
		if len(s.providerFailureDetails) > 0 {
			part += ": " + strings.Join(s.providerFailureDetails, "; ") + formatDisabledAgentsHint(s.providerFailureAgents)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		parts = append(parts, "not every session file was read")
	}
	cause := strings.Join(parts, ", ")
	if sample := s.retryCauseSample(); sample != "" {
		cause += "; why: " + sample
	}
	return cause
}

// countNoun formats a count with the singular or plural form of its noun.
func countNoun(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// DeferredRetryBatch retains exact paths when possible and falls back to a
// full reconciliation when the bounded path list overflowed.
func (s *SyncStats) DeferredRetryBatch() filewatch.WatchBatch {
	if s.Deferred == 0 {
		return filewatch.WatchBatch{}
	}
	if s.deferredRetryOverflow || len(s.deferredRetryPaths) == 0 {
		return filewatch.WatchBatch{FullSync: true}
	}
	return filewatch.WatchBatch{Paths: append([]string(nil), s.deferredRetryPaths...)}
}

// FileRetryBatch retains failed source paths with the same bounds as deferred work.
func (s *SyncStats) FileRetryBatch() filewatch.WatchBatch {
	if s.fileFailures == 0 && len(s.fileRetryPaths) == 0 && !s.fileRetryOverflow {
		return filewatch.WatchBatch{}
	}
	if s.fileRetryOverflow || len(s.fileRetryPaths) == 0 {
		return filewatch.WatchBatch{FullSync: true}
	}
	return filewatch.WatchBatch{Paths: append([]string(nil), s.fileRetryPaths...)}
}

func (s *SyncStats) SetFileRetryBatch(batch filewatch.WatchBatch) {
	s.fileRetryPaths = append([]string(nil), batch.Paths...)
	s.fileRetryOverflow = batch.FullSync
}

func (s *SyncStats) retainFailedPath(path string) {
	if s.fileRetryOverflow || slices.Contains(s.fileRetryPaths, path) {
		return
	}
	if path == "" || len(s.fileRetryPaths) >= reconciliationRetryPathLimit || reconciliationRetryPathBytes(s.fileRetryPaths)+len(path) > reconciliationRetryPathByteLimit {
		s.fileRetryOverflow = true
		s.fileRetryPaths = nil
		return
	}
	s.fileRetryPaths = append(s.fileRetryPaths, path)
}

// SetDeferredRetryBatch restores retry state received from a rebuild worker.
func (s *SyncStats) SetDeferredRetryBatch(count int, batch filewatch.WatchBatch) {
	s.Deferred = count
	s.deferredRetryPaths = append([]string(nil), batch.Paths...)
	s.deferredRetryOverflow = batch.FullSync
}

func (s *SyncStats) retainDeferredRetryPath(path string) {
	if s.deferredRetryOverflow || path == "" {
		return
	}
	if slices.Contains(s.deferredRetryPaths, path) {
		return
	}
	if len(s.deferredRetryPaths) >= reconciliationRetryPathLimit ||
		reconciliationRetryPathBytes(s.deferredRetryPaths)+len(path) >
			reconciliationRetryPathByteLimit {
		s.deferredRetryOverflow = true
		s.deferredRetryPaths = nil
		return
	}
	s.deferredRetryPaths = append(s.deferredRetryPaths, path)
}

// Percent returns the sync progress as a percentage (0–100).
func (p Progress) Percent() float64 {
	if p.SessionsTotal == 0 {
		return 0
	}
	return float64(p.SessionsDone) /
		float64(p.SessionsTotal) * 100
}

// ProgressFunc is called with progress updates during sync.
type ProgressFunc func(Progress)

func (s *SyncStats) recordS3ListingErrors(messages []string) {
	for _, message := range messages {
		if !slices.Contains(s.S3ListingErrors, message) {
			s.S3ListingErrors = append(s.S3ListingErrors, message)
			s.addUniqueWarning(message)
			log.Printf("S3 listing failed: %s", message)
		}
	}
}

// ListingError marks a skipped S3 root that need not block folder exchange.
type ListingError string

func (e ListingError) Error() string { return string(e) }

// AsListingError returns err's ListingError only when nothing else failed.
func AsListingError(err error) (ListingError, bool) {
	for {
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok {
			if errors.Unwrap(err) != nil {
				return "", false
			}
			return errors.AsType[ListingError](err)
		}
		causes := joined.Unwrap()
		if len(causes) != 1 {
			return "", false
		}
		err = causes[0]
	}
}

// S3ListingError reports skipped roots after a manual sync finishes.
func (s *SyncStats) S3ListingError() error {
	if len(s.S3ListingErrors) == 0 {
		return nil
	}
	return ListingError("S3 listing failed: " + strings.Join(s.Warnings, "; "))
}
