package db

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/docbank/document/ocr"
)

func TestOpenUsageOnlyPreservesStoredAutomationClassification(t *testing.T) {
	for name, reopen := range map[string]func(context.Context, string, config.ArchiveContent) (*DB, error){
		"maintained": OpenWithArchiveContent,
		"isolated":   OpenIsolatedWithArchiveContent,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			database, err := OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
			require.NoError(t, err)

			prompt := "You are a code reviewer. Review the code changes shown below."
			startedAt := "2026-08-31T10:00:00Z"
			require.NoError(t, database.UpsertSession(t.Context(), Session{
				ID: "automated", Project: "project", Agent: "claude", Machine: "local",
				FirstMessage: &prompt, StartedAt: &startedAt, UserMessageCount: 1,
			}))
			require.NoError(t, database.Close())

			reopened, err := reopen(t.Context(), path, config.ArchiveContentUsage)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			stored, err := reopened.GetSessionFull(t.Context(), "automated")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.True(t, stored.IsAutomated,
				"startup migrations cannot reclassify discarded transcript text")
			assert.Nil(t, stored.FirstMessage)
		})
	}
}

func TestUsageOnlyAuditPreservesLegacyHeadlessAutomation(t *testing.T) {
	for _, hash := range []string{"old-classifier", ClassifierHash()} {
		t.Run(hash, func(t *testing.T) {
			database := testDB(t)
			database.SetArchiveContent(config.ArchiveContentUsage)
			_, err := database.getWriter().Exec(t.Context(), `INSERT INTO sessions (id, machine, project, agent, session_kind, user_message_count, is_automated) VALUES
				('codex-headless', 'local', 'project', 'codex', 'headless', 2, 1),
				('codex-interactive', 'local', 'project', 'codex', '', 2, 0)`)
			require.NoError(t, err)
			_, err = database.getWriter().Exec(t.Context(), `UPDATE stats SET value = ? WHERE key = ?`, hash, ClassifierHashKey)
			require.NoError(t, err)
			require.NoError(t, database.backfillIsAutomatedLocked(t.Context(), database.getWriter()))
			for id, want := range map[string]bool{"codex-headless": true, "codex-interactive": false} {
				stored, err := database.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, stored)
				assert.Equal(t, want, stored.IsAutomated, id)
			}
		})
	}
}

func TestUsageOnlyUpsertsPreserveAutomationWithoutPreview(t *testing.T) {
	for _, writeKind := range []string{"direct", "identity", "batch", "prepared"} {
		t.Run(writeKind, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				policy    config.ArchiveContent
				preview   *string
				userCount int
				want      bool
			}{
				{name: "missing-preview", policy: config.ArchiveContentUsage, userCount: 1, want: true},
				{name: "second-user-turn", policy: config.ArchiveContentUsage, userCount: 2},
				{name: "interactive-preview", policy: config.ArchiveContentUsage, preview: new("explain this function"), userCount: 1},
				{name: "full-policy", policy: config.ArchiveContentFull, userCount: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					database := testDB(t)
					database.SetArchiveContent(tc.policy)
					session := Session{
						ID: "automated", Project: "project", Agent: "claude", Machine: "local",
						FirstMessage: new("You are a code reviewer. Review the code changes shown below."), UserMessageCount: 1,
					}
					require.NoError(t, database.UpsertSession(t.Context(), session))
					stored, err := database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					require.True(t, stored.IsAutomated)
					session.FirstMessage = tc.preview
					session.UserMessageCount = tc.userCount
					switch writeKind {
					case "direct":
						err = database.UpsertSession(t.Context(), session)
					case "identity":
						err = database.UpsertSessionWithProjectIdentity(t.Context(), session,
							export.ProjectIdentityObservation{SessionID: session.ID, Project: "project", Machine: "local"}, "project")
					case "batch":
						_, err = database.WriteSessionBatch([]SessionBatchWrite{{Session: session}})
					case "prepared":
						session, _ = ProjectSessionForStoragePolicy(session, nil, tc.policy)
						err = database.UpsertSession(t.Context(), session)
					}
					require.NoError(t, err)
					stored, err = database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					assert.Equal(t, tc.want, stored.IsAutomated)
				})
			}
		})
	}
}

