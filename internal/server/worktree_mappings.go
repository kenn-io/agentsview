package server

import (
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

type worktreeMappingsResponse struct {
	Machine      string                      `json:"machine"`
	LocalMachine string                      `json:"local_machine"`
	Machines     []string                    `json:"machines"`
	Mappings     []db.WorktreeProjectMapping `json:"mappings"`
}

type worktreeMappingRequest struct {
	PathPrefix      *string `json:"path_prefix,omitempty"`
	Layout          *string `json:"layout,omitempty"`
	Project         *string `json:"project,omitempty"`
	Pattern         *string `json:"pattern,omitempty"`
	OriginalProject *string `json:"original_project,omitempty"`
	Enabled         *bool   `json:"enabled,omitempty"`
	Machine         *string `json:"machine,omitempty"`
}

type applyWorktreeMappingsRequest struct {
	Machine *string `json:"machine,omitempty"`
}

type applyWorktreeMappingsResponse struct {
	Machine string `json:"machine"`
	projectdb.ApplyWorktreeProjectMappingsResult
}

type worktreeReclassificationRequest struct {
	Machine         string `json:"machine"`
	PathPrefix      string `json:"path_prefix"`
	Layout          string `json:"layout,omitempty"`
	Project         string `json:"project"`
	Pattern         string `json:"pattern,omitempty"`
	OriginalProject string `json:"original_project,omitempty"`
	Enabled         *bool  `json:"enabled,omitempty"`
}

func (r worktreeReclassificationRequest) draft() projectdb.WorktreeReclassificationDraft {
	enabled := true
	if r.Enabled != nil {
		enabled = *r.Enabled
	}
	return projectdb.WorktreeReclassificationDraft{
		Machine: r.Machine, PathPrefix: r.PathPrefix, Layout: r.Layout,
		Project: r.Project, Pattern: r.Pattern, OriginalProject: r.OriginalProject, Enabled: enabled,
	}
}

type worktreeReclassificationApplyRequest struct {
	Machine         string `json:"machine"`
	PathPrefix      string `json:"path_prefix"`
	Layout          string `json:"layout,omitempty"`
	Project         string `json:"project"`
	Pattern         string `json:"pattern,omitempty"`
	OriginalProject string `json:"original_project,omitempty"`
	Enabled         *bool  `json:"enabled,omitempty"`
	MappingToken    string `json:"mapping_token"`
}

func (r worktreeReclassificationApplyRequest) draft() projectdb.WorktreeReclassificationDraft {
	return worktreeReclassificationRequest{
		Machine: r.Machine, PathPrefix: r.PathPrefix, Layout: r.Layout,
		Project: r.Project, Pattern: r.Pattern, OriginalProject: r.OriginalProject, Enabled: r.Enabled,
	}.draft()
}

type worktreeReclassificationApplyResponse struct {
	Mapping db.WorktreeProjectMapping                 `json:"mapping"`
	Result  projectdb.WorktreeReclassificationPreview `json:"result"`
}

type sessionProjectAssignmentInput struct {
	SessionID string `path:"session_id" required:"true" doc:"Session ID"`
	Body      sessionProjectAssignmentRequest
}

type sessionProjectAssignmentPathInput struct {
	SessionID string `path:"session_id" required:"true" doc:"Session ID"`
}

type sessionProjectAssignmentRequest struct {
	Project string `json:"project"`
}
