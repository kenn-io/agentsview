package annotationdb

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
)

// seedReplaceSession stores a renamed three-message session with a tool call, two pins, and a usage event.
func seedReplaceSession(t *testing.T, d *Annotation) []db.Message {
	t.Helper()
	ctx := t.Context()
	write := coretest.MessageCountWrite("replace", 3)
	write.Session.Agent = "chatgpt"
	write.Session.FilePath = coretest.Ptr("/exports/replace.json")
	write.Messages[1].HasToolUse = true
	write.Messages[1].ToolCalls = []db.ToolCall{{
		ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
		ResultContent: "build output", ResultContentLength: 12,
	}}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.NoError(t, d.RenameSession(ctx, "replace", coretest.Ptr("Saved title")))
	require.NoError(t, usagedb.New(d.DB).ReplaceSessionUsageEvents(ctx, "replace", []db.UsageEvent{{
		Source: "session", Model: "gpt-test", InputTokens: 10,
		OccurredAt: "2026-10-01T00:00:00Z", DedupKey: "usage-1",
	}}))
	stored, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	for _, m := range stored[:2] {
		_, err := d.PinMessage(ctx, "replace", m.ID, coretest.Ptr("note"))
		require.NoError(t, err)
	}
	return stored
}

func replaceWrite(contents ...string) db.SessionBatchWrite {
	write := coretest.MessageCountWrite("replace", len(contents))
	write.Session.Agent = "chatgpt"
	for i, c := range contents {
		write.Messages[i].Content = c
		write.Messages[i].ContentLength = len(c)
	}
	return write
}

func TestReplaceSessionKeepingTrashedCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	before := seedReplaceSession(t, d)
	d.SetBlockedResultFilter(func(messages []db.Message) []db.Message {
		for i := range messages {
			for j := range messages[i].ToolCalls {
				messages[i].ToolCalls[j].ResultContent = ""
			}
		}
		return messages
	}, nil)

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, replaceWrite("new first", "new second"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(copyID, "replace:replaced:"), copyID)
	assert.Equal(t, []string{copyID}, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))

	live, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, live, 2)
	assert.Equal(t, "new second", live[1].Content)

	full, err := d.GetSessionFull(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, full)
	assert.Equal(t, "Saved title", *full.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), full.DataVersion,
		"the copy keeps the source data version so readers do not subtract duplicates twice")
	assert.Nil(t, full.FilePath, "the copy must not share the source file identity")
	old, err := d.GetAllMessages(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, old, 3)
	for i := range old {
		assert.Equal(t, before[i].Content, old[i].Content)
	}
	require.Len(t, old[1].ToolCalls, 1)
	assert.Equal(t, "build output", old[1].ToolCalls[0].ResultContent)
	pins, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	assert.ElementsMatch(t, []int{0, 1}, []int{pins[0].Ordinal, pins[1].Ordinal})
	assert.Equal(t, "note", *pins[0].Note)

	liveEvents, err := usagedb.New(d.DB).GetUsageEvents(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, liveEvents, 1)
	assert.Equal(t, "usage-1", liveEvents[0].DedupKey)

	// While in Trash the copy keeps its full historical usage; RestoreSession
	// deduplicates against currently active siblings.
	trashedEvents, err := usagedb.New(d.DB).GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, trashedEvents, 1)
	assert.Equal(t, "usage-1", trashedEvents[0].DedupKey)

	restored, err := d.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), restored)

	copyEvents, err := usagedb.New(d.DB).GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	assert.Empty(t, copyEvents, "shared usage event stays on the live session so restoring the copy cannot double-count it")
}

func TestReplaceSessionKeepingTrashedCopyDeduplicatesSharedUsageOnRestore(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Seed a two-turn session with keyless usage events (like VS Code Copilot)
	// and keyless per-message token usage, then pin the second reply.
	write := coretest.MessageCountWrite("rewind-usage", 4)
	write.Session.Agent = "vscode-copilot"
	write.Session.TotalOutputTokens = 3000
	write.Session.HasTotalOutputTokens = true
	write.Messages[0].Role, write.Messages[0].Content = "user", "first prompt"
	write.Messages[1].Role, write.Messages[1].Content = "assistant", "first reply"
	write.Messages[1].Model = "claude-sonnet-4-6"
	write.Messages[1].Timestamp = "2026-10-01T10:00:00Z"
	write.Messages[2].Role, write.Messages[2].Content = "user", "second prompt"
	write.Messages[3].Role, write.Messages[3].Content = "assistant", "pinned reply"
	write.Messages[3].Model = "claude-sonnet-4-6"
	write.Messages[3].Timestamp = "2026-10-01T10:01:00Z"
	write.UsageEvents = []db.UsageEvent{
		{
			Source: "vscode-copilot", Model: "claude-sonnet-4-6",
			InputTokens: 1000, OutputTokens: 1000, OccurredAt: "2026-10-01T10:00:00Z",
		},
		{
			Source: "vscode-copilot", Model: "claude-sonnet-4-6",
			InputTokens: 2000, OutputTokens: 2000, OccurredAt: "2026-10-01T10:01:00Z",
		},
	}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(ctx, "rewind-usage")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "rewind-usage", stored[3].ID, coretest.Ptr("keep this reply"))
	require.NoError(t, err)

	// Rewind turn 2 and replace it with a new 1000-output turn.
	rewound := coretest.MessageCountWrite("rewind-usage", 4)
	rewound.Session.Agent = "vscode-copilot"
	rewound.Session.TotalOutputTokens = 2000
	rewound.Session.HasTotalOutputTokens = true
	rewound.Messages[0].Role, rewound.Messages[0].Content = "user", "first prompt"
	rewound.Messages[1].Role, rewound.Messages[1].Content = "assistant", "first reply"
	rewound.Messages[1].Model = "claude-sonnet-4-6"
	rewound.Messages[1].Timestamp = "2026-10-01T10:00:00Z"
	rewound.Messages[2].Role, rewound.Messages[2].Content = "user", "replacement prompt"
	rewound.Messages[3].Role, rewound.Messages[3].Content = "assistant", "replacement reply"
	rewound.Messages[3].Model = "claude-sonnet-4-6"
	rewound.Messages[3].Timestamp = "2026-10-01T10:02:00Z"
	rewound.UsageEvents = []db.UsageEvent{
		{
			Source: "vscode-copilot", Model: "claude-sonnet-4-6",
			InputTokens: 1000, OutputTokens: 1000, OccurredAt: "2026-10-01T10:00:00Z",
		},
		{
			Source: "vscode-copilot", Model: "claude-sonnet-4-6",
			InputTokens: 1000, OutputTokens: 1000, OccurredAt: "2026-10-01T10:02:00Z",
		},
	}
	rewound.KeepTrashedCopyOnlyOnPinLoss = true

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	usage := usagedb.New(d.DB)
	filter := usagedb.UsageFilter{From: "2026-10-01", To: "2026-10-01", Timezone: "UTC"}
	beforeRestore, err := usage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 2000, beforeRestore.Totals.OutputTokens)

	_, err = d.RestoreSession(ctx, copyID)
	require.NoError(t, err)

	copyEvents, err := usage.GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyEvents, 1, "only the rewound turn's usage event stays on the restored copy")
	assert.Equal(t, 2000, copyEvents[0].OutputTokens)

	afterRestore, err := usage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 4000, afterRestore.Totals.OutputTokens,
		"shared turn must be counted once (1000 shared + 1000 replacement + 2000 rewound)")
	assert.Equal(t, 4000, afterRestore.Totals.InputTokens)
}

func TestReplaceSessionKeepingTrashedCopyStripsSharedKeylessMessageUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seed := coretest.MessageCountWrite("keyless-msg", 4)
	seed.Session.Agent = "forge"
	seed.Session.TotalOutputTokens = 300
	seed.Session.HasTotalOutputTokens = true
	seed.Messages[0].Role, seed.Messages[0].Content = "user", "q1"
	seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "a1"
	seed.Messages[1].Model = "claude-sonnet-4-6"
	seed.Messages[1].Timestamp = "2026-10-02T10:00:00Z"
	seed.Messages[1].TokenUsage = []byte(`{"input_tokens":500,"output_tokens":100}`)
	seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 100, true
	seed.Messages[2].Role, seed.Messages[2].Content = "user", "q2"
	seed.Messages[3].Role, seed.Messages[3].Content = "assistant", "a2 pinned"
	seed.Messages[3].Model = "claude-sonnet-4-6"
	seed.Messages[3].Timestamp = "2026-10-02T10:01:00Z"
	seed.Messages[3].TokenUsage = []byte(`{"input_tokens":600,"output_tokens":200}`)
	seed.Messages[3].OutputTokens, seed.Messages[3].HasOutputTokens = 200, true
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
	require.NoError(t, err)

	stored, err := d.GetAllMessages(ctx, "keyless-msg")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "keyless-msg", stored[3].ID, coretest.Ptr("pin note"))
	require.NoError(t, err)

	rewound := coretest.MessageCountWrite("keyless-msg", 4)
	rewound.Session.Agent = "forge"
	rewound.Session.TotalOutputTokens = 250
	rewound.Session.HasTotalOutputTokens = true
	rewound.Messages[0].Role, rewound.Messages[0].Content = "user", "q1"
	rewound.Messages[1].Role, rewound.Messages[1].Content = "assistant", "a1"
	rewound.Messages[1].Model = "claude-sonnet-4-6"
	rewound.Messages[1].Timestamp = "2026-10-02T10:00:00Z"
	rewound.Messages[1].TokenUsage = []byte(`{"input_tokens":500,"output_tokens":100}`)
	rewound.Messages[1].OutputTokens, rewound.Messages[1].HasOutputTokens = 100, true
	rewound.Messages[2].Role, rewound.Messages[2].Content = "user", "q2 new"
	rewound.Messages[3].Role, rewound.Messages[3].Content = "assistant", "a2 new"
	rewound.Messages[3].Model = "claude-sonnet-4-6"
	rewound.Messages[3].Timestamp = "2026-10-02T10:02:00Z"
	rewound.Messages[3].TokenUsage = []byte(`{"input_tokens":700,"output_tokens":150}`)
	rewound.Messages[3].OutputTokens, rewound.Messages[3].HasOutputTokens = 150, true
	rewound.KeepTrashedCopyOnlyOnPinLoss = true

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	_, err = d.RestoreSession(ctx, copyID)
	require.NoError(t, err)

	usage := usagedb.New(d.DB)
	daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-02", To: "2026-10-02", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 450, daily.Totals.OutputTokens,
		"100 shared + 150 replacement + 200 rewound = 450")
	assert.Equal(t, 1800, daily.Totals.InputTokens)
}

