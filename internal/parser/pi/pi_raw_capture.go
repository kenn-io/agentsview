package pi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/rawpath"
)

var (
	_ parser.RawCaptureProvider                = (*piProvider)(nil)
	_ parser.StreamingRawCaptureSourceProvider = (*piProvider)(nil)
	_ parser.RawCaptureSourceProvider          = (*piProvider)(nil)
)

func (p *piProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	if p.Caps.RawCapture.Support != parser.CapabilitySupported {
		return false, parser.UnsupportedProviderFeatureError{
			Provider: p.Def.Type,
			Feature:  parser.ProviderFeatureRawCapture,
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ctx = parser.WithRawCaptureStreamingTraversal(ctx)
	var incomplete error
	var completedRoots []string
	for _, root := range p.sources.Roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		if parser.IsS3URI(root) {
			continue
		}
		info, err := os.Stat(root)
		if err == nil && !info.IsDir() {
			err = errors.New("raw capture root is not a directory")
		}
		if err != nil {
			incomplete = errors.Join(
				incomplete,
				parser.IncompleteDiscoveryError(p.Def.Type, "stat raw capture root", err),
			)
			continue
		}
		canonicalRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			rootErr, isIncomplete := parser.RawCaptureIncompleteRootError(p.Def.Type, root, err)
			if !isIncomplete {
				return false, errors.Join(incomplete, err)
			}
			incomplete = errors.Join(incomplete, rootErr)
			continue
		}
		reader := ctx.Value(parser.StreamingDirectoryReaderContextKey{}).(parser.StreamingDirectoryReader)
		active := map[string]bool{}
		var unsafeSources error
		// Guard recursive symlink traversal against directory cycles and escapes
		// outside the configured root.
		confined := parser.WithStreamingDirectoryReader(ctx, func(readCtx context.Context, dir string, yieldEntry func(os.DirEntry) error) error {
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return err
			}
			if !parser.RawCapturePathWithin(canonicalRoot, resolved) {
				warnPiRawSkip(p.Def.Type, dir, fmt.Sprintf(
					"points outside configured root %s; remove the symlink or point it inside %s",
					root, root,
				))
				return parser.RawCaptureOmittedSourceError{Reason: "pi raw discovery directory escapes its configured root"}
			}
			if active[resolved] {
				warnPiRawSkip(p.Def.Type, dir, fmt.Sprintf(
					"symlink cycle inside configured root %s; remove the symlink",
					root,
				))
				return parser.RawCaptureOmittedSourceError{Reason: "pi raw discovery directory contains a symlink cycle"}
			}
			active[resolved] = true
			defer delete(active, resolved)
			return reader(readCtx, dir, yieldEntry)
		})
		err = p.sources.DiscoverDirEach(confined, root, root, func(source parser.SourceRef) error {
			src, ok := source.Opaque.(sourceset.JSONLSource)
			if !ok {
				return parser.InvalidRawCapturePlan("pi raw source has no physical path")
			}
			resolved, resolveErr := filepath.EvalSymlinks(src.Path)
			if resolveErr == nil {
				if _, within := parser.RelUnder(canonicalRoot, resolved); !within {
					warnPiRawSkip(p.Def.Type, src.Path, fmt.Sprintf(
						"points outside configured root %s; remove the symlink or point it inside %s",
						root, root,
					))
					resolveErr = parser.RawCaptureOmittedSourceError{Reason: "pi raw source escapes its configured root"}
				}
			}
			if resolveErr != nil {
				unsafeSources = errors.Join(unsafeSources, parser.IncompleteDiscoveryScope(
					p.Def.Type, parser.DiscoveryScope{Root: root, Path: src.Path}, "resolve pi raw source", resolveErr,
				))
				return nil
			}
			// Only a completed traversal proves that an earlier overlapping root
			// already covered this source. An incomplete parent scan may leave a
			// nested configured root as the only route to its transcripts.
			for _, earlier := range completedRoots {
				if p.sources.PathAllowedByRoot(earlier, src.Path) &&
					p.sources.PathIncluded(earlier, src.Path) &&
					p.sources.SourcePathAllowedByDescendPath(earlier, src.Path) {
					return nil
				}
			}
			return yield(source)
		})
		err = errors.Join(err, unsafeSources)
		if err == nil {
			completedRoots = append(completedRoots, root)
			continue
		}
		if cause, ok := parser.DiscoveryYieldCause(err); ok {
			return false, errors.Join(incomplete, cause)
		}
		rootErr, isIncomplete := parser.RawCaptureIncompleteRootError(p.Def.Type, root, err)
		if !isIncomplete {
			return false, errors.Join(incomplete, err)
		}
		incomplete = errors.Join(incomplete, rootErr)
	}
	return incomplete == nil, incomplete
}