func TestUsageOnlyStoragePolicyOwnsDirectAndBatchWrites(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.Equal(t, config.ArchiveContentUsage, database.ArchiveContent())

	privateTitle := "private conversation title · Aug 31 10:00"
	privatePrompt := "You are a code reviewer. Review the code changes shown below."
	startedAt := "2026-08-31T10:00:00Z"
	session := Session{
		ID: "direct", Project: "project", Agent: "claude", Machine: "local",
		FirstMessage: &privatePrompt, DisplayName: &privateTitle,
		SessionName: &privateTitle, PreserveSessionName: true,
		GroupKey:     "job-a",
		StartedAt:    &startedAt,
		MessageCount: 4, UserMessageCount: 1,
		SecretLeakCount: 2, SecretsRulesVersion: "private-rules",
		ToolFailureSignalCount: 3, Outcome: "failure",
		QualitySignalVersion: CurrentQualitySignalVersion,
	}
	require.NoError(t, database.UpsertSession(t.Context(), session))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), session.ID, []Message{
		{SessionID: session.ID, Ordinal: 0, Role: "user", Content: privatePrompt},
		{SessionID: session.ID, Ordinal: 1, Role: "tool", Content: "private tool output"},
		{SessionID: session.ID, Ordinal: 2, Role: "assistant", Model: "model-a", Content: "private response"},
		{SessionID: session.ID, Ordinal: 3, Role: "assistant", Model: "model-a", Content: "private billed response", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`)},
	}))
	require.NoError(t, database.UpdateSessionSignals(t.Context(),
		session.ID, SessionSignalUpdate{
			ToolFailureSignalCount: 4,
			Outcome:                "failure",
			QualitySignals: QualitySignals{
				ShortPromptCount: 3,
			},
		},
	))
	require.NoError(t, database.ReplaceSessionSecretFindings(t.Context(),
		session.ID,
		[]SecretFinding{{
			SessionID: session.ID,
			RuleName:  "private-secret-rule",
		}},
		1,
		"private-rules",
	))

	assertUsageOnlyStoredSession(t, database, session.ID, []int{0, 2, 3})
	replacementTitle := "title added after the initial import · Aug 31 10:00"
	require.NoError(t, database.RefreshSessionName(t.Context(), session.ID, &replacementTitle))
	require.NoError(t, database.RenameSession(t.Context(), session.ID, &replacementTitle))
	stored, err := database.GetSessionFull(t.Context(), session.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, stored.IsAutomated,
		"classification must be derived before private prompt text is discarded")
	assert.Nil(t, stored.SessionName)
	assert.Nil(t, stored.DisplayName)

	batchSession := session
	batchSession.ID = "batch"
	batchSession.IsAutomated = true
	result, err := database.WriteSessionBatch([]SessionBatchWrite{{
		Session: batchSession,
		Messages: []Message{
			{SessionID: batchSession.ID, Ordinal: 0, Role: "user", Content: "private batch prompt"},
			{SessionID: batchSession.ID, Ordinal: 1, Role: "assistant", Model: "model-b", Content: "private batch response", TokenUsage: []byte(`{"input_tokens":20,"output_tokens":4}`)},
		},
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assertUsageOnlyStoredSession(t, database, batchSession.ID, []int{0, 1})

	incrementalSession := session
	incrementalSession.ID = "incremental"
	incrementalSession.FirstMessage = nil
	incrementalSession.IsAutomated = false
	incrementalSession.MessageCount = 0
	incrementalSession.UserMessageCount = 0
	require.NoError(t, database.UpsertSession(t.Context(), incrementalSession))
	_, err = database.WriteSessionIncremental(t.Context(),
		incrementalSession.ID,
		[]Message{{
			SessionID: incrementalSession.ID, Ordinal: 0,
			Role: "user", Content: privatePrompt,
		}},
		IncrementalSessionUpdate{MsgCount: 1, UserMsgCount: 1},
	)
	require.NoError(t, err)
	assertUsageOnlyStoredSession(t, database, incrementalSession.ID, []int{0})
	incrementalStored, err := database.GetSessionFull(
		t.Context(), incrementalSession.ID,
	)
	require.NoError(t, err)
	require.NotNil(t, incrementalStored)
	assert.True(t, incrementalStored.IsAutomated,
		"incremental classification must use text before it is discarded")

	_, err = database.WriteSessionIncremental(t.Context(),
		incrementalSession.ID,
		[]Message{{
			SessionID: incrementalSession.ID, Ordinal: 1,
			Role: "user", Content: "a second interactive turn",
		}},
		IncrementalSessionUpdate{MsgCount: 2, UserMsgCount: 2},
	)
	require.NoError(t, err)
	incrementalStored, err = database.GetSessionFull(
		t.Context(), incrementalSession.ID,
	)
	require.NoError(t, err)
	require.NotNil(t, incrementalStored)
	assert.False(t, incrementalStored.IsAutomated,
		"a second user turn conclusively demotes text-derived automation")
}

func TestUsageOnlyStoragePreservesContentFreeIncrementalSubagentEdge(
	t *testing.T,
) {
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)

	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "parent", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "child", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))

	_, err := database.WriteSessionIncremental(t.Context(),
		"parent",
		[]Message{{
			SessionID: "parent", Ordinal: 0, Role: "assistant",
			Model: "model-a", Content: "private delegated work",
			HasToolUse: true,
			ToolCalls: []ToolCall{{
				ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-1",
				InputJSON: `{"prompt":"private subagent prompt"}`,
			}},
		}},
		IncrementalSessionUpdate{
			MsgCount: 1,
			SubagentLinks: []ToolCallSubagentLink{{
				ToolUseID: "tool-use-1", SubagentSessionID: "child",
				ResultContent: "private subagent result", ResultContentLen: 23,
				ResultEvents: []ToolResultEvent{{Content: "private subagent result", ContentLength: 23, Status: "errored"}},
				HasResult:    true,
			}},
		},
	)
	require.NoError(t, err)
	require.NoError(t, database.LinkSubagentSessions())

	child, err := database.GetSession(t.Context(), "child")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "parent", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)

	messages, err := database.GetAllMessages(t.Context(), "parent")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	assert.Equal(t, "tool-use-1", call.ToolUseID)
	assert.Equal(t, "child", call.SubagentSessionID)
	assert.Equal(t, "subagent", call.ToolName)
	assert.Equal(t, "Task", call.Category)
	assert.Empty(t, call.InputJSON)
	assert.Empty(t, call.SkillName)
	assert.Empty(t, call.ResultContent)
	assert.Zero(t, call.ResultContentLength)
	assert.Empty(t, call.ResultEvents)
}

func assertUsageOnlyStoredSession(
	t *testing.T, database *DB, sessionID string, wantOrdinals []int,
) {
	t.Helper()

	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.FirstMessage)
	assert.Nil(t, session.DisplayName)
	assert.Nil(t, session.SessionName)
	assert.Zero(t, session.SecretLeakCount)
	assert.Empty(t, session.SecretsRulesVersion)
	assert.Zero(t, session.ToolFailureSignalCount)
	assert.Empty(t, session.Outcome)
	assert.Equal(t, CurrentQualitySignalVersion, session.QualitySignalVersion)
	findings, err := database.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	assert.Empty(t, findings)

	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	ordinals := make([]int, len(messages))
	for index, message := range messages {
		ordinals[index] = message.Ordinal
		assert.Empty(t, message.Content)
		assert.Empty(t, message.ThinkingText)
		assert.Empty(t, message.ToolCalls)
		assert.Empty(t, message.ToolResults)
	}
	assert.Equal(t, wantOrdinals, ordinals)
}

func TestTranscriptsArchiveContentKeepsTextAndDropsToolPayloads(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentTranscripts)

	title := "conversation title"
	prompt := "please run the build"
	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "transcripts", Project: "project", Agent: "claude",
		Machine: "local", FirstMessage: &prompt, SessionName: &title,
		StartedAt: &startedAt, MessageCount: 2, UserMessageCount: 1,
	}))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "transcripts", []Message{
		{SessionID: "transcripts", Ordinal: 0, Role: "user", Content: prompt},
		{
			SessionID: "transcripts", Ordinal: 1, Role: "assistant",
			Model: "model-a", HasToolUse: true,
			Content:      "running it now\n[Bash: build it]\n$ make build TOKEN=abc",
			ThinkingText: "the build script is make",
			ToolCalls: []ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
				InputJSON:           `{"command":"make build TOKEN=abc","description":"build it"}`,
				ResultContent:       "build output line",
				ResultContentLength: 17,
				ResultEvents: []ToolResultEvent{{
					Source: "tool_result", Status: "ok",
					Content: "build output line", ContentLength: 17,
				}},
			}},
		},
	}))

	stored, err := database.GetSessionFull(t.Context(), "transcripts")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.FirstMessage)
	assert.Equal(t, prompt, *stored.FirstMessage)
	require.NotNil(t, stored.SessionName)
	assert.Equal(t, title, *stored.SessionName)

	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		{
			SessionID: "transcripts", Ordinal: 2, Role: "tool",
			Content: "standalone tool output", ContentLength: 22,
		},
		{
			SessionID: "transcripts", Ordinal: 3, Role: "user", IsSystem: true,
			SourceSubtype: parser.SourceSubtypeToolResult,
			Content:       "unpaired command output", ContentLength: 23,
		},
		{
			SessionID: "transcripts", Ordinal: 4, Role: "user", IsSystem: true,
			Content: "unmarked command output", ContentLength: 23,
			ToolResults: []ToolResult{{
				ContentRaw: "unmarked command output", ContentLength: 23,
			}},
		},
		{
			SessionID: "transcripts", Ordinal: 5, Role: "user",
			Content: "please also run lint", ContentLength: 20,
			ToolResults: []ToolResult{{
				ToolUseID: "tool-use-1", ContentRaw: "lint output",
				ContentLength: 11,
			}},
		},
		{
			SessionID: "transcripts", Ordinal: 6, Role: "assistant",
			Model: "model-a", HasToolUse: true,
			Content: "checking\n[Bash: list secrets]\n$ ls ~/.ssh",
			ToolCalls: []ToolCall{{
				ToolName: "shell", Category: "Bash", ToolUseID: "tool-use-3",
				InputJSON: `{"command":["ls","~/.ssh"]}`,
				Rendering: "[Bash: list secrets]\n$ ls ~/.ssh",
			}},
		},
	}))

	messages, err := database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	require.Len(t, messages, 7)
	assert.Equal(t, prompt, messages[0].Content)
	assert.Equal(t, "running it now\n[Bash]", messages[1].Content,
		"the inline tool summary keeps its label and loses the command")
	assert.Equal(t, len("running it now\n[Bash]"), messages[1].ContentLength)
	assert.Equal(t, "tool", messages[2].Role)
	assert.Empty(t, messages[2].Content,
		"standalone tool-role rows carry tool output")
	assert.Zero(t, messages[2].ContentLength)
	assert.Equal(t, "user", messages[3].Role)
	assert.Empty(t, messages[3].Content,
		"provider-marked fallback rows carry tool output")
	assert.Zero(t, messages[3].ContentLength)
	assert.Empty(t, messages[4].Content,
		"text identical to a carried tool result is tool output")
	assert.Zero(t, messages[4].ContentLength)
	assert.Equal(t, "please also run lint", messages[5].Content,
		"a user turn that also carries tool results keeps its own text")
	assert.Equal(t, "checking\n[Bash]", messages[6].Content,
		"a parser-provided rendering is replaced even when the input cannot rebuild it")

	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "transcripts", Ordinal: 8, Role: "assistant",
		Model: "model-a", HasToolUse: true,
		Content: "[Bash]\n$ cat ~/.aws/credentials\nagain\n[Bash]\n$ cat ~/.aws/credentials",
		ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-4",
			InputJSON: `{"command":"cat ~/.aws/credentials"}`,
			Rendering: "[Bash]\n$ cat ~/.aws/credentials",
		}},
	}}))
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	assert.Equal(t, "[Bash]\nagain\n[Bash]", messages[len(messages)-1].Content,
		"every occurrence of a repeated rendering is replaced")

	// Sanitization strips control bytes from content before storage; the
	// recorded rendering must still match afterwards.
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "transcripts", Ordinal: 9, Role: "assistant",
		Model: "model-a", HasToolUse: true,
		Content: "[Bash]\n$ cat \x00~/.netrc",
		ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-5",
			InputJSON: "{\"command\":\"cat \x00~/.netrc\"}",
			Rendering: "[Bash]\n$ cat \x00~/.netrc",
		}},
	}}))
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	assert.Equal(t, "[Bash]", messages[len(messages)-1].Content,
		"a rendering sanitized alongside its content is still replaced")
	assert.Equal(t, "the build script is make", messages[1].ThinkingText)
	require.Len(t, messages[1].ToolCalls, 1)
	call := messages[1].ToolCalls[0]
	assert.Equal(t, "Bash", call.ToolName)
	assert.Equal(t, "tool-use-1", call.ToolUseID)
	assert.Empty(t, call.InputJSON)
	assert.Empty(t, call.ResultContent)
	assert.Equal(t, 17, call.ResultContentLength)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "ok", call.ResultEvents[0].Status)
	assert.Empty(t, call.ResultEvents[0].Content)
	assert.Equal(t, 17, call.ResultEvents[0].ContentLength)

	_, err = database.WriteSessionIncremental(t.Context(),
		"transcripts",
		[]Message{{
			SessionID: "transcripts", Ordinal: 7, Role: "assistant",
			Model: "model-a", Content: "delegating", HasToolUse: true,
			ToolCalls: []ToolCall{{
				ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-2",
				InputJSON: `{"prompt":"private subagent prompt"}`,
			}},
		}},
		IncrementalSessionUpdate{
			MsgCount: 8,
			SubagentLinks: []ToolCallSubagentLink{{
				ToolUseID: "tool-use-2", SubagentSessionID: "child",
				ResultContent: "subagent result", ResultContentLen: 15,
				ResultEvents: []ToolResultEvent{{Content: "subagent result", ContentLength: 15, Status: "errored"}},
				HasResult:    true,
			}},
		},
	)
	require.NoError(t, err)
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	require.Len(t, messages, 10)
	assert.Equal(t, "delegating", messages[7].Content)
	require.Len(t, messages[7].ToolCalls, 1)
	link := messages[7].ToolCalls[0]
	assert.Equal(t, "child", link.SubagentSessionID)
	assert.Empty(t, link.InputJSON)
	assert.Empty(t, link.ResultContent)
	assert.Equal(t, 15, link.ResultContentLength)
	require.Len(t, link.ResultEvents, 1)
	assert.Empty(t, link.ResultEvents[0].Content)
	assert.Equal(t, 15, link.ResultEvents[0].ContentLength)
	assert.Equal(t, "errored", link.ResultEvents[0].Status)

	origin, id := "peer-example", "peer-example~imported"
	imported := ArtifactImportedSession{Origin: origin, GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat("a", 64)}
	write := SessionBatchWrite{Session: Session{ID: id, Machine: origin, Agent: "claude"}, Messages: []Message{{SessionID: id, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read", ResultContent: "error: failed"}}}}, Signals: SessionSignalUpdate{ToolFailureSignalCount: 1, ToolRetryCount: 1, QualitySignals: QualitySignals{Version: CurrentQualitySignalVersion}}, ReplaceMessages: true}
	result, err := database.ApplyArtifactImportedSession(t.Context(), imported, write)
	require.NoError(t, err)
	require.True(t, result.Written)
	importedSession, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, importedSession)
	assert.Zero(t, importedSession.ToolFailureSignalCount)
	assert.Zero(t, importedSession.ToolRetryCount)
	assert.Zero(t, importedSession.QualitySignalVersion)
}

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
				require.NoError(t, source.UpsertSession(t.Context(), Session{
					ID: "quoted-tool", Project: "project", Agent: "claude", Machine: "local",
					MessageCount: 1,
				}))
				dialogue := "Kept prose.\n[Bash]\n$ cat archiveargumentsecret"
				require.NoError(t, source.InsertMessages(t.Context(), []Message{{
					SessionID: "quoted-tool", Role: "assistant", HasToolUse: true,
					Content: tc.content, DialogueText: &dialogue,
					ToolCalls: []ToolCall{{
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
					filter := ContentSearchFilter{
						Pattern: "archiveargumentsecret", Mode: mode, Sources: []string{"messages"},
						SessionID: "quoted-tool", IncludeOneShot: true, IncludeAutomated: true, IncludeChildren: true,
					}
					page, err := destination.SearchContent(t.Context(), filter)
					require.NoError(t, err)
					assert.Empty(t, page.Matches, mode)
					filter.Pattern = "prose"
					page, err = destination.SearchContent(t.Context(), filter)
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
				require.NoError(t, source.UpsertSession(t.Context(), Session{
					ID: "overlapping", Project: "project", Agent: "claude", Machine: "local",
				}))
				calls := []ToolCall{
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
				require.NoError(t, source.InsertMessages(t.Context(), []Message{{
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
		message     Message
		want        string
	}{
		{
			name: "openhands-terminal-summary", agent: "openhands", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n\n[Bash: inspect ]\nprivate summary]\n$ cat credentials.txt\n[Thinking]\nafter action\n[/Thinking]",
				ToolCalls: []ToolCall{{ToolName: "terminal", Category: "Bash", InputJSON: `{"command":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n\n[Bash]",
		},
		{
			name: "openhands-custom-summary", agent: "openhands", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Looking up details.\n\n[lookup: private summary]",
				ToolCalls: []ToolCall{{ToolName: "lookup", Category: "Tool", InputJSON: `{}`}},
			},
			want: "Looking up details.\n\n[lookup]",
		},
		{
			name: "openhands-without-summary", agent: "openhands", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n\n[Bash]\n$ cat credentials.txt",
				ToolCalls: []ToolCall{{ToolName: "terminal", Category: "Bash", InputJSON: `{"command":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n\n[Bash]",
		},
		{
			name: "kimi-glob", agent: "kimi", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Finding files.\n[Glob: confidential-pattern]",
				ToolCalls: []ToolCall{{ToolName: "Glob", Category: "Glob", InputJSON: `{"pattern":"confidential-pattern"}`}},
			},
			want: "Finding files.\n[Glob]",
		},
		{
			name: "kimi-work-grep", agent: "kimi-work", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Searching text.\n[Grep: confidential-pattern]",
				ToolCalls: []ToolCall{{ToolName: "Grep", Category: "Grep", InputJSON: `{"pattern":"confidential-pattern"}`}},
			},
			want: "Searching text.\n[Grep]",
		},
		{
			name: "kimi-bash", agent: "kimi", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash: inspect credentials]\n$ cat credentials.txt",
				ToolCalls: []ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat credentials.txt","description":"inspect credentials"}`}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			// Codex summary is outside arguments and is not stored in InputJSON.
			name: "codex-summary", agent: "codex", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash: inspect credentials]\n$ cat credentials.txt",
				ToolCalls: []ToolCall{{ToolName: "exec_command", Category: "Bash", InputJSON: `{"cmd":"cat credentials.txt"}`}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			name: "codex-custom-summary", agent: "codex", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Tool: inspect]\ninspect credentials.txt",
				ToolCalls: []ToolCall{{ToolName: "inspect", Category: "Other", InputJSON: `{"path":"credentials.txt"}`}},
			},
			want: "Inspecting files.\n[Tool]",
		},
		{
			// Codex also accepts command arguments as non-JSON text.
			name: "codex-raw-command", agent: "codex", version: 100,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Inspecting files.\n[Bash]\n$ cat credentials.txt",
				ToolCalls: []ToolCall{{ToolName: "exec_command", Category: "Bash", InputJSON: "cat credentials.txt"}},
			},
			want: "Inspecting files.\n[Bash]",
		},
		{
			// Pre-upgrade iFlow read_file calls with absolute_path rendered an empty Read header.
			name: "iflow-legacy-empty-read", agent: "iflow", version: 105,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content:   "Reading.\n[Read: ]\nThe file is fine.",
				ToolCalls: []ToolCall{{ToolName: "read_file", Category: "Read", InputJSON: `{"absolute_path":"/w/a.go"}`}},
			},
			want: "Reading.\n[Read]\nThe file is fine.",
		},
		{
			// Pre-upgrade Antigravity view_file headers used the raw URI basename.
			name: "antigravity-legacy-uri-view-file", agent: "antigravity-cli", version: 282,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content: "[Read: a%20b.go]\n[Read: c%20d.go]",
				ToolCalls: []ToolCall{
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePathURI":"file:///w/a%20b.go"}`},
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePathURI":"file:///w/c%20d.go"}`},
				},
			},
			want: "[Read: view_file]\n[Read: view_file]",
		},
		{
			// Pre-upgrade Antigravity view_file headers used host filepath.Base on AbsolutePath.
			name: "antigravity-legacy-windows-path-view-file", agent: "antigravity-cli", version: 282,
			message: Message{
				Role: "assistant", HasToolUse: true,
				Content: "[Read: " + filepath.Base(`C:\w\a.go`) + "]\n[Read: " + filepath.Base(`C:\w\b.go`) + "]",
				ToolCalls: []ToolCall{
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePath":"C:\\w\\a.go"}`},
					{ToolName: "view_file", Category: "Read", InputJSON: `{"AbsolutePath":"C:\\w\\b.go"}`},
				},
			},
			want: "[Read: view_file]\n[Read: view_file]",
		},
		{
			name: "legacy-codex", agent: "codex", version: 104,
			message: Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-traex", agent: "traex", version: 104,
			message: Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-augure-code", agent: "augure-code", version: 104,
			message: Message{Role: "user", Model: "model-a", Content: "unpaired agent result"},
		},
		{
			name: "legacy-zencoder", agent: "zencoder", version: 104,
			message: Message{Role: "user", IsSystem: true, Content: "system text from a tool result"},
		},
		{
			name: "legacy-codex-reply", agent: "codex", version: 104,
			message: Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-traex-reply", agent: "traex", version: 104,
			message: Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-augure-code-reply", agent: "augure-code", version: 104,
			message: Message{Role: "assistant", Content: "ordinary reply"}, want: "ordinary reply",
		},
		{
			name: "legacy-zencoder-prompt", agent: "zencoder", version: 104,
			message: Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-codex", agent: "codex", version: 105,
			message: Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-traex", agent: "traex", version: 105,
			message: Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-augure-code", agent: "augure-code", version: 105,
			message: Message{Role: "user", Content: "ordinary prompt"}, want: "ordinary prompt",
		},
		{
			name: "marked-zencoder", agent: "zencoder", version: 105,
			message: Message{Role: "user", IsSystem: true, Content: "ordinary notice"}, want: "ordinary notice",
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
				require.NoError(t, source.UpsertSession(t.Context(), Session{
					ID: tc.name, Project: "project", Agent: tc.agent, Machine: "local",
				}))
				message := tc.message
				message.SessionID = tc.name
				message.ContentLength = len(message.Content)
				require.NoError(t, source.InsertMessages(t.Context(), []Message{message}))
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

// TestCopyOrphanedDataProjectsArchiveContent covers the resync copy path,
// which reads a full archive with ATTACH and therefore bypasses the
// write-time projection.
func TestCopyOrphanedDataProjectsArchiveContent(t *testing.T) {
	prompt := "please inspect the repository"
	startedAt := "2026-08-31T10:00:00Z"
	seedSource := func(t *testing.T, sourcePath string) {
		t.Helper()

		source := testDBAtPath(t, sourcePath, "source")
		require.NoError(t, source.UpsertSession(t.Context(), Session{
			ID: "archived", Project: "project", Agent: "claude",
			Machine: "local", FirstMessage: &prompt, StartedAt: &startedAt,
			MessageCount: 3, UserMessageCount: 1,
		}))
		require.NoError(t, source.InsertMessages(t.Context(), []Message{
			{SessionID: "archived", Ordinal: 0, Role: "user", Content: prompt},
			{
				SessionID: "archived", Ordinal: 1, Role: "assistant",
				Model: "model-a", HasToolUse: true,
				Content:    "listing files\n[Bash]\n$ ls /private",
				TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`),
				ToolCalls: []ToolCall{{
					ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
					InputJSON: `{"command":"ls /private"}`, ResultContent: "README.md",
					ResultContentLength: 9, RepositoryTouches: testTouch("app"),
					ResultEvents: []ToolResultEvent{{
						Source: "tool_result", Status: "ok",
						Content: "README.md", ContentLength: 9,
					}},
				}},
			},
			{
				SessionID: "archived", Ordinal: 2, Role: "assistant",
				Model: "model-a", Content: "delegating", HasToolUse: true,
				ToolCalls: []ToolCall{{
					ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-2",
					InputJSON:         `{"prompt":"private delegated prompt"}`,
					SubagentSessionID: "child",
				}},
			},
			{
				SessionID: "archived", Ordinal: 3, Role: "tool",
				Content: "standalone tool output", ContentLength: 22,
			},
			{
				SessionID: "archived", Ordinal: 4, Role: "system", IsSystem: true,
				SourceSubtype: parser.SourceSubtypeToolResult,
				Content:       "unpaired MCP response", ContentLength: 21,
			},
		}))
		require.NoError(t, source.UpdateSessionSignals(t.Context(), "archived", SessionSignalUpdate{
			ToolFailureSignalCount: 2,
			QualitySignals:         QualitySignals{Version: CurrentQualitySignalVersion},
		}))
		// Sessions parsed before the tool-output marker existed keep the
		// row shapes their parsers used for tool output. data_version stays
		// 0 for these direct upserts, which is below the marker version.
		for _, legacy := range []struct {
			id, agent string
			messages  []Message
		}{
			{id: "legacy-roo", agent: "roocode", messages: []Message{
				{Ordinal: 0, Role: "user", Content: "roo prompt"},
				{Ordinal: 1, Role: "user", IsSystem: true, Content: "roo command output"},
			}},
			{id: "legacy-gptme", agent: "gptme", messages: []Message{
				{Ordinal: 0, Role: "assistant", Model: "model-a", Content: "gptme reply"},
				{Ordinal: 1, Role: "assistant", Content: "gptme tool output"},
			}},
			{id: "legacy-openhands", agent: "openhands", messages: []Message{
				{Ordinal: 0, Role: "user", Content: "openhands prompt"},
				{Ordinal: 1, Role: "assistant", Content: "openhands reply"},
			}},
			{id: "legacy-aider", agent: "aider", messages: []Message{
				{Ordinal: 0, Role: "user", Content: "aider prompt"},
				{Ordinal: 1, Role: "assistant", Content: "aider reply or tool block"},
			}},
			{id: "marked-roo", agent: "roocode", messages: []Message{
				{Ordinal: 0, Role: "system", IsSystem: true, Content: "roo notice"},
			}},
		} {
			require.NoError(t, source.UpsertSession(t.Context(), Session{
				ID: legacy.id, Project: "project", Agent: legacy.agent,
				Machine: "local", StartedAt: &startedAt,
				MessageCount: len(legacy.messages),
			}))
			for i := range legacy.messages {
				legacy.messages[i].SessionID = legacy.id
			}
			require.NoError(t, source.InsertMessages(t.Context(), legacy.messages))
		}
		_, err := source.getWriter().Exec(t.Context(),
			"UPDATE sessions SET data_version = ? WHERE id = 'marked-roo'",
			toolOutputMarkerDataVersion,
		)
		require.NoError(t, err)
		require.NoError(t, source.ReplaceSessionSecretFindings(t.Context(),
			"archived",
			[]SecretFinding{{SessionID: "archived", RuleName: "aws-access-key"}},
			1, "rules-v1",
		))
		frictionRows := frictionFixture("archived")
		require.NoError(t, source.replaceSessionFriction(t.Context(), "archived",
			frictionRows, friction.RulesVersion,
			FrictionHash(frictionRows, friction.RulesVersion)))
		archivedRows, err := source.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		pinNote := "quoted the secret here"
		_, err = source.PinMessage(t.Context(), "archived", archivedRows[1].ID, &pinNote)
		require.NoError(t, err)
		require.NoError(t, source.Close())
	}

	t.Run("transcripts", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := filepath.Join(dir, "source.db")
		seedSource(t, sourcePath)
		destination := testDBAtPath(t, filepath.Join(dir, "dest.db"), "dest")
		t.Cleanup(func() { require.NoError(t, destination.Close()) })
		destination.SetArchiveContent(config.ArchiveContentTranscripts)

		copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
		require.NoError(t, err)
		require.Equal(t, 6, copied)

		stored, err := destination.GetSessionFull(t.Context(), "archived")
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.NotNil(t, stored.FirstMessage)
		assert.Equal(t, prompt, *stored.FirstMessage)
		// Signals and findings from the source were computed over payloads
		// this archive does not keep, so the copy clears them and leaves the
		// startup backfill to recompute from the projected rows.
		assert.Zero(t, stored.ToolFailureSignalCount)
		assert.Zero(t, stored.SecretLeakCount)
		assert.Empty(t, stored.SecretsRulesVersion)
		assert.Zero(t, stored.QualitySignalVersion)
		findings, err := destination.SessionSecretFindings(
			t.Context(), "archived",
		)
		require.NoError(t, err)
		assert.Empty(t, findings)
		frictionRows, err := destination.SessionFrictionFindings(t.Context(), "archived")
		require.NoError(t, err)
		assert.Empty(t, frictionRows, "findings from dropped tool payloads are cleared")
		assert.Empty(t, stored.FrictionRulesVersion,
			"the projected transcript must be recomputed")

		messages, err := destination.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		require.Len(t, messages, 5)
		assert.Equal(t, prompt, messages[0].Content)
		assert.Equal(t, "listing files\n[Bash]", messages[1].Content,
			"copied inline tool summaries lose their arguments too")
		assert.Equal(t, "tool", messages[3].Role)
		assert.Empty(t, messages[3].Content)
		assert.Zero(t, messages[3].ContentLength)
		assert.Equal(t, "system", messages[4].Role)
		assert.Empty(t, messages[4].Content)
		assert.Zero(t, messages[4].ContentLength)
		require.Len(t, messages[1].ToolCalls, 1)
		call := messages[1].ToolCalls[0]
		assert.Equal(t, "Bash", call.ToolName)
		assert.Empty(t, call.InputJSON)
		assert.Empty(t, call.ResultContent)
		assert.Equal(t, 9, call.ResultContentLength)
		require.Len(t, call.ResultEvents, 1)
		assert.Empty(t, call.ResultEvents[0].Content)
		assert.Equal(t, "ok", call.ResultEvents[0].Status)
		require.Len(t, messages[2].ToolCalls, 1)
		assert.Equal(t, "child", messages[2].ToolCalls[0].SubagentSessionID)
		assert.Empty(t, messages[2].ToolCalls[0].InputJSON)
		assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, destination, "archived"),
			"repository evidence stays bound after the copy clears tool input")

		contentsOf := func(id string) []string {
			rows, err := destination.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			contents := make([]string, len(rows))
			for i, row := range rows {
				contents[i] = row.Content
			}
			return contents
		}
		assert.Equal(t, []string{"roo prompt", ""}, contentsOf("legacy-roo"),
			"an unmarked RooCode system-flagged row is tool output")
		assert.Equal(t, []string{"gptme reply", ""}, contentsOf("legacy-gptme"),
			"an unmarked gptme assistant row without a model is tool output")
		assert.Equal(t, []string{"", "openhands reply"}, contentsOf("legacy-openhands"),
			"unmarked OpenHands user rows cannot be told from observations")
		assert.Equal(t, []string{"aider prompt", ""}, contentsOf("legacy-aider"),
			"unmarked Aider assistant rows cannot be told from tool blocks")
		assert.Equal(t, []string{"roo notice"}, contentsOf("marked-roo"),
			"sessions parsed with the marker keep their unmarked notices")
	})

	t.Run("usage", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := filepath.Join(dir, "source.db")
		seedSource(t, sourcePath)
		destination := testDBAtPath(t, filepath.Join(dir, "dest.db"), "dest")
		t.Cleanup(func() { require.NoError(t, destination.Close()) })
		destination.SetArchiveContent(config.ArchiveContentUsage)

		copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
		require.NoError(t, err)
		require.Equal(t, 6, copied)

		stored, err := destination.GetSessionFull(t.Context(), "archived")
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Nil(t, stored.FirstMessage)
		assert.Zero(t, stored.SecretLeakCount)
		assert.Empty(t, stored.SecretsRulesVersion)
		assert.Equal(t, CurrentQualitySignalVersion, stored.QualitySignalVersion)
		findings, err := destination.SessionSecretFindings(
			t.Context(), "archived",
		)
		require.NoError(t, err)
		assert.Empty(t, findings)
		frictionRows, err := destination.SessionFrictionFindings(t.Context(), "archived")
		require.NoError(t, err)
		assert.Empty(t, frictionRows)
		assert.Zero(t, stored.FrictionCount)
		assert.Equal(t, friction.RulesVersion, stored.FrictionRulesVersion)
		assert.Equal(t, FrictionHash(nil, friction.RulesVersion), stored.FrictionHash)

		messages, err := destination.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		require.Len(t, messages, 3)
		assert.Equal(t, []int{0, 1, 2}, []int{messages[0].Ordinal, messages[1].Ordinal, messages[2].Ordinal})
		for _, message := range messages {
			assert.Empty(t, message.Content)
		}
		pins, err := destination.ListPinnedMessages(t.Context(), "archived", "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Nil(t, pins[0].Note, "copied pins lose their notes on a usage archive")
		assert.JSONEq(t, `{"input_tokens":10,"output_tokens":2}`,
			string(messages[1].TokenUsage))
		assert.True(t, messages[1].HasToolUse)
		require.Len(t, messages[1].ToolCalls, 1)
		assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, destination, "archived"))
		usageCopy := testDB(t)
		usageCopy.SetArchiveContent(config.ArchiveContentUsage)
		_, err = usageCopy.CopyOrphanedDataFrom(t.Context(), destination.Path())
		require.NoError(t, err)
		assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, usageCopy, "archived"))
		assert.NotEqual(t, "tool-use-1", messages[1].ToolCalls[0].ToolUseID)
		assert.Empty(t, messages[1].ToolCalls[0].InputJSON)
		assert.Empty(t, messages[1].ToolCalls[0].FilePath)
		assert.True(t, messages[2].HasToolUse)
		require.Len(t, messages[2].ToolCalls, 1)
		call := messages[2].ToolCalls[0]
		assert.Equal(t, "subagent", call.ToolName)
		assert.Equal(t, "Task", call.Category)
		assert.Equal(t, "tool-use-2", call.ToolUseID)
		assert.Equal(t, "child", call.SubagentSessionID)
		assert.Empty(t, call.InputJSON)
		assert.Empty(t, call.ResultEvents)
	})
}

func TestArchiveContentImageText(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	source := testDB(t)
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentTranscripts)
	require.NoError(t, database.SaveImageText(t.Context(), "hash", identity, "text", false))
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.ErrorIs(t, database.SaveImageText(t.Context(), "hash", identity, "text", false), ErrArchiveContentExcluded)
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
}

func TestUsageArchiveRefusesDerivedText(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)

	_, err := database.InsertInsight(t.Context(), Insight{
		Type: "daily", DateFrom: "2026-08-31", DateTo: "2026-08-31",
		Agent: "claude", Content: "summary quoting transcript text",
	})
	require.ErrorIs(t, err, ErrArchiveContentExcluded)

	entry := RecallEntry{
		ID: "entry-1", Type: "fact", Scope: "project", Status: "accepted",
		Title: "build tool", Body: "the build tool is missing",
		Project: "project", Agent: "claude", SourceSessionID: "session",
	}
	_, err = database.InsertRecallEntry(t.Context(), entry)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
	_, err = database.InsertExtractedRecallEntries(
		t.Context(), []RecallEntry{entry},
	)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
	_, err = database.ImportAcceptedRecallEntriesJSONL(
		t.Context(), strings.NewReader(""),
	)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)

	_, err = database.CommitExtractedUnit(
		t.Context(), ExtractUnitCommit{},
	)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
	_, err = database.IngestEvalTrajectory(
		t.Context(), EvalTrajectoryIngest{},
	)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
	_, err = database.RecordRecallQueryEvent(
		t.Context(), RecallQueryEvent{Query: "private query"},
	)
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, testDBAtPath(t, sourcePath, "source").Close())
	require.ErrorIs(t, database.CopyInsightsFrom(t.Context(), sourcePath),
		ErrArchiveContentExcluded)
	require.ErrorIs(t, database.CopyRecallEntriesFrom(t.Context(), sourcePath),
		ErrArchiveContentExcluded)

	insights, err := database.ListInsights(t.Context(), InsightFilter{})
	require.NoError(t, err)
	assert.Empty(t, insights)

	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "pinned", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt, MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{
		SessionID: "pinned", Ordinal: 0, Role: "assistant", Model: "model-a",
	}}))
	pinnable, err := database.GetAllMessages(t.Context(), "pinned")
	require.NoError(t, err)
	require.Len(t, pinnable, 1)
	note := "the token was sk-live-123"
	_, err = database.PinMessage(t.Context(), "pinned", pinnable[0].ID, &note)
	require.NoError(t, err)
	pins, err := database.ListPinnedMessages(t.Context(), "pinned", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Nil(t, pins[0].Note, "a usage archive keeps the pin but not its text")

	transcripts := testDB(t)
	transcripts.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err = transcripts.InsertInsight(t.Context(), Insight{
		Type: "daily", DateFrom: "2026-08-31", DateTo: "2026-08-31",
		Agent: "claude", Content: "summary",
	})
	require.NoError(t, err, "the transcripts policy keeps insights")
}

// TestUsageArchiveClearsTextLeftByAnEarlierPolicy covers an archive that held
// full content before archive_content = "usage" was set and has not been
// rebuilt yet: every write path must drop the titles and pin notes the rows
// still carry, not only the fields the write itself supplies.
func TestUsageArchiveClearsTextLeftByAnEarlierPolicy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	full := testDBAtPath(t, path, "full")
	title := "private title · Aug 31 10:00"
	prompt := "private prompt"
	startedAt := "2026-08-31T10:00:00Z"
	seed := func(id string) {
		require.NoError(t, full.UpsertSession(t.Context(), Session{
			ID: id, Project: "project", Agent: "claude", Machine: "local",
			FirstMessage: &prompt, DisplayName: &title, SessionName: &title, GroupKey: id,
			StartedAt: &startedAt, MessageCount: 1,
		}))
		require.NoError(t, full.InsertMessages(t.Context(), []Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Model: "model-a",
			Content: "reply",
		}}))
		require.NoError(t, full.UpsertParserCheckpoint(t.Context(),
			ParserCheckpoint{SessionID: id, Agent: "codex", FilePath: "source.jsonl"},
			ParserCheckpointBlobs{Cursor: []byte("cursor"), HashState: []byte("source tail")},
		))
		require.NoError(t, full.UpdateSessionSignals(t.Context(), id, SessionSignalUpdate{
			FullState: &SessionSignalState{State: []byte("last response")},
		}))

		rows, err := full.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		note := "quoted secret"
		_, err = full.PinMessage(t.Context(), id, rows[0].ID, &note)
		require.NoError(t, err)
		_, err = full.getWriter().Exec(t.Context(), `INSERT INTO usage_events(session_id, source, model, input_tokens, output_tokens, occurred_at) VALUES (?, 'session', 'model-a', 10, 2, ?)`, id, startedAt)
		require.NoError(t, err)
	}
	seed("upsert")
	seed("replace")
	seed("incremental")
	seed("metadata-update")
	seed("batch")
	seed("identity")
	seed("rename")
	seed("display-rename")
	for _, id := range []string{"upsert", "metadata-update"} {
		require.NoError(t, full.UpdateSessionSignals(t.Context(), id, SessionSignalUpdate{
			ToolFailureSignalCount: 3, Outcome: "failure",
			QualitySignals: QualitySignals{Version: CurrentQualitySignalVersion - 1},
		}))
		require.NoError(t, full.ReplaceSessionSecretFindings(t.Context(), id,
			[]SecretFinding{{SessionID: id, RuleName: "aws-access-key"}},
			1, "rules-v1",
		))
	}
	require.NoError(t, full.Close())

	database, err := OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "upsert", GroupKey: "upsert", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt, MessageCount: 1,
	}))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "replace", []Message{{
		SessionID: "replace", Ordinal: 0, Role: "assistant", Model: "model-a",
		Content: "reply",
	}}))
	_, err = database.WriteSessionIncremental(t.Context(), "incremental",
		[]Message{{
			SessionID: "incremental", Ordinal: 1, Role: "assistant",
			Model: "model-a", Content: "more",
		}},
		IncrementalSessionUpdate{MsgCount: 2},
	)
	require.NoError(t, err)
	require.NoError(t, database.UpdateSessionIncremental(t.Context(), "metadata-update",
		IncrementalSessionUpdate{MsgCount: 1},
	))
	_, err = database.WriteSessionBatch([]SessionBatchWrite{{
		Session: Session{
			ID: "batch", GroupKey: "batch", Project: "project", Agent: "claude", Machine: "local",
			StartedAt: &startedAt, MessageCount: 1,
		},
		UsageEvents: []UsageEvent{{SessionID: "batch", Source: "session", Model: "model-a", InputTokens: 10, OutputTokens: 2, OccurredAt: startedAt}},
		Messages: []Message{{
			SessionID: "batch", Ordinal: 0, Role: "assistant", Model: "model-a",
			Content: "reply",
		}},
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, database.UpsertSessionWithProjectIdentity(t.Context(),
		Session{
			ID: "identity", GroupKey: "identity", Project: "project", Agent: "claude",
			Machine: "local", StartedAt: &startedAt, MessageCount: 1,
		},
		export.ProjectIdentityObservation{
			SessionID: "identity", Project: "project", Machine: "local",
		},
		"project",
	))
	require.NoError(t, database.RefreshSessionName(t.Context(), "rename", &title))
	require.NoError(t, database.RenameSession(t.Context(), "display-rename", &title))

	for _, id := range []string{"upsert", "metadata-update"} {
		stored, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Zero(t, stored.ToolFailureSignalCount, id)
		assert.Empty(t, stored.Outcome, id)
		assert.Equal(t, CurrentQualitySignalVersion, stored.QualitySignalVersion, id)
		assert.Zero(t, stored.SecretLeakCount, id)
		assert.Empty(t, stored.SecretsRulesVersion, id)
		findings, err := database.SessionSecretFindings(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, findings, "the write settles findings the row carried: %s", id)
	}

	assertUsageOnlyGroup(t, database, "project", "upsert", "replace", "incremental", "metadata-update", "batch", "identity", "rename", "display-rename")
	for _, id := range []string{
		"upsert", "replace", "incremental", "metadata-update", "batch", "identity", "rename", "display-rename",
	} {
		stored, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored, id)
		assert.Nil(t, stored.FirstMessage, id)
		assert.Nil(t, stored.DisplayName, id)
		assert.Nil(t, stored.SessionName, id)
		_, hasCheckpoint, err := database.GetParserCheckpointBlobs(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, hasCheckpoint, id)
		var stateCount int
		require.NoError(t, database.getReader().QueryRow(t.Context(),
			`SELECT COUNT(*) FROM session_signal_state WHERE session_id = ?`, id,
		).Scan(&stateCount))
		assert.Zero(t, stateCount, id)

		pins, err := database.ListPinnedMessages(t.Context(), id, "")
		require.NoError(t, err)
		for _, pin := range pins {
			assert.Nil(t, pin.Note, id)
		}
	}
}

func TestUsageOnlyTitleChangesRollBackWhenCleanupFails(t *testing.T) {
	for _, name := range []string{"refresh", "rename"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			title, prompt, note := "provider title · Aug 31 10:00", "original prompt", "pinned note"
			require.NoError(t, database.UpsertSession(t.Context(), Session{
				ID: "title-update", Project: "project", Agent: "claude", Machine: "local",
				SessionName: &title, FirstMessage: &prompt, GroupKey: "job-a", StartedAt: new("2026-08-31T10:00:00Z"),
			}))
			require.NoError(t, database.RenameSession(t.Context(), "title-update", &title))
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{
				SessionID: "title-update", Ordinal: 0, Role: "assistant", Content: "reply", Model: "model-a", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`),
			}}))
			messages, err := database.GetAllMessages(t.Context(), "title-update")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			_, err = database.PinMessage(t.Context(), "title-update", messages[0].ID, &note)
			require.NoError(t, err)
			before, err := database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			require.NotNil(t, before)
			_, err = database.getWriter().Exec(t.Context(), `
				CREATE TRIGGER fail_title_cleanup
				BEFORE UPDATE OF note ON pinned_messages
				BEGIN SELECT RAISE(ABORT, 'injected note cleanup failure'); END`)
			require.NoError(t, err)

			database.SetArchiveContent(config.ArchiveContentUsage)
			update := database.RefreshSessionName
			if name == "rename" {
				update = database.RenameSession
			}
			require.ErrorContains(t, update(t.Context(), "title-update", &title), "injected note cleanup failure")
			after, err := database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			assert.Equal(t, before, after, "cleanup failure must roll back the entire title update")
			pins, err := database.ListPinnedMessages(t.Context(), "title-update", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, &note, pins[0].Note)

			_, err = database.getWriter().Exec(t.Context(), "DROP TRIGGER fail_title_cleanup")
			require.NoError(t, err)
			require.NoError(t, update(t.Context(), "title-update", &title))
			after, err = database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Nil(t, after.FirstMessage)
			assert.Nil(t, after.DisplayName)
			assert.Nil(t, after.SessionName)
			assertUsageOnlyGroup(t, database, "project", "job-a")
			pins, err = database.ListPinnedMessages(t.Context(), "title-update", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Nil(t, pins[0].Note)
		})
	}
}

