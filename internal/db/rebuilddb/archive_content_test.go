package rebuilddb

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"go.kenn.io/agentsview/internal/db/searchdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestTranscriptArchiveRedactsQuotedToolRenderingFromDialogue(t *testing.T) {
	for _, path := range []string{"write", "orphaned", "trashed"} {
		for _, tc := range []struct{ name, content string }{
			{"both-fields", "Kept prose.\n[Bash]\n$ cat archiveargumentsecret"},
			{"dialogue-only", "Kept prose.\n[Bash]"},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				source := testDB(t)
				if path == "write" {
					source.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				require.NoError(t, source.UpsertSession(t.Context(), db.Session{
					ID: "quoted-tool", Project: "project", Agent: "claude", Machine: "local",
					MessageCount: 1,
				}))
				dialogue := "Kept prose.\n[Bash]\n$ cat archiveargumentsecret"
				require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{
					SessionID: "quoted-tool", Role: "assistant", HasToolUse: true,
					Content: tc.content, DialogueText: &dialogue,
					ToolCalls: []db.ToolCall{{
						ToolName: "Bash", Category: "Bash", ToolUseID: "quoted-call",
						InputJSON: `{"command":"cat archiveargumentsecret"}`, Rendering: "[Bash]\n$ cat archiveargumentsecret",
					}},
				}}))
				destination := source
				if path != "write" {
					destination = testDB(t)
					destination.SetArchiveContent(config.ArchiveContentTranscripts)
					copyData := func(ctx context.Context, sourcePath string) ([]string, error) {
						return destination.CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
					}
					if path == "trashed" {
						require.NoError(t, source.SoftDeleteSession(t.Context(), "quoted-tool"))
						copyData = destination.CopyTrashedDataFrom
					}
					copied, err := copyData(t.Context(), source.Path())
					require.NoError(t, err)
					require.Equal(t, []string{"quoted-tool"}, copied)
					if path == "trashed" {
						_, err = destination.RestoreSession(t.Context(), "quoted-tool")
						require.NoError(t, err)
					}
				}
				messages, err := destination.GetAllMessages(t.Context(), "quoted-tool")
				require.NoError(t, err)
				require.Len(t, messages, 1)
				assert.Equal(t, "Kept prose.\n[Bash]", messages[0].Content)
				require.NotNil(t, messages[0].DialogueText)
				assert.Equal(t, "Kept prose.\n[Bash]", *messages[0].DialogueText)
				for _, mode := range []string{"substring", "fts"} {
					filter := db.ContentSearchFilter{
						Pattern: "archiveargumentsecret", Mode: mode, Sources: []string{"messages"},
						SessionID: "quoted-tool", IncludeOneShot: true, IncludeAutomated: true, IncludeChildren: true,
					}
					page, err := searchdb.New(destination.DB).SearchContent(t.Context(), filter)
					require.NoError(t, err)
					assert.Empty(t, page.Matches, mode)
					filter.Pattern = "prose"
					page, err = searchdb.New(destination.DB).SearchContent(t.Context(), filter)
					require.NoError(t, err)
					assert.Len(t, page.Matches, 1, mode)
				}
			})
		}
	}
}

