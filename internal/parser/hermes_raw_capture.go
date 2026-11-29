package parser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// hermesRawCaptureMaxEntries mirrors rawsync.DefaultManifestLimits().MaxEntries,
// which this package cannot import; rawwatch boundary tests derive the
// accepted and rejected counts from that limit. A home is
// one atomic source, so planning stops before backup or hashing once it has
// more entries than one manifest can hold.
const hermesRawCaptureMaxEntries = 4096

// A raw source is one home, independent of the database's current presence.
// The configured owner can instead be its sessions directory or profiles parent.
type hermesRawSource struct{ ConfiguredRoot, Home string }

func hermesRawHomeForConfiguredRoot(configured, resolved string) string {
	if filepath.Base(configured) != "sessions" ||
		filepath.Base(resolved) != "sessions" ||
		hermesRawHomeHasOwnLayout(resolved) {
		return resolved
	}
	return filepath.Dir(resolved)
}

func hermesRawHomeHasOwnLayout(root string) bool {
	if _, err := os.Lstat(filepath.Join(root, "state.db")); err == nil ||
		!errors.Is(err, os.ErrNotExist) {
		return true
	}
	info, err := os.Stat(filepath.Join(root, "sessions"))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return info.IsDir()
}

func withHermesRawCapture(agent AgentType, caps Capabilities) Capabilities {
	if agent == AgentHermes {
		caps.RawCapture = RawCaptureCapabilities{Support: CapabilitySupported, Shape: RawCaptureShapeSQLiteArchive, Append: RawCaptureAppendReplaceOnly, Snapshot: RawCaptureSnapshotOnlineBackup}
	}
	return caps
}

func (p *hermesProvider) ConfiguredRoots() []string {
	roots := p.ProviderBase.ConfiguredRoots()
	if p.spec.agent != AgentHermes {
		return roots
	}
	for i, root := range roots {
		root = absoluteHermesPath(root)
		if filepath.Base(root) == "state.db" {
			root = filepath.Dir(root)
		}
		roots[i] = root
	}
	return roots
}

func (p *hermesProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error) (bool, error) {
	if p.spec.agent != AgentHermes {
		return false, UnsupportedProviderFeatureError{Provider: p.spec.agent, Feature: ProviderFeatureRawCapture}
	}
	ctx = withRawCaptureStreamingTraversal(ctx)
	seen := make(map[string]bool)
	visit := func(raw hermesRawSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		home, err := validateRawCaptureRoot("Hermes home", raw.Home)
		if err != nil {
			return err
		}
		raw.Home = home
		if seen[home] {
			return nil
		}
		seen[home] = true
		plan, err := hermesRawCapturePlan(ctx, raw)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// One rejected home leaves discovery incomplete without
			// stopping its siblings or later providers.
			return incompleteDiscoveryError(AgentHermes, "plan Hermes home "+home, err)
		}
		if len(plan.Entries) == 0 {
			return nil
		}
		if err := yield(p.hermesRawSourceRef(raw)); err != nil {
			return discoveryYieldError{cause: err}
		}
		return nil
	}
	var scanErr error
	for _, configured := range p.ConfiguredRoots() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		profiles := p.sources.isProfilesContainer(configured)
		if _, err := os.Stat(configured); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if rootErr, isIncomplete := rawCaptureIncompleteRootError(AgentHermes, configured, err); isIncomplete {
				scanErr = errors.Join(scanErr, rootErr)
				continue
			}
			return false, errors.Join(scanErr, err)
		}
		root, err := validateRawCaptureRoot("configured", configured)
		if err == nil {
			if profiles {
				err = streamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
					if !isHermesProfileEntry(entry) {
						return nil
					}
					if err := visit(hermesRawSource{ConfiguredRoot: root, Home: filepath.Join(root, entry.Name())}); err != nil {
						if _, incomplete := errors.AsType[DiscoveryIncompleteError](err); !incomplete {
							return err
						}
						scanErr = errors.Join(scanErr, err)
					}
					return nil
				})
			} else {
				home := hermesRawHomeForConfiguredRoot(configured, root)
				err = visit(hermesRawSource{ConfiguredRoot: root, Home: home})
			}
		}
		if err != nil {
			if cause, ok := discoveryYieldCause(err); ok {
				return false, cause
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			scanErr = errors.Join(scanErr, err)
		}
	}
	return scanErr == nil, scanErr
}

func (p *hermesProvider) hermesRawSourceRef(raw hermesRawSource) SourceRef {
	anchor := filepath.Join(raw.Home, "state.db")
	return SourceRef{Provider: AgentHermes, ConfiguredRoot: raw.ConfiguredRoot, Key: anchor, DisplayPath: anchor, FingerprintKey: anchor, Opaque: raw}
}