func TestUsageOnlyPreservesModelMix(t *testing.T) {
	for _, path := range []string{"write", "orphan copy", "trash copy"} {
		t.Run(path, func(t *testing.T) {
			source := testDB(t)
			if path == "write" {
				source.SetArchiveContent(config.ArchiveContentUsage)
			}
			startedAt := hoursAgo(1)
			require.NoError(t, source.UpsertSession(t.Context(), Session{
				ID: "usage-model", Project: "project", Agent: "claude", Machine: "local",
				StartedAt: &startedAt, MessageCount: 1, UserMessageCount: 1,
			}))
			require.NoError(t, source.InsertMessages(t.Context(), []Message{{
				SessionID: "usage-model", Role: "assistant", Model: "model-a",
				Content:       "A response that is not retained.",
				ContextTokens: 100, HasContextTokens: true,
				OutputTokens: 25, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":100,"output_tokens":25}`),
			}}))
			destination := source
			if path != "write" {
				destination = testDB(t)
				destination.SetArchiveContent(config.ArchiveContentUsage)
				copyData := func(ctx context.Context, sourcePath string) ([]string, error) {
					return destination.CopyOrphanedDataFromExcluding(ctx, sourcePath, nil)
				}
				if path == "trash copy" {
					require.NoError(t, source.SoftDeleteSession(t.Context(), "usage-model"))
					copyData = destination.CopyTrashedDataFrom
				}
				copied, err := copyData(t.Context(), source.Path())
				require.NoError(t, err)
				require.Len(t, copied, 1)
				if path == "trash copy" {
					_, err = destination.RestoreSession(t.Context(), "usage-model")
					require.NoError(t, err)
				}
			}
			stats, err := destination.GetSessionStats(t.Context(), StatsFilter{Since: "28d"})
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"model-a": 25}, stats.ModelMix.ByTokens)
			messages, err := destination.GetAllMessages(t.Context(), "usage-model")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, 100, messages[0].ContextTokens)
			assert.True(t, messages[0].HasContextTokens)
			assert.True(t, messages[0].HasOutputTokens)
			assert.Empty(t, messages[0].Content)
		})
	}
}

