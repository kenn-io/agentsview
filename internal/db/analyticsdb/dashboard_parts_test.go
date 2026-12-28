//go:build fts5

package analyticsdb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/kept"
)

func dashboardTestSlot(t *testing.T, f db.AnalyticsFilter) string {
	t.Helper()
	data, err := json.Marshal(f, json.Deterministic(true))
	require.NoError(t, err)
	return "dashboard-parts|" + TrendsTimezoneKey(f) + "|" + string(data)
}

func TestDashboardPartsMatchScans(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "empty"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			switch id {
			case "a":
				s.MessageCount = 2
			case "b":
				s.MessageCount = 3
			case "empty":
				s.MessageCount = 0
			}
			if id == "b" {
				s.Agent = "codex"
			}
		})
	}
	a := coretest.UserMsgAt("a", 0, "hello", "2024-06-01T09:00:00Z")
	b := coretest.AsstMsgAt("a", 1, "answer", "2024-06-01T09:01:00Z")
	b.HasThinking = true
	b.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	hook := coretest.UserMsgAt("b", 0, "hook", "invalid")
	hook.SourceSubtype = "hook_success"
	result := coretest.UserMsgAt("b", 1, "tool result", "2024-06-02T01:00:00Z")
	result.SourceSubtype = "tool_result"
	nullTime := coretest.AsstMsgAt("b", 2, "undated", "2024-06-02T02:00:00Z")
	coretest.InsertMessages(t, d.DB, a, b, hook, result, nullTime)
	_, err := d.Writer().ExecContext(ctx, `UPDATE messages SET timestamp=NULL WHERE session_id='b' AND ordinal=2`)
	require.NoError(t, err)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	check := func(filter db.AnalyticsFilter) {
		_, _, handled, err := d.dashboardParts(ctx, filter)
		require.NoError(t, err)
		if filter.Hour != nil || filter.Model != "" {
			require.False(t, handled)
		} else {
			require.True(t, handled)
		}
		activity, err := d.GetAnalyticsActivity(ctx, filter, "day")
		require.NoError(t, err)
		hours, err := d.GetAnalyticsHourOfWeek(ctx, filter)
		require.NoError(t, err)
		velocity, err := d.analyticsVelocity(ctx, filter)
		require.NoError(t, err)
		d.SetReadOnlyForTest(true)
		scanActivity, err := d.GetAnalyticsActivity(ctx, filter, "day")
		require.NoError(t, err)
		scanHours, err := d.GetAnalyticsHourOfWeek(ctx, filter)
		require.NoError(t, err)
		scanVelocity, err := d.analyticsVelocity(ctx, filter)
		require.NoError(t, err)
		d.SetReadOnlyForTest(false)
		assert.Equal(t, scanActivity, activity)
		assert.Equal(t, scanHours, hours)
		assert.Equal(t, scanVelocity, velocity)
	}
	check(f)
	check(db.AnalyticsFilter{Timezone: "UTC", Agent: "codex"})
	coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("a", 2, "later", "2024-06-01T09:02:00Z"))
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET message_count=3 WHERE id='a'`)
	require.NoError(t, err)
	check(f)
	b.ToolCalls = append(b.ToolCalls, db.ToolCall{SessionID: "a", ToolName: "Write", Category: "Write"})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []db.Message{a, b}))
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET message_count=2 WHERE id='a'`)
	require.NoError(t, err)
	check(f)
	require.NoError(t, d.DeleteSession(ctx, "a"))
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM excluded_sessions WHERE id = 'a'`)
	require.NoError(t, err)
	coretest.InsertSession(t, d.DB, "a", "other", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z") })
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("a", 0, "new", "2024-06-01T10:00:00Z"))
	check(f)
	check(db.AnalyticsFilter{Timezone: "UTC", Project: "other"})
	check(db.AnalyticsFilter{Timezone: "UTC", Project: "absent"})
	session, err := d.GetSession(ctx, "b")
	require.NoError(t, err)
	require.NotNil(t, session)
	session.Agent = "claude"
	session.Project = "other"
	session.ParentSessionID = new("empty")
	require.NoError(t, d.UpsertSession(ctx, *session))
	check(f)
	check(db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true})
	check(db.AnalyticsFilter{Timezone: "America/New_York", From: "2024-06-01", To: "2024-06-01"})
	hour := 9
	check(db.AnalyticsFilter{Timezone: "UTC", Hour: &hour})
	check(db.AnalyticsFilter{Timezone: "UTC", Model: "other"})
}

func TestDashboardPartsReuseAcrossAgentAndDateFilters(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for i := range 6 {
		id := fmt.Sprintf("s%d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			if i < 3 {
				s.Agent = "codex"
			} else {
				s.Agent = "gemini"
			}
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 0, "hello", "2024-06-01T09:00:00Z"))
	}
	var reads [][]string
	dashboardPartsReadObserver = func(ids []string) { reads = append(reads, append([]string(nil), ids...)) }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	for _, f := range []db.AnalyticsFilter{{Timezone: "UTC"}, {Timezone: "UTC", Agent: "codex"}, {Timezone: "UTC", From: "2024-06-01", To: "2024-06-01"}} {
		_, parts, handled, err := d.dashboardParts(ctx, f)
		require.NoError(t, err)
		require.True(t, handled)
		if f.Agent != "" {
			require.Len(t, parts, 3)
		} else {
			require.Len(t, parts, 6)
		}
	}
	assert.Equal(t, [][]string{{"s0", "s1", "s2", "s3", "s4", "s5"}}, reads)
	// A filter with no saved file must not reuse the retained part of a changed session.
	coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("s0", 1, "later", "2024-06-01T09:01:00Z"))
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET message_count=2 WHERE id='s0'`)
	require.NoError(t, err)
	_, parts, handled, err := d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "project"})
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, 2, parts["s0"].Value.Messages)
	assert.Equal(t, [][]string{{"s0", "s1", "s2", "s3", "s4", "s5"}, {"s0"}}, reads)
	// Save the updated full selection, then simulate an empty in-process memo.
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.True(t, handled)
	d.dashboardMemo.slot, d.dashboardMemo.version = "", ""
	d.dashboardMemo.Reset()
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.True(t, handled)
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Agent: "gemini"})
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, [][]string{{"s0", "s1", "s2", "s3", "s4", "s5"}, {"s0"}}, reads)
}

