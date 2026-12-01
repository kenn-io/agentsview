package server_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/sync"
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

type statusFailure struct {
	status      int
	sessionID   string
	text        string
	fingerprint string
}

func TestFrictionLookupRouteSeparatesHTTPStatuses(t *testing.T) {
	te := setup(t)
	failures := seedStatusFailures(t, te, false)
	for _, failure := range failures {
		t.Run(fmt.Sprint(failure.status), func(t *testing.T) {
			assertStatusFailureLookup(t, te, failure, failure.text)
		})
	}
}

// Both statuses shared this persisted key under friction-v8.
const oldStatusErrorKey = "ek1:1fa2165d9c51dd1294f433cf35291b5070f673fb5a07b5a8ca9edfc8a6d08947:" +
	"d1e9567da9a8a4b0c43da0791da1d2594cf5d7b78547fea132d06bccc1b06091"

func TestFrictionLookupBackfillsCollidingHTTPStatuses(t *testing.T) {
	te := setup(t)
	ctx := t.Context()
	failures := seedStatusFailures(t, te, true)
	// A completed pass under the old rules must not prevent a new pass.
	require.NoError(t, te.db.MarkFrictionBackfill(ctx, "completed", 2, 2, ""))
	before := queryFrictionLookup(t, te, oldStatusErrorKey)
	require.Len(t, before.Patterns, 1)
	assert.Equal(t, 2, before.Patterns[0].OccurrenceCount)
	assert.Equal(t, 2, before.Patterns[0].SessionCount)
	require.Len(t, before.Occurrences, 2)
	assert.ElementsMatch(t, []string{failures[0].sessionID, failures[1].sessionID},
		[]string{before.Occurrences[0].SessionID, before.Occurrences[1].SessionID})

	// No original source files exist; the normal backfill reads SQLite.
	engine := sync.NewEngine(ctx, te.db, sync.EngineConfig{FrictionEnabled: true})
	t.Cleanup(engine.Close)
	processed, err := engine.BackfillFriction(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, processed)
	assert.Empty(t, queryFrictionLookup(t, te, oldStatusErrorKey).Patterns)

	var after []db.FrictionLookupResult
	for _, failure := range failures {
		got := assertStatusFailureLookup(t, te, failure, failure.text)
		assert.Equal(t, got, queryFrictionLookup(t, te, got.Patterns[0].ErrorKey))
		assert.Equal(t, got, queryFrictionLookup(t, te, failure.fingerprint), "saved fl1 still finds its failure")
		after = append(after, got)
	}
	assert.NotEqual(t, after[0].Patterns[0].ErrorKey, after[1].Patterns[0].ErrorKey)

	processed, err = engine.BackfillFriction(ctx)
	require.NoError(t, err)
	assert.Zero(t, processed)
	for i, failure := range failures {
		assert.Equal(t, after[i], queryFrictionLookup(t, te, failure.text), "repeated backfill preserves counts and references")
	}
}

func seedStatusFailures(t *testing.T, te *testEnv, legacy bool) []statusFailure {
	t.Helper()
	ctx := t.Context()
	var failures []statusFailure
	for _, tc := range []struct {
		status      int
		fingerprint string
	}{
		{401, "fl1:edbc56f10b6abdf8c364552f4a351b88ee3af1000ad349ae1a67bf3e13ff7c53"},
		{503, "fl1:3bf40b946c6f8d722665988f873334fba60886c046a3ba96f021986c8d410aa3"},
	} {
		status := tc.status
		id := fmt.Sprintf("claude:status-%d", status)
		text := fmt.Sprintf("request failed (status:%d)", status)
		session := db.Session{ID: id, Agent: "claude", Project: "sample", Machine: "local"}
		messages := []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "Run the request"},
			{SessionID: id, Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ResultContent: text,
				ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: text}},
			}}},
		}
		require.NoError(t, te.db.UpsertSession(ctx, session))
		require.NoError(t, te.db.ReplaceSessionMessages(ctx, id, messages))
		update, err := ingest.ComputeSessionFriction(session, messages, nil, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.Len(t, update.Findings, 1)
		finding := &update.Findings[0]
		require.Equal(t, text, finding.Text)
		if legacy {
			const oldRules = "friction-v8"
			finding.ErrorKey = oldStatusErrorKey
			finding.Fingerprint = tc.fingerprint
			finding.RulesVersion = oldRules
			update.RulesVersion = oldRules
			update.Hash = db.FrictionHash(update.Findings, oldRules)
		}
		require.NoError(t, te.db.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &update}))
		failures = append(failures, statusFailure{status, id, text, tc.fingerprint})
	}
	return failures
}

func queryFrictionLookup(t *testing.T, te *testEnv, text string) db.FrictionLookupResult {
	t.Helper()
	body, err := json.Marshal(db.FrictionLookupQuery{Text: text})
	require.NoError(t, err)
	w := te.post(t, "/api/v1/friction/lookup", string(body))
	assertStatus(t, w, http.StatusOK)
	var out db.FrictionLookupResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

func assertStatusFailureLookup(t *testing.T, te *testEnv, failure statusFailure, query string) db.FrictionLookupResult {
	t.Helper()
	out := queryFrictionLookup(t, te, query)
	require.Len(t, out.Patterns, 1)
	assert.Equal(t, 1, out.Patterns[0].SessionCount)
	assert.Equal(t, 1, out.Patterns[0].OccurrenceCount)
	assert.Equal(t, failure.fingerprint, out.Patterns[0].Fingerprint)
	require.Len(t, out.Occurrences, 1, "must reference only the matching failure")
	assert.Equal(t, failure.sessionID, out.Occurrences[0].SessionID)
	assert.Equal(t, 1, out.Occurrences[0].FailingOrdinal)
	assert.Equal(t, new(0), out.Occurrences[0].CallIndex)
	return out
}