func TestTranscriptArchiveRedactsOverlappingToolRenderings(t *testing.T) {
	for _, path := range []string{"write", "orphaned", "trashed"} {
		for _, reverseCalls := range []bool{false, true} {
			name := path + "/short-first"
			if reverseCalls {
				name = path + "/long-first"
			}
			t.Run(name, func(t *testing.T) {
				source := testDB(t)
				if path == "write" {
					source.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				require.NoError(t, source.UpsertSession(t.Context(), db.Session{
					ID: "overlapping", Project: "project", Agent: "claude", Machine: "local",
				}))
				calls := []db.ToolCall{
					{
						ToolName: "Bash", Category: "Bash", ToolUseID: "short",
						InputJSON: `{"command":"echo"}`, Rendering: "[Bash]\n$ echo",
					},
					{
						ToolName: "Bash", Category: "Bash", ToolUseID: "long",
						InputJSON: `{"command":"echo SECRET"}`, Rendering: "[Bash]\n$ echo SECRET",
					},
				}
				if reverseCalls {
					slices.Reverse(calls)
				}
				require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{
					SessionID: "overlapping", Role: "assistant", HasToolUse: true,
					Content:   "before\n[Bash]\n$ echo\nbetween\n[Bash]\n$ echo SECRET\nagain\n[Bash]\n$ echo SECRET\nafter",
					ToolCalls: calls,
				}}))
				destination := source
				if path != "write" {
					destination = testDB(t)
					destination.SetArchiveContent(config.ArchiveContentTranscripts)
					copyData := func(ctx context.Context, sourcePath string) ([]string, error) {
						return destination.CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
					}
					if path == "trashed" {
						require.NoError(t, source.SoftDeleteSession(t.Context(), "overlapping"))
						copyData = destination.CopyTrashedDataFrom
					}
					copied, err := copyData(t.Context(), source.Path())
					require.NoError(t, err)
					require.Len(t, copied, 1)
				}
				messages, err := destination.GetAllMessages(t.Context(), "overlapping")
				require.NoError(t, err)
				require.Len(t, messages, 1)
				assert.Equal(t, "before\n[Bash]\nbetween\n[Bash]\nagain\n[Bash]\nafter", messages[0].Content)
				assert.Equal(t, len(messages[0].Content), messages[0].ContentLength)
				require.Len(t, messages[0].ToolCalls, 2)
				for _, call := range messages[0].ToolCalls {
					assert.Empty(t, call.InputJSON)
				}
			})
		}
	}
}

