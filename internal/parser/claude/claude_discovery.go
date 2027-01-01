package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// ClaudeProjectSessionFiles finds all project directories under the
// Claude projects dir and returns their JSONL session files. It is the
// provider-owned enumeration body shared by the Claude provider source
// set (full-sync discovery) and the engine's duplicate-candidate
// expansion. The name carries no legacy entrypoint verb so the
// provider can call it without shimming a Discover* free function.
func ClaudeProjectSessionFiles(projectsDir string) []parser.DiscoveredFile {
	files, _ := ProjectJSONLSessionFiles(projectsDir, parser.AgentClaude, ClaudeS3Scanner, nil, nil)
	return files
}

// ProjectJSONLSessionFiles walks one Claude-layout projects root
// (<root>/<project>/*.jsonl plus nested subagents trees) labeling each
// DiscoveredFile with the owning agent, and routes s3:// roots through the
// agent's own S3 scanner so the provider segment and agent metadata match.
// Transient read errors on individual projects are skipped: a project
// directory echoed by a concurrent watch may disappear mid-walk. When
// subagentIdx is non-nil (unfiltered local Claude discovery), each scanned
// project's regular subagent transcripts and any directory-reading errors are
// recorded so the sync pass can reuse the scan without masking incomplete
// continuation visibility.
func ProjectJSONLSessionFiles(
	projectsDir string,
	agent parser.AgentType,
	scanner func() parser.S3SessionScanner,
	wanted map[string]struct{},
	subagentIdx *ClaudeSubagentIndex,
) ([]parser.DiscoveredFile, error) {
	if strings.HasPrefix(projectsDir, "s3://") {
		if scanner == nil {
			return nil, nil
		}
		return parser.S3PrefixScan(projectsDir, scanner())
	}
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil, nil //nolint:nilerr // Local discovery skips unreadable roots; only S3 listing errors propagate.
	}

	nested := wanted == nil
	for id := range wanted {
		if strings.HasPrefix(id, "agent-") {
			nested = true
			break
		}
	}
	var files []parser.DiscoveredFile
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, projectsDir) {
			continue
		}

		projDir := filepath.Join(projectsDir, entry.Name())
		if wanted != nil && !nested {
			for id := range wanted {
				path := filepath.Join(projDir, id+".jsonl")
				info, err := os.Lstat(path)
				if err == nil && !info.IsDir() {
					files = append(files, parser.DiscoveredFile{Path: path, Project: entry.Name(), Agent: agent})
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
			files = append(files, parser.DiscoveredFile{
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
					files = append(files, parser.DiscoveredFile{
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
	return files, nil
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
	// Claude Code 2.0 wrote sidechain subagent transcripts directly in the
	// project directory as <project>/agent-<id>.jsonl carrying sessionId equal
	// to the parent session ID. Include matching siblings for root sessions.
	if !strings.HasPrefix(stem, "agent-") {
		projDir := filepath.Dir(sessionPath)
		if entries, err := os.ReadDir(projDir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
					continue
				}
				candidate := filepath.Join(projDir, name)
				if filepath.Clean(candidate) == cleanSessionPath {
					continue
				}
				if claudeTopLevelAgentMatchesParent(candidate, stem) {
					paths = append(paths, candidate)
				}
			}
			sort.Strings(paths)
		}
	}
	return paths
}

func claudeTopLevelAgentMatchesParent(path, parentSessionID string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	lr := parser.NewLineReader(f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for i := 0; i < 8; i++ {
		line, ok := lr.Next()
		if !ok {
			return false
		}
		if strings.TrimSpace(line) == "" || !gjson.Valid(line) {
			continue
		}
		if sid := gjson.Get(line, "sessionId").Str; sid != "" {
			return sid == parentSessionID
		}
	}
	return false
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

// ClaudeLayoutParseSourceSize returns the bytes a full parse of transcriptPaths
// may read, including regular files in each transcript's tool-results
// directories capped at MaxPersistedToolResultSize per sidecar.
func ClaudeLayoutParseSourceSize(
	ctx context.Context, transcriptPaths []string,
) (int64, error) {
	var size int64
	seenDirs := make(map[string]struct{})
	for _, input := range transcriptPaths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		info, err := os.Stat(input)
		if err != nil {
			return 0, err
		}
		size += info.Size()
		for _, dir := range claudeToolResultDirs(input) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			dir = filepath.Clean(dir)
			if _, ok := seenDirs[dir]; ok {
				continue
			}
			seenDirs[dir] = struct{}{}
			err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, walkErr error) error {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if walkErr != nil {
					if errors.Is(walkErr, os.ErrNotExist) {
						return nil
					}
					if entry != nil && entry.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if entry.IsDir() {
					return nil
				}
				sidecarInfo, infoErr := entry.Info()
				if infoErr != nil {
					return nil //nolint:nilerr // Optional persisted-output sidecar sizing ignores vanished or unreadable files.
				}
				if sidecarInfo.Mode().IsRegular() {
					size += min(sidecarInfo.Size(), int64(parser.MaxPersistedToolResultSize))
				}
				return nil
			})
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		}
	}
	return size, nil
}

// sourcesForToolResultPath maps a changed path under a per-session
// tool-results directory back to its owning transcript. With subagentResults,
// a root session's results also map to every subagent transcript beneath it,
// whose parses and raw capture plans read the parent's results. Sync passes
// it only for composite fingerprints: a transcript-only fingerprint cannot
// change with a parent's result, so selecting the subagent would cost a hash
// and never cause a parse.
func (s ClaudeSourceSet) sourcesForToolResultPath(
	root, changedPath string, subagentResults bool,
) ([]parser.SourceRef, error) {
	root = filepath.Clean(root)
	changedPath = filepath.Clean(changedPath)
	rel, err := filepath.Rel(root, changedPath)
	if err != nil || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil //nolint:nilerr // A path outside the provider root is not a source candidate.
	}
	parts := strings.Split(rel, string(filepath.Separator))
	toolResultsAt := slices.Index(parts, "tool-results")
	if toolResultsAt < 2 {
		return nil, nil
	}
	toolDir := filepath.Join(append([]string{root}, parts[:toolResultsAt+1]...)...)
	ownerBase := filepath.Dir(toolDir)
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	add := func(path string) {
		source, ok := s.SourceRef(root, path)
		if !ok {
			return
		}
		if _, ok := seen[source.Key]; ok {
			return
		}
		seen[source.Key] = struct{}{}
		sources = append(sources, source)
	}
	add(ownerBase + ".jsonl")
	if !subagentResults || slices.Contains(parts[:toolResultsAt], "subagents") {
		return sources, nil
	}

	subagentsRoot := filepath.Join(ownerBase, "subagents")
	err = filepath.WalkDir(subagentsRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "agent-") ||
			!strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		add(path)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return sources, err
}

func claudeLayoutCompositeFingerprint(
	ctx context.Context, path string, transcriptInfo os.FileInfo,
) (hash string, size, mtime int64, err error) {
	transcriptHash, err := sourceset.HashJSONLSourceFileContext(ctx, path)
	if err != nil {
		return "", 0, 0, err
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "transcript\x00%s\x00", transcriptHash)
	sidecars, size, mtime, err := claudeLayoutCompositeFileInfo(
		ctx, path, transcriptInfo,
	)
	if err != nil {
		return "", 0, 0, err
	}
	transcriptDir := filepath.Dir(path)
	for _, sidecar := range sidecars {
		if err := ctx.Err(); err != nil {
			return "", 0, 0, err
		}
		relativePath, relErr := filepath.Rel(transcriptDir, sidecar)
		if relErr != nil {
			return "", 0, 0, fmt.Errorf(
				"resolve sidecar %s relative to %s: %w",
				sidecar, path, relErr,
			)
		}
		sidecarHash, hashErr := sourceset.HashJSONLSourceFileContext(ctx, sidecar)
		if hashErr != nil {
			return "", 0, 0, hashErr
		}
		_, _ = fmt.Fprintf(
			h, "sidecar\x00%s\x00%s\x00",
			filepath.ToSlash(relativePath), sidecarHash,
		)
	}
	return hex.EncodeToString(h.Sum(nil)), size, mtime, nil
}

// ClaudeLayoutCompositeFileInfo reports the same aggregate size and mtime used
// by sidecar-composite source fingerprints. The sync duplicate resolver uses
// it to compare a candidate against the committed source without ignoring
// tool-result sidecars.
func ClaudeLayoutCompositeFileInfo(path string) (size, mtime int64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	_, size, mtime, err = claudeLayoutCompositeFileInfo(
		context.Background(), path, info,
	)
	return size, mtime, err
}

// ClaudeLayoutCompositeMtime reports the stat-only cutoff signal for a
// transcript and its persisted tool results. Directory mtimes participate so
// deleting a sidecar remains visible after its own file mtime disappears.
func ClaudeLayoutCompositeMtime(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	mtime := info.ModTime().UnixNano()
	for _, dir := range claudeToolResultDirs(path) {
		// The session directory remains after tool-results is removed, and its
		// mtime records that deletion. Do not fall back to the shared project
		// directory when the session directory itself is absent: sibling session
		// changes must not make this transcript look fresh.
		parentInfo, parentErr := os.Stat(filepath.Dir(dir))
		if parentErr == nil {
			mtime = max(mtime, parentInfo.ModTime().UnixNano())
		} else if !errors.Is(parentErr, os.ErrNotExist) {
			return 0, parentErr
		}
		err := filepath.WalkDir(dir, func(
			_ string, entry fs.DirEntry, walkErr error,
		) error {
			if walkErr != nil {
				return walkErr
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			mtime = max(mtime, info.ModTime().UnixNano())
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	return mtime, nil
}

func claudeLayoutCompositeFileInfo(
	ctx context.Context, path string, transcriptInfo os.FileInfo,
) (sidecars []string, size, mtime int64, err error) {
	sidecars, err = ClaudeLayoutSidecarFiles(ctx, path)
	if err != nil {
		return nil, 0, 0, err
	}
	size = transcriptInfo.Size()
	mtime = transcriptInfo.ModTime().UnixNano()
	for _, sidecar := range sidecars {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		info, statErr := os.Stat(sidecar)
		if statErr != nil {
			return nil, 0, 0, statErr
		}
		size += info.Size()
		mtime = max(mtime, info.ModTime().UnixNano())
	}
	return sidecars, size, mtime, nil
}

func ClaudeLayoutSidecarFiles(
	ctx context.Context, sessionPath string,
) ([]string, error) {
	seenDirs := make(map[string]struct{})
	var files []string
	for _, dir := range claudeToolResultDirs(sessionPath) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir = filepath.Clean(dir)
		if _, ok := seenDirs[dir]; ok {
			continue
		}
		seenDirs[dir] = struct{}{}
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				files = append(files, path)
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// claudeAppendShowsLaunch reports whether appended messages start a run or
// show a run ID for an earlier call, which only a full parse records.
func claudeAppendShowsLaunch(messages []parser.ParsedMessage) bool {
	if len(parser.LaunchedRuns(messages)) > 0 {
		return true
	}
	for _, message := range messages {
		for _, result := range message.ToolResults {
			if parser.HasLaunchedOutputID(result.DecodedContent()) {
				return true
			}
		}
	}
	return false
}

func claudePromptImages(content gjson.Result) parser.PromptImages {
	var images parser.PromptImages
	if content.IsArray() {
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").Str == "image" {
				var payload string
				if block.Get("source.type").Str == "base64" {
					payload = block.Get("source.data").Str
				}
				images.Add(payload)
			}
			return true
		})
	}
	return images
}
