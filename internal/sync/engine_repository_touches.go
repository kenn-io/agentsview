package sync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	gosync "sync"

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

type batchTouchObserver struct {
	once     gosync.Once
	observer repositoryTouchObserver
	err      error
}

func (b *batchTouchObserver) get(ctx context.Context, e *Engine) (repositoryTouchObserver, error) {
	b.once.Do(func() {
		b.observer, b.err = e.repositoryTouchObserver(ctx)
	})
	return b.observer, b.err
}

// finalizeObservedRowsWithObserver resolves paths after reconciliation and before input is stripped.
func (e *Engine) finalizeObservedRowsWithObserver(ctx context.Context, candidate ingest.Candidate, options ingest.ContentOptions, observe bool, batchObserver *batchTouchObserver) (ingest.PreparedSession, error) {
	if observe {
		if err := e.observeRepositoryTouchesWithObserver(ctx, candidate.Session, candidate.Messages, batchObserver); err != nil {
			return ingest.PreparedSession{}, err
		}
	}
	return ingest.FinalizeRows(ctx, candidate, options)
}

// observeRepositoryTouches captures evidence while the local checkout exists.
func (e *Engine) observeRepositoryTouches(ctx context.Context, session db.Session, msgs []db.Message) error {
	return e.observeRepositoryTouchesWithObserver(ctx, session, msgs, nil)
}

func (e *Engine) observeRepositoryTouchesWithObserver(ctx context.Context, session db.Session, msgs []db.Message, batchObserver *batchTouchObserver) error {
	if session.Agent != string(parser.AgentClaude) && session.Agent != string(parser.AgentCodex) {
		return nil
	}
	var (
		observer repositoryTouchObserver
		err      error
	)
	if batchObserver != nil {
		observer, err = batchObserver.get(ctx, e)
	} else {
		observer, err = e.repositoryTouchObserver(ctx)
	}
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
			if o.e.db.ArchiveContent().UsageOnly() {
				o.prepareUsageTouch(call, session.ID)
			}
			call.RepositoryTouches = db.MergeRemoteRepositoryTouchEvidence(saved, refs)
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
	if o.e.originMetadata != nil {
		call.RepositoryTouches = db.MergeRemoteRepositoryTouchEvidence(saved, observed)
	} else if len(saved) > 0 {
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
	return repositoryTouchReferenceWithRoot(obs, o.scope)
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

func joinTouchPath(base, target string) string {
	if isWindowsTouchPath(target) {
		return cleanWindowsTouchPath(target)
	}
	if isWindowsTouchPath(base) {
		return joinWindowsTouchPath(base, target)
	}
	if strings.HasPrefix(target, "/") {
		return path.Clean(target)
	}
	if strings.HasPrefix(base, "/") {
		if target == "" {
			return path.Clean(base)
		}
		return path.Clean(base + "/" + strings.ReplaceAll(target, `\`, "/"))
	}
	if !filepath.IsAbs(target) && base != "" {
		target = filepath.Join(base, target)
	}
	return filepath.Clean(target)
}

func isWindowsTouchPath(p string) bool {
	if len(p) >= 3 && isASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func splitWindowsTouchPrefix(p string) (prefix, rest string) {
	if len(p) >= 3 && isASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return p[:2], strings.ReplaceAll(p[2:], `\`, "/")
	}
	if strings.HasPrefix(p, `\\`) {
		slashed := strings.ReplaceAll(p[2:], `\`, "/")
		parts := strings.SplitN(slashed, "/", 3)
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			prefix = `\\` + parts[0] + `\` + parts[1]
			if len(parts) == 3 {
				return prefix, "/" + parts[2]
			}
			return prefix, "/"
		}
	}
	return "", strings.ReplaceAll(p, `\`, "/")
}

func cleanWindowsTouchPath(p string) string {
	prefix, rest := splitWindowsTouchPrefix(p)
	if prefix == "" {
		return filepath.Clean(p)
	}
	cleaned := path.Clean(rest)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return prefix + strings.ReplaceAll(cleaned, "/", `\`)
}

func joinWindowsTouchPath(base, target string) string {
	prefix, baseRest := splitWindowsTouchPrefix(base)
	if prefix == "" {
		return filepath.Clean(filepath.Join(base, target))
	}
	targetSlash := strings.ReplaceAll(target, `\`, "/")
	var combined string
	switch {
	case targetSlash == "":
		combined = baseRest
	case strings.HasPrefix(targetSlash, "/"):
		combined = targetSlash
	default:
		combined = baseRest + "/" + targetSlash
	}
	cleaned := path.Clean(combined)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return prefix + strings.ReplaceAll(cleaned, "/", `\`)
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
