package remotesync

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"sort"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"

	syncpkg "go.kenn.io/agentsview/internal/sync"
)

//nolint:recvcheck // Value encoding and pointer decoding intentionally implement distinct interfaces.
type SyncStats struct {
	SessionsSynced       int              `json:"sessions_synced"`
	SessionsTotal        int              `json:"sessions_total"`
	Skipped              int              `json:"skipped"`
	Failed               int              `json:"failed"`
	PendingNew           int              `json:"pending_new,omitzero"`
	PendingRearmed       int              `json:"pending_rearmed,omitzero"`
	PendingReplayed      int              `json:"pending_replayed,omitzero"`
	PendingPaths         int              `json:"pending_paths,omitzero"`
	ArmedPaths           int              `json:"armed_paths,omitzero"`
	ExactSources         int              `json:"exact_sources,omitzero"`
	FallbackProviders    int              `json:"fallback_providers,omitzero"`
	FallbackSources      int              `json:"fallback_sources,omitzero"`
	FilesDiscovered      int              `json:"files_discovered,omitzero"`
	FilesProcessed       int              `json:"files_processed,omitzero"`
	PruneExactScopes     int              `json:"prune_exact_scopes,omitzero"`
	PruneProviderScopes  int              `json:"prune_provider_scopes,omitzero"`
	PruneHostWideScope   bool             `json:"prune_host_wide_scope,omitzero"`
	PrunedExact          int              `json:"pruned_exact,omitzero"`
	PrunedProvider       int              `json:"pruned_provider,omitzero"`
	PrunedHostWide       int              `json:"pruned_host_wide,omitzero"`
	ErrorSuppressed      int              `json:"error_suppressed,omitzero"`
	FullReason           FullImportReason `json:"full_reason,omitempty"`
	JournalOutcome       JournalOutcome   `json:"journal_outcome,omitempty"`
	PlanningDuration     time.Duration    `json:"planning_duration,omitzero"`
	PruningDuration      time.Duration    `json:"pruning_duration,omitzero"`
	ProcessingDuration   time.Duration    `json:"processing_duration,omitzero"`
	CachePersistDuration time.Duration    `json:"cache_persist_duration,omitzero"`
	RetirementDuration   time.Duration    `json:"retirement_duration,omitzero"`
	Deferred             int              `json:"-"`
	incomplete           bool
}

func (s SyncStats) ProcessingComplete() bool {
	return !s.incomplete && s.Deferred == 0
}

type syncStatsJSON SyncStats

func (s SyncStats) MarshalJSONTo(out *jsontext.Encoder) error {
	return jsonutil.MarshalDurationFields(out, syncStatsJSON(s))
}

func (s *SyncStats) UnmarshalJSONFrom(in *jsontext.Decoder) error {
	var decoded syncStatsJSON
	if err := jsonutil.UnmarshalDurationFields(in, &decoded); err != nil {
		return err
	}
	*s = SyncStats(decoded)
	return nil
}

// CodexHomeRoots names the advertised transcript roots for one native home.
type CodexHomeRoots struct {
	Sessions         string `json:"sessions,omitempty"`
	ArchivedSessions string `json:"archived_sessions,omitempty"`
}

type TargetSet struct {
	Dirs               map[parser.AgentType][]string `json:"dirs"`
	Files              map[parser.AgentType][]string `json:"files,omitempty"`
	ExtraFiles         []string                      `json:"extra_files,omitempty"`
	ProviderExtraFiles map[parser.AgentType][]string `json:"provider_extra_files,omitempty"`
	// CodexIndexFiles associates transcript roots with their home title indexes.
	// The files are transported through ProviderExtraFiles.
	CodexIndexFiles map[string][]string `json:"codex_index_files,omitempty"`
	// CodexHomeRoots names each advertised Codex home's transcript roots, so
	// a mirror can keep live and archived rollouts of one home together.
	CodexHomeRoots map[string]CodexHomeRoots `json:"codex_home_roots,omitempty"`
	ForbiddenRoots []string                  `json:"forbidden_roots,omitempty"`
	// InstallationID is the serving archive's installation identity. The
	// collector reports the host's sessions under it, so both archives name
	// the same originating machine. Older remotes omit it.
	InstallationID string `json:"installation_id,omitempty"`
	// OriginMetadataSupported reports that the remote supports serving
	// originating-machine session project identity snapshots.
	OriginMetadataSupported bool `json:"origin_metadata_supported,omitempty"`
}