func TestReplaceSessionKeepingTrashedCopyPreservesPositionalAndDistinctKeys(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Seed a session where:
	// - event 0 is shared across prior and live (same key + values, 0 output tokens, high context 9000)
	// - event 1 uses a positional dedup key ("gptme:keys-test:message:3") that the live
	//   replacement reuses for a DIFFERENT reply (different tokens/cost/timestamp)
	// - event 2 uses a positional dedup key ("gptme:keys-test:message:5") that SHIFTS
	//   to ordinal 4 ("gptme:keys-test:message:4") after an earlier turn is edited/removed
	// - event 3 has a distinct non-empty dedup key ("ev-prior") whose counters
	//   happen to match a different live event ("ev-live")
	seed := coretest.MessageCountWrite("keys-test", 6)
	seed.Session.Agent = "gptme"
	seed.Session.TotalOutputTokens = 700
	seed.Session.HasTotalOutputTokens = true
	seed.Session.PeakContextTokens = 9000
	seed.Session.HasPeakContextTokens = true
	seed.Messages[1].Role = "assistant"
	seed.Messages[1].Model = "claude-sonnet-4-6"
	seed.Messages[1].Timestamp = "2026-10-03T10:00:00Z"
	seed.Messages[1].ContextTokens, seed.Messages[1].HasContextTokens = 9000, true // display-only (no TokenUsage)
	seed.Messages[3].Role = "assistant"
	seed.Messages[3].Content = "pinned reply"
	seed.Messages[3].Model = "claude-sonnet-4-6"
	seed.Messages[3].Timestamp = "2026-10-03T10:01:00Z"
	seed.Messages[3].OutputTokens, seed.Messages[3].HasOutputTokens = 400, true
	seed.Messages[3].ContextTokens, seed.Messages[3].HasContextTokens = 2500, true
	seed.Messages[5].Role = "assistant"
	seed.Messages[5].Content = "shifted surviving reply"
	seed.Messages[5].Model = "claude-sonnet-4-6"
	seed.Messages[5].Timestamp = "2026-10-03T10:01:30Z"
	seed.Messages[5].OutputTokens, seed.Messages[5].HasOutputTokens = 100, true
	seed.Messages[5].ContextTokens, seed.Messages[5].HasContextTokens = 1200, true
	seed.UsageEvents = []db.UsageEvent{
		{
			// Zero-output event with 9000 input tokens still triggers peak-context recomputation when stripped.
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:1",
			InputTokens: 9000, OutputTokens: 0,
			Cost:       &money.Money{Microdollars: 900},
			OccurredAt: "2026-10-03T10:00:00Z",
		},
		{
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:3",
			InputTokens: 2500, OutputTokens: 400,
			Cost:       &money.Money{Microdollars: 400},
			OccurredAt: "2026-10-03T10:01:00Z",
		},
		{
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:5",
			MessageOrdinal: coretest.Ptr(5),
			InputTokens:    1200, OutputTokens: 100,
			Cost:       &money.Money{Microdollars: 100},
			OccurredAt: "2026-10-03T10:01:30Z",
		},
		{
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "ev-prior",
			InputTokens: 1500, OutputTokens: 200,
			Cost:       &money.Money{Microdollars: 200},
			OccurredAt: "2026-10-03T10:02:00Z",
		},
	}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(ctx, "keys-test")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "keys-test", stored[3].ID, coretest.Ptr("important"))
	require.NoError(t, err)

	rewound := coretest.MessageCountWrite("keys-test", 5)
	rewound.Session.Agent = "gptme"
	rewound.Session.TotalOutputTokens = 600
	rewound.Session.HasTotalOutputTokens = true
	rewound.Session.PeakContextTokens = 9000
	rewound.Session.HasPeakContextTokens = true
	rewound.Messages[1].Role = "assistant"
	rewound.Messages[1].Model = "claude-sonnet-4-6"
	rewound.Messages[1].Timestamp = "2026-10-03T10:00:00Z"
	rewound.Messages[1].ContextTokens, rewound.Messages[1].HasContextTokens = 9000, true
	rewound.Messages[3].Role = "assistant"
	rewound.Messages[3].Content = "replacement reply"
	rewound.Messages[3].Model = "claude-sonnet-4-6"
	rewound.Messages[3].Timestamp = "2026-10-03T10:03:00Z"
	rewound.Messages[3].OutputTokens, rewound.Messages[3].HasOutputTokens = 300, true
	rewound.Messages[3].ContextTokens, rewound.Messages[3].HasContextTokens = 3000, true
	rewound.Messages[4].Role = "assistant"
	rewound.Messages[4].Content = "shifted surviving reply"
	rewound.Messages[4].Model = "claude-sonnet-4-6"
	rewound.Messages[4].Timestamp = "2026-10-03T10:01:30Z"
	rewound.Messages[4].OutputTokens, rewound.Messages[4].HasOutputTokens = 100, true
	rewound.Messages[4].ContextTokens, rewound.Messages[4].HasContextTokens = 1200, true
	rewound.UsageEvents = []db.UsageEvent{
		{
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:1",
			InputTokens: 9000, OutputTokens: 0,
			Cost:       &money.Money{Microdollars: 900},
			OccurredAt: "2026-10-03T10:00:00Z",
		},
		{
			// Same positional dedup key "gptme:keys-test:message:3", different reply values.
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:3",
			InputTokens: 3000, OutputTokens: 300,
			Cost:       &money.Money{Microdollars: 300},
			OccurredAt: "2026-10-03T10:03:00Z",
		},
		{
			// Surviving gptme turn shifted from ordinal 5 to ordinal 4.
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "gptme:keys-test:message:4",
			MessageOrdinal: coretest.Ptr(4),
			InputTokens:    1200, OutputTokens: 100,
			Cost:       &money.Money{Microdollars: 100},
			OccurredAt: "2026-10-03T10:01:30Z",
		},
		{
			// Distinct non-empty dedup key "ev-live" with identical counters/timestamp.
			Source: "llm-response", Model: "claude-sonnet-4-6", DedupKey: "ev-live",
			InputTokens: 1500, OutputTokens: 200,
			Cost:       &money.Money{Microdollars: 200},
			OccurredAt: "2026-10-03T10:02:00Z",
		},
	}
	rewound.KeepTrashedCopyOnlyOnPinLoss = true

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	usage := usagedb.New(d.DB)
	_, err = d.RestoreSession(ctx, copyID)
	require.NoError(t, err)

	copyEvents, err := usage.GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyEvents, 2, "exact shared event and shifted gptme positional event are omitted; reused positional key and distinct key are kept")
	assert.Equal(t, []string{"gptme:keys-test:message:3", "ev-prior"}, []string{copyEvents[0].DedupKey, copyEvents[1].DedupKey})

	copyMsgs, err := d.GetAllMessages(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyMsgs, 6)
	assert.Equal(t, 400, copyMsgs[3].OutputTokens, "distinct rewound reply preserves display output counter")
	assert.True(t, copyMsgs[3].HasOutputTokens)
	assert.Equal(t, 2500, copyMsgs[3].ContextTokens)
	assert.True(t, copyMsgs[3].HasContextTokens)
	assert.Equal(t, 0, copyMsgs[5].OutputTokens, "shared shifted reply clears display output counter so model-filtered analytics do not double-count")
	assert.False(t, copyMsgs[5].HasOutputTokens)
	assert.Equal(t, 0, copyMsgs[5].ContextTokens)
	assert.False(t, copyMsgs[5].HasContextTokens)

	copySess, err := d.GetSessionFull(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, copySess)
	assert.Equal(t, 600, copySess.TotalOutputTokens)
	assert.Equal(t, 2500, copySess.PeakContextTokens, "peak context must recompute from remaining copy usage events rather than display-only message counters or stripped events")

	daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-03", To: "2026-10-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	// Shared (0 + 100 shifted) + replacement (300 + 200) + rewound (400 + 200) = 1200.
	assert.Equal(t, 1200, daily.Totals.OutputTokens)
}

