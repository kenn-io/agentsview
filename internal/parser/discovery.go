package parser

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/tidwall/gjson"
)

const codexUUIDPattern = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-` +
	`[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`

// uuidRe matches the session key that ends a rollout filename stem: the thread
// UUID, or <thread>_<rollout> for a file Codex thread/revert wrote.
var uuidRe = regexp.MustCompile(
	`^rollout-.*-(` + codexUUIDPattern + `(?:_` + codexUUIDPattern + `)?)$`,
)

var codexRevertPageKeyRe = regexp.MustCompile(
	`^(` + codexUUIDPattern + `)_` + codexUUIDPattern + `$`,
)

const (
	copilotStateDir = "session-state"
	geminiChatsDir  = "chats"
)

// isDirOrSymlink reports whether the entry is a directory or a
// symlink that resolves to a directory. parentDir is needed to
// build the full path for symlink resolution.
func isDirOrSymlink(
	entry os.DirEntry, parentDir string,
) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false
	}
	fi, err := os.Stat(
		filepath.Join(parentDir, entry.Name()),
	)
	if err != nil || fi == nil {
		return false
	}
	return fi.IsDir()
}

// DiscoveredFile holds a discovered session file.
type DiscoveredFile struct {
	Path        string
	Project     string    // pre-extracted project name
	Agent       AgentType // which agent this file belongs to
	Machine     string    // source machine override; empty = engine default
	SourceSize  int64     // source object size for s3:// sources
	SourceMtime int64     // source object mtime for s3:// sources, UnixNano
	// TranscriptSize and TranscriptMtime retain the primary JSONL object's
	// metadata when SourceSize and SourceMtime include persisted-result sidecars.
	TranscriptSize  int64
	TranscriptMtime int64
	// SourceFingerprint is a durable object fingerprint for s3:// sources.
	SourceFingerprint string
	ForceParse        bool // caller requires freshness bypass
	// ForceFullParse also disables append-only processing so a materialized
	// replacement cannot be mistaken for bytes appended to the stored source.
	// A durable skip-cache entry may suppress it after a previous attempt.
	ForceFullParse  bool
	ProviderSource  *SourceRef // provider-owned source identity, when known
	ProviderProcess bool       // true when this caller may parse via ProviderSource
}

// OpenCodeSourceMode identifies the usable OpenCode storage
// backend found under an OPENCODE_DIR root.
type OpenCodeSourceMode string

const (
	OpenCodeSourceNone    OpenCodeSourceMode = ""
	OpenCodeSourceStorage OpenCodeSourceMode = "storage"
	OpenCodeSourceSQLite  OpenCodeSourceMode = "sqlite"
)

// OpenCodeSource describes the resolved storage backend for an
// OpenCode root.
type OpenCodeSource struct {
	Mode        OpenCodeSourceMode
	Root        string
	SessionRoot string
	DBPath      string
	DBPaths     []string
}

func (f openCodeFormat) matchesDBName(name string) bool {
	if name == f.dbName ||
		runtime.GOOS == "windows" && strings.EqualFold(name, f.dbName) {
		return true
	}
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	if f.agent != AgentOpenCode || !strings.HasPrefix(name, "opencode-") ||
		!strings.HasSuffix(name, ".db") {
		return false
	}
	channel := strings.TrimSuffix(strings.TrimPrefix(name, "opencode-"), ".db")
	return channel != "" && strings.IndexFunc(channel, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) &&
			r != '.' && r != '_' && r != '-'
	}) == -1
}

func (f openCodeFormat) dbPaths(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var canonical string
	var channels []string
	for _, entry := range entries {
		if entry.IsDir() || !f.matchesDBName(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if reconciliationScopeSamePath(entry.Name(), f.dbName) {
			canonical = path
		} else {
			channels = append(channels, path)
		}
	}
	if canonical != "" {
		return append([]string{canonical}, channels...)
	}
	return channels
}

// openCodeFormat parameterizes the shared OpenCode storage format by
// the per-agent SQLite filename, the storage/<sessionSubdir> that holds
// session JSON, and the agent label stamped on discovered sessions.
// Kilo is a fork of OpenCode with an identical on-disk layout; MiMoCode
// is a fork that stores sessions under storage/session_diff and a
// mimocode.db SQLite fallback. All share one implementation and differ
// only in these values.
type openCodeFormat struct {
	agent         AgentType
	dbName        string
	sessionSubdir string
}

var (
	openCodeFmt = openCodeFormat{
		agent: AgentOpenCode, dbName: "opencode.db", sessionSubdir: "session",
	}
	kiloFmt = openCodeFormat{
		agent: AgentKilo, dbName: "kilo.db", sessionSubdir: "session",
	}
	mimoFmt = openCodeFormat{
		agent: AgentMiMoCode, dbName: "mimocode.db",
		sessionSubdir: "session_diff",
	}
	icodemateFmt = openCodeFormat{
		agent: AgentIcodemate, dbName: "icodemate.db",
		sessionSubdir: "session_diff",
	}
)

func resolveOpenCodeFormatSource(
	f openCodeFormat, root string,
) OpenCodeSource {
	if root == "" {
		return OpenCodeSource{}
	}

	sessionRoot := filepath.Join(root, "storage", f.sessionSubdir)
	dbPaths := f.dbPaths(root)
	dbPath := ""
	if len(dbPaths) > 0 {
		dbPath = dbPaths[0]
	}
	if info, err := os.Stat(sessionRoot); err == nil && info.IsDir() {
		return OpenCodeSource{
			Mode:        OpenCodeSourceStorage,
			Root:        root,
			SessionRoot: sessionRoot,
			DBPath:      dbPath,
			DBPaths:     dbPaths,
		}
	} else if err != nil && !os.IsNotExist(err) {
		storageRoot := filepath.Join(root, "storage")
		if info, serr := os.Stat(storageRoot); serr == nil && info.IsDir() {
			return OpenCodeSource{
				Mode:        OpenCodeSourceStorage,
				Root:        root,
				SessionRoot: sessionRoot,
				DBPath:      dbPath,
				DBPaths:     dbPaths,
			}
		}
	}

	if dbPath != "" {
		return OpenCodeSource{
			Mode:    OpenCodeSourceSQLite,
			Root:    root,
			DBPath:  dbPath,
			DBPaths: dbPaths,
		}
	}

	return OpenCodeSource{Root: root}
}

func discoverOpenCodeFormatSessions(
	f openCodeFormat, root string,
) []DiscoveredFile {
	src := resolveOpenCodeFormatSource(f, root)
	if src.Mode != OpenCodeSourceStorage {
		return nil
	}

	var files []DiscoveredFile
	entries, err := os.ReadDir(src.SessionRoot)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !isDirOrSymlink(entry, src.SessionRoot) {
			continue
		}
		projectDir := filepath.Join(src.SessionRoot, entry.Name())
		sessionEntries, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, sessionEntry := range sessionEntries {
			if sessionEntry.IsDir() ||
				!strings.HasSuffix(sessionEntry.Name(), ".json") {
				continue
			}
			path := filepath.Join(projectDir, sessionEntry.Name())
			files = append(files, DiscoveredFile{
				Path:    path,
				Project: openCodeSessionProject(path),
				Agent:   f.agent,
			})
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

func findOpenCodeFormatSourceFile(ctx context.Context,
	f openCodeFormat, root, sessionID string,
) string {
	if !IsValidSessionID(sessionID) {
		return ""
	}

	src := resolveOpenCodeFormatSource(f, root)
	switch src.Mode {
	case OpenCodeSourceStorage:
		if entries, err := os.ReadDir(src.SessionRoot); err == nil {
			for _, entry := range entries {
				if !isDirOrSymlink(entry, src.SessionRoot) {
					continue
				}
				path := filepath.Join(
					src.SessionRoot, entry.Name(),
					sessionID+".json",
				)
				if info, err := os.Stat(path); err == nil &&
					!info.IsDir() {
					return path
				}
			}
		}
		for _, dbPath := range src.DBPaths {
			if OpenCodeSQLiteSessionExists(ctx, dbPath, sessionID) {
				return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
			}
		}
		return ""
	case OpenCodeSourceSQLite:
		for _, dbPath := range src.DBPaths {
			if OpenCodeSQLiteSessionExists(ctx, dbPath, sessionID) {
				return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
			}
		}
		return ""
	default:
		return ""
	}
}

func openCodeFormatStorageSessionIDs(
	f openCodeFormat, root string,
) map[string]struct{} {
	ids := make(map[string]struct{})
	src := resolveOpenCodeFormatSource(f, root)
	if src.Mode != OpenCodeSourceStorage {
		return ids
	}
	entries, err := os.ReadDir(src.SessionRoot)
	if err != nil {
		return ids
	}
	for _, entry := range entries {
		if !isDirOrSymlink(entry, src.SessionRoot) {
			continue
		}
		projectDir := filepath.Join(src.SessionRoot, entry.Name())
		sessionEntries, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, sessionEntry := range sessionEntries {
			name := sessionEntry.Name()
			if sessionEntry.IsDir() ||
				!strings.HasSuffix(name, ".json") {
				continue
			}
			id := strings.TrimSuffix(name, ".json")
			if id == "" {
				continue
			}
			ids[id] = struct{}{}
		}
	}
	return ids
}

func resolveOpenCodeFormatWatchRoots(
	f openCodeFormat, root string,
) []string {
	if root == "" {
		return nil
	}
	src := resolveOpenCodeFormatSource(f, root)
	switch src.Mode {
	case OpenCodeSourceStorage:
		if len(src.DBPaths) > 0 {
			return []string{root}
		}
		return []string{filepath.Join(root, "storage")}
	case OpenCodeSourceSQLite:
		return []string{root}
	case OpenCodeSourceNone:
		// Watch the logical root before the provider creates its storage.
	}
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		return []string{root}
	}
	// Keep a deterministic logical root even before the provider is installed.
	// Lifecycle-aware watcher backends can cover its creation from a bounded
	// ancestor and avoid permanent archive-scale polling of absent defaults.
	return []string{root}
}

func parseOpenCodeFormatVirtualPath(
	dbName, sourcePath string,
) (dbPath, sessionID string, ok bool) {
	idx := strings.LastIndex(sourcePath, "#")
	if idx <= 0 || idx >= len(sourcePath)-1 {
		return "", "", false
	}
	dbPath = sourcePath[:idx]
	sessionID = sourcePath[idx+1:]
	name := filepath.Base(dbPath)
	if name != dbName &&
		(dbName != openCodeFmt.dbName || !openCodeFmt.matchesDBName(name)) {
		return "", "", false
	}
	return dbPath, sessionID, true
}

// ResolveOpenCodeSource detects whether an OpenCode root is using
// file-backed storage or legacy SQLite storage.
func ResolveOpenCodeSource(root string) OpenCodeSource {
	return resolveOpenCodeFormatSource(openCodeFmt, root)
}

// ResolveOpenCodeWatchRoots returns the directories that should be
// watched for live OpenCode updates under a configured root. Pure
// storage mode targets the storage/ subtree so fsnotify does not
// recurse over unrelated opencode state (binaries, logs, caches),
// while still covering the session/message/part subdirs — including
// ones that OpenCode creates lazily after the watcher starts, since
// the watcher auto-adds new subdirectories on Create events. Hybrid
// storage+SQLite roots and pure SQLite mode watch the root so DB/WAL
// updates are observed too.
func ResolveOpenCodeWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(openCodeFmt, root)
}

func OpenCodeSQLiteVirtualPath(
	dbPath, sessionID string,
) string {
	return dbPath + "#" + sessionID
}

func ParseOpenCodeSQLiteVirtualPath(path string) (string, string, bool) {
	return parseOpenCodeFormatVirtualPath(openCodeFmt.dbName, path)
}

func openCodeSessionProject(path string) string {
	data, err := os.ReadFile(path)
	if err == nil {
		cwd := gjson.GetBytes(data, "directory").Str
		if resolved, resolveErr := resolveOpenCodeStorageWorktree(path, cwd); resolveErr == nil {
			if project := ExtractProjectFromCwd(resolved); project != "" {
				return project
			}
		}
	}

	if project := NormalizeName(filepath.Base(filepath.Dir(path))); project != "" {
		return project
	}
	return "unknown"
}

// ResolveKiloSource detects whether a Kilo root is using file-backed
// storage or legacy SQLite storage.
func ResolveKiloSource(root string) OpenCodeSource {
	return resolveOpenCodeFormatSource(kiloFmt, root)
}

func ResolveKiloWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(kiloFmt, root)
}

func KiloSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}

// ResolveIcodemateSource detects whether an Icodemate root is using
// file-backed storage or legacy SQLite storage.
func ResolveIcodemateSource(root string) OpenCodeSource {
	return resolveOpenCodeFormatSource(icodemateFmt, root)
}

func ResolveIcodemateWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(icodemateFmt, root)
}

func IcodemateSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}

func ParseIcodemateSQLiteVirtualPath(
	sourcePath string,
) (dbPath, sessionID string, ok bool) {
	return parseOpenCodeFormatVirtualPath(icodemateFmt.dbName, sourcePath)
}

// ResolveMiMoCodeSource detects whether a MiMoCode root is using
// file-backed storage (storage/session_diff) or SQLite storage.
func ResolveMiMoCodeSource(root string) OpenCodeSource {
	return resolveOpenCodeFormatSource(mimoFmt, root)
}

func ResolveMiMoCodeWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(mimoFmt, root)
}

func MiMoCodeSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}

// ResolveCodexShallowWatchRoots returns directories that should be watched
// shallowly (root only) for live Codex updates, in addition to the recursive
// watch on the configured sessions root. Codex writes title renames to
// session_index.jsonl in the parent of sessions/ and archived_sessions/, so
// that parent must be watched for renames to surface without waiting for the
// periodic sync. A shallow watch avoids recursing over unrelated Codex state
// such as logs.
func ResolveCodexShallowWatchRoots(root string) []string {
	parent := filepath.Dir(root)
	if parent == "" || parent == "." || parent == root {
		return nil
	}
	return []string{parent}
}

// ClaudeProjectSessionFiles finds all project directories under the
// Claude projects dir and returns their JSONL session files. It is the
// provider-owned enumeration body shared by the Claude provider source
// set (full-sync discovery) and the engine's duplicate-candidate
// expansion. The name carries no legacy entrypoint verb so the
// provider can call it without shimming a Discover* free function.
func ClaudeProjectSessionFiles(projectsDir string) []DiscoveredFile {
	return projectJSONLSessionFiles(projectsDir, AgentClaude, claudeS3Scanner, nil, nil)
}

// IcodemateCLIProjectSessionFiles enumerates a terminal CLI projects root in
// the same Claude-layout terms as ClaudeProjectSessionFiles, labeling every
// discovered transcript with AgentIcodemate and scanning s3:// roots against
// the icodemate provider segment (.../raw/icodemate) so machine metadata and
// source labeling match the owning agent instead of Claude's.
func IcodemateCLIProjectSessionFiles(projectsDir string) []DiscoveredFile {
	return projectJSONLSessionFiles(projectsDir, AgentIcodemate, icodemateCLIS3Scanner, nil, nil)
}

// CodeBuddyCBCProjectSessionFiles enumerates a CodeBuddy CLI / IDE 5.x
// projects root in the same Claude-layout terms as ClaudeProjectSessionFiles,
// labeling every discovered transcript with AgentCodeBuddy.
func CodeBuddyCBCProjectSessionFiles(projectsDir string) []DiscoveredFile {
	return projectJSONLSessionFiles(projectsDir, AgentCodeBuddy, nil, nil, nil)
}

// ProjectJSONLSessionCandidates finds only the requested Claude-layout filename
// stems. Root transcripts need one exact probe per project and ID; subagents
// still require traversal because workflow directories do not encode their ID.
func ProjectJSONLSessionCandidates(
	root string, agent AgentType, ids map[string]struct{},
) []DiscoveredFile {
	scanner := claudeS3Scanner
	if agent == AgentIcodemate {
		scanner = icodemateCLIS3Scanner
	}
	return projectJSONLSessionFiles(root, agent, scanner, ids, nil)
}

// projectJSONLSessionFiles walks one Claude-layout projects root
// (<root>/<project>/*.jsonl plus nested subagents trees) labeling each
// DiscoveredFile with the owning agent, and routes s3:// roots through the
// agent's own S3 scanner so the provider segment and agent metadata match.
// Transient read errors on individual projects are skipped: a project
// directory echoed by a concurrent watch may disappear mid-walk. When
// subagentIdx is non-nil (unfiltered local Claude discovery), each scanned
// project's regular subagent transcripts and any directory-reading errors are
// recorded so the sync pass can reuse the scan without masking incomplete
// continuation visibility.
func projectJSONLSessionFiles(
	projectsDir string,
	agent AgentType,
	scanner func() S3SessionScanner,
	wanted map[string]struct{},
	subagentIdx *ClaudeSubagentIndex,
) []DiscoveredFile {
	if strings.HasPrefix(projectsDir, "s3://") {
		if scanner == nil {
			return nil
		}
		return s3PrefixScan(projectsDir, scanner())
	}
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil
	}

	nested := wanted == nil
	for id := range wanted {
		if strings.HasPrefix(id, "agent-") {
			nested = true
			break
		}
	}
	var files []DiscoveredFile
	for _, entry := range entries {
		if !isDirOrSymlink(entry, projectsDir) {
			continue
		}

		projDir := filepath.Join(projectsDir, entry.Name())
		if wanted != nil && !nested {
			for id := range wanted {
				path := filepath.Join(projDir, id+".jsonl")
				info, err := os.Lstat(path)
				if err == nil && !info.IsDir() {
					files = append(files, DiscoveredFile{Path: path, Project: entry.Name(), Agent: agent})
				}
			}
			continue
		}
		sessionFiles, err := os.ReadDir(projDir)
		if err != nil {
			if subagentIdx != nil && wanted == nil {
				subagentIdx.recordProjectScan(projDir, claudeSubagentProjectScan{readErr: err}, nil)
			}
			continue
		}

		for _, sf := range sessionFiles {
			if sf.IsDir() {
				continue
			}
			name := sf.Name()
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			stem := strings.TrimSuffix(name, ".jsonl")
			if wanted != nil {
				if _, ok := wanted[stem]; !ok {
					continue
				}
			}
			if strings.HasPrefix(stem, "agent-") {
				continue
			}
			files = append(files, DiscoveredFile{
				Path:    filepath.Join(projDir, name),
				Project: entry.Name(),
				Agent:   agent,
			})
		}

		// Scan session directories for subagent files. Claude workflow
		// tools group subagents under nested paths such as
		// subagents/workflows/<workflow-id>/agent-<id>.jsonl, so walk the
		// whole subagents tree instead of assuming transcripts are direct
		// children of subagents/.
		recordSubagents := subagentIdx != nil && wanted == nil
		var scan claudeSubagentProjectScan
		var projSubagents []string
		for _, sf := range sessionFiles {
			if !sf.IsDir() {
				continue
			}
			parentDir := filepath.Join(projDir, sf.Name())
			subagentsDir := filepath.Join(parentDir, "subagents")
			var parentWalkErr error
			_ = filepath.WalkDir(
				subagentsDir,
				func(path string, sub os.DirEntry, err error) error {
					if err != nil {
						if recordSubagents && parentWalkErr == nil && !errors.Is(err, os.ErrNotExist) {
							parentWalkErr = err
						}
						return nil
					}
					if sub.IsDir() {
						return nil
					}
					name := sub.Name()
					if !strings.HasPrefix(name, "agent-") ||
						!strings.HasSuffix(name, ".jsonl") {
						return nil
					}
					if wanted != nil {
						if _, ok := wanted[strings.TrimSuffix(name, ".jsonl")]; !ok {
							return nil
						}
					}
					files = append(files, DiscoveredFile{
						Path:    path,
						Project: entry.Name(),
						Agent:   agent,
					})
					if recordSubagents && sub.Type().IsRegular() {
						projSubagents = append(projSubagents, path)
					}
					return nil
				},
			)
			if recordSubagents && parentWalkErr != nil {
				scan.parentErrs = append(scan.parentErrs, claudeSubagentParentErr{
					parentDir: filepath.Clean(parentDir),
					err:       parentWalkErr,
				})
			}
		}
		if recordSubagents {
			subagentIdx.recordProjectScan(projDir, scan, projSubagents)
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

// ClaudeSubagentTranscriptPaths returns candidate subagent transcripts to
// refresh before querying the Claude session stored at sessionPath, sorted by
// path. Root sessions scan their own subagents tree. A subagent scans its
// enclosing root's tree so newly written nested descendants can be linked;
// relationship traversal later limits usage aggregation to the queried
// session's descendants. An s3:// session lists the equivalent prefix and
// returns object URIs. Returns nil for a non-Claude path, a path with no such
// directory, or an empty path.
func ClaudeSubagentTranscriptPaths(sessionPath string) []string {
	if sessionPath == "" || !strings.HasSuffix(sessionPath, ".jsonl") {
		return nil
	}
	if strings.HasPrefix(sessionPath, "s3://") {
		return claudeS3SubagentTranscriptPaths(sessionPath)
	}
	stem := strings.TrimSuffix(filepath.Base(sessionPath), ".jsonl")
	if stem == "" {
		return nil
	}
	subagentsDir := filepath.Join(filepath.Dir(sessionPath), stem, "subagents")
	if strings.HasPrefix(stem, "agent-") {
		subagentsDir = claudeEnclosingSubagentsDir(sessionPath)
		if subagentsDir == "" {
			return nil
		}
	}
	cleanSessionPath := filepath.Clean(sessionPath)
	var paths []string
	_ = filepath.WalkDir(
		subagentsDir,
		func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil //nolint:nilerr // Unavailable optional subagent paths are skipped during discovery.
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "agent-") ||
				!strings.HasSuffix(name, ".jsonl") {
				return nil
			}
			if filepath.Clean(path) == cleanSessionPath {
				return nil
			}
			paths = append(paths, path)
			return nil
		},
	)
	sort.Strings(paths)
	return paths
}

func claudeEnclosingSubagentsDir(sessionPath string) string {
	for dir := filepath.Dir(sessionPath); ; dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "subagents" {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
	}
}

// claudeFindSourceFile finds the original JSONL file for a Claude
// session ID by searching all project directories. It is the
// provider-owned lookup body used by the Claude provider source set's
// FindSource. The name carries no legacy entrypoint verb so the
// provider can call it without shimming a Find* free function.
func claudeFindSourceFile(
	projectsDir, sessionID string,
) string {
	if !IsValidSessionID(sessionID) {
		return ""
	}

	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return ""
	}

	target := sessionID + ".jsonl"
	for _, entry := range entries {
		if !isDirOrSymlink(entry, projectsDir) {
			continue
		}
		candidate := filepath.Join(
			projectsDir, entry.Name(), target,
		)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	// Subagent files live under session directories:
	// <project>/<session>/subagents/**/agent-<id>.jsonl
	if strings.HasPrefix(sessionID, "agent-") {
		for _, entry := range entries {
			if !isDirOrSymlink(entry, projectsDir) {
				continue
			}
			projDir := filepath.Join(
				projectsDir, entry.Name(),
			)
			sessionDirs, err := os.ReadDir(projDir)
			if err != nil {
				continue
			}
			for _, sd := range sessionDirs {
				if !sd.IsDir() {
					continue
				}
				var found string
				subagentsDir := filepath.Join(
					projDir, sd.Name(), "subagents",
				)
				_ = filepath.WalkDir(
					subagentsDir,
					func(path string, d os.DirEntry, err error) error {
						if err != nil || d.IsDir() || d.Name() != target {
							return nil //nolint:nilerr // Unavailable optional subagent paths are skipped during discovery.
						}
						found = path
						return filepath.SkipAll
					},
				)
				if found != "" {
					return found
				}
			}
		}
	}

	return ""
}

// isCodexSessionFilename reports whether name is a Codex rollout, plain
// (.jsonl) or compressed by Codex (.jsonl.zst); both forms name one session.
func isCodexSessionFilename(name string) bool {
	return strings.HasPrefix(name, "rollout-") && hasCodexRolloutSuffix(name)
}

// CodexSessionUUIDFromFilename extracts the session key from a Codex
// rollout filename: the thread UUID, or <thread>_<rollout> for a file
// Codex thread/revert wrote. Returns "" when the filename does not
// match Codex session naming.
func CodexSessionUUIDFromFilename(name string) string {
	if !isCodexSessionFilename(name) {
		return ""
	}
	return extractUUIDFromRollout(name)
}

// CodexSessionUUIDFromPath is CodexSessionUUIDFromFilename for a stored session
// path. A foreign raw-archive session stores "archive://<root>/<escaped key>",
// so the file name sits inside the escaped last segment.
func CodexSessionUUIDFromPath(path string) string {
	if rest, ok := strings.CutPrefix(path, "archive://"); ok {
		if _, after, found := strings.CutLast(rest, "/"); found {
			if unescaped, err := url.PathUnescape(after); err == nil {
				path = unescaped
			}
		}
	}
	return CodexSessionUUIDFromFilename(path[strings.LastIndexAny(path, `/\`)+1:])
}

// CodexThreadIDFromSessionKey returns the thread UUID of a revert page key
// (<thread>_<rollout>) and returns any other key unchanged.
func CodexThreadIDFromSessionKey(key string) string {
	if m := codexRevertPageKeyRe.FindStringSubmatch(key); m != nil {
		return m[1]
	}
	return key
}

// CodexLayout reports which on-disk layout a Codex session path uses.
type CodexLayout int

const (
	CodexLayoutUnknown CodexLayout = iota
	CodexLayoutArchivedFlat
	CodexLayoutDated
)

// CodexSessionPathInfo parses a Codex path relative to a configured
// root and reports whether it is a valid session path plus its layout
// and canonical session UUID.
func CodexSessionPathInfo(root, path string) (CodexLayout, string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return CodexLayoutUnknown, "", false
	}
	sep := string(filepath.Separator)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return CodexLayoutUnknown, "", false
	}
	if !hasCodexRolloutSuffix(path) {
		return CodexLayoutUnknown, "", false
	}
	parts := strings.Split(rel, sep)
	if n := len(parts); n >= 6 && parts[n-5] == "sessions" {
		home := filepath.Join(append([]string{root}, parts[:n-5]...)...)
		if _, sessions := codexLabeledHome(root, home); sessions != "" {
			parts = parts[n-4:]
		}
	}
	switch len(parts) {
	case 1:
		if !isCodexSessionFilename(parts[0]) {
			return CodexLayoutUnknown, "", false
		}
		return CodexLayoutArchivedFlat,
			CodexSessionUUIDFromFilename(parts[0]), true
	case 4:
		if !IsDigits(parts[0]) || !IsDigits(parts[1]) || !IsDigits(parts[2]) {
			return CodexLayoutUnknown, "", false
		}
		if !isCodexSessionFilename(parts[3]) {
			return CodexLayoutUnknown, "", false
		}
		return CodexLayoutDated,
			CodexSessionUUIDFromFilename(parts[3]), true
	default:
		return CodexLayoutUnknown, "", false
	}
}

// codexLabeledHome identifies a marked home within root.
func codexLabeledHome(root, home string) (string, string) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(home))
	if err != nil || !filepath.IsLocal(rel) || !strings.HasPrefix(filepath.Base(home), ".codex-run-v1-") {
		return "", ""
	}
	label := filepath.ToSlash(filepath.Dir(rel))
	if label == "." {
		label = ""
	}
	return label, filepath.Join(home, "sessions")
}

func codexLabeledSession(root, path string) (string, string) {
	if _, _, ok := CodexSessionPathInfo(root, path); !ok {
		return "", ""
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return "", ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	n := len(parts)
	if n < 6 || parts[n-5] != "sessions" {
		return "", ""
	}
	home := filepath.Join(append([]string{root}, parts[:n-5]...)...)
	return codexLabeledHome(root, home)
}

// CodexSourceLabel returns the label preceding a marked Codex run home.
func CodexSourceLabel(root, path string) string {
	label, _ := codexLabeledSession(root, path)
	return label
}

// CodexSourceLabelForRoots uses the outermost matching root for the label.
func CodexSourceLabelForRoots(roots []string, path string) string {
	_, label := CodexSourceLabelRoot(roots, path)
	return label
}

// CodexSourceLabelRoot returns the outermost matching root and its label.
func CodexSourceLabelRoot(roots []string, path string) (string, string) {
	var selected, label string
	for _, root := range roots {
		candidate := CodexSourceLabel(root, path)
		if candidate == "" {
			continue
		}
		rel, err := filepath.Rel(root, selected)
		if selected == "" || (err == nil && filepath.IsLocal(rel)) {
			selected = root
			label = candidate
		}
	}
	return selected, label
}

// CodexLabeledIndexSessions returns the sessions directory for a marked run's index.
func CodexLabeledIndexSessions(root, indexPath string) string {
	if filepath.Base(indexPath) != CodexSessionIndexFilename {
		return ""
	}
	_, sessions := codexLabeledHome(root, filepath.Dir(indexPath))
	return sessions
}

// walkCodexDayDirs traverses a Codex sessions directory with
// year/month/day structure, calling fn for each valid day directory.
// fn returns false to stop traversal.
func walkCodexDayDirs(
	root string, fn func(dayPath string) bool,
) {
	years, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, year := range years {
		if !year.IsDir() || !IsDigits(year.Name()) {
			continue
		}
		yearPath := filepath.Join(root, year.Name())
		months, err := os.ReadDir(yearPath)
		if err != nil {
			continue
		}
		for _, month := range months {
			if !month.IsDir() || !IsDigits(month.Name()) {
				continue
			}
			monthPath := filepath.Join(yearPath, month.Name())
			days, err := os.ReadDir(monthPath)
			if err != nil {
				continue
			}
			for _, day := range days {
				if !day.IsDir() || !IsDigits(day.Name()) {
					continue
				}
				if !fn(filepath.Join(monthPath, day.Name())) {
					return
				}
			}
		}
	}
}

// extractUUIDFromRollout extracts the session key from a Codex filename
// like rollout-{timestamp}-{uuid}.jsonl or its compressed .jsonl.zst form:
// the thread UUID, or {thread}_{rollout} for a file Codex thread/revert
// wrote.
func extractUUIDFromRollout(filename string) string {
	stem := codexRolloutStem(filename)
	match := uuidRe.FindStringSubmatch(stem)
	if len(match) < 2 {
		return ""
	}
	return match[1]
}

// IsDigits reports whether s is non-empty and contains only
// Unicode digit characters.
func IsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// IsValidSessionID reports whether id contains only
// alphanumeric characters, dashes, and underscores.
func IsValidSessionID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if !isAlphanumOrDashUnderscore(c) {
			return false
		}
	}
	return true
}

// IsValidQoderSessionID reports whether id is a valid Qoder session
// identifier. Qoder session IDs use the same alphanumeric/dash/underscore
// charset as other agents, but the SharedClientCache layout (see
// qoder_paths.go) appends dotted suffixes such as
// "task-<uuid>.session.execution", so periods are also accepted here.
func IsValidQoderSessionID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if !isAlphanum(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func isAlphanumOrDashUnderscore(c rune) bool {
	return isAlphanum(c) ||
		c == '-' || c == '_'
}

func isAlphanum(c rune) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9')
}

func isValidAmpThreadID(id string) bool {
	if !strings.HasPrefix(id, "T-") {
		return false
	}
	if len(id) == len("T-") {
		return false
	}
	if !isAlphanum(rune(id[len("T-")])) {
		return false
	}
	return IsValidSessionID(id)
}

// IsAmpThreadFileName reports whether name matches the Amp
// thread file pattern (T-*.json).
func IsAmpThreadFileName(name string) bool {
	if !strings.HasSuffix(name, ".json") {
		return false
	}
	return isValidAmpThreadID(strings.TrimSuffix(name, ".json"))
}

func isGeminiSessionFilename(name string) bool {
	return strings.HasPrefix(name, "session-") &&
		(strings.HasSuffix(name, ".json") ||
			strings.HasSuffix(name, ".jsonl"))
}

// geminiProjectsFile holds the structure of
// ~/.gemini/projects.json.
type geminiProjectsFile struct {
	Projects map[string]string `json:"projects"`
}

// geminiTrustedFoldersFile holds the structure of
// ~/.gemini/trustedFolders.json.
type geminiTrustedFoldersFile struct {
	TrustedFolders []string `json:"trustedFolders"`
}

// buildGeminiProjectMap reads ~/.gemini/projects.json and
// ~/.gemini/trustedFolders.json to build a map from directory
// name to resolved project name.
// BuildGeminiProjectMap reads Gemini config files and returns
// a map from directory name to resolved project name.
func BuildGeminiProjectMap(
	geminiDir string,
) map[string]string {
	result := make(map[string]string)
	// Deleted project paths that share an existing ancestor resolve through
	// the same sibling scan, so one memo keeps a long, stale project list
	// from rescanning that ancestor for every path.
	ctx := WithProjectRootMemo(context.Background())

	data, err := os.ReadFile(
		filepath.Join(geminiDir, "projects.json"),
	)
	if err == nil {
		var pf geminiProjectsFile
		if err := json.Unmarshal(data, &pf); err == nil {
			addProjectPaths(ctx, result, pf.Projects)
		}
	}

	tfData, err := os.ReadFile(
		filepath.Join(geminiDir, "trustedFolders.json"),
	)
	if err == nil {
		var tf geminiTrustedFoldersFile
		if err := json.Unmarshal(tfData, &tf); err == nil {
			paths := make(
				map[string]string, len(tf.TrustedFolders),
			)
			for _, p := range tf.TrustedFolders {
				paths[p] = ""
			}
			addProjectPaths(ctx, result, paths)
		}
	}

	return result
}

// addProjectPaths adds hash and name entries for the given
// absolute paths.
func addProjectPaths(
	ctx context.Context,
	result map[string]string,
	paths map[string]string,
) {
	sorted := make([]string, 0, len(paths))
	for absPath := range paths {
		sorted = append(sorted, absPath)
	}
	sort.Strings(sorted)

	for _, absPath := range sorted {
		name := paths[absPath]
		project := ExtractProjectFromCwdWithBranchContext(ctx, absPath, "")
		if project == "" {
			project = "unknown"
		}
		hash := geminiPathHash(absPath)
		if _, exists := result[hash]; !exists {
			result[hash] = project
		}
		if name != "" {
			if _, exists := result[name]; !exists {
				result[name] = project
			}
		}
	}
}

// geminiPathHash computes the SHA-256 hex hash of a path,
// matching Gemini CLI's project hash algorithm.
func geminiPathHash(path string) string {
	h := sha256.Sum256([]byte(path))
	return hex.EncodeToString(h[:])
}

// isHexHash reports whether s is a 64-character lowercase hex
// string (i.e. a SHA-256 hash).
func isHexHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// resolveGeminiProject maps a tmp/ subdirectory name to a
// project name.
// ResolveGeminiProject maps a tmp/ subdirectory name to a
// project name using the project map.
func ResolveGeminiProject(
	dirName string,
	projectMap map[string]string,
) string {
	if p := projectMap[dirName]; p != "" {
		return p
	}
	if isHexHash(dirName) {
		return "unknown"
	}
	return NormalizeName(dirName)
}

// IsPiSessionFile reads the first non-blank line of path and returns true
// when the JSON type field equals "session". OMP (Oh My Pi) v16.3+ prefixes
// session files with a fixed-width rewritable {"type":"title",...} slot
// line, so title lines before the session header are skipped, matching the
// header scan in parsePiLikeSession. The scanner buffer grows up to 64 MiB
// to match parser.maxLineSize. Leading blank lines are skipped to match
// lineReader behavior.
func IsPiSessionFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 64*1024), 64*1024*1024) // up to 64 MiB, matches parser.maxLineSize
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		typ := gjson.Get(line, "type").Str
		if typ == "title" {
			continue
		}
		return typ == "session"
	}
	return false
}

// isRegularFile returns true if path exists and is a regular
// file (not a symlink, directory, or other special file).
// IsRegularFile reports whether path is a regular file (not
// a symlink, directory, or special file).
func IsRegularFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// isCursorTranscriptExt returns true if the filename has a
// recognized Cursor transcript extension (.txt or .jsonl).
// IsCursorTranscriptExt reports whether the filename has a
// recognized Cursor transcript extension (.txt or .jsonl).
func IsCursorTranscriptExt(name string) bool {
	return strings.HasSuffix(name, ".txt") ||
		strings.HasSuffix(name, ".jsonl")
}

// isContainedIn returns true if child is a path strictly
// under root. Both paths must be absolute / canonical.
func isContainedIn(child, root string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// discoverVSCodeSessionFiles collects .json and .jsonl
// session files from a directory, preferring .jsonl when
// both exist for the same UUID.
func discoverVSCodeSessionFiles(
	dir string, entries []os.DirEntry, project string, agent AgentType,
) []DiscoveredFile {
	// Collect UUIDs that have .jsonl files
	hasJSONL := make(map[string]bool)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if uuid, ok := strings.CutSuffix(
			e.Name(), ".jsonl",
		); ok {
			hasJSONL[uuid] = true
		}
	}

	var files []DiscoveredFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()

		if strings.HasSuffix(name, ".jsonl") {
			files = append(files, DiscoveredFile{
				Path:    filepath.Join(dir, name),
				Project: project,
				Agent:   agent,
			})
		} else if uuid, ok := strings.CutSuffix(name, ".json"); ok {
			// Skip .json if a .jsonl exists for the same UUID
			if hasJSONL[uuid] {
				continue
			}
			files = append(files, DiscoveredFile{
				Path:    filepath.Join(dir, name),
				Project: project,
				Agent:   agent,
			})
		}
	}
	return files
}

// discoverVisualStudioCopilotSessionFiles emits one work item per conversation
// found across the trace files in a directory. A single physical trace file
// can hold spans for several conversations, and one conversation can be split
// across rotating trace files, so each conversation is keyed independently and
// represented by the latest trace file that contains it. The work item path is
// a <traceFile>#<conversationID> virtual path so the parser can re-gather that
// conversation's spans from all sibling files.
func discoverVisualStudioCopilotSessionFiles(
	dir string, entries []os.DirEntry,
) []DiscoveredFile {
	bestByConversation := map[string]visualStudioCopilotCandidate{}
	var unreadable []DiscoveredFile
	for _, entry := range entries {
		if entry.IsDir() ||
			!isVisualStudioCopilotTraceFileName(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		mtime := time.Time{}
		if info, err := entry.Info(); err == nil {
			mtime = info.ModTime()
		}
		ids, err := VisualStudioCopilotFileConversationIDs(path)
		if err != nil {
			// Enqueue the physical file so the sync worker surfaces the
			// read failure instead of silently dropping every
			// conversation it might contain.
			unreadable = append(unreadable, DiscoveredFile{
				Path:    path,
				Project: "visualstudio",
				Agent:   AgentVSCopilot,
			})
			continue
		}
		for _, id := range ids {
			current := bestByConversation[id]
			if visualStudioCopilotCandidateWins(path, mtime, current) {
				bestByConversation[id] = visualStudioCopilotCandidate{
					path: path, mtime: mtime,
				}
			}
		}
	}
	files := make([]DiscoveredFile, 0, len(bestByConversation)+len(unreadable))
	for id, c := range bestByConversation {
		files = append(files, DiscoveredFile{
			Path:    VisualStudioCopilotVirtualPath(c.path, id),
			Project: "visualstudio",
			Agent:   AgentVSCopilot,
		})
	}
	files = append(files, unreadable...)
	return files
}

func findVisualStudioCopilotTraceSourceFile(
	dir, rawID string,
) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	needle := `"gen_ai.conversation.id"`
	valueNeedle := `"stringValue":"` + rawID + `"`
	var best visualStudioCopilotCandidate
	for _, entry := range entries {
		if entry.IsDir() ||
			!isVisualStudioCopilotTraceFileName(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !visualStudioCopilotTraceContains(path, needle, valueNeedle) {
			continue
		}
		mtime := time.Time{}
		if info, err := entry.Info(); err == nil {
			mtime = info.ModTime()
		}
		// Select the same canonical trace discovery would (newest mtime, then
		// greater path) so a single-session resync resolves the conversation to
		// the identical virtual path discovery stored, even when filename order
		// and mtime order disagree.
		if visualStudioCopilotCandidateWins(path, mtime, best) {
			best = visualStudioCopilotCandidate{path: path, mtime: mtime}
		}
	}
	if best.path == "" {
		return ""
	}
	// Return a conversation-scoped virtual path. The stored file_path is a
	// <traceFile>#<conversationID> key, and returning the bare trace file would
	// let a single-session resync enumerate and rewrite every conversation in
	// that trace rather than only the requested one.
	return VisualStudioCopilotVirtualPath(best.path, rawID)
}

// visualStudioCopilotCandidate is one trace file considered as the canonical
// home for a conversation: its path and mtime.
type visualStudioCopilotCandidate struct {
	path  string
	mtime time.Time
}

// isVisualStudioCopilotTraceFileName reports whether name is a Visual Studio
// Copilot trace file.
func isVisualStudioCopilotTraceFileName(name string) bool {
	return strings.HasSuffix(name, ".jsonl") &&
		strings.Contains(name, "_VSGitHubCopilot_traces")
}

// visualStudioCopilotCandidateWins reports whether the trace at (path, mtime)
// should replace the current best candidate. The canonical rule, shared by
// discovery and single-session lookup, is newest mtime first, then the
// lexicographically greater path as a deterministic tie-breaker. A zero-value
// best (empty path) means no candidate has been chosen yet.
func visualStudioCopilotCandidateWins(
	path string, mtime time.Time, best visualStudioCopilotCandidate,
) bool {
	if best.path == "" {
		return true
	}
	return mtime.After(best.mtime) ||
		(mtime.Equal(best.mtime) && path > best.path)
}

func visualStudioCopilotTraceContains(
	path, keyNeedle, valueNeedle string,
) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, keyNeedle) &&
			strings.Contains(line, valueNeedle) {
			return true
		}
	}
	return false
}

// extractIflowBaseSessionID extracts the base session ID from an iFlow
// session ID. Fork IDs are formatted as <baseUUID>-<childUUID>, so we
// remove the child UUID suffix to get the base session ID for file lookup.
// Both base and child UUIDs are full UUIDs with hyphens, so we count
// hyphens to determine where the base UUID ends (after 4 hyphens).
func extractIflowBaseSessionID(sessionID string) string {
	// iFlow fork IDs have the format: baseUUID-childUUID
	// where both are full UUIDs with hyphens.
	// A standard UUID has format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx (4 hyphens)
	// So the base UUID ends after the 4th hyphen, and the child UUID starts after that.

	hyphenCount := 0
	for i, r := range sessionID {
		if r == '-' {
			hyphenCount++
			// The 5th hyphen marks the boundary between base and child UUIDs
			if hyphenCount == 5 {
				// Return everything before this hyphen (the base UUID)
				return sessionID[:i]
			}
		}
	}

	// If we didn't find 5 hyphens, this is not a fork ID
	return sessionID
}

// OpenCodeFormatDatabaseEntry reports whether name is the session database of an
// OpenCode-family agent or a companion that holds part of its content.
func OpenCodeFormatDatabaseEntry(agent AgentType, name string) bool {
	format := openCodeProviderSpecForAgent(agent).format
	return format.dbName != "" && format.matchesDBName(SQLiteMainName(name))
}

// SQLiteMainName returns the database name for the name of its write-ahead log or
// rollback journal, and any other name unchanged. A copy of a live database needs
// both companions; SQLite rebuilds the third one, -shm.
func SQLiteMainName(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(name, "-wal"), "-journal")
}

// IcodemateCLISessionEntry reports whether an entry below a projects folder of the
// IcodeMate terminal client is a transcript, or a saved tool result of one:
// <project>/<session>.jsonl, <project>/<session>/subagents/**/agent-*.jsonl, or a
// file in a tool-results folder below <project>/<session>.
func IcodemateCLISessionEntry(parts []string, dir bool) bool {
	if dir {
		return true
	}
	if slices.Index(parts, "tool-results") >= 2 {
		return true
	}
	name := parts[len(parts)-1]
	if !strings.HasSuffix(name, ".jsonl") {
		return false
	}
	return len(parts) == 2 || len(parts) > 3 && parts[2] == "subagents" && strings.HasPrefix(name, "agent-")
}