// AllExtraFiles returns shared and provider-owned curated files without
// duplicates. Provider keys are sorted so archive and manifest inputs remain
// deterministic despite map iteration order.
func (t TargetSet) AllExtraFiles() []string {
	files := append([]string(nil), t.ExtraFiles...)
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		seen[file] = struct{}{}
	}
	agents := make([]string, 0, len(t.ProviderExtraFiles))
	for agent := range t.ProviderExtraFiles {
		agents = append(agents, string(agent))
	}
	sort.Strings(agents)
	for _, name := range agents {
		for _, file := range t.ProviderExtraFiles[parser.AgentType(name)] {
			if _, exists := seen[file]; exists {
				continue
			}
			seen[file] = struct{}{}
			files = append(files, file)
		}
	}
	return files
}

// HasFileScopedAgents reports whether any agent exports a curated
// file list rather than a raw directory walk.
func (t TargetSet) HasFileScopedAgents() bool {
	return len(t.Files) > 0
}

func (t TargetSet) isFileScoped(agent parser.AgentType) bool {
	_, ok := t.Files[agent]
	return ok
}

// verbatimFileScopedAgent reports whether a file-scoped agent's
// curated files are exported byte-for-byte by WriteArchive. Verbatim
// agents (RooCode, Kilo Legacy, Cursor, VS Code Copilot) can ride the
// manifest/delta path: the manifest advertises exactly the files the
// archive streams, so one changed transcript transfers alone.
// Sanitizing agents (Windsurf rewrites its state DB) must stay on the
// full-archive flow, and new file-scoped agents default to sanitized
// until added here.
func verbatimFileScopedAgent(agent parser.AgentType) bool {
	return agent == parser.AgentRooCode || agent == parser.AgentCline || agent == parser.AgentKiloLegacy ||
		agent == parser.AgentCursor || agent == parser.AgentVSCodeCopilot || agent == parser.AgentEvener || agent == parser.AgentMusePersonal
}

// snapshotFileScopedAgent reports whether a file-scoped agent's
// curated files are exported as consistent SQLite snapshots rather
// than raw bytes. Snapshot agents ride the manifest/delta path like
// verbatim agents; the manifest advertises the snapshot's logical
// identity instead of the raw file's.
func snapshotFileScopedAgent(agent parser.AgentType) bool {
	return agent == parser.AgentZed
}

// emptyFileScopeAgent reports whether an agent's root stays
// advertised with an explicitly empty curated file list when
// discovery finds no sessions. Retaining the empty scope keeps a
// stale client request authorized after the last session is deleted,
// so the manifest can go empty and the client mirror evicts the
// remaining copies instead of failing the sync. Agents without this
// trait drop the root entirely when nothing is discovered.
func emptyFileScopeAgent(agent parser.AgentType) bool {
	return agent == parser.AgentCursor || agent == parser.AgentVSCodeCopilot || agent == parser.AgentEvener || agent == parser.AgentMusePersonal || agent == parser.AgentCline
}

// HasSanitizedFileScopedAgents reports whether any agent's export is
// file-scoped and transformed relative to the on-disk tree, which the
// manifest/delta path cannot model.
func (t TargetSet) HasSanitizedFileScopedAgents() bool {
	for agent := range t.Files {
		if !verbatimFileScopedAgent(agent) && !snapshotFileScopedAgent(agent) {
			return true
		}
	}
	return false
}

// IsEmpty reports whether the set names no sync targets at all.
func (t TargetSet) IsEmpty() bool {
	return len(t.Dirs) == 0 && len(t.Files) == 0 && len(t.ExtraFiles) == 0 &&
		len(t.ProviderExtraFiles) == 0
}