func (p *hermesProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	raw, ok := source.Opaque.(hermesRawSource)
	if !ok || p.spec.agent != AgentHermes || source.Provider != AgentHermes || source.Key != filepath.Join(raw.Home, "state.db") {
		return RawCapturePlan{}, invalidRawCapturePlan("Hermes archive source unavailable")
	}
	return hermesRawCapturePlan(ctx, raw)
}

func hermesRawCapturePlan(ctx context.Context, raw hermesRawSource) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	plan := RawCapturePlan{ConfiguredRoot: raw.ConfiguredRoot, CaptureRoot: raw.Home, SourceKey: filepath.Join(raw.Home, "state.db")}
	addEntry := func(entry RawCaptureEntry) error {
		if len(plan.Entries) == hermesRawCaptureMaxEntries {
			return invalidRawCapturePlan(
				"Hermes home has at least %d manifest entries; the per-home limit is %d",
				len(plan.Entries)+1, hermesRawCaptureMaxEntries,
			)
		}
		plan.Entries = append(plan.Entries, entry)
		return nil
	}
	database := filepath.Join(raw.Home, "state.db")
	if info, err := os.Lstat(database); err == nil {
		if !info.Mode().IsRegular() {
			return RawCapturePlan{}, invalidRawCapturePlan("Hermes database is not a regular file")
		}
		plan.SnapshotPath = "state.db"
		if err := addEntry(RawCaptureEntry{Path: "state.db", LocalPath: database}); err != nil {
			return RawCapturePlan{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return RawCapturePlan{}, err
	}
	transcripts := filepath.Join(raw.Home, "sessions")
	if info, err := os.Lstat(transcripts); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			// Follow a linked sessions directory only within this home; any
			// other target needs its own configured root.
			resolved, ok := hermesRawLinkTarget(raw.Home, transcripts)
			if !ok || !resolved.info.IsDir() {
				return plan, nil
			}
			transcripts = resolved.path
		} else if !info.IsDir() {
			return RawCapturePlan{}, invalidRawCapturePlan("Hermes sessions is not a directory")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// Match the legacy parser: a DB home uses sessions/, while a file-only
		// configured root can directly contain the supported transcript files.
		if plan.SnapshotPath != "" {
			return plan, nil
		}
		transcripts = raw.Home
	} else {
		return RawCapturePlan{}, err
	}
	err := streamDirectoryEntries(ctx, transcripts, func(entry os.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		local := filepath.Join(transcripts, entry.Name())
		if !hermesPathInTranscriptDir(transcripts, local) {
			return nil
		}
		info, err := os.Lstat(local)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, ok := hermesRawLinkTarget(raw.Home, local)
			if !ok || !resolved.info.Mode().IsRegular() {
				return nil
			}
		} else if !info.Mode().IsRegular() {
			// A directory or special file with a transcript-shaped name is
			// not a transcript; local discovery ignores it too.
			return nil
		}
		return addEntry(RawCaptureEntry{Path: "sessions/" + entry.Name(), LocalPath: local})
	})
	if err != nil {
		return RawCapturePlan{}, err
	}
	return plan, nil
}