func TestDashboardPartsDiskPreservesZeroFirstResponse(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for i, seconds := range []int{0, 10, 60, 10, 60, -1} {
		id := fmt.Sprintf("s%d", i)
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 2
			s.Agent = "zero"
			if i >= 3 {
				s.Agent = "missing"
			}
		})
		coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 0, "hello", "2024-06-01T09:00:00Z"))
		if seconds >= 0 {
			ts := time.Date(2024, 6, 1, 9, 0, seconds, 0, time.UTC).Format(time.RFC3339)
			coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt(id, 1, "answer", ts))
		} else {
			coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 1, "again", "2024-06-01T09:01:00Z"))
		}
	}
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, _, handled, err := d.dashboardParts(ctx, f)
	require.NoError(t, err)
	require.True(t, handled)
	reopenedCore, err := db.OpenIsolated(ctx, d.Path())
	require.NoError(t, err)
	reopened := New(usagedb.New(reopenedCore))
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var reads int
	dashboardPartsReadObserver = func([]string) { reads++ }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	got, err := reopened.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	assert.Zero(t, reads)
	reopened.SetReadOnlyForTest(true)
	want, err := reopened.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	require.Len(t, got.ByAgent, 2)
	assert.Equal(t, "missing", got.ByAgent[0].Label)
	assert.InDelta(t, 60, got.ByAgent[0].Overview.FirstResponseSec.P50, 0)
	assert.Equal(t, "zero", got.ByAgent[1].Label)
	assert.InDelta(t, 10, got.ByAgent[1].Overview.FirstResponseSec.P50, 0)
	assert.Equal(t, want, got)
}

