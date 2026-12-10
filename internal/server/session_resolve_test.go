package server_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/t3code/t3test"
)

func TestResolveSessionIDsEndpoint(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "older-partial-match", "alpha", 2)
	te.seedSession(t, "newer-other-session", "alpha", 2)

	w := te.get(t, "/api/v1/session-ids/resolve?partial=partial&limit=10")

	assertStatus(t, w, http.StatusOK)
	resp := decode[struct {
		IDs []string `json:"ids"`
	}](t, w)
	assert.Equal(t, []string{"older-partial-match"}, resp.IDs)
}

func TestResolveSessionIDsEndpointRawSuffix(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "host~uuid", "host", 1)
	te.seedSession(t, "host~uuid-fork", "fork", 1)

	w := te.get(t, "/api/v1/session-ids/resolve?partial=uuid&raw_suffix=true&limit=2")
	assertStatus(t, w, http.StatusOK)
	raw := decode[struct {
		IDs       []string `json:"ids"`
		RawSuffix bool     `json:"raw_suffix"`
	}](t, w)
	require.Equal(t, []string{"host~uuid"}, raw.IDs)
	assert.True(t, raw.RawSuffix)

	w = te.get(t, "/api/v1/session-ids/resolve?partial=uuid&limit=2")
	assertStatus(t, w, http.StatusOK)
	partial := decode[struct {
		IDs       []string `json:"ids"`
		RawSuffix bool     `json:"raw_suffix"`
	}](t, w)
	assert.ElementsMatch(t, []string{"host~uuid", "host~uuid-fork"}, partial.IDs)
	assert.False(t, partial.RawSuffix)
	t.Logf("head: raw_response=%+v partial_response=%+v", raw, partial)
}

func TestResolveSessionIDsEndpointTrashedExact(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "abc", "project", 1)
	te.seedSession(t, "codex:abc", "project", 1)
	require.NoError(t, te.db.SoftDeleteSession(t.Context(), "abc"))
	w := te.get(t, "/api/v1/session-ids/resolve?partial=abc&raw_suffix=true")
	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"ids":[],"raw_suffix":true,"trashed":true}`, w.Body.String())
	w = te.get(t, "/api/v1/session-ids/resolve?partial=missing&raw_suffix=true")
	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"ids":[],"raw_suffix":true,"trashed":false}`, w.Body.String())
}

func TestResolveSessionIDsEndpointT3Link(t *testing.T) {
	const (
		thread = "04d9fffc-1111-4222-8333-444455556666"
		native = "ed025b1d-aaaa-4bbb-8ccc-ddddeeeeffff"
	)
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", home)
	t3test.Write(t, home,
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native})
	te := setup(t)
	te.seedSession(t, "antigravity-cli:"+native, "alpha", 1)

	for input, want := range map[string][]string{
		"https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/" + thread: {"antigravity-cli:" + native},
		"unknown-thread": {},
	} {
		rec := te.get(t, "/api/v1/session-ids/resolve?raw_suffix=true&limit=2&partial="+url.QueryEscape(input))
		assertStatus(t, rec, http.StatusOK)
		resp := decode[struct {
			IDs []string `json:"ids"`
		}](t, rec)
		assert.Equal(t, want, resp.IDs, input)
	}
}

func TestSessionsRouteServesEncodedT3Link(t *testing.T) {
	te := setup(t)
	link := "https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/04d9fffc-1111-4222-8333-444455556666"
	plain := te.get(t, "/sessions/04d9fffc-1111-4222-8333-444455556666")
	assertStatus(t, plain, http.StatusOK)
	w := te.get(t, "/sessions/"+url.PathEscape(link))
	assertStatus(t, w, http.StatusOK)
	assert.Empty(t, w.Header().Get("Location"))
	assert.Equal(t, plain.Body.String(), w.Body.String())
}
