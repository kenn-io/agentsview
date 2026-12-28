package sessionmaterialize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/rawpath"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/shellquote"
)

func materializeCodex(ctx context.Context, cfg config.Config, database *archivedb.DB, session *db.Session, cwd string) (Result, error) {
	host, raw := parser.StripHostPrefix(session.ID)
	key, ok := strings.CutPrefix(raw, "codex:")
	thread := parser.CodexThreadIDFromSessionKey(key)
	if !ok || !capture.ValidUUID(thread) {
		return Result{}, errors.New("invalid native Codex session identity")
	}
	var owners []db.ArchiveSessionProvenance
	if database != nil {
		var err error
		owners, err = database.ArchiveSessionOwners(ctx, session.ID)
		if err != nil {
			return Result{}, err
		}
	}
	if len(owners) > 0 || useRetained(cfg, session, nil) {
		return materializeCodexSaved(ctx, cfg, database, session, owners, raw, thread, cwd)
	}
	source, err := storedSource(session, host)
	if err != nil {
		return Result{}, err
	}
	if strings.HasPrefix(source, "s3://") {
		if host != "" && host != session.Machine {
			return Result{}, errors.New("native Codex S3 source host differs")
		}
		return materializeCodexS3(ctx, cfg, session, raw, thread, source, cwd)
	}
	result, err := materializeCodexFilesystem(ctx, cfg, session, host, thread, source, cwd)
	if host != "" || !errors.Is(err, errSourceUnavailable) {
		return result, err
	}
	found, lookupErr := archivesource.HasRetainedSession(ctx, cfg, database, session, "codex", raw)
	if lookupErr != nil {
		return Result{}, errors.Join(err, lookupErr)
	}
	if !found {
		return result, err
	}
	retained, retainedErr := materializeCodexSaved(ctx, cfg, database, session, nil, raw, thread, cwd)
	if retainedErr != nil {
		return Result{}, errors.Join(err, retainedErr)
	}
	return retained, nil
}

func materializeCodexSaved(ctx context.Context, cfg config.Config, database *archivedb.DB, session *db.Session, owners []db.ArchiveSessionProvenance, raw, thread, cwd string) (Result, error) {
	if len(owners) > 0 && (owners[0].NativeSessionID != raw || owners[0].Source.DeviceID != session.Machine) {
		return Result{}, errors.New("archive session identity differs")
	}
	var pages []codexPage
	use := func(archived map[string]bool, names, ancestors []string, read func(context.Context, string, int64) ([]byte, error), resolve archivesource.CodexAncestry) error {
		var err error
		pages, err = codexLineage(ctx, thread, names, ancestors, archived, read, resolve)
		return err
	}
	var snapshotErr error
	if len(owners) > 0 && !useRetained(cfg, session, owners) {
		snapshot, err := archivesource.ReadCodexSnapshot(ctx, cfg.ArchiveSources, owners, maxSourceBytes, use)
		if err == nil {
			return installCodex(ctx, cwd, "snapshot:"+snapshot, thread, pages)
		}
		if !errors.Is(err, archivesource.ErrSnapshotUnavailable) || !hasDirectoryOwner(owners) {
			return Result{}, fmt.Errorf("reading native Codex transcript: %w", err)
		}
		snapshotErr = err
	}
	stored, _ := storedSource(session, "")
	_, _, source, err := archivesource.Retained(ctx, cfg, database, session.ID, session.Machine, raw, "codex", stored, owners, maxSourceBytes, use)
	if err != nil {
		return Result{}, fmt.Errorf("reading native Codex transcript: %w", errors.Join(snapshotErr, err))
	}
	return installCodex(ctx, cwd, source, thread, pages)
}

