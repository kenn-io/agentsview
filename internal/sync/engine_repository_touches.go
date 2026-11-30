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

// Finish discovery in the replacement archive before it becomes visible.
func (e *Engine) copyMetadataAndPrepareRepositoryTouches(ctx context.Context, target *db.DB, sourcePath string) error {
	if err := target.CopySessionMetadataFrom(ctx, sourcePath); err != nil {
		return err
	}
	archiveOnly, err := target.IsArchiveOnly(ctx)
	if err != nil {
		return err
	}
	if archiveOnly {
		return target.ApplyRepositoryBackfill(ctx, nil)
	}
	original := e.db
	e.db = target
	defer func() { e.db = original }()
	return e.backfillRepositoryTouches(ctx, nil)
}

func (e *Engine) backfillRepositoryTouches(ctx context.Context, yield func()) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		calls, err := e.db.RepositoryBackfillCalls(ctx)
		if err != nil {
			return err
		}
		observer, err := e.repositoryTouchObserver(ctx)
		if err != nil {
			return err
		}
		for i := range calls {
			msg := db.Message{ToolCalls: []db.ToolCall{calls[i].Call}}
			observer.observe(calls[i].Session, []db.Message{msg})
			calls[i].Call = msg.ToolCalls[0]
		}
		if err := e.db.ApplyRepositoryBackfill(ctx, calls); err != nil || len(calls) == 0 {
			return err
		}
		if yield != nil {
			yield()
		}
	}
}

// yieldRepositoryBackfill lets live syncs run after a committed backfill batch.
func (e *Engine) yieldRepositoryBackfill() {
	if e.repositoryBackfillBatchHook != nil {
		e.repositoryBackfillBatchHook()
	}
	e.syncMu.yield(nil)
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
			call := &msgs[i].ToolCalls[j]
			if len(call.RepositoryTouches) > 0 {
				continue
			}
			for _, path := range repositoryTouchLocations(session.Cwd, *call) {
				ref, ok := o.reference(session, path)
				if !ok {
					continue
				}
				if n := len(call.RepositoryTouches); n > 0 && call.RepositoryTouches[n-1].Identity.Key == ref.Identity.Key {
					continue
				}
				call.RepositoryTouches = append(call.RepositoryTouches, ref)
			}
		}
	}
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
	return export.RepositoryTouchReference(obs, o.scope)
}
