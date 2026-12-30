package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/promo"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestDesktopBetaNoticeClaim(t *testing.T) {
	testutil.IsolateUserConfigDir(t)
	claim := func(t *testing.T, dir string, disabled bool) *httptest.ResponseRecorder {
		t.Helper()
		srv := server.New(config.Config{
			Host: "127.0.0.1", Port: 8080, DataDir: dir, DisablePromo: disabled,
		}, dbtest.OpenTestDB(t), nil)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://127.0.0.1:8080/api/v1/desktop-beta-notice/claim", nil)
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	dir := t.TempDir()
	assert.Equal(t, http.StatusNoContent, claim(t, dir, true).Code, "opted out")
	first := claim(t, dir, false)
	assert.Equal(t, http.StatusOK, first.Code)
	assert.JSONEq(t, `{"text":"`+promo.Text+`","url":"`+promo.URL+`"}`, first.Body.String())
	assert.Equal(t, http.StatusNoContent, claim(t, dir, false).Code, "already seen after a restart")
}
