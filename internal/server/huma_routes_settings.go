package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/publish"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/kit/fsname"

	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) registerSettingsRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/settings")
	configureRouteGroup(group, "Settings")

	s.get(group, "", "Get settings", s.humaGetSettings)
	s.put(group, "", "Update settings", s.humaUpdateSettings)
	s.get(group, "/worktree-mappings", "List worktree mappings", s.humaListWorktreeMappings)
	s.post(group, "/worktree-mappings", "Create worktree mapping", s.humaCreateWorktreeMapping)
	s.put(group, "/worktree-mappings/{id}", "Update worktree mapping", s.humaUpdateWorktreeMapping)
	s.deleteRoute(group, "/worktree-mappings/{id}", "Delete worktree mapping", s.humaDeleteWorktreeMapping)
	s.post(group, "/worktree-mappings/apply", "Apply worktree mappings", s.humaApplyWorktreeMappings)
	s.post(group, "/worktree-mappings/preview",
		"Preview worktree project reclassification", s.humaPreviewWorktreeReclassification)
	s.post(group, "/worktree-mappings/reclassify",
		"Apply worktree project reclassification", s.humaReclassifyWorktreeProject)
	s.put(group, "/session-project-assignments/{session_id}",
		"Assign one session to a project", s.humaAssignSessionProject)
	s.deleteRoute(group, "/session-project-assignments/{session_id}",
		"Use automatic project assignment for one session",
		s.humaClearSessionProjectAssignment)
}

type settingsInput struct {
	Body settingsUpdateRequest
}

type worktreeMappingCreateInput struct {
	Body worktreeMappingRequest
}

type worktreeMappingListInput struct {
	Machine string `query:"machine" doc:"Machine whose mappings should be listed"`
}

type worktreeMappingUpdateInput struct {
	ID   string `path:"id" required:"true" doc:"Mapping ID"`
	Body worktreeMappingRequest
}

type worktreeMappingPathInput struct {
	ID string `path:"id" required:"true" doc:"Mapping ID"`
}

type worktreeMappingApplyInput struct {
	Body applyWorktreeMappingsRequest
}

type worktreeReclassificationPreviewInput struct {
	Body worktreeReclassificationRequest
}

type worktreeReclassificationApplyInput struct {
	Body worktreeReclassificationApplyRequest
}