func TestDashboardPartsConcurrentPanels(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z"))
	ctx := t.Context()
	f := db.AnalyticsFilter{Timezone: "UTC"}
	start := make(chan struct{})
	started := make(chan struct{}, 3)
	entered := make(chan struct{}, 3)
	unblock := make(chan struct{})
	results := make(chan error, 3)
	var reads atomic.Int32
	dashboardPartsReadObserver = func([]string) {
		if reads.Add(1) == 1 {
			entered <- struct{}{}
			<-unblock
		}
	}
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	go func() {
		<-start
		started <- struct{}{}
		_, err := d.GetAnalyticsActivity(ctx, f, "day")
		results <- err
	}()
	go func() { <-start; started <- struct{}{}; _, err := d.GetAnalyticsHourOfWeek(ctx, f); results <- err }()
	go func() { <-start; started <- struct{}{}; _, err := d.GetAnalyticsVelocity(ctx, f); results <- err }()
	close(start)
	for range 3 {
		<-started
	}
	<-entered
	var early bool
	select {
	case <-results:
		early = true
	case <-time.After(time.Second):
	}
	close(unblock)
	remaining := 3
	if early {
		remaining--
	}
	for range remaining {
		require.NoError(t, <-results)
	}
	assert.False(t, early, "a panel completed before the fill was released")
	assert.EqualValues(t, 1, reads.Load())
}

func TestDashboardPartsRawMessageEdits(t *testing.T) {
	for _, tc := range []struct {
		name, query           string
		user, messages, tools int
		chars                 float64
	}{
		{"insert", `INSERT INTO messages(session_id,ordinal,role,content,content_length,timestamp) VALUES('s',2,'assistant','later',20,'2024-06-01T09:02:00Z')`, 1, 3, 1, 13},
		{"delete", `DELETE FROM messages WHERE session_id='s' AND ordinal=1`, 1, 1, 0, 0},
		{"length", `UPDATE messages SET content_length=20 WHERE session_id='s' AND ordinal=1`, 1, 2, 1, 20},
		{"thinking", `UPDATE messages SET has_thinking=1 WHERE session_id='s' AND ordinal=1`, 1, 2, 1, 6},
		{"tool", `DELETE FROM tool_calls WHERE session_id='s'`, 1, 2, 0, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
			assistant := coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z")
			assistant.ToolCalls = []db.ToolCall{{SessionID: "s", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), assistant)
			f := db.AnalyticsFilter{Timezone: "UTC"}
			before, err := d.GetAnalyticsActivity(ctx, f, "day")
			require.NoError(t, err)
			require.Len(t, before.Series, 1)
			require.Equal(t, 1, before.Series[0].ToolCalls)
			_, err = d.GetAnalyticsVelocity(ctx, f)
			require.NoError(t, err)
			other, err := sql.Open(db.SQLiteArchiveDriverName, db.MakeDSN(d.Path(), false))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			_, err = other.ExecContext(ctx, tc.query)
			require.NoError(t, err)
			activity, err := d.GetAnalyticsActivity(ctx, f, "day")
			require.NoError(t, err)
			velocity, err := d.GetAnalyticsVelocity(ctx, f)
			require.NoError(t, err)
			require.Len(t, activity.Series, 1)
			assert.Equal(t, tc.user, activity.Series[0].UserMessages)
			assert.Equal(t, tc.messages, activity.Series[0].Messages)
			assert.Equal(t, tc.tools, activity.Series[0].ToolCalls)
			assert.InDelta(t, tc.chars, velocity.Overall.CharsPerActiveMin, 0)
			d.SetReadOnlyForTest(true)
			scanActivity, err := d.GetAnalyticsActivity(ctx, f, "day")
			require.NoError(t, err)
			scanVelocity, err := d.GetAnalyticsVelocity(ctx, f)
			require.NoError(t, err)
			d.SetReadOnlyForTest(false)
			assert.Equal(t, scanActivity, activity)
			assert.Equal(t, scanVelocity, velocity)
		})
	}
}

func TestDashboardPartsPrunesDeletedSessions(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project", func(s *db.Session) { s.Agent = "codex" })
	coretest.InsertSession(t, d.DB, "b", "project", func(s *db.Session) { s.Agent = "gemini" })
	_, _, handled, err := d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.True(t, handled)
	require.NoError(t, d.DeleteSession(ctx, "a"))
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.True(t, handled)
	identity, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	parts := kept.LoadParts[dashboardPart](&d.TrendsDisk, dashboardTestSlot(t, db.AnalyticsFilter{Timezone: "UTC"}), fmt.Sprintf("%s|%d", identity, dashboardPartsVersion))
	assert.NotContains(t, parts, "a")
	assert.Contains(t, parts, "b")
}

