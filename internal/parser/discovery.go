package parser

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
)

const CodexUUIDPattern = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-` +
	`[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`

// uuidRe matches the session key that ends a rollout filename stem: the thread
// UUID, or <thread>_<rollout> for a file Codex thread/revert wrote.
var uuidRe = regexp.MustCompile(
	`^rollout-.*-(` + CodexUUIDPattern + `(?:_` + CodexUUIDPattern + `)?)$`,
)

var codexRevertPageKeyRe = regexp.MustCompile(
	`^(` + CodexUUIDPattern + `)_` + CodexUUIDPattern + `$`,
)

// IsDirOrSymlink reports whether the entry is a directory or a
// symlink that resolves to a directory. parentDir is needed to
// build the full path for symlink resolution.
func IsDirOrSymlink(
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

func (f OpenCodeFormat) MatchesDBName(name string) bool {
	if name == f.DBName ||
		runtime.GOOS == "windows" && strings.EqualFold(name, f.DBName) {
		return true
	}
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	if f.Agent != AgentOpenCode || !strings.HasPrefix(name, "opencode-") ||
		!strings.HasSuffix(name, ".db") {
		return false
	}
	channel := strings.TrimSuffix(strings.TrimPrefix(name, "opencode-"), ".db")
	return channel != "" && strings.IndexFunc(channel, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) &&
			r != '.' && r != '_' && r != '-'
	}) == -1
}

func (f OpenCodeFormat) dbPaths(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var canonical string
	var channels []string
	for _, entry := range entries {
		if entry.IsDir() || !f.MatchesDBName(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if ReconciliationScopeSamePath(entry.Name(), f.DBName) {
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

// OpenCodeFormat parameterizes the shared OpenCode storage format by
// the per-agent SQLite filename, the storage/<sessionSubdir> that holds
// session JSON, and the agent label stamped on discovered sessions.
// Kilo is a fork of OpenCode with an identical on-disk layout; MiMoCode
// is a fork that stores sessions under storage/session_diff and a
// mimocode.db SQLite fallback. All share one implementation and differ
// only in these values.
type OpenCodeFormat struct {
	Agent         AgentType
	DBName        string
	sessionSubdir string
}

var (
	OpenCodeFmt = OpenCodeFormat{
		Agent: AgentOpenCode, DBName: "opencode.db", sessionSubdir: "session",
	}
	KiloFmt = OpenCodeFormat{
		Agent: AgentKilo, DBName: "kilo.db", sessionSubdir: "session",
	}
	MimoFmt = OpenCodeFormat{
		Agent: AgentMiMoCode, DBName: "mimocode.db",
		sessionSubdir: "session_diff",
	}
	IcodemateFmt = OpenCodeFormat{
		Agent: AgentIcodemate, DBName: "icodemate.db",
		sessionSubdir: "session_diff",
	}
)

func ResolveOpenCodeFormatSource(
	f OpenCodeFormat, root string,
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

func resolveOpenCodeFormatWatchRoots(
	f OpenCodeFormat, root string,
) []string {
	if root == "" {
		return nil
	}
	src := ResolveOpenCodeFormatSource(f, root)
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

func ParseOpenCodeFormatVirtualPath(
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
		(dbName != OpenCodeFmt.DBName || !OpenCodeFmt.MatchesDBName(name)) {
		return "", "", false
	}
	return dbPath, sessionID, true
}

// ResolveOpenCodeSource detects whether an OpenCode root is using
// file-backed storage or legacy SQLite storage.
func ResolveOpenCodeSource(root string) OpenCodeSource {
	return ResolveOpenCodeFormatSource(OpenCodeFmt, root)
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
	return resolveOpenCodeFormatWatchRoots(OpenCodeFmt, root)
}

func ParseOpenCodeSQLiteVirtualPath(path string) (string, string, bool) {
	return ParseOpenCodeFormatVirtualPath(OpenCodeFmt.DBName, path)
}

// ResolveKiloSource detects whether a Kilo root is using file-backed
// storage or legacy SQLite storage.
func ResolveKiloSource(root string) OpenCodeSource {
	return ResolveOpenCodeFormatSource(KiloFmt, root)
}

func ResolveKiloWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(KiloFmt, root)
}

// ResolveIcodemateSource detects whether an Icodemate root is using
// file-backed storage or legacy SQLite storage.
func ResolveIcodemateSource(root string) OpenCodeSource {
	return ResolveOpenCodeFormatSource(IcodemateFmt, root)
}

func ResolveIcodemateWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(IcodemateFmt, root)
}

// ResolveMiMoCodeSource detects whether a MiMoCode root is using
// file-backed storage (storage/session_diff) or SQLite storage.
func ResolveMiMoCodeSource(root string) OpenCodeSource {
	return ResolveOpenCodeFormatSource(MimoFmt, root)
}

func ResolveMiMoCodeWatchRoots(root string) []string {
	return resolveOpenCodeFormatWatchRoots(MimoFmt, root)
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

// ClaudeFindSourceFile finds the original JSONL file for a Claude
// session ID by searching all project directories. It is the
// provider-owned lookup body used by the Claude provider source set's
// FindSource. The name carries no legacy entrypoint verb so the
// provider can call it without shimming a Find* free function.
func ClaudeFindSourceFile(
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
		if !IsDirOrSymlink(entry, projectsDir) {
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
			if !IsDirOrSymlink(entry, projectsDir) {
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

// IsCodexSessionFilename reports whether name is a Codex rollout, plain
// (.jsonl) or compressed by Codex (.jsonl.zst); both forms name one session.
func IsCodexSessionFilename(name string) bool {
	return strings.HasPrefix(name, "rollout-") && HasCodexRolloutSuffix(name)
}

// CodexSessionUUIDFromFilename extracts the session key from a Codex
// rollout filename: the thread UUID, or <thread>_<rollout> for a file
// Codex thread/revert wrote. Returns "" when the filename does not
// match Codex session naming.
func CodexSessionUUIDFromFilename(name string) string {
	if !IsCodexSessionFilename(name) {
		return ""
	}
	return ExtractUUIDFromRollout(name)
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
	if !HasCodexRolloutSuffix(path) {
		return CodexLayoutUnknown, "", false
	}
	parts := strings.Split(rel, sep)
	if n := len(parts); n >= 6 && parts[n-5] == "sessions" {
		home := filepath.Join(append([]string{root}, parts[:n-5]...)...)
		if _, sessions := CodexLabeledHome(root, home); sessions != "" {
			parts = parts[n-4:]
		}
	}
	switch len(parts) {
	case 1:
		if !IsCodexSessionFilename(parts[0]) {
			return CodexLayoutUnknown, "", false
		}
		return CodexLayoutArchivedFlat,
			CodexSessionUUIDFromFilename(parts[0]), true
	case 4:
		if !IsDigits(parts[0]) || !IsDigits(parts[1]) || !IsDigits(parts[2]) {
			return CodexLayoutUnknown, "", false
		}
		if !IsCodexSessionFilename(parts[3]) {
			return CodexLayoutUnknown, "", false
		}
		return CodexLayoutDated,
			CodexSessionUUIDFromFilename(parts[3]), true
	default:
		return CodexLayoutUnknown, "", false
	}
}

// CodexLabeledHome identifies a marked home within root.
func CodexLabeledHome(root, home string) (string, string) {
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

func CodexLabeledSession(root, path string) (string, string) {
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
	return CodexLabeledHome(root, home)
}

// CodexSourceLabel returns the label preceding a marked Codex run home.
func CodexSourceLabel(root, path string) string {
	label, _ := CodexLabeledSession(root, path)
	return label
}

// ExtractUUIDFromRollout extracts the session key from a Codex filename
// like rollout-{timestamp}-{uuid}.jsonl or its compressed .jsonl.zst form:
// the thread UUID, or {thread}_{rollout} for a file Codex thread/revert
// wrote.
func ExtractUUIDFromRollout(filename string) string {
	stem := CodexRolloutStem(filename)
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

func isAlphanumOrDashUnderscore(c rune) bool {
	return IsAlphanum(c) ||
		c == '-' || c == '_'
}

func IsAlphanum(c rune) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9')
}

// GeminiPathHash computes the SHA-256 hex hash of a path,
// matching Gemini CLI's project hash algorithm.
func GeminiPathHash(path string) string {
	h := sha256.Sum256([]byte(path))
	return hex.EncodeToString(h[:])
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

// IsContainedIn returns true if child is a path strictly
// under root. Both paths must be absolute / canonical.
func IsContainedIn(child, root string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// DiscoverVSCodeSessionFiles collects .json and .jsonl
// session files from a directory, preferring .jsonl when
// both exist for the same UUID.
func DiscoverVSCodeSessionFiles(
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

func FindVisualStudioCopilotTraceSourceFile(
	dir, rawID string,
) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	needle := `"gen_ai.conversation.id"`
	valueNeedle := `"stringValue":"` + rawID + `"`
	var best VisualStudioCopilotCandidate
	for _, entry := range entries {
		if entry.IsDir() ||
			!IsVisualStudioCopilotTraceFileName(entry.Name()) {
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
		if VisualStudioCopilotCandidateWins(path, mtime, best) {
			best = VisualStudioCopilotCandidate{Path: path, Mtime: mtime}
		}
	}
	if best.Path == "" {
		return ""
	}
	// Return a conversation-scoped virtual path. The stored file_path is a
	// <traceFile>#<conversationID> key, and returning the bare trace file would
	// let a single-session resync enumerate and rewrite every conversation in
	// that trace rather than only the requested one.
	return VisualStudioCopilotVirtualPath(best.Path, rawID)
}

// VisualStudioCopilotCandidate is one trace file considered as the canonical
// home for a conversation: its path and mtime.
type VisualStudioCopilotCandidate struct {
	Path  string
	Mtime time.Time
}

// IsVisualStudioCopilotTraceFileName reports whether name is a Visual Studio
// Copilot trace file.
func IsVisualStudioCopilotTraceFileName(name string) bool {
	return strings.HasSuffix(name, ".jsonl") &&
		strings.Contains(name, "_VSGitHubCopilot_traces")
}

// VisualStudioCopilotCandidateWins reports whether the trace at (path, mtime)
// should replace the current best candidate. The canonical rule, shared by
// discovery and single-session lookup, is newest mtime first, then the
// lexicographically greater path as a deterministic tie-breaker. A zero-value
// best (empty path) means no candidate has been chosen yet.
func VisualStudioCopilotCandidateWins(
	path string, mtime time.Time, best VisualStudioCopilotCandidate,
) bool {
	if best.Path == "" {
		return true
	}
	return mtime.After(best.Mtime) ||
		(mtime.Equal(best.Mtime) && path > best.Path)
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

// OpenCodeDatabaseEntry recognizes session databases and their write-ahead logs.
func OpenCodeDatabaseEntry(name string) bool {
	return OpenCodeFmt.MatchesDBName(strings.TrimSuffix(name, "-wal"))
}