func (s *Server) humaGetSettings(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[settingsResponse], error) {
	s.mu.RLock()
	dirs := make(map[string][]string)
	providers := make([]sessionProviderResponse, 0, len(parser.Registry))
	for _, def := range parser.Registry {
		if !def.FileBased && def.EnvVar == "" {
			continue
		}
		// AgentsView writes these roots itself; there is nothing to configure.
		if def.DataDirRoot != "" {
			continue
		}
		d := s.cfg.ConfiguredDirs(def.Type)
		if d == nil {
			d = []string{}
		}
		dirs[string(def.Type)] = d
		homes := s.cfg.ConfiguredAgentHomes(def.Type)
		if homes == nil {
			homes = []string{}
		}
		scanDirs, scanState := s.cfg.ScanDirs(def.Type)
		if scanDirs == nil {
			scanDirs = []string{}
		}
		var sources []config.SessionSource
		for _, source := range s.cfg.SessionSources {
			if source.Agent == def.Type {
				sources = append(sources, source)
			}
		}
		providers = append(providers, sessionProviderResponse{
			ScanDirs: scanDirs, ScanDirsState: scanState,
			SessionSources:     sources,
			ID:                 def.Type,
			DisplayName:        def.DisplayName,
			Dirs:               d,
			PostAnswerToolWork: def.PostAnswerToolWork,
			HomesSupported:     def.HomesSupported,
			Homes:              homes,
		})
	}
	tc := s.cfg.Terminal
	if tc.Mode == "" {
		tc.Mode = string(terminalModeAuto)
	}
	githubToken := s.cfg.GithubToken
	resp := settingsResponse{
		SyncInterval:           s.cfg.SyncInterval.String(),
		BackgroundSyncInterval: s.cfg.BackgroundSyncInterval.String(),
		SyncIdleAfter:          s.cfg.SyncIdleAfter.String(),

		AgentDirs:        dirs,
		SessionProviders: providers,
		DisabledAgents:   append([]parser.AgentType{}, s.cfg.DisabledAgents...),
		Terminal: terminalResponse{
			Mode:       tc.Mode,
			CustomBin:  tc.CustomBin,
			CustomArgs: tc.CustomArgs,
		},
		Host:                           s.cfg.Host,
		Port:                           s.cfg.Port,
		ChartPalette:                   s.cfg.ResolvedChartPalette(),
		ZoomLevel:                      s.cfg.ZoomLevel,
		ArchiveContent:                 string(archiveContentValue(s.cfg.ArchiveContent)),
		SyncIncludeCwdPrefixes:         append([]string{}, s.cfg.SyncIncludeCwdPrefixes...),
		ResultContentBlockedCategories: append([]string{}, s.cfg.ResultContentBlockedCategories...),
		ToolResultImages:               toolResultImagesValue(s.cfg.ToolResultImages),
		DisableUpdateCheck:             s.cfg.DisableUpdateCheck,
		InsightDefaultAgent:            resolvedInsightDefaultAgent(s.cfg),
		RecallExtract:                  s.recallExtractSettings(),
		RequireAuth:                    s.cfg.RequireAuth,
		ReadOnly:                       s.db.ReadOnly(),
		RestartSupported:               s.restartSupported(),
	}
	if active, ok := s.db.(interface {
		ToolResultImages() config.ToolResultImages
	}); ok {
		resp.RestartRequired = toolResultImagesValue(s.cfg.ToolResultImages) != toolResultImagesValue(active.ToolResultImages())
	}
	resp.RestartRequired = resp.RestartRequired || archiveContentValue(s.cfg.ArchiveContent) != archiveContentValue(s.activeArchiveContent) ||
		!slices.Equal(slices.Compact(slices.Sorted(slices.Values(s.cfg.SyncIncludeCwdPrefixes))), slices.Compact(slices.Sorted(slices.Values(s.activeCwdPrefixes)))) ||
		!slices.Equal(slices.Sorted(slices.Values(s.cfg.ResultContentBlockedCategories)), slices.Sorted(slices.Values(s.activeBlockedCategories)))
	resp.RestartRequired = resp.RestartRequired || s.recallRestartRequired()
	if isLocalhostContext(ctx) {
		resp.AuthToken = s.cfg.AuthToken
	}
	env := s.cfg.Env()
	s.mu.RUnlock()
	// Checking folders touches the disk, so it runs after the lock is released.
	for i := range resp.SessionProviders {
		provider := &resp.SessionProviders[i]
		provider.FoundDirs = foundScanDirs(ctx, env, provider.ID, provider.Dirs)
	}
	resp.GithubConfigured = publish.ResolveGitHubToken(ctx, githubToken, "github.com", isLocalhostContext(ctx)) != ""
	return &jsonOutput[settingsResponse]{Body: resp}, nil
}

func (s *Server) frictionCanEnable() bool {
	return s.restartSupported() && !s.cfg.HostedRawMode() && s.db != nil && review.Supported(s.db, s.db.ReadOnly())
}

// frictionEnableError explains why this caller can't turn on the Friction Log,
// or returns nil when it can.
func (s *Server) frictionEnableError(ctx context.Context) error {
	if !s.frictionCanEnable() {
		return apiError(http.StatusNotImplemented, "friction cannot be enabled on this server")
	}
	if !s.frictionRunAllowed(ctx) {
		return apiError(http.StatusForbidden, "friction review runs require auth or a localhost request")
	}
	return nil
}

