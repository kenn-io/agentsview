package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/publish"

	"github.com/danielgtaylor/huma/v2"
)

func configSaveError(operation string, err error) error {
	if errors.Is(err, config.ErrConfigEdit) {
		return apiError(http.StatusConflict, err.Error())
	}
	return internalError(operation, err)
}

func (s *Server) registerConfigRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/config")
	configureRouteGroup(group, "Config")

	s.post(group, "/github", "Set GitHub config", s.humaSetGithubConfig)
	s.postLong(group, "/recall/test", "Test the Recall model server and model", s.humaTestRecall)
}

type setGithubConfigInput struct {
	Body struct {
		Token string `json:"token" required:"true" minLength:"1" doc:"GitHub token"`
	}
}

type setGithubConfigResponse struct {
	Success  bool   `json:"success"`
	Username string `json:"username"`
}

func (s *Server) humaSetGithubConfig(
	ctx context.Context,
	in *setGithubConfigInput,
) (*jsonOutput[setGithubConfigResponse], error) {
	token := strings.TrimSpace(in.Body.Token)
	if token == "" {
		return nil, apiError(http.StatusBadRequest, "token required")
	}
	username, err := publish.ValidateGitHubToken(ctx, token)
	if err != nil {
		return nil, apiError(http.StatusUnauthorized, err.Error())
	}
	s.mu.Lock()
	err = s.cfg.SaveGithubToken(token)
	s.mu.Unlock()
	if err != nil {
		return nil, configSaveError("save GitHub token", err)
	}
	return &jsonOutput[setGithubConfigResponse]{
		Body: setGithubConfigResponse{Success: true, Username: username},
	}, nil
}