func TestReplaceSessionKeepingTrashedCopyRepeatedRewinds(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	makeTurn := func(content string, out int, ts string) (db.Message, db.UsageEvent) {
		return db.Message{
			SessionID: "rep-rewind", Role: "assistant", Content: content,
			ContentLength: len(content), Model: "claude-sonnet-4-6", Timestamp: ts,
		}, db.UsageEvent{
			Source: "vscode-copilot", Model: "claude-sonnet-4-6",
			InputTokens: out * 2, OutputTokens: out, OccurredAt: ts,
		}
	}
	t1Msg, t1Ev := makeTurn("turn 1", 100, "2026-10-04T10:00:00Z")
	t2Msg, t2Ev := makeTurn("turn 2", 200, "2026-10-04T10:01:00Z")
	t2bMsg, t2bEv := makeTurn("turn 2b", 300, "2026-10-04T10:02:00Z")
	t1bMsg, t1bEv := makeTurn("turn 1b", 400, "2026-10-04T10:03:00Z")

	buildWrite := func(msgs []db.Message, evs []db.UsageEvent) db.SessionBatchWrite {
		w := coretest.MessageCountWrite("rep-rewind", len(msgs))
		w.Session.Agent = "vscode-copilot"
		totalOut := 0
		for i, m := range msgs {
			m.Ordinal = i
			w.Messages[i] = m
		}
		for _, ev := range evs {
			totalOut += ev.OutputTokens
		}
		w.Session.TotalOutputTokens = totalOut
		w.Session.HasTotalOutputTokens = true
		w.UsageEvents = evs
		w.KeepTrashedCopyOnlyOnPinLoss = true
		return w
	}

	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
		buildWrite([]db.Message{t1Msg, t2Msg}, []db.UsageEvent{t1Ev, t2Ev}),
	})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(ctx, "rep-rewind")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "rep-rewind", stored[0].ID, coretest.Ptr("pin 1"))
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "rep-rewind", stored[1].ID, coretest.Ptr("pin 2"))
	require.NoError(t, err)

	// Rewind 1: replace turn 2 with turn 2b. Copy 1 keeps turn 2's usage (200).
	copy1, err := d.ReplaceSessionKeepingTrashedCopy(ctx,
		buildWrite([]db.Message{t1Msg, t2bMsg}, []db.UsageEvent{t1Ev, t2bEv}))
	require.NoError(t, err)
	require.NotEmpty(t, copy1)

	// Rewind 2: replace turn 1 and turn 2b with turn 1b. Copy 2 keeps turn 1 + turn 2b (100 + 300).
	copy2, err := d.ReplaceSessionKeepingTrashedCopy(ctx,
		buildWrite([]db.Message{t1bMsg}, []db.UsageEvent{t1bEv}))
	require.NoError(t, err)
	require.NotEmpty(t, copy2)

	_, err = d.RestoreSession(ctx, copy1)
	require.NoError(t, err)
	_, err = d.RestoreSession(ctx, copy2)
	require.NoError(t, err)

	daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-04", To: "2026-10-04", Timezone: "UTC",
	})
	require.NoError(t, err)
	// Every turn across both rewinds is counted exactly once: 100 + 200 + 300 + 400 = 1000.
	assert.Equal(t, 1000, daily.Totals.OutputTokens)
}

