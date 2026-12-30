package sync

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// captureSQLiteContainerStates snapshots every configured OpenCode-family
// SQLite container's state. It must run BEFORE discovery lists any session
// rows: promotion may only trust a state that is at least as old as the
// discovered session set, otherwise a session written between the listing
// and a later capture would be promoted away and gate-skipped without ever
// being parsed. Failed captures retain their path with zero state to revoke authority.
func (e *Engine) captureSQLiteContainerStates(
	changedPaths []string,
) map[string]parser.SQLiteContainerState {
	if e.writer.ForceParse {
		return nil
	}
	states := make(map[string]parser.SQLiteContainerState)
	if len(changedPaths) == 0 {
		for _, agent := range sourcefile.OpenCodeFamilySQLiteAgents {
			captureAgentSQLiteContainerStates(agent, e.writer.Sources().AgentDirs[agent], nil, states)
		}
		return states
	}
	for _, rawPath := range changedPaths {
		path := filepath.Clean(rawPath)
		if container := sourcefile.SqliteContainerPathForResultPath(path); container != "" {
			path = container
		}
		for _, agent := range sourcefile.OpenCodeFamilySQLiteAgents {
			for _, dir := range e.writer.Sources().AgentDirs[agent] {
				if dir == "" || strings.HasPrefix(dir, "s3://") {
					continue
				}
				sourcefile.AddSQLiteContainerState(
					states, sourcefile.OpenCodeContainerPathForEvent(agent, dir, path),
				)
			}
		}
	}
	return states
}

// capturePlannedSQLiteContainerStates scopes the pre-discovery capture to
// what the resolved reconciliation plans can discover. A pass whose plans
// name no OpenCode-family provider streams no shared containers, so probing
// every configured container there would repeat once per provider group in a
// grouped poll; an in-family plan probes only its own containers that
// overlap its scopes' traversal roots, keeping capture work bounded by the
// batch rather than the agent's full configuration. A full-coverage pass
// still captures every configured container.
func (e *Engine) capturePlannedSQLiteContainerStates(
	plans []providerReconciliationPlan, fullCoverage bool,
) map[string]parser.SQLiteContainerState {
	if fullCoverage {
		return e.captureSQLiteContainerStates(nil)
	}
	if e.writer.ForceParse {
		return nil
	}
	states := make(map[string]parser.SQLiteContainerState)
	for _, plan := range plans {
		if plan.err != nil ||
			!slices.Contains(sourcefile.OpenCodeFamilySQLiteAgents, plan.agent) {
			continue
		}
		var roots []string
		for _, scope := range plan.plan.Scopes {
			roots = append(roots, scope.TraversalRoots...)
		}
		if len(roots) == 0 {
			continue
		}
		captureAgentSQLiteContainerStates(plan.agent, e.writer.Sources().AgentDirs[plan.agent], roots, states)
	}
	return states
}

// captureAgentSQLiteContainerStates captures one agent's containers. Non-nil
// roots restrict the capture to configured dirs overlapping them; nil roots
// capture every configured dir (full and changed-path passes).
func captureAgentSQLiteContainerStates(
	agent parser.AgentType,
	dirs, roots []string,
	states map[string]parser.SQLiteContainerState,
) {
	for _, dir := range dirs {
		if dir == "" || strings.HasPrefix(dir, "s3://") {
			continue
		}
		if !containerDirOverlapsRoots(dir, roots) {
			continue
		}
		src := sourcefile.ResolveOpenCodeFormatSource(agent, filepath.Clean(dir))
		for _, dbPath := range src.DBPaths {
			sourcefile.AddSQLiteContainerState(states, dbPath)
		}
	}
}

