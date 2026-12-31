package sessionwrite

import (
	"crypto/sha256"
	"encoding"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

const sharedImage = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`

func prepareImageReupload(t *testing.T, w *Writer) ([]db.SessionBatchWrite, string) {
	t.Helper()
	ctx := t.Context()
	d := w.DB
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	old := []db.SessionBatchWrite{{
		Session:         db.Session{ID: "old", Agent: "claude", Machine: "local", Project: "example"},
		ReplaceMessages: true, Messages: []db.Message{{
			SessionID: "old", Role: "assistant", Timestamp: "2024-01-01T00:00:00Z",
			ToolCalls: []db.ToolCall{{ToolUseID: "old-call", ToolName: "Read", ResultContent: sharedImage}},
		}},
	}}
	_, err := d.WriteSessionBatchAtomic(ctx, old)
	require.NoError(t, err)
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	d.ToolPayloadRetentionDays = 30
	return old, files[0].Name()
}

func TestStagedImageDuringReupload(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"event", "fork event", "fork summary"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			testStagedImageDuringReupload(t, source)
		})
	}
}

func testStagedImageDuringReupload(t *testing.T, source string) {
	t.Helper()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	w := newTestWriter(t, d, &Writer{Machine: "local", ToolResultImages: config.ToolResultImagesOffload})
	old, name := prepareImageReupload(t, w)
	sink, err := NewCodexStagingSink(ctx, t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.Close()) })
	sink.Database, sink.ToolResultImages = d, w.ToolResultImages
	sink.AppendMessage(parser.ParsedMessage{
		Role: parser.RoleAssistant, Timestamp: time.Now(),
		ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "Read"}},
	})
	sink.AppendToolResultEvent(ctx, "call", nil, parser.ParsedToolResultEvent{
		ToolUseID: "call", Source: "function_call_output", Content: sharedImage,
	})
	require.NoError(t, sink.Err())
	hash, err := sha256.New().(encoding.BinaryMarshaler).MarshalBinary()
	require.NoError(t, err)
	pw := PendingWrite{
		Sess: parser.ParsedSession{ID: "new", Agent: parser.AgentCodex, MessageCount: 1},
		Msgs: sink.Messages(), Staged: sink,
		Checkpoint: []byte("cursor"), CheckpointHashState: hash, CheckpointAnchorDigest: "anchor",
	}
	write := db.SessionBatchWrite{
		Session:  db.Session{ID: "new", Agent: "codex", Machine: "local", Project: "example"},
		Messages: ToDBMessages(pw, nil), ReplaceMessages: true, ToolResultImages: &w.ToolResultImages,
	}
	if source != "event" {
		call := &write.Messages[0].ToolCalls[0]
		call.ResultContent = sharedImage
		if source == "fork event" {
			call.ResultEvents[0].Content = sharedImage
		} else {
			call.ResultEvents = nil
		}
		require.NoError(t, sink.stageForkCall(ctx, db.StagedToolCallKey("call", 0), write.Messages[0].Timestamp, call))
	}
	// Interleave the re-upload at checkpoint preparation, before the staged write takes the lock.
	path := filepath.Join(d.AssetsDir(), name)
	reuploaded := false
	w.PathRewriter = func(source string) string {
		_, err := d.WriteSessionBatchAtomic(ctx, old)
		require.NoError(t, err)
		require.NoFileExists(t, path)
		reuploaded = true
		return source
	}
	require.NoError(t, w.writeStagedFullParse(ctx, write.Session, write.Messages, pw, &write))
	require.True(t, reuploaded)
	msgs, err := d.GetAllMessages(ctx, "new")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	require.Contains(t, msgs[0].ToolCalls[0].ResultContent, "asset://"+name)
	require.FileExists(t, path)
}

func TestIncrementalImageDuringReupload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	w := newTestWriter(t, d, &Writer{Machine: "local", ToolResultImages: config.ToolResultImagesOffload})
	old, name := prepareImageReupload(t, w)
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "new", Agent: "claude", Machine: "local", Project: "example"}))
	done := make(chan error, 1)
	_, err := d.WriteSessionBatchAtomic(ctx, old, func() error {
		// The NUL lets us observe preparation while the upload still owns the writer lock.
		go func() {
			done <- w.WriteIncremental(ctx, &IncrementalUpdate{
				SessionID: "new", Agent: parser.AgentClaude, Machine: "local", Project: "example", MsgCount: 1,
				Msgs: []parser.ParsedMessage{{
					Role: parser.RoleAssistant, Content: "reply\x00", Timestamp: time.Now(),
					ToolCalls: []parser.ParsedToolCall{{
						ToolUseID: "new-call", ToolName: "Read", ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "new-call", Source: "tool", Status: "completed", Content: sharedImage,
						}},
					}},
				}},
			})
		}()
		assert.Eventually(t, func() bool {
			var stats AnomalyStats
			w.Anomalies.MergeInto(&stats)
			return stats.Sanitize.ControlCharsStripped > 0
		}, 5*time.Second, time.Millisecond)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, <-done)
	msgs, err := d.GetAllMessages(ctx, "new")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	require.Contains(t, msgs[0].ToolCalls[0].ResultContent, "asset://"+name)
	require.FileExists(t, filepath.Join(d.AssetsDir(), name))
}

func TestDropPolicyNoResyncChurn(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	database.SetToolResultImages(config.ToolResultImagesDrop)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "resync", Project: "project", Machine: "local", Agent: "codex",
	}))
	messages := []db.Message{{
		SessionID: "resync", Ordinal: 0, Role: "assistant", Content: "answer",
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call", ResultContent: `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "call", Source: "tool", Status: "completed",
				Content: `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
			}},
		}},
	}}
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "resync", messages))

	writer := newTestWriter(t, database, &Writer{})
	projected, _ := database.ProjectToolResultImages(messages)
	assert.NotContains(t, projected[0].ToolCalls[0].ResultContent, "input_image")
	assert.NotContains(t, projected[0].ToolCalls[0].ResultEvents[0].Content, "input_image")

	var before string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "resync").Scan(&before))
	require.NoError(t, writer.DB.ReplaceSessionMessages(t.Context(), "resync", projected))
	var after string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "resync").Scan(&after))
	assert.Equal(t, before, after)
}

func TestPrepareSessionWritePreservesDecodedToolResults(t *testing.T) {
	content := `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
	for _, tt := range []struct {
		name   string
		policy config.ToolResultImages
	}{
		{name: "keep", policy: config.ToolResultImagesKeep},
		{name: "drop", policy: config.ToolResultImagesDrop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			database.SetToolResultImages(tt.policy)
			writer := newTestWriter(t, database, &Writer{})

			_, messages, verdict := writer.PrepareSessionWrite(PendingWrite{
				Sess: parser.ParsedSession{
					ID: "prepared-" + tt.name, Project: "project", Machine: "local",
					Agent: parser.AgentCodex, StartedAt: time.Unix(1, 0),
					EndedAt: time.Unix(2, 0),
					File:    parser.FileInfo{Path: "session.jsonl"},
				},
				Msgs: []parser.ParsedMessage{
					{
						Ordinal: 0, Role: parser.RoleAssistant, Content: "answer",
						ToolCalls: []parser.ParsedToolCall{{
							ToolUseID: "call-1", ToolName: "Bash", Category: "Bash",
							ResultEvents: []parser.ParsedToolResultEvent{{
								ToolUseID: "call-1", AgentID: "agent-1",
								Source: "tool", Status: "completed", Content: "event summary",
							}},
						}},
					},
					{
						Ordinal: 1, Role: parser.RoleUser,
						ToolResults: []parser.ParsedToolResult{{
							ToolUseID: "call-1", ContentLength: len(content), ContentRaw: content,
						}},
					},
				},
			}, nil)
			require.Equal(t, OK, verdict)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			call := messages[0].ToolCalls[0]
			assert.Equal(t, "event summary", call.ResultContent)
			assert.Equal(t, "Bash", call.ToolName)
			assert.Equal(t, "Bash", call.Category)
		})
	}
}