func materializeCodexS3(ctx context.Context, cfg config.Config, session *db.Session, raw, thread, source, cwd string) (Result, error) {
	root := ""
	var matchingRoots []string
	for _, candidate := range cfg.ResolveDirs(parser.AgentCodex) {
		if !strings.HasPrefix(candidate, "s3://") || s3SourceMachine(cfg, parser.AgentCodex, candidate) != session.Machine {
			continue
		}
		matchingRoots = append(matchingRoots, candidate)
		if strings.HasPrefix(source, strings.TrimSuffix(candidate, "/")+"/") && (root == "" || len(candidate) < len(root)) {
			root = candidate
		}
	}
	p, valid := providers.S3ProviderFor(parser.AgentCodex)
	if root == "" || !valid || p.S3SessionID(source) != raw {
		return Result{}, errors.New("native Codex S3 source identity differs")
	}
	roots := []string{root}
	if sibling, ok := codexSiblingRoot(root, true); ok {
		for _, candidate := range matchingRoots {
			if strings.TrimSuffix(candidate, "/") == sibling {
				roots = append(roots, candidate)
				break
			}
		}
	}
	var names []string
	archived := make(map[string]bool)
	sizes := make(map[string]int64)
	relative := make(map[string]string)
	for _, candidate := range roots {
		objects, err := parser.ListS3ObjectsContext(ctx, candidate)
		if err != nil {
			return Result{}, err
		}
		prefix := strings.TrimSuffix(candidate, "/") + "/"
		for _, obj := range objects {
			rel, ok := strings.CutPrefix(obj.URI, prefix)
			if !ok || !p.S3Scanner().Keep(rel, strings.Split(rel, "/")) {
				continue
			}
			if _, exists := sizes[obj.URI]; !exists {
				names = append(names, obj.URI)
			}
			archived[obj.URI] = codexArchived(candidate, rel)
			sizes[obj.URI] = obj.Size
			relative[obj.URI] = rel
		}
	}
	read := func(ctx context.Context, name string, limit int64) (_ []byte, readErr error) {
		if size, ok := sizes[name]; !ok || size < 0 || size > limit {
			return nil, errors.New("native Codex S3 source unavailable or exceeds size limit")
		}
		if err := rawpath.Validate(relative[name], rawpath.DefaultMaxBytes); err != nil {
			return nil, fmt.Errorf("invalid selected Codex S3 path: %w", err)
		}
		r, err := parser.FetchS3ObjectContext(ctx, name)
		if err != nil {
			return nil, err
		}
		defer func() { readErr = errors.Join(readErr, r.Close()) }()
		return readBounded(ctxio.Reader{Context: ctx, Reader: r}, limit, sizes[name])
	}
	pages, err := codexLineage(ctx, thread, names, nil, archived, read, nil)
	if err != nil {
		return Result{}, fmt.Errorf("reading native Codex transcript: %w", err)
	}
	return installCodex(ctx, cwd, source, thread, pages)
}

