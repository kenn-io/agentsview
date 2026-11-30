package sync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) backfillRepositoryTouches(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		calls, err := e.db.RepositoryBackfillCalls(ctx)
		if err != nil {
			return err
		}
		resolve := e.loadWorktreeProjectResolverContext(ctx)
		for i := range calls {
			msg := db.Message{Ordinal: calls[i].Ordinal, ToolCalls: []db.ToolCall{calls[i].Call}}
			e.observeRepositoryTouchesWithResolver(calls[i].Session, []db.Message{msg}, resolve)
			calls[i].Call = msg.ToolCalls[0]
		}
		if err := e.db.ApplyRepositoryBackfill(ctx, calls); err != nil {
			return err
		}
		if len(calls) == 0 {
			return nil
		}
	}
}

// observeRepositoryTouches captures evidence while the local checkout exists.
func (e *Engine) observeRepositoryTouches(ctx context.Context, session db.Session, msgs []db.Message) {
	e.observeRepositoryTouchesWithResolver(session, msgs, e.loadWorktreeProjectResolverContext(ctx))
}

func (e *Engine) observeRepositoryTouchesWithResolver(session db.Session, msgs []db.Message, resolve worktreeProjectResolver) {
	if session.Agent != string(parser.AgentClaude) && session.Agent != string(parser.AgentCodex) {
		return
	}
	if session.Machine == "" {
		session.Machine = "local"
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			call := &msgs[i].ToolCalls[j]
			var fields map[string]any
			_ = json.Unmarshal([]byte(call.InputJSON), &fields)
			// A working directory establishes the call context before its file
			// target. Capture both while their checkouts are still present.
			for _, key := range []string{"workdir", "cwd"} {
				value, ok := fields[key].(string)
				if !ok || strings.TrimSpace(value) == "" {
					continue
				}
				contextCall := db.Message{ToolCalls: []db.ToolCall{{FilePath: value}}}
				e.observeRepositoryTouchesWithResolver(session, []db.Message{contextCall}, resolve)
				if obs := contextCall.ToolCalls[0].RepositoryTouch; obs != nil {
					if call.RepositoryTouch != nil {
						call.RepositoryContextTouches = append(call.RepositoryContextTouches, *call.RepositoryTouch)
					}
					call.RepositoryTouch = obs
				}
			}
			path := call.FilePath
			directoryTarget := false
			if path == "" {
				path = parser.ResolveFilePathFromJSON(call.InputJSON)
				if value, ok := fields["notebook_path"].(string); path == "" && ok {
					path = value
				}
				for _, key := range []string{"workdir", "cwd"} {
					if path != "" {
						break
					}
					if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
						path = value
						directoryTarget = key == "workdir" || key == "cwd"
						break
					}
				}
			}
			if path == "" {
				continue
			}
			if runtime.GOOS != "windows" && len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
				continue
			}
			base := session.Cwd
			for _, key := range []string{"workdir", "cwd"} {
				if directoryTarget {
					break
				}
				if value, ok := fields[key].(string); ok && value != "" {
					if filepath.IsAbs(value) {
						base = value
					} else {
						base = filepath.Join(base, value)
					}
					break
				}
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(base, path)
			}
			path = filepath.Clean(path)
			for {
				if !e.mayDiscoverLocalProject(session.Machine, path) {
					path = ""
					break
				}
				info, err := os.Stat(path)
				if err == nil {
					if !info.IsDir() {
						path = filepath.Dir(path)
					}
					break
				}
				if !errors.Is(err, os.ErrNotExist) {
					path = ""
					break
				}
				parent := filepath.Dir(path)
				if parent == path {
					path = ""
					break
				}
				path = parent
			}
			if path == "" || !e.mayDiscoverLocalProject(session.Machine, path) {
				continue
			}
			identity := e.cachedProjectIdentity(session.Machine, path)
			if identity.gitDir == "" {
				continue
			}
			project := parser.ExtractProjectFromCwd(identity.rootPath)
			if mapped, ok := resolve(session.Machine, identity.rootPath, project); ok {
				project = mapped
			}
			observedSession := session
			observedSession.Project, observedSession.Cwd = project, path
			if obs, ok := e.projectIdentityObservation(observedSession); ok {
				if call.RepositoryTouch != nil && (call.RepositoryTouch.RootPath != obs.RootPath || call.RepositoryTouch.Machine != obs.Machine) {
					call.RepositoryContextTouches = append(call.RepositoryContextTouches, *call.RepositoryTouch)
				}
				call.RepositoryTouch = &obs
			}
		}
	}
}
