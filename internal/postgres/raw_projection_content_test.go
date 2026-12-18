package postgres

import (
	"bytes"
	"encoding/gob"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestRawProjectionRejectsImageOffload(t *testing.T) {
	_, err := NewRawProjectionStore(t.Context(), nil, RawProjectionOptions{
		Content: ingest.ContentOptions{ToolResultImages: config.ToolResultImagesOffload},
	})
	require.ErrorContains(t, err, "tool_result_images = offload is not supported for hosted raw derivation")
}

func TestRawPayloadKeepsDialogueInDerivedState(t *testing.T) {
	p := ingest.PreparedSession{Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "rendered answer"}}}
	original, err := encodeRawPayload(p)
	require.NoError(t, err)
	for _, dialogue := range []string{"answer", ""} {
		p.Messages[0].DialogueText = new(dialogue)
		encoded, err := encodeRawPayload(p)
		require.NoError(t, err)
		assert.Equal(t, original, encoded, "dialogue changes preserve the immutable payload")
		assert.Equal(t, new(dialogue), p.Messages[0].DialogueText, "encoding preserves the caller's derived state")
	}
}

func TestRawPayloadPreservesRelationshipProvenance(t *testing.T) {
	t.Run("automated parentless sdk-cli worker", func(t *testing.T) {
		p := ingest.PreparedSession{Session: db.Session{
			ID: "panel-1", Agent: "claude", Entrypoint: "sdk-cli",
			RelationshipType: "subagent", IsAutomated: true,
		}}
		withoutProvenanceRevision, err := rawContentRevision(ingest.PreparedSession{Session: db.Session{
			ID: "panel-1", Agent: "claude", Entrypoint: "sdk-cli",
			RelationshipType: "", IsAutomated: true,
		}})
		require.NoError(t, err)

		p.Session.RecordParserRelationship()
		p.Session.RelationshipType = db.SessionRelationship(p.Session)
		require.Empty(t, p.Session.RelationshipType)

		withProvenanceRevision, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.Equal(t, withoutProvenanceRevision, withProvenanceRevision, "private provenance stays out of content revision")

		raw, err := encodeRawPayload(p)
		require.NoError(t, err)
		decoded, err := decodeRawPayload(raw)
		require.NoError(t, err)
		decoded.Session.ID = "raw-row-abc"
		assert.Equal(t, "subagent", db.PersistedParserRelationship(decoded.Session))
		assert.True(t, db.SessionRelationshipInferred(decoded.Session))
		assert.Empty(t, db.SessionRelationship(decoded.Session))

		decoded.Session.IsAutomated = false
		assert.Equal(t, "subagent", db.SessionRelationship(decoded.Session))
	})

	t.Run("native agent child survives raw-row ID rewrite", func(t *testing.T) {
		p := ingest.PreparedSession{Session: db.Session{
			ID: "agent-child1", Agent: "claude", Entrypoint: "sdk-cli",
			RelationshipType: "subagent", IsAutomated: true,
		}}
		p.Session.RecordParserRelationship()
		p.Session.RelationshipType = db.SessionRelationship(p.Session)
		require.Equal(t, "subagent", p.Session.RelationshipType)

		raw, err := encodeRawPayload(p)
		require.NoError(t, err)
		decoded, err := decodeRawPayload(raw)
		require.NoError(t, err)
		decoded.Session.ID = "raw-row-xyz"
		assert.Equal(t, "subagent", db.PersistedParserRelationship(decoded.Session))
		assert.False(t, db.SessionRelationshipInferred(decoded.Session))
		assert.Equal(t, "subagent", db.SessionRelationship(decoded.Session))
	})

	t.Run("legacy gob payload without provenance trailer decodes cleanly", func(t *testing.T) {
		legacy := ingest.PreparedSession{Session: db.Session{
			ID: "legacy-1", Agent: "claude", RelationshipType: "subagent",
		}}
		var buf bytes.Buffer
		require.NoError(t, gob.NewEncoder(&buf).Encode(legacy))
		decoded, err := decodeRawPayload(buf.Bytes())
		require.NoError(t, err)
		assert.Equal(t, "legacy-1", decoded.Session.ID)
		assert.Equal(t, "subagent", decoded.Session.RelationshipType)
	})

	t.Run("legacy automated codex non-interactive gob recovers inferred provenance", func(t *testing.T) {
		legacy := ingest.PreparedSession{Session: db.Session{
			ID: "codex:exec-1", SourceSessionID: "exec-1", Agent: "codex",
			SessionKind: "non-interactive", RelationshipType: "subagent", IsAutomated: true,
		}}
		var buf bytes.Buffer
		require.NoError(t, gob.NewEncoder(&buf).Encode(legacy))
		decoded, err := decodeRawPayload(buf.Bytes())
		require.NoError(t, err)
		assert.Equal(t, "subagent", db.PersistedParserRelationship(decoded.Session))
		assert.True(t, db.SessionRelationshipInferred(decoded.Session))
		assert.Empty(t, db.SessionRelationship(decoded.Session))
	})

	t.Run("legacy explicit grok non-interactive gob stays explicit subagent", func(t *testing.T) {
		legacy := ingest.PreparedSession{Session: db.Session{
			ID: "grok:child-1", SourceSessionID: "child-1", Agent: "grok",
			SessionKind: "non-interactive", RelationshipType: "subagent", IsAutomated: true,
		}}
		var buf bytes.Buffer
		require.NoError(t, gob.NewEncoder(&buf).Encode(legacy))
		decoded, err := decodeRawPayload(buf.Bytes())
		require.NoError(t, err)
		assert.False(t, db.SessionRelationshipInferred(decoded.Session))
		assert.Equal(t, "subagent", db.SessionRelationship(decoded.Session))
	})
}