func TestIncrementalSubagentLinksPreserveDecodedToolResults(t *testing.T) {
	content := `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
	for _, tt := range []struct {
		name   string
		policy config.ToolResultImages
	}{
		{name: "keep", policy: config.ToolResultImagesKeep},
		{name: "drop", policy: config.ToolResultImagesDrop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			database.SetToolResultImages(tt.policy)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "incremental-link-" + tt.name, Agent: string(parser.AgentClaude),
				Project: "project", Machine: "local", MessageCount: 1,
			}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID: "incremental-link-" + tt.name, Ordinal: 0,
				Role: "assistant", ToolCalls: []db.ToolCall{{
					ToolUseID: "call-1", ToolName: "Task", Category: "Task",
				}},
			}}))

			writer := newTestWriter(t, database, &Writer{Machine: "local"})
			require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
				SessionID: "incremental-link-" + tt.name,
				Machine:   "local", Project: "project", MsgCount: 1,
				Links: []parser.ClaudeSubagentLink{{
					ToolUseID: "call-1", ResultContentRaw: content,
					ResultContentLen: len(content), HasResult: true,
				}},
			}))

			messages, err := database.GetAllMessages(
				t.Context(), "incremental-link-"+tt.name,
			)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			result := messages[0].ToolCalls[0].ResultContent
			assert.Equal(t, "beforeafter", result)
		})
	}
}

func TestEngineImagePolicyOverridesDatabaseForBulkAppendAndLink(t *testing.T) {
	t.Parallel()
	const raw = `[ {"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"} ]`
	const want = `[{"type":"text","text":"before"},{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1},{"type":"text","text":"after"}]`
	const linkWant = "beforeafter"

	database := dbtest.OpenTestDB(t)
	database.SetToolResultImages(config.ToolResultImagesKeep)
	writer := newTestWriter(t, database, &Writer{
		Machine:          "local",
		ToolResultImages: config.ToolResultImagesDrop,
	})

	bulkID := "engine-policy-bulk"
	batch := []PendingWrite{{
		Sess: parser.ParsedSession{
			ID: bulkID, Project: "project", Machine: "local",
			Agent: parser.AgentClaude, StartedAt: time.Unix(1, 0),
		},
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant, Content: "answer",
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "bulk-call", ToolName: "Bash", Category: "Bash",
				ResultEvents: []parser.ParsedToolResultEvent{{
					ToolUseID: "bulk-call", Source: "tool", Status: "completed",
					Content: raw,
				}},
			}},
		}},
	}}
	bulk := writer.WriteBatchBulkWithOutcome(batch, true)
	require.Equal(t, 1, bulk.WrittenSessions)
	require.Equal(t, 0, bulk.FailedSessions)

	messages, err := database.GetAllMessages(t.Context(), bulkID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Equal(t, want, messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len(want), messages[0].ToolCalls[0].ResultContentLength)

	batch[0].Msgs = append(batch[0].Msgs, parser.ParsedMessage{
		Ordinal: 1, Role: parser.RoleAssistant, Content: "next",
		ToolCalls: []parser.ParsedToolCall{{
			ToolUseID: "append-call", ToolName: "Bash", Category: "Bash",
			ResultEvents: []parser.ParsedToolResultEvent{{
				ToolUseID: "append-call", Source: "tool", Status: "completed",
				Content: raw,
			}},
		}},
	})
	appended := writer.WriteBatchContext(t.Context(), batch, ModeDefault, false)
	require.NoError(t, appended.Err)
	require.Equal(t, 1, appended.WrittenSessions)

	messages, err = database.GetAllMessages(t.Context(), bulkID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, want, messages[1].ToolCalls[0].ResultContent)
	assert.Equal(t, len(want), messages[1].ToolCalls[0].ResultContentLength)

	linkID := "engine-policy-link"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: linkID, Agent: string(parser.AgentClaude), Project: "project",
		Machine: "local", MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: linkID, Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolUseID: "link-call", ToolName: "Task", Category: "Task",
		}},
	}}))
	require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: linkID, Machine: "local", Project: "project", MsgCount: 1,
		Links: []parser.ClaudeSubagentLink{{
			ToolUseID: "link-call", ResultContentRaw: raw,
			ResultContentLen: len(raw), HasResult: true,
		}},
	}))

	messages, err = database.GetAllMessages(t.Context(), linkID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, linkWant, messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len(linkWant), messages[0].ToolCalls[0].ResultContentLength)
}

func TestEngineImagePolicyDeduplicatesHistoricalRawLinkedResult(t *testing.T) {
	t.Parallel()
	const raw = `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
	const linkWant = "beforeafter"
	database := dbtest.OpenTestDB(t)
	database.SetToolResultImages(config.ToolResultImagesKeep)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "historical-link", Agent: string(parser.AgentClaude), Project: "project",
		Machine: "local", MessageCount: 1,
	}))
	event := db.ToolResultEvent{
		ToolUseID: "link-call", Source: "tool", Status: "completed", Content: raw,
	}
	db.PrepareToolResultEvent(&event)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "historical-link", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolUseID: "link-call", ToolName: "Task", Category: "Task",
			ResultContent: raw,
			ResultEvents:  []db.ToolResultEvent{event},
		}},
	}}))

	writer := newTestWriter(t, database, &Writer{
		Machine: "local", ToolResultImages: config.ToolResultImagesDrop,
	})
	require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "historical-link", Machine: "local", Project: "project", MsgCount: 1,
		Links: []parser.ClaudeSubagentLink{{
			ToolUseID: "link-call", ResultContentRaw: raw,
			ResultContentLen: len(raw), HasResult: true,
		}},
	}))

	var storedSummary string
	require.NoError(t, database.Reader().QueryRowContext(
		t.Context(), "SELECT COALESCE(result_content, '') FROM tool_calls WHERE session_id = ?", "historical-link",
	).Scan(&storedSummary))
	assert.Equal(t, linkWant, storedSummary)

	messages, err := database.GetAllMessages(t.Context(), "historical-link")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Equal(t, linkWant, messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len(linkWant), messages[0].ToolCalls[0].ResultContentLength)
}