func (s *Server) humaUpdateSettings(
	ctx context.Context,
	in *settingsInput,
) (*jsonOutput[settingsResponse], error) {
	if (in.Body.AuthToken != nil || in.Body.RequireAuth != nil) && !isLocalhostContext(ctx) {
		return nil, apiError(http.StatusForbidden, "authentication settings can only be changed from localhost")
	}
	// A read-only store blocks writes to session data, not to config.toml.
	// Display preferences only change how this server renders data, so they
	// stay editable; fields that change ingestion, archive content, or
	// access control do not.
	if s.db.ReadOnly() && !in.Body.displayOnly() {
		return nil, apiError(http.StatusNotImplemented,
			"settings cannot be modified in read-only mode")
	}
	if in.Body.RecallExtract != nil {
		// Recall saves alone, so a rejected Recall change never leaves
		// other settings half-applied, or the reverse.
		rest := in.Body
		rest.RecallExtract = nil
		if rest != (settingsUpdateRequest{}) {
			return nil, apiError(http.StatusBadRequest,
				"recall_extract must be the only field in its request")
		}
		s.settingsApplyMu.Lock()
		defer s.settingsApplyMu.Unlock()
		if err := s.saveRecallExtract(*in.Body.RecallExtract); err != nil {
			return nil, err
		}
		return s.humaGetSettings(ctx, &emptyInput{})
	}
	if in.Body.FrictionEnabled != nil {
		if err := s.frictionEnableError(ctx); err != nil {
			return nil, err
		}
		if in.Body.FrictionRunDate != nil {
			loc, err := review.ResolveLocation(s.cfg.Friction.Timezone, s.db.ReadOnly())
			if err != nil {
				return nil, serverError(err)
			}
			if err := review.CheckRunDate(*in.Body.FrictionRunDate, time.Now(), loc); err != nil {
				return nil, apiError(http.StatusBadRequest, err.Error())
			}
		}
	}
	if in.Body.Terminal != nil {
		return nil, apiError(http.StatusBadRequest,
			"terminal config must be updated via POST /api/v1/config/terminal")
	}
	patch := make(map[string]any)
	if in.Body.FrictionEnabled != nil {
		patch["friction_enabled"] = *in.Body.FrictionEnabled
	}
	if in.Body.ChartPalette != nil {
		palette, err := config.ParseChartPalette(*in.Body.ChartPalette)
		if err != nil {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		patch["chart_palette"] = palette
	}
	if in.Body.ZoomLevel != nil {
		patch["zoom_level"] = *in.Body.ZoomLevel
	}
	if in.Body.ArchiveContent != nil {
		patch["archive_content"] = config.ArchiveContent(*in.Body.ArchiveContent)
	}
	if in.Body.SyncIncludeCwdPrefixes != nil {
		dirs := make([]string, 0, len(*in.Body.SyncIncludeCwdPrefixes))
		for _, dir := range *in.Body.SyncIncludeCwdPrefixes {
			expanded, err := pathutil.ExpandHomeIn(s.cfg.Env(), fsname.UnquoteWindowsPath(strings.TrimSpace(dir)))
			if err != nil || !filepath.IsAbs(expanded) {
				return nil, apiError(http.StatusBadRequest, "project folder must be absolute")
			}
			if !slices.Contains(dirs, expanded) {
				dirs = append(dirs, expanded)
			}
		}
		patch["sync_include_cwd_prefixes"] = dirs
	}
	if in.Body.ResultContentBlockedCategories != nil {
		patch["result_content_blocked_categories"] = append([]string{}, (*in.Body.ResultContentBlockedCategories)...)
	}
	if in.Body.ToolResultImages != nil {
		// SaveSettings revalidates values for callers that bypass the HTTP enum.
		patch["tool_result_images"] = config.ToolResultImages(*in.Body.ToolResultImages)
	}
	if in.Body.DisableUpdateCheck != nil {
		patch["disable_update_check"] = *in.Body.DisableUpdateCheck
	}
	if in.Body.DisabledAgents != nil {
		disabled, err := config.NormalizeDisabledAgents(*in.Body.DisabledAgents)
		if err != nil {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		patch["disabled_agents"] = disabled
	}
	if in.Body.AgentHomes != nil {
		homes, err := config.NormalizeAgentHomes(s.cfg.Env(), *in.Body.AgentHomes)
		if err != nil {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		patch["agent_homes"] = homes
	}
	for key, value := range map[string]*string{"sync_interval": in.Body.SyncInterval, "background_sync_interval": in.Body.BackgroundSyncInterval} {
		if value != nil {
			duration, err := time.ParseDuration(*value)
			if err != nil || duration < 0 {
				return nil, apiError(http.StatusBadRequest, key+" must be a non-negative duration")
			}
			patch[key] = duration
		}
	}
	if in.Body.AuthToken != nil {
		patch["auth_token"] = *in.Body.AuthToken
	}
	if in.Body.RequireAuth != nil {
		patch["require_auth"] = *in.Body.RequireAuth
	}
	if len(patch) > 0 || in.Body.ScanDirs != nil || in.Body.ResetScanDirs != nil {
		s.settingsApplyMu.Lock()
		defer s.settingsApplyMu.Unlock()
		s.mu.Lock()
		if in.Body.RequireAuth != nil && !*in.Body.RequireAuth && s.cfg.AcceptSessionPush {
			s.mu.Unlock()
			return nil, apiError(http.StatusBadRequest, "Disable accept_session_push in operator configuration and restart the daemon before disabling authentication.")
		}
		if in.Body.ScanDirs != nil || in.Body.ResetScanDirs != nil {
			raw := make(map[string][]string)
			if in.Body.ScanDirs != nil {
				maps.Copy(raw, *in.Body.ScanDirs)
			}
			if in.Body.ResetScanDirs != nil {
				for _, agent := range *in.Body.ResetScanDirs {
					raw[agent] = nil
				}
			}
			dirs, err := s.cfg.NormalizeAgentDirs(raw)
			if err != nil {
				s.mu.Unlock()
				return nil, apiError(http.StatusBadRequest, err.Error())
			}
			previous := make(map[parser.AgentType][]string, len(dirs))
			for agent := range dirs {
				previous[agent], _ = s.cfg.ScanDirs(agent)
			}
			env := s.cfg.Env()
			s.mu.Unlock()
			check := s.scanFolderCheck
			if check == nil {
				check = checkScanFolder
			}
			if err := validateScanDirs(ctx, env, previous, raw, dirs, check); err != nil {
				return nil, err
			}
			s.mu.Lock()
			patch["agent_dirs"] = dirs
		}
		rollback := s.ingestionRollbackLocked(patch)
		err := s.cfg.SaveSettings(patch)
		if err == nil && s.cfg.RequireAuth {
			err = s.cfg.EnsureAuthToken()
		}
		s.mu.Unlock()
		if err != nil {
			return nil, configSaveError("save settings", err)
		}
		if err := s.applyIngestionSettings(ctx, rollback); err != nil {
			return nil, err
		}
	}
	return s.humaGetSettings(ctx, &emptyInput{})
}

// validateScanDirs checks settings-only input before the rollback writer runs.
func validateScanDirs(ctx context.Context, env environ.Env, previous map[parser.AgentType][]string, raw map[string][]string, dirs map[parser.AgentType][]string, check func(context.Context, string) error) error {
	for name, roots := range raw {
		agent := parser.AgentType(strings.ToLower(strings.TrimSpace(name)))
		if len(roots) > 0 && len(dirs[agent]) == 0 {
			return apiError(http.StatusBadRequest, "scan folder is blank")
		}
	}
	for agent, roots := range dirs {
		for _, root := range roots {
			if strings.HasPrefix(strings.ToLower(root), "s3://") {
				if !providers.AgentSupportsS3Discovery(agent) {
					return apiError(http.StatusBadRequest, string(agent)+" does not support S3 discovery")
				}
				continue
			}
			if slices.Contains(previous[agent], root) {
				continue
			}
			// Both checks must see the same folder, so expand ~/ here.
			path, err := pathutil.ExpandHomeIn(env, root)
			if err == nil {
				err = check(ctx, path)
			}
			if err == nil {
				err = parser.CheckScanRootKind(ctx, agent, path)
			}
			if err != nil {
				return apiError(http.StatusBadRequest, fmt.Sprintf("cannot read scan folder %q: %v", root, err))
			}
		}
	}
	return nil
}

// checkScanFolder verifies that a new local root exists and can be opened,
// and lists a directory root, without reading its contents.
func checkScanFolder(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	// Opening a FIFO or device could block the save, so only files and
	// folders are opened.
	if !info.IsDir() && !info.Mode().IsRegular() {
		return errors.New("not a file or folder")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if !info.IsDir() {
		return nil
	}
	if _, err = file.Readdirnames(1); errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// foundScanDirs returns the local roots in dirs that a scan could read: they
// pass the same checks as saving a scan folder. S3 roots are left out.
func foundScanDirs(ctx context.Context, env environ.Env, agent parser.AgentType, dirs []string) []string {
	found := []string{}
	for _, dir := range dirs {
		if strings.HasPrefix(strings.ToLower(dir), "s3://") {
			continue
		}
		path, err := pathutil.ExpandHomeIn(env, dir)
		if err != nil {
			continue
		}
		if checkScanFolder(ctx, path) == nil && parser.CheckScanRootKind(ctx, agent, path) == nil {
			found = append(found, dir)
		}
	}
	return found
}

// applyIngestionSettings loads saved settings and asks the daemon to apply
// them in the background. A load error restores the previous settings.
func (s *Server) applyIngestionSettings(
	ctx context.Context, rollback map[string]any,
) error {
	if s.ingestionReloader == nil || len(rollback) == 0 {
		return nil
	}
	reloaded, err := s.ingestionReloader(ctx)
	s.mu.Lock()
	onDemand := s.onDemandEngine
	if err != nil {
		restoreErr := s.cfg.SaveSettings(rollback)
		s.mu.Unlock()
		if restoreErr != nil {
			log.Printf("restore session provider settings: %v", restoreErr)
		}
		return internalError("apply session provider settings", err)
	}
	s.cfg.AdoptSessionSources(reloaded)
	s.activeDisabledAgents = append(
		[]parser.AgentType(nil), reloaded.DisabledAgents...,
	)
	if onDemand != nil {
		go func() {
			s.onDemandReconfigureMu.Lock()
			defer s.onDemandReconfigureMu.Unlock()
			cfg := s.ingestionConfig()
			onDemand.ReconfigureSources(sessionwrite.SourceConfig{
				AgentDirs: cfg.AgentDirs, SourceMachines: cfg.SourceMachines,
				ProviderMetadata: cfg.ProviderMetadata, DisabledAgents: cfg.DisabledAgents,
				SourceIdentities: cfg.SourceIdentities,
			})
		}()
	}
	s.mu.Unlock()
	return nil
}

// ingestionRollbackLocked returns a patch restoring changed provider, interval,
// privacy, and friction settings when a provider or interval change needs a
// reload, or nil otherwise. Callers hold s.mu.
func (s *Server) ingestionRollbackLocked(patch map[string]any) map[string]any {
	rollback := make(map[string]any)
	if _, ok := patch["disabled_agents"]; ok {
		rollback["disabled_agents"] = append(
			[]parser.AgentType{}, s.cfg.DisabledAgents...,
		)
	}
	if homes, ok := patch["agent_homes"].(map[parser.AgentType][]string); ok {
		previous := make(map[parser.AgentType][]string, len(homes))
		for agent := range homes {
			previous[agent] = append([]string{}, s.cfg.ConfiguredAgentHomes(agent)...)
		}
		rollback["agent_homes"] = previous
	}
	if dirs, ok := patch["agent_dirs"].(map[parser.AgentType][]string); ok {
		previous := make(map[parser.AgentType][]string, len(dirs))
		for agent := range dirs {
			previous[agent] = s.cfg.SavedAgentDirs(agent)
		}
		rollback["restore_agent_dirs"] = previous
	}
	s.intervalRollbackLocked(patch, rollback)
	if len(rollback) == 0 {
		return nil
	}
	for key, value := range map[string]any{
		"archive_content":                   archiveContentValue(s.cfg.ArchiveContent),
		"sync_include_cwd_prefixes":         append([]string{}, s.cfg.SyncIncludeCwdPrefixes...),
		"result_content_blocked_categories": append([]string{}, s.cfg.ResultContentBlockedCategories...),
		"tool_result_images":                s.cfg.ToolResultImages,
		"disable_update_check":              s.cfg.DisableUpdateCheck,
	} {
		if _, ok := patch[key]; ok {
			rollback[key] = value
		}
	}
	if _, ok := patch["friction_enabled"]; ok {
		rollback["friction_enabled"] = s.cfg.Friction.Enabled
	}
	return rollback
}

// intervalRollbackLocked adds the current interval for each key patch changes.
// A key the config file omits is restored as nil so it stays omitted. Callers
// hold s.mu.
func (s *Server) intervalRollbackLocked(patch, rollback map[string]any) {
	for key, current := range map[string]time.Duration{
		"sync_interval":            s.cfg.SyncInterval,
		"background_sync_interval": s.cfg.BackgroundSyncInterval,
	} {
		if _, ok := patch[key]; !ok {
			continue
		}
		if s.cfg.SettingInFile(key) {
			rollback[key] = current
		} else {
			rollback[key] = nil
		}
	}
}

func (s *Server) localWorktreeMappingHumaDB() (*archivedb.DB, string, error) {
	localDB, ok := s.db.(*archivedb.DB)
	if !ok || localDB == nil || localDB.ReadOnly() {
		return nil, "", apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	machine := strings.TrimSpace(s.cfg.LocalSessionMachine())
	if s.engine != nil {
		if engineMachine := strings.TrimSpace(s.engine.Machine()); engineMachine != "" {
			machine = engineMachine
		}
	}
	return localDB, machine, nil
}

func (s *Server) humaListWorktreeMappings(
	ctx context.Context,
	in *worktreeMappingListInput,
) (*jsonOutput[worktreeMappingsResponse], error) {
	localDB, localMachine, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	machine := strings.TrimSpace(in.Machine)
	if machine == "" {
		machine = localMachine
	}
	machine, err = db.ResolveMachineAliases(ctx, localDB, machine)
	if err != nil {
		return nil, serverError(err)
	}
	mappings, err := localDB.ListWorktreeProjectMappings(ctx, machine)
	if err != nil {
		return nil, internalError("list worktree mappings", err)
	}
	machines, err := localDB.ListWorktreeProjectMappingMachines(ctx)
	if err != nil {
		return nil, internalError("list worktree mapping machines", err)
	}
	return &jsonOutput[worktreeMappingsResponse]{
		Body: worktreeMappingsResponse{
			Machine: machine, LocalMachine: localMachine,
			Machines: machines, Mappings: mappings,
		},
	}, nil
}

func (s *Server) humaCreateWorktreeMapping(
	ctx context.Context,
	in *worktreeMappingCreateInput,
) (*createdOutput[db.WorktreeProjectMapping], error) {
	localDB, machine, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	if in.Body.PathPrefix == nil {
		return nil, apiError(http.StatusBadRequest, "path_prefix is required")
	}
	if in.Body.Machine != nil && strings.TrimSpace(*in.Body.Machine) != "" {
		machine = strings.TrimSpace(*in.Body.Machine)
	}
	enabled := true
	if in.Body.Enabled != nil {
		enabled = *in.Body.Enabled
	}
	mapping, err := localDB.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:         machine,
		PathPrefix:      *in.Body.PathPrefix,
		Layout:          stringValueOrEmpty(in.Body.Layout),
		Project:         stringValueOrEmpty(in.Body.Project),
		Pattern:         stringValueOrEmpty(in.Body.Pattern),
		OriginalProject: stringValueOrEmpty(in.Body.OriginalProject),
		Enabled:         enabled,
	})
	if err != nil {
		return nil, humaWorktreeMappingError(err)
	}
	return &createdOutput[db.WorktreeProjectMapping]{Status: http.StatusCreated, Body: mapping}, nil
}

func (s *Server) humaUpdateWorktreeMapping(
	ctx context.Context,
	in *worktreeMappingUpdateInput,
) (*jsonOutput[db.WorktreeProjectMapping], error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	id, err := parseWorktreeMappingHumaID(in.ID)
	if err != nil {
		return nil, err
	}
	existing, err := localDB.GetWorktreeProjectMapping(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apiError(http.StatusNotFound, "mapping not found")
	}
	if err != nil {
		return nil, internalError("get worktree mapping", err)
	}
	if in.Body.PathPrefix == nil || in.Body.Enabled == nil {
		return nil, apiError(http.StatusBadRequest,
			"path_prefix and enabled are required")
	}
	mapping, err := localDB.UpdateWorktreeProjectMapping(ctx, existing.Machine, id, db.WorktreeProjectMapping{
		PathPrefix:      *in.Body.PathPrefix,
		Layout:          stringValueOrEmpty(in.Body.Layout),
		Project:         stringValueOrEmpty(in.Body.Project),
		Pattern:         stringValueOrEmpty(in.Body.Pattern),
		OriginalProject: stringValueOrEmpty(in.Body.OriginalProject),
		Enabled:         *in.Body.Enabled,
	})
	if err != nil {
		return nil, humaWorktreeMappingError(err)
	}
	return &jsonOutput[db.WorktreeProjectMapping]{Body: mapping}, nil
}

func (s *Server) humaDeleteWorktreeMapping(
	ctx context.Context,
	in *worktreeMappingPathInput,
) (*noContentOutput, error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	id, err := parseWorktreeMappingHumaID(in.ID)
	if err != nil {
		return nil, err
	}
	existing, err := localDB.GetWorktreeProjectMapping(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apiError(http.StatusNotFound, "mapping not found")
	}
	if err != nil {
		return nil, internalError("get worktree mapping", err)
	}
	err = localDB.DeleteWorktreeProjectMapping(ctx, existing.Machine, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apiError(http.StatusNotFound, "mapping not found")
	}
	if err != nil {
		return nil, internalError("delete worktree mapping", err)
	}
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

func parseWorktreeMappingHumaID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apiError(http.StatusNotFound, "mapping not found")
	}
	return id, nil
}

func (s *Server) humaApplyWorktreeMappings(
	ctx context.Context,
	in *worktreeMappingApplyInput,
) (*jsonOutput[applyWorktreeMappingsResponse], error) {
	localDB, machine, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	if in.Body.Machine != nil && strings.TrimSpace(*in.Body.Machine) != "" {
		machine = strings.TrimSpace(*in.Body.Machine)
	}
	result, err := s.syncEngineForLocal(ctx, localDB).ApplyWorktreeProjectMappings(ctx, machine)
	if err != nil {
		return nil, internalError("apply worktree mappings", err)
	}
	return &jsonOutput[applyWorktreeMappingsResponse]{
		Body: applyWorktreeMappingsResponse{
			Machine:                            machine,
			ApplyWorktreeProjectMappingsResult: result,
		},
	}, nil
}

func (s *Server) humaPreviewWorktreeReclassification(
	ctx context.Context,
	in *worktreeReclassificationPreviewInput,
) (*jsonOutput[projectdb.WorktreeReclassificationPreview], error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	preview, err := localDB.PreviewWorktreeReclassification(ctx, in.Body.draft())
	if err != nil {
		return nil, humaWorktreeReclassificationError(err)
	}
	projects, err := localDB.BuildProjectIdentityMap(ctx, preview.MatchedProjects)
	if err != nil {
		return nil, internalError("resolve preview project identities", err)
	}
	for _, label := range preview.MatchedProjects {
		preview.MatchedProjectKeys = append(preview.MatchedProjectKeys, projects[label].ProjectKey)
	}
	return &jsonOutput[projectdb.WorktreeReclassificationPreview]{Body: preview}, nil
}

func (s *Server) humaReclassifyWorktreeProject(
	ctx context.Context,
	in *worktreeReclassificationApplyInput,
) (*jsonOutput[worktreeReclassificationApplyResponse], error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Body.MappingToken) == "" {
		return nil, apiError(http.StatusBadRequest, "mapping_token is required")
	}
	draft := in.Body.draft()
	// The server, not the client, resolves the exact (machine, prefix)
	// collision. Apply rechecks this identity plus the accepted draft and
	// affected-session snapshot under the engine's exclusive write boundary.
	current, err := localDB.PreviewWorktreeReclassification(ctx, draft)
	if err != nil {
		return nil, humaWorktreeReclassificationError(err)
	}
	mapping, result, err := s.syncEngineForLocal(ctx, localDB).ApplyWorktreeReclassification(
		ctx, draft, in.Body.MappingToken, current.ExistingMappingID,
	)
	if err != nil {
		return nil, humaWorktreeReclassificationError(err)
	}
	return &jsonOutput[worktreeReclassificationApplyResponse]{
		Body: worktreeReclassificationApplyResponse{Mapping: mapping, Result: result},
	}, nil
}

func (s *Server) humaAssignSessionProject(
	ctx context.Context,
	in *sessionProjectAssignmentInput,
) (*jsonOutput[projectdb.SessionProjectAssignment], error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	assignment, err := s.syncEngineForLocal(ctx, localDB).AssignSessionProject(
		ctx, in.SessionID, in.Body.Project,
	)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, apiError(http.StatusNotFound, "session not found")
		case errors.Is(err, projectdb.ErrSessionProjectAssignmentInvalid):
			return nil, apiError(http.StatusBadRequest, err.Error())
		default:
			return nil, internalError("assign session project", err)
		}
	}
	return &jsonOutput[projectdb.SessionProjectAssignment]{Body: assignment}, nil
}