func TestArchiveProjectionOfLateToolResults(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			database := testDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.UpsertSession(t.Context(), Session{
				ID: "late-result", Project: "project", Agent: "codex", Machine: "local", MessageCount: 1,
			}))
			require.NoError(t, database.ReplaceSessionMessages(t.Context(), "late-result", []Message{{
				SessionID: "late-result", Ordinal: 0, Role: "assistant", Model: "model-a", HasToolUse: true,
				ToolCalls: []ToolCall{{ToolUseID: "call-1", ToolName: "Bash", Category: "Bash"}},
			}}))
			_, err := database.WriteSessionIncremental(t.Context(), "late-result", nil, IncrementalSessionUpdate{
				MsgCount: 1,
				ToolCallResultUpdates: []ToolCallResultUpdate{{
					ToolUseID: "call-1", Position: ToolCallPosition{MessageOrdinal: 0, CallIndex: 0},
					Events: []ToolResultEvent{{Content: "tool output", ContentLength: 11, Status: "ok"}},
				}},
			})
			require.NoError(t, err)
			msgs, err := database.GetAllMessages(t.Context(), "late-result")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			if policy.UsageOnly() {
				assert.Empty(t, msgs[0].ToolCalls)
				return
			}
			require.Len(t, msgs[0].ToolCalls, 1)
			call := msgs[0].ToolCalls[0]
			require.Len(t, call.ResultEvents, 1)
			assert.Equal(t, "ok", call.ResultEvents[0].Status)
			assert.Equal(t, 11, call.ResultEvents[0].ContentLength)
			if policy.OmitsToolContent() {
				assert.Empty(t, call.ResultContent)
				assert.Empty(t, call.ResultEvents[0].Content)
			} else {
				assert.Equal(t, "tool output", call.ResultContent)
				assert.Equal(t, "tool output", call.ResultEvents[0].Content)
			}
		})
	}
}