// These are persisted row shapes from the provider parsers. Rendering is
// deliberately absent: the archive does not store ParsedToolCall.Rendering.
func TestCopiedTranscriptsDropUnrecoverableToolText(t *testing.T) {
	cases := []struct {
		name, agent string
		version     int
		message     db.Message
		want        string
	}{
		{
			name: "openhands-terminal-summary", agent: "openhands", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n\n[Bash: inspect ]\nprivate summary]\n$ cat credentials.txt\n[Thinking]\nafter action\n[/Thinking]",
				ToolCalls: []db.ToolCall{{ToolName: "terminal", Category: "Bash", InputJSON: `{"command":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n\n[Bash]",
		},
		{
			name: "openhands-custom-summary", agent: "openhands", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Looking up details.\n\n[lookup: private summary]",
				ToolCalls: []db.ToolCall{{ToolName: "lookup", Category: "Tool", InputJSON: `{}`}},
			},
			want: "Looking up details.\n\n[lookup]",
		},
		{
			name: "openhands-without-summary", agent: "openhands", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n\n[Bash]\n$ cat credentials.txt",
				ToolCalls: []db.ToolCall{{ToolName: "terminal", Category: "Bash", InputJSON: `{"command":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n\n[Bash]",
		},
		{
			name: "kimi-glob", agent: "kimi", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Finding files.\n[Glob: confidential-pattern]",
				ToolCalls: []db.ToolCall{{ToolName: "Glob", Category: "Glob", InputJSON: `{"pattern":"confidential-pattern"}`}},
			},
			want: "Finding files.\n[Glob]",
		},
		{
			name: "kimi-work-grep", agent: "kimi-work", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Searching text.\n[Grep: confidential-pattern]",
				ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", InputJSON: `{"pattern":"confidential-pattern"}`}},
			},
			want: "Searching text.\n[Grep]",
		},
		{
			name: "kimi-bash", agent: "kimi", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash: inspect credentials]\n$ cat credentials.txt",
				ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat credentials.txt","description":"inspect credentials"}`}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			// Codex summary is outside arguments and is not stored in InputJSON.
			name: "codex-summary", agent: "codex", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash: inspect credentials]\n$ cat credentials.txt",
				ToolCalls: []db.ToolCall{{ToolName: "exec_command", Category: "Bash", InputJSON: `{"cmd":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			name: "codex-custom-summary", agent: "codex", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Tool: inspect]\ninspect credentials.txt",
				ToolCalls: []db.ToolCall{{ToolName: "inspect", Category: "Other", InputJSON: `{"path":"credentials.txt"}`}},
			},
			want: "Inspecting files.\n[Tool]",
		},
		{
			// Codex also accepts command arguments as non-JSON text.
			name: "codex-raw-command", agent: "codex", version: 100,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash]\n$ cat credentials.txt",
				ToolCalls: []db.ToolCall{{ToolName: "exec_command", Category: "Bash", InputJSON: "cat credentials.txt"}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			// Pre-upgrade iFlow read_file calls with absolute_path rendered an empty Read header.
			name: "iflow-legacy-empty-read", agent: "iflow", version: 105,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Reading.\n[Read: ]\nThe file is fine.",
				ToolCalls: []db.ToolCall{{ToolName: "read_file", Category: "Read", InputJSON: `{"absolute_path":"/w/a.go"}`}},
			},
			want: "Reading.\n[Read]\nThe file is fine.",
		},
		{
			// Pre-upgrade Antigravity view_file headers used the raw URI basename.
			name: "antigravity-legacy-uri-view-file", agent: "antigravity-cli", version: 282,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content: "[Read: a%20b.go]\n[Read: c%20d.go]",
				ToolCalls: []db.ToolCall{
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePathURI":"file:///w/a%20b.go"}`},
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePathURI":"file:///w/c%20d.go"}`},
				},
			},
			want: "[Read: view_file]\n[Read: view_file]",
		},
		{
			// Pre-upgrade Antigravity view_file headers used host filepath.Base on AbsolutePath.
			name: "antigravity-legacy-windows-path-view-file", agent: "antigravity-cli", version: 282,
			message: db.Message{
				Role: "assistant", HasToolUse: true,
				Content: "[Read: " + filepath.Base(`C:\w\a.go`) + "]\n[Read: " + filepath.Base(`C:\w\b.go`) + "]",
				ToolCalls: []db.ToolCall{
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePath":"C:\\w\\a.go"}`},
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePath":"C:\\w\\b.go"}`},
				},
			},
			want: "[Read: view_file]\n[Read: view_file]",
		},
		{
			name: "legacy-codex", agent: "codex", version: 104,
			message: db.Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-traex", agent: "traex", version: 104,
			message: db.Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-augure-code", agent: "augure-code", version: 104,
			message: db.Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-zencoder", agent: "zencoder", version: 104,
			message: db.Message{Role: "user", IsSystem: true, Content: "system text from a tool result"},
		},
		{
			name: "legacy-codex-reply", agent: "codex", version: 104,
			message: db.Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-traex-reply", agent: "traex", version: 104,
			message: db.Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-augure-code-reply", agent: "augure-code", version: 104,
			message: db.Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-zencoder-prompt", agent: "zencoder", version: 104,
			message: db.Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-codex", agent: "codex", version: 105,
			message: db.Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-traex", agent: "traex", version: 105,
			message: db.Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-augure-code", agent: "augure-code", version: 105,
			message: db.Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-zencoder", agent: "zencoder", version: 105,
			message: db.Message{Role: "user", IsSystem: true, Content: "ordinary notice"}, want: "ordinary notice",
		},
	}
	for _, trashed := range []bool{false, true} {
		name := "orphaned"
		if trashed {
			name = "trashed"
		}
		t.Run(name, func(t *testing.T) {
			source := testDB(t)
			for _, tc := range cases {
				require.NoError(t, source.UpsertSession(t.Context(), db.Session{
					ID: tc.name, Project: "project", Agent: tc.agent, Machine: "local",
				}))
				message := tc.message
				message.SessionID = tc.name
				message.ContentLength = len(message.Content)
				require.NoError(t, source.InsertMessages(t.Context(), []db.Message{message}))
				require.NoError(t, source.SetSessionDataVersion(t.Context(), tc.name, tc.version))
				if trashed {
					require.NoError(t, source.SoftDeleteSession(t.Context(), tc.name))
				}
			}
			destination := testDB(t)
			destination.SetArchiveContent(config.ArchiveContentTranscripts)
			copyData := func(ctx context.Context, sourcePath string) ([]string, error) {
				return destination.CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
			}
			if trashed {
				copyData = destination.CopyTrashedDataFrom
			}
			copied, err := copyData(t.Context(), source.Path())
			require.NoError(t, err)
			require.Len(t, copied, len(cases))
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					messages, err := destination.GetAllMessages(t.Context(), tc.name)
					require.NoError(t, err)
					require.Len(t, messages, 1)
					assert.Equal(t, tc.want, messages[0].Content)
					assert.Equal(t, len(tc.want), messages[0].ContentLength)
					for _, call := range messages[0].ToolCalls {
						assert.Empty(t, call.InputJSON)
					}
				})
			}
		})
	}
}