func TestEngineImagePolicyDeduplicatesLateProjectedResult(t *testing.T) {
	t.Parallel()
	const raw = `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
	const want = `[{"type":"text","text":"before"},{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1},{"type":"text","text":"after"}]`
	database := dbtest.OpenTestDB(t)
	database.SetToolResultImages(config.ToolResultImagesKeep)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "late-result", Agent: string(parser.AgentCodex), Project: "project",
		Machine: "local", MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "late-result", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{ToolUseID: "late-call", ToolName: "Bash", Category: "Bash"}},
	}}))

	writer := newTestWriter(t, database, &Writer{
		Machine: "local", ToolResultImages: config.ToolResultImagesDrop,
	})
	require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "late-result", Machine: "local", Project: "project", MsgCount: 1,
		ToolCallUpdates: []parser.ParsedToolCallUpdate{{
			ToolUseID: "late-call", MessageOrdinal: 0, CallIndex: 0,
			ResultEvents: []parser.ParsedToolResultEvent{{
				ToolUseID: "late-call", Source: "function_call_output", Content: raw,
			}},
		}},
	}))

	var storedSummary, storedEvent string
	require.NoError(t, database.Reader().QueryRowContext(
		t.Context(), "SELECT COALESCE(result_content, '') FROM tool_calls WHERE session_id = ?", "late-result",
	).Scan(&storedSummary))
	require.NoError(t, database.Reader().QueryRowContext(
		t.Context(), "SELECT content FROM tool_result_events WHERE session_id = ?", "late-result",
	).Scan(&storedEvent))
	assert.Empty(t, storedSummary)
	assert.Equal(t, want, storedEvent)
}

func TestDropPolicyProjectsVisualStudioCopilotArchiveMerge(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	content := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sessionID := "copilot"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "project", Machine: "local",
		Agent: string(parser.AgentVSCopilot), MessageCount: 1,
	}))
	database.SetToolResultImages(config.ToolResultImagesKeep)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: sessionID, Ordinal: 0, Role: "assistant",
		Content: "old", Timestamp: ts.Format(time.RFC3339Nano),
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call", ResultContent: content,
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "call", Source: "tool", Status: "completed",
				Content: content,
			}},
		}},
	}}))
	database.SetToolResultImages(config.ToolResultImagesDrop)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	_, projected, verdict := writer.PrepareSessionWrite(PendingWrite{
		Sess: parser.ParsedSession{
			ID: sessionID, Project: "project", Machine: "local",
			Agent: parser.AgentVSCopilot, MessageCount: 1,
			StartedAt: ts, EndedAt: ts,
			File: parser.FileInfo{Path: "copilot.trace", Size: 2},
		},
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant,
			Content: "newer content", ContentLength: len("newer content"),
			Timestamp: ts,
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "call",
				ResultEvents: []parser.ParsedToolResultEvent{{
					ToolUseID: "call", Source: "tool", Status: "completed",
					Content: content,
				}},
			}},
		}},
	}, nil)
	require.Equal(t, OK, verdict)
	assert.NotContains(t, projected[0].ToolCalls[0].ResultContent, "input_image")
	assert.NotContains(t, projected[0].ToolCalls[0].ResultEvents[0].Content, "input_image")
}

func TestCodexDropImagesNeverEnterScratch(t *testing.T) {
	t.Parallel()
	sink, err := NewCodexStagingSink(t.Context(), t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.Close()) })
	sink.ToolResultImages = config.ToolResultImagesDrop
	sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", Category: "Bash"}}})
	const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const want = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
	for _, agent := range []string{"agent-a", "agent-b"} {
		sink.AppendToolResultEvent(t.Context(), "call", nil, parser.ParsedToolResultEvent{
			ToolUseID: "call", AgentID: agent, Source: "function_call_output", Content: raw,
		})
	}
	require.NoError(t, sink.Err())
	summary, length, err := sink.ResolveSummary(t.Context(), db.StagedToolCallKey("call", 0))
	require.NoError(t, err)
	assert.Equal(t, "agent-a:\n"+want+"\n\nagent-b:\n"+want, summary)
	assert.Equal(t, len(summary), length)
	var content string
	var eventLength int
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(), "SELECT content, content_length FROM stage_events LIMIT 1").Scan(&content, &eventLength))
	assert.Equal(t, want, content)
	assert.Equal(t, len(want), eventLength)
	bytes, err := os.ReadFile(sink.Path())
	require.NoError(t, err)
	assert.NotContains(t, string(bytes), "data:image/png;base64,AAEC")
}

func TestCodexDropImagesNeverEnterScratchWhenToolContentOmitted(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentTranscripts)
	sink, err := NewCodexStagingSink(t.Context(), t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.Close()) })
	sink.Database = database
	sink.ToolResultImages = config.ToolResultImagesDrop
	sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", Category: "Bash"}}})
	const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const want = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
	sink.AppendToolResultEvent(t.Context(), "call", nil, parser.ParsedToolResultEvent{
		ToolUseID: "call", Source: "function_call_output", Content: raw,
	})
	require.NoError(t, sink.Err())
	var content string
	var contentLength int
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(),
		"SELECT content, content_length FROM stage_events LIMIT 1",
	).Scan(&content, &contentLength))
	assert.Equal(t, want, content)
	assert.Equal(t, len(want), contentLength)
	bytes, err := os.ReadFile(sink.Path())
	require.NoError(t, err)
	assert.NotContains(t, string(bytes), "data:image/png;base64,AAEC")
}