func TestReplaceSessionKeepingTrashedCopySessionUsageIsolation(t *testing.T) {
	t.Parallel()

	t.Run("usage-only archive scrubs display_name and pin note and deduplicates shared billed messages", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "forge:usage-only-replace"
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "forge"
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "shared reply text"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].Timestamp = "2026-10-09T10:00:00Z"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":1000,"output_tokens":100}`)
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 100, true
		seed.Messages[3].Role, seed.Messages[3].Content = "assistant", "pinned rewound reply"
		seed.Messages[3].Model = "claude-sonnet-4-6"
		seed.Messages[3].Timestamp = "2026-10-09T10:01:00Z"
		seed.Messages[3].TokenUsage = []byte(`{"input_tokens":2000,"output_tokens":200}`)
		seed.Messages[3].OutputTokens, seed.Messages[3].HasOutputTokens = 200, true
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 300, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		require.NoError(t, d.RenameSession(ctx, id, coretest.Ptr("private title")))
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, coretest.Ptr("private note"))
		require.NoError(t, err)

		d.SetArchiveContent(config.ArchiveContentUsage)

		rewound := coretest.MessageCountWrite(id, 2)
		rewound.Session.Agent = "forge"
		rewound.Messages[1] = seed.Messages[1]
		rewound.Session.TotalOutputTokens, rewound.Session.HasTotalOutputTokens = 100, true
		rewound.KeepTrashedCopyOnlyOnPinLoss = true
		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		copySess, err := d.GetSessionFull(ctx, copyID)
		require.NoError(t, err)
		require.NotNil(t, copySess)
		assert.Nil(t, copySess.DisplayName, "usage-only copy must not retain private display_name")
		copyPins, err := d.ListPinnedMessages(ctx, copyID, "")
		require.NoError(t, err)
		require.Len(t, copyPins, 1)
		assert.Nil(t, copyPins[0].Note, "usage-only copy must not retain private pin note")

		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-09", To: "2026-10-09", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 300, daily.Totals.OutputTokens, "shared turn (100) must not double-count after usage-only switch")
		assert.Equal(t, 3000, daily.Totals.InputTokens)
	})

	t.Run("grok and zcode preserve removed session-sourced per-turn usage while deduplicating shared turns", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, agent, id, key1, key2, key3, model, day string
		}{
			{
				name: "grok", agent: "grok", id: "grok:sess-1",
				key1:  "session:grok:sess-1:turn-1:grok-code",
				key2:  "session:grok:sess-1:turn-2:grok-code",
				key3:  "session:grok:sess-1:turn-3:grok-code",
				model: "grok-code", day: "2026-10-10",
			},
			{
				name: "zcode nonnumeric turn", agent: "zcode", id: "zcode:sess-1",
				key1:  "session:zcode:sess-1|turn=turn-a|model=claude-sonnet-4-6",
				key2:  "session:zcode:sess-1|turn=turn-b|model=claude-sonnet-4-6",
				key3:  "session:zcode:sess-1|turn=turn-c|model=claude-sonnet-4-6",
				model: "claude-sonnet-4-6", day: "2026-10-11",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				d := testDB(t)
				ctx := t.Context()
				seed := coretest.MessageCountWrite(tc.id, 4)
				seed.Session.Agent = tc.agent
				seed.Messages[3].Content = "pinned reply"
				seed.UsageEvents = []db.UsageEvent{
					{
						Source: "session", Model: tc.model, DedupKey: tc.key1,
						InputTokens: 1000, OutputTokens: 100, Cost: &money.Money{Microdollars: 100_000},
						CostStatus: "exact", CostSource: "provider-reported", OccurredAt: tc.day + "T10:00:00Z",
					},
					{
						Source: "session", Model: tc.model, DedupKey: tc.key2,
						InputTokens: 2000, OutputTokens: 200, Cost: &money.Money{Microdollars: 200_000},
						CostStatus: "exact", CostSource: "provider-reported", OccurredAt: tc.day + "T10:01:00Z",
					},
				}
				seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 300, true
				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
				require.NoError(t, err)
				stored, err := d.GetAllMessages(ctx, tc.id)
				require.NoError(t, err)
				_, err = d.PinMessage(ctx, tc.id, stored[3].ID, coretest.Ptr("pin"))
				require.NoError(t, err)

				rewound := coretest.MessageCountWrite(tc.id, 4)
				rewound.Session.Agent = tc.agent
				rewound.Messages[3].Content = "replacement reply"
				rewound.UsageEvents = []db.UsageEvent{
					seed.UsageEvents[0],
					{
						Source: "session", Model: tc.model, DedupKey: tc.key3,
						InputTokens: 1500, OutputTokens: 150, Cost: &money.Money{Microdollars: 150_000},
						CostStatus: "exact", CostSource: "provider-reported", OccurredAt: tc.day + "T10:02:00Z",
					},
				}
				rewound.Session.TotalOutputTokens, rewound.Session.HasTotalOutputTokens = 250, true
				rewound.KeepTrashedCopyOnlyOnPinLoss = true

				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
				require.NoError(t, err)
				require.NotEmpty(t, copyID)

				usage := usagedb.New(d.DB)
				_, err = d.RestoreSession(ctx, copyID)
				require.NoError(t, err)

				copyEvents, err := usage.GetUsageEvents(ctx, copyID)
				require.NoError(t, err)
				require.Len(t, copyEvents, 1, "removed turn must be preserved while shared turn is omitted")
				assert.Equal(t, tc.key2, copyEvents[0].DedupKey)

				daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
					From: tc.day, To: tc.day, Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, 450, daily.Totals.OutputTokens, "100 shared + 150 replacement + 200 removed = 450")
				assert.Equal(t, int64(450_000), daily.Totals.TotalCost.Microdollars)
			})
		}
	})

	t.Run("grok legacy migration deduplicates prompt_id and prefixed retained usage events", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "grok:migrated-1"
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "grok"
		seed.Messages[3].Content = "pinned legacy reply"
		seed.UsageEvents = []db.UsageEvent{
			{
				Source: "session", Model: "grok-code", DedupKey: "session:grok:migrated-1:p-legacy-1:grok-code",
				InputTokens: 100, OutputTokens: 12, Cost: &money.Money{Microdollars: 12_000},
				CostStatus: "exact", CostSource: "provider-reported", OccurredAt: "2026-10-14T10:00:00Z",
			},
		}
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 12, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, coretest.Ptr("pin"))
		require.NoError(t, err)

		migrated := coretest.MessageCountWrite(id, 4)
		migrated.Session.Agent = "grok"
		migrated.Messages[3].Content = "unified reply"
		migrated.UsageEvents = []db.UsageEvent{
			{
				Source: "session", Model: "grok-code", DedupKey: "legacy:session:grok:migrated-1:turn-1:grok-code",
				InputTokens: 100, OutputTokens: 12, Cost: &money.Money{Microdollars: 12_000},
				CostStatus: "exact", CostSource: "provider-reported", OccurredAt: "2026-10-14T10:00:00Z",
			},
			{
				Source: "session", Model: "grok-code", DedupKey: "session:grok:migrated-1:turn-1:grok-code",
				InputTokens: 300, OutputTokens: 45, Cost: &money.Money{Microdollars: 45_000},
				CostStatus: "exact", CostSource: "provider-reported", OccurredAt: "2026-10-14T10:05:00Z",
			},
		}
		migrated.Session.TotalOutputTokens, migrated.Session.HasTotalOutputTokens = 57, true
		migrated.KeepTrashedCopyOnlyOnPinLoss = true

		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, migrated)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		usage := usagedb.New(d.DB)
		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)

		copyEvents, err := usage.GetUsageEvents(ctx, copyID)
		require.NoError(t, err)
		assert.Empty(t, copyEvents, "retained legacy event migrated from prompt_id to legacy:...:turn-1 must not remain on the restored copy")

		daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-14", To: "2026-10-14", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 57, daily.Totals.OutputTokens, "12 retained + 45 new = 57")
		assert.Equal(t, int64(57_000), daily.Totals.TotalCost.Microdollars)
	})

	t.Run("pi shifted tool usage deduplicates by tool source UUID and excludes multi-request totals from peak context", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "pi:shifted-tool"
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "pi"
		seed.Messages[1].Role = "assistant"
		seed.Messages[1].Content = "pinned earlier message"
		seed.Messages[1].Timestamp = "2026-10-15T10:00:00Z"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":2000,"output_tokens":50}`)
		seed.Messages[1].ContextTokens, seed.Messages[1].HasContextTokens = 2000, true
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 50, true
		seed.UsageEvents = []db.UsageEvent{
			{
				Source: "session", Model: "claude-sonnet-4-6", DedupKey: "pi:tool:tool-uuid-1:3",
				InputTokens: 30_000, OutputTokens: 80,
				Cost: &money.Money{Microdollars: 80_000}, OccurredAt: "2026-10-15T10:00:00Z",
			},
			{
				Source: "session", Model: "claude-sonnet-4-6", DedupKey: "pi:tool:tool-uuid-old:2",
				InputTokens: 30_000, OutputTokens: 80,
				Cost: &money.Money{Microdollars: 80_000}, OccurredAt: "2026-10-15T10:00:00Z",
			},
		}
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 210, true
		seed.Session.PeakContextTokens, seed.Session.HasPeakContextTokens = 2000, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[1].ID, coretest.Ptr("pin"))
		require.NoError(t, err)

		rewound := coretest.MessageCountWrite(id, 2)
		rewound.Session.Agent = "pi"
		rewound.Messages[1].Role = "assistant"
		rewound.Messages[1].Content = "surviving message"
		rewound.UsageEvents = []db.UsageEvent{
			{
				Source: "session", Model: "claude-sonnet-4-6", DedupKey: "pi:tool:tool-uuid-1:1",
				InputTokens: 30_000, OutputTokens: 80,
				Cost: &money.Money{Microdollars: 80_000}, OccurredAt: "2026-10-15T10:00:00Z",
			},
			{
				Source: "session", Model: "claude-sonnet-4-6", DedupKey: "pi:tool:tool-uuid-new:2",
				InputTokens: 30_000, OutputTokens: 80,
				Cost: &money.Money{Microdollars: 80_000}, OccurredAt: "2026-10-15T10:00:00Z",
			},
		}
		rewound.Session.TotalOutputTokens, rewound.Session.HasTotalOutputTokens = 160, true
		rewound.KeepTrashedCopyOnlyOnPinLoss = true

		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		usage := usagedb.New(d.DB)
		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)

		copyEvents, err := usage.GetUsageEvents(ctx, copyID)
		require.NoError(t, err)
		require.Len(t, copyEvents, 1, "shifted tool-uuid-1 must be omitted while distinct tool-uuid-old is preserved")
		assert.Equal(t, "pi:tool:tool-uuid-old:2", copyEvents[0].DedupKey)

		copySess, err := d.GetArtifactExportSession(ctx, copyID)
		require.NoError(t, err)
		require.NotNil(t, copySess)
		assert.Equal(t, 2000, copySess.PeakContextTokens,
			"multi-request Pi tool session usage must not inflate peak context tokens")

		daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-15", To: "2026-10-15", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 290, daily.Totals.OutputTokens, "50 removed msg + 80 shifted + 80 new + 80 old = 290")
	})

	t.Run("codebuff and freebuff last-prompt fallback spend survives when last prompt changes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			agent, id, day string
		}{
			{agent: "codebuff", id: "codebuff:sess-1", day: "2026-10-12"},
			{agent: "freebuff", id: "freebuff:sess-1", day: "2026-10-13"},
		} {
			t.Run(tc.agent, func(t *testing.T) {
				t.Parallel()
				d := testDB(t)
				ctx := t.Context()
				seed := coretest.MessageCountWrite(tc.id, 4)
				seed.Session.Agent = tc.agent
				seed.Messages[3].Content = "pinned reply"
				seed.UsageEvents = []db.UsageEvent{{
					Source: "session", Model: "claude-sonnet-4-6", DedupKey: "session:" + tc.id,
					Cost: &money.Money{Microdollars: 120_000}, CostStatus: "reported", CostSource: "session",
					OccurredAt: tc.day + "T10:01:00Z",
				}}
				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
				require.NoError(t, err)
				stored, err := d.GetAllMessages(ctx, tc.id)
				require.NoError(t, err)
				_, err = d.PinMessage(ctx, tc.id, stored[3].ID, coretest.Ptr("pin"))
				require.NoError(t, err)

				rewound := coretest.MessageCountWrite(tc.id, 4)
				rewound.Session.Agent = tc.agent
				rewound.Messages[3].Content = "new last prompt reply"
				rewound.UsageEvents = []db.UsageEvent{{
					Source: "session", Model: "claude-sonnet-4-6", DedupKey: "session:" + tc.id,
					Cost: &money.Money{Microdollars: 80_000}, CostStatus: "reported", CostSource: "session",
					OccurredAt: tc.day + "T10:02:00Z",
				}}
				rewound.KeepTrashedCopyOnlyOnPinLoss = true

				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, rewound)
				require.NoError(t, err)
				require.NotEmpty(t, copyID)

				usage := usagedb.New(d.DB)
				copyEvents, err := usage.GetUsageEvents(ctx, copyID)
				require.NoError(t, err)
				require.Len(t, copyEvents, 1, "distinct prior last-prompt spend must be preserved")
				require.NotNil(t, copyEvents[0].Cost)
				assert.Equal(t, int64(120_000), copyEvents[0].Cost.Microdollars)

				_, err = d.RestoreSession(ctx, copyID)
				require.NoError(t, err)
				daily, err := usage.GetDailyUsage(ctx, usagedb.UsageFilter{
					From: tc.day, To: tc.day, Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, int64(200_000), daily.Totals.TotalCost.Microdollars)
			})
		}
	})
	t.Run("grok legacy migration deduplicates cache-bearing turns partitioned across input and cache creation", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "grok:migrated-cache"
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "grok"
		seed.Messages[3].Content = "pinned legacy reply"
		// Legacy updates.jsonl subtracted cache_read (20) from total input (140)
		// -> InputTokens=120, CacheRead=20, CacheCreation=0.
		seed.UsageEvents = []db.UsageEvent{{
			Source: "session", Model: "grok-code", DedupKey: "session:grok:migrated-cache:p-legacy-1:grok-code",
			InputTokens: 120, OutputTokens: 12, CacheReadInputTokens: 20,
			Cost: &money.Money{Microdollars: 12_000}, CostStatus: "exact", CostSource: "provider-reported",
			OccurredAt: "2026-10-16T10:00:00Z",
		}}
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 12, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, coretest.Ptr("pin"))
		require.NoError(t, err)

		// Migrated usage.json subtracts cache_creation (20) from InputTokens as well
		// -> InputTokens=100, CacheRead=20, CacheCreation=20.
		migrated := coretest.MessageCountWrite(id, 4)
		migrated.Session.Agent = "grok"
		migrated.Messages[3].Content = "unified reply"
		migrated.UsageEvents = []db.UsageEvent{{
			Source: "session", Model: "grok-code", DedupKey: "session:grok:migrated-cache:turn-1:grok-code",
			InputTokens: 100, OutputTokens: 12, CacheReadInputTokens: 20, CacheCreationInputTokens: 20,
			Cost: &money.Money{Microdollars: 12_000}, CostStatus: "exact", CostSource: "provider-reported",
			OccurredAt: "2026-10-16T10:00:00Z",
		}}
		migrated.Session.TotalOutputTokens, migrated.Session.HasTotalOutputTokens = 12, true
		migrated.KeepTrashedCopyOnlyOnPinLoss = true

		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, migrated)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-16", To: "2026-10-16", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 12, daily.Totals.OutputTokens, "migrated cache-bearing Grok turn must not double-count")
	})

	t.Run("distinct identical gptme replies 15 minutes apart are not merged on ordinary rewrite", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "gptme:15min-distinct"
		seed := coretest.MessageCountWrite(id, 2)
		seed.Session.Agent = "gptme"
		seed.Messages[0].Role, seed.Messages[0].Content = "user", "ping"
		seed.Messages[0].Timestamp = "2026-10-17T10:00:00Z"
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "pong"
		seed.Messages[1].Model = "gpt-test"
		seed.Messages[1].Timestamp = "2026-10-17T10:00:01Z"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":50,"output_tokens":100}`)
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 100, true
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 100, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[1].ID, coretest.Ptr("pin"))
		require.NoError(t, err)

		// Replace with an identical 100-token reply 15 minutes later (same data version).
		later := coretest.MessageCountWrite(id, 2)
		later.Session.Agent = "gptme"
		later.Messages[0].Role, later.Messages[0].Content = "user", "ping"
		later.Messages[0].Timestamp = "2026-10-17T10:15:00Z"
		later.Messages[1].Role, later.Messages[1].Content = "assistant", "pong"
		later.Messages[1].Model = "gpt-test"
		later.Messages[1].Timestamp = "2026-10-17T10:15:01Z"
		later.Messages[1].TokenUsage = []byte(`{"input_tokens":50,"output_tokens":100}`)
		later.Messages[1].OutputTokens, later.Messages[1].HasOutputTokens = 100, true
		later.Session.TotalOutputTokens, later.Session.HasTotalOutputTokens = 100, true
		later.KeepTrashedCopyOnlyOnPinLoss = true

		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, later)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-17", To: "2026-10-17", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, daily.Totals.OutputTokens, "distinct replies 15 minutes apart must both be counted")
	})

	t.Run("subsequent rewrites before or after restore keep deduplication accurate", func(t *testing.T) {
		t.Parallel()
		for _, scenario := range []string{
			"remove-first-before-restore",
			"reinstate-both-before-restore",
			"restore-before-reinstating",
			"rewind-shared-turn-after-restore",
			"trash-live-after-restore",
			"delete-live-after-restore",
		} {
			t.Run(scenario, func(t *testing.T) {
				t.Parallel()
				d := testDB(t)
				ctx := t.Context()
				const id = "forge:subsequent-rewrite"
				makeMsg := func(ord int, role, content, ts string, out int) db.Message {
					m := db.Message{
						SessionID: id, Ordinal: ord, Role: role, Content: content,
						ContentLength: len(content), Timestamp: ts,
					}
					if role == "assistant" {
						m.Model = "claude-sonnet-4-6"
						m.TokenUsage = []byte(`{"input_tokens":50,"output_tokens":` + strconv.Itoa(out) + `}`)
						m.OutputTokens, m.HasOutputTokens = out, true
					}
					return m
				}
				makeWrite := func(msgs []db.Message, totalOut int) db.SessionBatchWrite {
					w := coretest.MessageCountWrite(id, len(msgs))
					w.Session.Agent = "forge"
					w.Messages = msgs
					w.Session.TotalOutputTokens, w.Session.HasTotalOutputTokens = totalOut, totalOut > 0
					w.KeepTrashedCopyOnlyOnPinLoss = true
					return w
				}

				u1 := makeMsg(0, "user", "q1", "2026-10-18T10:00:00Z", 0)
				a1 := makeMsg(1, "assistant", "a1", "2026-10-18T10:00:01Z", 100)
				u2 := makeMsg(2, "user", "q2", "2026-10-18T10:01:00Z", 0)
				a2 := makeMsg(3, "assistant", "a2 pinned", "2026-10-18T10:01:01Z", 200)

				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
					makeWrite([]db.Message{u1, a1, u2, a2}, 300),
				})
				require.NoError(t, err)
				stored, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				_, err = d.PinMessage(ctx, id, stored[3].ID, coretest.Ptr("pin a2"))
				require.NoError(t, err)

				// Undo turn 2 -> Trash copy preserves [u1, a1, u2, a2].
				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite([]db.Message{u1, a1}, 100))
				require.NoError(t, err)
				require.NotEmpty(t, copyID)

				switch scenario {
				case "remove-first-before-restore":
					// Also remove turn 1 from live before restoring Trash.
					c2, err := d.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite([]db.Message{
						makeMsg(0, "user", "empty prompt", "2026-10-18T10:02:00Z", 0),
					}, 0))
					require.NoError(t, err)
					assert.Empty(t, c2)
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
				case "reinstate-both-before-restore":
					// Reinstate turn 1 + turn 2 on live before restoring Trash.
					c2, err := d.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite([]db.Message{u1, a1, u2, a2}, 300))
					require.NoError(t, err)
					assert.Empty(t, c2)
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
				case "restore-before-reinstating":
					// Restore Trash first, then reinstate turn 2 on live.
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
					c2, err := d.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite([]db.Message{u1, a1, u2, a2}, 300))
					require.NoError(t, err)
					assert.Empty(t, c2)
				case "rewind-shared-turn-after-restore":
					// Restore Trash first (strips shared turn 1 from copy), then
					// rewind turn 1 off live: copy must re-hydrate turn 1 so both
					// turns stay counted at 300 tokens.
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
					c2, err := d.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite([]db.Message{
						makeMsg(0, "user", "empty prompt", "2026-10-18T10:02:00Z", 0),
					}, 0))
					require.NoError(t, err)
					assert.Empty(t, c2)
				case "trash-live-after-restore":
					// Restore Trash first, then soft-delete live: restored copy
					// must re-hydrate turn 1 so usage stays 300 tokens.
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
					require.NoError(t, d.SoftDeleteSession(ctx, id))
				case "delete-live-after-restore":
					// Restore Trash first, then hard-delete live: restored copy
					// must re-hydrate turn 1 so usage stays 300 tokens.
					_, err = d.RestoreSession(ctx, copyID)
					require.NoError(t, err)
					require.NoError(t, d.DeleteSession(ctx, id))
				}

				daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
					From: "2026-10-18", To: "2026-10-18", Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, 300, daily.Totals.OutputTokens)
			})
		}
	})

	t.Run("literal :replaced: in session ID is not treated as a generated copy", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const (
			baseID  = "gptme:demo"
			otherID = "gptme:demo:replaced:experiment"
		)
		seed := func(id string, out int) {
			t.Helper()
			w := coretest.MessageCountWrite(id, 2)
			w.Session.Agent = "gptme"
			w.Messages[0].Role, w.Messages[0].Content = "user", "ping"
			w.Messages[0].Timestamp = "2026-10-19T10:00:00Z"
			w.Messages[1].Role, w.Messages[1].Content = "assistant", "pong"
			w.Messages[1].Model = "claude-sonnet-4-6"
			w.Messages[1].Timestamp = "2026-10-19T10:00:01Z"
			w.Messages[1].TokenUsage = []byte(`{"input_tokens":50,"output_tokens":` + strconv.Itoa(out) + `}`)
			w.Messages[1].OutputTokens, w.Messages[1].HasOutputTokens = out, true
			w.Session.TotalOutputTokens, w.Session.HasTotalOutputTokens = out, true
			_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{w})
			require.NoError(t, err)
		}
		seed(baseID, 100)
		seed(otherID, 100)

		// Trash and restore otherID: because ":replaced:experiment" is not a
		// generated timestamp suffix, restoring it must NOT strip its usage
		// against baseID.
		require.NoError(t, d.SoftDeleteSession(ctx, otherID))
		_, err := d.RestoreSession(ctx, otherID)
		require.NoError(t, err)

		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-19", To: "2026-10-19", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, daily.Totals.OutputTokens,
			"unrelated session with literal :replaced: segment must not be deduplicated against base session")
	})
}