func TestCopyCodexUsagePreservesClassification(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "codex-test", Agent: "traex", FilePath: new("/synthetic/session.jsonl")}))
	require.NoError(t, source.InsertMessages(t.Context(), []db.Message{
		{SessionID: "codex-test", Ordinal: 0, Role: "user", Content: "prompt"},
		{SessionID: "codex-test", Ordinal: 1, Role: "assistant", Model: "model-a", HasThinking: true, ThinkingText: "reasoning"},
		{SessionID: "codex-test", Ordinal: 2, Role: "assistant", Model: "model-a", HasToolUse: true, Content: "call", ToolCalls: []db.ToolCall{{ToolName: "shell", ToolUseID: "call-1"}}},
		{SessionID: "codex-test", Ordinal: 3, Role: "assistant", Model: "model-a", IsSystem: true, TokenUsage: []byte(`{"output_tokens":5}`)},
	}))
	destination := testDB(t)
	destination.SetArchiveContent(config.ArchiveContentUsage)
	copied, err := destination.CopyOrphanedDataFromExcluding(t.Context(), source.Path(), nil)
	require.NoError(t, err)
	require.Len(t, copied, 1)
	messages, err := destination.GetAllMessages(t.Context(), "codex-test")
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, db.UsageReplyBoundarySource, messages[0].SourceType)
	assert.True(t, messages[1].HasThinking)
	assert.True(t, messages[2].HasToolUse)
	assert.True(t, messages[3].IsSystem)
	for _, msg := range messages {
		assert.Empty(t, msg.Content)
		assert.Empty(t, msg.ThinkingText)
	}
}

func harnessDeliveryMessages(sessionID string) []db.Message {
	messages := []db.Message{{SessionID: sessionID, Ordinal: 0, Role: "user", Content: "typed prompt", Timestamp: "2026-01-01T00:00:00Z"}}
	for i := 1; i <= 4; i++ {
		messages = append(messages, db.Message{
			SessionID: sessionID, Ordinal: i, Role: "user", Content: "delivery",
			Timestamp:     "2026-01-01T00:00:0" + string(rune('0'+i)) + "Z",
			SourceSubtype: parser.SourceSubtypeHarnessMessage,
		})
	}
	return messages
}

func countPromptRows(t *testing.T, database *Rebuild, sessionID string) int {
	t.Helper()
	var n int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user' AND is_system = 0 AND `+db.CountsAsPromptSQL("source_subtype"),
		sessionID).Scan(&n))
	return n
}

