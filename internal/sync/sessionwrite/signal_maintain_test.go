package sessionwrite

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/signals"
)

// fakeSignalQuery is a minimal in-memory db.SignalQuery for maintainer
// unit tests. It lets the maintainer run without a live transaction.
type fakeSignalQuery struct {
	sess      *db.Session
	state     db.SessionSignalState
	hasState  bool
	revision  string
	callFacts []db.ToolCallSignalFact
	// callEvents is the call's full stored history, returned by
	// CallResultEvents. inserted maps a tool_use_id to the events this
	// transaction inserted, returned by InsertedResultEvents.
	callEvents          []db.ToolResultEvent
	inserted            map[db.ToolCallPosition][]db.ToolResultEvent
	updatedUsageOrdinal map[int]bool
	requestedPositions  []db.ToolCallPosition
}

func (f *fakeSignalQuery) Session(context.Context) (*db.Session, error) {
	return f.sess, nil
}

func (f *fakeSignalQuery) TranscriptRevision(context.Context) (string, error) {
	return f.revision, nil
}

func (f *fakeSignalQuery) SignalState(
	context.Context,
) (db.SessionSignalState, bool, error) {
	return f.state, f.hasState, nil
}

func (f *fakeSignalQuery) TrailingToolCalls(
	context.Context, int,
) ([]db.ToolCallSignalFact, error) {
	return nil, nil
}

func (f *fakeSignalQuery) ToolCallsByPosition(
	_ context.Context, positions []db.ToolCallPosition,
) ([]db.ToolCallSignalFact, error) {
	f.requestedPositions = append([]db.ToolCallPosition(nil), positions...)
	// Like the real query, return only the stored facts at requested positions.
	var facts []db.ToolCallSignalFact
	for _, fact := range f.callFacts {
		if slices.Contains(positions, db.ToolCallPosition{MessageOrdinal: fact.MessageOrdinal, CallIndex: fact.CallIndex}) {
			facts = append(facts, fact)
		}
	}
	return facts, nil
}

func (f *fakeSignalQuery) CallResultEvents(
	context.Context, int, int,
) ([]db.ToolResultEvent, error) {
	return f.callEvents, nil
}

func (f *fakeSignalQuery) InsertedResultEvents(
	position db.ToolCallPosition,
) []db.ToolResultEvent {
	return f.inserted[position]
}

func (f *fakeSignalQuery) MessageTokenUsageUpdated(ordinal int) bool {
	return f.updatedUsageOrdinal[ordinal]
}

// newTestMaintainer builds a maintainer stamped with the current quality
// and secrets rules versions, mirroring newIncrementalSignalMaintainer.
func newTestMaintainer(
	preWriteRevision, preWriteSecretsVersion string, appended []db.Message,
) *incrementalSignalMaintainer {
	return &incrementalSignalMaintainer{
		sessionID:              "s1",
		appended:               appended,
		preWriteRevision:       preWriteRevision,
		preWriteSecretsVersion: preWriteSecretsVersion,
		qualitySignalVersion:   db.CurrentQualitySignalVersion,
		secretsRulesVersion:    secrets.DefiniteRulesVersion(),
	}
}

func currentStateBlob(t *testing.T) []byte {
	t.Helper()
	state := signals.SeedIncrementalState(
		nil, nil, "", "", nil, nil, 0, 0, 0,
	)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)
	return blob
}

