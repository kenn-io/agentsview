package server_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestPinMessageOpenAPIParameter(test *testing.T) {
	test.Parallel()
	env := setup(test)
	response := env.get(test, "/api/openapi.json")
	require.Equal(test, http.StatusOK, response.Code)
	type operation struct {
		Parameters []struct {
			Name        string `json:"name"`
			In          string `json:"in"`
			Description string `json:"description"`
		} `json:"parameters"`
	}
	spec := decode[struct {
		Paths map[string]map[string]operation `json:"paths"`
	}](test, response)
	operations := spec.Paths["/api/v1/sessions/{id}/messages/{messageId}/pin"]
	for _, method := range []string{"post", "delete"} {
		test.Run(method, func(test *testing.T) {
			for _, param := range operations[method].Parameters {
				if param.In == "path" && param.Name == "messageId" {
					assert.Equal(test, "Message ID, from the message's id field", param.Description)
					return
				}
			}
			require.Fail(test, "missing messageId path parameter")
		})
	}
}

func TestPinMessageByID(test *testing.T) {
	test.Parallel()
	env := setup(test)
	env.seedSession(test, "sample", "project", 2)
	env.seedMessages(test, "sample", 2)
	response := env.get(test, "/api/v1/sessions/sample/messages")
	require.Equal(test, http.StatusOK, response.Code)
	messages := decode[messageListResponse](test, response).Messages
	require.Len(test, messages, 2)
	first, second := messages[0], messages[1]
	require.NotEqualValues(test, second.ID, second.Ordinal)
	require.EqualValues(test, first.ID, second.Ordinal)

	path := func(id int64) string {
		return fmt.Sprintf("/api/v1/sessions/sample/messages/%d/pin", id)
	}
	pinned := func() []db.PinnedMessage {
		test.Helper()
		response := env.get(test, "/api/v1/pins")
		require.Equal(test, http.StatusOK, response.Code)
		return decode[struct {
			Pins []db.PinnedMessage `json:"pins"`
		}](test, response).Pins
	}
	require.Equal(test, http.StatusCreated, env.post(test, path(second.ID), `{"note":"keep second"}`).Code)
	pins := pinned()
	require.Len(test, pins, 1)
	assert.Equal(test, second.ID, pins[0].MessageID)
	assert.Equal(test, second.Ordinal, pins[0].Ordinal)
	require.NotEqual(test, pins[0].ID, second.ID)

	require.Equal(test, http.StatusCreated, env.post(test, path(first.ID), `{}`).Code)
	require.Len(test, pinned(), 2)
	require.Equal(test, http.StatusNoContent, env.del(test, path(second.ID)).Code)
	pins = pinned()
	require.Len(test, pins, 1)
	assert.Equal(test, first.ID, pins[0].MessageID)
}

// pinSessionMessage pins the first message of a session via the DB
// directly and returns the message ID used.
func pinSessionMessage(t *testing.T, te *testEnv, sessionID string) {
	t.Helper()

	msgs, err := te.db.GetMessages(t.Context(), sessionID, 0, 1, true)
	require.NoError(t, err, "pinSessionMessage: GetMessages for session %s", sessionID)
	require.NotEmpty(t, msgs, "pinSessionMessage: no messages in session %s", sessionID)
	id, err := te.db.PinMessage(t.Context(), sessionID, msgs[0].ID, nil)
	require.NoError(t, err, "pinSessionMessage: PinMessage for session %s", sessionID)
	require.NotZero(t, id, "pinSessionMessage: PinMessage returned 0 id for session %s", sessionID)
}

func TestHandleListPins_ProjectFilter(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "a1", "alpha", 2)
	te.seedSession(t, "a2", "alpha", 2)
	te.seedSession(t, "b1", "beta", 2)
	te.seedMessages(t, "a1", 2)
	te.seedMessages(t, "a2", 2)
	te.seedMessages(t, "b1", 2)
	pinSessionMessage(t, te, "a1")
	pinSessionMessage(t, te, "a2")
	pinSessionMessage(t, te, "b1")

	tests := []struct {
		query     string
		wantCount int
	}{
		{"?project=alpha", 2},
		{"?project=beta", 1},
		{"?project=unknown", 0},
		{"", 3},
	}
	for _, tc := range tests {
		t.Run("query="+tc.query, func(t *testing.T) {
			w := te.get(t, "/api/v1/pins"+tc.query)
			require.Equal(t, http.StatusOK, w.Code, "GET /api/v1/pins%s", tc.query)
			var resp struct {
				Pins []db.PinnedMessage `json:"pins"`
			}
			require.NoError(t, json.UnmarshalRead(w.Body, &resp))
			assert.Len(t, resp.Pins, tc.wantCount, "query %q", tc.query)
		})
	}
}
