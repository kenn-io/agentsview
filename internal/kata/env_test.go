package kata

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/environ"
)

func TestClientReadsTokenFromItsEnvironment(t *testing.T) {
	t.Setenv("KATA_ENV_TEST_TOKEN", "process-token")
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	cfg := Config{
		Enabled: true, Hub: true, Endpoint: server.URL, TokenEnv: "KATA_ENV_TEST_TOKEN", TokenRequired: true,
		Project: "p", Actor: "a", Timeout: 10 * time.Second,
		Env: environ.Of(map[string]string{"KATA_ENV_TEST_TOKEN": "injected-token"}),
	}
	Probe(t.Context(), cfg)
	require.NotEmpty(t, got)
	for _, header := range got {
		assert.Equal(t, "Bearer injected-token", header)
	}
}
