package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
			archive := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
			calls := slices.Clone(fixture.Calls)
			if order == "reverse" {
				slices.Reverse(calls)
			}
			seedGroupedCalls(t, archive, calls)
			out := runFrictionGroupsJSON(t)
			var got db.FrictionErrorGroupReport
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.Zero(t, got.PendingSessions)
			require.Len(t, got.Groups, len(fixture.ExpectedGroups))
			groupByMember := make(map[string]int)
			members := make([][]string, len(got.Groups))
			for i, group := range got.Groups {
				require.NotEmpty(t, group.References)
				for _, ref := range group.References {
					id := labels[groupedCallLocation{ref.SessionID, ref.MessageOrdinal, ref.CallIndex}]
					require.NotEmpty(t, id, "unexpected coordinate %+v", ref)
					require.NotContains(t, groupByMember, id, "duplicate coordinate %+v", ref)
					groupByMember[id] = i
					members[i] = append(members[i], id)
				}
			}
			require.Len(t, groupByMember, len(fixture.Calls)-len(fixture.Excluded))
			for _, excluded := range fixture.Excluded {
				assert.NotContains(t, groupByMember, excluded)
			}
			for _, want := range fixture.ExpectedGroups {
				i, ok := groupByMember[want.Members[0]]
				require.True(t, ok, "missing group: %s", want.Name)
				group := got.Groups[i]
				assert.ElementsMatch(t, want.Members, members[i], want.Name)
				assert.Equal(t, want.OccurrenceCount, group.OccurrenceCount, want.Name)
				assert.Equal(t, want.SessionCount, group.SessionCount, want.Name)
				assert.Equal(t, want.NoSharedKey, group.GroupKey == "", want.Name)
			}
			if order == "forward" {
				report = out
			} else {
				assert.Equal(t, report, out)
			}
		})
	}
}

func TestFrictionGroupsCommandLimitsAndCoverage(t *testing.T) {
	archive := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
	const body = "linker rejected the object file"
	calls := []groupedCallFixture{
		{Session: "second", Ordinal: 1, Tool: "Bash", Status: "errored", Text: body, Timestamp: "2026-01-01T00:00:00Z"},
		{Session: "second", Ordinal: 2, Tool: "Bash", Status: "errored", Text: body, Timestamp: "2026-01-01T00:00:00.5Z"},
		{Session: "first", Ordinal: 0, Tool: "Bash", Status: "errored", Text: "different error"},
		{Session: "trash", Ordinal: 0, Tool: "Bash", Status: "errored", Text: body},
	}
	for i := range 110 {
		calls = append(calls, groupedCallFixture{Session: "first", Ordinal: i + 1, Tool: "Bash", Status: "errored", Text: body})
	}
	seedGroupedCalls(t, archive, calls)
	ctx := t.Context()
	require.NoError(t, archive.SoftDeleteSession(ctx, "trash"))
	require.NoError(t, archive.UpsertSession(ctx, db.Session{ID: "pending", Agent: "claude"}))
	require.NoError(t, archive.UpsertSession(ctx, db.Session{ID: "skipped", Agent: "claude"}))
	skipped := db.SkippedFriction()
	require.NoError(t, archive.UpdateSessionSignals(ctx, "skipped", db.SessionSignalUpdate{Friction: &skipped}))

	var got db.FrictionErrorGroupReport
	require.NoError(t, json.Unmarshal([]byte(runFrictionGroupsJSON(t, "--limit", "1")), &got))
	assert.Equal(t, 1, got.PendingSessions)
	assert.Equal(t, 1, got.SkippedSessions)
	require.Len(t, got.Groups, 1)
	group := got.Groups[0]
	assert.Equal(t, 112, group.OccurrenceCount)
	assert.Equal(t, 2, group.SessionCount)
	require.Len(t, group.References, 100)
	assert.Equal(t, "second", group.References[0].SessionID)
	assert.Equal(t, 2, group.References[0].MessageOrdinal, "fractional time sorts after the whole second")
	assert.Equal(t, 1, group.References[1].MessageOrdinal)
	for _, ref := range group.References {
		messages, err := archive.GetMessages(ctx, ref.SessionID, ref.MessageOrdinal, 1, true)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, ref.MessageOrdinal, messages[0].Ordinal)
		require.Len(t, messages[0].ToolCalls, 1)
		assert.Equal(t, body, messages[0].ToolCalls[ref.CallIndex].ResultContent)
	}

	got = db.FrictionErrorGroupReport{}
	require.NoError(t, json.Unmarshal([]byte(runFrictionGroupsJSON(t, "--session", "first", "--limit", "1")), &got))
	assert.Zero(t, got.PendingSessions)
	assert.Zero(t, got.SkippedSessions)
	require.Len(t, got.Groups, 1)
	assert.Equal(t, 110, got.Groups[0].OccurrenceCount)
	assert.Equal(t, 1, got.Groups[0].SessionCount)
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
