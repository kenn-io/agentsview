package hermes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pathutil"
)

// A raw source is one home, independent of the database's current presence.
// The configured owner can instead be its sessions directory or profiles parent.
type hermesRawSource struct{ ConfiguredRoot, Home string }

// hermesRawRoot is one selector raw sync handed the provider: the directory to
// open (for a bare sessions link, the link itself, never its target), whether
// the selector named state.db explicitly, and whether it is a profiles
// container. An explicit state.db is never a container, even in a directory
// named .hermes/profiles.
type hermesRawRoot struct {
	// Target is the directory capture opens: Dir, or for a linked bare
	// sessions selector the directory configuration bound it to.
	Dir, Target              string
	ExplicitState, Container bool
}

func (p *hermesProvider) hermesRawRoots() []hermesRawRoot {
	roots := p.ProviderBase.ConfiguredRoots()
	out := make([]hermesRawRoot, 0, len(roots))
	for _, root := range roots {
		root = parser.AbsoluteHermesPath(root)
		entry := hermesRawRoot{Dir: root, Target: p.sources.physical(root)}
		if filepath.Base(root) == "state.db" {
			entry.Dir = filepath.Dir(root)
			entry.Target = entry.Dir
			entry.ExplicitState = true
		}
		entry.Container = !entry.ExplicitState && p.sources.isProfilesContainer(entry.Dir)
		out = append(out, entry)
	}
	return out
}

// hermesRawHome picks the home a selector captures from the selector string,
// never from the directory's current contents, so a source keeps one identity
// while its database comes and goes. An explicit .../state.db names its
// directory. A bare .../sessions, real or linked, is its parent home's
// transcript directory; one holding its own state.db or sessions directory is
// ambiguous and is refused, pointing at the explicit spelling. Any other root
// is the home itself.
func hermesRawHome(root hermesRawRoot, resolved string) (string, error) {
	if root.ExplicitState || filepath.Base(root.Dir) != "sessions" {
		return resolved, nil
	}
	// The home is the spelled parent, never a link target's parent. A target
	// outside the home is not captured; the plan skips it.
	home := hermesRawEventPath(filepath.Dir(root.Dir))
	if !parser.RawCapturePathWithin(home, resolved) {
		return home, nil
	}
	if hermesRawHomeHasOwnLayout(resolved) {
		return "", parser.IncompleteDiscoveryError(parser.AgentHermes, "plan Hermes sessions root "+resolved, parser.RawCaptureOmittedSourceError{Reason: fmt.Sprintf(
			"it holds its own state.db or sessions directory; configure %s to upload it as a Hermes home",
			filepath.Join(resolved, "state.db"),
		)})
	}
	return home, nil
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

func withHermesRawCapture(agent parser.AgentType, caps parser.Capabilities) parser.Capabilities {
	if agent == parser.AgentHermes {
		caps.RawCapture = parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLiteArchive, Append: parser.RawCaptureAppendReplaceOnly, Snapshot: parser.RawCaptureSnapshotOnlineBackup}
	}
	return caps
}

func (p *hermesProvider) ConfiguredRoots() []string {
	if p.spec.agent != parser.AgentHermes {
		return p.ProviderBase.ConfiguredRoots()
	}
	roots := p.hermesRawRoots()
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		out = append(out, root.Target)
	}
	return out
}