func (p *hermesProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	if p.spec.agent != AgentHermes {
		return nil, UnsupportedProviderFeatureError{Provider: p.spec.agent, Feature: ProviderFeatureRawCapture}
	}
	ctx = withRawCaptureStreamingTraversal(ctx)
	var sources []SourceRef
	changed := hermesRawEventPath(req.Path)
	seen := make(map[string]bool)
	visit := func(raw hermesRawSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req.WatchRoot != "" {
			watch := hermesRawEventPath(req.WatchRoot)
			// A sessions watch also observes its sibling DB through the home root.
			if !hermesPathWithinOrSame(raw.ConfiguredRoot, watch) && !hermesPathWithinOrSame(raw.Home, watch) && !hermesPathWithinOrSame(watch, raw.Home) {
				return nil
			}
		}
		info, err := os.Lstat(raw.Home)
		if errors.Is(err, os.ErrNotExist) {
			return nil // The periodic audit handles vanished homes.
		}
		if err != nil {
			return err
		}
		if !isHermesProfileEntry(fs.FileInfoToDirEntry(info)) {
			return nil // Not a home, matching discovery and local parsing.
		}
		home, err := validateRawCaptureRoot("Hermes home", raw.Home)
		if err != nil {
			return err
		}
		raw.Home = home
		if seen[home] {
			return nil
		}
		seen[home] = true
		plan, err := hermesRawCapturePlan(ctx, raw)
		if errors.Is(err, ErrInvalidRawCapturePlan) {
			// No source sends the event to the audit, which reports the
			// rejected home as incomplete discovery.
			return nil
		}
		if err != nil {
			return err
		}
		if len(plan.Entries) != 0 {
			sources = append(sources, p.hermesRawSourceRef(raw))
		}
		return nil
	}
	for _, configured := range p.ConfiguredRoots() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := hermesRawEventPath(configured)
		if p.sources.isProfilesContainer(configured) {
			if !hermesPathWithinOrSame(changed, root) {
				continue
			}
			if samePath(root, changed) {
				err := streamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
					if !isHermesProfileEntry(entry) {
						return nil
					}
					return visit(hermesRawSource{ConfiguredRoot: root, Home: filepath.Join(root, entry.Name())})
				})
				if err != nil {
					return nil, err
				}
				continue
			}
			home, ok := hermesProfileRootForPath(root, changed)
			if ok && hermesRawChangeAffectsHome(changed, home, root) {
				if err := visit(hermesRawSource{ConfiguredRoot: root, Home: home}); err != nil {
					return nil, err
				}
			}
			continue
		}
		home := hermesRawHomeForConfiguredRoot(configured, root)
		if hermesRawChangeAffectsHome(changed, home, root) {
			if err := visit(hermesRawSource{ConfiguredRoot: root, Home: home}); err != nil {
				return nil, err
			}
		}
	}
	return sources, nil
}

func hermesRawChangeAffectsHome(changed, home, configured string) bool {
	// Events arrive resolved, so compare with a linked sessions directory's target.
	sessions := hermesRawEventPath(filepath.Join(home, "sessions"))
	if samePath(changed, home) || samePath(changed, configured) || samePath(changed, filepath.Join(home, "sessions")) || samePath(changed, sessions) {
		return true
	}
	if !hermesPathWithinOrSame(changed, home) {
		return false
	}
	state := filepath.Join(home, "state.db")
	return hermesStatePathAffectsArchive(changed, state) || samePath(changed, state+"-shm") || samePath(changed, state+"-journal") || hermesPathInTranscriptDir(hermesTranscriptRoot(home), changed) || hermesPathInTranscriptDir(sessions, changed)
}

type hermesRawResolvedLink struct {
	path string
	info os.FileInfo
}

// hermesRawLinkTarget resolves a link inside a home and reports whether its
// target stays within that home. Targets in another home, including a sibling
// profile, or a dangling link are not captured, which keeps homes isolated.
func hermesRawLinkTarget(home, link string) (hermesRawResolvedLink, bool) {
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil || !rawCapturePathWithin(home, resolved) {
		return hermesRawResolvedLink{}, false
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return hermesRawResolvedLink{}, false
	}
	return hermesRawResolvedLink{path: resolved, info: info}, true
}

func (p *hermesProvider) RawSnapshotSessions(ctx context.Context, source SourceRef) ([]SourceRef, error) {
	raw, ok := source.Opaque.(hermesRawSource)
	if !ok || p.spec.agent != AgentHermes {
		return nil, fmt.Errorf("%w: Hermes raw source unavailable", ErrInvalidRawCapturePlan)
	}
	return newHermesSourceSet(AgentHermes, []string{raw.Home}).Discover(ctx)
}

var (
	_ StreamingRawCaptureSourceProvider = (*hermesProvider)(nil)
	_ RawCaptureProvider                = (*hermesProvider)(nil)
	_ RawSnapshotSessionProvider        = (*hermesProvider)(nil)
)

// Resolve the existing ancestor too, so remove/WAL events keep matching after
// the leaf disappears, including through a configured symlink spelling.
func hermesRawEventPath(path string) string {
	path = absoluteHermesPath(path)
	current := path
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			relative, err := filepath.Rel(current, path)
			if err == nil {
				return filepath.Join(resolved, relative)
			}
			return path
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path
		}
		current = parent
	}
}

// Reproduce the client's ordinary home spelling without worker OS semantics.
func hermesRawClientHome(sourcePath string) string {
	windows := strings.Contains(sourcePath, `\`)
	sourcePath = strings.ReplaceAll(sourcePath, `\`, "/")
	home := path.Dir(sourcePath)
	if path.Base(sourcePath) != "state.db" && path.Base(home) == "sessions" {
		home = path.Dir(home)
	}
	if strings.HasPrefix(sourcePath, "//") {
		home = "/" + home // path.Dir collapses the UNC prefix.
	}
	if windows {
		home = strings.ReplaceAll(home, "/", `\`)
	}
	return home
}
