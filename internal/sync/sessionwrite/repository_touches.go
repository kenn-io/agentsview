package sessionwrite

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	gosync "sync"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codemode"
)

// repositoryTouchObserver resolves touched checkouts for one batch with a
// single worktree resolver and archive scope.
type repositoryTouchObserver struct {
	e       *Writer
	resolve WorktreeProjectResolver
	scope   export.IdentityScope
}

func (w *Writer) repositoryTouchObserver(ctx context.Context) (repositoryTouchObserver, error) {
	scope, err := w.DB.RepositoryTouchScope(ctx)
	return repositoryTouchObserver{e: w, resolve: w.LoadWorktreeProjectResolverContext(ctx), scope: scope}, err
}

type batchTouchObserver struct {
	once     gosync.Once
	observer repositoryTouchObserver
	err      error
}

func (b *batchTouchObserver) get(ctx context.Context, e *Writer) (repositoryTouchObserver, error) {
	b.once.Do(func() {
		b.observer, b.err = e.repositoryTouchObserver(ctx)
	})
	return b.observer, b.err
}

// finalizeObservedRowsWithObserver resolves paths after reconciliation and before input is stripped.
func (w *Writer) finalizeObservedRowsWithObserver(ctx context.Context, candidate ingest.Candidate, options ingest.ContentOptions, observe bool, batchObserver *batchTouchObserver) (ingest.PreparedSession, error) {
	if observe {
		if err := w.observeRepositoryTouchesWithObserver(ctx, candidate.Session, candidate.Messages, batchObserver); err != nil {
			return ingest.PreparedSession{}, err
		}
	}
	if options.ArchiveContent.UsageOnly() && options.ArchiveSalt == "" {
		if salt := w.DB.CachedArchiveSalt(); salt != "" {
			options.ArchiveSalt = salt
		} else if salt, err := w.DB.GetArchiveSalt(ctx); err == nil {
			options.ArchiveSalt = salt
		}
	}
	return ingest.FinalizeRows(ctx, candidate, options)
}

// ObserveRepositoryTouches captures evidence while the local checkout exists.
func (w *Writer) ObserveRepositoryTouches(ctx context.Context, session db.Session, msgs []db.Message) error {
	return w.observeRepositoryTouchesWithObserver(ctx, session, msgs, nil)
}

func (w *Writer) observeRepositoryTouchesWithObserver(ctx context.Context, session db.Session, msgs []db.Message, batchObserver *batchTouchObserver) error {
	if !db.IsRepositoryTouchAgent(session.Agent) {
		return nil
	}
	var (
		observer repositoryTouchObserver
		err      error
	)
	if batchObserver != nil {
		observer, err = batchObserver.get(ctx, w)
	} else {
		observer, err = w.repositoryTouchObserver(ctx)
	}
	if err == nil {
		observer.observe(session, msgs)
	}
	return err
}

// observe records touches for supported agents; callers select those agents.
func (o repositoryTouchObserver) observe(session db.Session, msgs []db.Message) {
	if session.Machine == "" {
		session.Machine = "local"
	}
	cache := map[string]export.ProjectReference{}
	resolve := func(path string) export.ProjectReference {
		if _, ok := cache[path]; !ok {
			cache[path], _ = o.reference(session, path)
		}
		return cache[path]
	}
	for i := range msgs {
		if msgs[i].SourceSubtype == parser.SourceSubtypeCodexPatchEvent {
			continue
		}
		for j := range msgs[i].ToolCalls {
			call := &msgs[i].ToolCalls[j]
			o.observeCall(session, call, resolve)
		}
	}
}