// containerDirOverlapsRoots mirrors logicalRootsForAgentWatchRoots's
// bidirectional overlap so the capture covers exactly the configured dirs a
// scoped pass can expand into: a dir is capturable when it is the same path
// as, an ancestor of, or a descendant of any reconciliation root. Empty
// roots match everything.
func containerDirOverlapsRoots(dir string, roots []string) bool {
	if len(roots) == 0 {
		return true
	}
	cleanedDir := cleanRootPath(dir)
	return slices.ContainsFunc(roots, func(root string) bool {
		cleanedRoot := cleanRootPath(root)
		return samePathOrDescendant(cleanedRoot, cleanedDir) ||
			samePathOrDescendant(cleanedDir, cleanedRoot)
	})
}

// filterQuickSyncFiles applies the quick-sync mtime cutoff, exempting the
// sessions of containers whose verification is due or authority was revoked. A lapsed
// container's due pass already paid the full digest listing, and the stamp
// can only refresh when every discovered session completes; filtering its
// old-composite sessions would discard the listing's findings and leave the
// container due again on every subsequent quick sync. Unchanged complete
// fingerprints count as finished before workers run; unresolved members retry.
func (e *Engine) filterQuickSyncFiles(
	ctx context.Context,
	files []parser.DiscoveredFile,
	cutoff time.Time,
) []parser.DiscoveredFile {
	due := e.files.LapsedDigestVerificationContainers(files)
	if len(due) == 0 {
		return e.filterFilesByMtime(ctx, files, cutoff)
	}

	kept := make([]parser.DiscoveredFile, 0, len(files))
	filterable := make([]parser.DiscoveredFile, 0, len(files))
	type dueMember struct {
		file      parser.DiscoveredFile
		container string
	}
	var candidates []dueMember
	for _, f := range files {
		path, _, ok := sourcefile.SqliteContainerSourceForFile(f)
		if ok && due[path] {
			candidates = append(candidates, dueMember{file: f, container: path})
		} else {
			filterable = append(filterable, f)
		}
	}
	slices.SortFunc(candidates, func(a, b dueMember) int {
		if c := strings.Compare(a.container, b.container); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.file.Agent), string(b.file.Agent)); c != 0 {
			return c
		}
		return strings.Compare(a.file.Path, b.file.Path)
	})
	var container string
	var agent parser.AgentType
	var cursor *sourceset.StoredMemberFreshnessCursor
	var pageFailed bool
	for _, candidate := range candidates {
		f, dbPath := candidate.file, candidate.container
		if cursor == nil || container != dbPath || agent != f.Agent {
			agent, container, pageFailed = f.Agent, dbPath, false
			cursor = opencode.NewStoredMemberFreshnessCursor(e.files.StoredMemberFreshnessPager(dbPath, e.writer.IDPrefix+string(f.Agent)+":", func(row sourcedb.VirtualContainerMemberFreshness) (int64, bool) {
				return row.MTimeNS, row.Agent == string(f.Agent) && sourcefile.ProviderSourceMetadataFresh(row)
			}))
		}
		var row parser.StoredMemberFreshness
		var found bool
		if !pageFailed {
			var err error
			row, found, err = cursor.Lookup(ctx, f.Path)
			if err != nil {
				pageFailed = true
				log.Printf("quick sync: reading stored %s freshness for %s: %v; workers check its remaining members", agent, dbPath, err)
			}
		}
		if found && !pageFailed && f.ProviderSource != nil &&
			!e.files.ForceParseRequested(f) && e.writer.PathRewriter == nil && e.files.SqliteContainerPassCaptureValid(dbPath) {
			fingerprint, complete := opencode.OpenCodeCompositeFingerprint(*f.ProviderSource)
			if row.Suppressed || (complete && fingerprint.MTimeNS != 0 && sourcefile.ProviderFingerprintMatchesStored(f.Agent, fingerprint, 0, row.CoveredThroughNS, row.FingerprintHash, true)) {
				e.files.NoteSQLiteContainerResult(f.Path, true)
				continue
			}
		}
		kept = append(kept, f)
	}

	return append(kept, e.filterFilesByMtime(ctx, filterable, cutoff)...)
}
