package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/ingest"
)

type groupedCallFixture struct {
	ID        string `json:"id"`
	Session   string `json:"session"`
	Ordinal   int    `json:"ordinal"`
	CallIndex int    `json:"call_index"`
	Tool      string `json:"tool"`
	Status    string `json:"status"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp"`
}

type groupedCallLocation struct {
	SessionID      string `json:"session_id"`
	MessageOrdinal int    `json:"message_ordinal"`
	CallIndex      int    `json:"call_index"`
}

func TestFrictionGroupsCommandPartition(t *testing.T) {
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	var fixture struct {
		Calls          []groupedCallFixture `json:"calls"`
		ExpectedGroups []struct {
			Name            string   `json:"name"`
			Members         []string `json:"members"`
			OccurrenceCount int      `json:"occurrence_count"`
			SessionCount    int      `json:"session_count"`
			NoSharedKey     bool     `json:"no_shared_key"`
		} `json:"expected_groups"`
		Excluded []string `json:"excluded"`
	}
	data, err := os.ReadFile(filepath.Join("testdata", "friction", "error_groups.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &fixture))
	labels := make(map[groupedCallLocation]string)
	for _, call := range fixture.Calls {
		labels[groupedCallLocation{call.Session, call.Ordinal, call.CallIndex}] = call.ID
	}

	var report string
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			dataDir := testDataDir(t)
			archive := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			calls := slices.Clone(fixture.Calls)
			if order == "reverse" {
				slices.Reverse(calls)
			}
			seedGroupedCalls(t, archive, calls)

			// Partition the stored error findings by key; a keyless call
			// stands alone.
			members := make(map[string][]string)
			bucketOf := make(map[string]string)
			for _, session := range []string{"claude:a", "claude:b", "claude:c"} {
				findings, err := archive.SessionFrictionFindings(t.Context(), session)
				require.NoError(t, err)
				for _, f := range findings {
					if f.Kind != "error" {
						continue
					}
					loc := groupedCallLocation{f.SessionID, *f.MessageOrdinal, *f.CallIndex}
					id := labels[loc]
					require.NotEmpty(t, id, "unexpected coordinate %+v", loc)
					bucket := "call:" + id
					if f.ErrorGroupKey != nil {
						bucket = *f.ErrorGroupKey
					}
					require.NotContains(t, bucketOf, id)
					bucketOf[id] = bucket
					members[bucket] = append(members[bucket], id)
				}
			}
			for _, excluded := range fixture.Excluded {
				assert.NotContains(t, bucketOf, excluded)
			}
			require.Len(t, bucketOf, len(fixture.Calls)-len(fixture.Excluded))

			ts := localServerProxy(t, archive, dataDir)
			out := runFrictionGroupsJSON(t, "--server", ts.URL)
			var got []db.FrictionErrorGroup
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			require.Len(t, got, len(fixture.ExpectedGroups))
			require.Len(t, members, len(fixture.ExpectedGroups))
			for _, want := range fixture.ExpectedGroups {
				bucket := bucketOf[want.Members[0]]
				assert.ElementsMatch(t, want.Members, members[bucket], want.Name)
				assert.Equal(t, want.NoSharedKey, !strings.HasPrefix(bucket, "fg1:"), want.Name)
				i := slices.IndexFunc(got, func(g db.FrictionErrorGroup) bool {
					return slices.Contains(want.Members, labels[groupedCallLocation{g.SessionID, g.MessageOrdinal, g.CallIndex}])
				})
				require.GreaterOrEqual(t, i, 0, "missing group: %s", want.Name)
				assert.Equal(t, want.OccurrenceCount, got[i].OccurrenceCount, want.Name)
				assert.Equal(t, want.SessionCount, got[i].SessionCount, want.Name)
			}
			if order == "forward" {
				report = out
			} else {
				assert.Equal(t, report, out)
			}
		})
	}
}

func TestFrictionGroupsCommandLimitAndScope(t *testing.T) {
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	dataDir := testDataDir(t)
	archive := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	const body = "linker rejected the object file"
	calls := []groupedCallFixture{
		{Session: "second", Ordinal: 1, Tool: "Bash", Status: "errored", Text: body, Timestamp: "2026-01-01T00:00:00Z"},
		{Session: "second", Ordinal: 2, Tool: "Bash", Status: "errored", Text: body, Timestamp: "2026-01-01T00:00:00.5Z"},
		{Session: "first", Ordinal: 0, Tool: "Bash", Status: "errored", Text: "different error"},
		{Session: "trash", Ordinal: 0, Tool: "Bash", Status: "errored", Text: body},
	}
	for i := range 3 {
		calls = append(calls, groupedCallFixture{Session: "first", Ordinal: i + 1, Tool: "Bash", Status: "errored", Text: body})
	}
	seedGroupedCalls(t, archive, calls)
	require.NoError(t, archive.SoftDeleteSession(t.Context(), "trash"))

	ts := localServerProxy(t, archive, dataDir)
	var got []db.FrictionErrorGroup
	require.NoError(t, json.Unmarshal([]byte(runFrictionGroupsJSON(t, "--server", ts.URL, "--limit", "1")), &got))
	require.Len(t, got, 1)
	assert.Equal(t, 5, got[0].OccurrenceCount)
	assert.Equal(t, 2, got[0].SessionCount)
	assert.Equal(t, "second", got[0].SessionID)
	assert.Equal(t, 2, got[0].MessageOrdinal, "fractional time sorts after the whole second")

	got = nil
	require.NoError(t, json.Unmarshal([]byte(runFrictionGroupsJSON(t, "--server", ts.URL, "--session", "first", "--limit", "1")), &got))
	require.Len(t, got, 1)
	assert.Equal(t, 3, got[0].OccurrenceCount)
	assert.Equal(t, 1, got[0].SessionCount)
}

