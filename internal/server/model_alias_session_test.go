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

// aliasSessionModels configures a gateway key and its group, the way an
// operator maps a Freebuff Desktop model hash to the model it selects.
func aliasSessionConfig(c *config.Config) {
	c.ModelAliases = map[string]string{
		"m-00000000a1": "vendor/group",
		"m-00000000a2": "vendor/group",
	}
}

func TestSessionTranscriptShowsModelAliases(t *testing.T) {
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
	for _, message := range list.Messages {
		assert.Equal(t, "vendor/group", message.Model,
			"message %d must name its model group", message.Ordinal)
	}
}

func TestSessionUsageShowsModelAliases(t *testing.T) {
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
	}](t, w)

	assert.Equal(t, []string{"vendor/group"}, usage.Models)
	require.Len(t, usage.Breakdown, 1)
	assert.Equal(t, "vendor/group", usage.Breakdown[0].Model)
}