// TestIncrementalMaintainerDeclinesStaleVersions pins the version gate: a
// state or session whose quality/secret versions are not current must
// decline (nil delta) so the debounced full recompute reseeds — even when
// the stored state and session versions agree with each other but are both
// stale.
func TestIncrementalMaintainerDeclinesStaleVersions(t *testing.T) {
	blob := currentStateBlob(t)
	cases := []struct {
		name            string
		sessQuality     int
		preWriteSecrets string
		storedSignal    int
	}{
		{
			name:            "both versions stale but equal",
			sessQuality:     db.CurrentQualitySignalVersion - 1,
			preWriteSecrets: secrets.DefiniteRulesVersion(),
			storedSignal:    db.CurrentQualitySignalVersion - 1,
		},
		{
			name:            "stale stored signal version",
			sessQuality:     db.CurrentQualitySignalVersion,
			preWriteSecrets: secrets.DefiniteRulesVersion(),
			storedSignal:    db.CurrentQualitySignalVersion - 1,
		},
		{
			name:            "stale session quality version",
			sessQuality:     db.CurrentQualitySignalVersion - 1,
			preWriteSecrets: secrets.DefiniteRulesVersion(),
			storedSignal:    db.CurrentQualitySignalVersion,
		},
		{
			name:            "stale pre-write secrets version",
			sessQuality:     db.CurrentQualitySignalVersion,
			preWriteSecrets: "stale-secrets-version",
			storedSignal:    db.CurrentQualitySignalVersion,
		},
		{
			name:            "un-stamped pre-write secrets version",
			sessQuality:     db.CurrentQualitySignalVersion,
			preWriteSecrets: "",
			storedSignal:    db.CurrentQualitySignalVersion,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestMaintainer("rev", tc.preWriteSecrets, nil)
			q := &fakeSignalQuery{
				sess: &db.Session{
					QualitySignalVersion: tc.sessQuality,
				},
				state: db.SessionSignalState{
					State:              blob,
					TranscriptRevision: "rev",
					SignalVersion:      tc.storedSignal,
				},
				hasState: true,
				revision: "rev",
			}
			delta, err := m.MaintainTx(t.Context(), q)
			require.NoError(t, err)
			assert.Nil(t, delta, "stale versions must decline")
		})
	}
}

// TestIncrementalMaintainerProceedsCurrentVersions pins the positive case:
// with a current transcript revision, current quality version, and current
// secrets rules version, the maintainer must produce a delta.
func TestIncrementalMaintainerProceedsCurrentVersions(t *testing.T) {
	t.Parallel()
	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
	q := &fakeSignalQuery{
		sess: &db.Session{
			QualitySignalVersion: db.CurrentQualitySignalVersion,
		},
		state: db.SessionSignalState{
			State:              currentStateBlob(t),
			TranscriptRevision: "rev",
			SignalVersion:      db.CurrentQualitySignalVersion,
		},
		hasState: true,
		revision: "rev",
	}
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta,
		"current versions with a matching revision must proceed")
}

func TestIncrementalMaintainerScansOnlyInsertedResultEvents(t *testing.T) {
	const newContent = "new AKIA7QHWN2DKR4FYPLJM"
	const oldContent = "old output that must not be rescanned"

	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
	m.resultUpdates = []db.ToolCallResultUpdate{{
		ToolUseID: "call_0",
		Position:  db.ToolCallPosition{MessageOrdinal: 0, CallIndex: 0},
	}}
	state := signals.SeedIncrementalState(
		[]signals.ToolCallRow{{
			ToolName:       "exec_command",
			Category:       "Bash",
			InputJSON:      "{}",
			ResultContent:  oldContent,
			MessageOrdinal: 0,
			CallIndex:      0,
			EventStatus:    "completed",
		}},
		nil, "", "", nil, nil, 0, 0, 0,
	)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)
	q := &fakeSignalQuery{
		sess: &db.Session{
			QualitySignalVersion: db.CurrentQualitySignalVersion,
		},
		state: db.SessionSignalState{
			State:              blob,
			TranscriptRevision: "rev",
			SignalVersion:      db.CurrentQualitySignalVersion,
		},
		hasState: true,
		revision: "rev",
		callFacts: []db.ToolCallSignalFact{{
			MessageOrdinal: 0,
			CallIndex:      0,
			ToolName:       "exec_command",
			Category:       "Bash",
			InputJSON:      "{}",
			ResultContent:  newContent,
			ToolUseID:      "call_0",
			EventStatus:    "completed",
		}},
		callEvents: []db.ToolResultEvent{{
			ToolUseID:     "call_0",
			Source:        "function_call_output",
			Content:       oldContent,
			ContentLength: len(oldContent),
			EventIndex:    0,
		}},
		inserted: map[db.ToolCallPosition][]db.ToolResultEvent{
			{MessageOrdinal: 0, CallIndex: 0}: {{
				ToolUseID:     "call_0",
				Source:        "function_call_output",
				Content:       newContent,
				ContentLength: len(newContent),
				EventIndex:    1,
			}},
		},
	}

	scanBytesBefore := SecretScanBytes()
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta)
	scanned := SecretScanBytes() - scanBytesBefore
	assert.LessOrEqual(t, scanned, int64(len(newContent)),
		"the maintainer must scan only the newly inserted result events")

	var newEventFindings int
	for _, finding := range delta.InsertFindings {
		if finding.EventIndex != nil && *finding.EventIndex == 1 {
			newEventFindings++
		}
	}
	assert.Equal(t, 1, newEventFindings,
		"the inserted event's finding must land with its real index")
}

