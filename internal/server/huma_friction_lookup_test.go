package server_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestFrictionLookupRoute(t *testing.T) {
	te := setup(t)
	dbtest.SeedFrictionError(t, te.db)
	for _, tc := range []struct {
		name, body string
		match      bool
		status     int
	}{
		{"multiline", `{"text":"main.ts:8:9: error TS2322: another message\nmore details","tool":"Bash","limit":1}`, true, http.StatusOK},
		{"no match", `{"text":"TS2322","tool":"Edit"}`, false, http.StatusOK},
		{"missing text", `{}`, false, http.StatusBadRequest},
		{"truecolor only", `{"text":"\u001b[38:2::1:2:3m"}`, false, http.StatusBadRequest},
		{"color only", `{"text":"\u001b[31m\u001b[0m"}`, false, http.StatusBadRequest},
		{"blank", `{"text":" \n "}`, false, http.StatusBadRequest},
		{"large limit", `{"text":"TS2322","limit":101}`, false, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := te.post(t, "/api/v1/friction/lookup", tc.body)
			assertStatus(t, w, tc.status)
			if tc.status != http.StatusOK {
				return
			}
			var out db.FrictionLookupResult
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			require.NotNil(t, out.Patterns)
			require.NotNil(t, out.Occurrences)
			if !tc.match {
				assert.Empty(t, out.Patterns)
				assert.Empty(t, out.Occurrences)
				return
			}
			require.Len(t, out.Patterns, 1)
			require.Len(t, out.Occurrences, 1)
			assert.Equal(t, 1, out.Patterns[0].SessionCount)
			assert.Equal(t, 1, out.Patterns[0].OccurrenceCount)
			assert.Equal(t, "claude:compiler-error", out.Occurrences[0].SessionID)
			assert.Equal(t, 1, out.Occurrences[0].FailingOrdinal)
			assert.Equal(t, new(0), out.Occurrences[0].CallIndex)
		})
	}
}
