package parser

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
	"go.kenn.io/agentsview/internal/rawpath"
)

var (
	_ RawCaptureProvider                = (*piProvider)(nil)
	_ StreamingRawCaptureSourceProvider = (*piProvider)(nil)
	_ RawCaptureSourceProvider          = (*piProvider)(nil)
)

// IsPiRawCaptureAgent reports whether agent belongs to the Pi-family providers
// enabled for hosted raw capture (excluding Direct API).
func IsPiRawCaptureAgent(agent AgentType) bool {
	switch agent {
	case AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent:
		return true
	default:
		return false
	}
}

func (p *piProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(SourceRef) error,
) (bool, error) {
	if p.Caps.RawCapture.Support != CapabilitySupported {
		return false, UnsupportedProviderFeatureError{
			Provider: p.Def.Type,
			Feature:  ProviderFeatureRawCapture,
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ctx = withRawCaptureStreamingTraversal(ctx)
	var incomplete error
	var completedRoots []string
	for _, root := range p.sources.roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		if isS3URI(root) {
			continue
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
		// Guard recursive symlink traversal against directory cycles and escapes
		// outside the configured root.
		confined := withStreamingDirectoryReader(ctx, func(readCtx context.Context, dir string, yieldEntry func(os.DirEntry) error) error {
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return err
			}
			if !rawCapturePathWithin(canonicalRoot, resolved) {
				warnPiRawSkip(p.Def.Type, dir, fmt.Sprintf(
					"points outside configured root %s; remove the symlink or point it inside %s",
					root, root,
				))
				return rawCaptureOmittedSourceError{reason: "pi raw discovery directory escapes its configured root"}
			}
			if active[resolved] {
				warnPiRawSkip(p.Def.Type, dir, fmt.Sprintf(
					"symlink cycle inside configured root %s; remove the symlink",
					root,
				))
				return rawCaptureOmittedSourceError{reason: "pi raw discovery directory contains a symlink cycle"}
			}
			active[resolved] = true
			defer delete(active, resolved)
			return reader(readCtx, dir, yieldEntry)
		})
		err = p.sources.discoverDirEach(confined, root, root, func(source SourceRef) error {
			src, ok := source.Opaque.(JSONLSource)
			if !ok {
				return invalidRawCapturePlan("pi raw source has no physical path")
			}
			resolved, resolveErr := filepath.EvalSymlinks(src.Path)
			if resolveErr == nil {
				if _, within := relUnder(canonicalRoot, resolved); !within {
					warnPiRawSkip(p.Def.Type, src.Path, fmt.Sprintf(
						"points outside configured root %s; remove the symlink or point it inside %s",
						root, root,
					))
					resolveErr = rawCaptureOmittedSourceError{reason: "pi raw source escapes its configured root"}
				}
			}
			if resolveErr != nil {
				unsafeSources = errors.Join(unsafeSources, incompleteDiscoveryScope(
					p.Def.Type, DiscoveryScope{Root: root, Path: src.Path}, "resolve pi raw source", resolveErr,
				))
				return nil
			}
			// Only a completed traversal proves that an earlier overlapping root
			// already covered this source. An incomplete parent scan may leave a
			// nested configured root as the only route to its transcripts.
			for _, earlier := range completedRoots {
				if p.sources.pathAllowedByRoot(earlier, src.Path) &&
					p.sources.pathIncluded(earlier, src.Path) &&
					p.sources.sourcePathAllowedByDescendPath(earlier, src.Path) {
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
		if cause, ok := discoveryYieldCause(err); ok {
			return false, errors.Join(incomplete, cause)
		}
		rootErr, isIncomplete := rawCaptureIncompleteRootError(p.Def.Type, root, err)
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
func warnPiRawSkip(provider AgentType, path, reason string) {
	log.Printf("%s: raw capture skipped %s: %s", provider, path, reason)
}

func (p *piProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if p.Caps.RawCapture.Support != CapabilitySupported {
		return p.SourcesForChangedPath(ctx, req)
	}
	// Raw custody includes invalid physical bytes; normalized discovery still filters headers.
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil || len(sources) == 0 {
		return sources, err
	}
	filtered := sources[:0]
	for _, source := range sources {
		src, ok := source.Opaque.(JSONLSource)
		if !ok {
			continue
		}
		canonicalRoot, rootErr := filepath.EvalSymlinks(src.Root)
		resolved, pathErr := filepath.EvalSymlinks(src.Path)
		if pathErr != nil {
			if errors.Is(pathErr, fs.ErrNotExist) && jsonlMissingPathFallbackAllowed(req) {
				filtered = append(filtered, source)
			}
			continue
		}
		if rootErr != nil {
			continue
		}
		if _, within := relUnder(canonicalRoot, resolved); !within {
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

func (p *piProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	if p.Caps.RawCapture.Support != CapabilitySupported {
		return RawCapturePlan{}, UnsupportedProviderFeatureError{
			Provider: p.Def.Type,
			Feature:  ProviderFeatureRawCapture,
		}
	}
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(JSONLSource)
	if !ok || src.Root == "" || src.Path == "" {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is not a discovered local transcript")
	}
	if !slices.Contains(p.sources.roots, src.Root) ||
		!p.sources.pathAllowedByRoot(src.Root, src.Path) ||
		!p.sources.pathIncluded(src.Root, src.Path) ||
		!p.sources.sourcePathAllowedByDescendPath(src.Root, src.Path) {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is outside its configured layout")
	}
	canonicalRoot, err := filepath.EvalSymlinks(src.Root)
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
			_, underRoot := relUnder(cleanRoot, filepath.Clean(candidate))
			_, underCanonical := relUnder(canonicalRoot, filepath.Clean(candidate))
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
		rel, inConfiguredRoot := relUnder(cleanRoot, cleanCandidate)
		resolvedRel, resolvedUnder := relUnder(canonicalRoot, resolved)
		if !inConfiguredRoot || !info.Mode().IsRegular() || !resolvedUnder {
			if isPrimary {
				readErr = invalidRawCapturePlan("pi primary is outside its configured root or is not a regular file")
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
				readErr = invalidRawCapturePlan("pi primary path is invalid")
				return "", false
			}
			seen[logical] = true
			plan.Entries = append(plan.Entries, RawCaptureEntry{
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
			plan.Entries = append(plan.Entries, RawCaptureEntry{
				Path:       logical,
				LocalPath:  resolved,
				Appendable: true,
			})
		}
		return header, valid
	}

	read := piHeaderLookup(func(candidate string) (string, bool) {
		return readWith(candidate, scanPiSessionHeaderStrict)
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

// parentHeaderLookup preserves local parent resolution, while hosted replay and
// remote imports confine reads to verified entries beneath their roots using
// os.Root.
func (p *piProvider) parentHeaderLookup(ctx context.Context, resolve func(string) (string, bool)) piHeaderLookup {
	return func(target string) (string, bool) {
		if resolve != nil {
			if local, ok := resolve(target); ok {
				target = local
			}
		}
		if p.Config.PathRewriter == nil {
			return piSessionHeader(ctx, target)
		}
		for _, root := range p.Config.Roots {
			rel, ok := relUnder(root, target)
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