func TestIncrementalMaintainerTargetsDuplicateCallIDOccurrence(t *testing.T) {
	t.Parallel()
	first := db.ToolCallPosition{MessageOrdinal: 0, CallIndex: 0}
	second := db.ToolCallPosition{MessageOrdinal: 1, CallIndex: 0}
	state := signals.SeedIncrementalState(
		[]signals.ToolCallRow{
			{
				ToolName: "exec_command", Category: "Bash", InputJSON: `{}`,
				ResultContent: "ok", MessageOrdinal: first.MessageOrdinal,
				CallIndex: first.CallIndex,
			},
			{
				ToolName: "exec_command", Category: "Bash", InputJSON: `{}`,
				ResultContent: "ok", MessageOrdinal: second.MessageOrdinal,
				CallIndex: second.CallIndex,
			},
		},
		nil, "", "", nil, nil, 0, 0, 0,
	)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)

	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
	m.resultUpdates = []db.ToolCallResultUpdate{{
		ToolUseID: "reused-call",
		Position:  second,
	}}
	q := &fakeSignalQuery{
		sess: &db.Session{
			QualitySignalVersion: db.CurrentQualitySignalVersion,
		},
		state: db.SessionSignalState{
			State:              blob,
			TranscriptRevision: "rev",
			SignalVersion:      db.CurrentQualitySignalVersion,
		},
		hasState: true,
		revision: "rev",
		// Return both reused-ID facts in the opposite order. The maintainer
		// must select by occurrence coordinates rather than whichever raw ID
		// happens to win a map assignment.
		callFacts: []db.ToolCallSignalFact{
			{
				MessageOrdinal: second.MessageOrdinal,
				CallIndex:      second.CallIndex,
				ToolName:       "exec_command",
				Category:       "Bash",
				InputJSON:      `{}`,
				ResultContent:  "failed",
				EventStatus:    "errored",
				ToolUseID:      "reused-call",
			},
			{
				MessageOrdinal: first.MessageOrdinal,
				CallIndex:      first.CallIndex,
				ToolName:       "exec_command",
				Category:       "Bash",
				InputJSON:      `{}`,
				ResultContent:  "ok",
				ToolUseID:      "reused-call",
			},
		},
	}

	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta)
	assert.Equal(t, []db.ToolCallPosition{second}, q.requestedPositions)
	assert.Equal(t, 1, delta.Update.ToolFailureSignalCount,
		"only the targeted reused-ID occurrence should become a failure")
}

func TestIncrementalMaintainerSkipsZeroUsage(t *testing.T) {
	state := signals.SeedIncrementalState(nil, nil, "", "", nil, nil, 0, 1000, 3)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)
	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), []db.Message{
		{Ordinal: 5, Role: "assistant", HasContextTokens: true},
	})
	m.messageUsageUpdates = []db.MessageTokenUsageUpdate{{Ordinal: 4, HasContextTokens: true}}
	q := &fakeSignalQuery{
		sess:     &db.Session{QualitySignalVersion: db.CurrentQualitySignalVersion},
		state:    db.SessionSignalState{State: blob, TranscriptRevision: "rev", SignalVersion: db.CurrentQualitySignalVersion},
		hasState: true, revision: "rev", updatedUsageOrdinal: map[int]bool{4: true},
	}
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta)
	assert.Zero(t, delta.Update.CompactionCount)
	var next signals.IncrementalState
	require.NoError(t, next.UnmarshalBinary(delta.State.State))
	assert.Equal(t, 1000, next.LastValidTokens)
	assert.Equal(t, 3, next.LastValidTokensOrdinal)
}

