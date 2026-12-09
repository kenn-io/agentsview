package parser

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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

// piRecordedEntry reports whether a read under a path rewriter may open path.
// resolve is the stored-path resolver supplied with that parse or plan. Raw
// replay and archive reparses resolve only manifest entries, so path must
// rewrite to its stored path and resolve back to itself: any other spelling,
// including one a case-insensitive host would open, is not an entry, and
// replay depends on the manifest rather than the host's filesystem. A legacy
// remote import maps its whole copied tree the same way, so its files stay
// readable. Without a resolver there are no recorded paths to match, and files
// under the roots are read as before.
func piRecordedEntry(rewrite func(string) string, resolve func(string) (string, bool), path string) bool {
	if resolve == nil {
		return true
	}
	local, ok := resolve(rewrite(path))
	return ok && filepath.Clean(local) == filepath.Clean(path)
}

// claimPiEntry claims logical beside the entries a plan already holds. Beyond
// rawpath.ClaimEntry's collisions, a directory spelled differently from the
// same directory of an earlier entry is rejected: a case-insensitive server
// would merge the two directories, a case-sensitive one would not. The maps
// change only when the claim succeeds.
func claimPiEntry(logical string, filePaths, directoryPaths, directorySpellings map[string]string) bool {
	var directories []string
	for i := range len(logical) {
		if logical[i] != '/' {
			continue
		}
		directory := logical[:i]
		if spelling, ok := directorySpellings[rawpath.PlatformKey(directory)]; ok && spelling != directory {
			return false
		}
		directories = append(directories, directory)
	}
	if rawpath.ClaimEntry(logical, filePaths, directoryPaths) != nil {
		return false
	}
	for _, directory := range directories {
		directorySpellings[rawpath.PlatformKey(directory)] = directory
	}
	return true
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
	filePaths, directoryPaths, directorySpellings := map[string]string{}, map[string]string{}, map[string]string{}
	// A readable candidate that cannot be recorded beside the claimed entries
	// ends the lineage lookup. Replay would skip it and could resolve a
	// lower-priority candidate that local parsing never reached, so no later
	// candidate is captured and the parent stays unresolved in hosted replay.
	// The primary is always kept.
	unrecordable := false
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
		if err == nil && p.Config.PathRewriter != nil && !piRecordedEntry(p.Config.PathRewriter, p.Config.StoredPathResolver, path) {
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
		// An entry already claimed under this exact spelling is read again.
		if !seen[logical] {
			if unrecordable {
				return "", false
			}
			// Only a captured dependency can require alternate replay roots. A
			// file already captured under this spelling needs none.
			needsAlias := len(plan.Entries) > 0 && alias != "" && alias != filepath.Clean(src.Root) &&
				!slices.Contains(plan.RootAliases, alias)
			// A path the raw manifest contract rejects, or an alternate root
			// spelling the manifest cannot carry, is omitted like any other
			// unmappable dependency, and lineage continues. This precedes alias
			// registration and claims nothing. The primary is validated downstream.
			if len(plan.Entries) > 0 && rawpath.Validate(logical, rawpath.DefaultMaxBytes) != nil {
				return "", false
			}
			if needsAlias && rawpath.ValidateRootAlias(alias) != nil {
				return "", false
			}
			// A file whose path collides with a claimed entry or its directories
			// only by letter case, or that doubles as a claimed directory, cannot
			// be recorded alike on every server. It ends the lookup.
			if !claimPiEntry(logical, filePaths, directoryPaths, directorySpellings) {
				unrecordable = true
				return "", false
			}
			if needsAlias {
				plan.RootAliases = append(plan.RootAliases, alias)
			}
			seen[logical] = true
			// The manifest name is the lexical path replay resolves a stored
			// reference to. The bytes are the confined file the lineage lookup
			// read, so a "link/.." reference captures the file the OS resolved.
			plan.Entries = append(plan.Entries, RawCaptureEntry{Path: logical, LocalPath: resolved, Appendable: true})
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
	lineage := valid && gjson.Valid(header)
	if lineage {
		resolvePiLineage(src.Path, header, p.Def.Type, p.Def.IDPrefix, read, p.Config.StoredPathResolver, p.Config.ParentOmitted)
	}
	if readErr != nil {
		return RawCapturePlan{}, readErr
	}
	// The parent file local parsing selects decides the omission, whatever
	// kept it out of the plan: a letter-case collision, the configured root,
	// or any other unrecordable path. A replayed plan cannot observe it. Its
	// reads stop at cancellation, so a lineage built after it is not trusted.
	selectedParent := ""
	if lineage && p.Config.PathRewriter == nil {
		if err := ctx.Err(); err != nil {
			return RawCapturePlan{}, err
		}
		_, _, _, selectedParent = resolvePiLineage(src.Path, header, p.Def.Type, p.Def.IDPrefix, p.parentHeaderLookup(ctx, nil), nil, false)
		if err := ctx.Err(); err != nil {
			return RawCapturePlan{}, err
		}
	}
	if len(plan.Entries) == 0 {
		return RawCapturePlan{}, invalidRawCapturePlan("pi primary is missing")
	}
	if p.Config.PathRewriter != nil {
		plan.ParentOmitted = p.Config.ParentOmitted
	} else if selectedParent != "" {
		captured, err := piCapturedFile(ctx, plan.Entries, selectedParent)
		if err != nil {
			return RawCapturePlan{}, err
		}
		plan.ParentOmitted = !captured
	}
	return plan, nil
}

// piCapturedFile reports whether a captured entry is the file at path, by
// filesystem identity, so a case spelling or hard link of a captured entry
// counts as captured.
func piCapturedFile(ctx context.Context, entries []RawCaptureEntry, path string) (bool, error) {
	info, err := os.Stat(path)
	// The lookup read it a moment ago; a file gone since is not captured.
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat selected pi parent: %w", err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if claimed, err := os.Stat(entry.LocalPath); err == nil && os.SameFile(claimed, info) {
			return true, nil
		}
	}
	return false, nil
}

// parentHeaderLookup preserves local parent resolution, while remote imports
// can read only captured entries beneath their materialized roots, matched by
// the exact path that resolve, the parse's stored-path resolver, records.
func (p *piProvider) parentHeaderLookup(ctx context.Context, resolve func(string) (string, bool)) piHeaderLookup {
	return func(path string) (string, bool) {
		if resolve != nil {
			if local, ok := resolvePiStoredPath(resolve, path); ok {
				path = local
			}
		}
		if p.Config.PathRewriter == nil {
			return piSessionHeader(ctx, path)
		}
		for _, root := range p.Config.Roots {
			rel, ok := relUnder(root, path)
			if !ok {
				continue
			}
			if !piRecordedEntry(p.Config.PathRewriter, resolve, path) {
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
			header, ok, _ := scanPiSessionHeaderStrict(ctxio.Reader{Context: ctx, Reader: file})
			return header, ok
		}
		return "", false
	}
}