func TestUsageOnlyBoundariesExcludeInheritedAndHarnessPrompts(t *testing.T) {
	rows := append(harnessDeliveryMessages("s"), db.Message{SessionID: "s", Ordinal: 5, Role: "user", Content: "copied", SourceType: parser.SourceTypeInherited}, db.Message{SessionID: "s", Ordinal: 6, Role: "assistant", Content: "copied", SourceType: parser.SourceTypeInherited})
	t.Run("projection", func(t *testing.T) {
		database := testDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "s", Agent: "claude"}))
		require.NoError(t, database.InsertMessages(t.Context(), rows))
		assert.Equal(t, 1, countPromptRows(t, database, "s"))
		messages, err := database.GetAllMessages(t.Context(), "s")
		require.NoError(t, err)
		require.Len(t, messages, 5)
	})
	t.Run("copy", func(t *testing.T) {
		source := testDB(t)
		require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "s", Agent: "claude", FilePath: new("/synthetic/session.jsonl")}))
		require.NoError(t, source.InsertMessages(t.Context(), rows))
		destination := testDB(t)
		destination.SetArchiveContent(config.ArchiveContentUsage)
		copied, err := destination.CopyOrphanedDataFromExcluding(t.Context(), source.Path(), nil)
		require.NoError(t, err)
		require.Len(t, copied, 1)
		assert.Equal(t, 1, countPromptRows(t, destination, "s"))
		messages, err := destination.GetAllMessages(t.Context(), "s")
		require.NoError(t, err)
		require.Len(t, messages, 5)
	})
}

func TestArchiveHiddenUsage(t *testing.T) {
	msg := db.Message{SessionID: "pi-test", Role: "assistant", Model: "model", IsSystem: true, TokenUsage: []byte(`{"output_tokens":7}`)}
	projected := db.UsageOnlyMessages([]db.Message{msg}, "pi", false)
	require.Len(t, projected, 1)
	assert.True(t, projected[0].IsSystem)

	source := testDB(t)
	require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: msg.SessionID, Agent: "pi", FilePath: new("/synthetic/session.jsonl")}))
	require.NoError(t, source.InsertMessages(t.Context(), []db.Message{msg}))
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentUsage)
	_, err := dest.CopyOrphanedDataFromExcluding(t.Context(), source.Path(), nil)
	require.NoError(t, err)
	rows, err := dest.GetAllMessages(t.Context(), msg.SessionID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].IsSystem)
}

