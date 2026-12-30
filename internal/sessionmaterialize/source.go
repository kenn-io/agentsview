package sessionmaterialize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/remotesync"
)

const maxSourceBytes = 512 << 20

var (
	errSourceSize        = errors.New("native source exceeds size limit")
	errSourceUnavailable = errors.New("native transcript is unavailable from configured sources")
)

func sourceReadError(err error) error {
	if errors.Is(err, errSourceUnavailable) {
		return fmt.Errorf("reading native transcript: native resume requires the original transcript: %w", err)
	}
	return fmt.Errorf("reading native transcript: %w", err)
}

type sourceFile struct {
	rel  string
	data []byte
}

type Result struct {
	Source          string   `json:"source"`
	Paths           []string `json:"paths"`
	Cwd             string   `json:"cwd"`
	Command         string   `json:"command"`
	Status          string   `json:"status"`
	ConfigDir       string   `json:"-"`
	ProjectOverride string   `json:"-"`
}

// Materialize installs a Claude transcript and its own native dependencies.
// Materialize installs from configured native sources, or from an attached
// archive when called with (database, session, cwd). The four-argument form
// (session, cwd) remains supported for callers without the local archive DB.
func Materialize(ctx context.Context, cfg config.Config, args ...any) (Result, error) {
	var database *archivedb.DB
	var session *db.Session
	var cwd string
	switch len(args) {
	case 2:
		session, _ = args[0].(*db.Session)
		cwd, _ = args[1].(string)
	case 3:
		database, _ = args[0].(*archivedb.DB)
		session, _ = args[1].(*db.Session)
		cwd, _ = args[2].(string)
	default:
		return Result{}, errors.New("materialize requires a session and cwd")
	}
	if session == nil || cwd == "" {
		return Result{}, errors.New("materialize requires a session and cwd")
	}
	return MaterializeWithDB(ctx, cfg, database, session, cwd)
}