func materializeCodexFilesystem(ctx context.Context, cfg config.Config, session *db.Session, host, thread, source, cwd string) (_ Result, retErr error) {
	var root, anchor, lookup string
	var roots, otherRoots []string
	var closeSource func() error
	if host != "" {
		if !slices.ContainsFunc(cfg.RemoteHosts, func(remote config.RemoteHost) bool { return remote.Host == host }) {
			return Result{}, errors.New("session host is not configured")
		}
		remote, ok := strings.CutPrefix(source, host+":")
		if !ok {
			return Result{}, errors.New("mirror source host differs")
		}
		mirror := remotesync.MirrorDir(cfg.DataDir, host)
		name, err := remotesync.SafeRemappedRemotePath(mirror, remote)
		if err != nil {
			return Result{}, errors.New("native Codex mirror source is unavailable")
		}
		anchor = name
		lock, err := remotesync.AcquireMirrorLock(ctx, mirror)
		if err != nil {
			return Result{}, err
		}
		closeSource = lock.Close
		defer func() {
			if closeSource != nil {
				retErr = errors.Join(retErr, closeSource())
			}
		}()
		root, roots, err = codexMirrorRoots(mirror, anchor)
		if err != nil {
			return Result{}, err
		}
	} else {
		if source == "" {
			return Result{}, fmt.Errorf("native Codex resume requires an original transcript: %w", errSourceUnavailable)
		}
		var err error
		anchor, err = pathutil.ResolveAbsolute(source)
		if err != nil {
			return Result{}, err
		}
		candidates := ownedLocalRoots(cfg, session, parser.AgentCodex)
		var anchorRel string
		for _, candidate := range candidates {
			resolved, err := pathutil.ResolveAbsolute(candidate)
			if err != nil {
				return Result{}, err
			}
			rel, err := filepath.Rel(resolved, anchor)
			if err == nil && filepath.IsLocal(rel) && (root == "" || len(candidate) < len(root)) {
				root, anchorRel = candidate, rel
			}
		}
		if root == "" {
			// A configured path that escapes its root remains a fatal source error.
			original, err := filepath.Abs(source)
			if err != nil {
				return Result{}, err
			}
			for _, candidate := range candidates {
				configured, err := filepath.Abs(candidate)
				if err != nil {
					return Result{}, err
				}
				rel, err := filepath.Rel(configured, original)
				if err != nil || !filepath.IsLocal(rel) {
					continue
				}
				if _, err := os.Lstat(original); err == nil && !within(configured, original) {
					return Result{}, errors.New("native Codex source outside configured root")
				} else if err != nil && !errors.Is(err, os.ErrNotExist) {
					return Result{}, err
				}
			}
			return Result{}, fmt.Errorf("native Codex source outside configured roots: %w", errSourceUnavailable)
		}
		// Look the transcript up under the root as configured, as discovery
		// reports it, rather than through the root's resolved symlinks;
		// ownership follows that path too, as ingestion attributes it.
		lookup = filepath.Join(root, anchorRel)
		if !ownsLocalFile(cfg, session, parser.AgentCodex, lookup) {
			return Result{}, errors.New("native Codex source is in a configured root another machine owns")
		}
		roots = codexLocalRoots(candidates, cfg.ProviderMetadata[parser.AgentCodex], root, anchor)
		for _, candidate := range candidates {
			if !slices.Contains(roots, candidate) {
				otherRoots = append(otherRoots, candidate)
			}
		}
	}
	if _, err := os.Lstat(anchor); err == nil {
		if !within(root, anchor) {
			return Result{}, errors.New("native Codex source outside configured root")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Result{}, err
	}
	providerCfg := parser.ProviderConfig{Roots: roots}
	if host == "" {
		providerCfg.Machine = cfg.LocalSessionMachine()
		providerCfg.SourceMachines = cfg.SourceMachines[parser.AgentCodex]
	}
	provider, valid := providers.New(parser.AgentCodex, providerCfg)
	discovery, streaming := provider.(parser.StreamingDiscoverer)
	if !valid || !streaming {
		return Result{}, errors.New("native Codex source provider unavailable")
	}
	if lookup == "" {
		lookup = anchor
	}
	ref, found, err := provider.FindSource(ctx, parser.FindSourceRequest{StoredFilePath: lookup})
	if err != nil {
		return Result{}, err
	}
	if found && parser.CodexThreadIDFromSessionKey(parser.CodexSessionUUIDFromFilename(filepath.Base(ref.DisplayPath))) != thread {
		return Result{}, errors.New("native Codex source identity differs")
	}
	var metadata map[string][]string
	var selectedHomes []string
	if host == "" {
		metadata = cfg.ProviderMetadata[parser.AgentCodex]
		selectedHomes = codexMetadataHomes(metadata, root)
	}
	archived := make(map[string]bool)
	seen := make(map[string]bool)
	discover := func(ctx context.Context, scanRoots []string, preferredHomes []string, d parser.StreamingDiscoverer) ([]string, error) {
		archivedRoot := make(map[string]bool, len(scanRoots))
		for _, candidate := range scanRoots {
			archivedRoot[candidate] = codexLocalRootArchived(metadata, preferredHomes, candidate)
		}
		var found []string
		if err := d.DiscoverEach(ctx, func(ref parser.SourceRef) error {
			if host == "" && !ownsLocalFile(cfg, session, parser.AgentCodex, ref.DisplayPath) {
				return nil
			}
			name := filepath.ToSlash(ref.DisplayPath)
			if seen[name] {
				return nil
			}
			seen[name] = true
			found = append(found, name)
			var matched string
			for _, candidate := range scanRoots {
				rel, err := filepath.Rel(candidate, ref.DisplayPath)
				if err == nil && filepath.IsLocal(rel) && len(candidate) > len(matched) {
					matched = candidate
					archived[name] = archivedRoot[candidate] || codexArchived(candidate, filepath.ToSlash(rel))
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return found, nil
	}
	names, err := discover(ctx, roots, selectedHomes, discovery)
	if err != nil {
		return Result{}, err
	}
	var resolve func(context.Context, string, string) ([]string, error)
	if len(otherRoots) > 0 {
		var discovered bool
		var otherNames []string
		resolve = func(ctx context.Context, _, _ string) ([]string, error) {
			if !discovered {
				otherCfg := parser.ProviderConfig{
					Roots:          otherRoots,
					Machine:        cfg.LocalSessionMachine(),
					SourceMachines: cfg.SourceMachines[parser.AgentCodex],
				}
				otherProvider, ok := providers.New(parser.AgentCodex, otherCfg)
				otherDiscovery, okStream := otherProvider.(parser.StreamingDiscoverer)
				if !ok || !okStream {
					return nil, errors.New("native Codex source provider unavailable")
				}
				var err error
				otherNames, err = discover(ctx, otherRoots, nil, otherDiscovery)
				if err != nil {
					return nil, err
				}
				discovered = true
			}
			return otherNames, nil
		}
	}
	readRoots := append(slices.Clone(roots), otherRoots...)
	read := func(ctx context.Context, name string, limit int64) ([]byte, error) {
		name = filepath.FromSlash(name)
		for _, candidate := range readRoots {
			if within(candidate, name) {
				return readStableFile(ctx, candidate, name, limit)
			}
		}
		return nil, errors.New("native Codex source outside configured roots")
	}
	pages, err := codexLineage(ctx, thread, names, nil, archived, read, resolve)
	if closeSource != nil {
		err = errors.Join(err, closeSource())
		closeSource = nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("reading native Codex transcript: %w", err)
	}
	return installCodex(ctx, cwd, source, thread, pages)
}

// codexSiblingRoot returns the paired sessions/archived_sessions path when root
// ends in one of them. Set slash true for S3 URIs.
func codexSiblingRoot(root string, slash bool) (string, bool) {
	trimmed := strings.TrimRight(root, `/\`)
	var base, dir string
	if slash {
		i := strings.LastIndex(trimmed, "/")
		if i <= 0 {
			return "", false
		}
		base, dir = trimmed[i+1:], trimmed[:i]
	} else {
		base, dir = filepath.Base(trimmed), filepath.Dir(trimmed)
	}
	other := map[string]string{"sessions": "archived_sessions", "archived_sessions": "sessions"}[base]
	if other == "" {
		return "", false
	}
	if slash {
		return dir + "/" + other, true
	}
	return filepath.Join(dir, other), true
}

// codexMirrorRoots derives the mirrored Codex root from anchor (stripping any
// trailing YYYY/MM/DD folder) and pairs an existing sibling sessions or
// archived_sessions folder inside mirror.
func codexMirrorRoots(mirror, anchor string) (string, []string, error) {
	dir := filepath.Dir(anchor)
	parts := strings.Split(filepath.ToSlash(dir), "/")
	if len(parts) >= 3 {
		if _, err := time.Parse("2006/01/02", strings.Join(parts[len(parts)-3:], "/")); err == nil {
			dir = filepath.Dir(filepath.Dir(filepath.Dir(dir)))
		}
	}
	if !withinResolved(mirror, dir) {
		return "", nil, errors.New("native Codex mirror source is outside mirror")
	}
	var roots []string
	if within(mirror, dir) {
		roots = append(roots, dir)
	}
	if sibling, ok := codexSiblingRoot(dir, false); ok && within(mirror, sibling) {
		roots = append(roots, sibling)
	}
	if len(roots) == 0 {
		return "", nil, errSourceUnavailable
	}
	return dir, roots, nil
}

func withinResolved(root, name string) bool {
	resolvedRoot, err := pathutil.ResolveAbsolute(root)
	if err != nil {
		return false
	}
	resolvedName, err := pathutil.ResolveAbsolute(name)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedName)
	return err == nil && filepath.IsLocal(rel)
}

// codexLocalRoots pairs the selected local root with any configured sibling
// sessions/archived_sessions root, preserved home association, or additional
// configured root holding anchor.
func codexLocalRoots(candidates []string, metadata map[string][]string, selected, anchor string) []string {
	roots := []string{selected}
	selectedHomes := codexMetadataHomes(metadata, selected)
	sibling, hasSibling := codexSiblingRoot(selected, false)
	resolvedSibling := ""
	if len(selectedHomes) == 0 {
		if resolved, err := pathutil.ResolveAbsolute(selected); err == nil {
			resolvedSibling, _ = codexSiblingRoot(resolved, false)
		}
	}
	for _, candidate := range candidates {
		if slices.Contains(roots, candidate) {
			continue
		}
		resolved, err := pathutil.ResolveAbsolute(candidate)
		if err == nil {
			if rel, relErr := filepath.Rel(resolved, anchor); relErr == nil && filepath.IsLocal(rel) {
				roots = append(roots, candidate)
				continue
			}
		}
		if len(selectedHomes) > 0 {
			if codexSharesHome(selectedHomes, codexCandidateHomes(metadata, candidate)) {
				roots = append(roots, candidate)
			}
			continue
		}
		if hasSibling && (candidate == sibling || (err == nil && resolvedSibling != "" && resolved == resolvedSibling)) {
			roots = append(roots, candidate)
		}
	}
	return roots
}

func codexMetadataHomes(metadata map[string][]string, root string) []string {
	raw := metadata[root]
	if len(raw) == 0 {
		if resolved, err := pathutil.ResolveAbsolute(root); err == nil {
			raw = metadata[resolved]
		}
	}
	if len(raw) == 0 {
		return nil
	}
	homes := make([]string, 0, len(raw))
	for _, home := range raw {
		if codexHomeSlotKind(home, root) != "" {
			homes = append(homes, codexHomeKey(home))
		}
	}
	return homes
}

// codexHomeSlotKind reports whether root is home's sessions ("sessions") or
// archived_sessions ("archived_sessions") slot, directly or through a symlink.
func codexHomeSlotKind(home, root string) string {
	resolvedRoot, err := pathutil.ResolveAbsolute(root)
	if err != nil {
		return ""
	}
	rootKey := codexHomeKey(resolvedRoot)
	for _, slot := range []string{"sessions", "archived_sessions"} {
		resolvedSlot, err := pathutil.ResolveAbsolute(filepath.Join(home, slot))
		if err == nil && codexHomeKey(resolvedSlot) == rootKey {
			return slot
		}
	}
	return ""
}

// codexLocalRootArchived reports whether candidate is bound through
// ProviderMetadata solely as a home's archived_sessions slot (for example when
// archived_sessions symlinks to a directory with another basename).
func codexLocalRootArchived(metadata map[string][]string, preferredHomes []string, candidate string) bool {
	if len(metadata) == 0 {
		return false
	}
	raw := metadata[candidate]
	if len(raw) == 0 {
		if resolved, err := pathutil.ResolveAbsolute(candidate); err == nil {
			raw = metadata[resolved]
		}
	}
	if len(raw) == 0 {
		return false
	}
	classify := func(homes []string) (matched, archived bool) {
		for _, home := range homes {
			switch codexHomeSlotKind(home, candidate) {
			case "sessions":
				return true, false
			case "archived_sessions":
				matched, archived = true, true
			}
		}
		return matched, archived
	}
	if len(preferredHomes) > 0 {
		var scoped []string
		for _, home := range raw {
			if slices.Contains(preferredHomes, codexHomeKey(home)) {
				scoped = append(scoped, home)
			}
		}
		if matched, archived := classify(scoped); matched {
			return archived
		}
	}
	_, archived := classify(raw)
	return archived
}

func codexCandidateHomes(metadata map[string][]string, candidate string) []string {
	if homes := codexMetadataHomes(metadata, candidate); len(homes) > 0 {
		return homes
	}
	if _, ok := codexSiblingRoot(candidate, false); ok {
		return []string{codexHomeKey(filepath.Dir(candidate))}
	}
	return nil
}

func codexHomeKey(home string) string {
	if key, err := pathutil.LocalComparisonKey(home); err == nil {
		return key
	}
	return filepath.Clean(home)
}

func codexSharesHome(a, b []string) bool {
	for _, home := range a {
		if slices.Contains(b, home) {
			return true
		}
	}
	return false
}

// codexArchived uses only the selected root and its relative coordinates.
func codexArchived(root, relative string) bool {
	root = strings.ReplaceAll(root, `\`, "/")
	return path.Base(root) == "archived_sessions" || strings.HasPrefix(relative, "archived_sessions/")
}

func installCodex(ctx context.Context, cwd, source, thread string, pages []codexPage) (Result, error) {
	if len(pages) == 0 {
		return Result{}, errors.New("native Codex lineage is unavailable")
	}
	root, err := capture.ProducerRoot(capture.ProviderCodex, "")
	if err != nil {
		return Result{}, err
	}
	// The resume line repeats a supplied home as the absolute folder the
	// thread was installed in, so a shell without the override, or with a
	// different working directory, still resumes this copy.
	var home string
	if os.Getenv("CODEX_HOME") != "" {
		home = filepath.Dir(root)
	}
	command := codexResumeCommand(thread, cwd, home, runtime.GOOS == "windows")
	files := make([]installFile, 0, len(pages))
	paths := make([]string, 0, len(pages))
	for _, page := range pages {
		date, _, err := codexDate(page.name)
		if err != nil {
			return Result{}, err
		}
		base := path.Base(page.name)
		rel := path.Join(date, base)
		if err := rawpath.Validate(rel, rawpath.DefaultMaxBytes); err != nil {
			return Result{}, fmt.Errorf("invalid native Codex destination: %w", err)
		}
		dest := filepath.Join(root, filepath.FromSlash(rel))
		if err := rejectLinkedCodexDateDirs(root, date); err != nil {
			return Result{}, err
		}
		files = append(files, installFile{dest, page.data})
		paths = append(paths, dest)
	}
	newest := pages[len(pages)-1]
	// Native lookup can find the same rollout in either tree, under another
	// date or compression spelling. Refuse different raw bytes before writing.
	for _, nativeRoot := range []string{root, filepath.Join(filepath.Dir(root), "archived_sessions")} {
		if _, err := os.Lstat(nativeRoot); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return Result{}, err
		}
		resolvedRoot, err := filepath.EvalSymlinks(nativeRoot)
		if err != nil {
			return Result{}, err
		}
		info, err := os.Stat(resolvedRoot)
		if err != nil {
			return Result{}, err
		}
		if !info.IsDir() {
			return Result{}, fmt.Errorf("invalid native Codex root: %s", nativeRoot)
		}
		err = filepath.WalkDir(resolvedRoot, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			key := parser.CodexSessionUUIDFromFilename(entry.Name())
			keyThread := parser.CodexThreadIDFromSessionKey(key)
			rollout := strings.TrimPrefix(key, keyThread+"_")
			for i, page := range pages {
				if key == "" || rollout != page.rollout {
					continue
				}
				if !entry.Type().IsRegular() {
					return fmt.Errorf("invalid native Codex destination: %s", name)
				}
				data, err := readStableFile(ctx, resolvedRoot, name, maxSourceBytes)
				if err != nil {
					return err
				}
				if !bytes.Equal(data, page.data) {
					if i == len(pages)-1 && codexResumedCopy(ctx, name, data, thread, page) {
						return fmt.Errorf("%w: %s; it holds this session, resume it with: %s", errDestinationDiffers, name, command)
					}
					return fmt.Errorf("%w: %s", errDestinationDiffers, name)
				}
			}
			return nil
		})
		if err != nil {
			return Result{}, err
		}
	}
	changed, err := publishFiles(ctx, files)
	if errors.Is(err, errDestinationDiffers) {
		dest := files[len(files)-1].path
		if existing, _, readErr := readFile(ctx, dest, maxSourceBytes); readErr == nil && codexResumedCopy(ctx, dest, existing, thread, newest) {
			return Result{}, fmt.Errorf("%w; it holds this session, resume it with: %s", err, command)
		}
	}
	if err != nil {
		return Result{}, err
	}
	status := "unchanged"
	if changed {
		status = "installed"
	}
	return Result{
		Source:  source,
		Paths:   paths,
		Cwd:     cwd,
		Command: command,
		Status:  status,
	}, nil
}

// codexResumedCopy reports whether existing is the same thread/rollout with the
// original materialized bytes as a prefix (as happens after resuming in Codex,
// including when Codex unpacks a compressed rollout to plain JSONL).
func codexResumedCopy(ctx context.Context, name string, existing []byte, thread string, page codexPage) bool {
	if !bytes.HasPrefix(existing, page.data) {
		if !strings.HasSuffix(path.Base(page.name), ".jsonl.zst") || strings.HasSuffix(path.Base(filepath.ToSlash(name)), ".jsonl.zst") {
			return false
		}
		decoded, err := decodeCodexBytes(ctx, page.data)
		if err != nil || !bytes.HasPrefix(existing, decoded) {
			return false
		}
	}
	got, err := inspectCodexPage(ctx, filepath.ToSlash(name), existing)
	return err == nil && got.rollout == page.rollout && (got.thread == thread || got.thread == page.thread)
}

// rejectLinkedCodexDateDirs refuses an existing year, month, or day folder
// under root that is not a plain directory. Codex discovery and the
// duplicate-bytes check skip linked folders, so installing through one would
// report a thread Codex cannot find. A linked sessions root is followed.
func rejectLinkedCodexDateDirs(root, date string) error {
	dir := root
	for part := range strings.SplitSeq(date, "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid native Codex destination: %s is not a plain directory", dir)
		}
	}
	return nil
}

// codexResumeCommand prints the shell line that resumes the thread in cwd.
// A non-empty home is set as CODEX_HOME for that command only.
func codexResumeCommand(thread, cwd, home string, windows bool) string {
	if windows {
		command := "codex resume " + shellquote.PowerShell(thread) + " -C " + shellquote.PowerShell(cwd)
		if home == "" {
			return command
		}
		return "& { $oldHome = $env:CODEX_HOME; try { $env:CODEX_HOME = " + shellquote.PowerShell(home) + "; " + command + " } finally { $env:CODEX_HOME = $oldHome } }"
	}
	command := "codex resume " + shellquote.POSIX(thread) + " -C " + shellquote.POSIX(cwd)
	if home == "" {
		return command
	}
	return "CODEX_HOME=" + shellquote.POSIX(home) + " " + command
}