// SplitFileScoped partitions the set into the targets the
// manifest/delta path can model and the sanitized file-scoped agents
// (Windsurf) whose exports differ from the on-disk tree. The
// dir-scoped half — including verbatim file-scoped agents like
// RooCode, whose curated files the manifest advertises directly —
// syncs incrementally via the mirror delta; the sanitized half is
// fetched as a separate small full archive every sync.
func (t TargetSet) SplitFileScoped() (dirScoped, fileScoped TargetSet) {
	dirScoped.ForbiddenRoots = append([]string(nil), t.ForbiddenRoots...)
	fileScoped.ForbiddenRoots = append([]string(nil), t.ForbiddenRoots...)
	for agent, dirs := range t.Dirs {
		if t.isFileScoped(agent) &&
			!verbatimFileScopedAgent(agent) && !snapshotFileScopedAgent(agent) {
			if fileScoped.Dirs == nil {
				fileScoped.Dirs = make(map[parser.AgentType][]string)
			}
			fileScoped.Dirs[agent] = dirs
			continue
		}
		if dirScoped.Dirs == nil {
			dirScoped.Dirs = make(map[parser.AgentType][]string)
		}
		dirScoped.Dirs[agent] = dirs
	}
	for agent, files := range t.Files {
		target := &fileScoped
		if verbatimFileScopedAgent(agent) || snapshotFileScopedAgent(agent) {
			target = &dirScoped
		}
		if target.Files == nil {
			target.Files = make(map[parser.AgentType][]string)
		}
		target.Files[agent] = files
	}
	dirScoped.ExtraFiles = t.ExtraFiles
	copyCodexTargetMetadata(&dirScoped, t)
	for agent, files := range t.ProviderExtraFiles {
		target := &dirScoped
		if t.isFileScoped(agent) &&
			!verbatimFileScopedAgent(agent) && !snapshotFileScopedAgent(agent) {
			target = &fileScoped
		}
		if target.ProviderExtraFiles == nil {
			target.ProviderExtraFiles = make(map[parser.AgentType][]string)
		}
		target.ProviderExtraFiles[agent] = files
	}
	return dirScoped, fileScoped
}

func copyCodexTargetMetadata(dst *TargetSet, src TargetSet) {
	dst.CodexIndexFiles = src.CodexIndexFiles
	dst.CodexHomeRoots = src.CodexHomeRoots
}

// DeltaAllowedRoots returns the trusted base paths a delta-archive file
// may resolve under: every non-file-scoped agent directory, the
// verbatim file-scoped agents' curated files (exact matches only —
// their raw directory is never a prefix root, so settings and caches
// stay unreachable), plus the extra files. Sanitized file-scoped
// agents (Windsurf) contribute nothing because their raw tree is
// never delta-streamed. WriteArchiveFiles uses these roots while
// retaining the TargetSet's agent ownership information.
func (t TargetSet) DeltaAllowedRoots() []string {
	forbidden := newForbiddenRootMatcher(t.ForbiddenRoots)
	roots := make([]string, 0, len(t.Dirs)+len(t.Files)+len(t.AllExtraFiles()))
	for agent, dirs := range t.Dirs {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		if t.isFileScoped(agent) {
			continue
		}
		for _, dir := range dirs {
			if !forbidden.within(dir) {
				roots = append(roots, dir)
			}
		}
	}
	for agent, files := range t.Files {
		if parser.RemoteSyncExcludedAgent(agent) {
			continue
		}
		if verbatimFileScopedAgent(agent) || snapshotFileScopedAgent(agent) {
			for _, file := range files {
				if !forbidden.within(file) {
					roots = append(roots, file)
				}
			}
		}
	}
	for _, file := range t.AllExtraFiles() {
		if !forbidden.within(file) {
			roots = append(roots, file)
		}
	}
	return roots
}

// ArchiveRequest is the archive endpoint's request body. DeltaFiles,
// when present, selects delta mode: only the named files are streamed
// (validated by SelectAllowedFiles). Old servers ignore the unknown
// field and return the full tree, which is why clients only send
// DeltaFiles after a successful manifest probe.
type ArchiveRequest struct {
	TargetSet
	DeltaFiles []string `json:"delta_files,omitempty"`
	// DeltaAppends offers, for delta files the mirror already holds, the
	// mirror copy's length and a hash of its last bytes. A server whose copy
	// grew past that length with the same bytes before it sends only the
	// new bytes. Each path must also appear in DeltaFiles. Old servers
	// ignore the field and send whole files.
	DeltaAppends []DeltaAppend `json:"delta_appends,omitempty"`
}

