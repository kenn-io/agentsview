package server_test

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/worktree"
)

func TestRemoteMachineWorktreeMappingsAPI(t *testing.T) {
	t.Parallel()
	te := setup(t)
	require.NoError(t, te.db.SetSyncState(t.Context(), db.MachineAliasKeyPrefix+"old-owner", "host-a.example"))
	prefix := filepath.Join(t.TempDir(), "app.worktrees")
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "remote-session", Machine: "host-a.example", Agent: "claude",
		Project: "branch_label", Cwd: filepath.Join(prefix, "feature"),
	}), "insert remote session")

	created := postWorktreeMapping(t, te, map[string]any{
		"path_prefix":      prefix,
		"project":          "canonical-app",
		"original_project": "branch_label",
		"machine":          "host-a.example",
	})
	require.Equal(t, "host-a.example", created.Machine)
	require.Equal(t, db.WorktreeMappingLayoutExplicit, created.Layout)
	require.Equal(t, "canonical_app", created.Project)
	require.Equal(t, "branch_label", created.OriginalProject)
	require.True(t, created.Enabled, "created mapping should default enabled")

	var list struct {
		Machine      string                      `json:"machine"`
		LocalMachine string                      `json:"local_machine"`
		Machines     []string                    `json:"machines"`
		Mappings     []db.WorktreeProjectMapping `json:"mappings"`
	}
	w := te.get(t, "/api/v1/settings/worktree-mappings?machine=old-owner")
	assertStatus(t, w, http.StatusOK)
	decodeInto(t, w, &list)
	require.Equal(t, "host-a.example", list.Machine)
	assert.Equal(t, "test", list.LocalMachine)
	assert.Equal(t, []string{"host-a.example"}, list.Machines)
	require.Len(t, list.Mappings, 1)

	updated := putWorktreeMapping(t, te, created.ID, map[string]any{
		"path_prefix":      prefix,
		"project":          "canonical-app-v2",
		"original_project": "replacement-label",
		"machine":          "host-b.example",
		"enabled":          true,
	})
	assert.True(t, updated.Enabled)
	assert.Equal(t, "host-a.example", updated.Machine,
		"mapping ID determines the machine on edit")
	assert.Equal(t, db.WorktreeMappingLayoutExplicit, updated.Layout)
	assert.Equal(t, "canonical_app_v2", updated.Project)
	assert.Equal(t, "branch_label", updated.OriginalProject,
		"HTTP edits cannot overwrite original project")

	w = te.post(t, "/api/v1/settings/worktree-mappings/apply", `{
		"machine": "host-a.example"
	}`)
	assertStatus(t, w, http.StatusOK)
	var applied struct {
		Machine         string `json:"machine"`
		MatchedSessions int    `json:"matched_sessions"`
		UpdatedSessions int    `json:"updated_sessions"`
	}
	decodeInto(t, w, &applied)
	assert.Equal(t, "host-a.example", applied.Machine)
	assert.Equal(t, 1, applied.MatchedSessions)
	assert.Equal(t, 1, applied.UpdatedSessions)
	sess, err := te.db.GetSession(t.Context(), "remote-session")
	require.NoError(t, err)
	assert.Equal(t, "canonical_app_v2", sess.Project)

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodDelete,
		"/api/v1/settings/worktree-mappings/"+
			strconv.FormatInt(created.ID, 10),
		nil,
	)
	req.Header.Set("Origin", "http://127.0.0.1:0")
	delW := httptest.NewRecorder()
	te.handler.ServeHTTP(delW, req)
	assertStatus(t, delW, http.StatusNoContent)

	w = te.get(t, "/api/v1/settings/worktree-mappings?machine=host-a.example")
	assertStatus(t, w, http.StatusOK)
	decodeInto(t, w, &list)
	assert.Empty(t, list.Mappings, "remote mappings after delete should be empty")
}

