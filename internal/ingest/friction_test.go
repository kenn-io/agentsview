package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexNestedFailuresAreIndividualFrictionErrors(t *testing.T) {
	t.Parallel()
	var msgs []db.Message
	for i := range 3 {
		msgs = append(msgs, db.Message{
			Ordinal: i, Role: "system", IsSystem: true, SourceSubtype: parser.SourceSubtypeCodexCommandFailure,
			ToolCalls: []db.ToolCall{{
				ToolName: "exec_command", Category: "Bash", InputJSON: `{"cmd":"make check"}`,
				ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: "Exit code: 2"}},
			}},
		})
	}
	u, err := ComputeSessionFriction(db.Session{ID: "s", Agent: "codex"}, msgs, nil, FrictionOptions{})
	require.NoError(t, err)
	require.Len(t, u.Findings, 3)
	for _, finding := range u.Findings {
		assert.Equal(t, string(friction.KindError), finding.Kind)
	}
}

func TestComputeSessionFrictionBoundsErrorFindingText(t *testing.T) {
	const sessionID = "long-error"
	longError := strings.Repeat("日", friction.MaxErrorMessageLength+1)
	update, err := ComputeSessionFriction(db.Session{
		ID: sessionID, Project: "project", Machine: "local", Agent: "claude",
	}, []db.Message{{
		SessionID: sessionID, Ordinal: 1, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash",
			ResultEvents: []db.ToolResultEvent{{
				Status: "errored", Content: longError,
			}},
		}},
	}}, nil, FrictionOptions{})
	require.NoError(t, err)
	require.Len(t, update.Findings, 1)

	finding := update.Findings[0]
	wantText := strings.Repeat("日", friction.MaxErrorMessageLength) + " … [truncated]"
	wantTitle := "[friction/error] Bash: " + strings.Repeat("日", 80)
	assert.Equal(t, wantText, finding.Text)
	assert.Equal(t, wantTitle, finding.Title)
	titleHash := sha256.Sum256([]byte(wantTitle))
	assert.Equal(t, "fl1:"+hex.EncodeToString(titleHash[:]), finding.Fingerprint)
	require.NotNil(t, finding.ErrorGroupKey, "the archive retains the full text")
	assert.Equal(t, friction.ErrorGroupKey("claude", "Bash", "", longError), *finding.ErrorGroupKey)
	assert.NotEqual(t, friction.ErrorGroupKey("claude", "Bash", "", longError+"different tail"), *finding.ErrorGroupKey)
}

func TestErrorGroupNeedsReadableFailureBody(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		summary  string
		terminal db.ToolResultEvent
	}{
		{"withheld", "", db.ToolResultEvent{Status: "errored", ContentLength: 80}},
		{"body omitted from final event", "prior running output", db.ToolResultEvent{Status: "errored"}},
		{"excerpt marker", "", db.ToolResultEvent{Status: "errored", Content: "shared prefix" + friction.TruncatedMarker}},
		{"known incomplete body", "", db.ToolResultEvent{Status: "errored", Content: "shared prefix", ContentLength: 90}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, err := ComputeSessionFriction(db.Session{ID: "s", Agent: "claude"}, []db.Message{{
				Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
					ToolName: "Read", ResultContent: tt.summary, ResultEvents: []db.ToolResultEvent{tt.terminal},
				}},
			}}, nil, FrictionOptions{})
			require.NoError(t, err)
			require.Len(t, u.Findings, 1)
			assert.Nil(t, u.Findings[0].ErrorGroupKey, "keep the finding as a singleton")
		})
	}
}

func TestErrorGroupUsesStoredCallIndex(t *testing.T) {
	t.Parallel()
	const body = "command failed"
	u, err := ComputeSessionFriction(db.Session{ID: "s", Agent: "claude"}, []db.Message{{
		Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
			{CallIndex: 2, ToolName: "Bash", ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: body}}},
			{CallIndex: 5, ToolName: "Read", ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: body}}},
		},
	}}, nil, FrictionOptions{})
	require.NoError(t, err)
	require.Len(t, u.Findings, 2)

	groups := make(map[int]string)
	for _, finding := range u.Findings {
		require.NotNil(t, finding.MessageOrdinal)
		assert.Equal(t, 1, *finding.MessageOrdinal)
		require.NotNil(t, finding.CallIndex)
		require.NotNil(t, finding.ErrorGroupKey)
		groups[*finding.CallIndex] = *finding.ErrorGroupKey
	}
	assert.Equal(t, map[int]string{
		2: friction.ErrorGroupKey("claude", "Bash", "", body),
		5: friction.ErrorGroupKey("claude", "Read", "", body),
	}, groups)
}

func TestErrorGroupUsesSameProjectedBodyAcrossEventShapes(t *testing.T) {
	t.Parallel()
	const text = "bash: tsc: command not found"
	var keys []string
	for _, events := range [][]db.ToolResultEvent{
		nil,
		{{Content: text, Status: "errored"}},
		{{Content: "running"}, {Content: text, Status: "errored"}},
		{{Content: "running"}, {Content: text}},
	} {
		u, err := ComputeSessionFriction(db.Session{ID: "s", Agent: "traex"}, []db.Message{{
			Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
				ToolName: "exec_command", Category: "Bash", ResultContent: text, ResultEvents: events,
			}},
		}}, nil, FrictionOptions{})
		require.NoError(t, err)
		require.Len(t, u.Findings, 1)
		require.NotNil(t, u.Findings[0].ErrorGroupKey)
		keys = append(keys, *u.Findings[0].ErrorGroupKey)
	}
	assert.Equal(t, []string{keys[0], keys[0], keys[0], keys[0]}, keys)
}