// DeltaAppend describes the mirror copy of one delta file.
type DeltaAppend struct {
	Path string `json:"path"`
	// Offset is the mirror copy's length in bytes.
	Offset int64 `json:"offset"`
	// TailSHA256 is the hex SHA-256 of the copy's last bytes before
	// Offset, at most appendTailBytes of them.
	TailSHA256 string `json:"tail_sha256"`
}

func (r ArchiveRequest) MarshalJSON() ([]byte, error) {
	out := make(map[string]any)
	if r.Dirs != nil {
		out["dirs"] = r.Dirs
	}
	if r.Files != nil {
		out["files"] = r.Files
	}
	if len(r.ExtraFiles) > 0 {
		out["extra_files"] = r.ExtraFiles
	}
	if len(r.ProviderExtraFiles) > 0 {
		out["provider_extra_files"] = r.ProviderExtraFiles
	}
	marshalCodexTargetMetadata(out, r.TargetSet)
	if len(r.ForbiddenRoots) > 0 {
		out["forbidden_roots"] = r.ForbiddenRoots
	}
	if r.DeltaFiles != nil {
		out["delta_files"] = r.DeltaFiles
	}
	if len(r.DeltaAppends) > 0 {
		out["delta_appends"] = r.DeltaAppends
	}
	return json.Marshal(out)
}

func marshalCodexTargetMetadata(out map[string]any, targets TargetSet) {
	if len(targets.CodexIndexFiles) > 0 {
		out["codex_index_files"] = targets.CodexIndexFiles
	}
	if len(targets.CodexHomeRoots) > 0 {
		out["codex_home_roots"] = targets.CodexHomeRoots
	}
}

type archiveRequestWire struct {
	Dirs               map[parser.AgentType][]string `json:"dirs"`
	Files              jsontext.Value                `json:"files"`
	ExtraFiles         []string                      `json:"extra_files"`
	ProviderExtraFiles map[parser.AgentType][]string `json:"provider_extra_files"`
	CodexIndexFiles    map[string][]string           `json:"codex_index_files"`
	CodexHomeRoots     map[string]CodexHomeRoots     `json:"codex_home_roots"`
	ForbiddenRoots     []string                      `json:"forbidden_roots"`
	DeltaFiles         []string                      `json:"delta_files"`
	DeltaAppends       []DeltaAppend                 `json:"delta_appends"`
}

func (r *ArchiveRequest) UnmarshalJSON(data []byte) error {
	var raw archiveRequestWire
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.TargetSet = TargetSet{
		Dirs:               raw.Dirs,
		ExtraFiles:         raw.ExtraFiles,
		ProviderExtraFiles: raw.ProviderExtraFiles,
		CodexIndexFiles:    raw.CodexIndexFiles,
		CodexHomeRoots:     raw.CodexHomeRoots,
		ForbiddenRoots:     raw.ForbiddenRoots,
	}
	r.DeltaFiles = raw.DeltaFiles
	r.DeltaAppends = raw.DeltaAppends
	if len(raw.Files) == 0 {
		return nil
	}
	files := bytes.TrimSpace(raw.Files)
	if bytes.Equal(files, []byte("null")) {
		return nil
	}
	switch files[0] {
	case '{':
		return json.Unmarshal(files, &r.Files)
	case '[':
		if raw.DeltaFiles != nil {
			return errors.New("archive request cannot use both files delta list and delta_files")
		}
		return json.Unmarshal(files, &r.DeltaFiles)
	default:
		return errors.New("archive request files must be an object or array")
	}
}

type Importer struct {
	Host                     string
	Full                     bool
	ForceFullParseAfterCache bool
	RequireComplete          bool
	DB                       *db.DB
	BlockedResultCategories  []string
	Progress                 syncpkg.ProgressFunc
	Targets                  TargetSet
	Root                     string
	OriginMetadata           syncpkg.OriginMetadataProvider
	// Only HTTP preparation establishes complete export coverage. Full and
	// RequireComplete control parsing, not which source files were transferred.
	completeSourceMirror      bool
	replaceRemoteSkippedFiles func(context.Context, string, map[string]int64) error
	applyRemoteSkippedChanges func(context.Context, string, []string, map[string]int64) error
	saveSkipCache             func(*db.DB, *syncpkg.Engine, remotePathMap) error
}