func TestFrictionGroupsCommandServer(t *testing.T) {
	dataDir := testDataDir(t)
	archive := dbtest.OpenTestDB(t)
	seedGroupedCalls(t, archive, []groupedCallFixture{
		{Session: "claude:one", Ordinal: 1, Tool: "Bash", Status: "errored", Text: "linker rejected an object"},
		{Session: "claude:one", Ordinal: 2, Tool: "Bash", Status: "errored", Text: "linker rejected an object", Timestamp: "2026-01-01T00:00:00Z"},
		{Session: "claude:one", Ordinal: 3, Tool: "Bash", Status: "errored", Text: "file not found"},
		{Session: "claude:two", Ordinal: 1, Tool: "Bash", Status: "errored", Text: "linker rejected an object"},
	})
	ts := localServerProxy(t, archive, dataDir)
	out := runFrictionGroupsJSON(t, "--server", ts.URL, "--session", "claude:one", "--limit", "1")
	var got []db.FrictionErrorGroup
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got, 1)
	assert.Equal(t, 2, got[0].OccurrenceCount)
	assert.Equal(t, 1, got[0].SessionCount)
	assert.Equal(t, "claude:one", got[0].SessionID)
	assert.Equal(t, "Bash", got[0].ToolName)
	assert.Equal(t, 2, got[0].MessageOrdinal)
	assert.NotEmpty(t, got[0].GroupKey)
	require.NotNil(t, got[0].OccurredAt)
	assert.Equal(t, "2026-01-01T00:00:00Z", got[0].OccurredAt.Format(time.RFC3339))
	assert.Equal(t, "[]", strings.TrimSpace(runFrictionGroupsJSON(t, "--server", ts.URL, "--session", "missing")))
}

func TestFrictionGroupsCommandOldServer(t *testing.T) {
	testDataDir(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/version", r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api_version":63,"data_version":1,"friction_readable":true}`)
	}))
	t.Cleanup(ts.Close)
	_, _, err := runInsightCommand(t, "friction", "groups", "--server", ts.URL)
	require.ErrorContains(t, err, "server API version 63 does not support friction error groups")
}

func TestFrictionGroupsCommandPostgresTargets(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		name := "replica"
		if hosted {
			name = "hosted"
		}
		t.Run(name, func(t *testing.T) {
			dataDir := testDataDir(t)
			p := "[pg.primary]\nurl = 'postgres://localhost/test'\n"
			if hosted {
				p += "raw_tenant = 'test-tenant'\n"
			}
			writeTestConfig(t, dataDir, p)
			stub := stubPGReadStore(t, dbtest.OpenTestDB(t))
			out, _, err := runInsightCommand(t, "friction", "groups", "--pg", "--json")
			if hosted {
				require.ErrorContains(t, err, "friction groups does not support hosted PostgreSQL tenants")
				assert.False(t, stub.Opened)
				return
			}
			require.NoError(t, err)
			assert.True(t, stub.CleanupCalled)
			assert.Equal(t, "[]", strings.TrimSpace(out))
		})
	}
}

func runFrictionGroupsJSON(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := runInsightCommand(t, append([]string{"friction", "groups", "--json"}, args...)...)
	require.NoError(t, err, stderr)
	return stdout
}

func seedGroupedCalls(t *testing.T, archive *db.DB, calls []groupedCallFixture) {
	t.Helper()
	ctx := t.Context()
	bySession := make(map[string][]db.Message)
	for _, call := range calls {
		msgs := bySession[call.Session]
		i := slices.IndexFunc(msgs, func(m db.Message) bool { return m.Ordinal == call.Ordinal })
		if i < 0 {
			i = len(msgs)
			msgs = append(msgs, db.Message{SessionID: call.Session, Role: "assistant", Ordinal: call.Ordinal, Timestamp: call.Timestamp})
		}
		for len(msgs[i].ToolCalls) <= call.CallIndex {
			msgs[i].ToolCalls = append(msgs[i].ToolCalls, db.ToolCall{})
		}
		msgs[i].ToolCalls[call.CallIndex] = db.ToolCall{
			CallIndex: call.CallIndex, ToolName: call.Tool, ResultContent: call.Text,
			ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: call.Status, Content: call.Text}},
		}
		bySession[call.Session] = msgs
	}
	for id, msgs := range bySession {
		s := db.Session{ID: id, Agent: "claude", Project: "test", MessageCount: len(msgs)}
		require.NoError(t, archive.UpsertSession(ctx, s))
		require.NoError(t, archive.InsertMessages(ctx, msgs))
		stored, fits, err := archive.GetFrictionMessages(ctx, id)
		require.NoError(t, err)
		require.True(t, fits)
		u, err := ingest.ComputeSessionFriction(s, stored, nil, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.NoError(t, archive.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &u}))
	}
}
