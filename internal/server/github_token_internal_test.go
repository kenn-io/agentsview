package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/config"
)

func TestGitHubTokenFromEnvironmentIsLocalOnly(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "env-token")
	s := &Server{cfg: config.Config{}}
	local := context.WithValue(t.Context(), ctxKeyHumaLocalhost, true)
	forwarded := context.WithValue(t.Context(), ctxKeyHumaLocalhost, false)

	assert.Equal(t, "env-token", s.githubToken(local, "github.com"))
	assert.Empty(t, s.githubToken(forwarded, "github.com"))
}
