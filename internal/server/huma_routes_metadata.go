package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/update"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/sync/errgroup"
)

func (s *Server) registerMetadataRoutes() {
	group := huma.NewGroup(s.api, "/api/v1")
	configureRouteGroup(group, "Metadata")

	s.get(group, "/projects", "List projects", s.humaListProjects)
	s.get(group, "/projects/resolve", "Resolve a directory to its project", s.humaResolveProject)
	s.get(group, "/machines", "List machines", s.humaListMachines)
	s.get(group, "/branches", "List branches", s.humaListBranches)
	s.get(group, "/branch-names", "Search branch names", s.humaSearchBranchNames)
	s.get(group, "/agents", "List agents", s.humaListAgents)
	s.get(group, "/stats", "Get stats", s.humaGetStats)
	s.getLong(group, "/session-stats", "Get session stats", s.humaGetSessionStats)
	s.get(group, "/version", "Get server version", s.humaGetVersion)
	s.get(group, "/memory/status", "Get memory readiness", s.humaGetMemoryStatus)
	s.get(group, "/update/check", "Check for updates", s.humaCheckUpdate)
}

type statsInput struct {
	BoolIncludeInput
}

type machinesInput struct {
	BoolIncludeInput
	Machine string `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
}

type sessionStatsInput struct {
	BoolIncludeInput
	Since                 string   `query:"since" doc:"Start of window"`
	Until                 string   `query:"until" doc:"End of window: a YYYY-MM-DD date includes that whole UTC day; a duration such as 28d or 24h, or an RFC3339 timestamp, sets an exact end. Defaults to now."`
	Agent                 string   `query:"agent" doc:"Filter by agent"`
	IncludeProjects       []string `query:"include_project" doc:"Restrict to these projects"`
	ExcludeProjects       []string `query:"exclude_project" doc:"Exclude these projects"`
	Timezone              string   `query:"timezone" doc:"IANA timezone name"`
	OutcomesOnly          bool     `query:"outcomes_only" doc:"Compute only outcome_stats; other sections are zero-valued"`
	IncludeGitOutcomes    bool     `query:"include_git_outcomes" doc:"Include git-derived outcome stats"`
	IncludeGitHubOutcomes bool     `query:"include_github_outcomes" doc:"Include GitHub PR outcome stats"`
}

type resolveProjectInput struct {
	Cwd string `query:"cwd" required:"true" doc:"Absolute directory on the server's machine"`
}

// humaResolveProject reports the project a session started in cwd is recorded
// under, with the key that project_key filters accept.
func (s *Server) humaResolveProject(
	ctx context.Context, in *resolveProjectInput,
) (*jsonOutput[service.ProjectResolution], error) {
	// The path is read on this machine, so it only means something to a
	// caller on this machine.
	if !isLocalhostContext(ctx) {
		return nil, apiError(http.StatusForbidden, "project resolution is only permitted from localhost")
	}
	resolution, err := service.ResolveProject(ctx, s.sessions, in.Cwd)
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if errors.Is(err, service.ErrProjectResolveUnsupported) {
			return nil, apiError(http.StatusNotImplemented, err.Error())
		}
		if _, ok := errors.AsType[*service.ProjectFilterError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		return nil, serverError(err)
	}
	return &jsonOutput[service.ProjectResolution]{Body: resolution}, nil
}

type projectsResponse struct {
	Projects []listingdb.ProjectInfo `json:"projects"`
}

type machinesResponse struct {
	Machines         []string          `json:"machines" doc:"Picker catalog filtered by visibility flags"`
	ResolvedMachines []string          `json:"resolved_machines,omitempty" doc:"Canonical IDs for the machine selector, independent of catalog visibility"`
	MachineLabels    map[string]string `json:"machine_labels"`
	MachineAliases   map[string]string `json:"machine_aliases"`
}

func (s *Server) machineAliases(ctx context.Context) (map[string]string, error) {
	aliases, err := s.db.GetMachineAliases(ctx)
	if err != nil {
		return nil, err
	}
	// The old local sentinel belongs only to this archive, never a shared mirror.
	if _, local := s.db.(*archivedb.DB); local && s.cfg.InstallationID != "" {
		aliases["local"] = s.cfg.InstallationID
	}
	return aliases, nil
}

type branchesResponse struct {
	Branches []db.BranchInfo `json:"branches"`
}

type branchNamesResponse = listingdb.BranchResult

type agentsResponse struct {
	Agents []listingdb.AgentInfo `json:"agents"`
}

func (s *Server) humaGetStats(
	ctx context.Context,
	in *statsInput,
) (*jsonOutput[analyticsdb.Stats], error) {
	stats, err := s.db.GetStats(ctx, !in.IncludeOneShot, !in.IncludeAutomated)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[analyticsdb.Stats]{Body: stats}, nil
}

func (s *Server) humaGetSessionStats(
	ctx context.Context,
	in *sessionStatsInput,
) (*jsonOutput[*service.SessionStats], error) {
	githubToken := ""
	if in.IncludeGitHubOutcomes {
		// The repositories can be on any host, so gh picks the login.
		githubToken = s.githubToken(ctx, "")
	}
	stats, err := s.sessions.Stats(ctx, service.StatsFilter{
		ApplyDefaultVisibility: true,
		Since:                  in.Since,
		Until:                  in.Until,
		Agent:                  in.Agent,
		IncludeOneShot:         in.IncludeOneShot,
		IncludeAutomated:       in.IncludeAutomated,
		IncludeProjects:        in.IncludeProjects,
		ExcludeProjects:        in.ExcludeProjects,
		Timezone:               in.Timezone,
		OutcomesOnly:           in.OutcomesOnly,
		IncludeGitOutcomes:     in.IncludeGitOutcomes,
		IncludeGitHubOutcomes:  in.IncludeGitHubOutcomes,
		GHToken:                githubToken,
	})
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		if inputErr, ok := errors.AsType[*analyticsdb.StatsInputError](err); ok {
			return nil, apiError(http.StatusBadRequest, inputErr.Msg)
		}
		return nil, internalError("session stats error", err)
	}
	return &jsonOutput[*service.SessionStats]{Body: stats}, nil
}

func (s *Server) humaListProjects(
	ctx context.Context,
	in *statsInput,
) (*jsonOutput[projectsResponse], error) {
	projects, err := s.db.GetProjects(ctx, !in.IncludeOneShot, !in.IncludeAutomated)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[projectsResponse]{Body: projectsResponse{Projects: projects}}, nil
}

func (s *Server) humaListMachines(
	ctx context.Context,
	in *machinesInput,
) (*jsonOutput[machinesResponse], error) {
	// The labels, aliases, and machine list are independent reads.
	var labels, aliases map[string]string
	var machines []string
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		var err error
		labels, err = s.db.GetMachineLabels(groupCtx)
		return err
	})
	group.Go(func() error {
		var err error
		aliases, err = s.machineAliases(groupCtx)
		return err
	})
	group.Go(func() error {
		var err error
		machines, err = s.db.GetMachines(groupCtx, !in.IncludeOneShot, !in.IncludeAutomated)
		return err
	})
	if err := group.Wait(); err != nil {
		return nil, serverError(err)
	}
	var resolved []string
	if strings.TrimSpace(in.Machine) != "" {
		machine, err := db.ResolveMachineFilterWithMetadata(ctx, s.db, in.Machine, labels, aliases)
		if err != nil {
			return nil, serverError(err)
		}
		resolved = strings.Split(machine, ",")
	}
	return &jsonOutput[machinesResponse]{Body: machinesResponse{Machines: machines, ResolvedMachines: resolved, MachineLabels: labels, MachineAliases: aliases}}, nil
}

type branchScopeParam string

type branchNamesInput struct {
	BoolIncludeInput
	Scope    branchScopeParam `query:"scope" enum:"roots,all" doc:"Session scope: roots (default) counts only root sessions; all also counts subagent and fork sessions, matching the activity and usage rollups"`
	Projects []string         `query:"projects,explode" doc:"Restrict to these projects before deduplicating branch names"`
	// The usage page scopes projects by opaque key and by exclusion, so the
	// search takes both forms and resolves keys here, where labels are known.
	ProjectKey        string   `query:"project_key" doc:"Restrict to this opaque project key; combined with projects, only projects named by both remain"`
	ExcludeProjects   []string `query:"exclude_projects,explode" doc:"Leave these projects out before deduplicating branch names"`
	ExcludeProjectKey string   `query:"exclude_project_key" doc:"Comma-separated opaque project keys to leave out"`
	Search            string   `query:"search" doc:"Case-insensitive branch name substring; a local archive also ignores accents"`
	Limit             int      `query:"limit" minimum:"1" maximum:"100" default:"100" doc:"Maximum number of branch names"`
}

func (s *Server) humaListBranches(
	ctx context.Context,
	in *statsInput,
) (*jsonOutput[branchesResponse], error) {
	branches, err := s.db.GetBranches(ctx, !in.IncludeOneShot, !in.IncludeAutomated)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[branchesResponse]{Body: branchesResponse{Branches: branches}}, nil
}

func (s *Server) humaSearchBranchNames(
	ctx context.Context,
	in *branchNamesInput,
) (*jsonOutput[branchNamesResponse], error) {
	scope := db.BranchScopeRoots
	if in.Scope == "all" {
		scope = db.BranchScopeAll
	}
	// The usage resolver owns key lookup and the rule that a key naming none
	// of the listed projects matches nothing.
	scoped, err := service.ResolveUsageProjectKeys(ctx, s.db, service.UsageRequest{
		ProjectLabels:        in.Projects,
		ProjectKey:           in.ProjectKey,
		ExcludeProjectLabels: in.ExcludeProjects,
		ExcludeProjectKey:    in.ExcludeProjectKey,
	})
	if err != nil {
		if ue, ok := errors.AsType[*service.UsageInputError](err); ok {
			return nil, usageInputAPIError(ue)
		}
		return nil, serverError(err)
	}
	branches, err := s.db.SearchBranchNames(ctx, listingdb.BranchQuery{
		Projects:         scoped.ProjectLabels,
		ExcludeProjects:  scoped.ExcludeProjectLabels,
		Search:           in.Search,
		Limit:            in.Limit,
		Scope:            scope,
		ExcludeOneShot:   !in.IncludeOneShot,
		ExcludeAutomated: !in.IncludeAutomated,
	})
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[branchNamesResponse]{Body: branches}, nil
}

func (s *Server) humaListAgents(
	ctx context.Context,
	in *statsInput,
) (*jsonOutput[agentsResponse], error) {
	agents, err := s.db.GetAgents(ctx, !in.IncludeOneShot, !in.IncludeAutomated)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[agentsResponse]{Body: agentsResponse{Agents: agents}}, nil
}

func setArchiveState(ctx context.Context, database *archivedb.DB, version *VersionInfo) (err error) {
	if version.ArchiveOnly, err = database.IsArchiveOnly(ctx); err != nil {
		return err
	}
	version.HostPathsDetached, err = database.HostPathsDetached(ctx)
	return err
}

func (s *Server) humaGetVersion(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[VersionInfo], error) {
	version := s.version
	if s.db != nil && s.db.ReadOnly() {
		version.ReadOnly = true
	}
	version.DocbankEnabled = s.cfg.Integrations.Docbank.Enabled()
	if database, ok := s.db.(*archivedb.DB); ok {
		if err := setArchiveState(ctx, database, &version); err != nil {
			return nil, serverError(err)
		}
	}
	version.InsightGenerationAvailable = supportsInsightGeneration(s.db)
	_, version.SessionStatsAvailable = s.db.(*archivedb.DB)
	version.FrictionAvailable = s.frictionRunner != nil
	version.FrictionCanEnable = !version.FrictionAvailable && s.frictionCanEnable() && s.frictionRunAllowed(ctx)
	_, version.FrictionReadable = s.db.(frictiondb.FrictionReader)
	version.FrictionBuildAllowed = version.FrictionAvailable && s.frictionRunAllowed(ctx)
	if restrictedIngress(ctx) {
		// The restricted allowlist has no friction routes.
		version.ReadOnly = true
		version.InsightGenerationAvailable = false
		version.SessionStatsAvailable = false
		version.FrictionAvailable = false
		version.FrictionCanEnable = false
		version.FrictionReadable = false
		version.FrictionBuildAllowed = false
	} else {
		version.KataAvailable = s.kataConn().LastReady()
		version.FrictionAutoFile = s.frictionAutoFileOn()
	}
	return &jsonOutput[VersionInfo]{Body: version}, nil
}

func (s *Server) humaGetMemoryStatus(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[service.MemoryStatus], error) {
	status, err := service.GetMemoryStatus(ctx, s.sessions)
	if err != nil {
		return nil, internalError("memory status error", err)
	}
	status.ServerVersion = s.version.Version
	if _, local := s.db.(*archivedb.DB); local && status.Archive.Identity == "" {
		status.Archive.Identity = s.cfg.InstallationID
	}
	return &jsonOutput[service.MemoryStatus]{Body: status}, nil
}

func (s *Server) humaCheckUpdate(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[updateCheckResponse], error) {
	s.mu.RLock()
	disabled := s.cfg.DisableUpdateCheck
	s.mu.RUnlock()
	if disabled {
		return &jsonOutput[updateCheckResponse]{
			Body: updateCheckResponse{CurrentVersion: s.version.Version},
		}, nil
	}
	checkFn := s.updateCheckFn
	if checkFn == nil {
		checkFn = update.CheckForUpdate
	}
	info, err := checkFn(ctx, s.version.Version, false, s.dataDir)
	if err != nil || info == nil {
		return &jsonOutput[updateCheckResponse]{ //nolint:nilerr // Optional update metadata falls back to the installed version.
			Body: updateCheckResponse{CurrentVersion: s.version.Version},
		}, nil
	}
	return &jsonOutput[updateCheckResponse]{
		Body: updateCheckResponse{
			UpdateAvailable: !info.IsDevBuild,
			CurrentVersion:  info.CurrentVersion,
			LatestVersion:   info.LatestVersion,
			IsDevBuild:      info.IsDevBuild,
		},
	}, nil
}