func TestRawContentRevisionRetainsHiddenSemanticFields(t *testing.T) {
	original := ingest.PreparedSession{Session: db.Session{ID: "physical", Machine: "device", SessionName: new("provider title")}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "same", ToolCalls: []db.ToolCall{{ToolName: "Bash", InputJSON: `{"a":1,"b":2}`, ResultEvents: []db.ToolResultEvent{{Content: "same", RawContentDigest: []byte("transport")}}}}}}}
	digest, err := rawContentRevision(original)
	require.NoError(t, err)
	clone := func() ingest.PreparedSession {
		b, err := encodeRawPayload(original)
		require.NoError(t, err)
		p, err := decodeRawPayload(b)
		require.NoError(t, err)
		return p
	}
	t.Run("transport", func(t *testing.T) {
		p := clone()
		p.Session.ID = "other"
		p.Session.Machine = "other"
		p.Session.FilePath = new("capture.jsonl")
		p.Session.FileMtime = new(int64(99))
		p.Session.TrashIncludesCodexPages = true
		p.Messages[0].ToolCalls[0].ResultEvents[0].RawContentDigest = []byte("other transport")
		p.Messages[0].ToolCalls[0].InputJSON = `{ "b": 2, "a": 1 }`
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.Equal(t, digest, got)
	})
	t.Run("group metadata", func(t *testing.T) {
		p := clone()
		p.Session.GroupKey = "job-a"
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.NotEqual(t, digest, got)
	})
	t.Run("derivation version metadata", func(t *testing.T) {
		p := clone()
		p.Session.DataVersion = 123
		p.Signals.SecretsRulesVersion = "next-rules"
		p.Signals.QualitySignals.Version = 123
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.Equal(t, digest, got)
	})
	t.Run("recorded project metadata", func(t *testing.T) {
		p := clone()
		p.Session.RecordedProject = true
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.Equal(t, digest, got)
	})
	t.Run("hidden provider title", func(t *testing.T) {
		p := clone()
		p.Session.SessionName = new("changed")
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.NotEqual(t, digest, got)
	})
	t.Run("explicit zero usage presence", func(t *testing.T) {
		p := clone()
		p.Messages[0].HasOutputTokens = true
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.NotEqual(t, digest, got)
	})
	t.Run("semantic tool path", func(t *testing.T) {
		p := clone()
		p.Messages[0].ToolCalls[0].FilePath = "src/changed.go"
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.NotEqual(t, digest, got)
	})
	t.Run("pull request links", func(t *testing.T) {
		p := clone()
		p.Session.PRLinks = []db.PRLink{{
			URL:  "https://github.com/acme/widgets/pull/7",
			Host: "github.com", Repository: "acme/widgets", Number: 7,
		}}
		got, err := rawContentRevision(p)
		require.NoError(t, err)
		assert.NotEqual(t, digest, got)
	})
}