func TestReplaceSessionKeepingTrashedCopyPreservesLauncherParent(t *testing.T) {
	for _, prior := range []string{"", "subagent"} {
		t.Run(prior, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedReplaceSession(t, d)
			original, err := d.GetSessionFull(ctx, "replace")
			require.NoError(t, err)
			original.RelationshipType = prior
			require.NoError(t, d.UpsertSession(ctx, *original))
			coretest.InsertSession(t, d.DB, "manager", "proj")
			link, err := d.SetSessionExternalParent(ctx, "replace", "manager")
			require.NoError(t, err)
			require.True(t, link.Applied)

			copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, replaceWrite("new transcript"))
			require.NoError(t, err)
			for _, id := range []string{"replace", copyID} {
				session, err := d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, coretest.Ptr("manager"), session.ParentSessionID, id)
				assert.Equal(t, "subagent", session.RelationshipType, id)
			}
			_, err = d.RestoreSession(ctx, copyID)
			require.NoError(t, err)
			link, err = d.GetSessionExternalParent(ctx, copyID)
			require.NoError(t, err)
			assert.True(t, link.Applied)
			exported, err := d.GetArtifactExportSession(ctx, copyID)
			require.NoError(t, err)
			assert.Nil(t, exported.ParentSessionID)
			assert.Equal(t, prior, exported.RelationshipType)
		})
	}
}

func TestReplaceSessionKeepingTrashedCopyRollsBack(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pinLoss bool
	}{
		{"invalid ordinals", false},
		{"pin loss after copy", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			before := seedReplaceSession(t, d)

			write := replaceWrite("first", "second")
			if tt.pinLoss {
				_, err := d.Writer().Exec(ctx, `CREATE TRIGGER reject_replacement_copy BEFORE INSERT ON messages
			WHEN NEW.session_id LIKE 'replace:replaced:%' AND EXISTS(SELECT 1 FROM messages WHERE session_id = 'replace' AND content = 'Changed pinned turn')
			BEGIN SELECT RAISE(ABORT, 'replacement rejected'); END`)
				require.NoError(t, err)
				write = replaceWrite("Changed pinned turn", "Changed reply")
				write.KeepTrashedCopyOnlyOnPinLoss = true
			} else {
				write.Messages[1].Ordinal = 0
			}
			_, err := d.ReplaceSessionKeepingTrashedCopy(ctx, write)
			require.Error(t, err)
			if tt.pinLoss {
				require.ErrorContains(t, err, "replacement rejected")
			}

			assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
			after, err := d.GetAllMessages(ctx, "replace")
			require.NoError(t, err)
			assert.Equal(t, before, after)
			pins, err := d.ListPinnedMessages(ctx, "replace", "")
			require.NoError(t, err)
			require.Len(t, pins, 2)
			assert.Equal(t, coretest.Ptr("note"), pins[0].Note)
		})
	}
}