func TestUsageOnlyForgeRetainsContentFreeCompactBoundaries(t *testing.T) {
	t.Parallel()
	rows := []db.Message{
		{SessionID: "forge:s", Ordinal: 0, Role: "user", Content: "prompt"},
		{SessionID: "forge:s", Ordinal: 1, Role: "assistant", Model: "claude-sonnet-4", Content: "reply 1", OutputTokens: 10, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":100,"output_tokens":10}`)},
		{SessionID: "forge:s", Ordinal: 2, Role: "system", Content: "summary without usage", IsSystem: true, IsCompactBoundary: true},
		{SessionID: "forge:s", Ordinal: 3, Role: "assistant", Model: "claude-sonnet-4", Content: "reply 2", OutputTokens: 20, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":200,"output_tokens":20}`)},
		{SessionID: "forge:s", Ordinal: 4, Role: "system", Model: "claude-sonnet-4", Content: "summary with usage", IsSystem: true, IsCompactBoundary: true, OutputTokens: 5, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":50,"output_tokens":5}`)},
	}
	check := func(t *testing.T, got []db.Message) {
		t.Helper()
		require.Len(t, got, 4)
		assert.Equal(t, "assistant", got[0].Role)
		assert.False(t, got[0].IsCompactBoundary)
		assert.Empty(t, got[0].Content)

		assert.Equal(t, "system", got[1].Role)
		assert.True(t, got[1].IsSystem)
		assert.True(t, got[1].IsCompactBoundary)
		assert.Empty(t, got[1].Content)
		assert.Empty(t, got[1].TokenUsage)

		assert.Equal(t, "assistant", got[2].Role)
		assert.False(t, got[2].IsCompactBoundary)
		assert.Empty(t, got[2].Content)

		assert.Equal(t, "system", got[3].Role)
		assert.True(t, got[3].IsSystem)
		assert.True(t, got[3].IsCompactBoundary)
		assert.Empty(t, got[3].Content)
		assert.Equal(t, 5, got[3].OutputTokens)
	}

	t.Run("projection", func(t *testing.T) {
		t.Parallel()
		_, projected := db.ProjectSessionForStoragePolicy(db.Session{ID: "forge:s", Agent: "forge"}, rows, config.ArchiveContentUsage)
		check(t, projected)
	})

	t.Run("copy", func(t *testing.T) {
		t.Parallel()
		source := testDB(t)
		require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "forge:s", Agent: "forge", FilePath: new("/synthetic/.forge.db#s")}))
		require.NoError(t, source.InsertMessages(t.Context(), rows))
		dest := testDB(t)
		dest.SetArchiveContent(config.ArchiveContentUsage)
		copied, err := dest.CopyOrphanedDataFromExcluding(t.Context(), source.Path(), nil)
		require.NoError(t, err)
		require.Len(t, copied, 1)
		got, err := dest.GetAllMessages(t.Context(), "forge:s")
		require.NoError(t, err)
		check(t, got)
	})

	t.Run("dated forge copy preserves turn identities and digests on usage-only rebuild", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		source := testDB(t)
		const id = "forge:dated-copy"
		seed := coretest.MessageCountWrite(id, 2)
		seed.Session.Agent = "forge"
		seed.Messages[0].Role, seed.Messages[0].Content = "user", "prompt"
		seed.Messages[1].Role, seed.Messages[1].Content = "assistant", "reply A"
		seed.Messages[1].Model = "claude-sonnet-4-6"
		seed.Messages[1].Timestamp = "2026-10-26T10:00:01Z"
		seed.Messages[1].TokenUsage = []byte(`{"input_tokens":100,"output_tokens":50}`)
		seed.Messages[1].OutputTokens, seed.Messages[1].HasOutputTokens = 50, true
		seed.Session.TotalOutputTokens, seed.Session.HasTotalOutputTokens = 50, true
		_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{seed})
		require.NoError(t, err)
		stored, err := source.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = annotationdb.New(source.DB).PinMessage(ctx, id, stored[1].ID, nil)
		require.NoError(t, err)

		// Replace with distinct reply B sharing the exact same timestamp, model, and counters.
		next := coretest.MessageCountWrite(id, 2)
		next.Session.Agent = "forge"
		next.Messages[0].Role, next.Messages[0].Content = "user", "prompt"
		next.Messages[1].Role, next.Messages[1].Content = "assistant", "reply B"
		next.Messages[1].Model = "claude-sonnet-4-6"
		next.Messages[1].Timestamp = "2026-10-26T10:00:01Z"
		next.Messages[1].TokenUsage = []byte(`{"input_tokens":100,"output_tokens":50}`)
		next.Messages[1].OutputTokens, next.Messages[1].HasOutputTokens = 50, true
		next.Session.TotalOutputTokens, next.Session.HasTotalOutputTokens = 50, true
		next.KeepTrashedCopyOnlyOnPinLoss = true
		copyID, err := source.ReplaceSessionKeepingTrashedCopy(ctx, next)
		require.NoError(t, err)
		require.NotEmpty(t, copyID)

		dest := testDB(t)
		dest.SetArchiveContent(config.ArchiveContentUsage)
		_, err = dest.CopyOrphanedDataFromExcluding(ctx, source.Path(), nil)
		require.NoError(t, err)

		liveMsgs, err := dest.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, liveMsgs, 1)
		assert.True(t, db.IsUsageTurnIdentity(liveMsgs[0].SourceUUID), "dated forge live row must receive usage-turn identity")

		copyMsgs, err := dest.GetAllMessages(ctx, copyID)
		require.NoError(t, err)
		require.Len(t, copyMsgs, 1)
		assert.True(t, db.IsUsageTurnIdentity(copyMsgs[0].SourceUUID), "dated forge copy row must receive usage-turn identity")
		assert.NotEqual(t, liveMsgs[0].SourceUUID, copyMsgs[0].SourceUUID, "distinct replies at same timestamp must have distinct identities")

		digests, err := dest.LoadUsageTurnDigests(ctx, id)
		require.NoError(t, err)
		assert.NotEmpty(t, digests[liveMsgs[0].SourceUUID], "usage-only rebuild must persist forge content digests before stripping text")
	})
}
