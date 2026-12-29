package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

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

func TestGitHubConfiguredKeepsLocalAnswerUntilItExpires(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no gh, so the environment decides
	synctest.Test(t, func(t *testing.T) {
		s := &Server{}
		local := context.WithValue(t.Context(), ctxKeyHumaLocalhost, true)
		forwarded := context.WithValue(t.Context(), ctxKeyHumaLocalhost, false)

		t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "env-token")
		assert.True(t, s.githubConfigured(local, ""))
		assert.False(t, s.githubConfigured(forwarded, ""), "a kept local answer stays local")

		t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
		time.Sleep(4 * time.Minute)
		assert.True(t, s.githubConfigured(local, ""))
		time.Sleep(time.Minute)
		assert.False(t, s.githubConfigured(local, ""))

		// "No token" is kept too, but a saved token shows immediately.
		t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "env-token")
		assert.False(t, s.githubConfigured(local, ""))
		assert.True(t, s.githubConfigured(local, "saved-token"))
		assert.True(t, s.githubConfigured(forwarded, "saved-token"))
	})
}