func TestReplaceSessionKeepingTrashedCopyOnlyOnPinLoss(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	before := seedReplaceSession(t, d)
	write := replaceWrite(before[0].Content, before[1].Content, "Changed unpinned turn")
	write.Messages[0] = before[0]
	write.Messages[1] = before[1]
	write.KeepTrashedCopyOnlyOnPinLoss = true
	copyID, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
	require.NoError(t, err)
	assert.Empty(t, copyID)
	assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	pins, err := d.ListPinnedMessages(t.Context(), "replace", "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	assert.Equal(t, coretest.Ptr("note"), pins[0].Note)
	stored, err := d.GetAllMessages(t.Context(), "replace")
	require.NoError(t, err)
	require.Len(t, stored, 3)
	assert.Equal(t, "Changed unpinned turn", stored[2].Content)
}

func TestReplaceSessionKeepingTrashedCopyRefusals(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) {
		d := testDB(t)
		write := replaceWrite()
		write.Messages = seedReplaceSession(t, d)
		_, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
		require.ErrorIs(t, err, db.ErrReplaceUnchanged)
		assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	})
	t.Run("trashed", func(t *testing.T) {
		d := testDB(t)
		seedReplaceSession(t, d)
		require.NoError(t, d.SoftDeleteSession(t.Context(), "replace"))
		_, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), replaceWrite("first"))
		require.ErrorIs(t, err, db.ErrSessionTrashed)
		assert.Equal(t, []string{"replace"}, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	})
}

func TestReplaceSessionKeepingTrashedCopyPinIdentities(t *testing.T) {
	t.Parallel()
	msg := func(uuid, content string) db.Message {
		return db.Message{SourceUUID: uuid, Role: "user", Content: content, ContentLength: len(content)}
	}
	d := testDB(t)
	write := replaceWrite()
	write.Session.Agent = "claude-ai"
	write.Session.MessageCount = 2
	write.Messages = []db.Message{msg("a", "same"), msg("", "other")}
	for i := range write.Messages {
		write.Messages[i].SessionID = "replace"
		write.Messages[i].Ordinal = i
	}
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(t.Context(), "replace")
	require.NoError(t, err)
	for _, i := range []int{0, 1} {
		_, err := d.PinMessage(t.Context(), "replace", stored[i].ID, coretest.Ptr("saved note"))
		require.NoError(t, err)
	}
	write.Messages = []db.Message{msg("a", "other")}
	write.Session.MessageCount = 1
	write.KeepTrashedCopyOnlyOnPinLoss = true
	for i := range write.Messages {
		write.Messages[i].SessionID = "replace"
		write.Messages[i].Ordinal = i
	}
	copyID, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)
	pins, err := d.ListPinnedMessages(t.Context(), "replace", "")
	require.NoError(t, err)
	var ordinals []int
	for _, pin := range pins {
		ordinals = append(ordinals, pin.Ordinal)
		assert.Equal(t, coretest.Ptr("saved note"), pin.Note)
	}
	assert.Equal(t, []int{0}, ordinals)

	oldPins, err := d.ListPinnedMessages(t.Context(), copyID, "")
	require.NoError(t, err)
	require.Len(t, oldPins, 2)
	assert.Equal(t, coretest.Ptr("saved note"), oldPins[0].Note)
}

// A usage-only replace that only drops the trailing user turn leaves every retained row unchanged. The live pin survives because its row is untouched, and the trashed copy must carry it too.
func TestReplaceSessionKeepingTrashedCopyKeepsPinsWhenRetainedRowsUnchanged(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	ctx := t.Context()
	build := func(count int) db.SessionBatchWrite {
		write := replaceWrite("prompt", "reply", "follow-up")
		write.Messages = write.Messages[:count]
		write.Session.MessageCount = count
		write.Messages[1].Role = "assistant"
		write.Messages[1].Model = "model-a"
		write.Messages[1].TokenUsage = []byte(`{"input_tokens":10,"output_tokens":2}`)
		return write
	}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{build(3)})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, stored, 1, "usage-only storage keeps only the billed assistant row")
	_, err = d.PinMessage(ctx, "replace", stored[0].ID, coretest.Ptr("keep me"))
	require.NoError(t, err)

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, build(2))
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	live, err := d.ListPinnedMessages(ctx, "replace", "")
	require.NoError(t, err)
	require.Len(t, live, 1)
	copied, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copied, 1, "the trashed copy must keep the pin")
	assert.Equal(t, stored[0].Ordinal, copied[0].Ordinal)
	assert.Equal(t, live[0].Note, copied[0].Note, "usage-only storage may clear the note, but both sides must agree")
}

func TestReplaceSessionUsageOnlyKeepsPinnedUserPromptPlaceholderInTrashCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const id = "gptme:switch-usage-only"

	// Seed a full-text gptme session with a renamed title and a pin on the user prompt.
	seed := coretest.MessageCountWrite(id, 2)
	seed.Session.Agent = "gptme"
	seed.Messages[0].Role = "user"
	seed.Messages[0].Content = "private user prompt"
	seed.Messages[1].Role = "assistant"
	seed.Messages[1].Model = "gpt-5.4"
	seed.Messages[1].Content = "assistant reply"
	seed.Messages[1].TokenUsage = []byte(`{"input_tokens":10,"output_tokens":20}`)
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
	require.NoError(t, err)
	require.NoError(t, d.RenameSession(ctx, id, coretest.Ptr("Private Title")))
	stored, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	_, err = d.PinMessage(ctx, id, stored[0].ID, coretest.Ptr("private note"))
	require.NoError(t, err)

	// Switch the archive handle to usage-only storage and replace the session.
	// UsageOnlyMessages drops gptme user rows, so the Trash copy must retain a
	// content-free placeholder row at ordinal 0 with cleared title and note.
	d.SetArchiveContent(config.ArchiveContentUsage)
	next := coretest.MessageCountWrite(id, 2)
	next.Session.Agent = "gptme"
	next.Messages[0].Role = "user"
	next.Messages[0].Content = "rewritten prompt"
	next.Messages[1].Role = "assistant"
	next.Messages[1].Model = "gpt-5.4"
	next.Messages[1].Content = "rewritten reply"
	next.Messages[1].TokenUsage = []byte(`{"input_tokens":15,"output_tokens":25}`)
	next.KeepTrashedCopyOnlyOnPinLoss = true

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	copySess, err := d.GetArtifactExportSession(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, copySess)
	assert.Nil(t, copySess.DisplayName, "usage-only Trash copy must clear display_name")

	copyMsgs, err := d.GetAllMessages(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyMsgs, 2)
	assert.Equal(t, 0, copyMsgs[0].Ordinal)
	assert.Empty(t, copyMsgs[0].Content, "pinned prompt placeholder must be content-free")

	copyPins, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 1, "switching to usage-only storage must not lose a pinned user prompt from Trash")
	assert.Equal(t, 0, copyPins[0].Ordinal)
	assert.Nil(t, copyPins[0].Note, "usage-only Trash copy must clear pin notes")
}

// A replacement whose rows only gain source IDs keeps the live rows and their
// pins, and the trashed copy of the old transcript still gets the pins.
func TestReplaceSessionKeepingTrashedCopyWhenRowsGainSourceUUIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	before := seedReplaceSession(t, d)
	write := coretest.MessageCountWrite("replace", 3)
	write.Session.Agent = "chatgpt"
	write.Session.FilePath = coretest.Ptr("/exports/replace.json")
	write.Messages[1].HasToolUse = true
	write.Messages[1].ToolCalls = []db.ToolCall{{
		ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
		ResultContent: "build output", ResultContentLength: 12,
	}}
	for i := range write.Messages {
		write.Messages[i].SourceUUID = "native-" + string(rune('a'+i))
	}

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, write)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	live, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, live, 3)
	for i := range live {
		assert.Equal(t, before[i].ID, live[i].ID, "live row %d stays in place", i)
		assert.Equal(t, write.Messages[i].SourceUUID, live[i].SourceUUID)
	}
	livePins, err := d.ListPinnedMessages(ctx, "replace", "")
	require.NoError(t, err)
	assert.Len(t, livePins, 2)
	copyPins, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 2)
	assert.ElementsMatch(t, []int{0, 1}, []int{copyPins[0].Ordinal, copyPins[1].Ordinal})
	require.NotNil(t, copyPins[0].Note)
	assert.Equal(t, "note", *copyPins[0].Note)
}

