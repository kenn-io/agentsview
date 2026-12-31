package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/update"
)

func stubChecker(
	info *update.UpdateInfo, err error,
) server.UpdateCheckFunc {
	return func(context.Context, string, bool, string) (*update.UpdateInfo, error) {
		return info, err
	}
}

func TestCheckUpdateUpToDate(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:   "v1.0.0",
			Commit:    "abc123",
			BuildDate: "2026-01-01",
		}),
		server.WithUpdateChecker(stubChecker(nil, nil)),
	})

	w := te.get(t, "/api/v1/update/check")
	assertStatus(t, w, 200)

	resp := decode[updateCheckResp](t, w)
	assert.Equal(t, "v1.0.0", resp.CurrentVersion)
	assert.False(t, resp.UpdateAvailable, "expected update_available=false when up to date")
}

func TestCheckUpdateAvailable(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:   "v0.9.0",
			Commit:    "abc123",
			BuildDate: "2026-01-01",
		}),
		server.WithUpdateChecker(stubChecker(
			&update.UpdateInfo{
				CurrentVersion: "v0.9.0",
				LatestVersion:  "v1.0.0",
			},
			nil,
		)),
	})

	w := te.get(t, "/api/v1/update/check")
	assertStatus(t, w, 200)

	resp := decode[updateCheckResp](t, w)
	assert.True(t, resp.UpdateAvailable)
	assert.Equal(t, "v1.0.0", resp.LatestVersion)
	assert.Equal(t, "v0.9.0", resp.CurrentVersion)
}

func TestCheckUpdateDevBuild(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:   "dev",
			Commit:    "unknown",
			BuildDate: "",
		}),
		server.WithUpdateChecker(stubChecker(
			&update.UpdateInfo{
				CurrentVersion: "dev",
				LatestVersion:  "v1.0.0",
				IsDevBuild:     true,
			},
			nil,
		)),
	})

	w := te.get(t, "/api/v1/update/check")
	assertStatus(t, w, 200)

	resp := decode[updateCheckResp](t, w)
	assert.False(t, resp.UpdateAvailable, "expected update_available=false for dev build")
	assert.True(t, resp.IsDevBuild)
	assert.Equal(t, "dev", resp.CurrentVersion)
}

func TestCheckUpdateError(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:   "v1.0.0",
			Commit:    "abc123",
			BuildDate: "2026-01-01",
		}),
		server.WithUpdateChecker(stubChecker(
			nil, errors.New("network error"),
		)),
	})

	w := te.get(t, "/api/v1/update/check")
	assertStatus(t, w, 200)

	resp := decode[updateCheckResp](t, w)
	assert.Equal(t, "v1.0.0", resp.CurrentVersion)
	assert.False(t, resp.UpdateAvailable, "expected update_available=false on error")
}

func TestCheckUpdateDisabled(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:   "v1.0.0",
			Commit:    "abc123",
			BuildDate: "2026-01-01",
		}),
		server.WithUpdateChecker(stubChecker(
			&update.UpdateInfo{
				CurrentVersion: "v1.0.0",
				LatestVersion:  "v2.0.0",
			},
			nil,
		)),
	}, func(c *config.Config) {
		c.DisableUpdateCheck = true
	})

	w := te.get(t, "/api/v1/update/check")
	assertStatus(t, w, 200)

	resp := decode[updateCheckResp](t, w)
	assert.False(t, resp.UpdateAvailable, "expected update_available=false when disabled")
	assert.Equal(t, "v1.0.0", resp.CurrentVersion)
}

func TestSettingsDisableUpdateCheckAppliesAndPersists(t *testing.T) {
	t.Parallel()

	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{Version: "v1.0.0"}),
		server.WithUpdateChecker(stubChecker(
			&update.UpdateInfo{CurrentVersion: "v1.0.0", LatestVersion: "v2.0.0"}, nil,
		)),
	})
	configPath := filepath.Join(te.dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("github_token = \"keep\"\n"), 0o600))

	type settingsResp struct {
		DisableUpdateCheck *bool `json:"disable_update_check"`
	}
	initial := decode[settingsResp](t, te.get(t, "/api/v1/settings"))
	require.NotNil(t, initial.DisableUpdateCheck)
	assert.False(t, *initial.DisableUpdateCheck)

	for _, disabled := range []bool{true, false} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(fmt.Sprintf(`{"disable_update_check":%t}`, disabled)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusOK)
		saved := decode[settingsResp](t, w)
		require.NotNil(t, saved.DisableUpdateCheck)
		assert.Equal(t, disabled, *saved.DisableUpdateCheck)

		var persisted struct {
			DisableUpdateCheck *bool  `toml:"disable_update_check"`
			GithubToken        string `toml:"github_token"`
		}
		_, err := toml.DecodeFile(configPath, &persisted)
		require.NoError(t, err)
		require.NotNil(t, persisted.DisableUpdateCheck)
		assert.Equal(t, disabled, *persisted.DisableUpdateCheck)
		assert.Equal(t, "keep", persisted.GithubToken)

		check := decode[updateCheckResp](t, te.get(t, "/api/v1/update/check"))
		assert.Equal(t, !disabled, check.UpdateAvailable)
	}
}

type updateCheckResp struct {
	UpdateAvailable bool   `json:"update_available"`
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	IsDevBuild      bool   `json:"is_dev_build"`
}