// TestIncrementalMaintainerCompactionExplicitBoundaryParity pins parity
// between the full compute and the incremental fold for compaction count:
// an explicit compact boundary suppresses token-drop compactions, so a
// session with both must count only the boundary.
func TestIncrementalMaintainerCompactionExplicitBoundaryParity(t *testing.T) {
	boundary := db.Message{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		IsCompactBoundary: true,
	}
	preCtx := db.Message{
		SessionID: "s1", Ordinal: 1, Role: "assistant",
		HasContextTokens: true, ContextTokens: 1000,
	}
	drop := db.Message{
		SessionID: "s1", Ordinal: 2, Role: "assistant",
		HasContextTokens: true, ContextTokens: 500,
	}

	t.Run("explicit boundary suppresses token drop", func(t *testing.T) {
		full := ComputeSignalsFromMessages(
			db.Session{}, []db.Message{boundary, preCtx, drop},
		)
		require.Equal(t, 1, full.CompactionCount)

		state := signals.SeedIncrementalState(
			nil, []int{0}, "", "", nil, nil, 0, 1000, 1,
		)
		blob, err := state.MarshalBinary()
		require.NoError(t, err)

		m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), []db.Message{drop})
		q := &fakeSignalQuery{
			sess: &db.Session{
				CompactionCount:      1,
				QualitySignalVersion: db.CurrentQualitySignalVersion,
			},
			state: db.SessionSignalState{
				State:              blob,
				TranscriptRevision: "rev",
				SignalVersion:      db.CurrentQualitySignalVersion,
			},
			hasState: true,
			revision: "rev",
		}
		delta, err := m.MaintainTx(t.Context(), q)
		require.NoError(t, err)
		require.NotNil(t, delta)
		assert.Equal(t, full.CompactionCount, delta.Update.CompactionCount,
			"explicit boundaries must suppress token-drop compactions")
	})

	t.Run("no boundary counts token drop", func(t *testing.T) {
		full := ComputeSignalsFromMessages(
			db.Session{}, []db.Message{preCtx, drop},
		)
		require.Equal(t, 1, full.CompactionCount)

		state := signals.SeedIncrementalState(
			nil, nil, "", "", nil, nil, 0, 1000, 1,
		)
		blob, err := state.MarshalBinary()
		require.NoError(t, err)

		m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), []db.Message{drop})
		q := &fakeSignalQuery{
			sess: &db.Session{
				QualitySignalVersion: db.CurrentQualitySignalVersion,
			},
			state: db.SessionSignalState{
				State:              blob,
				TranscriptRevision: "rev",
				SignalVersion:      db.CurrentQualitySignalVersion,
			},
			hasState: true,
			revision: "rev",
		}
		delta, err := m.MaintainTx(t.Context(), q)
		require.NoError(t, err)
		require.NotNil(t, delta)
		assert.Equal(t, full.CompactionCount, delta.Update.CompactionCount,
			"without a boundary the token drop must still be counted")
	})
}

