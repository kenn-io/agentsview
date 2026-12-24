package ingest_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func openClawSQLiteCandidate(
	messages []db.Message,
	hasStripped bool,
) ingest.Candidate {
	return ingest.Candidate{
		Session: db.Session{
			ID:    "openclaw:main:s1",
			Agent: string(parser.AgentOpenClaw),
		},
		Messages: messages,
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:                            "openclaw:main:s1",
				Agent:                         parser.AgentOpenClaw,
				File:                          parser.FileInfo{Path: "/synthetic/main/agent/openclaw-agent.sqlite#main:s1"},
				HasOpenClawStrippedNavigation: hasStripped,
			},
		},
	}
}

func TestReconcileProviderHistoryOpenClawSQLitePreservesIncompleteArchive(t *testing.T) {
	t.Parallel()
	t1 := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 1, 0, time.UTC))
	t2 := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC))
	t3 := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 3, 0, time.UTC))
	tOuter := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 59, 0, time.UTC))

	tests := []struct {
		name                 string
		hasStripped          bool
		stored               []db.Message
		parsed               []db.Message
		wantAction           ingest.HistoryAction
		wantPriorContributed bool
		wantContents         []string
	}{
		{
			name:        "without stripped navigation allows legitimate edits and deletes",
			hasStripped: false,
			stored: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "original prompt", ContentLength: len("original prompt")},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "deleted reply", ContentLength: len("deleted reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "short", ContentLength: len("short")},
			},
			wantAction:           ingest.HistoryReplace,
			wantPriorContributed: false,
			wantContents:         []string{"short"},
		},
		{
			name:        "pre-stripped row still allows appending new messages when stored rows remain intact",
			hasStripped: true,
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: t2, Content: "initial reply", ContentLength: len("initial reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: t2, Content: "initial reply", ContentLength: len("initial reply")},
				{Ordinal: 1, Role: "user", Timestamp: t3, Content: "appended turn", ContentLength: len("appended turn")},
			},
			wantAction:           ingest.HistoryReplace,
			wantPriorContributed: false,
			wantContents:         []string{"initial reply", "appended turn"},
		},
		{
			name:        "omitted message plus appended turn still preserves archive",
			hasStripped: true,
			stored: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "saved question", ContentLength: len("saved question")},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "saved reply", ContentLength: len("saved reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: t2, Content: "saved reply", ContentLength: len("saved reply")},
				{Ordinal: 1, Role: "user", Timestamp: t3, Content: "newer question", ContentLength: len("newer question")},
			},
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{"saved question", "saved reply"},
		},
		{
			name:        "usage-only placeholder with differing outer timestamp preserves archive",
			hasStripped: true,
			stored: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "prompt", ContentLength: len("prompt")},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "saved reply", ContentLength: len("saved reply"), OutputTokens: 25, HasOutputTokens: true},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "prompt", ContentLength: len("prompt")},
				{Ordinal: 1, Role: "assistant", Timestamp: tOuter, Content: "", IsSystem: true, OutputTokens: 25, HasOutputTokens: true},
			},
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{"prompt", "saved reply"},
		},
		{
			name:        "same-timestamp earlier stripped and later edited to match earlier preserves archive",
			hasStripped: true,
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: t2, Content: "earlier reply", ContentLength: len("earlier reply")},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "later reply", ContentLength: len("later reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: t2, Content: "", IsSystem: true, OutputTokens: 10, HasOutputTokens: true},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "earlier reply", ContentLength: len("earlier reply")},
			},
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{"earlier reply", "later reply"},
		},
		{
			name:        "stripped tool result preserves archived tool output",
			hasStripped: true,
			stored: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "bash", Category: "Bash",
						ResultContent: "saved output", ResultContentLength: len("saved output"),
					}},
				},
			},
			parsed: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "bash", Category: "Bash",
					}},
				},
			},
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{""},
		},
		{
			name:        "fully stripped empty parsed transcript preserves archive",
			hasStripped: true,
			stored: []db.Message{
				{Ordinal: 0, Role: "user", Timestamp: t1, Content: "saved prompt", ContentLength: len("saved prompt")},
				{Ordinal: 1, Role: "assistant", Timestamp: t2, Content: "saved reply", ContentLength: len("saved reply")},
			},
			parsed:               nil,
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{"saved prompt", "saved reply"},
		},
		{
			name:        "escaped control in unchanged caption still covers archived text",
			hasStripped: true,
			stored: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "read", Category: "Read",
						// The write path stripped the control rune when the caption
						// was first archived.
						ResultContent: "Screenshot: workspace", ResultContentLength: len("Screenshot: workspace"),
					}},
				},
			},
			parsed: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "read", Category: "Read",
						// JSON decoding restores the escaped control rune, which
						// SanitizeUTF8 must strip again before comparing.
						ResultContent:       `[{"type":"text","text":"Screenshot: \u0007"},{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="},{"type":"text","text":"workspace"}]`,
						ResultContentLength: len(`[{"type":"text","text":"Screenshot: \u0007"},{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="},{"type":"text","text":"workspace"}]`),
					}},
				},
			},
			wantAction:           ingest.HistoryReplace,
			wantPriorContributed: false,
			wantContents:         []string{""},
		},
		{
			name:        "longer earlier tool result does not overwrite shorter archived final result",
			hasStripped: true,
			stored: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "bash", Category: "Bash",
						ResultContent: "final ok", ResultContentLength: len("final ok"),
					}},
				},
			},
			parsed: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: t2, HasToolUse: true,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_1", ToolName: "bash", Category: "Bash",
						ResultContent: "early verbose partial output", ResultContentLength: len("early verbose partial output"),
					}},
				},
			},
			wantAction:           ingest.HistoryPreserve,
			wantPriorContributed: true,
			wantContents:         []string{""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prior := &ingest.PriorSession{
				Session:  db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
				Messages: tc.stored,
			}
			candidate := openClawSQLiteCandidate(tc.parsed, tc.hasStripped)

			got, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, ingest.ContentOptions{},
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, got.Action)
			assert.Equal(t, tc.wantPriorContributed, got.PriorContributed)
			require.Len(t, got.Candidate.Messages, len(tc.wantContents))
			for i, want := range tc.wantContents {
				assert.Equal(t, want, got.Candidate.Messages[i].Content)
			}
		})
	}
}