func (p *hermesProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(parser.SourceRef) error) (bool, error) {
	if p.spec.agent != parser.AgentHermes {
		return false, parser.UnsupportedProviderFeatureError{Provider: p.spec.agent, Feature: parser.ProviderFeatureRawCapture}
	}
	ctx = parser.WithRawCaptureStreamingTraversal(ctx)
	seen := make(map[string]bool)
	visit := func(raw hermesRawSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		home, err := parser.ValidateRawCaptureRoot("Hermes home", raw.Home)
		if err != nil {
			return err
		}
		raw.Home = home
		if seen[home] {
			return nil
		}
		seen[home] = true
		plan, err := hermesRawCapturePlan(ctx, raw, p.Config.RawCaptureMaxEntries)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if skip, ok := errors.AsType[parser.RawCaptureOmittedSourceError](err); ok {
				warnHermesRawSkip(home, skip.Reason)
				return parser.IncompleteDiscoveryError(parser.AgentHermes, "plan Hermes home "+home, err)
			}
			if errors.Is(err, os.ErrPermission) {
				skip := parser.RawCaptureOmittedSourceError{Reason: "a file or folder in it cannot be read"}
				warnHermesRawSkip(home, skip.Reason)
				return parser.IncompleteDiscoveryError(parser.AgentHermes, "plan Hermes home "+home, skip)
			}
			return err
		}
		if len(plan.Entries) != 0 {
			if err := yield(p.hermesRawSourceRef(raw)); err != nil {
				return parser.DiscoveryYieldError{Cause: err}
			}
		}
		if target, external := hermesRawExternalSessions(home); external {
			// The home captures without them, and its pass stays incomplete
			// and warns even when they are configured as their own root.
			reason := fmt.Sprintf("transcripts in %s are outside the home and are not uploaded; add %s to hermes_sessions_dirs to upload them", target, target)
			warnHermesRawSkip(filepath.Join(home, "sessions"), reason)
			return parser.IncompleteDiscoveryError(parser.AgentHermes, "plan Hermes home "+home, parser.RawCaptureOmittedSourceError{Reason: reason})
		}
		return nil
	}
	var scanErr error
	for _, entry := range p.hermesRawRoots() {
		configured := entry.Target
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		profiles := entry.Container
		if _, err := os.Stat(configured); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if rootErr, isIncomplete := parser.RawCaptureIncompleteRootError(parser.AgentHermes, configured, err); isIncomplete {
				scanErr = errors.Join(scanErr, rootErr)
				continue
			}
			return false, err
		}
		root, err := parser.ValidateRawCaptureRoot("configured", configured)
		if err == nil {
			if profiles {
				err = parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
					if !isHermesProfileEntry(entry) {
						return nil
					}
					if err := visit(hermesRawSource{ConfiguredRoot: root, Home: filepath.Join(root, entry.Name())}); err != nil {
						if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err); !incomplete {
							return err
						}
						scanErr = errors.Join(scanErr, err)
					}
					return nil
				})
			} else {
				var home string
				if home, err = hermesRawHome(entry, root); err == nil {
					err = visit(hermesRawSource{ConfiguredRoot: root, Home: home})
				} else if skip, ok := errors.AsType[parser.RawCaptureOmittedSourceError](err); ok {
					warnHermesRawSkip(root, skip.Reason)
				}
			}
		}
		if err != nil {
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return false, cause
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			rootErr, isIncomplete := parser.RawCaptureIncompleteRootError(parser.AgentHermes, configured, err)
			if !isIncomplete {
				return false, err
			}
			scanErr = errors.Join(scanErr, rootErr)
		}
	}
	return scanErr == nil, scanErr
}

func (p *hermesProvider) hermesRawSourceRef(raw hermesRawSource) parser.SourceRef {
	anchor := filepath.Join(raw.Home, "state.db")
	return parser.SourceRef{Provider: parser.AgentHermes, ConfiguredRoot: raw.ConfiguredRoot, Key: anchor, DisplayPath: anchor, FingerprintKey: anchor, Opaque: raw}
}

func (p *hermesProvider) PlanRawCapture(ctx context.Context, source parser.SourceRef) (parser.RawCapturePlan, error) {
	raw, ok := source.Opaque.(hermesRawSource)
	if !ok || p.spec.agent != parser.AgentHermes || source.Provider != parser.AgentHermes || source.Key != filepath.Join(raw.Home, "state.db") {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Hermes archive source unavailable")
	}
	return hermesRawCapturePlan(ctx, raw, p.Config.RawCaptureMaxEntries)
}