func TestRewindCopyNotifications(t *testing.T) {
	for _, path := range []string{"artifact", "atomic", "stale"} {
		t.Run(path, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			const id = "peer~session"
			write := coretest.MessageCountWrite(id, 2)
			write.Session.Machine = "peer"
			_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
			require.NoError(t, err)
			msgs, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, id, msgs[1].ID, coretest.Ptr("local note"))
			require.NoError(t, err)
			usage := usagedb.New(d.DB)
			fill := &usagedb.UsageFillCoordinator{Archive: usage, Ctx: ctx}
			old := usage.UsageCache
			usage.UsageCache = &usagedb.UsageCacheManager{Generations: map[string]*usagedb.UsageCache{"test": {Fill: fill}}}
			defer func() { usage.UsageCache = old }()
			write = coretest.MessageCountWrite(id, 1)
			write.Session.Machine = "peer"
			write.KeepTrashedCopyOnlyOnPinLoss = path != "artifact"
			switch path {
			case "stale":
				_, err = d.Writer().Exec(ctx, "UPDATE sessions SET data_version = ? WHERE id = ?", db.CurrentDataVersion()-1, id)
				require.NoError(t, err)
				write.ReplaceMessages = false
				write.ReplaceIfStale = true
				_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{write})
			case "artifact":
				_, err = artifactdb.New(d.DB).ApplyArtifactImportedSession(ctx, artifactdb.ArtifactImportedSession{
					Origin: "peer", GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat("a", 64),
				}, write)
			case "atomic":
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
			}
			require.NoError(t, err)
			ids := coretest.TrashedSessionIDs(t, listingdb.New(d.DB))
			require.Len(t, ids, 1)
			pins, err := d.ListPinnedMessages(ctx, ids[0], "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, coretest.Ptr("local note"), pins[0].Note)
			assert.Contains(t, fill.Overflow, ids[0])
		})
	}
}

func TestPR5505ReconciliationRegressions(t *testing.T) {
	t.Parallel()
	t.Run("forge regenerated reply with different timestamp or tool ID keeps Trash copy", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			nextTS string
			nextID string
		}{
			{name: "different timestamp", nextTS: "2026-10-20T10:05:00Z", nextID: "call_1"},
			{name: "different tool call ID", nextTS: "2026-10-20T10:00:01Z", nextID: "call_2"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				d := testDB(t)
				d.SetArchiveContent(config.ArchiveContentUsage)
				ctx := t.Context()
				const id = "forge:regen-pin"
				seed := coretest.MessageCountWrite(id, 2)
				seed.Session.Agent = "forge"
				seed.Messages[0].Role, seed.Messages[0].Content = "user", "same prompt"
				seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "same reply"
				seed.Messages[1].Timestamp = "2026-10-20T10:00:01Z"
				seed.Messages[1].Model = "claude-sonnet-4-6"
				seed.Messages[1].TokenUsage = []byte(`{"input_tokens":100,"output_tokens":50}`)
				seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 50, true
				seed.Messages[1].ToolCalls = []db.ToolCall{{ToolUseID: "call_1", ToolName: "Bash", Category: "Bash"}}
				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
				require.NoError(t, err)
				stored, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, stored, 1)
				_, err = d.PinMessage(ctx, id, stored[0].ID, nil)
				require.NoError(t, err)

				next := coretest.MessageCountWrite(id, 2)
				next.Session.Agent = "forge"
				next.Messages[0].Role, next.Messages[0].Content = "user", "same prompt"
				next.Messages[1].Role, next.Messages[1].Content = "assistant", "same reply"
				next.Messages[1].Timestamp = tc.nextTS
				next.Messages[1].Model = "claude-sonnet-4-6"
				next.Messages[1].TokenUsage = []byte(`{"input_tokens":120,"output_tokens":60}`)
				next.Messages[1].OutputTokens, next.Messages[1].HasOutputTokens = 60, true
				next.Messages[1].ToolCalls = []db.ToolCall{{ToolUseID: tc.nextID, ToolName: "Bash", Category: "Bash"}}
				next.KeepTrashedCopyOnlyOnPinLoss = true
				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
				require.NoError(t, err)
				require.NotEmpty(t, copyID, "regenerated reply with distinct %s must create a Trash copy", tc.name)
				livePins, err := d.ListPinnedMessages(ctx, id, "")
				require.NoError(t, err)
				assert.Empty(t, livePins, "pin must not transfer to distinct replacement turn")
				copyPins, err := d.ListPinnedMessages(ctx, copyID, "")
				require.NoError(t, err)
				assert.Len(t, copyPins, 1)
			})
		}
	})

	t.Run("forge full to usage-only replacement with changed reply at same timestamp does not transfer pin", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "forge:policy-switch-edit"
		seed := coretest.MessageCountWrite(id, 2)
		seed.Session.Agent = "forge"
		seed.Messages[0].Role, seed.Messages[0].Content = "user", "original prompt"
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "original reply"
		seed.Messages[1].Timestamp = "2026-10-20T11:00:01Z"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":100,"output_tokens":50}`)
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 50, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[1].ID, nil)
		require.NoError(t, err)

		d.SetArchiveContent(config.ArchiveContentUsage)
		next := coretest.MessageCountWrite(id, 2)
		next.Session.Agent = "forge"
		next.Messages[0].Role, next.Messages[0].Content = "user", "original prompt"
		next.Messages[1].Role, next.Messages[1].Content = "assistant", "different reply"
		next.Messages[1].Timestamp = "2026-10-20T11:00:01Z"
		next.Messages[1].Model = "claude-sonnet-4-6"
		next.Messages[1].TokenUsage = []byte(`{"input_tokens":100,"output_tokens":50}`)
		next.Messages[1].OutputTokens, next.Messages[1].HasOutputTokens = 50, true
		next.KeepTrashedCopyOnlyOnPinLoss = true
		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)
		livePins, err := d.ListPinnedMessages(ctx, id, "")
		require.NoError(t, err)
		assert.Empty(t, livePins, "timestamp fallback must not override conflicting usage-turn identity")
	})

	t.Run("hermes and augure zero-primary live correction suppresses restored copy primary usage", func(t *testing.T) {
		t.Parallel()
		for _, agent := range []string{"hermes", "augure-desktop"} {
			t.Run(agent, func(t *testing.T) {
				t.Parallel()
				d := testDB(t)
				ctx := t.Context()
				id := agent + ":zero-primary"
				seed := coretest.MessageCountWrite(id, 2)
				seed.Session.Agent = agent
				seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "pinned reply"
				seed.UsageEvents = []db.UsageEvent{
					{
						Source: "session", Model: "claude-sonnet-4-6", ProviderID: "anthropic",
						DedupKey: "session:" + id + ":claude-sonnet-4-6", OutputTokens: 50,
						Cost: &money.Money{Microdollars: 10_000}, CostStatus: "exact", CostSource: "provider-reported",
						OccurredAt: "2026-10-21T10:00:00Z",
					},
					{
						Source: "session", Model: "claude-sonnet-4-6", ProviderID: "anthropic",
						DedupKey:     `ledger:"` + id + `":"claude-sonnet-4-6":"anthropic":"background":"route-1":"call-1"`,
						OutputTokens: 100, Cost: &money.Money{Microdollars: 20_000},
						CostStatus: "exact", CostSource: "provider-reported",
						OccurredAt: "2026-10-21T10:00:00Z",
					},
				}
				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
				require.NoError(t, err)
				stored, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				_, err = d.PinMessage(ctx, id, stored[1].ID, nil)
				require.NoError(t, err)

				// Rewind live to zero primary + 20 background on the same background route.
				next := coretest.MessageCountWrite(id, 1)
				next.Session.Agent = agent
				next.Messages[0].Role, next.Messages[0].Content = "user", "only prompt"
				next.UsageEvents = []db.UsageEvent{
					{
						Source: "session", Model: "claude-sonnet-4-6", ProviderID: "anthropic",
						DedupKey:     `ledger:"` + id + `":"claude-sonnet-4-6":"anthropic":"background":"route-1":"call-1"`,
						OutputTokens: 20, Cost: &money.Money{Microdollars: 4_000},
						CostStatus: "exact", CostSource: "provider-reported",
						OccurredAt: "2026-10-21T10:05:00Z",
					},
				}
				next.KeepTrashedCopyOnlyOnPinLoss = true
				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
				require.NoError(t, err)
				require.NotEmpty(t, copyID)

				_, err = d.RestoreSession(ctx, copyID)
				require.NoError(t, err)
				daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
					From: "2026-10-21", To: "2026-10-21", Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, 20, daily.Totals.OutputTokens)
				assert.Equal(t, int64(4_000), daily.Totals.TotalCost.Microdollars)
			})
		}
	})

	t.Run("codex-cloud live coverage-only row does not suppress restored copy plan report", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "codex-cloud:coverage-only-live"
		weekly := 1.5
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "codex-cloud"
		seed.Messages[3].Content = "pinned turn 2"
		seed.UsageEvents = []db.UsageEvent{
			{Source: "live", Model: "gpt-5.4", DedupKey: "turn-1", OutputTokens: 100, OccurredAt: "2026-10-22T10:00:00Z"},
			{Source: "live", Model: "gpt-5.4", DedupKey: "turn-2", OutputTokens: 200, OccurredAt: "2026-10-22T10:01:00Z"},
		}
		seed.PlanUsage = &db.SessionPlanUsage{
			HasPlanUsage: true, DataStatus: "available", DataAsOf: "2026-10-22T10:02:00Z",
			WeeklyPercent: &weekly, HasCoverage: true, LastCaptureAt: "2026-10-22T10:01:00Z",
		}
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, nil)
		require.NoError(t, err)

		next := coretest.MessageCountWrite(id, 2)
		next.Session.Agent = "codex-cloud"
		next.UsageEvents = []db.UsageEvent{seed.UsageEvents[0]}
		next.PlanUsage = &db.SessionPlanUsage{HasCoverage: true, LastCaptureAt: "2026-10-22T10:00:00Z"}
		next.KeepTrashedCopyOnlyOnPinLoss = true
		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		copyPlan, err := usagedb.New(d.DB).GetSessionPlanUsage(ctx, copyID)
		require.NoError(t, err)
		require.NotNil(t, copyPlan)
		assert.True(t, copyPlan.HasPlanUsage, "coverage-only live row must not hide the only plan report on a restored copy")
		require.NotNil(t, copyPlan.WeeklyPercent)
		assert.InDelta(t, 1.5, *copyPlan.WeeklyPercent, 1e-9)
	})

	t.Run("gptme exact copy charge reversibly suppresses overlapping unpriced live estimate", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		const id = "gptme:exact-vs-estimate"
		ord1 := 1
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "gptme"
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "shared priced reply"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].Timestamp = "2026-10-23T10:00:01Z"
		seed.Messages[3].Role, seed.Messages[3].Content = "assistant", "pinned rewound reply"
		seed.Messages[3].Model = "claude-sonnet-4-6"
		seed.Messages[3].Timestamp = "2026-10-23T10:01:01Z"
		seed.UsageEvents = []db.UsageEvent{
			{
				MessageOrdinal: &ord1, Source: "message", Model: "claude-sonnet-4-6",
				InputTokens: 1000, OutputTokens: 100, Cost: &money.Money{Microdollars: 12_345},
				CostStatus: "exact", CostSource: "provider-reported",
				OccurredAt: "2026-10-23T10:00:01Z", DedupKey: "gptme:msg:1",
			},
		}
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 100, true
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, nil)
		require.NoError(t, err)

		// Rewrite drops provider price on turn 1 (falls back to unpriced messages.token_usage)
		// and rewinds pinned turn 2.
		next := coretest.MessageCountWrite(id, 2)
		next.Session.Agent = "gptme"
		next.Messages[1].Role, next.Messages[1].Content = "assistant", "shared priced reply"
		next.Messages[1].Model = "claude-sonnet-4-6"
		next.Messages[1].Timestamp = "2026-10-23T10:00:01Z"
		next.Messages[1].TokenUsage = []byte(`{"input_tokens":1000,"output_tokens":100}`)
		next.Messages[1].OutputTokens, next.Messages[1].HasOutputTokens = 100, true
		next.Session.TotalOutputTokens, next.Session.HasTotalOutputTokens = 100, true
		next.ReplaceMessages = true
		next.KeepTrashedCopyOnlyOnPinLoss = true
		_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{next})
		require.NoError(t, err)
		trashedIDs := coretest.TrashedSessionIDs(t, listingdb.New(d.DB))
		require.Len(t, trashedIDs, 1)
		copyID := trashedIDs[0]

		// Restoring the copy counts turn 1 ONCE using the exact provider charge.
		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-23", To: "2026-10-23", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens, "exact copy charge and live unpriced estimate must not double-count")
		assert.Equal(t, int64(12_345), daily.Totals.TotalCost.Microdollars)

		// Trashing/deleting the copy restores the live unpriced estimate.
		require.NoError(t, d.DeleteSession(ctx, copyID))
		dailyAfterDelete, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-23", To: "2026-10-23", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 100, dailyAfterDelete.Totals.OutputTokens, "deleting the priced copy must restore live's unpriced estimate")
	})

	t.Run("gptme current-version timezone change between parses deduplicates shared turn", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		ctx := t.Context()
		salt, err := d.GetOrCreateArchiveSalt(ctx)
		require.NoError(t, err)
		const id = "gptme:current-tz-change"

		// Initial parse in UTC-4: naive 10:00:01 -> 14:00:01Z, naive 10:01:01 -> 14:01:01Z.
		seed := coretest.MessageCountWrite(id, 4)
		seed.Session.Agent = "gptme"
		seed.DataVersion = db.CurrentDataVersion()
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "shared reply"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].Timestamp = "2026-10-24T14:00:01Z"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":1000,"output_tokens":100}`)
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 100, true
		seed.Messages[3].Role, seed.Messages[3].Content = "assistant", "pinned reply"
		seed.Messages[3].Model = "claude-sonnet-4-6"
		seed.Messages[3].Timestamp = "2026-10-24T14:01:01Z"
		seed.Messages[3].TokenUsage = []byte(`{"input_tokens":2000,"output_tokens":200}`)
		seed.Messages[3].OutputTokens, seed.Messages[3].HasOutputTokens = 200, true
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 300, true
		seed.GptmeTimestampEvidence = db.BuildGptmeTimestampEvidence([]parser.GptmeTimestampObservation{
			{Role: parser.RoleAssistant, UTC: "2026-10-24T14:00:01Z", Pre262UTC: "2026-10-24T10:00:01Z", Content: "shared reply"},
			{Role: parser.RoleAssistant, UTC: "2026-10-24T14:01:01Z", Pre262UTC: "2026-10-24T10:01:01Z", Content: "pinned reply"},
		}, salt)
		_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = d.PinMessage(ctx, id, stored[3].ID, nil)
		require.NoError(t, err)

		// Second parse on same CurrentDataVersion in UTC: naive 10:00:01 -> 10:00:01Z, turn 2 rewound.
		next := coretest.MessageCountWrite(id, 2)
		next.Session.Agent = "gptme"
		next.DataVersion = db.CurrentDataVersion()
		next.Messages[1].Role, next.Messages[1].Content = "assistant", "shared reply"
		next.Messages[1].Model = "claude-sonnet-4-6"
		next.Messages[1].Timestamp = "2026-10-24T10:00:01Z"
		next.Messages[1].TokenUsage = []byte(`{"input_tokens":1000,"output_tokens":100}`)
		next.Messages[1].OutputTokens, next.Messages[1].HasOutputTokens = 100, true
		next.Session.TotalOutputTokens, next.Session.HasTotalOutputTokens = 100, true
		next.GptmeTimestampEvidence = db.BuildGptmeTimestampEvidence([]parser.GptmeTimestampObservation{
			{Role: parser.RoleAssistant, UTC: "2026-10-24T10:00:01Z", Pre262UTC: "2026-10-24T10:00:01Z", Content: "shared reply"},
		}, salt)
		next.KeepTrashedCopyOnlyOnPinLoss = true
		copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, next)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		_, err = d.RestoreSession(ctx, copyID)
		require.NoError(t, err)
		daily, err := usagedb.New(d.DB).GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-24", To: "2026-10-24", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 300, daily.Totals.OutputTokens, "shared naive turn across UTC-4 -> UTC switch must not double-count")
	})
}