func assertUsageOnlyGroup(t *testing.T, database *DB, project string, keys ...string) {
	t.Helper()
	rows, err := database.GetTopSessionsByCost(t.Context(), UsageFilter{ProjectLabels: []string{project}, TopSessionsByGroup: true}, 100)
	require.NoError(t, err)
	require.Len(t, rows, len(keys))
	byKey := make(map[string]TopSessionEntry, len(rows))
	for _, row := range rows {
		byKey[row.GroupKey] = row
	}
	for _, key := range keys {
		require.Contains(t, byKey, key)
		assert.Empty(t, byKey[key].GroupLabel)
		assert.Equal(t, key, byKey[key].DisplayName)
	}
}

func TestUsageOnlyReplyBoundariesOnlySupportedAgents(t *testing.T) {
	for _, tc := range []struct {
		agent string
		want  bool
	}{{"claude", true}, {"codex", true}, {"gemini", false}} {
		t.Run(tc.agent, func(t *testing.T) {
			session := Session{ID: "s", Agent: tc.agent}
			messages := []Message{{SessionID: "s", Role: "user", Content: "private prompt"}}
			_, projected := ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
			require.Equal(t, tc.want, len(projected) > 0)
		})
	}
}

func TestCodexUsageProjectionRetainsClassification(t *testing.T) {
	for _, agent := range parser.CodexFormatAgents() {
		t.Run(string(agent), func(t *testing.T) {
			input := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Content: "prompt"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Model: "model-a", HasThinking: true, ThinkingText: "reasoning"},
				{SessionID: "s", Ordinal: 2, Role: "assistant", Model: "model-a", HasToolUse: true, Content: "tool call", ToolCalls: []ToolCall{{ToolName: "shell", ToolUseID: "call-1"}}},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Model: "model-a", IsSystem: true, TokenUsage: []byte(`{"output_tokens":5}`)},
			}
			_, messages := ProjectSessionForStoragePolicy(Session{ID: "s", Agent: string(agent)}, input, config.ArchiveContentUsage)
			require.Len(t, messages, 4)
			if agent != parser.AgentCodex {
				assert.Equal(t, usageReplyBoundarySource, messages[0].SourceType)
			}
			assert.True(t, messages[1].HasThinking)
			assert.True(t, messages[2].HasToolUse)
			assert.True(t, messages[3].IsSystem)
			for _, msg := range messages {
				assert.Empty(t, msg.Content)
				assert.Empty(t, msg.ThinkingText)
			}
		})
	}
}

