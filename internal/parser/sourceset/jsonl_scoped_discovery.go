package sourceset

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"go.kenn.io/agentsview/internal/parser"
)

// DiscoverScopesEach traverses requested proof paths while retaining configured
// roots in every source identity. Unrequested siblings are not inspected.
func (s JSONLSourceSet) DiscoverScopesEach(
	ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error,
) error {
	return s.discoverEach(ctx, func(root string) []string {
		return s.scopedDiscoveryPaths(root, scopes)
	}, yield)
}

func (s JSONLSourceSet) discoverEach(
	ctx context.Context, pathsForRoot func(string) []string, yield func(parser.SourceRef) error,
) error {
	var incomplete error
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		paths := pathsForRoot(root)
		if len(paths) == 0 {
			continue
		}
		if s.Options.PrepareDiscovery != nil {
			preparation := JSONLDiscoveryPreparation{Root: root, FullRoot: slices.ContainsFunc(paths, func(path string) bool {
				return parser.SamePath(root, path)
			})}
			if err := s.Options.PrepareDiscovery(ctx, preparation); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				incomplete = errors.Join(incomplete, err)
				continue
			}
		}
		var covered []string
		for _, path := range paths {
			if slices.ContainsFunc(covered, func(previous string) bool {
				return parser.SamePath(previous, path) || parser.PathUnderRoot(previous, path)
			}) {
				continue
			}
			covered = append(covered, path)
			err := s.discoverPathEach(ctx, root, path, yield)
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return cause
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
	}
	return incomplete
}

func (s JSONLSourceSet) scopedDiscoveryPaths(root string, scopes []parser.ReconciliationScope) []string {
	var paths []string
	for _, scope := range scopes {
		if !slices.ContainsFunc(scope.TraversalRoots, func(candidate string) bool {
			return parser.SamePath(candidate, root)
		}) {
			continue
		}
		for _, proof := range scope.PhysicalProofScopes {
			path := filepath.Clean(proof.Path)
			if parser.SamePath(root, path) || s.PathAllowedByRoot(root, path) {
				paths = append(paths, path)
			}
		}
	}
	slices.SortFunc(paths, func(left, right string) int { return cmp.Compare(len(left), len(right)) })
	return paths
}

func (s JSONLSourceSet) discoverPathEach(
	ctx context.Context, root, path string, yield func(parser.SourceRef) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.SourcePathAllowedByDescendPath(root, path) {
		return nil
	}
	info, err := s.scopedPathInfo(ctx, root, path)
	if os.IsNotExist(err) {
		scope, unavailable := jsonlUnavailableAncestor(root, path)
		if !unavailable {
			return nil
		}
		return parser.IncompleteDiscoveryScope(s.provider, scope, "stat JSONL path "+path, err)
	}
	if err != nil {
		return parser.IncompleteDiscoveryScope(s.provider,
			parser.DiscoveryScope{Root: root, Path: path, Subtree: true}, "stat JSONL path "+path, err)
	}
	if info == nil {
		return nil
	}
	if info.IsDir() {
		if !parser.SamePath(root, path) && (!s.Options.Recursive || !s.descendPathIncluded(root, path)) {
			return nil
		}
		return s.DiscoverDirEach(ctx, root, path, yield)
	}
	if parser.SamePath(root, path) {
		return parser.IncompleteDiscoveryScope(s.provider,
			parser.DiscoveryScope{Root: root, Path: path, Subtree: true},
			"stat JSONL root "+root, errors.New("not a directory"))
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	source, ok := s.SourceRef(root, path, info)
	if !ok {
		return nil
	}
	if err := yield(source); err != nil {
		return parser.DiscoveryYieldError{Cause: err}
	}
	return nil
}

func (s JSONLSourceSet) scopedPathInfo(ctx context.Context, root, path string) (os.FileInfo, error) {
	if parser.SamePath(root, path) {
		return os.Stat(path)
	}
	if !s.Options.FollowSymlinkDirs {
		for parent := filepath.Dir(path); !parser.SamePath(root, parent) && parser.PathUnderRoot(root, parent); parent = filepath.Dir(parent) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			info, err := os.Lstat(parent)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, nil
			}
		}
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return info, err
	}
	if !s.Options.FollowSymlinkDirs && (!s.Options.FollowSymlinkFiles || !s.matchesExtension(path)) {
		return nil, nil
	}
	info, err = os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() && !s.Options.FollowSymlinkDirs || !info.IsDir() && !s.Options.FollowSymlinkFiles {
		return nil, nil
	}
	return info, nil
}

func jsonlUnavailableAncestor(root, path string) (parser.DiscoveryScope, bool) {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if _, err := os.Stat(current); err != nil {
					return parser.DiscoveryScope{Root: root, Path: current, Subtree: true}, true
				}
			}
			return parser.DiscoveryScope{}, false
		}
		if !os.IsNotExist(err) {
			return parser.DiscoveryScope{Root: root, Path: current, Subtree: true}, true
		}
		if parser.SamePath(current, root) || filepath.Dir(current) == current {
			return parser.DiscoveryScope{}, false
		}
	}
}
