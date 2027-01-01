package cowork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Cowork stores each session as a Claude-format transcript
// (.claude/projects/**/<id>.jsonl) with a sibling local_<uuid>.json metadata
// file, plus per-subagent transcripts. It is a single-file provider whose parse
// can yield multiple sessions (the main conversation and its subagents) and
// drive removals via excluded session IDs. All behavior is wired into the
// shared single-file base via options.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSingleFileProviderFactory(
		def,
		coworkProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SingleFileSourceSet {
			return sourceset.NewSingleFileSourceSet(
				parser.AgentCowork,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(coworkDiscoverEach),
				sourceset.WithFileWatchRoots(coworkWatchRoots),
				sourceset.WithFileChangedPathClassifier(coworkClassifyPath),
				sourceset.WithFileLookup(coworkFindFile),
				sourceset.WithFileFingerprint(coworkFingerprintSource),
				sourceset.WithFileParse(coworkParseFile),
				// Parse removes stale subagents via exclusions, so an empty
				// result set is still a complete (not skipped) parse.
				sourceset.WithAlwaysCompleteResultSet(),
			)
		},
	)
}

func coworkDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	var walk func(string) error
	walk = func(dir string) error {
		return parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
			path := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				name := entry.Name()
				if strings.HasPrefix(name, "local_") || name == "skills-plugin" ||
					name == "node_modules" || name == ".git" {
					return nil
				}
				return walk(path)
			}
			if !isCoworkMetaFileName(entry.Name()) {
				return nil
			}
			meta, err := readCoworkMetaStrict(path)
			if err != nil {
				return err
			}
			if meta.CliSessionID == "" {
				return nil
			}
			cliSessionID := string(meta.CliSessionID)
			sessionDir := strings.TrimSuffix(path, ".json")
			main, encDir, err := resolveCoworkSessionStreamed(ctx, sessionDir, cliSessionID)
			if err != nil {
				return err
			}
			if main == "" {
				return nil
			}
			if match, ok, matchErr := coworkTranscriptMatchStrict(root, main); matchErr != nil {
				return matchErr
			} else if ok {
				if err := yield(match); err != nil {
					return err
				}
			}
			subagents := filepath.Join(encDir, cliSessionID, "subagents")
			return parser.StreamDirectoryTree(ctx, subagents, func(subPath string, sub os.DirEntry) error {
				if !strings.HasPrefix(sub.Name(), "agent-") ||
					!strings.HasSuffix(sub.Name(), ".jsonl") {
					return nil
				}
				regular, statErr := parser.StreamingRegularFileCandidate(subPath)
				if statErr != nil {
					return fmt.Errorf("stat cowork subagent candidate %s: %w", subPath, statErr)
				}
				if !regular {
					return nil
				}
				if match, ok, matchErr := coworkTranscriptMatchStrict(root, subPath); matchErr != nil {
					return matchErr
				} else if ok {
					return yield(match)
				}
				return nil
			})
		})
	}
	return walk(root)
}

