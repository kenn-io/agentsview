package parser

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/rawpath"
)

var (
	_ RawCaptureProvider                = (*piProvider)(nil)
	_ StreamingRawCaptureSourceProvider = (*piProvider)(nil)
	_ RawCaptureSourceProvider          = (*piProvider)(nil)
)

// Resolve only aliases supplied by the materializer, including equivalent
// client path spellings. Cleaning is lexical and never probes the worker.
func resolvePiStoredPath(resolve func(string) (string, bool), stored string) (string, bool) {
	if local, ok := resolve(stored); ok {
		return local, true
	}
	normalized := strings.ReplaceAll(stored, `\`, "/")
	cleaned := path.Clean(normalized)
	if strings.HasPrefix(normalized, "//") && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	if local, ok := resolve(cleaned); ok {
		return local, true
	}
	return resolve(strings.ReplaceAll(cleaned, "/", `\`))
}

func (p *piProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ctx = withRawCaptureStreamingTraversal(ctx)
	// Unlike ordinary discovery, a missing configured root cannot prove deletions.
	var incomplete error
	var completedRoots []string
	for _, root := range p.sources.roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		info, err := os.Stat(root)
		if err == nil && !info.IsDir() {
			err = errors.New("raw capture root is not a directory")
		}
		if err != nil {
			incomplete = errors.Join(
				incomplete,
				incompleteDiscoveryError(p.Def.Type, "stat raw capture root", err),
			)
			continue
		}
		canonicalRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			rootErr, isIncomplete := rawCaptureIncompleteRootError(p.Def.Type, root, err)
			if !isIncomplete {
				return false, errors.Join(incomplete, err)
			}
			incomplete = errors.Join(incomplete, rootErr)
			continue
		}
		reader := ctx.Value(streamingDirectoryReaderContextKey{}).(streamingDirectoryReader)
		active := map[string]bool{}
		var unsafeSources error
		confined := withStreamingDirectoryReader(ctx, func(readCtx context.Context, dir string, yield func(os.DirEntry) error) error {
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return err
			}
			if resolved != canonicalRoot && !piPathUnderRoot(canonicalRoot, resolved) {
				return invalidRawCapturePlan("pi raw discovery directory escapes its configured root")
			}
			if active[resolved] {
				return invalidRawCapturePlan("pi raw discovery directory contains a symlink cycle")
			}
			active[resolved] = true
			defer delete(active, resolved)
			return reader(readCtx, dir, yield)
		})
		err = p.sources.discoverDirEach(confined, root, root, func(source SourceRef) error {
			src, ok := source.Opaque.(JSONLSource)
			if !ok {
				return invalidRawCapturePlan("pi raw source has no physical path")
			}
			resolved, err := filepath.EvalSymlinks(src.Path)
			if err != nil || !piPathUnderRoot(canonicalRoot, resolved) {
				if err == nil {
					err = invalidRawCapturePlan("pi raw source escapes its configured root")
				}
				unsafeSources = errors.Join(unsafeSources, incompleteDiscoveryScope(
					p.Def.Type, DiscoveryScope{Root: root, Path: src.Path}, "resolve pi raw source", err,
				))
				return nil
			}
			// Only a completed traversal proves that an earlier overlapping root
			// already covered this source. An incomplete parent scan may leave a
			// nested configured root as the only route to its transcripts.
			for _, earlier := range completedRoots {
				if p.sources.pathAllowedByRoot(earlier, src.Path) && p.sources.pathIncluded(earlier, src.Path) && p.sources.sourcePathAllowedByDescendPath(earlier, src.Path) {
					return nil
				}
			}
			return yield(source)
		})
		err = errors.Join(err, unsafeSources)
		if err == nil {
			completedRoots = append(completedRoots, root)
		}
		if err != nil {
			if cause, ok := discoveryYieldCause(err); ok {
				return false, errors.Join(incomplete, cause)
			}
			rootErr, isIncomplete := rawCaptureIncompleteRootError(p.Def.Type, root, err)
			if !isIncomplete {
				return false, errors.Join(incomplete, err)
			}
			incomplete = errors.Join(incomplete, rootErr)
		}
	}
	return incomplete == nil, incomplete
}

func (p *piProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	// Raw custody includes invalid physical bytes; normalized discovery still filters headers.
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	confined := sources[:0]
	for _, source := range sources {
		src, ok := source.Opaque.(JSONLSource)
		if !ok {
			continue
		}
		root, rootErr := filepath.EvalSymlinks(src.Root)
		resolved, pathErr := filepath.EvalSymlinks(src.Path)
		if rootErr == nil && pathErr == nil && piPathUnderRoot(root, resolved) {
			confined = append(confined, source)
		}
	}
	return confined, nil
}

// sameCaseInsensitivePathAlias reports whether two differently cased paths
// resolve through one directory entry at every differing component. Requiring
// one matching entry keeps distinct POSIX names separate even when they are
// hard links to the same file.
func sameCaseInsensitivePathAlias(root, firstRel, secondRel string) bool {
	firstRel = filepath.ToSlash(firstRel)
	secondRel = filepath.ToSlash(secondRel)
	if rawpath.Validate(firstRel, rawpath.DefaultMaxBytes) != nil ||
		rawpath.Validate(secondRel, rawpath.DefaultMaxBytes) != nil {
		return false
	}
	if firstRel == secondRel || !strings.EqualFold(firstRel, secondRel) {
		return false
	}
	firstParts := strings.Split(firstRel, "/")
	secondParts := strings.Split(secondRel, "/")
	if len(firstParts) != len(secondParts) {
		return false
	}
	current := root
	for i, firstPart := range firstParts {
		secondPart := secondParts[i]
		if firstPart == secondPart {
			current = filepath.Join(current, firstPart)
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return false
		}
		matchedName := ""
		matches := 0
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), firstPart) && strings.EqualFold(entry.Name(), secondPart) {
				matchedName = entry.Name()
				matches++
			}
		}
		if matches != 1 {
			return false
		}
		current = filepath.Join(current, matchedName)
	}
	return true
}

// piRootRelative is relUnder for a path that must lie below root. Windows
// compares path elements without regard to case, so a directory on a
// case-sensitive volume that differs from root only by case would otherwise
// count as the root. An exact lexical prefix needs no further check. When the
// spelling of the root prefix differs, the filesystem must identify both
// spellings as one directory.
func piRootRelative(root, candidate string) (string, bool) {
	rel, ok := relUnder(root, candidate)
	if !ok {
		return "", false
	}
	prefix := filepath.Clean(candidate)
	if prefix == filepath.Join(root, rel) {
		return rel, true
	}
	for range strings.SplitSeq(rel, string(filepath.Separator)) {
		prefix = filepath.Dir(prefix)
	}
	if !sameRootDirectory(prefix, filepath.Clean(root)) {
		return "", false
	}
	return rel, true
}

// piPathUnderRoot reports whether candidate is root itself or lies below it by
// the spelling check piRootRelative applies. Discovery and changed-path
// confinement use it so a source that planning would reject never reaches a
// queued capture.
func piPathUnderRoot(root, candidate string) bool {
	if filepath.Clean(candidate) == filepath.Clean(root) {
		return true
	}
	if _, ok := piRootRelative(root, candidate); ok {
		return true
	}
	_, ok := piRawCaptureCaseRootRelative(root, candidate)
	return ok
}

func piRawCaptureRootRelativePath(configuredRoot, canonicalRoot, candidate string) (string, bool) {
	if rel, ok := relUnder(configuredRoot, candidate); ok {
		return rel, true
	}
	return relUnder(canonicalRoot, candidate)
}

// piRawCaptureProjectedAlias maps an absolute reference through an alternate
// spelling of root, the one alias proof for every alternate-root reference.
// Hosted replay resolves a stored reference by cleaning it, then looking up the
// part below a registered root alias. The entry therefore takes the lexical
// name below a verified alias, and only when that cleaned spelling identifies
// the file the raw reference does: a "link/.." reference may clean to another
// file, which must never claim the name.
func piRawCaptureProjectedAlias(root, path string, info os.FileInfo) (string, string, bool) {
	if !filepath.IsAbs(path) {
		return "", "", false
	}
	clean := filepath.Clean(path)
	if clean != path {
		projected, err := os.Stat(clean)
		if err != nil || !os.SameFile(projected, info) {
			return "", "", false
		}
	}
	// The filesystem or drive root is an ancestor too: a root alias may be it.
	for ancestor := filepath.Dir(clean); ; ancestor = filepath.Dir(ancestor) {
		if target, err := filepath.EvalSymlinks(ancestor); err == nil && sameRootDirectory(target, root) {
			rel, ok := relUnder(ancestor, clean)
			return ancestor, rel, ok
		}
		if ancestor == filepath.Dir(ancestor) {
			return "", "", false
		}
	}
}

// piRawCaptureCaseRootRelative returns candidate's path below root when an
// ancestor of candidate spells root with different letter case.
func piRawCaptureCaseRootRelative(root, candidate string) (string, bool) {
	for ancestor := filepath.Dir(candidate); ; {
		if ancestor != root && sameRootDirectory(ancestor, root) {
			return relUnder(ancestor, candidate)
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", false
		}
		ancestor = parent
	}
}

// piUploadedEntry reports whether path names a file below one of roots by its
// exact spelling. Hosted replay materializes each manifest entry at the path
// the client recorded, so every component below the root must match a
// directory entry byte for byte. Hosted lineage reads go through this one
// check: a case-insensitive server would otherwise open a differently cased
// spelling that the client never read, and a case-sensitive server would not,
// so replay would depend on the server's filesystem instead of the manifest.
func piUploadedEntry(path string, roots ...string) bool {
	for _, root := range roots {
		rel, ok := relUnder(root, path)
		if !ok {
			continue
		}
		current := root
		for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
			entries, err := os.ReadDir(current)
			if err != nil || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == part }) {
				return false
			}
			current = filepath.Join(current, part)
		}
		return true
	}
	return false
}

func (p *piProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(JSONLSource)
	if !ok || src.Root == "" || src.Path == "" {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is not a discovered local transcript")
	}
	configured := slices.Contains(p.sources.roots, src.Root)
	if !configured || !p.sources.pathAllowedByRoot(src.Root, src.Path) || !p.sources.pathIncluded(src.Root, src.Path) || !p.sources.sourcePathAllowedByDescendPath(src.Root, src.Path) {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is outside its configured layout")
	}
	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	directory, err := os.OpenRoot(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	defer directory.Close()
	plan := RawCapturePlan{ConfiguredRoot: src.Root, CaptureRoot: src.Root, SourceKey: source.Key}
	seen := map[string]bool{}
	filePaths, directoryPaths := map[string]string{}, map[string]string{}
	structuralParentPath := ""
	switch p.Def.Type {
	case AgentOMP:
		structuralParentPath = filepath.Dir(src.Path) + ".jsonl"
	case AgentPi, AgentOMO:
		if isPiSubagentPath(src.Path) {
			structuralParentPath = piSubagentParentPath(src.Path)
		}
	default:
		// Other Pi-family providers do not use a structural parent path.
	}
	structuralParentLogical := ""
	if rel, ok := relUnder(src.Root, structuralParentPath); ok {
		structuralParentLogical = filepath.ToSlash(rel)
	}
	type capturedFile struct {
		path string
		info os.FileInfo
	}
	var capturedFiles []capturedFile
	var readErr error
	structuralConflict := false
	// OMP reads its structural parent first and never reaches this conflict.
	guardsStructuralName := structuralParentLogical != "" && p.Def.Type != AgentOMP
	// Every file read here is captured before its header is scanned, so custody
	// never depends on the scan. The primary keeps the shared parser's tolerance
	// of oversized records. A parent lookup scans like local and hosted
	// identity lookups, so capture follows the files that replay will probe.
	readWith := func(path string, scan func(io.Reader) (string, bool, error)) (string, bool) {
		if readErr != nil {
			return "", false
		}
		if resolver := p.Config.StoredPathResolver; resolver != nil {
			if local, ok := resolvePiStoredPath(resolver, path); ok {
				path = local
			}
		}
		// An uncaptured client reference is not permission to probe the worker.
		if p.Config.PathRewriter != nil {
			if _, ok := piRawCaptureRootRelativePath(src.Root, root, path); !ok {
				return "", false
			}
		}
		if err := ctx.Err(); err != nil {
			readErr = err
			return "", false
		}
		info, err := os.Stat(path)
		// Replay rebuilds the plan from uploaded entries by their recorded
		// spelling only, so the plan matches the manifest on any server.
		if err == nil && p.Config.PathRewriter != nil && !piUploadedEntry(path, src.Root, root) {
			err = fs.ErrNotExist
		}
		// Hosted replay derives a delegated run from an entry at the structural
		// parent's name, so only the structural parent's own file may claim it.
		// Lineage reads an explicit reference first. A reference that spells that
		// name lexically (through a symlink and "..") but is missing or another
		// file would let replay invent or misbind the relationship, and capturing
		// the real parent beside it would let replay rebind the reference to it.
		// Omit both; hosted falls back to filename identity. Compare the raw
		// spelling: a read spelled exactly as the structural path is that file,
		// and a cleaned comparison would collapse "link/.." and miss the collision.
		// Only the configured spelling counts: a missing file cannot register a
		// root alias, and an existing one must lie under the configured root.
		if guardsStructuralName && !structuralConflict && path != structuralParentPath {
			underRoot := relUnder
			if err == nil {
				underRoot = piRootRelative
			}
			if rel, ok := underRoot(src.Root, path); ok && filepath.ToSlash(rel) == structuralParentLogical {
				parentInfo, parentErr := os.Stat(structuralParentPath)
				structuralConflict = err != nil || parentErr != nil || !os.SameFile(info, parentInfo)
			}
		}
		if os.IsNotExist(err) {
			return "", false
		}
		if err != nil {
			if pathUnderRoot(src.Root, path) {
				readErr = err
			}
			return "", false
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			if pathUnderRoot(src.Root, path) {
				readErr = err
			}
			return "", false
		}
		// A spelling of the root that differs only by letter case resolves
		// beneath the canonical root only when the filesystem agrees.
		if _, ok := piRootRelative(root, resolved); !ok {
			if caseRel, ok := piRawCaptureCaseRootRelative(root, resolved); ok {
				resolved = filepath.Join(root, caseRel)
			}
		}
		rel, inConfiguredRoot := piRootRelative(src.Root, path)
		_, resolvedUnder := piRootRelative(root, resolved)
		alias := ""
		if !inConfiguredRoot && resolvedUnder {
			alias, rel, inConfiguredRoot = piRawCaptureProjectedAlias(root, path, info)
		}
		if !inConfiguredRoot {
			return "", false
		}
		logical := filepath.ToSlash(rel)
		if structuralConflict && logical == structuralParentLogical {
			return "", false
		}
		key := strings.ReplaceAll(source.Key, `\`, "/")
		// The primary is the longest suffix of its source key under the root, so a
		// longer matching dependency path means the first entry is not that primary.
		if len(plan.Entries) > 0 && len(logical) > len(plan.Entries[0].Path) && strings.HasSuffix(key, "/"+logical) {
			return "", false
		}
		if !info.Mode().IsRegular() || !resolvedUnder {
			if len(plan.Entries) == 0 {
				readErr = invalidRawCapturePlan("pi primary is outside its configured root or is not a regular file")
			}
			return "", false
		}
		duplicate := -1
		if !seen[logical] {
			for i, captured := range capturedFiles {
				if rawpath.PlatformKey(captured.path) == rawpath.PlatformKey(logical) &&
					os.SameFile(captured.info, info) && sameCaseInsensitivePathAlias(root, captured.path, logical) {
					duplicate = i
					break
				}
			}
		}
		// Only a captured dependency can require alternate replay roots. A
		// file already captured under another spelling is redundant: hosted
		// replay recovers it from that entry without the alternate root.
		redundantAlias := seen[logical] || duplicate >= 0
		needsAlias := len(plan.Entries) > 0 && alias != "" && alias != filepath.Clean(src.Root) &&
			!redundantAlias && !slices.Contains(plan.RootAliases, alias)
		// A dependency that cannot be represented beside the entries already
		// claimed (a distinct file under the same platform key, or a file that
		// is also a parent directory of another entry, or a path the raw manifest
		// contract rejects, or an alternate root spelling the manifest cannot
		// carry) is omitted like any other unmappable dependency. This must
		// precede alias registration and claim nothing. The primary is validated
		// downstream.
		if !seen[logical] && duplicate < 0 {
			if len(plan.Entries) > 0 && rawpath.Validate(logical, rawpath.DefaultMaxBytes) != nil {
				return "", false
			}
			if needsAlias && rawpath.ValidateRootAlias(alias) != nil {
				return "", false
			}
			if rawpath.ClaimEntry(logical, filePaths, directoryPaths) != nil {
				return "", false
			}
		}
		if needsAlias {
			plan.RootAliases = append(plan.RootAliases, alias)
		}
		if !seen[logical] {
			if duplicate >= 0 {
				// Keep the first manifest spelling. It is the path the local
				// lineage lookup proved, and replay must preserve it when a
				// generated structural lookup finds the same physical file.
				seen[logical] = true
			} else {
				seen[logical] = true
				// The manifest name is the lexical path replay resolves a stored
				// reference to. The bytes are the confined file the lineage lookup
				// read, so a "link/.." reference captures the file the OS resolved.
				plan.Entries = append(plan.Entries, RawCaptureEntry{Path: logical, LocalPath: resolved, Appendable: true})
				capturedFiles = append(capturedFiles, capturedFile{path: logical, info: info})
			}
		}
		// os.Root rejects absolute symlink targets. Open the already validated
		// target beneath the root, retaining the original logical entry name.
		resolvedRel, err := filepath.Rel(root, resolved)
		if err != nil {
			readErr = err
			return "", false
		}
		file, err := directory.Open(resolvedRel)
		if err != nil {
			readErr = err
			return "", false
		}
		defer file.Close()
		header, valid, err := scan(ctxio.Reader{Context: ctx, Reader: file})
		// An oversized record ends a strict scan. It is not a capture failure.
		if err != nil && !errors.Is(err, bufio.ErrTooLong) {
			readErr = err
		}
		return header, valid
	}
	read := piHeaderLookup(func(path string) (string, bool) {
		return readWith(path, scanPiSessionHeaderStrict)
	})
	header, valid := readWith(src.Path, scanPiSessionHeader)
	if valid && gjson.Valid(header) {
		resolvePiLineage(src.Path, header, p.Def.Type, p.Def.IDPrefix, read, p.Config.StoredPathResolver)
	}
	if readErr != nil {
		return RawCapturePlan{}, readErr
	}
	if len(plan.Entries) == 0 {
		return RawCapturePlan{}, invalidRawCapturePlan("pi primary is missing")
	}
	return plan, nil
}

// parentHeaderLookup preserves local parent resolution, while remote imports
// can read only captured entries beneath their materialized roots, matched by
// the exact spelling the client recorded.
func (p *piProvider) parentHeaderLookup(resolve func(string) (string, bool)) piHeaderLookup {
	return func(path string) (string, bool) {
		if resolve != nil {
			if local, ok := resolvePiStoredPath(resolve, path); ok {
				path = local
			}
		}
		if p.Config.PathRewriter == nil {
			return piSessionHeader(path)
		}
		for _, root := range p.Config.Roots {
			rel, ok := relUnder(root, path)
			if !ok {
				continue
			}
			if !piUploadedEntry(path, root) {
				return "", false
			}
			directory, err := os.OpenRoot(root)
			if err != nil {
				return "", false
			}
			defer directory.Close()
			file, err := directory.Open(rel)
			if err != nil {
				return "", false
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return "", false
			}
			// Identity matches local: an oversized record ends the scan and the
			// parent keeps its filename, though its captured bytes stay available.
			header, ok, _ := scanPiSessionHeaderStrict(file)
			return header, ok
		}
		return "", false
	}
}
