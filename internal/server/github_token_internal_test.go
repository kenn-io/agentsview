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

	assert.Equal(t, "env-token", s.githubToken(local))
	assert.Empty(t, s.githubToken(forwarded))
}

func TestGitHubConfiguredReflectsSavedOrLocalEnvToken(t *testing.T) {
	s := &Server{}
	local := context.WithValue(t.Context(), ctxKeyHumaLocalhost, true)
	forwarded := context.WithValue(t.Context(), ctxKeyHumaLocalhost, false)

	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "env-token")
	assert.True(t, s.githubConfigured(local, ""))
	assert.False(t, s.githubConfigured(forwarded, ""))

	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	assert.False(t, s.githubConfigured(local, ""))
	assert.True(t, s.githubConfigured(local, "saved-token"))
	assert.True(t, s.githubConfigured(forwarded, "saved-token"))
}