// warnPiRawSkip tells the user why discovery skipped an unsafe symlink.
// Backfill output, JSON progress, and checkpoints omit local paths, so this
// stderr warning is where the provider, offending path, and remedy appear.
func warnPiRawSkip(provider parser.AgentType, path, reason string) {
	log.Printf("%s: raw capture skipped %s: %s", provider, path, reason)
}

func (p *piProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if p.Caps.RawCapture.Support != parser.CapabilitySupported {
		return p.SourcesForChangedPath(ctx, req)
	}
	// Raw custody includes invalid physical bytes; normalized discovery still filters headers.
	var sources []parser.SourceRef
	if p.Def.Type == parser.AgentOMO {
		sources = p.omoSourcesForTaskMetadataPath(ctx, req)
	}
	if len(sources) == 0 {
		var err error
		sources, err = p.sources.SourcesForChangedPath(ctx, req)
		if err != nil || len(sources) == 0 {
			return sources, err
		}
	}
	// When a Prime Agent parent session updates (e.g. appending
	// child_usage_attributed), also recapture its artifact children so their
	// _prime_parent sidecar stays current in hosted replay.
	if p.Def.Type == parser.AgentPrimeAgent && len(sources) > 0 {
		sources = p.appendPrimeArtifactChildren(ctx, sources)
	}
	filtered := sources[:0]
	for _, source := range sources {
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok {
			continue
		}
		canonicalRoot, rootErr := filepath.EvalSymlinks(src.Root)
		resolved, pathErr := filepath.EvalSymlinks(src.Path)
		if pathErr != nil {
			if errors.Is(pathErr, fs.ErrNotExist) && sourceset.JSONLMissingPathFallbackAllowed(req) {
				filtered = append(filtered, source)
			}
			continue
		}
		if rootErr != nil {
			continue
		}
		if _, within := parser.RelUnder(canonicalRoot, resolved); !within {
			// Returning no source routes the watch event to audit, where discovery
			// skips the symlink as incomplete while healthy siblings still upload.
			warnPiRawSkip(p.Def.Type, src.Path, fmt.Sprintf(
				"points outside configured root %s; remove the symlink or point it inside %s",
				src.Root, src.Root,
			))
			continue
		}
		filtered = append(filtered, source)
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	return filtered, nil
}

func (p *piProvider) PlanRawCapture(ctx context.Context, source parser.SourceRef) (parser.RawCapturePlan, error) {
	if p.Caps.RawCapture.Support != parser.CapabilitySupported {
		return parser.RawCapturePlan{}, parser.UnsupportedProviderFeatureError{
			Provider: p.Def.Type,
			Feature:  parser.ProviderFeatureRawCapture,
		}
	}
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(sourceset.JSONLSource)
	if !ok || src.Root == "" || src.Path == "" {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("pi source is not a discovered local transcript")
	}
	if !slices.Contains(p.sources.Roots, src.Root) ||
		!p.sources.PathAllowedByRoot(src.Root, src.Path) ||
		!p.sources.PathIncluded(src.Root, src.Path) ||
		!p.sources.SourcePathAllowedByDescendPath(src.Root, src.Path) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("pi source is outside its configured layout")
	}
	canonicalRoot, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		return parser.RawCapturePlan{}, err
	}
	directory, err := os.OpenRoot(src.Root)
	if err != nil {
		return parser.RawCapturePlan{}, err
	}
	defer directory.Close()

	plan := parser.RawCapturePlan{ConfiguredRoot: src.Root, CaptureRoot: src.Root, SourceKey: source.Key}
	seen := map[string]bool{}
	filePaths, directoryPaths := map[string]string{}, map[string]string{}
	cleanRoot := filepath.Clean(src.Root)
	var readErr error

	// Primary files are recorded before scanning so malformed transcripts stay
	// captured. Dependencies are confined via EvalSymlinks + os.Root, scanned
	// first, and added only when they carry a valid Pi session header; unreadable
	// or cyclic dependencies are dropped without failing the primary capture.
	readWith := func(candidate string, scan func(io.Reader) (string, bool, error)) (string, bool) {
		if readErr != nil {
			return "", false
		}
		isPrimary := len(plan.Entries) == 0
		if resolver := p.Config.StoredPathResolver; resolver != nil {
			if local, ok := resolver(candidate); ok {
				candidate = local
			}
		}
		// Hosted replay must never probe outside the materialized root.
		if p.Config.PathRewriter != nil {
			_, underRoot := parser.RelUnder(cleanRoot, filepath.Clean(candidate))
			_, underCanonical := parser.RelUnder(canonicalRoot, filepath.Clean(candidate))
			if !underRoot && !underCanonical {
				return "", false
			}
		}
		if err := ctx.Err(); err != nil {
			readErr = err
			return "", false
		}
		info, err := os.Stat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		if err != nil {
			if isPrimary {
				readErr = err
			}
			return "", false
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if isPrimary {
				readErr = err
			}
			return "", false
		}
		cleanCandidate := filepath.Clean(candidate)
		if !isPrimary && cleanCandidate != candidate {
			// Skip unclean references (including symlink/.. decoys) that lexical
			// replay lookup cannot resolve identically.
			return "", false
		}
		rel, inConfiguredRoot := parser.RelUnder(cleanRoot, cleanCandidate)
		resolvedRel, resolvedUnder := parser.RelUnder(canonicalRoot, resolved)
		if !inConfiguredRoot || !info.Mode().IsRegular() || !resolvedUnder {
			if isPrimary {
				readErr = parser.InvalidRawCapturePlan("pi primary is outside its configured root or is not a regular file")
			}
			return "", false
		}
		logical := filepath.ToSlash(rel)
		if !isPrimary {
			key := strings.ReplaceAll(source.Key, `\`, "/")
			// The primary is the longest suffix of its source key under the root;
			// omit a dependency whose path would supersede it in manifest matching.
			if len(logical) > len(plan.Entries[0].Path) && strings.HasSuffix(key, "/"+logical) {
				return "", false
			}
			if rawpath.Validate(logical, rawpath.DefaultMaxBytes) != nil {
				return "", false
			}
		}
		if isPrimary {
			if rawpath.ClaimEntry(logical, filePaths, directoryPaths) != nil {
				readErr = parser.InvalidRawCapturePlan("pi primary path is invalid")
				return "", false
			}
			seen[logical] = true
			plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
				Path:       logical,
				LocalPath:  resolved,
				Appendable: true,
			})
		}
		// Open the canonical relative path through os.Root so in-root absolute
		// symlinks remain readable while symlink escapes are kernel-blocked.
		file, err := directory.Open(resolvedRel)
		if err != nil {
			if isPrimary {
				readErr = err
			}
			return "", false
		}
		defer file.Close()
		header, valid, err := scan(ctxio.Reader{Context: ctx, Reader: file})
		if err != nil && !errors.Is(err, bufio.ErrTooLong) {
			if isPrimary || ctx.Err() != nil {
				readErr = err
			}
			return "", false
		}
		if !isPrimary && !seen[logical] {
			if !valid || !gjson.Valid(header) {
				return "", false
			}
			if rawpath.ClaimEntry(logical, filePaths, directoryPaths) != nil {
				return "", false
			}
			seen[logical] = true
			plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
				Path:       logical,
				LocalPath:  resolved,
				Appendable: true,
			})
		}
		return header, valid
	}

	read := PiHeaderLookup(func(candidate string) (string, bool) {
		return readWith(candidate, scanPiSessionHeaderStrict)
	})
	header, valid := readWith(src.Path, scanPiSessionHeader)
	if valid && gjson.Valid(header) {
		resolvePiLineage(src.Path, header, p.Def.Type, p.Def.IDPrefix, read, p.Config.StoredPathResolver)
	}
	// Capture a Prime Agent artifact child's parent transcript as a sidecar
	// dependency so hosted replay evaluates child_usage_attributed identically
	// to local sync even when the parent lives in a sibling sessions directory.
	if p.Def.Type == parser.AgentPrimeAgent && readErr == nil {
		if artifactsDir, parentRawID, ok := primeAgentArtifactParentForRoots(src.Path, p.sources.Roots); ok {
			parentAttributed := false
			if parentPath, found := findPrimeParentFile(
				ctx, artifactsDir, parentRawID, p.sources.Roots,
				p.Config.StoredPathResolver, p.Config.PathRewriter != nil,
			); found {
				if resolved, evalErr := filepath.EvalSymlinks(parentPath); evalErr == nil {
					if info, statErr := os.Stat(resolved); statErr == nil && info.Mode().IsRegular() {
						parentDir := filepath.Dir(resolved)
						if parentRootFS, openErr := os.OpenRoot(parentDir); openErr == nil {
							if f, fErr := parentRootFS.Open(filepath.Base(resolved)); fErr == nil {
								hdr, hdrOK, _ := scanPiSessionHeaderStrict(ctxio.Reader{Context: ctx, Reader: f})
								_ = f.Close()
								if hdrOK && gjson.Valid(hdr) {
									if matched, _, attr := piInspectPrimeParentFile(ctx, resolved, parentRawID, nil); matched && len(attr.Entries) > 0 && attr.TotalDelta.NonZero() {
										parentAttributed = true
									}
									logical := primeCapturedParentDirName + "/" + parentRawID + ".jsonl"
									if relArt, under := parser.RelUnder(cleanRoot, filepath.Clean(artifactsDir)); under && relArt != "." {
										logical = filepath.ToSlash(filepath.Join(relArt, primeCapturedParentDirName, parentRawID+".jsonl"))
									}
									if !seen[logical] &&
										rawpath.Validate(logical, rawpath.DefaultMaxBytes) == nil &&
										rawpath.ClaimEntry(logical, filePaths, directoryPaths) == nil {
										seen[logical] = true
										if !parser.RawCapturePathWithin(cleanRoot, resolved) &&
											!parser.RawCapturePathWithin(canonicalRoot, resolved) &&
											!slices.Contains(plan.SidecarRoots, parentDir) {
											plan.SidecarRoots = append(plan.SidecarRoots, parentDir)
										}
										plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
											Path:       logical,
											LocalPath:  resolved,
											Appendable: false,
										})
									}
								}
							}
							_ = parentRootFS.Close()
						}
					}
				}
			}
			// Capture sibling child transcripts under <artifactsDir>/<parentRawID>
			// when the parent attributes child usage so hosted replay allocates
			// the parent's attribution budget across the same sibling set as local sync.
			if parentAttributed {
				cleanPrimary := filepath.Clean(src.Path)
				parentArtifactsDir := filepath.Join(artifactsDir, parentRawID)
				if childDirs, err := os.ReadDir(parentArtifactsDir); err == nil {
					for _, childDir := range childDirs {
						if err := ctx.Err(); err != nil {
							readErr = err
							break
						}
						if !childDir.IsDir() || childDir.Name() == primeCapturedParentDirName {
							continue
						}
						subDir := filepath.Join(parentArtifactsDir, childDir.Name())
						files, err := os.ReadDir(subDir)
						if err != nil {
							continue
						}
						for _, entry := range files {
							if err := ctx.Err(); err != nil {
								readErr = err
								break
							}
							if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
								continue
							}
							candidate := filepath.Clean(filepath.Join(subDir, entry.Name()))
							if candidate == cleanPrimary {
								continue
							}
							info, statErr := os.Stat(candidate)
							if statErr != nil || !info.Mode().IsRegular() {
								continue
							}
							resolved, evalErr := filepath.EvalSymlinks(candidate)
							if evalErr != nil {
								continue
							}
							rel, inRoot := parser.RelUnder(cleanRoot, candidate)
							resolvedRel, resolvedUnder := parser.RelUnder(canonicalRoot, resolved)
							if !inRoot || !resolvedUnder {
								continue
							}
							logical := filepath.ToSlash(rel)
							if seen[logical] {
								continue
							}
							key := strings.ReplaceAll(source.Key, `\`, "/")
							if len(logical) > len(plan.Entries[0].Path) && strings.HasSuffix(key, "/"+logical) {
								continue
							}
							if rawpath.Validate(logical, rawpath.DefaultMaxBytes) != nil {
								continue
							}
							file, openErr := directory.Open(resolvedRel)
							if openErr != nil {
								continue
							}
							hdr, hdrOK, scanErr := scanPiSessionHeaderStrict(ctxio.Reader{Context: ctx, Reader: file})
							_ = file.Close()
							if scanErr != nil && !errors.Is(scanErr, bufio.ErrTooLong) {
								if ctx.Err() != nil {
									readErr = scanErr
									break
								}
								continue
							}
							if !hdrOK || !gjson.Valid(hdr) {
								continue
							}
							if rawpath.ClaimEntry(logical, filePaths, directoryPaths) != nil {
								continue
							}
							seen[logical] = true
							plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
								Path:       logical,
								LocalPath:  resolved,
								Appendable: false,
							})
						}
					}
				}
			}
		}
	}
	// Capture OMO senpi-task sidecar metadata (<stateDir>/tasks/<taskId>.json)
	// alongside delegated child transcripts so hosted replay preserves parent
	// linkage and task title.
	if p.Def.Type == parser.AgentOMO && readErr == nil {
		if stateDir, taskID, ok := omoDelegatedTaskInfo(src.Path); ok {
			recordPath := filepath.Join(stateDir, "tasks", taskID+".json")
			if resolver := p.Config.StoredPathResolver; resolver != nil {
				if local, found := resolver(recordPath); found {
					recordPath = local
				}
			}
			cleanRecord := filepath.Clean(recordPath)
			if rel, inRoot := parser.RelUnder(cleanRoot, cleanRecord); inRoot {
				if info, statErr := os.Stat(cleanRecord); statErr == nil && info.Mode().IsRegular() {
					if resolved, evalErr := filepath.EvalSymlinks(cleanRecord); evalErr == nil {
						if resolvedRel, resolvedUnder := parser.RelUnder(canonicalRoot, resolved); resolvedUnder {
							logical := filepath.ToSlash(rel)
							if !seen[logical] && rawpath.Validate(logical, rawpath.DefaultMaxBytes) == nil {
								if file, openErr := directory.Open(resolvedRel); openErr == nil {
									data, readDataErr := io.ReadAll(ctxio.Reader{Context: ctx, Reader: file})
									_ = file.Close()
									if readDataErr == nil && gjson.ValidBytes(data) &&
										rawpath.ClaimEntry(logical, filePaths, directoryPaths) == nil {
										seen[logical] = true
										plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
											Path:       logical,
											LocalPath:  resolved,
											Appendable: false,
										})
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if readErr != nil {
		return parser.RawCapturePlan{}, readErr
	}
	if len(plan.Entries) == 0 {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("pi primary is missing")
	}
	return plan, nil
}

// parentHeaderLookup preserves local parent resolution, while hosted replay and
// remote imports confine reads to verified entries beneath their roots using
// os.Root.
func (p *piProvider) parentHeaderLookup(ctx context.Context, resolve func(string) (string, bool)) PiHeaderLookup {
	return func(target string) (string, bool) {
		if resolve != nil {
			if local, ok := resolve(target); ok {
				target = local
			}
		}
		if p.Config.PathRewriter == nil {
			return PiSessionHeader(ctx, target)
		}
		for _, root := range p.Config.Roots {
			rel, ok := parser.RelUnder(root, target)
			if !ok {
				continue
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
			header, ok, _ := scanPiSessionHeaderStrict(ctxio.Reader{Context: ctx, Reader: file})
			return header, ok
		}
		return "", false
	}
}

func (p *piProvider) sidecarLookup(ctx context.Context, resolve func(string) (string, bool)) piSidecarReader {
	if p.Config.PathRewriter == nil {
		return nil
	}
	return func(target string) ([]byte, bool) {
		if ctx.Err() != nil {
			return nil, false
		}
		if resolve != nil {
			if local, ok := resolve(target); ok {
				target = local
			}
		}
		for _, root := range p.Config.Roots {
			rel, ok := parser.RelUnder(root, target)
			if !ok {
				continue
			}
			directory, err := os.OpenRoot(root)
			if err != nil {
				return nil, false
			}
			defer directory.Close()
			file, err := directory.Open(rel)
			if err != nil {
				return nil, false
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return nil, false
			}
			data, err := io.ReadAll(ctxio.Reader{Context: ctx, Reader: file})
			if err != nil {
				return nil, false
			}
			return data, true
		}
		return nil, false
	}
}