func TestWorktreeMappingsAPIHandlesLayouts(t *testing.T) {
	for _, tc := range []struct{ layout, pattern string }{
		{projectdb.WorktreeMappingLayoutRepoDotWorktrees, ""},
		{projectdb.WorktreeMappingLayoutPattern, "{repo}/*"},
	} {
		layout := tc.layout
		t.Run(layout, func(t *testing.T) {
			te := setup(t)
			root := filepath.ToSlash(t.TempDir())
			layoutPrefix := root + "/stored"
			te.db.SetConfiguredWorktreeMappings("test", []worktree.Rule{
				{PathPrefix: root, Layout: worktree.LayoutPattern, Pattern: "{repo}.*"},
			})

			created := postWorktreeMapping(t, te, map[string]any{
				"path_prefix": layoutPrefix,
				"layout":      layout,
				"pattern":     tc.pattern,
			})
			assert.Equal(t, layout, created.Layout)
			assert.Equal(t, tc.pattern, created.Pattern)
			assert.Empty(t, created.Project)
			assert.True(t, created.Enabled, "created mapping should default enabled")

			var list struct {
				Machine  string                      `json:"machine"`
				Mappings []db.WorktreeProjectMapping `json:"mappings"`
			}
			w := te.get(t, "/api/v1/settings/worktree-mappings")
			assertStatus(t, w, http.StatusOK)
			decodeInto(t, w, &list)
			assert.Equal(t, "test", list.Machine)
			require.Len(t, list.Mappings, 1, "config rules are not CRUD resources")
			assert.Equal(t, created, list.Mappings[0])

			updated := putWorktreeMapping(t, te, created.ID, map[string]any{
				"path_prefix": layoutPrefix,
				"layout":      layout,
				"pattern":     tc.pattern,
				"enabled":     false,
			})
			assert.False(t, updated.Enabled)
			assert.Equal(t, layout, updated.Layout)
			assert.Equal(t, tc.pattern, updated.Pattern)
			assert.Empty(t, updated.Project)

			for _, invalidLayout := range []string{"bogus", db.WorktreeMappingLayoutExplicit} {
				w = postRawWorktreeMapping(t, te, map[string]any{
					"path_prefix": root + "/invalid",
					"layout":      invalidLayout,
				})
				assertStatus(t, w, http.StatusBadRequest)
			}
			w = postRawWorktreeMapping(t, te, map[string]any{
				"path_prefix": root + "/invalid",
				"layout":      projectdb.WorktreeMappingLayoutPattern,
				"pattern":     "*/*",
			})
			assertStatus(t, w, http.StatusBadRequest)

			require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
				ID: "configured", Machine: "test", Agent: "claude",
				Project: "branch", Cwd: root + "/sample-app.dev/subdir",
			}))
			assertStatus(t, te.post(t, "/api/v1/settings/worktree-mappings/apply", `{"machine":"test"}`), http.StatusOK)
			session, err := te.db.GetSession(t.Context(), "configured")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, "sample_app", session.Project)
		})
	}
}

func TestWorktreeMappingsAPIApply(t *testing.T) {
	t.Parallel()
	te := setup(t)
	prefix := filepath.Join(t.TempDir(), "app.worktrees")
	_ = postWorktreeMapping(t, te, map[string]any{
		"path_prefix": prefix,
		"project":     "canonical-app",
	})
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID:      "s1",
		Machine: "test",
		Agent:   "claude",
		Project: "feature_login",
		Cwd:     filepath.Join(prefix, "feature-login"),
	}))

	events, unsubscribe := te.broadcaster.Subscribe()
	defer unsubscribe()
	w := te.post(t, "/api/v1/settings/worktree-mappings/apply", `{}`)
	assertStatus(t, w, http.StatusOK)
	var resp struct {
		Machine         string `json:"machine"`
		MatchedSessions int    `json:"matched_sessions"`
		UpdatedSessions int    `json:"updated_sessions"`
	}
	decodeInto(t, w, &resp)
	assert.Equal(t, "test", resp.Machine)
	assert.Equal(t, 1, resp.MatchedSessions)
	assert.Equal(t, 1, resp.UpdatedSessions)
	sess, err := te.db.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	assert.Equal(t, "canonical_app", sess.Project)
	select {
	case event := <-events:
		assert.Equal(t, "sessions", event.Scope)
	default:
		require.FailNow(t, "apply mappings did not publish the changed session projects")
	}

	w = te.post(t, "/api/v1/settings/worktree-mappings/apply", `{}`)
	assertStatus(t, w, http.StatusOK)
	select {
	case event := <-events:
		require.FailNowf(t, "test failed", "unchanged mapping apply published unexpected event: %q", event.Scope)
	default:
	}
}

func TestWorktreeMappingsAPIApplyWithoutStoredRules(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		rules         []worktree.Rule
		count         int
	}{
		{"no_rules", "branch", nil, 0},
		{"config_only", "app", []worktree.Rule{
			{PathPrefix: "/workspace", Layout: worktree.LayoutPattern, Pattern: "{repo}.*"},
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setup(t)
			te.db.SetConfiguredWorktreeMappings("test", tc.rules)
			require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
				ID: "session", Machine: "test", Agent: "claude",
				Project: "branch", Cwd: "/workspace/app.dev",
			}))

			w := te.get(t, "/api/v1/data/project-rules?machine=test")
			assertStatus(t, w, http.StatusOK)
			listed := decode[projectdb.ProjectRules](t, w).Rules
			require.Len(t, listed, len(tc.rules), "config rules are listed read-only")
			for _, rule := range listed {
				assert.True(t, rule.FromConfig)
				assert.Zero(t, rule.ID)
				assert.Equal(t, 1, rule.GovernedSessions)
			}

			w = te.post(t, "/api/v1/settings/worktree-mappings/apply", `{"machine":"test"}`)
			assertStatus(t, w, http.StatusOK)
			assert.Equal(t, projectdb.ApplyWorktreeProjectMappingsResult{
				MatchedSessions: tc.count, UpdatedSessions: tc.count,
			}, decode[projectdb.ApplyWorktreeProjectMappingsResult](t, w))
			session, err := te.db.GetSession(t.Context(), "session")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.project, session.Project)

			stored, err := te.db.ListAllWorktreeProjectMappings(t.Context())
			require.NoError(t, err)
			assert.Empty(t, stored)
		})
	}
}