// hermesRawCapturePlan allows maxEntries entries, or the default when it is zero.
func hermesRawCapturePlan(ctx context.Context, raw hermesRawSource, maxEntries int) (parser.RawCapturePlan, error) {
	maxEntries = cmp.Or(maxEntries, parser.RawCaptureMaxEntries)
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	plan := parser.RawCapturePlan{ConfiguredRoot: raw.ConfiguredRoot, CaptureRoot: raw.Home, SourceKey: filepath.Join(raw.Home, "state.db")}
	addEntry := func(entry parser.RawCaptureEntry) error {
		// A home is one atomic source, so refuse it before backup or hashing
		// once it has more entries than one default manifest can hold.
		if len(plan.Entries) == maxEntries {
			return parser.RawCaptureOmittedSourceError{Reason: fmt.Sprintf(
				"Hermes home has at least %d manifest entries; the per-home limit is %d",
				len(plan.Entries)+1, maxEntries,
			)}
		}
		plan.Entries = append(plan.Entries, entry)
		return nil
	}
	database := filepath.Join(raw.Home, "state.db")
	if info, err := os.Lstat(database); err == nil {
		if !info.Mode().IsRegular() {
			return parser.RawCapturePlan{}, parser.RawCaptureOmittedSourceError{Reason: database + " is not a regular file; replace it with the Hermes database file or remove it"}
		}
		plan.SnapshotPath = "state.db"
		if err := addEntry(parser.RawCaptureEntry{Path: "state.db", LocalPath: database}); err != nil {
			return parser.RawCapturePlan{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return parser.RawCapturePlan{}, err
	}
	transcripts := filepath.Join(raw.Home, "sessions")
	if info, err := os.Lstat(transcripts); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			// Follow a linked sessions directory only within this home; any
			// other target needs its own configured root.
			target, info, ok := hermesRawLinkTarget(raw.Home, transcripts)
			if !ok || !info.IsDir() {
				return plan, nil
			}
			transcripts = target
		} else if !info.IsDir() {
			return parser.RawCapturePlan{}, parser.RawCaptureOmittedSourceError{Reason: transcripts + " is not a directory; remove or rename it"}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// Match the legacy parser: a DB home uses sessions/, while a file-only
		// configured root can directly contain the supported transcript files.
		if plan.SnapshotPath != "" {
			return plan, nil
		}
		transcripts = raw.Home
	} else {
		return parser.RawCapturePlan{}, err
	}
	err := parser.StreamDirectoryEntries(ctx, transcripts, func(entry os.DirEntry) error {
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
			_, info, ok := hermesRawLinkTarget(raw.Home, local)
			if !ok || !info.Mode().IsRegular() {
				return nil
			}
		} else if !info.Mode().IsRegular() {
			// A directory or special file with a transcript-shaped name is
			// not a transcript; local discovery ignores it too.
			return nil
		}
		return addEntry(parser.RawCaptureEntry{Path: "sessions/" + entry.Name(), LocalPath: local})
	})
	if err != nil {
		return parser.RawCapturePlan{}, err
	}
	return plan, nil
}