func TestGptmeUTCPlus4TimezoneUpgradePinNoMigration(t *testing.T) {
	origLocal := time.Local                      //nolint:forbidigo // test simulates UTC+4 local timezone for gptme v261->v262 pin migration
	time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // test simulates UTC+4 local timezone for gptme v261->v262 pin migration
	defer func() {
		time.Local = origLocal //nolint:forbidigo // restore local timezone after test
	}()

	const salt = "0123456789abcdef0123456789abcdef"
	ev := db.BuildGptmeTimestampEvidence([]parser.GptmeTimestampObservation{
		{Role: parser.RoleUser, UTC: "2026-10-25T06:00:00Z", Pre262UTC: "2026-10-25T10:00:00Z", Content: "repeat"},
		{Role: parser.RoleAssistant, UTC: "2026-10-25T06:00:01Z", Pre262UTC: "2026-10-25T10:00:01Z", Content: "ok"},
		{Role: parser.RoleUser, UTC: "2026-10-25T10:00:00Z", IsExplicit: true, Content: "repeat"},
		{Role: parser.RoleAssistant, UTC: "2026-10-25T10:00:01Z", IsExplicit: true, Content: "ok"},
	}, salt)

	// Full mode with repeated prompt: both assistant and user pins stay on ordinals 1 and 0.
	oldFull := []db.Message{
		{Ordinal: 0, Role: "user", Content: "repeat", Timestamp: "2026-10-25T10:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: "ok", Timestamp: "2026-10-25T10:00:01Z"},
	}
	newFull := []db.Message{
		{Ordinal: 0, Role: "user", Content: "repeat", Timestamp: "2026-10-25T06:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: "ok", Timestamp: "2026-10-25T06:00:01Z"},
		{Ordinal: 2, Role: "user", Content: "repeat", Timestamp: "2026-10-25T10:00:00Z"},
		{Ordinal: 3, Role: "assistant", Content: "ok", Timestamp: "2026-10-25T10:00:01Z"},
	}
	gotAsst, ok := db.MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
		oldFull, newFull, 1, "assistant", "ok", "2026-10-25T10:00:01Z", true, false, ev, salt,
	)
	require.True(t, ok)
	assert.Equal(t, 1, gotAsst.Ordinal, "assistant pin must stay on ordinal 1")

	gotUser, ok := db.MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
		oldFull, newFull, 0, "user", "repeat", "2026-10-25T10:00:00Z", true, false, ev, salt,
	)
	require.True(t, ok)
	assert.Equal(t, 0, gotUser.Ordinal, "user pin must stay on ordinal 0")

	// Usage-only mode (empty content): assistant pin stays on ordinal 1.
	oldUsage := []db.Message{
		{Ordinal: 1, Role: "assistant", Content: "", Timestamp: "2026-10-25T10:00:01Z"},
	}
	newUsage := []db.Message{
		{Ordinal: 1, Role: "assistant", Content: "", Timestamp: "2026-10-25T06:00:01Z"},
		{Ordinal: 3, Role: "assistant", Content: "", Timestamp: "2026-10-25T10:00:01Z"},
	}
	gotUsage, ok := db.MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
		oldUsage, newUsage, 1, "assistant", "", "2026-10-25T10:00:01Z", true, true, ev, salt,
	)
	require.True(t, ok)
	assert.Equal(t, 1, gotUsage.Ordinal, "usage-only assistant pin must stay on ordinal 1")
}