func TestRawContentRevisionIgnoresOnlyRecencyDerivedState(t *testing.T) {
	p := ingest.PreparedSession{Session: db.Session{EndedAt: new("2026-09-11T12:00:00Z"), MessageCount: 3}, Messages: []db.Message{{Ordinal: 0, Role: "user", Content: "task"}, {Ordinal: 1, Role: "assistant", Content: "working"}, {Ordinal: 2, Role: "user", Content: "continue"}}}
	p.Signals.Outcome, p.Signals.OutcomeConfidence = "unknown", "low"
	p.Signals.SignalsPendingSince = new("2026-09-11T12:01:00Z")
	copyRawSignalFields(&p.Session, p.Signals)
	first, err := rawContentRevision(p)
	require.NoError(t, err)
	p.Signals.SignalsPendingSince = new("2026-09-11T12:02:00Z")
	copyRawSignalFields(&p.Session, p.Signals)
	second, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, first, second, "equal content at a second recent instant")
	p.Signals.SignalsPendingSince = nil
	p.Signals.Outcome, p.Signals.OutcomeConfidence = "abandoned", "medium"
	p.Signals.HealthScore, p.Signals.HealthGrade = new(85), new("B")
	copyRawSignalFields(&p.Session, p.Signals)
	settled, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, first, settled, "recency expiry is not new content")
	p.Signals.ToolRetryCount++
	stableSignal, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.NotEqual(t, settled, stableSignal, "stable derived signals remain content")
	p.Messages[2].Content = "different task"
	semantic, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.NotEqual(t, stableSignal, semantic, "actual transcript semantics remain content")
}

func TestRawContentRevisionIgnoresDerivedFriction(t *testing.T) {
	p := ingest.PreparedSession{
		Session: db.Session{
			FrictionCount: 1, FrictionRulesVersion: "friction-v1",
			FrictionHash: "friction-hash",
		},
		Friction: db.SessionFrictionUpdate{
			RulesVersion: "friction-v1",
			Hash:         "friction-hash",
			Findings: []db.FrictionFinding{{
				SessionID: "captured-session", Kind: "error", Detector: "tool-error",
				Text: "command failed", Fingerprint: "finding-fingerprint",
			}},
		},
	}
	first, err := rawContentRevision(p)
	require.NoError(t, err)

	changedRows := p
	changedRows.Friction.Findings = append([]db.FrictionFinding(nil), p.Friction.Findings...)
	changedRows.Friction.Findings[0].Text = "different projected row text"
	rowsRevision, err := rawContentRevision(changedRows)
	require.NoError(t, err)
	assert.Equal(t, first, rowsRevision, "derived findings do not change source content")

	changed := p
	changed.Session.FrictionCount++
	changed.Session.FrictionRulesVersion = "updated-rules"
	changed.Session.FrictionHash = "updated-hash"
	second, err := rawContentRevision(changed)
	require.NoError(t, err)
	assert.Equal(t, first, second, "derived summaries do not change source content")

	changed = p
	changed.Friction.Findings = append([]db.FrictionFinding(nil), p.Friction.Findings...)
	changed.Friction.Findings[0].SessionID = "other-captured-session"
	third, err := rawContentRevision(changed)
	require.NoError(t, err)
	assert.Equal(t, first, third, "source session IDs are transport metadata")
}

