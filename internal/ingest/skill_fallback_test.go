package ingest_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestPrepareCandidateSkillFrontmatterFallbackAndSessionCaching(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	ts := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

	t.Run("claude Read recovers Nix skill even when Read results are blocked", func(t *testing.T) {
		parsed := parser.ParseResult{
			Session: parser.ParsedSession{ID: "claude:nix-1", Agent: parser.AgentClaude},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "Reading skill", Timestamp: ts,
					HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{
						{
							ToolUseID: "tu-offset",
							ToolName:  "Read",
							Category:  "Read",
							InputJSON: `{"file_path":"` + nixPath + `","offset":80}`,
						},
						{
							ToolUseID: "tu-full",
							ToolName:  "Read",
							Category:  "Read",
							InputJSON: `{"file_path":"` + nixPath + `"}`,
						},
					},
				},
				{
					Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
					ToolResults: []parser.ParsedToolResult{
						{
							ToolUseID:     "tu-offset",
							Source:        "tool_result",
							ContentRaw:    `"    80→details"`,
							ContentLength: len("    80→details"),
						},
						{
							ToolUseID:     "tu-full",
							Source:        "tool_result",
							ContentRaw:    `"     1→---\n     2→name: nix-review\n     3→---\n     4→# Body"`,
							ContentLength: 60,
						},
					},
				},
			},
		}

		cand, err := ingest.PrepareCandidate(t.Context(), parsed, ingest.ContentOptions{
			BlockedResultCategories: map[string]bool{"Read": true},
		})
		require.NoError(t, err)
		require.Len(t, cand.Messages, 1)
		require.Len(t, cand.Messages[0].ToolCalls, 2)
		// Both the earlier offset Read (via session backfill) and the full Read resolve.
		assert.Equal(t, "nix-review", cand.Messages[0].ToolCalls[0].SkillName)
		assert.Equal(t, "nix-review", cand.Messages[0].ToolCalls[1].SkillName)
		// Blocked category still blanks stored result content.
		assert.Empty(t, cand.Messages[0].ToolCalls[1].ResultContent)
	})

	t.Run("codex ResultEvents backfill earlier grep from later cat and stay session-scoped", func(t *testing.T) {
		sessionA := parser.ParseResult{
			Session: parser.ParsedSession{ID: "codex:nix-a", Agent: parser.AgentCodex},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "grep", Timestamp: ts, HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "call-1",
						ToolName:  "exec_command",
						Category:  "Bash",
						InputJSON: `{"cmd":"grep usage ` + nixPath + `"}`,
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call-1",
							Source:    "function_call_output",
							Content:   "Process exited with code 0\nOutput:\n10:usage details",
							Timestamp: ts.Add(time.Second),
						}},
					}},
				},
				{
					Ordinal: 1, Role: parser.RoleAssistant, Content: "cat", Timestamp: ts.Add(2 * time.Second), HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "call-2",
						ToolName:  "exec_command",
						Category:  "Bash",
						InputJSON: `{"cmd":"cat ` + nixPath + `"}`,
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call-2",
							Source:    "function_call_output",
							Content:   "Process exited with code 0\nOutput:\n---\nname: nix-sqlopt\n---\n",
							Timestamp: ts.Add(3 * time.Second),
						}},
					}},
				},
			},
		}

		candA, err := ingest.PrepareCandidate(t.Context(), sessionA, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, candA.Messages, 2)
		assert.Equal(t, "nix-sqlopt", candA.Messages[0].ToolCalls[0].SkillName)
		assert.Equal(t, "nix-sqlopt", candA.Messages[1].ToolCalls[0].SkillName)

		// Session B only runs grep on the same path; session A's cache must not leak into session B.
		sessionB := parser.ParseResult{
			Session: parser.ParsedSession{ID: "codex:nix-b", Agent: parser.AgentCodex},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "grep", Timestamp: ts, HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "call-1",
						ToolName:  "exec_command",
						Category:  "Bash",
						InputJSON: `{"cmd":"grep usage ` + nixPath + `"}`,
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call-1",
							Source:    "function_call_output",
							Content:   "Process exited with code 0\nOutput:\n10:usage details",
							Timestamp: ts.Add(time.Second),
						}},
					}},
				},
			},
		}

		candB, err := ingest.PrepareCandidate(t.Context(), sessionB, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, candB.Messages, 1)
		assert.Empty(t, candB.Messages[0].ToolCalls[0].SkillName)
	})

	t.Run("errored tool results do not infer skill names", func(t *testing.T) {
		parsed := parser.ParseResult{
			Session: parser.ParsedSession{ID: "claude:err", Agent: parser.AgentClaude},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "Reading", Timestamp: ts, HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "tu-err",
						ToolName:  "Read",
						Category:  "Read",
						InputJSON: `{"file_path":"` + nixPath + `"}`,
					}},
				},
				{
					Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID:     "tu-err",
						Source:        "tool_result",
						Status:        "errored",
						ContentRaw:    `"---\nname: should-not-match\n---\n"`,
						ContentLength: 32,
					}},
				},
			},
		}

		cand, err := ingest.PrepareCandidate(t.Context(), parsed, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, cand.Messages, 1)
		assert.Empty(t, cand.Messages[0].ToolCalls[0].SkillName)
	})

	t.Run("superseding error or non-frontmatter tool result clears provisional fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status string
			raw    string
		}{
			{name: "superseded_by_error", status: "errored", raw: `"command failed"`},
			{name: "superseded_by_non_frontmatter", status: "", raw: `"plain output without frontmatter"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				parsed := parser.ParseResult{
					Session: parser.ParsedSession{ID: "claude:multi-" + tc.name, Agent: parser.AgentClaude},
					Messages: []parser.ParsedMessage{
						{
							Ordinal: 0, Role: parser.RoleAssistant, Content: "Reading", Timestamp: ts, HasToolUse: true,
							ToolCalls: []parser.ParsedToolCall{{
								ToolUseID: "tu-1",
								ToolName:  "Read",
								Category:  "Read",
								InputJSON: `{"file_path":"` + nixPath + `"}`,
							}},
						},
						{
							Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
							ToolResults: []parser.ParsedToolResult{
								{
									ToolUseID:     "tu-1",
									ContentRaw:    `"---\nname: stale-first\n---\n"`,
									ContentLength: 27,
								},
								{
									ToolUseID:     "tu-1",
									Status:        tc.status,
									ContentRaw:    tc.raw,
									ContentLength: len(tc.raw),
								},
							},
						},
					},
				}
				cand, err := ingest.PrepareCandidate(t.Context(), parsed, ingest.ContentOptions{})
				require.NoError(t, err)
				require.Len(t, cand.Messages, 1)
				assert.Empty(t, cand.Messages[0].ToolCalls[0].SkillName)
			})
		}
	})

	t.Run("session cwd links relative and absolute SKILL.md reads", func(t *testing.T) {
		parsed := parser.ParseResult{
			Session: parser.ParsedSession{
				ID:    "codex:cwd-share",
				Agent: parser.AgentCodex,
				Cwd:   "/workspace/demo",
			},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "grep", Timestamp: ts, HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "call-1",
						ToolName:  "exec_command",
						Category:  "Bash",
						InputJSON: `{"cmd":"grep usage /workspace/demo/SKILL.md"}`,
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call-1",
							Source:    "function_call_output",
							Content:   "Process exited with code 0\nOutput:\n10:usage",
							Timestamp: ts.Add(time.Second),
						}},
					}},
				},
				{
					Ordinal: 1, Role: parser.RoleAssistant, Content: "cat", Timestamp: ts.Add(2 * time.Second), HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "call-2",
						ToolName:  "exec_command",
						Category:  "Bash",
						InputJSON: `{"cmd":"cat SKILL.md"}`,
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call-2",
							Source:    "function_call_output",
							Content:   "Process exited with code 0\nOutput:\n---\nname: cwd-shared-skill\n---\n",
							Timestamp: ts.Add(3 * time.Second),
						}},
					}},
				},
			},
		}

		cand, err := ingest.PrepareCandidate(t.Context(), parsed, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, cand.Messages, 2)
		assert.Equal(t, "cwd-shared-skill", cand.Messages[0].ToolCalls[0].SkillName)
		assert.Equal(t, "cwd-shared-skill", cand.Messages[1].ToolCalls[0].SkillName)
	})

	t.Run("providers outside SkillMDInferenceProviders skip tool-result fallback", func(t *testing.T) {
		parsed := parser.ParseResult{
			Session: parser.ParsedSession{ID: "gemini:no-skill", Agent: parser.AgentGemini},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "read", Timestamp: ts, HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "g-1",
						ToolName:  "read_file",
						Category:  "Read",
						InputJSON: `{"file_path":"` + nixPath + `"}`,
					}},
				},
				{
					Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID:     "g-1",
						Source:        "tool_result",
						ContentRaw:    `"---\nname: gemini-should-skip\n---\n"`,
						ContentLength: 34,
					}},
				},
			},
		}
		cand, err := ingest.PrepareCandidate(t.Context(), parsed, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, cand.Messages, 1)
		assert.Empty(t, cand.Messages[0].ToolCalls[0].SkillName)
	})
}