func TestReconcileProviderHistoryOpenClawSQLiteCoversUnblockedWithheldResult(t *testing.T) {
	t.Parallel()
	tCall := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC))
	// The raw result mixes a native image block with captions.
	raw := `[{"type":"text","text":"Screenshot: "},{"type":"image","mimeType":"image/png","data":"aGVsbG8="},{"type":"text","text":"workspace"}]`
	// The current parser normalizes the image.
	cur := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,aGVsbG8=","type":"input_image"},{"text":"workspace","type":"text"}]`
	// An older build with the category blocked withheld the body and stored
	// the caption length it measured then.
	const withheldLength = len("Screenshot: workspace")

	prior := &ingest.PriorSession{
		Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_1", ToolName: "read", Category: "Read",
				ResultContent: "", ResultContentLength: withheldLength,
			}},
		}},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_1", ToolName: "read", Category: "Read",
				ResultContent: cur, ResultContentLength: len(cur),
			}},
		}},
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: "openclaw:main:s1", Agent: parser.AgentOpenClaw,
				File:                          parser.FileInfo{Path: "/synthetic/main/agent/openclaw-agent.sqlite#main:s1"},
				HasOpenClawStrippedNavigation: true,
			},
			Messages: []parser.ParsedMessage{{
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID:  "call_1",
					ContentRaw: raw,
				}},
			}},
		},
	}

	got, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, got.Action)
	assert.False(t, got.PriorContributed)
	require.Len(t, got.Candidate.Messages, 1)
	require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
	assert.Equal(t, cur, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
}