func (o repositoryTouchObserver) observeCall(session db.Session, call *db.ToolCall, resolve func(string) export.ProjectReference) {
	saved := call.RepositoryTouches
	call.RepositoryTouches = nil
	var paths []string
	var shell func(string, string)
	if (session.Agent == string(parser.AgentClaude) || session.Agent == string(parser.AgentCodex)) && !o.e.DB.ArchiveContent().UsageOnly() {
		shell = func(base, command string) {
			paths = append(paths, parser.ShellPaths(command, base, joinTouchPath)...)
		}
	}
	locations := repositoryTouchTargets(session.Cwd, *call, shell)
	if len(locations) > 0 && o.e.DB.ArchiveContent().UsageOnly() {
		o.prepareUsageTouch(call, session.ID)
		if !slices.ContainsFunc(locations, func(loc repositoryTouchLocation) bool { return !loc.readOnly }) {
			db.MarkUsageRepositoryTouchReadOnly(call)
		}
	}
	callReadOnly := db.IsReadOnlyRepositoryTouchCall(call.Category, call.ToolName)
	observed := make([]export.ProjectReference, 0, len(locations))
	same := func(a, b export.ProjectReference) bool {
		return a.Identity != nil && a.Identity.Key == b.Identity.Key && a.Identity.RootKey == b.Identity.RootKey
	}
	for _, loc := range locations {
		ref := resolve(loc.path)
		if ref.Identity == nil {
			continue
		}
		if loc.readOnly && !callReadOnly {
			ref.ReadOnly = true
		}
		if n := len(observed); n > 0 && same(observed[n-1], ref) {
			if !ref.ReadOnly {
				observed[n-1].ReadOnly = false
			}
			continue
		}
		observed = append(observed, ref)
	}
	for _, path := range paths {
		ref := resolve(path)
		if ref.Identity != nil && !same(resolve(session.Cwd), ref) && !slices.ContainsFunc(observed, func(other export.ProjectReference) bool { return same(other, ref) }) {
			ref.Shell = true
			observed = append(observed, ref)
		}
	}
	call.RepositoryTouches = observed
	if len(saved) > 0 {
		call.RepositoryTouches = db.MergeRepositoryTouchEvidence(saved, call.RepositoryTouches)
	}
}

func (o repositoryTouchObserver) prepareUsageTouch(call *db.ToolCall, sessionID string) {
	db.PrepareUsageRepositoryTouchKey(call, sessionID, o.scope.ArchiveSalt)
	if o.e.ArchiveRebuildIndex != nil {
		db.KeepUsageRebuildTouch(call)
	}
}

type repositoryTouchLocation struct {
	path     string
	readOnly bool
}

// repositoryTouchLocations lists a call's explicit working directory before
// its file target, resolving a relative target against that directory. Free
// text such as a shell command is never inspected.
func repositoryTouchLocations(sessionCwd string, call db.ToolCall) []string {
	targets := repositoryTouchTargets(sessionCwd, call, nil)
	if len(targets) == 0 {
		return nil
	}
	locations := make([]string, len(targets))
	for i, loc := range targets {
		locations[i] = loc.path
	}
	return locations
}

func repositoryTouchTargets(sessionCwd string, call db.ToolCall, shell func(string, string)) []repositoryTouchLocation {
	var fields map[string]any
	_ = json.Unmarshal([]byte(call.InputJSON), &fields)
	if len(fields) == 0 && call.FilePath == "" {
		if call.ToolName == "apply_patch" && call.InputJSON != "" {
			return patchedFileTouchTargets(sessionCwd, call.InputJSON)
		}
		if call.ToolName == "exec" && call.InputJSON != "" {
			return codexCodeModeTouchTargets(sessionCwd, call.InputJSON, shell)
		}
	}
	readOnly := db.IsReadOnlyRepositoryTouchCall(call.Category, call.ToolName)
	var locations []repositoryTouchLocation
	base := sessionCwd
	for _, key := range []string{"workdir", "cwd", "Cwd"} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			base = joinTouchPath(sessionCwd, value)
			locations = append(locations, repositoryTouchLocation{path: base, readOnly: readOnly})
			break
		}
	}
	if shell != nil && call.Category == "Bash" {
		commands, _ := parser.ShellInputCommands(call.InputJSON)
		for _, command := range commands {
			shell(base, command)
		}
	}
	target := call.FilePath
	if target == "" {
		target = parser.ResolveFilePathFromJSON(call.InputJSON)
	}
	if target == "" {
		target = structuredTouchPath(fields)
	}
	if target != "" {
		locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, target), readOnly: readOnly})
		return locations
	}
	if call.ToolName == "apply_patch" {
		if patch, ok := fields["patch"].(string); ok && patch != "" {
			locations = append(locations, patchedFileTouchTargets(base, patch)...)
		}
	}
	return locations
}

func structuredTouchPath(fields map[string]any) string {
	for _, key := range []string{
		"notebook_path",
		"Path",
		"TargetFile",
		"AbsolutePath",
		"DirectoryPath",
		"SearchPath",
	} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	for _, key := range []string{
		"AbsolutePathURI",
		"DirectoryPathURI",
		"SearchPathURI",
	} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			if decoded := parser.FileURIPath(value); decoded != "" {
				return decoded
			}
		}
	}
	return ""
}