// TestIncrementalMaintainerDeclinesOutOfOrderLateUsage pins the guard for
// a resumed Codex tail whose token_count targets an assistant message
// earlier than one that already carries usage: a later sync can already
// have resolved a chronologically-later assistant's usage (via the
// in-memory backward-walk ApplyTokenUsageToLastAssistant performs when
// multiple token_count events land in one parse) before an earlier
// assistant's own token_count -- appearing later in the file -- is ever
// read. Folding that late update forward would treat an older
// measurement as newer and corrupt compaction detection. The maintainer
// must decline (nil, nil) so the caller falls back to a full recompute.
func TestIncrementalMaintainerDeclinesOutOfOrderLateUsage(t *testing.T) {
	t.Parallel()
	for _, tokens := range []int{0, 1000} {
		t.Run(strconv.Itoa(tokens), func(t *testing.T) {
			t.Parallel()
			state := signals.SeedIncrementalState(
				nil, nil, "", "", nil, nil, 0, tokens, 5,
			)
			blob, err := state.MarshalBinary()
			require.NoError(t, err)

			m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
			m.messageUsageUpdates = []db.MessageTokenUsageUpdate{{
				Ordinal: 3, ContextTokens: 200, HasContextTokens: true,
			}}
			q := &fakeSignalQuery{
				sess: &db.Session{
					QualitySignalVersion: db.CurrentQualitySignalVersion,
				},
				state: db.SessionSignalState{
					State:              blob,
					TranscriptRevision: "rev",
					SignalVersion:      db.CurrentQualitySignalVersion,
				},
				hasState:            true,
				revision:            "rev",
				updatedUsageOrdinal: map[int]bool{3: true},
			}
			delta, err := m.MaintainTx(t.Context(), q)
			require.NoError(t, err)
			assert.Nil(t, delta,
				"a late usage update targeting an ordinal at or before the "+
					"recorded last measurement must decline, not fold out of order")
		})
	}
}

// TestIncrementalMaintainerAppliesInOrderLateUsage is the companion
// positive case: a late usage update targeting an ordinal after the
// recorded last measurement folds normally and advances both the token
// value and its ordinal in the persisted compact state.
func TestIncrementalMaintainerAppliesInOrderLateUsage(t *testing.T) {
	t.Parallel()
	state := signals.SeedIncrementalState(
		nil, nil, "", "", nil, nil, 0, 1000, 3,
	)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)

	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
	m.messageUsageUpdates = []db.MessageTokenUsageUpdate{{
		Ordinal: 5, ContextTokens: 200, HasContextTokens: true,
	}}
	q := &fakeSignalQuery{
		sess: &db.Session{
			QualitySignalVersion: db.CurrentQualitySignalVersion,
		},
		state: db.SessionSignalState{
			State:              blob,
			TranscriptRevision: "rev",
			SignalVersion:      db.CurrentQualitySignalVersion,
		},
		hasState:            true,
		revision:            "rev",
		updatedUsageOrdinal: map[int]bool{5: true},
	}
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta,
		"a late usage update after the recorded last measurement must fold")
	assert.Equal(t, 1, delta.Update.CompactionCount,
		"the 1000->200 drop must be detected as a compaction")

	var next signals.IncrementalState
	require.NoError(t, next.UnmarshalBinary(delta.State.State))
	assert.Equal(t, 200, next.LastValidTokens)
	assert.Equal(t, 5, next.LastValidTokensOrdinal)
}

// TestIncrementalMaintainerContextPressureSessionPeakParity pins parity
// for context pressure when the session-level peak exceeds per-message
// maxima: both paths must feed sess.PeakContextTokens into
// ComputeContextPressure and land the same ContextPressureMax.
func TestIncrementalMaintainerContextPressureSessionPeakParity(t *testing.T) {
	t.Parallel()
	const model = "claude-sonnet-4-5"
	sess := db.Session{
		PeakContextTokens:    200_000,
		HasPeakContextTokens: true,
		QualitySignalVersion: db.CurrentQualitySignalVersion,
		SecretsRulesVersion:  secrets.DefiniteRulesVersion(),
	}
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant", Model: model,
		HasContextTokens: true, ContextTokens: 1000,
	}}
	full := ComputeSignalsFromMessages(sess, msgs)
	require.NotNil(t, full.ContextPressureMax)

	state := signals.SeedIncrementalState(
		nil, nil, "", "",
		map[string]int{model: 1}, map[string]int{model: 0}, 1, 0, 0,
	)
	blob, err := state.MarshalBinary()
	require.NoError(t, err)

	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
	q := &fakeSignalQuery{
		sess: &sess,
		state: db.SessionSignalState{
			State:              blob,
			TranscriptRevision: "rev",
			SignalVersion:      db.CurrentQualitySignalVersion,
		},
		hasState: true,
		revision: "rev",
	}
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta)
	require.NotNil(t, delta.Update.ContextPressureMax)
	assert.Equal(t, full.ContextPressureMax, delta.Update.ContextPressureMax,
		"session-level peak must feed context pressure in both paths")
}