func (s *Server) humaClearSessionProjectAssignment(
	ctx context.Context,
	in *sessionProjectAssignmentPathInput,
) (*jsonOutput[projectdb.ClearedSessionProjectAssignment], error) {
	localDB, _, err := s.localWorktreeMappingHumaDB()
	if err != nil {
		return nil, err
	}
	cleared, err := s.syncEngineForLocal(ctx, localDB).ClearSessionProjectAssignment(
		ctx, in.SessionID,
	)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, apiError(http.StatusNotFound, "session assignment not found")
		case errors.Is(err, projectdb.ErrSessionProjectAssignmentInvalid):
			return nil, apiError(http.StatusBadRequest, err.Error())
		default:
			return nil, internalError("clear session project assignment", err)
		}
	}
	return &jsonOutput[projectdb.ClearedSessionProjectAssignment]{Body: cleared}, nil
}

func humaWorktreeReclassificationError(err error) error {
	switch {
	case errors.Is(err, projectdb.ErrWorktreeMappingSetChanged):
		return apiError(http.StatusConflict, err.Error())
	case errors.Is(err, projectdb.ErrWorktreeMappingInvalid):
		return apiError(http.StatusBadRequest, err.Error())
	default:
		return internalError("worktree reclassification", err)
	}
}

func humaWorktreeMappingError(err error) error {
	switch {
	case errors.Is(err, projectdb.ErrWorktreeMappingInvalid):
		return apiError(http.StatusBadRequest, err.Error())
	case errors.Is(err, projectdb.ErrWorktreeMappingDuplicate):
		return apiError(http.StatusConflict, "worktree mapping already exists")
	case errors.Is(err, sql.ErrNoRows):
		return apiError(http.StatusNotFound, "mapping not found")
	default:
		return internalError("worktree mapping write", err)
	}
}

func stringValueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func archiveContentValue(value config.ArchiveContent) config.ArchiveContent {
	if value == "" {
		return config.ArchiveContentFull
	}
	return value
}