func TestCopyCodexUsagePreservesClassification(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "codex-test", Agent: "traex", FilePath: new("/synthetic/session.jsonl")}))
	require.NoError(t, source.InsertMessages(t.Context(), []Message{
		{SessionID: "codex-test", Ordinal: 0, Role: "user", Content: "prompt"},
		{SessionID: "codex-test", Ordinal: 1, Role: "assistant", Model: "model-a", HasThinking: true, ThinkingText: "reasoning"},
		{SessionID: "codex-test", Ordinal: 2, Role: "assistant", Model: "model-a", HasToolUse: true, Content: "call", ToolCalls: []ToolCall{{ToolName: "shell", ToolUseID: "call-1"}}},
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
	assert.Equal(t, usageReplyBoundarySource, messages[0].SourceType)
	assert.True(t, messages[1].HasThinking)
	assert.True(t, messages[2].HasToolUse)
	assert.True(t, messages[3].IsSystem)
	for _, msg := range messages {
		assert.Empty(t, msg.Content)
		assert.Empty(t, msg.ThinkingText)
	}
}

func harnessDeliveryMessages(sessionID string) []Message {
	messages := []Message{{SessionID: sessionID, Ordinal: 0, Role: "user", Content: "typed prompt", Timestamp: "2026-01-01T00:00:00Z"}}
	for i := 1; i <= 4; i++ {
		messages = append(messages, Message{
			SessionID: sessionID, Ordinal: i, Role: "user", Content: "delivery",
			Timestamp:     "2026-01-01T00:00:0" + string(rune('0'+i)) + "Z",
			SourceSubtype: parser.SourceSubtypeHarnessMessage,
		})
	}
	return messages
}

func countPromptRows(t *testing.T, database *DB, sessionID string) int {
	t.Helper()
	var n int
	require.NoError(t, database.getReader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user' AND is_system = 0 AND `+CountsAsPromptSQL("source_subtype"),
		sessionID).Scan(&n))
	return n
}

func TestUsageOnlyBoundariesExcludeInheritedAndHarnessPrompts(t *testing.T) {
	rows := append(harnessDeliveryMessages("s"), Message{SessionID: "s", Ordinal: 5, Role: "user", Content: "copied", SourceType: parser.SourceTypeInherited}, Message{SessionID: "s", Ordinal: 6, Role: "assistant", Content: "copied", SourceType: parser.SourceTypeInherited})
	t.Run("projection", func(t *testing.T) {
		database := testDB(t)
		database.SetArchiveContent(config.ArchiveContentUsage)
		require.NoError(t, database.UpsertSession(t.Context(), Session{ID: "s", Agent: "claude"}))
		require.NoError(t, database.InsertMessages(t.Context(), rows))
		assert.Equal(t, 1, countPromptRows(t, database, "s"))
		messages, err := database.GetAllMessages(t.Context(), "s")
		require.NoError(t, err)
		require.Len(t, messages, 5)
	})
	t.Run("copy", func(t *testing.T) {
		source := testDB(t)
		require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "s", Agent: "claude", FilePath: new("/synthetic/session.jsonl")}))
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
	msg := Message{SessionID: "pi-test", Role: "assistant", Model: "model", IsSystem: true, TokenUsage: []byte(`{"output_tokens":7}`)}
	projected := usageOnlyMessages([]Message{msg}, "pi", false)
	require.Len(t, projected, 1)
	assert.True(t, projected[0].IsSystem)

	source := testDB(t)
	require.NoError(t, source.UpsertSession(t.Context(), Session{ID: msg.SessionID, Agent: "pi", FilePath: new("/synthetic/session.jsonl")}))
	require.NoError(t, source.InsertMessages(t.Context(), []Message{msg}))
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
	rows := []Message{
		{SessionID: "forge:s", Ordinal: 0, Role: "user", Content: "prompt"},
		{SessionID: "forge:s", Ordinal: 1, Role: "assistant", Model: "claude-sonnet-4", Content: "reply 1", OutputTokens: 10, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":100,"output_tokens":10}`)},
		{SessionID: "forge:s", Ordinal: 2, Role: "system", Content: "summary without usage", IsSystem: true, IsCompactBoundary: true},
		{SessionID: "forge:s", Ordinal: 3, Role: "assistant", Model: "claude-sonnet-4", Content: "reply 2", OutputTokens: 20, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":200,"output_tokens":20}`)},
		{SessionID: "forge:s", Ordinal: 4, Role: "system", Model: "claude-sonnet-4", Content: "summary with usage", IsSystem: true, IsCompactBoundary: true, OutputTokens: 5, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":50,"output_tokens":5}`)},
	}
	check := func(t *testing.T, got []Message) {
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
		_, projected := ProjectSessionForStoragePolicy(Session{ID: "forge:s", Agent: "forge"}, rows, config.ArchiveContentUsage)
		check(t, projected)
	})

	t.Run("copy", func(t *testing.T) {
		t.Parallel()
		source := testDB(t)
		require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "forge:s", Agent: "forge", FilePath: new("/synthetic/.forge.db#s")}))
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
}
