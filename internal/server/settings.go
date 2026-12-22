package server

import (
	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

// settingsResponse is the JSON shape returned by GET /api/v1/settings.
type settingsResponse struct {
	SyncInterval           string `json:"sync_interval"`
	BackgroundSyncInterval string `json:"background_sync_interval"`
	SyncIdleAfter          string `json:"sync_idle_after"`

	AgentDirs                      map[string][]string       `json:"agent_dirs"`
	SessionProviders               []sessionProviderResponse `json:"session_providers"`
	DisabledAgents                 []parser.AgentType        `json:"disabled_agents"`
	Terminal                       terminalResponse          `json:"terminal"`
	GithubConfigured               bool                      `json:"github_configured"`
	Host                           string                    `json:"host"`
	Port                           int                       `json:"port"`
	ChartPalette                   config.ChartPalette       `json:"chart_palette"`
	ZoomLevel                      *config.ZoomLevel         `json:"zoom_level,omitempty"`
	ArchiveContent                 string                    `json:"archive_content" enum:"full,transcripts,usage"`
	SyncIncludeCwdPrefixes         []string                  `json:"sync_include_cwd_prefixes"`
	ResultContentBlockedCategories []string                  `json:"result_content_blocked_categories"`
	ToolResultImages               string                    `json:"tool_result_images" enum:"keep,drop,offload" doc:"Inline tool-result image retention applied to ingestion after a daemon restart"`
	DisableUpdateCheck             bool                      `json:"disable_update_check" doc:"Whether automatic update checks are turned off"`
	InsightDefaultAgent            string                    `json:"insight_default_agent" doc:"Agent CLI used when an insight generation request does not choose one"`
	RecallExtract                  recallExtractResponse     `json:"recall_extract"`
	AuthToken                      string                    `json:"auth_token,omitempty"`
	RequireAuth                    bool                      `json:"require_auth"`
	ReadOnly                       bool                      `json:"read_only"`
	RestartSupported               bool                      `json:"restart_supported"`
	RestartRequired                bool                      `json:"restart_required"`
}

type sessionProviderResponse struct {
	ScanDirs       []string               `json:"scan_dirs"`
	ScanDirsState  string                 `json:"scan_dirs_state" enum:"default,saved,env"`
	SessionSources []config.SessionSource `json:"session_sources,omitempty"`
	ID             parser.AgentType       `json:"id"`
	DisplayName    string                 `json:"display_name"`
	Dirs           []string               `json:"dirs"`
	// FoundDirs lists the entries of Dirs that exist on the server's
	// machine, so a client can say which agents it detected there.
	FoundDirs          []string `json:"found_dirs"`
	PostAnswerToolWork bool     `json:"post_answer_tool_work,omitzero"`
	// HomesSupported reports whether the provider accepts alternate home
	// directories through agent_homes. Homes lists the configured ones.
	HomesSupported bool     `json:"homes_supported"`
	Homes          []string `json:"homes"`
}

// terminalResponse mirrors config.TerminalConfig for JSON output.
type terminalResponse struct {
	Mode       string `json:"mode"`
	CustomBin  string `json:"custom_bin,omitempty"`
	CustomArgs string `json:"custom_args,omitempty"`
}

// settingsUpdateRequest is the JSON body for PUT /api/v1/settings.
// All fields are optional; only non-nil fields are applied.
type settingsUpdateRequest struct {
	FrictionEnabled                *bool                `json:"friction_enabled,omitempty" enum:"true"`
	FrictionRunDate                *string              `json:"friction_run_date,omitempty" doc:"With friction_enabled, a digest date (YYYY-MM-DD) the caller will run next; the update is refused unless it is a complete day in the server's friction time zone"`
	Terminal                       *terminalResponse    `json:"terminal,omitempty"`
	AuthToken                      *string              `json:"auth_token,omitempty"`
	RequireAuth                    *bool                `json:"require_auth,omitempty"`
	ChartPalette                   *string              `json:"chart_palette,omitempty"`
	ZoomLevel                      *config.ZoomLevel    `json:"zoom_level,omitempty"`
	ArchiveContent                 *string              `json:"archive_content,omitempty" enum:"full,transcripts,usage"`
	SyncIncludeCwdPrefixes         *[]string            `json:"sync_include_cwd_prefixes,omitempty"`
	ResultContentBlockedCategories *[]string            `json:"result_content_blocked_categories,omitempty"`
	ToolResultImages               *string              `json:"tool_result_images,omitempty" enum:"keep,drop,offload" doc:"Inline tool-result image retention applied to ingestion after a daemon restart"`
	DisableUpdateCheck             *bool                `json:"disable_update_check,omitempty" doc:"Turns automatic update checks off or on"`
	DisabledAgents                 *[]string            `json:"disabled_agents,omitempty"`
	RecallExtract                  *recallExtractUpdate `json:"recall_extract,omitempty"`
	// AgentHomes replaces the alternate home list for each listed provider.
	// An empty list clears that provider's homes.
	AgentHomes *map[string][]string `json:"agent_homes,omitempty"`

	ScanDirs               *map[string][]string `json:"scan_dirs,omitempty"`
	ResetScanDirs          *[]string            `json:"reset_scan_dirs,omitempty"`
	SyncInterval           *string              `json:"sync_interval,omitempty"`
	BackgroundSyncInterval *string              `json:"background_sync_interval,omitempty"`
}

// displayOnly reports whether the request changes only display preferences,
// which a read-only server still accepts.
func (r settingsUpdateRequest) displayOnly() bool {
	return r.Terminal == nil && r.AuthToken == nil && r.RequireAuth == nil &&
		r.ArchiveContent == nil && r.SyncIncludeCwdPrefixes == nil && r.ResultContentBlockedCategories == nil &&
		r.ToolResultImages == nil && r.DisableUpdateCheck == nil && r.DisabledAgents == nil && r.RecallExtract == nil && r.AgentHomes == nil &&
		r.ScanDirs == nil && r.ResetScanDirs == nil && r.SyncInterval == nil && r.BackgroundSyncInterval == nil
}

// toolResultImagesKeepValue is the documented spelling of the keep policy.
// config.ToolResultImagesKeep is the empty string, which neither the API nor
// a settings-written config.toml ever emits.
const toolResultImagesKeepValue = "keep"

// toolResultImagesValue renders a retention policy in its documented spelling.
func toolResultImagesValue(policy config.ToolResultImages) string {
	if policy == config.ToolResultImagesDrop || policy == config.ToolResultImagesOffload {
		return string(policy)
	}
	return toolResultImagesKeepValue
}

// humaZoomLevel supplies the API schema without coupling config to Huma.
// Runtime values remain config.ZoomLevel, encoded as numeric percentages.
type humaZoomLevel int

func (humaZoomLevel) Schema(huma.Registry) *huma.Schema {
	values := config.ZoomLevelValues()
	enum := make([]any, len(values))
	for i, value := range values {
		enum[i] = int(value)
	}
	return &huma.Schema{Type: huma.TypeInteger, Enum: enum}
}