func TestFrictionSinglePatch(t *testing.T) {
	m := db.Message{Role: "assistant"}
	for _, path := range []string{"a", "b", "c", "d", "e", "f"} {
		m.ToolCalls = append(m.ToolCalls, db.ToolCall{ToolUseID: "patch", ToolName: "apply_patch", Category: "Edit", InputJSON: "patch", FilePath: path})
	}
	msgs, calls := FrictionRawInput([]db.Message{m})
	in := friction.BuildSessionInput("s", friction.Dims{Agent: "codex"}, false, msgs, calls, friction.BuildOptions{})
	assert.Empty(t, friction.DetectPatterns("s", false, in.Patterns))
}

func TestComputeSessionFrictionMasksSecretsBeforeTruncation(t *testing.T) {
	t.Parallel()
	const key = "AKIA" + "7QHWN2DKR4FYPLJM"
	// Place the key across the 500-rune MaxErrorMessageLength boundary so
	// truncating before masking would retain an 18-character prefix.
	errAt500 := strings.Repeat("x", friction.MaxErrorMessageLength-19) + " " + key + " trailing"
	// Place another key across the 80-rune Signal.Title() boundary.
	errAt80 := strings.Repeat("y", 70) + " " + key + " failed"

	for _, tc := range []struct {
		name, body string
	}{
		{"straddles_500_rune_limit", errAt500},
		{"straddles_80_rune_title", errAt80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u, err := ComputeSessionFriction(db.Session{ID: "s-" + tc.name, Agent: "claude"}, []db.Message{{
				Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
					ToolName: "Bash", Category: "Bash",
					ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: tc.body}},
				}},
			}}, nil, FrictionOptions{})
			require.NoError(t, err)
			require.Len(t, u.Findings, 1)
			f := u.Findings[0]
			assert.NotContains(t, f.Text, key)
			assert.NotContains(t, f.Text, key[:8], "finding text leaked truncated secret prefix")
			assert.NotContains(t, f.Title, key[:8], "finding title leaked truncated secret prefix")
			assert.Contains(t, f.Text, "AKIA…PLJM")
			rawSig := friction.Signal{Kind: friction.KindError, ToolName: "Bash", Text: tc.body}
			assert.Equal(t, rawSig.Fingerprint(), f.Fingerprint, "pattern identity must match unmasked v11 fingerprint")
			require.NotNil(t, f.ErrorGroupKey)
			assert.Equal(t, friction.ErrorGroupKey("claude", "Bash", "", tc.body), *f.ErrorGroupKey)
		})
	}

	t.Run("workaround_and_frustration_preserve_v11_fingerprint", func(t *testing.T) {
		t.Parallel()
		const sid = "s-wk-frust"
		wkText := "Quick workaround for now using " + key + " " + strings.Repeat("w", 180)
		frustText := "This is still broken with " + key + " wtf " + strings.Repeat("f", 180)
		u, err := ComputeSessionFriction(db.Session{ID: sid, Agent: "claude"}, []db.Message{
			{Ordinal: 0, Role: "assistant", Content: wkText},
			{Ordinal: 1, Role: "user", Content: frustText},
		}, nil, FrictionOptions{})
		require.NoError(t, err)
		byKind := map[string]db.FrictionFinding{}
		for _, f := range u.Findings {
			byKind[f.Kind] = f
		}
		require.Contains(t, byKind, string(friction.KindWorkaround))
		require.Contains(t, byKind, string(friction.KindFrustration))

		wk := byKind[string(friction.KindWorkaround)]
		assert.NotContains(t, wk.Text, key[:8])
		assert.NotContains(t, wk.Title, key[:8])
		assert.Equal(t, (friction.Signal{Kind: friction.KindWorkaround, Label: "for now", Text: wkText}).Fingerprint(), wk.Fingerprint)

		fr := byKind[string(friction.KindFrustration)]
		assert.NotContains(t, fr.Text, key[:8])
		assert.NotContains(t, fr.Title, key[:8])
		assert.Equal(t, (friction.Signal{Kind: friction.KindFrustration, SubjectID: sid, Text: frustText}).Fingerprint(), fr.Fingerprint)
	})

	t.Run("codex_uuid_session_id_preserved_in_stored_title", func(t *testing.T) {
		t.Parallel()
		const sid = "codex:019c9d4a-7b3f-7e21-8c65-4d9f2a1be94b"
		plainFrust := "wtf why did it fail again"
		secretFrust := "wtf using --password harbor-orchid-velvet-otter failed"
		u, err := ComputeSessionFriction(db.Session{ID: sid, Agent: "codex"}, []db.Message{
			{Ordinal: 0, Role: "user", Content: plainFrust},
			{Ordinal: 1, Role: "user", Content: secretFrust},
		}, nil, FrictionOptions{})
		require.NoError(t, err)
		require.Len(t, u.Findings, 2)

		plainSig := friction.Signal{Kind: friction.KindFrustration, SubjectID: sid, Text: plainFrust}
		assert.Equal(t, plainSig.Title(), u.Findings[0].Title)
		assert.Equal(t, plainSig.Fingerprint(), u.Findings[0].Fingerprint)

		secretSig := friction.Signal{Kind: friction.KindFrustration, SubjectID: sid, Text: secretFrust}
		assert.Equal(t, "[friction/frustration] "+sid+": wtf using --password …tter failed", u.Findings[1].Title)
		assert.NotContains(t, u.Findings[1].Title, "harbor-orchid-velvet-otter")
		assert.Equal(t, secretSig.Fingerprint(), u.Findings[1].Fingerprint)
	})
}