func TestRawContentRevisionIgnoresFrictionSubjectIDs(t *testing.T) {
	messages := []db.Message{
		{Ordinal: 0, Role: "assistant", Content: "Here is the first answer."},
		{Ordinal: 1, Role: "user", Content: "no, you misunderstood the goal here"},
		{Ordinal: 2, Role: "assistant", Content: "Here is the revised answer."},
	}
	prepared := func(id string) ingest.PreparedSession {
		return ingest.PreparedSession{
			Session:  db.Session{ID: id, Agent: "codex", Machine: "hosted"},
			Messages: append([]db.Message(nil), messages...),
		}
	}
	first := prepared("captured-private-session-a")
	second := prepared("captured-private-session-b")

	require.NoError(t, ingest.RefreshFriction(&first, ingest.ContentOptions{}))
	require.NoError(t, ingest.RefreshFriction(&second, ingest.ContentOptions{}))
	require.Len(t, first.Friction.Findings, 1)
	require.Len(t, second.Friction.Findings, 1)
	assert.NotEqual(t, first.Friction.Findings[0].Fingerprint, second.Friction.Findings[0].Fingerprint)
	firstRevision, err := rawContentRevision(first)
	require.NoError(t, err)
	secondRevision, err := rawContentRevision(second)
	require.NoError(t, err)
	assert.Equal(t, firstRevision, secondRevision, "capture IDs do not change source content through derived findings")
}

func TestRawContentRevisionJSONRepresentation(t *testing.T) {
	p := ingest.PreparedSession{Messages: []db.Message{{
		ID:         41,
		SessionID:  "capture-session",
		Role:       "assistant",
		Content:    "<>&\u2028\u2029",
		TokenUsage: []byte(`{"input_tokens":9007199254740993,"output_tokens":0}`),
		ToolCalls: []db.ToolCall{{
			MessageID: 41,
			SessionID: "capture-session",
			Rendering: "tool rendering",
			InputJSON: `{"large":9007199254740993,"fraction":1.2500,"exponent":1e+03,"negative_zero":-0,"text":"<>&\u2028\u2029","duplicate":0,"duplicate":1,"null":null}`,
		}},
	}}}
	before, err := encodeRawPayload(p)
	require.NoError(t, err)
	got, err := rawContentRevision(p)
	require.NoError(t, err)
	after, err := encodeRawPayload(p)
	require.NoError(t, err)
	assert.Equal(t, before, after, "hashing preserves the caller's complete content")
	// The original normalized-content-v1 digest must survive encoder changes.
	assert.Equal(t, "d5c710716bc7b8a68d60e43d58192489be71935625e141f9eb6c9dae723c3a29", got)
	key, err := rawMessageKey(p.Messages[0])
	require.NoError(t, err)
	p.Signals.ToolObservations = []db.ToolObservation{{Outcome: "empty", Repeat: "exact", SequenceEnding: new("abandoned")}}
	call := &p.Messages[0].ToolCalls[0]
	call.ObservedOutcome, call.ObservedRepeat, call.SequenceEnding = new("empty"), new("exact"), new("abandoned")
	call.RepositoryTouches = []export.ProjectReference{{DisplayLabel: "app", Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + strings.Repeat("a", 64), RepositoryKey: "repo1:sha256:" + strings.Repeat("a", 64), Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/app"}}}
	derived, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, got, derived)
	p.Session.Models = []string{"listing-only-model"}
	withModels, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, got, withModels, "list-only Models never change content revision")
	derivedKey, err := rawMessageKey(p.Messages[0])
	require.NoError(t, err)
	assert.Equal(t, key, derivedKey)
	p.Messages[0].DialogueText = new("<>&\u2028\u2029")
	projected, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, got, projected, "local search projections preserve capture identity")
	projectedKey, err := rawMessageKey(p.Messages[0])
	require.NoError(t, err)
	assert.Equal(t, key, projectedKey)
	call.StartedAt = "2026-01-01T00:00:00.123Z"
	interval, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.NotEqual(t, got, interval)
	intervalKey, err := rawMessageKey(p.Messages[0])
	require.NoError(t, err)
	assert.Equal(t, key, intervalKey, "adding start times preserves pins")
	assert.Equal(t, "2026-01-01T00:00:00.123Z", call.StartedAt, "key hashing preserves caller timing")
	call.StartedAt = ""
}