func TestReconcileProviderHistoryOpenClawSQLiteCoversLegacyImageJSON(t *testing.T) {
	t.Parallel()
	tCall := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC))
	// The raw result mixes a nested-source image and a native image block.
	raw := `[{"type":"text","text":"Screenshot: "},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}},{"type":"image","mimeType":"image/png","data":"AQID"},{"type":"text","text":"workspace"}]`
	// A pre-normalization build stored the nested image and omitted the native one.
	legacy := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,aGVsbG8=","type":"input_image"},{"text":"workspace","type":"text"}]`
	// The current parser normalizes both images.
	cur := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,aGVsbG8=","type":"input_image"},{"image_url":"data:image/png;base64,AQID","type":"input_image"},{"text":"workspace","type":"text"}]`

	prior := &ingest.PriorSession{
		Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_1", ToolName: "read", Category: "Read",
				ResultContent: legacy, ResultContentLength: len(legacy),
			}},
		}},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_1", ToolName: "read", Category: "Read",
				ResultContent: cur, ResultContentLength: len(cur),
			}},
		}},
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: "openclaw:main:s1", Agent: parser.AgentOpenClaw,
				File:                          parser.FileInfo{Path: "/synthetic/main/agent/openclaw-agent.sqlite#main:s1"},
				HasOpenClawStrippedNavigation: true,
			},
			Messages: []parser.ParsedMessage{{
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID:  "call_1",
					ContentRaw: raw,
				}},
			}},
		},
	}

	got, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, got.Action)
	assert.False(t, got.PriorContributed)
	require.Len(t, got.Candidate.Messages, 1)
	require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
	assert.Equal(t, cur, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
}

func TestReconcileProviderHistoryOpenClawSQLitePreservesUsageMetadata(t *testing.T) {
	t.Parallel()
	t2 := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC))

	fullUsage := []byte(`{"cache_creation_input_tokens":0,"cache_read_input_tokens":50,"input_tokens":10,"output_tokens":25,"recorded_cost_microdollars":1500}`)
	storedMsg := db.Message{
		Ordinal: 0, Role: "assistant", Timestamp: t2, IsSystem: true,
		Model: "claude-sonnet-4", TokenUsage: fullUsage,
		OutputTokens: 25, HasOutputTokens: true,
		ContextTokens: 60, HasContextTokens: true,
	}

	for _, archiveMode := range []config.ArchiveContent{
		config.ArchiveContentFull,
		config.ArchiveContentUsage,
	} {
		modeName := string(archiveMode)
		if modeName == "" {
			modeName = "full"
		}
		for _, tc := range []struct {
			name   string
			parsed db.Message
		}{
			{
				name: "loses model while keeping aggregate tokens",
				parsed: db.Message{
					Ordinal: 0, Role: "assistant", Timestamp: t2, IsSystem: true,
					Model: "", TokenUsage: fullUsage,
					OutputTokens: 25, HasOutputTokens: true,
					ContextTokens: 60, HasContextTokens: true,
				},
			},
			{
				name: "loses recorded cost while keeping model and tokens",
				parsed: db.Message{
					Ordinal: 0, Role: "assistant", Timestamp: t2, IsSystem: true,
					Model:        "claude-sonnet-4",
					TokenUsage:   []byte(`{"cache_creation_input_tokens":0,"cache_read_input_tokens":50,"input_tokens":10,"output_tokens":25}`),
					OutputTokens: 25, HasOutputTokens: true,
					ContextTokens: 60, HasContextTokens: true,
				},
			},
			{
				name: "loses cache_read breakdown while keeping aggregate context total",
				parsed: db.Message{
					Ordinal: 0, Role: "assistant", Timestamp: t2, IsSystem: true,
					Model:        "claude-sonnet-4",
					TokenUsage:   []byte(`{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":60,"output_tokens":25,"recorded_cost_microdollars":1500}`),
					OutputTokens: 25, HasOutputTokens: true,
					ContextTokens: 60, HasContextTokens: true,
				},
			},
		} {
			t.Run(modeName+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				prior := &ingest.PriorSession{
					Session:  db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
					Messages: []db.Message{storedMsg},
				}
				candidate := openClawSQLiteCandidate([]db.Message{tc.parsed}, true)

				got, err := ingest.ReconcileProviderHistory(
					t.Context(), candidate, prior, ingest.ContentOptions{
						ArchiveContent: archiveMode,
					},
				)
				require.NoError(t, err)
				assert.Equal(t, ingest.HistoryPreserve, got.Action)
				assert.True(t, got.PriorContributed)
				require.Len(t, got.Candidate.Messages, 1)
				assert.Equal(t, "claude-sonnet-4", got.Candidate.Messages[0].Model)
				assert.JSONEq(t, string(fullUsage), string(got.Candidate.Messages[0].TokenUsage))
			})
		}
	}
}

