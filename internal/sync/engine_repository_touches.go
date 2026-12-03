package sync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

// repositoryTouchObserver resolves touched checkouts for one batch with a
// single worktree resolver and archive scope.
type repositoryTouchObserver struct {
	e       *Engine
	resolve worktreeProjectResolver
	scope   export.IdentityScope
}

func (e *Engine) repositoryTouchObserver(ctx context.Context) (repositoryTouchObserver, error) {
	scope, err := e.db.RepositoryTouchScope(ctx)
	return repositoryTouchObserver{e: e, resolve: e.loadWorktreeProjectResolverContext(ctx), scope: scope}, err
}

// finalizeObservedRows resolves paths after reconciliation and before input is stripped.
func (e *Engine) finalizeObservedRows(ctx context.Context, candidate ingest.Candidate, options ingest.ContentOptions, observe bool) (ingest.PreparedSession, error) {
	if observe {
		if err := e.observeRepositoryTouches(ctx, candidate.Session, candidate.Messages); err != nil {
			return ingest.PreparedSession{}, err
		}
	}
	return ingest.FinalizeRows(ctx, candidate, options)
}

// observeRepositoryTouches captures evidence while the local checkout exists.
func (e *Engine) observeRepositoryTouches(ctx context.Context, session db.Session, msgs []db.Message) error {
	if session.Agent != string(parser.AgentClaude) && session.Agent != string(parser.AgentCodex) {
		return nil
	}
	observer, err := e.repositoryTouchObserver(ctx)
	if err == nil {
		observer.observe(session, msgs)
	}
	return err
}

// observe records touches for Claude Code and Codex calls; callers select
// those agents.
func (o repositoryTouchObserver) observe(session db.Session, msgs []db.Message) {
	if session.Machine == "" {
		session.Machine = "local"
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			o.observeCall(session, msgs[i].Ordinal, &msgs[i].ToolCalls[j])
		}
	}
}

func (o repositoryTouchObserver) observeCall(session db.Session, ordinal int, call *db.ToolCall) {
	saved := call.RepositoryTouches
	call.RepositoryTouches = nil
	if o.e.originMetadata != nil {
		rawID := o.e.rawSessionID(session.ID)
		if refs, ok := o.e.originMetadata.ToolCallTouches(rawID, ordinal, call.CallIndex, call.ToolUseID); ok && len(refs) > 0 {
			sanitized := db.SanitizeRemoteRepositoryTouches(refs)
			if o.e.db.ArchiveContent().UsageOnly() {
				o.prepareUsageTouch(call, session.ID)
			}
			call.RepositoryTouches = sanitized
			if len(saved) > 0 {
				call.RepositoryTouches = db.MergeRepositoryTouchEvidence(saved, call.RepositoryTouches)
			}
			return
		}
	}
	locations := repositoryTouchLocations(session.Cwd, *call)
	if len(locations) > 0 && o.e.db.ArchiveContent().UsageOnly() {
		o.prepareUsageTouch(call, session.ID)
	}
	observed := make([]export.ProjectReference, 0, len(locations))
	for _, path := range locations {
		ref, ok := o.reference(session, path)
		if !ok || ref.Identity == nil {
			continue
		}
		if n := len(observed); n > 0 &&
			observed[n-1].Identity != nil &&
			observed[n-1].Identity.Key == ref.Identity.Key &&
			observed[n-1].Identity.RootKey == ref.Identity.RootKey {
			continue
		}
		observed = append(observed, ref)
	}
	call.RepositoryTouches = observed
	if len(saved) > 0 {
		call.RepositoryTouches = db.MergeRepositoryTouchEvidence(saved, call.RepositoryTouches)
	}
}

func (o repositoryTouchObserver) originReference(session db.Session, path string) (export.ProjectReference, bool) {
	pathID, ok := o.e.originMetadata.PathIdentity(path)
	if !ok || !pathID.IsGitRepo {
		return export.ProjectReference{}, false
	}
	project := strings.TrimSpace(pathID.Project)
	if project == "" {
		project = parser.ExtractProjectFromCwdWithBranchContext(
			parser.WithoutFilesystemProjectDiscovery(context.Background()),
			pathID.RootPath, pathID.GitBranch,
		)
	}
	if mapped, ok := o.resolve(session.Machine, pathID.RootPath, project); ok {
		project = mapped
	}
	obs := observationFromOriginPath(session, project, session.Machine, pathID.RootPath, pathID)
	ref, ok := repositoryTouchReferenceWithRoot(obs, o.scope)
	if ok && ref.Identity != nil {
		ref.Identity = export.ProjectCatalogIdentity(ref.Identity)
	}
	return ref, ok
}

func (o repositoryTouchObserver) prepareUsageTouch(call *db.ToolCall, sessionID string) {
	db.PrepareUsageRepositoryTouchKey(call, sessionID, o.scope.ArchiveSalt)
	if o.e.archiveRebuildIndex != nil {
		db.KeepUsageRebuildTouch(call)
	}
}

// RepositoryTouchLocations lists a call's explicit working directory before
// its file target, resolving a relative target against that directory. Free
// text such as a shell command is never inspected.
func RepositoryTouchLocations(sessionCwd string, call db.ToolCall) []string {
	return repositoryTouchLocations(sessionCwd, call)
}

// repositoryTouchLocations lists a call's explicit working directory before
// its file target, resolving a relative target against that directory. Free
// text such as a shell command is never inspected.
func repositoryTouchLocations(sessionCwd string, call db.ToolCall) []string {
	var fields map[string]any
	_ = json.Unmarshal([]byte(call.InputJSON), &fields)
	var locations []string
	base := sessionCwd
	for _, key := range []string{"workdir", "cwd"} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			base = joinTouchPath(sessionCwd, value)
			locations = append(locations, base)
			break
		}
	}
	target := call.FilePath
	if target == "" {
		target = parser.ResolveFilePathFromJSON(call.InputJSON)
	}
	if value, ok := fields["notebook_path"].(string); target == "" && ok {
		target = value
	}
	if target != "" {
		locations = append(locations, joinTouchPath(base, target))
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
	if o.e.originMetadata != nil {
		return o.originReference(session, path)
	}
	if runtime.GOOS != "windows" && isWindowsTouchPath(path) {
		return export.ProjectReference{}, false
	}
	// The nearest existing ancestor locates the checkout of a file created or
	// deleted later.
	for {
		if !o.e.mayDiscoverLocalProject(session.Machine, path) {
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
	identity := o.e.cachedProjectIdentity(session.Machine, path)
	if identity.gitDir == "" {
		return export.ProjectReference{}, false
	}
	project := parser.ExtractProjectFromCwd(identity.rootPath)
	if mapped, ok := o.resolve(session.Machine, identity.rootPath, project); ok {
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
		for parent := filepath.Dir(identity.rootPath); parent != identity.rootPath; parent = filepath.Dir(parent) {
			ancestor := obs
			ancestor.RootPath = parent
			if resolved := export.ResolveProjectReferenceFromObservation(ancestor, o.scope); resolved.Identity != nil && resolved.Identity.RootKey != "" {
				ref.LocalAncestorRootKeys = append(ref.LocalAncestorRootKeys, resolved.Identity.RootKey)
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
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
