package server_test

import (
	"encoding/json/jsontext"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

// aliasSessionConfig configures two gateway keys and their group, the way an
// operator maps a gateway's model key to the model it selects.
func aliasSessionConfig(c *config.Config) {
	c.ModelAliases = map[string]string{
		"m-00000000a1": "vendor/group",
		"m-00000000a2": "vendor/group",
	}
}

// The transcript API keeps the model a source reported. The CLI and MCP read
// it over --server, and the Resume command passes it to --model, so a group
// name there would differ from local reads and could name no real model.
func TestSessionTranscriptKeepsReportedModels(t *testing.T) {
	t.Parallel()
	te := setup(t, aliasSessionConfig)
	te.seedSession(t, "alias-transcript", "alpha", 2,
		func(s *db.Session) { s.Agent = "claude" })
	te.seedMessages(t, "alias-transcript", 2,
		func(i int, m *db.Message) {
			m.Role = "assistant"
			m.Model = "m-00000000a1"
			if i == 1 {
				m.Model = "m-00000000a2"
			}
		})

	w := te.get(t, "/api/v1/sessions/alias-transcript/messages")
	assertStatus(t, w, http.StatusOK)
	list := decode[struct {
		Messages []db.Message `json:"messages"`
	}](t, w)

	require.Len(t, list.Messages, 2)
	assert.Equal(t, "m-00000000a1", list.Messages[0].Model)
	assert.Equal(t, "m-00000000a2", list.Messages[1].Model)
}

// Session usage keeps reported model names and sends the alias map, so the
// web UI can show group names while API callers still see what was recorded.
func TestSessionUsageSendsModelAliases(t *testing.T) {
	t.Parallel()
	te := setup(t, aliasSessionConfig)
	te.seedSession(t, "alias-usage", "alpha", 2,
		func(s *db.Session) { s.Agent = "claude" })
	te.seedMessages(t, "alias-usage", 2,
		func(i int, m *db.Message) {
			if i != 1 {
				return
			}
			m.Role = "assistant"
			m.Model = "m-00000000a1"
			m.TokenUsage = jsontext.Value(
				`{"input_tokens":1000,"output_tokens":500}`,
			)
		})

	w := te.get(t, "/api/v1/sessions/alias-usage/usage?breakdown=true")
	assertStatus(t, w, http.StatusOK)
	usage := decode[struct {
		Models    []string `json:"models"`
		Breakdown []struct {
			Model string `json:"model"`
		} `json:"breakdown"`
		ModelAliases map[string]string `json:"model_aliases"`
	}](t, w)

	assert.Equal(t, []string{"m-00000000a1"}, usage.Models)
	require.Len(t, usage.Breakdown, 1)
	assert.Equal(t, "m-00000000a1", usage.Breakdown[0].Model)
	assert.Equal(t, map[string]string{
		"m-00000000a1": "vendor/group",
		"m-00000000a2": "vendor/group",
	}, usage.ModelAliases)
}