func TestDashboardPartsReleasesScanPermitBeforeFill(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "a", "project", func(s *db.Session) { s.Agent = "codex" })
	coretest.InsertSession(t, d.DB, "b", "project", func(s *db.Session) { s.Agent = "gemini" })
	entered := make(chan struct{}, 2)
	unblock := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	dashboardPartsReadObserver = func([]string) {
		entered <- struct{}{}
		<-unblock
	}
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	results := make(chan error, 2)
	for _, agent := range []string{"codex", "gemini"} {
		go func() {
			_, err := d.GetAnalyticsHourOfWeek(ctx, db.AnalyticsFilter{Timezone: "UTC", Agent: agent})
			results <- err
		}()
	}
	guard, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	count := 0
	waiting := true
	for count < 2 && waiting {
		select {
		case <-entered:
			count++
		case <-guard.Done():
			waiting = false
		}
	}
	// Keep the fills blocked until both callers observe cancellation; otherwise
	// a completed fill can win the race against the canceled context.
	cancel()
	resultTimer := time.NewTimer(5 * time.Second)
	defer resultTimer.Stop()
	var errs []error
	timedOut := false
	for len(errs) < 2 {
		select {
		case err := <-results:
			errs = append(errs, err)
		case <-resultTimer.C:
			if timedOut {
				require.FailNow(t, "requests did not finish after releasing the fills")
			}
			timedOut = true
			close(unblock)
			resultTimer.Reset(5 * time.Second)
		}
	}
	if !timedOut {
		close(unblock)
	}
	permitCtx, stopPermits := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopPermits()
	for range db.BulkReadSlots {
		release, err := d.AcquireBulkRead(permitCtx)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	require.False(t, timedOut, "canceled requests did not finish while fills were blocked")
	require.Equal(t, 2, count, "fills could not both start")
	for _, err := range errs {
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestDashboardPartsMemoOversizedBatchPreservesHotParts(t *testing.T) {
	part := func(id string) kept.Part[dashboardPart] { return kept.Part[dashboardPart]{ID: id, Fingerprint: "v"} }
	a, b, c, d := part("a"), part("b"), part("c"), part("d")
	cases := []struct {
		name      string
		initial   map[string]kept.Part[dashboardPart]
		selection map[string]kept.Part[dashboardPart]
	}{
		{
			name:      "preserve selected memo part",
			initial:   map[string]kept.Part[dashboardPart]{"a": a},
			selection: map[string]kept.Part[dashboardPart]{"a": a, "b": b, "c": c, "d": d},
		},
		{
			name:      "retain fitting cold parts",
			selection: map[string]kept.Part[dashboardPart]{"a": a, "b": b, "c": c},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memo := dashboardPartsMemo{maxBytes: 2 * dashboardPartBytes(a)}
			if len(tc.initial) > 0 {
				memo.storeParts("UTC", "version", tc.initial)
			}
			memo.storeParts("UTC", "version", tc.selection)
			assert.Equal(t, []string{"a", "b"}, memo.Keys())
			assert.Equal(t, dashboardPartBytes(a)+dashboardPartBytes(b), memo.Bytes)
		})
	}
}

func TestDashboardPartsBroadSelectionPreservesHotParts(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d.DB, id, id, func(s *db.Session) { s.Agent = "codex" })
		coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 0, "hello", "2024-06-01T09:00:00Z"))
	}
	var reads [][]string
	dashboardPartsReadObserver = func(ids []string) { reads = append(reads, append([]string(nil), ids...)) }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	_, _, handled, err := d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "a"})
	require.NoError(t, err)
	require.True(t, handled)
	d.dashboardMemo.maxBytes = 2 * d.dashboardMemo.Bytes
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.True(t, handled)
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "a", Agent: "codex"})
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, [][]string{{"a"}, {"b", "c"}}, reads)
}