// MaterializeWithDB also recognizes sessions imported from an attached raw
// archive and reconstructs their selected transcript snapshot before install.
func MaterializeWithDB(ctx context.Context, cfg config.Config, database *archivedb.DB, session *db.Session, cwd string) (Result, error) {
	if session == nil || (session.Agent != "claude" && session.Agent != "pi" && session.Agent != "codex") {
		return Result{}, errors.New("only Claude, Pi and Codex sessions can currently be installed")
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return Result{}, err
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return Result{}, fmt.Errorf("cwd must be an existing directory: %s", cwd)
	}
	if session.Agent == "pi" {
		return materializePi(ctx, cfg, session, cwd)
	}
	if session.Agent == "codex" {
		return materializeCodex(ctx, cfg, database, session, cwd)
	}
	host, id := parser.StripHostPrefix(session.ID)
	if !capture.ValidUUID(id) {
		return Result{}, errors.New("native Claude UUID required; archive-only fork sessions are unsupported")
	}
	var files []sourceFile
	var owners []db.ArchiveSessionProvenance
	if database != nil {
		if owners, err = database.ArchiveSessionOwners(ctx, session.ID); err != nil {
			return Result{}, err
		}
	}
	var source string
	fromArchive := true
	if useRetained(cfg, session, owners) {
		files, source, err = readRetainedSource(ctx, cfg, database, session, owners, id)
	} else if len(owners) != 0 {
		if owners[0].NativeSessionID != id || owners[0].Source.DeviceID != session.Machine {
			return Result{}, errors.New("archive session identity differs")
		}
		var snapshot string
		files, snapshot, err = readSnapshotSource(ctx, cfg, owners, id)
		source = "snapshot:" + snapshot
		if errors.Is(err, archivesource.ErrSnapshotUnavailable) && hasDirectoryOwner(owners) {
			snapshotErr := err
			files, source, err = readRetainedSource(ctx, cfg, database, session, owners, id)
			if err != nil {
				return Result{}, sourceReadError(errors.Join(snapshotErr, err))
			}
		}
	} else {
		fromArchive = false
		if source, err = storedSource(session, host); err != nil {
			return Result{}, err
		}
	}
	if !fromArchive && strings.HasPrefix(source, "s3://") {
		if host != "" && host != session.Machine {
			return Result{}, errors.New("S3 source host does not match session identity")
		}
		files, err = readS3Source(ctx, cfg, session.Machine, source, id, maxSourceBytes)
	} else if !fromArchive && host != "" {
		if !slices.ContainsFunc(cfg.RemoteHosts, func(remote config.RemoteHost) bool { return remote.Host == host }) {
			return Result{}, errors.New("session host is not configured")
		}
		remotePath, ok := strings.CutPrefix(source, host+":")
		if !ok || remotePath == "" {
			return Result{}, errors.New("mirror source host does not match session identity")
		}
		files, err = readMirrorSource(ctx, remotesync.MirrorDir(cfg.DataDir, host), remotePath, id)
	} else if !fromArchive {
		files, source, err = readConfiguredLocal(ctx, cfg, session, source, id)
		if errors.Is(err, errSourceUnavailable) {
			if found, err := archivesource.HasRetainedSession(ctx, cfg, database, session, "claude", id); err != nil {
				return Result{}, sourceReadError(err)
			} else if !found {
				return Result{}, sourceReadError(errSourceUnavailable)
			}
			files, source, err = readRetainedSource(ctx, cfg, database, session, nil, id)
		}
	}
	if err != nil {
		return Result{}, sourceReadError(err)
	}
	parent := session.SourceSessionID
	if parent != "" {
		parentHost, rawParent := parser.StripHostPrefix(parent)
		if (strings.Contains(parent, "~") && (parentHost == "" || parentHost != session.Machine)) || !capture.ValidUUID(rawParent) {
			return Result{}, errors.New("invalid source session identity")
		}
		parent = rawParent
	}
	primary, err := clearClaudeWorktree(files[0].data, id, parent) //nolint:nilaway // Successful source reads always include the primary file.
	if err != nil {
		return Result{}, err
	}
	files[0].data = primary
	dest, home, projectOverride, err := claudeDestination(cwd, id)
	if err != nil {
		return Result{}, err
	}
	installed := make([]installFile, 0, len(files))
	base := strings.TrimSuffix(dest, ".jsonl")
	for _, f := range files[1:] {
		installed = append(installed, installFile{filepath.Join(base, filepath.FromSlash(f.rel)), f.data})
	}
	installed = append(installed, installFile{dest, files[0].data})
	paths := make([]string, len(installed))
	for i, f := range installed {
		paths[i] = f.path
	}
	changed, err := publishFiles(ctx, installed)
	if err != nil {
		return Result{}, err
	}
	status := "unchanged"
	if changed {
		status = "installed"
	}
	return Result{
		Source:          source,
		Paths:           paths,
		Cwd:             cwd,
		Command:         claudeResumeCommand(cwd, id, home, projectOverride, runtime.GOOS == "windows"),
		Status:          status,
		ConfigDir:       home,
		ProjectOverride: projectOverride,
	}, nil
}

func readSnapshotSource(ctx context.Context, cfg config.Config, owners []db.ArchiveSessionProvenance, id string) (_ []sourceFile, snapshot string, retErr error) {
	tree, primary, snapshot, err := archivesource.MaterializeSnapshot(ctx, cfg.ArchiveSources, owners, "claude", maxSourceBytes)
	if err != nil {
		return nil, "", err
	}
	defer func() { retErr = errors.Join(retErr, tree.Cleanup()) }()
	name, err := tree.EntryPath(primary)
	if err != nil {
		return nil, "", err
	}
	files, err := readLocalSource(ctx, tree.Root(), name, id, maxSourceBytes)
	return files, snapshot, err
}