func TestRawPayloadOmitsStartCwd(t *testing.T) {
	p := ingest.PreparedSession{Session: db.Session{StartCwd: "/private/start"}}
	withFolder, err := rawContentRevision(p)
	require.NoError(t, err)
	raw, err := encodeRawPayload(p)
	require.NoError(t, err)
	decoded, err := decodeRawPayload(raw)
	require.NoError(t, err)
	assert.Empty(t, decoded.Session.StartCwd)
	p.Session.StartCwd = ""
	withoutFolder, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, withoutFolder, withFolder)
}

func BenchmarkRawContentRevisionEncoding(b *testing.B) {
	for _, shape := range []struct {
		name            string
		messages, bytes int
	}{
		{"small", 4, 256},
		{"large_scalar", 1, 4 << 20},
		{"many_messages", 1024, 4 << 10},
	} {
		b.Run(shape.name, func(b *testing.B) {
			p := ingest.PreparedSession{Messages: make([]db.Message, shape.messages)}
			text := strings.Repeat("output <>&\n", (shape.bytes+10)/11)[:shape.bytes]
			for i := range p.Messages {
				p.Messages[i] = db.Message{Ordinal: i, Role: "assistant", Content: text}
			}
			structure, err := rawCanonicalValue(reflect.ValueOf(p), "")
			require.NoError(b, err)
			want, err := bufferedRawJSONContentRevision(structure)
			require.NoError(b, err)
			actual, err := rawContentRevision(p)
			require.NoError(b, err)
			require.Equal(b, want, actual)
			for _, encoder := range []struct {
				name string
				run  func(any) (string, error)
			}{
				{"buffered", bufferedRawJSONContentRevision},
				{"direct_bytes", rawJSONContentRevision},
			} {
				b.Run(encoder.name, func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(shape.messages * shape.bytes))
					var got string
					for b.Loop() {
						got, err = encoder.run(structure)
						require.NoError(b, err)
					}
					require.Equal(b, want, got)
				})
			}
		})
	}
}

// Keep the previous serialization as a benchmark reference, outside production.
func bufferedRawJSONContentRevision(structure any) (string, error) {
	encoded, err := json.Marshal(structure, json.Deterministic(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return "", err
	}
	return rawDigest("normalized-content-v1", string(encoded)), nil
}

func TestModelSourceRawContentRevisionAndPayload(t *testing.T) {
	p := ingest.PreparedSession{Messages: []db.Message{{Ordinal: 0, Role: "assistant", Model: "model-a"}}}
	unknown, err := rawContentRevision(p)
	require.NoError(t, err)
	p.Messages[0].ModelSource = "entry"
	entry, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.NotEqual(t, unknown, entry)
	encoded, err := encodeRawPayload(p)
	require.NoError(t, err)
	restored, err := decodeRawPayload(encoded)
	require.NoError(t, err)
	require.Len(t, restored.Messages, 1)
	assert.Equal(t, "entry", restored.Messages[0].ModelSource)
	p.Messages[0].ModelSource = "inherited"
	inherited, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.NotEqual(t, entry, inherited)
	p.Messages[0].ModelSource = ""
	empty, err := rawContentRevision(p)
	require.NoError(t, err)
	assert.Equal(t, unknown, empty)
}