func resolveCoworkSessionStreamed(
	ctx context.Context, sessionDir, cliSessionID string,
) (main, encodedDir string, retErr error) {
	if sessionDir == "" || !parser.IsValidSessionID(cliSessionID) {
		return "", "", nil
	}
	resolvedRoot, err := filepath.EvalSymlinks(sessionDir)
	if err != nil {
		if _, lstatErr := os.Lstat(sessionDir); errors.Is(lstatErr, os.ErrNotExist) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("resolve cowork session directory %s: %w", sessionDir, err)
	}
	projectsDir := filepath.Join(sessionDir, ".claude", "projects")
	projectsInfo, err := os.Stat(projectsDir)
	if err != nil {
		return "", "", fmt.Errorf("stat cowork projects directory %s: %w", projectsDir, err)
	}
	if !projectsInfo.IsDir() {
		return "", "", fmt.Errorf("stat cowork projects directory %s: not a directory", projectsDir)
	}
	err = parser.StreamDirectoryEntries(ctx, projectsDir, func(entry os.DirEntry) error {
		candidateDir, candidateErr := parser.StreamingDirOrSymlinkCandidate(entry, projectsDir)
		if candidateErr != nil {
			return fmt.Errorf("stat cowork project candidate %s: %w",
				filepath.Join(projectsDir, entry.Name()), candidateErr)
		}
		if !candidateDir {
			return nil
		}
		dir := filepath.Join(projectsDir, entry.Name())
		candidate := filepath.Join(dir, cliSessionID+".jsonl")
		regular, statErr := parser.StreamingRegularFileCandidate(candidate)
		if statErr != nil {
			return fmt.Errorf("stat cowork transcript %s: %w", candidate, statErr)
		}
		if !regular {
			return nil
		}
		resolved, resolveErr := filepath.EvalSymlinks(candidate)
		if resolveErr != nil {
			return fmt.Errorf("resolve cowork transcript %s: %w", candidate, resolveErr)
		}
		if parser.IsContainedIn(resolved, resolvedRoot) {
			main, encodedDir = candidate, dir
			return parser.ErrStopStreamingDiscovery
		}
		return nil
	})
	if errors.Is(err, parser.ErrStopStreamingDiscovery) {
		err = nil
	}
	return main, encodedDir, err
}

func coworkWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"local_*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentCowork) + ":metadata:" + root,
		})
	}
	return out
}

// coworkClassifyPath maps a stored or changed path to its session transcript. A
// transcript path classifies directly; a metadata path resolves to the
// session's main transcript so a title rename is picked up. Under allowMissing a
// metadata path whose transcript was deleted still resolves via on-disk
// scanning.
func coworkClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	transcript, ok := classifyCoworkPath(root, path)
	if !ok && allowMissing {
		transcript, ok = coworkTranscriptForMetadataPath(root, path)
	}
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	return coworkTranscriptMatch(root, transcript)
}

func coworkFindFile(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
	path := coworkFindSourceFile(root, rawID)
	if path == "" {
		return sourceset.SingleFileMatch{}, false
	}
	return coworkTranscriptMatch(root, path)
}

// coworkTranscriptMatch validates a transcript path under root and builds a
// match carrying the project hint read from the session's metadata. It
// reproduces the legacy SourceRef checks.
func coworkTranscriptMatch(root, path string) (sourceset.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if _, ok := parser.RelUnder(root, path); !ok {
		return sourceset.SingleFileMatch{}, false
	}
	metaPath := coworkMetaPathForTranscript(path)
	if metaPath == "" {
		return sourceset.SingleFileMatch{}, false
	}
	if !isCoworkTranscriptPath(root, path) {
		return sourceset.SingleFileMatch{}, false
	}
	return sourceset.SingleFileMatch{
		Path:        path,
		ProjectHint: coworkProjectName(readCoworkMeta(metaPath)),
	}, true
}

func coworkTranscriptMatchStrict(
	root, path string,
) (sourceset.SingleFileMatch, bool, error) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if _, ok := parser.RelUnder(root, path); !ok {
		return sourceset.SingleFileMatch{}, false, nil
	}
	metaPath := coworkMetaPathForTranscript(path)
	if metaPath == "" || !isCoworkTranscriptPath(root, path) {
		return sourceset.SingleFileMatch{}, false, nil
	}
	meta, err := readCoworkMetaStrict(metaPath)
	if err != nil {
		return sourceset.SingleFileMatch{}, false, err
	}
	return sourceset.SingleFileMatch{
		Path: path, ProjectHint: coworkProjectName(meta),
	}, true, nil
}

func coworkFingerprintSource(
	ctx context.Context, src sourceset.SingleFileSource,
) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", src.Path,
		)
	}
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: CoworkSessionMtime(src.Path, info.ModTime().UnixNano()),
		Hash:    hash,
	}, nil
}

func coworkParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	results, excluded, err := parseCoworkSession(ctx, src.Path, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if req.Fingerprint.Hash != "" {
		for i := range results {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}
	return results, excluded, nil
}

func isCoworkTranscriptPath(root, path string) bool {
	rel, ok := parser.RelUnder(root, path)
	if !ok || filepath.Ext(path) != ".jsonl" {
		return false
	}
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	n := len(parts)
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if n >= 5 && parts[n-4] == ".claude" && parts[n-3] == "projects" {
		return parser.IsValidSessionID(base)
	}
	if !strings.Contains(sep+rel, sep+".claude"+sep+"projects"+sep) ||
		!slices.Contains(parts, "subagents") {
		return false
	}
	return strings.HasPrefix(base, "agent-")
}

func coworkTranscriptForMetadataPath(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok || !isCoworkMetaFileName(filepath.Base(rel)) {
		return "", false
	}
	sessionDir := strings.TrimSuffix(path, ".json")
	resolvedSessionDir, err := filepath.EvalSymlinks(sessionDir)
	if err != nil {
		return "", false
	}
	projectsDir := filepath.Join(sessionDir, ".claude", "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return "", false
	}
	var found string
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, projectsDir) {
			continue
		}
		projectDir := filepath.Join(projectsDir, entry.Name())
		files, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir() {
				continue
			}
			name := file.Name()
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			stem := strings.TrimSuffix(name, ".jsonl")
			if !parser.IsValidSessionID(stem) || strings.HasPrefix(stem, "agent-") {
				continue
			}
			candidate := filepath.Join(projectDir, name)
			if !validCoworkMainTranscriptCandidate(resolvedSessionDir, candidate) {
				continue
			}
			if found != "" {
				return "", false
			}
			found = candidate
		}
	}
	return found, found != ""
}

func validCoworkMainTranscriptCandidate(resolvedSessionDir, candidate string) bool {
	if !parser.IsRegularFile(candidate) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	return parser.IsContainedIn(resolved, resolvedSessionDir)
}

// coworkFindSourceFile locates a cowork transcript by its raw session ID
// (the cliSessionId or "agent-<id>" subagent id, with the "cowork:" prefix
// already stripped).
func coworkFindSourceFile(root, sessionID string) string {
	if !parser.IsValidSessionID(sessionID) {
		return ""
	}
	target := sessionID + ".jsonl"
	var found string
	walkCoworkSessions(root, func(transcript string) {
		if found == "" && filepath.Base(transcript) == target {
			found = transcript
		}
	})
	return found
}

// classifyCoworkPath reports whether a changed path under a cowork root is a
// cowork session transcript (main or subagent) or its sibling metadata file,
// and returns the transcript file that should be (re)parsed. Metadata changes
// (e.g. a title rename) resolve to the session's main transcript so the rename
// is picked up.
func classifyCoworkPath(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return "", false
	}
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	n := len(parts)
	base := parts[n-1]

	if strings.HasSuffix(base, ".jsonl") {
		// Must live under a .claude/projects/ subtree.
		marker := sep + ".claude" + sep + "projects" + sep
		if !strings.Contains(sep+rel, marker) {
			return "", false
		}
		stem := strings.TrimSuffix(base, ".jsonl")
		if strings.HasPrefix(stem, "agent-") {
			// Subagent transcript: <enc>/<cli>/subagents/**/agent-*.jsonl.
			if slices.Contains(parts, "subagents") {
				return path, true
			}
			return "", false
		}
		// Main transcript: <enc>/<cliSessionId>.jsonl directly under projects.
		if n >= 5 && parts[n-4] == ".claude" && parts[n-3] == "projects" &&
			parser.IsValidSessionID(stem) {
			return path, true
		}
		return "", false
	}

	// Metadata: <orgId>/<workspaceId>/local_<uuid>.json
	if isCoworkMetaFileName(base) {
		meta := readCoworkMeta(path)
		if meta.CliSessionID == "" {
			return "", false
		}
		sessionDir := strings.TrimSuffix(path, ".json")
		if main, _ := resolveCoworkSession(
			sessionDir, string(meta.CliSessionID),
		); main != "" {
			return main, true
		}
	}
	return "", false
}

func coworkProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilitySupported,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilitySupported,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
	}
}
