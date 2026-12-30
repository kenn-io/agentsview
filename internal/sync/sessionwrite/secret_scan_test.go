package sessionwrite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

func TestToolPayloadWriteCutoff(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	d.ToolPayloadRetentionDays = 30
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	w := newTestWriter(t, d, &Writer{Machine: "local"})
	const rendering = "[Bash]\n$ make check"
	const secret = "AKIA7QHWN2DKR4FYPLJM"
	const output = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"` + secret + `"}]`
	// The call is exactly on the boundary when the batch begins. Any
	// later clock read would discard the event containing the second finding.
	start := time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC)
	ctx := d.WithToolPayloadCutoff(t.Context(), start)
	write := PendingWrite{
		Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "example"},
		Msgs: []parser.ParsedMessage{{
			Timestamp: start.AddDate(0, 0, -30), Role: parser.RoleAssistant,
			Content: rendering + "\n" + secret, HasToolUse: true,
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "call", ToolName: "Bash", Category: "Bash",
				Rendering: rendering, InputJSON: `{"command":"make check"}`,
				ResultEvents: []parser.ParsedToolResultEvent{{
					ToolUseID: "call", Status: "completed", Source: "tool", Content: output,
				}},
			}},
		}},
	}
	result := w.WriteBatchContext(ctx, []PendingWrite{write}, ModeBulk, true)
	require.NoError(t, result.Err)
	require.Equal(t, 1, result.WrittenSessions)
	msgs, err := d.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, rendering+"\n"+secret, msgs[0].Content)
	findings, err := d.SessionSecretFindings(ctx, "s")
	require.NoError(t, err)
	require.Len(t, msgs[0].ToolCalls, 1)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
	event := msgs[0].ToolCalls[0].ResultEvents[0].Content
	require.Contains(t, event, "asset://")
	require.Len(t, findings, 2)
	for _, f := range findings {
		text := msgs[0].Content
		if f.LocationKind == "tool_result_event" {
			text = event
		}
		require.LessOrEqual(t, f.MatchEnd, len(text))
		assert.Equal(t, secret, text[f.MatchStart:f.MatchEnd], f.LocationKind)
	}
	n, err := d.ExpireToolPayloads(t.Context(), start.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestScanSecretsFromMessages(t *testing.T) {
	t.Parallel()
	sess := db.Session{ID: "s1"}
	msgs := []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "my key AKIA7QHWN2DKR4FYPLJM here",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "running",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", ToolUseID: "tu1",
				InputJSON:     `{"command":"printenv"}`,
				ResultContent: "AWS_SECRET=sk-ant-api03-Xa9Kd03Lm5Qp7Rt2Vw8Zb4",
			}},
		},
	}
	findings, leak := ScanSecretsFromMessages(sess, msgs, secrets.Scan)
	require.GreaterOrEqual(t, leak, 1, "expected >=1 definite finding, got leak=%d", leak)
	var sawMsg, sawTool bool
	for _, f := range findings {
		if f.LocationKind == "message" && f.MessageOrdinal == 0 {
			sawMsg = true
		}
		if f.LocationKind == "tool_result" && f.MessageOrdinal == 1 {
			sawTool = true
			assert.NotEmpty(t, f.RedactedMatch, "tool finding has empty RedactedMatch")
		}
	}
	assert.True(t, sawMsg && sawTool, "missing findings: msg=%v tool=%v (%+v)", sawMsg, sawTool, findings)
}

func TestScanSecretsDedupEventsVsResult(t *testing.T) {
	t.Parallel()
	sess := db.Session{ID: "s1"}
	// Tool call WITH result events: result_content must be skipped.
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", ToolUseID: "tu1",
			ResultContent: "AKIA7QHWN2DKR4FYPLJM",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "tu1", Status: "completed",
				Content: "AKIA7QHWN2DKR4FYPLJM", EventIndex: 0,
			}},
		}},
	}}
	findings, _ := ScanSecretsFromMessages(sess, msgs, secrets.Scan)
	n := 0
	for _, f := range findings {
		if f.RuleName == "aws-access-key" {
			n++
		}
	}
	require.Equal(t, 1, n, "expected 1 aws finding (event canonical), got %d", n)
}

// TestScanSecretsResultEventIndexIsSlicePosition pins the contract that makes
// --reveal work for tool_result_event findings: the scanner must record the
// slice position (what resolveToolResultEvents persists as event_index), not
// the ToolResultEvent.EventIndex field, so SecretFindingSource can re-locate
// the source after a round-trip.
func TestScanSecretsResultEventIndexIsSlicePosition(t *testing.T) {
	t.Parallel()
	sess := db.Session{ID: "s1"}
	// The secret is in the second event (slice position 1); its EventIndex
	// field is a non-positional value to prove the scanner ignores it.
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", ToolUseID: "tu1",
			ResultEvents: []db.ToolResultEvent{
				{Status: "running", Content: "starting up", EventIndex: 5},
				{Status: "completed", Content: "AKIA7QHWN2DKR4FYPLJM", EventIndex: 9},
			},
		}},
	}}
	findings, _ := ScanSecretsFromMessages(sess, msgs, secrets.Scan)
	var got *db.SecretFinding
	for i := range findings {
		if findings[i].RuleName == "aws-access-key" {
			got = &findings[i]
			break
		}
	}
	require.NotNil(t, got, "no aws-access-key finding: %+v", findings)
	assert.Equal(t, "tool_result_event", got.LocationKind)
	require.NotNil(t, got.EventIndex, "EventIndex = nil, want slice position 1")
	assert.Equal(t, 1, *got.EventIndex, "EventIndex = %v, want slice position 1", *got.EventIndex)
}

// TestComputeSignalsAndSecretsDefiniteOnly pins the inline-sync contract: the
// per-write scan path stores only definite findings and stamps the definite
// rules version, keeping the FP-prone, CPU-heavy candidate regexes out of the
// sync hot path.
func TestComputeSignalsAndSecretsDefiniteOnly(t *testing.T) {
	t.Parallel()
	sess := db.Session{ID: "s1"}
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "user",
		Content: "aws AKIA7QHWN2DKR4FYPLJM and SECRET=Xa9Kd03Lm5Qp7Rt2Vw8Zb4Nc6",
	}}
	update, findings := ComputeSignalsAndSecrets(sess, msgs)
	require.NotEmpty(t, findings, "expected at least one definite finding")
	for _, f := range findings {
		assert.Equal(t, secrets.ConfidenceDefinite, f.Confidence, "inline scan stored a non-definite finding: %+v", f)
	}
	assert.Equal(t, secrets.DefiniteRulesVersion(), update.SecretsRulesVersion)
	assert.Equal(t, 1, update.SecretLeakCount, "SecretLeakCount = %d, want 1 (one definite)", update.SecretLeakCount)
}

// TestScanSecretsFromMessagesStampsRulesVersion pins that every finding the
// inline scanner builds carries the current definite rules version. The
// incremental persist path (applySignalDeltaTx) inserts f.RulesVersion
// verbatim — unlike replaceSecretFindingsTx, which overrides it — so a
// missing stamp here would persist empty-version findings invisible to
// current-version listings.
func TestScanSecretsFromMessagesStampsRulesVersion(t *testing.T) {
	t.Parallel()
	sess := db.Session{ID: "s1"}
	msgs := []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "AKIA7QHWN2DKR4FYPLJM",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", ToolUseID: "tu1",
				InputJSON:     `{"command":"x"}`,
				ResultContent: "AKIA7QHWN2DKR4FYPLJM",
			}},
		},
	}
	findings, _ := ScanSecretsFromMessages(
		sess, msgs, secrets.ScanDefinite,
	)
	require.NotEmpty(t, findings, "expected definite findings")
	for _, f := range findings {
		assert.Equal(t, secrets.DefiniteRulesVersion(), f.RulesVersion,
			"finding %s/%s has no rules version", f.LocationKind, f.RuleName)
	}
}