func TestWorktreeMappingsAPIRejectsRemoteMode(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	w := te.get(t, "/api/v1/settings/worktree-mappings")
	assertStatus(t, w, http.StatusNotImplemented)

	w = te.post(t, "/api/v1/settings/worktree-mappings", `{
		"path_prefix": "/tmp/app.worktrees",
		"project": "app"
	}`)
	assertStatus(t, w, http.StatusNotImplemented)

	w = te.post(t, "/api/v1/settings/worktree-mappings/apply", `{}`)
	assertStatus(t, w, http.StatusNotImplemented)
}

func TestWorktreeMappingsAPIMalformedIDIsNotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)
	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPut,
		"/api/v1/settings/worktree-mappings/apply",
		bytes.NewReader([]byte(`{}`)),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusNotFound)
}

func TestWorktreePreviewAPIUsesFullArchiveAndBoundsSamples(t *testing.T) {
	t.Parallel()
	te := setup(t)
	for i := range 12 {
		id := "preview-" + strconv.Itoa(i)
		require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
			ID: id, Machine: "host-a.example", Agent: "codex",
			Project: "branch-" + strconv.Itoa(i),
			Cwd:     "/srv/worktrees/example/" + id,
		}), "seed preview session")
	}

	w := te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "host-a.example",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label"
	}`)
	assertStatus(t, w, http.StatusOK)
	preview := decode[projectdb.WorktreeReclassificationPreview](t, w)
	assert.Equal(t, 12, preview.MatchedSessions)
	assert.Equal(t, 12, preview.UpdatedSessions)
	assert.Equal(t, 12, preview.DistinctProjects)
	assert.Len(t, preview.ProjectSamples, 10)
	assert.Len(t, preview.SessionSamples, 10)
	assert.NotEmpty(t, preview.MappingToken)

	w = te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "host-a.example",
		"path_prefix": "",
		"project": "canonical-example"
	}`)
	assertStatus(t, w, http.StatusBadRequest)
}