func (p *hermesProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	if p.spec.agent != parser.AgentHermes {
		return nil, parser.UnsupportedProviderFeatureError{Provider: p.spec.agent, Feature: parser.ProviderFeatureRawCapture}
	}
	ctx = parser.WithRawCaptureStreamingTraversal(ctx)
	var sources []parser.SourceRef
	changed := hermesRawEventPath(req.Path)
	seen := make(map[string]bool)
	visit := func(raw hermesRawSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req.WatchRoot != "" {
			watch := hermesRawEventPath(req.WatchRoot)
			// A sessions watch also observes its sibling DB through the home root.
			if !parser.RawCapturePathWithin(watch, raw.ConfiguredRoot) && !parser.RawCapturePathWithin(watch, raw.Home) && !parser.RawCapturePathWithin(raw.Home, watch) {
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
		home, err := parser.ValidateRawCaptureRoot("Hermes home", raw.Home)
		if err != nil {
			return err
		}
		raw.Home = home
		if seen[home] {
			return nil
		}
		seen[home] = true
		plan, err := hermesRawCapturePlan(ctx, raw, p.Config.RawCaptureMaxEntries)
		if errors.Is(err, parser.ErrInvalidRawCapturePlan) || errors.Is(err, fs.ErrPermission) {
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
	for _, entry := range p.hermesRawRoots() {
		configured := entry.Target
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := hermesRawEventPath(configured)
		if entry.Container {
			if !parser.RawCapturePathWithin(root, changed) {
				continue
			}
			if parser.SamePath(root, changed) {
				err := parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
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
		home, err := hermesRawHome(entry, root)
		if err != nil {
			continue // The audit reports the refused root as incomplete.
		}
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
	if parser.SamePath(changed, home) || parser.SamePath(changed, configured) || parser.SamePath(changed, filepath.Join(home, "sessions")) || parser.SamePath(changed, sessions) {
		return true
	}
	if !parser.RawCapturePathWithin(home, changed) {
		return false
	}
	state := filepath.Join(home, "state.db")
	return hermesStatePathAffectsArchive(changed, state) || parser.SamePath(changed, state+"-shm") || parser.SamePath(changed, state+"-journal") || hermesPathInTranscriptDir(hermesTranscriptRoot(home), changed) || hermesPathInTranscriptDir(sessions, changed)
}

// hermesRawExternalSessions reports a home's sessions link whose target is
// outside the home, which the plan does not capture. A missing target still
// names where the link points, so an unmounted outside directory is reported
// too.
func hermesRawExternalSessions(home string) (string, bool) {
	link := filepath.Join(home, "sessions")
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	target, err := pathutil.ResolveAbsolute(link)
	if err != nil || parser.RawCapturePathWithin(home, target) {
		return "", false
	}
	return target, true
}

// warnHermesRawSkip tells the user why discovery skipped a home. Backfill and
// watch report only that discovery is incomplete, without local paths, so
// this stderr warning, like local Hermes discovery's, is where the home and
// the fix appear. Changed-path routing and capture do not warn.
func warnHermesRawSkip(path, reason string) {
	log.Printf("hermes: raw capture skipped %s: %s", path, reason)
}

// hermesRawLinkTarget resolves a link inside a home and reports whether its
// target stays within that home. Targets in another home, including a sibling
// profile, or a dangling link are not captured, which keeps homes isolated.
func hermesRawLinkTarget(home, link string) (string, os.FileInfo, bool) {
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil || !parser.RawCapturePathWithin(home, resolved) {
		return "", nil, false
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, false
	}
	return resolved, info, true
}

func (p *hermesProvider) RawSnapshotSessions(ctx context.Context, source parser.SourceRef) ([]parser.SourceRef, error) {
	raw, ok := source.Opaque.(hermesRawSource)
	if !ok || p.spec.agent != parser.AgentHermes {
		return nil, fmt.Errorf("%w: Hermes raw source unavailable", parser.ErrInvalidRawCapturePlan)
	}
	return newHermesSourceSet(parser.AgentHermes, []string{raw.Home}).Discover(ctx)
}

var (
	_ parser.StreamingRawCaptureSourceProvider = (*hermesProvider)(nil)
	_ parser.RawCaptureProvider                = (*hermesProvider)(nil)
	_ parser.RawSnapshotSessionProvider        = (*hermesProvider)(nil)
)

// Resolve the existing ancestor too, so remove/WAL events keep matching after
// the leaf disappears, including through a configured symlink spelling. Unlike
// pathutil.ResolveAbsolute, a dangling link keeps its own spelled path rather
// than its destination, and resolution errors keep the spelled path, so event
// routing never fails or moves to a link's target.
func hermesRawEventPath(path string) string {
	path = parser.AbsoluteHermesPath(path)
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
// A leading slash marks a POSIX client, where a backslash is an ordinary name
// character that the client's home derivation rewrites to a slash; drive and
// UNC paths never begin with one.
func hermesRawClientHome(sourcePath string) string {
	windows := strings.Contains(sourcePath, `\`) && !strings.HasPrefix(sourcePath, "/")
	sourcePath = strings.ReplaceAll(sourcePath, `\`, "/")
	home := path.Dir(sourcePath)
	if path.Base(sourcePath) != "state.db" && path.Base(home) == "sessions" {
		home = path.Dir(home)
	}
	if windows {
		if strings.HasPrefix(sourcePath, "//") {
			home = "/" + home // path.Dir collapses the UNC prefix.
		}
		// On Windows, filepath.Dir/Clean keeps the trailing separator for drive
		// roots (C:\) and UNC share roots (\\server\share\), whereas POSIX
		// path.Dir strips it.
		if isWindowsVolumeRoot(home) {
			home += "/"
		}
		home = strings.ReplaceAll(home, "/", `\`)
	}
	return home
}

func isWindowsVolumeRoot(p string) bool {
	if len(p) == 2 && p[1] == ':' {
		return true
	}
	if strings.HasPrefix(p, "//") {
		rest := p[2:]
		return strings.Count(rest, "/") == 1 && !strings.HasPrefix(rest, "/") && !strings.HasSuffix(rest, "/")
	}
	return false
}