func TestReconcileProviderHistoryOpenClawSQLiteEnforcesContentPolicies(t *testing.T) {
	t.Parallel()
	tCall := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC))
	tRes := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 3, 0, time.UTC))

	const secretOut = "secret bash output"
	const keptOut = "allowed read output"
	const imgOut = `[{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]`

	t.Run("blocked category clears restored output while keeping length", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{
						ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
						ResultContent: secretOut, ResultContentLength: len(secretOut),
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "call_bash", Source: "tool_result",
							Content: secretOut, ContentLength: len(secretOut), Timestamp: tRes,
						}},
					},
					{
						ToolUseID: "call_read", ToolName: "read", Category: "Read",
						ResultContent: keptOut, ResultContentLength: len(keptOut),
					},
				},
			}},
		}
		candidate := openClawSQLiteCandidate([]db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{ToolUseID: "call_bash", ToolName: "bash", Category: "Bash"},
				{ToolUseID: "call_read", ToolName: "read", Category: "Read"},
			},
		}}, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
				ToolResultImages:        config.ToolResultImagesDrop,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		assert.True(t, got.PriorContributed)
		require.Len(t, got.Candidate.Messages, 1)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 2)

		bashCall := got.Candidate.Messages[0].ToolCalls[0]
		assert.Empty(t, bashCall.ResultContent)
		assert.Equal(t, len(secretOut), bashCall.ResultContentLength)
		require.Len(t, bashCall.ResultEvents, 1)
		assert.Empty(t, bashCall.ResultEvents[0].Content)
		assert.Equal(t, len(secretOut), bashCall.ResultEvents[0].ContentLength)

		readCall := got.Candidate.Messages[0].ToolCalls[1]
		assert.Equal(t, keptOut, readCall.ResultContent)
		assert.Equal(t, len(keptOut), readCall.ResultContentLength)

		// Must not mutate prior.Messages in place.
		assert.Equal(t, secretOut, prior.Messages[0].ToolCalls[0].ResultContent)
	})

	t.Run("blocked intact tool result with pre-stripped sibling replaces instead of preserving stale text", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
					ResultContent: secretOut, ResultContentLength: len(secretOut),
				}},
			}},
		}
		candidate := openClawSQLiteCandidate([]db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
				ResultContent: "", ResultContentLength: len(secretOut),
			}},
		}}, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryReplace, got.Action)
		assert.False(t, got.PriorContributed)
		assert.Empty(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
		assert.Equal(t, len(secretOut), got.Candidate.Messages[0].ToolCalls[0].ResultContentLength)
	})

	t.Run("image drop policy strips inline images on preserved session", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_read", ToolName: "read", Category: "Read",
					ResultContent: imgOut, ResultContentLength: len(imgOut),
				}},
			}},
		}
		candidate := openClawSQLiteCandidate(nil, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				ToolResultImages: config.ToolResultImagesDrop,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		require.Len(t, got.Candidate.Messages, 1)
		assert.NotContains(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent, "aGVsbG8")
		assert.Contains(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent, "agentsview_image")
	})

	t.Run("blocked image output clears text before image drop so original length survives", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
					ResultContent: imgOut, ResultContentLength: len(imgOut),
				}},
			}},
		}
		candidate := openClawSQLiteCandidate(nil, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
				ToolResultImages:        config.ToolResultImagesDrop,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		assert.Empty(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
		assert.Equal(t, len(imgOut), got.Candidate.Messages[0].ToolCalls[0].ResultContentLength)
	})

	t.Run("usage-only archiving preserves sessions_spawn delegation calls", func(t *testing.T) {
		t.Parallel()
		usageJSON := []byte(`{"input_tokens":10,"output_tokens":20}`)
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall,
				Model: "claude-sonnet-4", TokenUsage: usageJSON,
				OutputTokens: 20, HasOutputTokens: true,
				ContextTokens: 10, HasContextTokens: true,
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_spawn", ToolName: "subagent", Category: "Task",
					SubagentSessionID: "openclaw:worker:child-1",
				}},
			}},
		}
		candidate := openClawSQLiteCandidate([]db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, IsSystem: true,
			Model: "claude-sonnet-4", TokenUsage: usageJSON,
			OutputTokens: 20, HasOutputTokens: true,
			ContextTokens: 10, HasContextTokens: true,
		}}, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				ArchiveContent: config.ArchiveContentUsage,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryPreserve, got.Action)
		require.Len(t, got.Candidate.Messages, 1)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
		assert.Equal(t, "openclaw:worker:child-1", got.Candidate.Messages[0].ToolCalls[0].SubagentSessionID)
	})

	t.Run("reduced toolCall losing InputJSON preserves archived tool arguments", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, Content: "[search_docs]", ContentLength: len("[search_docs]"),
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call-nav-1", ToolName: "search_docs", Category: "Search",
					InputJSON: `{"query":"schema 43"}`,
				}},
			}},
		}
		candidate := openClawSQLiteCandidate([]db.Message{{
			Ordinal: 0, Role: "assistant", Timestamp: tCall, Content: "[search_docs]", ContentLength: len("[search_docs]"),
			HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call-nav-1", ToolName: "search_docs", Category: "Search",
			}},
		}}, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryPreserve, got.Action)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
		assert.Equal(t, `{"query":"schema 43"}`, got.Candidate.Messages[0].ToolCalls[0].InputJSON)
	})

	t.Run("offload image policy normalizes inline images against stored references so appends sync", func(t *testing.T) {
		t.Parallel()
		tNext := timeutil.Format(time.Date(2026, 9, 22, 10, 0, 5, 0, time.UTC))
		storedOffloaded, _ := db.ProjectToolResultImagesWithoutWriting(
			[]db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_img", ToolName: "read", Category: "Read",
					ResultContent: imgOut, ResultContentLength: len(imgOut),
				}},
			}},
			config.ToolResultImagesOffload, ".",
		)
		require.NotEqual(t, imgOut, storedOffloaded[0].ToolCalls[0].ResultContent)

		prior := &ingest.PriorSession{
			Session:  db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: storedOffloaded,
		}
		candidate := openClawSQLiteCandidate([]db.Message{
			{
				Ordinal: 0, Role: "assistant", Timestamp: tCall, HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_img", ToolName: "read", Category: "Read",
					ResultContent: imgOut, ResultContentLength: len(imgOut),
				}},
			},
			{
				Ordinal: 1, Role: "user", Timestamp: tNext,
				Content: "appended after offload", ContentLength: len("appended after offload"),
			},
		}, true)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				ToolResultImages: config.ToolResultImagesOffload,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryReplace, got.Action)
		assert.False(t, got.PriorContributed)
		require.Len(t, got.Candidate.Messages, 2)
		assert.Equal(t, "appended after offload", got.Candidate.Messages[1].Content)
	})
}

func TestBlockedCategorySet(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input []string
		check string
		want  bool
	}{
		{"lowercase MCP", []string{"mcp"}, "MCP", true},
		{"exact match", []string{"Read"}, "Read", true},
		{"lowercase normalized", []string{"read"}, "Read", true},
		{"uppercase normalized", []string{"GLOB"}, "Glob", true},
		{"trimmed", []string{" Read "}, "Read", true},
		{"empty entry skipped", []string{""}, "Read", false},
		{"nil input", nil, "Read", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := ingest.BlockedCategorySet(tt.input)
			got := m[tt.check]
			assert.Equal(t, tt.want, got,
				"blockedCategorySet(%v)[%q]", tt.input, tt.check)
		})
	}
}

func TestBlockedResultFilterMatchesMCPCase(t *testing.T) {
	filter := ingest.BlockedResultFilter([]string{"mCp"})
	filtered := filter([]db.Message{{ToolCalls: []db.ToolCall{{Category: "MCP", ResultContent: "example result"}}}})
	require.Len(t, filtered, 1)
	require.Len(t, filtered[0].ToolCalls, 1)
	assert.Empty(t, filtered[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len("example result"), filtered[0].ToolCalls[0].ResultContentLength)
}