func TestWorktreeReclassificationAPILocalNoSyncMode(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "no-sync-session", Machine: "test", Agent: "codex",
		Project: "branch-label", Cwd: "/srv/worktrees/example/feature",
	}))

	previewW := te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "test",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label"
	}`)
	assertStatus(t, previewW, http.StatusOK)
	preview := decode[projectdb.WorktreeReclassificationPreview](t, previewW)
	require.NotEmpty(t, preview.MappingToken)

	w := te.post(t, "/api/v1/settings/worktree-mappings/reclassify", `{
		"machine": "test",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label",
		"mapping_token": "`+preview.MappingToken+`"
	}`)
	assertStatus(t, w, http.StatusOK)
	session, err := te.db.GetSession(t.Context(), "no-sync-session")
	require.NoError(t, err)
	assert.Equal(t, "canonical_example", session.Project)
}

func TestSessionProjectAssignmentAPILocalNoSyncMode(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "temporary-session", Machine: "test", Agent: "codex",
		Project: "temporary", Cwd: "/tmp/agent-run",
	}))

	w := te.put(t,
		"/api/v1/settings/session-project-assignments/temporary-session",
		`{"project":"real-project"}`,
	)
	assertStatus(t, w, http.StatusOK)
	assignment := decode[projectdb.SessionProjectAssignment](t, w)
	assert.Equal(t, "temporary-session", assignment.SessionID)
	assert.Equal(t, "real_project", assignment.Project)

	session, err := te.db.GetSession(t.Context(), "temporary-session")
	require.NoError(t, err)
	assert.Equal(t, "real_project", session.Project)
}

func TestClearSessionProjectAssignmentAPILocalNoSyncMode(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "temporary-session", Machine: "test", Agent: "codex",
		Project: "temporary", Cwd: "/work/project/run",
	}))
	_, err := te.db.CreateWorktreeProjectMapping(t.Context(),
		db.WorktreeProjectMapping{
			Machine: "test", PathPrefix: "/work/project",
			Project: "mapped-project", Enabled: true,
		})
	require.NoError(t, err)
	w := te.put(t,
		"/api/v1/settings/session-project-assignments/temporary-session",
		`{"project":"manual-project"}`,
	)
	assertStatus(t, w, http.StatusOK)
	events, unsubscribe := te.broadcaster.Subscribe()
	defer unsubscribe()

	w = te.del(t,
		"/api/v1/settings/session-project-assignments/temporary-session")
	assertStatus(t, w, http.StatusOK)
	cleared := decode[projectdb.ClearedSessionProjectAssignment](t, w)
	assert.Equal(t, "temporary-session", cleared.SessionID)
	assert.Equal(t, "mapped_project", cleared.Project)
	session, err := te.db.GetSession(t.Context(), "temporary-session")
	require.NoError(t, err)
	assert.Equal(t, "mapped_project", session.Project)
	assert.False(t, session.ProjectAssigned)

	select {
	case event := <-events:
		assert.Equal(t, "sessions", event.Scope)
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for sessions event")
	}
}

func TestActivityProjectReclassificationAPIRejectsStaleToken(t *testing.T) {
	t.Parallel()
	te := setup(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "stale-session", Machine: "host-a.example", Agent: "codex",
		Project: "branch-label", Cwd: "/srv/worktrees/example/feature",
	}))

	previewW := te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "host-a.example",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label"
	}`)
	assertStatus(t, previewW, http.StatusOK)
	preview := decode[projectdb.WorktreeReclassificationPreview](t, previewW)
	_ = postWorktreeMapping(t, te, map[string]any{
		"machine": "host-a.example", "path_prefix": "/another/root",
		"project": "another-project",
	})

	w := te.post(t, "/api/v1/settings/worktree-mappings/reclassify", `{
		"machine": "host-a.example",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label",
		"mapping_token": "`+preview.MappingToken+`"
	}`)
	assertStatus(t, w, http.StatusConflict)

	w = te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "host-a.example",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label"
	}`)
	assertStatus(t, w, http.StatusOK)
	preview = decode[projectdb.WorktreeReclassificationPreview](t, w)
	events, unsubscribe := te.broadcaster.Subscribe()
	defer unsubscribe()
	w = te.post(t, "/api/v1/settings/worktree-mappings/reclassify", `{
		"machine": "host-a.example",
		"path_prefix": "/srv/worktrees/example",
		"project": "canonical-example",
		"original_project": "branch-label",
		"mapping_token": "`+preview.MappingToken+`"
	}`)
	assertStatus(t, w, http.StatusOK)
	var applied struct {
		Mapping db.WorktreeProjectMapping                 `json:"mapping"`
		Result  projectdb.WorktreeReclassificationPreview `json:"result"`
	}
	decodeInto(t, w, &applied)
	assert.Equal(t, "canonical_example", applied.Mapping.Project)
	assert.Equal(t, 1, applied.Result.UpdatedSessions)
	session, err := te.db.GetSession(t.Context(), "stale-session")
	require.NoError(t, err)
	assert.Equal(t, "canonical_example", session.Project)
	select {
	case event := <-events:
		assert.Equal(t, "sessions", event.Scope)
	default:
		require.FailNow(t, "reclassification did not publish the changed session projects")
	}
}

func TestWorktreePreviewAndReclassificationAPIsRejectRemoteMode(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	w := te.post(t, "/api/v1/settings/worktree-mappings/preview", `{
		"machine": "host-a.example", "path_prefix": "/srv/example",
		"project": "example"
	}`)
	assertStatus(t, w, http.StatusNotImplemented)
	w = te.post(t, "/api/v1/settings/worktree-mappings/reclassify", `{
		"machine": "host-a.example", "path_prefix": "/srv/example",
		"project": "example", "mapping_token": "token"
	}`)
	assertStatus(t, w, http.StatusNotImplemented)
}

func postWorktreeMapping(
	t *testing.T,
	te *testEnv,
	body map[string]any,
) db.WorktreeProjectMapping {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	w := te.post(
		t,
		"/api/v1/settings/worktree-mappings",
		string(data),
	)
	assertStatus(t, w, http.StatusCreated)
	return decode[db.WorktreeProjectMapping](t, w)
}

func putWorktreeMapping(
	t *testing.T,
	te *testEnv,
	id int64,
	body map[string]any,
) db.WorktreeProjectMapping {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPut,
		"/api/v1/settings/worktree-mappings/"+
			strconv.FormatInt(id, 10),
		bytes.NewReader(data),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusOK)
	return decode[db.WorktreeProjectMapping](t, w)
}

func postRawWorktreeMapping(
	t *testing.T,
	te *testEnv,
	body map[string]any,
) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	return te.post(t, "/api/v1/settings/worktree-mappings", string(data))
}

func decodeInto(
	t *testing.T,
	w *httptest.ResponseRecorder,
	target any,
) {
	t.Helper()
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), target),
		"decoding JSON; body: %s", w.Body.String())
}