func TestDashboardPartsSavedFilterRefreshesMemoRecency(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d.DB, id, id, func(s *db.Session) { s.Agent = "codex" })
		coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 0, "hello", "2024-06-01T09:00:00Z"))
	}
	var reads [][]string
	dashboardPartsReadObserver = func(ids []string) { reads = append(reads, append([]string(nil), ids...)) }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	for _, id := range []string{"a", "b"} {
		_, _, handled, err := d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: id})
		require.NoError(t, err)
		require.True(t, handled)
		if id == "a" {
			part, ok := d.dashboardMemo.Peek(id)
			require.True(t, ok)
			d.dashboardMemo.maxBytes = 2 * dashboardPartBytes(part)
		}
	}
	_, _, handled, err := d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "a"})
	require.NoError(t, err)
	require.True(t, handled)
	_, _, handled, err = d.dashboardParts(ctx, db.AnalyticsFilter{Timezone: "UTC", Project: "c"})
	require.NoError(t, err)
	require.True(t, handled)

	assert.Equal(t, [][]string{{"a"}, {"b"}, {"c"}}, reads)
	assert.Contains(t, d.dashboardMemo.Keys(), "a")
	assert.NotContains(t, d.dashboardMemo.Keys(), "b")
	assert.Contains(t, d.dashboardMemo.Keys(), "c")
}

func TestDashboardPartsMemoSkipsOversizedPart(t *testing.T) {
	t.Run("larger than budget", func(t *testing.T) {
		small := kept.Part[dashboardPart]{ID: "a", Fingerprint: "v"}
		large := kept.Part[dashboardPart]{ID: "b", Fingerprint: "v", Value: dashboardPart{Velocity: SessionVelocity{TurnCycles: make([]float64, 1)}}}
		memo := dashboardPartsMemo{maxBytes: dashboardPartBytes(small)}
		require.Greater(t, dashboardPartBytes(large), memo.maxBytes)
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"a": small})
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"b": large})
		got := make(map[string]kept.Part[dashboardPart])
		memo.reuseSelection("UTC", "version", []dashboardSession{{ID: "a"}, {ID: "b"}}, map[string]string{"a": "v", "b": "v"}, got)
		assert.Equal(t, map[string]kept.Part[dashboardPart]{"a": small}, got)
	})
	t.Run("larger than remaining budget preserves unrelated entry", func(t *testing.T) {
		part := func(id string, cycles int) kept.Part[dashboardPart] {
			return kept.Part[dashboardPart]{ID: id, Fingerprint: "v", Value: dashboardPart{Velocity: SessionVelocity{TurnCycles: make([]float64, cycles)}}}
		}
		a, unrelated, large := part("a", 0), part("x", 0), part("b", 20)
		maxBytes := 2 * dashboardPartBytes(a)
		require.Less(t, dashboardPartBytes(large), maxBytes)
		require.Greater(t, dashboardPartBytes(large), maxBytes-dashboardPartBytes(a))
		memo := dashboardPartsMemo{maxBytes: maxBytes}
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"x": unrelated})
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"a": a, "b": large})
		assert.Equal(t, []string{"x", "a"}, memo.Keys())
		assert.Equal(t, maxBytes, memo.Bytes)
	})
}

