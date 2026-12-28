package service

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/fsname"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// ProjectKeyAPIVersion is the first daemon API that resolves a directory to a
// project and applies project_key to session lists and searches. Older
// daemons ignore project_key and would return every project's sessions.
const ProjectKeyAPIVersion = 73

// ErrProjectResolveUnsupported reports a backend that cannot resolve a
// directory: it is not the source archive, so it holds neither the local
// filesystem nor the machine's project mapping rules.
var ErrProjectResolveUnsupported = errors.New(
	"project resolution needs the local source archive",
)

// ProjectFilterError reports an invalid cwd or project_key argument.
// Transports map it to a client error.
type ProjectFilterError struct{ Msg string }

func (e *ProjectFilterError) Error() string { return e.Msg }

const (
	// ProjectSourceInferred means the project came from the directory itself:
	// its Git repository root, following linked worktrees.
	ProjectSourceInferred = "inferred"
	// ProjectSourceMappingRule means one of this machine's project mapping
	// rules classified the directory.
	ProjectSourceMappingRule = "mapping_rule"
)

// ProjectResolution is the project a session started in Cwd is recorded
// under.
type ProjectResolution struct {
	Cwd        string `json:"cwd" doc:"Cleaned absolute directory that was resolved"`
	Project    string `json:"project" doc:"Project label recorded for sessions started in this directory"`
	ProjectKey string `json:"project_key" doc:"Opaque key accepted by project_key filters"`
	Source     string `json:"source" enum:"inferred,mapping_rule" doc:"inferred when the directory's Git repository decided the project; mapping_rule when a project mapping rule on this machine did"`
	// HasSessions lets a caller skip a search that cannot match: project_key
	// filters reject a key whose project has no sessions yet.
	HasSessions bool                     `json:"has_sessions" doc:"The archive holds sessions for this project"`
	Resolution  export.ProjectResolution `json:"resolution" enum:"resolved,unknown,ambiguous" doc:"Whether the archive's sessions for this project agree on one durable identity"`
	Identity    *export.ProjectIdentity  `json:"identity,omitempty" doc:"Durable identity shared by this project's sessions, when resolution is resolved"`
}

// ProjectResolver resolves a working directory to its project.
type ProjectResolver interface {
	ResolveProject(ctx context.Context, cwd string) (ProjectResolution, error)
}

// ResolveProject resolves cwd with svc, or returns
// ErrProjectResolveUnsupported when svc cannot.
func ResolveProject(ctx context.Context, svc SessionService, cwd string) (ProjectResolution, error) {
	resolver, ok := svc.(ProjectResolver)
	if !ok {
		return ProjectResolution{}, ErrProjectResolveUnsupported
	}
	return resolver.ResolveProject(ctx, cwd)
}

// WithLocalMachine names the machine whose project mapping rules apply when
// resolving a directory. A backend with a sync engine uses the engine's
// machine instead.
func WithLocalMachine(machine string) DirectBackendOption {
	return func(b *directBackend) { b.localMachine = strings.TrimSpace(machine) }
}

func (b *directBackend) mappingMachine() string {
	if b.engine != nil {
		if machine := b.engine.Machine(); machine != "" {
			return machine
		}
	}
	return b.localMachine
}

// ResolveProject classifies cwd the way sync classifies a session recorded
// there: the Git repository root (through linked worktrees), then this
// machine's project mapping rules. Session assignments are per session, so
// they cannot apply to a directory.
func (b *directBackend) ResolveProject(ctx context.Context, cwd string) (ProjectResolution, error) {
	if b.local == nil {
		return ProjectResolution{}, ErrProjectResolveUnsupported
	}
	if !filepath.IsAbs(cwd) {
		return ProjectResolution{}, &ProjectFilterError{Msg: "cwd must be an absolute path"}
	}
	cwd = filepath.Clean(cwd)
	// Resolution probes cwd for a Git root. On Windows a network share would
	// make that probe send the user's credentials to another host, so kit's
	// path rules must accept cwd before anything touches the file system.
	if err := fsname.CheckPath(cwd); err != nil {
		return ProjectResolution{}, &ProjectFilterError{Msg: "cwd is not a resolvable local path: " + err.Error()}
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	source := ProjectSourceInferred
	if machine := b.mappingMachine(); machine != "" {
		mappings, err := b.local.ListActiveWorktreeProjectMappings(ctx, machine)
		if err != nil {
			return ProjectResolution{}, err
		}
		if mapped, ok := db.ResolveWorktreeProjectFromSortedMappings(mappings, cwd, project); ok {
			project, source = mapped, ProjectSourceMappingRule
		}
	}
	if project == "" {
		return ProjectResolution{}, &ProjectFilterError{Msg: "no project can be inferred from " + cwd}
	}
	labels, err := b.db.GetActiveProjectLabels(ctx)
	if err != nil {
		return ProjectResolution{}, err
	}
	catalog, err := b.db.BuildProjectIdentityMap(ctx, []string{project})
	if err != nil {
		return ProjectResolution{}, err
	}
	entry := catalog[project]
	return ProjectResolution{
		Cwd:         cwd,
		Project:     project,
		ProjectKey:  entry.ProjectKey,
		Source:      source,
		HasSessions: slices.Contains(labels, project),
		Resolution:  entry.Resolution,
		Identity:    entry.Identity,
	}, nil
}

// projectKeyFilter returns the project label a filter should use. A
// project_key names exactly one label, so it replaces project rather than
// combining with it.
func projectKeyFilter(ctx context.Context, store archivedb.Store, project, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return project, nil
	}
	if project != "" {
		return "", &ProjectFilterError{Msg: "project and project_key cannot be combined"}
	}
	byKey, err := projectKeyCatalog(ctx, store)
	if err != nil {
		return "", err
	}
	label, ok := byKey[key]
	if !ok {
		return "", &ProjectFilterError{Msg: "unknown project key"}
	}
	// Filters read an empty project as no filter, so this key would select
	// every project.
	if label == "" {
		return "", &ProjectFilterError{Msg: "project key names sessions without a project, which filters cannot select"}
	}
	return label, nil
}
