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
	local := context.WithValue(t.Context(), ctxKeyHumaRequestInfo,
		requestInfo{RemoteAddr: "127.0.0.1:1234"})
	forwarded := context.WithValue(t.Context(), ctxKeyHumaRequestInfo,
		requestInfo{RemoteAddr: "127.0.0.1:1234", Forwarded: true})

	assert.Equal(t, "env-token", s.githubToken(local), "github.com")
	assert.Empty(t, s.githubToken(forwarded), "github.com")
}
