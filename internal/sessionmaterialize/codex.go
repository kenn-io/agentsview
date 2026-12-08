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

	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/rawpath"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/shellquote"
)

func materializeCodex(ctx context.Context, cfg config.Config, database *db.DB, session *db.Session, cwd string) (_ Result, retErr error) {
	host, raw := parser.StripHostPrefix(session.ID)
	key, ok := strings.CutPrefix(raw, "codex:")
	thread := parser.CodexThreadIDFromSessionKey(key)
	if !ok || !capture.ValidUUID(thread) {
		return Result{}, errors.New("invalid native Codex session identity")
	}
	if database != nil {
		owners, err := database.ArchiveSessionOwners(ctx, session.ID)
		if err != nil {
			return Result{}, err
		}
		if len(owners) > 0 {
			if owners[0].NativeSessionID != raw || owners[0].Source.DeviceID != session.Machine {
				return Result{}, errors.New("archive session identity differs")
			}
			var pages []codexPage
			snapshot, err := archivesource.ReadCodexSnapshot(ctx, cfg.ArchiveSources, owners, maxSourceBytes, func(root string, names, ancestors []string, read func(context.Context, string, int64) ([]byte, error), resolve archivesource.CodexAncestry) error {
				var err error
				archived := make(map[string]bool)
				for _, name := range names {
					archived[name] = codexArchived(root, name)
				}
				pages, err = codexLineage(ctx, thread, names, ancestors, archived, read, resolve)
				return err
			})
			if err != nil {
				return Result{}, fmt.Errorf("reading native Codex transcript: %w", err)
			}
			return installCodex(ctx, cwd, "snapshot:"+snapshot, session.ID, thread, pages)
		}
	}
	source, err := storedSource(session, host)
	if err != nil {
		return Result{}, err
	}
	var names []string
	archived := make(map[string]bool)
	var read func(context.Context, string, int64) ([]byte, error)
	var closeSource func() error
	if host != "" && host != session.Machine && strings.HasPrefix(source, "s3://") {
		return Result{}, errors.New("native Codex S3 source host differs")
	}
	if strings.HasPrefix(source, "s3://") {
		root := ""
		var matchingRoots []string
		for _, candidate := range cfg.ResolveDirs(parser.AgentCodex) {
			if !strings.HasPrefix(candidate, "s3://") {
				continue
			}
			machine := s3SourceMachine(cfg, parser.AgentCodex, candidate)
			if machine == session.Machine {
				matchingRoots = append(matchingRoots, candidate)
				if strings.HasPrefix(source, strings.TrimSuffix(candidate, "/")+"/") && (root == "" || len(candidate) < len(root)) {
					root = candidate
				}
			}
		}
		p, valid := parser.S3ProviderFor(parser.AgentCodex)
		if root == "" || !valid || p.S3SessionID(source) != raw {
			return Result{}, errors.New("native Codex S3 source identity differs")
		}
		roots := []string{root}
		base := path.Base(root)
		if base == "sessions" || base == "archived_sessions" {
			for _, candidate := range matchingRoots {
				other := path.Base(candidate)
				if candidate != root && path.Dir(strings.TrimSuffix(candidate, "/")) == path.Dir(strings.TrimSuffix(root, "/")) && (other == "sessions" || other == "archived_sessions") {
					roots = append(roots, candidate)
				}
			}
		}
		sizes := make(map[string]int64)
		relative := make(map[string]string)
		for _, candidate := range roots {
			objects, err := parser.ListS3ObjectsContext(ctx, candidate)
			if err != nil {
				return Result{}, err
			}
			for _, obj := range objects {
				rel, ok := strings.CutPrefix(obj.URI, strings.TrimSuffix(candidate, "/")+"/")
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
		read = func(ctx context.Context, name string, limit int64) (_ []byte, readErr error) {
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
	} else {
		var root string
		var roots []string
		archiveRoots := make(map[string]bool)
		var anchor, lookup string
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
			root, roots, archiveRoots, err = codexMirrorGroup(ctx, mirror, anchor, host)
			if err != nil {
				return Result{}, err
			}
		} else {
			if source == "" {
				return Result{}, errors.New("native Codex resume requires an original transcript")
			}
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
				return Result{}, errors.New("native Codex source outside configured roots")
			}
			// Look the transcript up under the root as configured, as discovery
			// reports it, rather than through the root's resolved symlinks;
			// ownership follows that path too, as ingestion attributes it.
			lookup = filepath.Join(root, anchorRel)
			if !ownsLocalFile(cfg, session, parser.AgentCodex, lookup) {
				return Result{}, errors.New("native Codex source is in a configured root another machine owns")
			}
			roots, archiveRoots = codexConfiguredGroup(cfg, candidates, root, anchor)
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
		provider, valid := parser.NewProvider(parser.AgentCodex, providerCfg)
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
		seen := make(map[string]bool)
		addCandidate := func(path string) {
			name := filepath.ToSlash(path)
			if seen[name] {
				return
			}
			seen[name] = true
			names = append(names, name)
			var matched string
			for _, candidate := range roots {
				rel, err := filepath.Rel(candidate, path)
				isArchive, known := archiveRoots[candidate]
				_, matchedKnown := archiveRoots[matched]
				if err == nil && filepath.IsLocal(rel) && ((known && !matchedKnown) || (known == matchedKnown && len(candidate) > len(matched))) {
					matched = candidate
					archived[name] = isArchive || !known && codexArchived(candidate, filepath.ToSlash(rel))
				}
			}
		}
		if err := discovery.DiscoverEach(ctx, func(ref parser.SourceRef) error {
			if host == "" && !ownsLocalFile(cfg, session, parser.AgentCodex, ref.DisplayPath) {
				return nil
			}
			addCandidate(ref.DisplayPath)
			return nil
		}); err != nil {
			return Result{}, err
		}
		// Discovery walks only the top level and dated folders; the validated
		// archived transcript stays a candidate wherever it sits in its root,
		// unless discovery already found the same file under another path.
		if found && !codexDiscoveredFile(names, ref.DisplayPath) {
			addCandidate(ref.DisplayPath)
		}
		read = func(ctx context.Context, name string, limit int64) ([]byte, error) {
			name = filepath.FromSlash(name)
			for _, candidate := range roots {
				if within(candidate, name) {
					return readStableFile(ctx, candidate, name, limit)
				}
			}
			return nil, errors.New("native Codex source outside configured roots")
		}
	}
	pages, err := codexLineage(ctx, thread, names, nil, archived, read, nil)
	if closeSource != nil {
		err = errors.Join(err, closeSource())
		closeSource = nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("reading native Codex transcript: %w", err)
	}
	return installCodex(ctx, cwd, source, session.ID, thread, pages)
}

// codexDiscoveredFile reports whether names already holds path's file, by
// name or through an alias such as a linked root.
func codexDiscoveredFile(names []string, path string) bool {
	info, err := os.Stat(path)
	for _, name := range names {
		name = filepath.FromSlash(name)
		if name == path {
			return true
		}
		if err == nil && filepath.Base(name) == filepath.Base(path) {
			if other, statErr := os.Stat(name); statErr == nil && os.SameFile(info, other) {
				return true
			}
		}
	}
	return false
}

// codexConfiguredGroup includes anchor roots and proven native home partners.
func codexConfiguredGroup(cfg config.Config, candidates []string, selected, anchor string) ([]string, map[string]bool) {
	roots := []string{selected}
	archived := make(map[string]bool)
	metadata := cfg.ProviderMetadata[parser.AgentCodex]
	for _, candidate := range candidates {
		resolved, err := pathutil.ResolveAbsolute(candidate)
		rel, relErr := filepath.Rel(resolved, anchor)
		for _, home := range metadata[candidate] {
			live, liveErr := pathutil.ResolveAbsolute(filepath.Join(home, "sessions"))
			archive, archiveErr := pathutil.ResolveAbsolute(filepath.Join(home, "archived_sessions"))
			if err != nil || relErr != nil || !filepath.IsLocal(rel) || liveErr != nil || archiveErr != nil || (resolved != live && resolved != archive) {
				continue
			}
			for _, partner := range candidates {
				partnerPath, partnerErr := pathutil.ResolveAbsolute(partner)
				if partnerErr != nil || (partnerPath != live && partnerPath != archive) {
					continue
				}
				archived[partner] = partnerPath == archive
				if !slices.Contains(roots, partner) {
					roots = append(roots, partner)
				}
			}
		}
		if ((err == nil && relErr == nil && filepath.IsLocal(rel)) || (len(metadata[selected]) == 0 && (filepath.Base(selected) == "sessions" || filepath.Base(selected) == "archived_sessions") && filepath.Dir(candidate) == filepath.Dir(selected) && (filepath.Base(candidate) == "sessions" || filepath.Base(candidate) == "archived_sessions"))) && !slices.Contains(roots, candidate) {
			roots = append(roots, candidate)
		}
	}
	return roots, archived
}

// codexArchived uses only the selected root and its relative coordinates.
func codexArchived(root, relative string) bool {
	root = strings.ReplaceAll(root, `\`, "/")
	return path.Base(root) == "archived_sessions" || strings.HasPrefix(relative, "archived_sessions/")
}

func installCodex(ctx context.Context, cwd, source, requestedID, thread string, pages []codexPage) (Result, error) {
	if pages == nil {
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
			for _, page := range pages {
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
					return fmt.Errorf("native Codex destination differs: %s", name)
				}
			}
			return nil
		})
		if err != nil {
			return Result{}, err
		}
	}
	changed, err := publishFiles(ctx, files)
	if err != nil {
		return Result{}, err
	}
	status := "unchanged"
	if changed {
		status = "installed"
	}
	return Result{
		Source:        source,
		Paths:         paths,
		Cwd:           cwd,
		Command:       codexResumeCommand(thread, cwd, home, runtime.GOOS == "windows"),
		Status:        status,
		RequestedID:   requestedID,
		InstalledPage: path.Base(pages[len(pages)-1].name),
	}, nil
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