func patchedFileTouchTargets(base, patch string) []repositoryTouchLocation {
	files := parser.ExtractPatchedFiles(patch)
	if len(files) == 0 {
		return nil
	}
	locations := make([]repositoryTouchLocation, 0, len(files))
	for _, file := range files {
		locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, file)})
	}
	return locations
}

// codexCodeModeTouchTargets reads the structured workdir/cwd, file-path, and
// apply_patch arguments and visits shell commands in their working directory.
func codexCodeModeTouchTargets(sessionCwd, script string, shell func(string, string)) []repositoryTouchLocation {
	var locations []repositoryTouchLocation
	for _, call := range codemode.CodeModeCalls(script) {
		if call.Tool == "apply_patch" {
			locations = append(locations, patchedFileTouchTargets(sessionCwd, call.Patch())...)
			continue
		}
		readOnly := db.IsReadOnlyRepositoryTouchCall("", call.Tool)
		base := sessionCwd
		for _, key := range []string{"workdir", "cwd"} {
			if value := call.Fields[key]; strings.TrimSpace(value) != "" {
				base = joinTouchPath(sessionCwd, value)
				locations = append(locations, repositoryTouchLocation{path: base, readOnly: readOnly})
				break
			}
		}
		if shell != nil && parser.NormalizeToolCategory(call.Tool) == "Bash" {
			shell(base, cmp.Or(call.Fields["cmd"], call.Fields["command"]))
		}
		for _, key := range []string{"file_path", "path", "filePath", "file"} {
			if value := call.Fields[key]; strings.TrimSpace(value) != "" {
				locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, value), readOnly: readOnly})
				break
			}
		}
	}
	return locations
}

func joinTouchPath(base, path string) string {
	if !filepath.IsAbs(path) && (runtime.GOOS == "windows" || !isWindowsTouchPath(path)) {
		path = filepath.Join(base, path)
	}
	return filepath.Clean(path)
}

func isWindowsTouchPath(path string) bool {
	return len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

func (o repositoryTouchObserver) reference(session db.Session, path string) (export.ProjectReference, bool) {
	if runtime.GOOS != "windows" && isWindowsTouchPath(path) {
		return export.ProjectReference{}, false
	}
	// The nearest existing ancestor locates the checkout of a file created or
	// deleted later.
	for {
		if !o.e.MayDiscoverLocalProject(session.Machine, path) {
			return export.ProjectReference{}, false
		}
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				path = filepath.Dir(path)
			}
			break
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return export.ProjectReference{}, false
		}
		path = parent
	}
	identity := o.e.CachedProjectIdentity(session.Machine, path)
	if identity.GitDir == "" {
		return export.ProjectReference{}, false
	}
	project := parser.ExtractProjectFromCwd(identity.RootPath)
	if mapped, ok := o.resolve(session.Machine, identity.RootPath, project); ok {
		project = mapped
	}
	observed := session
	observed.Project, observed.Cwd = project, path
	obs, ok := o.e.projectIdentityObservation(observed)
	if !ok {
		return export.ProjectReference{}, false
	}
	ref, ok := repositoryTouchReferenceWithRoot(obs, o.scope)
	if ok {
		for parent := filepath.Dir(identity.RootPath); parent != identity.RootPath; parent = filepath.Dir(parent) {
			ancestor := obs
			ancestor.RootPath = parent
			if resolved := export.ResolveProjectReferenceFromObservation(ancestor, o.scope); resolved.Identity != nil && resolved.Identity.RootKey != "" {
				ref.LocalAncestorRootKeys = append(ref.LocalAncestorRootKeys, resolved.Identity.RootKey)
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
		ref.PathExact = true
	}
	return ref, ok
}

// repositoryTouchReferenceWithRoot retains an opaque checkout key locally so
// later observations can recognize the same checkout after it gains a remote.
func repositoryTouchReferenceWithRoot(obs export.ProjectIdentityObservation, scope export.IdentityScope) (export.ProjectReference, bool) {
	ref, ok := export.RepositoryTouchReference(obs, scope)
	if ok && ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote {
		original := export.ResolveProjectReferenceFromObservation(obs, scope)
		if original.Identity != nil {
			ref.Identity.RootKey = original.Identity.RootKey
		}
	}
	return ref, ok
}