func TestDashboardPartsMemoEvictsLeastRecentlyUsed(t *testing.T) {
	part := func(id, fingerprint string, cycles int) kept.Part[dashboardPart] {
		return kept.Part[dashboardPart]{ID: id, Fingerprint: fingerprint, Value: dashboardPart{Velocity: SessionVelocity{TurnCycles: make([]float64, cycles)}}}
	}
	t.Run("matching reuse promotes", func(t *testing.T) {
		a, b, c, d := part("a", "v", 0), part("b", "v", 0), part("c", "v", 0), part("d", "v", 0)
		memo := dashboardPartsMemo{maxBytes: 3 * dashboardPartBytes(a)}
		for _, p := range []kept.Part[dashboardPart]{a, b, c} {
			memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{p.ID: p})
		}
		memo.reuseSelection("UTC", "version", []dashboardSession{{ID: "a"}}, map[string]string{"a": "v"}, make(map[string]kept.Part[dashboardPart]))
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"d": d})
		assert.Equal(t, []string{"c", "a", "d"}, memo.Keys())
		assert.Equal(t, 3*dashboardPartBytes(a), memo.Bytes)
	})
	t.Run("stale reuse does not promote", func(t *testing.T) {
		a, b, c := part("a", "v", 0), part("b", "v", 0), part("c", "v", 0)
		memo := dashboardPartsMemo{maxBytes: 2 * dashboardPartBytes(a)}
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"a": a, "b": b})
		got := make(map[string]kept.Part[dashboardPart])
		memo.reuseSelection("UTC", "version", []dashboardSession{{ID: "a"}}, map[string]string{"a": "new"}, got)
		assert.Empty(t, got)
		assert.NotContains(t, memo.Keys(), "a")
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"c": c})
		assert.Equal(t, []string{"b", "c"}, memo.Keys())
	})
	t.Run("unequal part sizes update accounting", func(t *testing.T) {
		a, b, c := part("a", "v", 0), part("b", "version", 0), part("c", "v", 0)
		memo := dashboardPartsMemo{maxBytes: dashboardPartBytes(a) + dashboardPartBytes(b)}
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"a": a, "b": b})
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"c": c})
		assert.Equal(t, []string{"b", "c"}, memo.Keys())
		assert.Equal(t, dashboardPartBytes(b)+dashboardPartBytes(c), memo.Bytes)
	})
	t.Run("stale selected entry does not block fitting parts", func(t *testing.T) {
		a, freshZ := part("a", "v", 10), part("z", "new", 10)
		staleZ, unrelated := part("z", "old", 18), part("y", "v", 1)
		maxBytes := dashboardPartBytes(a) + dashboardPartBytes(freshZ)
		require.LessOrEqual(t, dashboardPartBytes(staleZ)+dashboardPartBytes(unrelated), maxBytes)
		require.Greater(t, dashboardPartBytes(staleZ), maxBytes-dashboardPartBytes(a))
		memo := dashboardPartsMemo{maxBytes: maxBytes}
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"y": unrelated, "z": staleZ})
		memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{"a": a, "z": freshZ})
		assert.Equal(t, []string{"a", "z"}, memo.Keys())
		assert.Equal(t, maxBytes, memo.Bytes)
	})
}

func TestDashboardPartBytesCoversStructuralPayload(t *testing.T) {
	t.Parallel()
	small := kept.Part[dashboardPart]{
		ID:          "session-00000001",
		Fingerprint: "version",
		Value: dashboardPart{
			Hours:    map[int]int{0: 1},
			Velocity: SessionVelocity{TurnCycles: []float64{1.0}, FirstResponse: new(float64)},
		},
	}
	large := kept.Part[dashboardPart]{
		ID:          "session-00000002",
		Fingerprint: "version",
		Value: dashboardPart{
			Hours:    make(map[int]int, 168),
			Velocity: SessionVelocity{TurnCycles: make([]float64, 8), FirstResponse: new(float64)},
		},
	}
	for hour := range 168 {
		large.Value.Hours[hour] = hour
	}

	minPayload := func(p kept.Part[dashboardPart]) int64 {
		return int64(unsafe.Sizeof(p)) +
			int64(len(p.ID)+len(p.Fingerprint)) +
			int64(len(p.Value.Hours))*int64(unsafe.Sizeof(int(0))*2) +
			int64(len(p.Value.Velocity.TurnCycles))*int64(unsafe.Sizeof(float64(0)))
	}
	assert.GreaterOrEqual(t, dashboardPartBytes(small), minPayload(small))
	assert.GreaterOrEqual(t, dashboardPartBytes(large), minPayload(large))
	assert.Greater(t, dashboardPartBytes(large), dashboardPartBytes(small))

	memo := dashboardPartsMemo{maxBytes: 1 << 20}
	memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{small.ID: small, large.ID: large})
	assert.Equal(t, dashboardPartBytes(small)+dashboardPartBytes(large), memo.Bytes)
}