// readMirrorSource holds the mirror lock while reading so a concurrent remote
// sync cannot replace files between the containment checks and the read.
func readMirrorSource(ctx context.Context, root, remotePath, id string) (files []sourceFile, err error) {
	name, err := remotesync.SafeRemappedRemotePath(root, remotePath)
	if err != nil {
		return nil, err
	}
	lock, err := remotesync.AcquireMirrorLock(ctx, root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if _, err := os.Stat(name); errors.Is(err, os.ErrNotExist) {
		return nil, errSourceUnavailable
	}
	return readLocalSource(ctx, root, name, id, maxSourceBytes)
}

// rootMachine returns the machine that owns a configured root.
func rootMachine(cfg config.Config, agent parser.AgentType, root string) string {
	if machine := cfg.SourceMachines[agent][root]; machine != "" {
		return machine
	}
	return cfg.LocalSessionMachine()
}

// storedSource returns the archived source path. Only an unqualified local
// session may lack one; mirror and S3 sessions need it to find their original.
func storedSource(session *db.Session, host string) (string, error) {
	if session.FilePath != nil && *session.FilePath != "" {
		return *session.FilePath, nil
	}
	if host == "" {
		return "", nil
	}
	return "", sourceReadError(errSourceUnavailable)
}

// pathMachine returns the machine ingestion attributes a source path to: the
// longest labeled root containing the path as discovered, compared without
// resolving symlinks (sync's Engine.configuredMachineForPath), else the local
// machine. A project linked into another machine's root stays this root's.
func pathMachine(cfg config.Config, agent parser.AgentType, name string) string {
	machine := cfg.LocalSessionMachine()
	key, err := pathutil.LocalComparisonKey(name)
	if err != nil {
		return machine
	}
	best := ""
	for root, candidate := range cfg.SourceMachines[agent] {
		rootKey, err := pathutil.LocalComparisonKey(root)
		if err != nil || len(rootKey) <= len(best) {
			continue
		}
		if rel, err := filepath.Rel(rootKey, key); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		best, machine = rootKey, candidate
	}
	return machine
}

func isLocalSessionMachine(cfg config.Config, machine string) bool {
	return machine == "" || machine == "local" || machine == cfg.LocalSessionMachine() || (cfg.LocalMachineName != "" && machine == cfg.LocalMachineName)
}

// ownedLocalRoots returns the configured local roots owned by the session's
// machine, using the same ownership rules as ingestion.
func ownedLocalRoots(cfg config.Config, session *db.Session, agent parser.AgentType) []string {
	var roots []string
	for _, root := range cfg.ResolveDirs(agent) {
		if !strings.HasPrefix(root, "s3://") && ownsMachine(cfg, session, rootMachine(cfg, agent, root)) {
			roots = append(roots, root)
		}
	}
	return roots
}

// ownsMachine reports whether a source attributed to machine belongs to the
// session's machine.
func ownsMachine(cfg config.Config, session *db.Session, machine string) bool {
	return machine == session.Machine || (machine == cfg.LocalSessionMachine() && isLocalSessionMachine(cfg, session.Machine))
}

// ownsLocalFile reports whether the session's machine owns a local file.
// Like ingestion, it attributes the file by pathMachine, so a nested root
// labeled for another machine keeps its files from this machine's sessions
// even under a root this machine owns.
func ownsLocalFile(cfg config.Config, session *db.Session, agent parser.AgentType, name string) bool {
	return ownsMachine(cfg, session, pathMachine(cfg, agent, name))
}

// findLocalSource selects the session's transcript under the local roots its
// machine owns, using the same ownership rules as ingestion, and returns the
// directory reads must stay within.
func findLocalSource(ctx context.Context, cfg config.Config, session *db.Session, agent parser.AgentType, stored string, match func(string) (bool, error)) (name, boundary string, err error) {
	roots := ownedLocalRoots(cfg, session, agent)
	provider, ok := providers.New(agent, parser.ProviderConfig{Roots: roots, Machine: cfg.LocalSessionMachine(), SourceMachines: cfg.SourceMachines[agent]})
	if !ok {
		return "", "", errors.New("native source provider unavailable")
	}
	name, err = uniqueLocalSource(ctx, provider, stored, func(name string) (bool, error) {
		if !ownsLocalFile(cfg, session, agent, name) {
			return false, nil
		}
		return match(name)
	})
	if err != nil {
		return "", "", err
	}
	// Preserve the configured-root boundary for sources inside it. External
	// linked projects are confined to the provider-selected project instead.
	boundary = filepath.Dir(name)
	for _, root := range roots {
		if within(root, name) {
			boundary = root
			break
		}
	}
	return name, boundary, nil
}

func readConfiguredLocal(ctx context.Context, cfg config.Config, session *db.Session, stored, id string) ([]sourceFile, string, error) {
	name, boundary, err := findLocalSource(ctx, cfg, session, parser.AgentClaude, stored, func(name string) (bool, error) {
		return filepath.Base(name) == id+".jsonl", nil
	})
	if err != nil {
		return nil, "", err
	}
	files, err := readLocalSource(ctx, boundary, name, id, maxSourceBytes)
	return files, name, err
}

// uniqueLocalSource returns the transcript accept admits: the archived path
// when it still resolves and passes, otherwise the one discovered under the
// provider's roots. Every candidate passes the same accept; incomplete
// discovery or a second physical file fails instead of guessing, and aliases
// of one file, such as overlapping roots or symlinks, count once.
func uniqueLocalSource(ctx context.Context, provider parser.Provider, stored string, accept func(string) (bool, error)) (string, error) {
	ref, found, err := provider.FindSource(ctx, parser.FindSourceRequest{StoredFilePath: stored})
	if err != nil {
		return "", err
	}
	if found {
		name := filepath.Clean(ref.DisplayPath)
		if ok, err := accept(name); err != nil || ok {
			return name, err
		}
	}
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	if !ok {
		return "", errors.New("native source provider unavailable")
	}
	var match string
	var matchInfo os.FileInfo
	err = discoverer.DiscoverEach(ctx, func(ref parser.SourceRef) error {
		name := filepath.Clean(ref.DisplayPath)
		if ok, err := accept(name); err != nil || !ok {
			return err
		}
		info, err := os.Stat(name)
		if err != nil {
			return err
		}
		if matchInfo == nil {
			match, matchInfo = name, info
		} else if !os.SameFile(matchInfo, info) {
			return fmt.Errorf("ambiguous native transcript: %s and %s", match, name)
		}
		return nil
	})
	if err == nil && matchInfo == nil {
		err = errSourceUnavailable
	}
	return match, err
}

func within(root, name string) bool {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	name, err = filepath.EvalSymlinks(name)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, name)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func readLocalSource(ctx context.Context, root, name, id string, limit int64) ([]sourceFile, error) {
	if filepath.Base(name) != id+".jsonl" || !within(root, name) {
		return nil, errors.New("source identity or root mismatch")
	}
	data, info, err := readFile(ctx, name, limit)
	if err != nil {
		return nil, err
	}
	snapshots := map[string]os.FileInfo{name: info}
	out := []sourceFile{{data: data}}
	total := int64(len(data))
	base := strings.TrimSuffix(name, ".jsonl")
	for _, sub := range []string{"tool-results", "subagents"} {
		top := filepath.Join(base, sub)
		err = filepath.WalkDir(top, func(name string, entry fs.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) && name == top {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() || !within(root, name) {
				return fmt.Errorf("invalid session file: %s", name)
			}
			rel, err := filepath.Rel(base, name)
			if err != nil {
				return err
			}
			data, info, err := readFile(ctx, name, limit-total)
			if err != nil {
				return fmt.Errorf("cannot read %s: %w", rel, err)
			}
			snapshots[name] = info
			total += int64(len(data))
			out = append(out, sourceFile{rel: filepath.ToSlash(rel), data: data})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for name, before := range snapshots {
		after, err := os.Stat(name)
		if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
			return nil, fmt.Errorf("source changed while reading %s; retry when it is idle", name)
		}
	}
	return out, nil
}

func readFile(ctx context.Context, name string, limit int64) ([]byte, os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if before.Size() > limit {
		return nil, nil, errSourceSize
	}
	data, err := readBounded(ctxio.Reader{Context: ctx, Reader: f}, limit, before.Size())
	if err != nil {
		return nil, nil, err
	}
	return data, before, nil
}

// readStableFile reads a file under root and fails if it changed during the
// read, so a source that is still being written is never installed.
func readStableFile(ctx context.Context, root, name string, limit int64) ([]byte, error) {
	if !within(root, name) {
		return nil, errors.New("native source outside configured root")
	}
	data, before, err := readFile(ctx, name, limit)
	if err != nil {
		return nil, err
	}
	after, err := os.Stat(name)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return nil, errors.New("native source changed while reading; retry when idle")
	}
	return data, nil
}

// readBounded reads at most limit bytes. sizeHint presizes the buffer so a
// known-size read needs no regrowth; the spare MinRead bytes also absorb the
// worktree-clear record without copying the transcript again.
func readBounded(r io.Reader, limit, sizeHint int64) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(int(min(sizeHint, limit)) + bytes.MinRead)
	if _, err := buf.ReadFrom(io.LimitReader(r, limit+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > limit {
		return nil, errSourceSize
	}
	return buf.Bytes(), nil
}

// s3SourceMachine returns the machine that owns an S3 root: the one its
// layout names, else the configured label.
func s3SourceMachine(cfg config.Config, agent parser.AgentType, root string) string {
	if machine := parser.S3MachineFromRoot(root, agent); machine != "" {
		return machine
	}
	return rootMachine(cfg, agent, root)
}

func readS3Source(ctx context.Context, cfg config.Config, machine, uri, id string, limit int64) ([]sourceFile, error) {
	p, ok := providers.S3ProviderFor(parser.AgentClaude)
	if !ok || p.S3SessionID(uri) != id {
		return nil, errors.New("S3 source identity mismatch")
	}
	scan := p.S3Scanner()
	allowed := slices.ContainsFunc(cfg.ResolveDirs(parser.AgentClaude), func(root string) bool {
		if !strings.HasPrefix(root, "s3://") {
			return false
		}
		rel, ok := strings.CutPrefix(uri, strings.TrimSuffix(root, "/")+"/")
		if !ok {
			return false
		}
		return s3SourceMachine(cfg, parser.AgentClaude, root) == machine && path.Clean(rel) == rel && scan.Keep(rel, strings.Split(rel, "/"))
	})
	if !allowed {
		return nil, errors.New("S3 source is outside configured roots")
	}
	var total int64
	fetch := func(uri string) ([]byte, error) {
		r, err := parser.FetchS3ObjectContext(ctx, uri)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		data, err := readBounded(ctxio.Reader{Context: ctx, Reader: r}, limit-total, 0)
		total += int64(len(data))
		return data, err
	}
	data, err := fetch(uri)
	if err != nil {
		if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
			return nil, fmt.Errorf("%w: %w", errSourceUnavailable, err)
		}
		return nil, err
	}
	out := []sourceFile{{data: data}}
	base := strings.TrimSuffix(uri, ".jsonl")
	for _, sub := range []string{"tool-results", "subagents"} {
		prefix := base + "/" + sub + "/"
		objects, err := parser.ListS3ObjectsContext(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, obj := range objects {
			if obj.Size == 0 && strings.HasSuffix(obj.URI, "/") {
				continue
			}
			rel, ok := strings.CutPrefix(obj.URI, base+"/")
			if _, err := filepath.Localize(rel); !ok || err != nil || !strings.HasPrefix(rel, sub+"/") || strings.Contains(rel, `\`) {
				return nil, errors.New("unsafe S3 file path")
			}
			if obj.Size > limit-total {
				return nil, fmt.Errorf("cannot read %s: %w", rel, errSourceSize)
			}
			data, err := fetch(obj.URI)
			if err != nil {
				return nil, err
			}
			out = append(out, sourceFile{rel: rel, data: data})
		}
	}
	return out, nil
}

// useRetained keeps configured snapshots authoritative before considering directories.
func useRetained(cfg config.Config, session *db.Session, owners []db.ArchiveSessionProvenance) bool {
	if len(owners) != 0 {
		for _, source := range cfg.ArchiveSources {
			if source.Directory == "" && slices.ContainsFunc(owners, func(o db.ArchiveSessionProvenance) bool { return o.Attachment.SnapshotID == source.Snapshot }) {
				return false
			}
		}
		return hasDirectoryOwner(owners)
	}
	return session.FilePath != nil && strings.HasPrefix(*session.FilePath, "archive://")
}

func hasDirectoryOwner(owners []db.ArchiveSessionProvenance) bool {
	return slices.ContainsFunc(owners, func(o db.ArchiveSessionProvenance) bool {
		return strings.HasPrefix(o.Attachment.SnapshotID, "directory:")
	})
}

func readRetainedSource(ctx context.Context, cfg config.Config, database *archivedb.DB, session *db.Session, owners []db.ArchiveSessionProvenance, native string) (_ []sourceFile, source string, retErr error) {
	stored, _ := storedSource(session, "")
	tree, primary, source, err := archivesource.Retained(ctx, cfg, database, session.ID, session.Machine, native, "claude", stored, owners, maxSourceBytes, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() { retErr = errors.Join(retErr, tree.Cleanup()) }()
	name, err := tree.EntryPath(primary)
	if err != nil {
		return nil, "", err
	}
	files, err := readLocalSource(ctx, tree.Root(), name, native, maxSourceBytes)
	return files, source, err
}