func TestCloneCountsNilReturnsWritableMap(t *testing.T) {
	t.Parallel()
	counts := cloneCounts(nil)
	require.NotNil(t, counts)
	counts["gpt-test"] = 1
	require.Equal(t, 1, counts["gpt-test"])
}

func TestIncrementalMaintainerIgnoresToolResultFinalRole(t *testing.T) {
	t.Parallel()
	m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "assistant", Content: "Done."},
		{SessionID: "s1", Ordinal: 1, Role: "user", SourceSubtype: parser.SourceSubtypeToolResult},
		{SessionID: "s1", Ordinal: 2, Role: "user", Content: "/exit", SourceSubtype: parser.SourceSubtypeLocalCommand},
	})
	q := &fakeSignalQuery{
		sess:     &db.Session{QualitySignalVersion: db.CurrentQualitySignalVersion},
		state:    db.SessionSignalState{State: currentStateBlob(t), TranscriptRevision: "rev", SignalVersion: db.CurrentQualitySignalVersion},
		hasState: true, revision: "rev",
	}
	delta, err := m.MaintainTx(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, delta)
	assert.Equal(t, "assistant", delta.Update.EndedWithRole)
}

func TestIncrementalMaintainerSequenceMetadataAndUnknown(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"Read", "Grep", "Glob"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			calls := []signals.ToolCallRow{{MessageOrdinal: 0, ToolName: "Grep", Category: "Grep", ResultContent: "No matches found"}, {MessageOrdinal: 1, ToolName: tool, Category: tool, ResultContent: "[image]", ResultContentUnknown: true}}
			state := signals.SeedIncrementalState(calls, nil, "", "", nil, nil, 0, 0, 0)
			blob, err := state.MarshalBinary()
			require.NoError(t, err)
			q := &fakeSignalQuery{sess: &db.Session{QualitySignalVersion: db.CurrentQualitySignalVersion, TerminationStatus: new("clean")}, state: db.SessionSignalState{State: blob, TranscriptRevision: "rev", SignalVersion: db.CurrentQualitySignalVersion}, hasState: true, revision: "rev"}
			m := newTestMaintainer("rev", secrets.DefiniteRulesVersion(), nil)
			delta, err := m.MaintainTx(t.Context(), q)
			require.NoError(t, err)
			require.NotNil(t, delta)
			require.Len(t, delta.ToolObservations, 2)
			assert.Equal(t, "unknown", *delta.ToolObservations[0].SequenceEnding)
			assert.Equal(t, "unknown", *delta.ToolObservations[1].Outcome)
			q.callFacts = []db.ToolCallSignalFact{{MessageOrdinal: 1, ToolName: tool, Category: tool, ResultContentLength: 7, EventStatus: "completed", ToolUseID: "late-call"}}
			m.resultUpdates = []db.ToolCallResultUpdate{{ToolUseID: "late-call", Position: db.ToolCallPosition{MessageOrdinal: 1}}}
			delta, err = m.MaintainTx(t.Context(), q)
			require.NoError(t, err)
			require.NotNil(t, delta)
			assert.Equal(t, []db.ToolCallPosition{{MessageOrdinal: 1}}, q.requestedPositions)
			assert.Equal(t, "unknown", *delta.ToolObservations[1].Outcome)
			assert.Equal(t, "unknown", *delta.ToolObservations[0].SequenceEnding)
			full, _ := ComputeSignalsAndSecrets(*q.sess, []db.Message{{Ordinal: 0, ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", ResultContent: "No matches found"}}}, {Ordinal: 1, ToolCalls: []db.ToolCall{{ToolName: tool, Category: tool, ResultContentLength: 7, ResultEvents: []db.ToolResultEvent{{Status: "completed", ContentLength: 7}}}}}})
			assert.Equal(t, full.ToolObservations[1].Outcome, *delta.ToolObservations[1].Outcome)
			assert.Equal(t, full.ToolObservations[0].SequenceEnding, delta.ToolObservations[0].SequenceEnding)
		})
	}
}
