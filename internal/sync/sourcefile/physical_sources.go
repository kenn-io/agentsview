package sourcefile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/alma"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/octop"
	"go.kenn.io/agentsview/internal/parser/omnigent"
	"go.kenn.io/agentsview/internal/parser/zcode"
	"go.kenn.io/agentsview/internal/pathutil"
)

func (fp *Processor) MachineForPath(agent parser.AgentType, path string) string {
	if machine, ok := fp.configuredMachineForPath(agent, path); ok {
		return machine
	}
	return fp.Writer.Machine
}

func (fp *Processor) configuredMachineForPath(
	agent parser.AgentType, path string,
) (string, bool) {
	path, err := pathutil.LocalComparisonKey(path)
	if err != nil {
		return "", false
	}
	bestRoot := ""
	machine := ""
	for root, candidate := range fp.Writer.Sources().SourceMachines[agent] {
		cleanRoot, err := pathutil.LocalComparisonKey(root)
		if err != nil {
			continue
		}
		if !PathWithinRoot(path, cleanRoot) || len(cleanRoot) <= len(bestRoot) {
			continue
		}
		bestRoot = cleanRoot
		machine = candidate
	}
	return machine, bestRoot != ""
}

func (fp *Processor) MachineForFile(file parser.DiscoveredFile) string {
	if file.Machine != "" {
		return file.Machine
	}
	return fp.MachineForPath(file.Agent, file.Path)
}

func (fp *Processor) MachineForProviderSource(
	agent parser.AgentType, source parser.SourceRef, fallbackPath string,
) string {
	if source.ConfiguredRoot != "" {
		return fp.MachineForPath(agent, source.ConfiguredRoot)
	}
	return fp.MachineForPath(agent, fallbackPath)
}

func PathWithinRoot(path, root string) bool {
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func StoredSourceDBHintScopes(
	scopes []parser.StoredSourceHintScope,
) []db.StoredSourcePathHintScope {
	out := make([]db.StoredSourcePathHintScope, 0, len(scopes))
	for _, scope := range scopes {
		out = append(out, db.StoredSourcePathHintScope{
			Path: scope.Path, IncludeVirtualMembers: scope.IncludeVirtualMembers,
		})
	}
	return out
}

func ProviderDiscoveredPath(source parser.SourceRef) string {
	for _, path := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		if path != "" {
			return path
		}
	}
	return ""
}

func ProviderVirtualSourceContainerExists(path string) bool {
	container := ValidatedProviderSourceStatPath(path)
	return container != path && parser.IsRegularFile(container)
}

// providerPersistentSharedContainerSource reports whether source addresses a
// whole shared-database container whose archive rows are all virtual members:
// Omnigent's chat.db, Cursor IDE's state.vscdb, Octop's octop.db, or Alma's
// chat_threads.db. Such containers have no stored row under their own physical
// path, so skip-cache identity carries the container hash and parser data
// version instead of a stored-row check, and container parses are cached only
// after their member writes commit.
func providerPersistentSharedContainerSource(source parser.SourceRef) bool {
	return omnigent.IsOmnigentContainerSource(source) ||
		cursor.IsCursorIDEContainerSource(source) ||
		octop.IsContainerSource(source) ||
		alma.IsContainerSource(source)
}

func ProviderDeletedPhysicalSQLiteSource(
	agent parser.AgentType, path string,
) bool {
	switch agent {
	case parser.AgentZed:
		return filepath.Base(path) == "threads.db"
	case parser.AgentZCode:
		return filepath.Base(path) == zcode.ZCodeDBName
	case parser.AgentGoose:
		return filepath.Base(path) == parser.GooseDBName
	case parser.AgentShelley:
		return filepath.Base(path) == ShelleyDBFile
	default:
		return false
	}
}

// IsUnder checks whether path is strictly inside dir after
// cleaning both paths. Returns the relative path on success.
func IsUnder(dir, path string) (string, bool) {
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return "", false
	}
	sep := string(filepath.Separator)
	if rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+sep) {
		return "", false
	}
	return rel, true
}