func BenchmarkDashboardPartsMemoStore(b *testing.B) {
	const count = 500
	ids := make([]string, count)
	for i := range count {
		ids[i] = fmt.Sprintf("session-%08d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var memo dashboardPartsMemo
	for b.Loop() {
		memo = dashboardPartsMemo{maxBytes: 1 << 30}
		for _, id := range ids {
			p := kept.Part[dashboardPart]{ID: id, Fingerprint: "version", Value: dashboardPart{
				Hours:    make(map[int]int, 168),
				Velocity: SessionVelocity{TurnCycles: make([]float64, 1, 8), FirstResponse: new(float64)},
			}}
			for hour := range 168 {
				p.Value.Hours[hour] = hour
			}
			memo.storeParts("UTC", "version", map[string]kept.Part[dashboardPart]{id: p})
		}
	}
	b.StopTimer()
	require.Equal(b, count, memo.Len())
	b.ReportMetric(float64(memo.Bytes), "estimated-B/op")
}

func TestDashboardPartsWorksWhenWriterClosed(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
	})
	assistant := coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z")
	assistant.ToolCalls = []db.ToolCall{{SessionID: "s", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), assistant)
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET tools_generation = NULL WHERE id = 's'`)
	require.NoError(t, err)
	f := db.AnalyticsFilter{Timezone: "UTC"}

	// Record the direct reads without building dashboard parts or stamping the dirty session.
	d.SetReadOnlyForTest(true)
	activity, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	hours, err := d.GetAnalyticsHourOfWeek(ctx, f)
	require.NoError(t, err)
	velocity, err := d.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	d.SetReadOnlyForTest(false)
	require.Len(t, activity.Series, 1)
	assert.Equal(t, 2, activity.Series[0].Messages)
	assert.Equal(t, 1, activity.Series[0].ToolCalls)
	require.NoError(t, d.CloseWriter())
	_, _, handled, err := d.dashboardParts(ctx, f)
	require.NoError(t, err)
	require.True(t, handled)

	t.Run("activity", func(t *testing.T) {
		got, err := d.GetAnalyticsActivity(ctx, f, "day")
		require.NoError(t, err)
		assert.Equal(t, activity, got)
	})
	t.Run("hour of week", func(t *testing.T) {
		got, err := d.GetAnalyticsHourOfWeek(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, hours, got)
	})
	t.Run("velocity", func(t *testing.T) {
		got, err := d.GetAnalyticsVelocity(ctx, f)
		require.NoError(t, err)
		assert.Equal(t, velocity, got)
	})
}

func TestDashboardPartsDoNotWaitOnWriterLock(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z"))
	f := db.AnalyticsFilter{Timezone: "UTC"}
	d.SetReadOnlyForTest(true)
	activity, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	hours, err := d.GetAnalyticsHourOfWeek(ctx, f)
	require.NoError(t, err)
	velocity, err := d.analyticsVelocity(ctx, f)
	require.NoError(t, err)
	d.SetReadOnlyForTest(false)
	d.Mu.Lock()
	done := make(chan struct{}, 3)
	go func() {
		defer func() { done <- struct{}{} }()
		got, err := d.GetAnalyticsActivity(ctx, f, "day")
		assert.NoError(t, err)
		assert.Equal(t, activity, got)
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		got, err := d.GetAnalyticsHourOfWeek(ctx, f)
		assert.NoError(t, err)
		assert.Equal(t, hours, got)
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		got, err := d.analyticsVelocity(ctx, f)
		assert.NoError(t, err)
		assert.Equal(t, velocity, got)
	}()
	guard := time.NewTimer(5 * time.Second)
	defer guard.Stop()
	for i := range 3 {
		select {
		case <-done:
		case <-guard.C:
			d.Mu.Unlock()
			for range 3 - i {
				<-done
			}
			require.FailNow(t, "dashboard reads waited on the writer lock")
		}
	}
	d.Mu.Unlock()
	for range db.BulkReadSlots {
		release, err := d.AcquireBulkRead(ctx)
		require.NoError(t, err)
		t.Cleanup(release)
	}
}

func TestDashboardPartsDirtySessionReuseAndInvalidation(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
	user := coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z")
	assistant := coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z")
	coretest.InsertMessages(t, d.DB, user, assistant)
	var reads [][]string
	dashboardPartsReadObserver = func(ids []string) { reads = append(reads, append([]string(nil), ids...)) }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	_, err = d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	f.Project = "project"
	_, err = d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"s"}}, reads)
	_, err = d.Writer().ExecContext(ctx, `UPDATE messages SET content_length=200 WHERE session_id='s' AND ordinal=1`)
	require.NoError(t, err)
	got, err := d.analyticsVelocity(ctx, f)
	require.NoError(t, err)
	d.SetReadOnlyForTest(true)
	want, err := d.analyticsVelocity(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	d.SetReadOnlyForTest(false)
	_, err = d.Writer().ExecContext(ctx, `UPDATE messages SET has_thinking=1 WHERE session_id='s' AND ordinal=1`)
	require.NoError(t, err)
	activity, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	d.SetReadOnlyForTest(true)
	scan, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	assert.Equal(t, scan, activity)
	assert.Len(t, reads, 3)
}

func TestDashboardPartsDirtyFillChangesAfterWrite(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z"))
	entered, unblock := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	dashboardPartsReadObserver = func([]string) {
		if reads.Add(1) == 1 {
			close(entered)
			<-unblock
		}
	}
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	f := db.AnalyticsFilter{Timezone: "UTC"}
	done := make(chan error, 1)
	go func() { _, err := d.GetAnalyticsVelocity(ctx, f); done <- err }()
	<-entered
	_, err := d.Writer().ExecContext(ctx, `UPDATE messages SET content_length=200 WHERE session_id='s' AND ordinal=1`)
	if err != nil {
		close(unblock)
		<-done
		require.NoError(t, err)
	}
	type result struct {
		value VelocityResponse
		err   error
	}
	second := make(chan result, 1)
	go func() { value, err := d.GetAnalyticsVelocity(ctx, f); second <- result{value, err} }()
	var got result
	select {
	case got = <-second:
	case <-time.After(5 * time.Second):
		close(unblock)
		<-done
		<-second
		require.FailNow(t, "new request joined the stale fill")
	}
	close(unblock)
	require.NoError(t, <-done)
	require.NoError(t, got.err)
	d.SetReadOnlyForTest(true)
	want, err := d.analyticsVelocity(ctx, f)
	require.NoError(t, err)
	d.SetReadOnlyForTest(false)
	assert.Equal(t, want, got.value)
	again, err := d.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, want, again)
}

func TestDashboardPartsUnrelatedWriteKeepsSelection(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, id, func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z") })
		coretest.InsertMessages(t, d.DB, coretest.UserMsgAt(id, 0, "hello", "2024-06-01T09:00:00Z"))
	}
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "a"}
	_, _, _, err := d.dashboardParts(ctx, f)
	require.NoError(t, err)
	coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("b", 1, "answer", "2024-06-01T09:01:00Z"))
	var reads int
	dashboardPartsReadObserver = func([]string) { reads++ }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	_, _, _, err = d.dashboardParts(ctx, f)
	require.NoError(t, err)
	assert.Zero(t, reads)
}

func TestDashboardPartsToolsReadKeepsParts(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project")
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"))
	var reads int
	dashboardPartsReadObserver = func([]string) { reads++ }
	t.Cleanup(func() { dashboardPartsReadObserver = nil })
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	_, err = d.GetAnalyticsTools(ctx, f)
	require.NoError(t, err)
	_, err = d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	assert.Equal(t, 1, reads)
}

func TestDashboardPartsFreshArchiveTracksWrites(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	dCore, err := db.OpenFreshIsolatedContext(t.Context(), path)
	require.NoError(t, err)
	d := New(usagedb.New(dCore))
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z") })
	coretest.InsertMessages(t, d.DB, coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"))
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, parts, handled, err := d.dashboardParts(t.Context(), f)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, 1, parts["s"].Value.Messages)
	coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("s", 1, "answer", "2024-06-01T09:01:00Z"))
	_, parts, handled, err = d.dashboardParts(t.Context(), f)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, 2, parts["s"].Value.Messages)
	_, err = d.Writer().ExecContext(t.Context(), `INSERT INTO tool_calls(message_id, session_id, tool_name, category) SELECT id, session_id, 'Read', 'Read' FROM messages WHERE session_id='s' AND ordinal=1`)
	require.NoError(t, err)
	_, parts, handled, err = d.dashboardParts(t.Context(), f)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, 1, parts["s"].Value.Tools)
}

func TestVelocitySameByteReplacement(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
	messages := []db.Message{coretest.UserMsgAt("s", 0, "hello", "2024-06-01T09:00:00Z"), coretest.AsstMsgAt("s", 1, "abc", "2024-06-01T09:01:00Z")}
	coretest.InsertMessages(t, d.DB, messages...)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	before, err := d.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	require.InDelta(t, 3, before.Overall.CharsPerActiveMin, 0)
	messages[1].Content = "晴"
	require.NoError(t, d.ReplaceSessionContent(ctx, "s", messages, db.SessionSignalUpdate{}, nil))
	after, err := d.GetAnalyticsVelocity(ctx, f)
	require.NoError(t, err)
	assert.InDelta(t, 1, after.Overall.CharsPerActiveMin, 0)
}
