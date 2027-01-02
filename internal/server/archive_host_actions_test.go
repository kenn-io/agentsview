package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestDetachedArchiveDirectoryAndResumeRequests(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, detached := range []bool{false, true} {
		name := "ordinary archive"
		if detached {
			name = "detached copy"
		}
		t.Run(name, func(t *testing.T) {
			f := newSyncRouteFixture(t)
			ctx := t.Context()
			path := t.TempDir()
			require.NoError(t, f.db.UpsertSession(ctx, db.Session{ID: "claude:local", Agent: "claude", Project: "project", Cwd: path}))
			if detached {
				require.NoError(t, f.db.ClearHostSources(ctx))
			}
			require.NoError(t, f.db.EnableArchiveOnly(ctx))
			if detached {
				assigned := serveJSON(t, f.handler, http.MethodPut, "/api/v1/settings/session-project-assignments/claude:local", map[string]string{"project": path})
				require.Equal(t, http.StatusOK, assigned.Code, assigned.Body.String())
			}
			directory := serveJSON(t, f.handler, http.MethodGet, "/api/v1/sessions/claude:local/directory", nil)
			require.Equal(t, http.StatusOK, directory.Code, directory.Body.String())
			if detached {
				assert.Empty(t, decodeRecorder[sessionDirectoryResponse](t, directory).Path)
			} else {
				assert.Equal(t, path, decodeRecorder[sessionDirectoryResponse](t, directory).Path)
			}
			response := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/claude:local/resume", map[string]any{})
			if detached {
				assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
			} else {
				assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
			}
		})
	}
}