// ShelleyDBFile is the shared Shelley conversation database basename. Zed and
// Shelley are provider-authoritative, so their changed-path classification and
// parse run through the provider facade; this constant remains for the
// provider-neutral physical-DB deletion and skip-cache checks in the engine.
const ShelleyDBFile = "shelley.db"

func IsOpenCodeFormatAgent(agent parser.AgentType) bool {
	switch agent {
	case parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate:
		return true
	default:
		return false
	}
}

// ValidatedProviderSourceStatPath resolves synthetic member syntax only after
// an exact physical-path check failed. Callers use it exclusively for paths
// emitted or reconstructed by a provider, which supplies the validation that a
// provider-neutral '#' split cannot establish on its own.
func ValidatedProviderSourceStatPath(value string) string {
	if _, err := os.Lstat(value); err == nil || !os.IsNotExist(err) {
		return value
	}
	if container, _, virtual := parser.ParseVirtualSourcePath(value); virtual {
		return container
	}
	return value
}

func (fp *Processor) ProviderSourceForDiscoveredFile(
	ctx context.Context,
	provider parser.Provider,
	file parser.DiscoveredFile,
) (parser.SourceRef, bool, error) {
	if file.ProviderSource != nil {
		source := *file.ProviderSource
		if source.Provider != file.Agent {
			return parser.SourceRef{}, false, fmt.Errorf(
				"provider source mismatch for %s: %s",
				file.Agent,
				source.Provider,
			)
		}
		return source, true, nil
	}

	return provider.FindSource(ctx, parser.FindSourceRequest{
		StoredFilePath:     file.Path,
		FingerprintKey:     file.Path,
		RequireFreshSource: !fp.ForceParseRequested(file),
	})
}

// discardStaleSQLiteProviderSource removes discovery-carried metadata when
// the container pass no longer holds a live capture: the pass failed its
// recapture, or the container changed after it. The recheck stats the live
// container, so a write landing between the post-discovery recapture and
// this worker cannot leave a stale full-digest source whose pre-change
// child digest matches the archived fingerprint and skips the changed
// session. The provider must resolve the current source before any
// freshness gate can inspect its fingerprint.
func (fp *Processor) discardStaleSQLiteProviderSource(file *parser.DiscoveredFile) {
	if file == nil || file.ProviderSource == nil {
		return
	}
	dbPath, _, ok := SqliteContainerSourceForFile(*file)
	if !ok {
		return
	}
	fp.ContainerMu.Lock()
	passActive := fp.ContainerPass != nil
	fp.ContainerMu.Unlock()
	if passActive && !fp.SqliteContainerPassCaptureStillCurrent(dbPath) {
		file.ProviderSource = nil
	}
}

// discardFailedSQLiteProviderSource drops carried metadata for a container
// the pass has recorded as failed, under the container lock, without a
// fresh stat. It backs the stat-based recheck above for consumers that run
// after it: the failure may be recorded by any worker at any point in the
// pass, and carried digests must not outlive it.
func (fp *Processor) discardFailedSQLiteProviderSource(file *parser.DiscoveredFile) {
	if file == nil || file.ProviderSource == nil {
		return
	}
	dbPath, _, ok := SqliteContainerSourceForFile(*file)
	if !ok {
		return
	}
	fp.ContainerMu.Lock()
	failed := fp.ContainerPass != nil && fp.ContainerPass.Failed[dbPath]
	fp.ContainerMu.Unlock()
	if failed {
		file.ProviderSource = nil
	}
}

// KiroSQLiteDBName is the filename of the current-store Kiro SQLite DB.
const KiroSQLiteDBName = "data.sqlite3"

// ParseKiroSQLiteVirtualPath splits a virtual Kiro SQLite source path back
// into its database path and raw session ID using the provider-neutral
// virtual-source-path resolver.
func ParseKiroSQLiteVirtualPath(path string) (string, string, bool) {
	return parser.ParseVirtualSourcePathForBase(path, KiroSQLiteDBName)
}

func (fp *Processor) LstatSource(path string) (os.FileInfo, error) {
	if fp.Lstat != nil {
		return fp.Lstat(path)
	}
	return os.Lstat(path)
}
