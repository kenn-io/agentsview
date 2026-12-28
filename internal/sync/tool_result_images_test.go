package sync

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestReadOnlyResyncReplacementCarriesImagePolicy(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.ToolResultImages{config.ToolResultImagesDrop, config.ToolResultImagesOffload} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			sourcePath := filepath.Join(root, "project", "keep0.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
			require.NoError(t, os.WriteFile(sourcePath, []byte(
				testjsonl.NewSessionBuilder().
					AddClaudeUser("2026-01-01T00:00:00Z", "hello").
					AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").
					String(),
			), 0o644))

			writable, err := db.Open(t.Context(), archivePath)
			require.NoError(t, err)
			engine := NewEngine(t.Context(), writable, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "local",
			})
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			copiedContent := `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
			for _, id := range []string{"trashed", "source-missing"} {
				filePath := filepath.Join(root, id+".jsonl")
				require.NoError(t, writable.UpsertSession(t.Context(), db.Session{
					ID: id, Project: "archived", Machine: "local",
					Agent: string(parser.AgentClaude), MessageCount: 1,
					FilePath: &filePath,
				}))
				require.NoError(t, writable.InsertMessages(t.Context(), []db.Message{{
					SessionID: id, Ordinal: 0, Role: "assistant",
					ToolCalls: []db.ToolCall{{
						ToolUseID:     "copied-call",
						ResultContent: copiedContent,
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "copied-call", Source: "tool",
							Status: "completed", Content: copiedContent,
						}},
					}},
				}}))
			}
			require.NoError(t, writable.SoftDeleteSession(t.Context(), "trashed"))
			require.NoError(t, writable.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					"UPDATE sessions SET source_missing_at = ? WHERE id = ?",
					"2026-01-01T00:00:00Z", "source-missing",
				)
				return err
			}))
			engine.Close()
			require.NoError(t, writable.Close())

			readOnly, err := db.OpenReadOnly(t.Context(), archivePath)
			require.NoError(t, err)
			resyncEngine := NewEngine(t.Context(), readOnly, EngineConfig{
				AgentDirs:        map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:          "local",
				ToolResultImages: mode, AssetsDir: t.TempDir(),
			})
			t.Cleanup(resyncEngine.Close)
			t.Cleanup(func() { require.NoError(t, readOnly.Close()) })

			content := `[ {"type":"input_image","image_url":"data:image/png;base64,AAEC"} ]`
			tempPath := archivePath + resyncTempSuffix
			operations := productionRebuildOperations
			operations.rebuildFTS = func(ctx context.Context, database *db.DB) error {
				messages, err := database.GetAllMessages(t.Context(), "keep0")
				if err != nil {
					return err
				}
				if len(messages) == 0 {
					return errors.New("resync test session was not rebuilt")
				}
				messages[0].ToolCalls = []db.ToolCall{{
					ToolUseID:     "call-image",
					ResultContent: content,
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "call-image", Source: "tool",
						Status: "completed", Content: content,
					}},
				}}
				return database.ReplaceSessionMessages(t.Context(), "keep0", messages)
			}
			stats, err := resyncEngine.resyncBuildLocked(
				t.Context(), nil, RebuildOptions{}, operations, false,
			)
			require.NoError(t, err)
			assert.False(t, stats.Aborted)

			replacement, err := db.Open(t.Context(), tempPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, replacement.Close()) })
			messages, err := replacement.GetAllMessages(t.Context(), "keep0")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.NotContains(t, messages[0].ToolCalls[0].ResultContent, "input_image")
			assert.NotContains(t, messages[0].ToolCalls[0].ResultEvents[0].Content, "input_image")
			for _, id := range []string{"trashed", "source-missing"} {
				messages, err := replacement.GetAllMessages(t.Context(), id)
				require.NoError(t, err)
				require.Len(t, messages, 1)
				require.Len(t, messages[0].ToolCalls, 1)
				require.Len(t, messages[0].ToolCalls[0].ResultEvents, 1)
				var storedEvent string
				require.NoError(t, replacement.Reader().QueryRowContext(
					t.Context(),
					`SELECT content FROM tool_result_events
			 WHERE session_id = ? AND tool_call_message_ordinal = ?
			   AND call_index = ?`, id, 0, 0,
				).Scan(&storedEvent))
				// Offload moves a copied session's images; drop leaves them.
				inline := assert.NotContains
				if mode == config.ToolResultImagesDrop {
					inline = assert.Contains
				}
				inline(t, messages[0].ToolCalls[0].ResultContent, "input_image")
				inline(t, messages[0].ToolCalls[0].ResultEvents[0].Content, "input_image")
				inline(t, storedEvent, "input_image")
				if mode == config.ToolResultImagesOffload {
					assert.Contains(t, storedEvent, `"image_ref":"asset://`)
				}
			}
		})
	}
}

func TestCodexImageRetentionAcrossFullAndLateResults(t *testing.T) {
	for _, mode := range []config.ToolResultImages{config.ToolResultImagesDrop, config.ToolResultImagesOffload} {
		t.Run(string(mode), func(t *testing.T) {
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b06"
			const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
			const later = `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
			const want = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
			for _, threshold := range []int64{1, 1 << 30} {
				t.Run(strconv.FormatInt(threshold, 10), func(t *testing.T) {
					root := t.TempDir()
					day := filepath.Join(root, "2024", "01", "01")
					require.NoError(t, os.MkdirAll(day, 0o755))
					path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
					transcript := testjsonl.JoinJSONL(
						testjsonl.CodexSessionMetaJSON(uuid, root, "user", "2024-01-01T10:00:00Z"),
						testjsonl.CodexMsgJSON("user", "show image", "2024-01-01T10:00:01Z"),
						testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call", `{}`, "2024-01-01T10:00:02Z"),
						testjsonl.CodexFunctionCallOutputJSON("call", json.RawMessage(raw), "2024-01-01T10:00:03Z"),
					)
					require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))
					database := openTestDB(t)
					database.SetToolResultImages(config.ToolResultImagesKeep)
					engine := NewEngine(t.Context(), database, EngineConfig{
						Machine: "local", Ephemeral: true,
						AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
						ToolResultImages: mode, AssetsDir: t.TempDir(), StagedCodexParseMinBytes: threshold,
						DisableFilesystemProjectDiscovery: true,
					})
					t.Cleanup(engine.Close)
					stats := engine.SyncAll(t.Context(), nil)
					require.Equal(t, 1, stats.Synced)
					for _, late := range []bool{false, true} {
						if late {
							require.NoError(t, engine.writer.WriteIncremental(t.Context(), &sessionwrite.IncrementalUpdate{
								SessionID: "codex:" + uuid, Machine: "local", Project: "project", MsgCount: 2,
								ToolCallUpdates: []parser.ParsedToolCallUpdate{{ToolUseID: "call", MessageOrdinal: 1, CallIndex: 0, ResultEvents: []parser.ParsedToolResultEvent{{
									ToolUseID: "call", Source: "function_call_output", Content: later,
								}}}},
							}))
						}
						messages, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
						require.NoError(t, err)
						var calls []db.ToolCall
						for _, message := range messages {
							calls = append(calls, message.ToolCalls...)
						}
						require.Len(t, calls, 1)
						if mode == config.ToolResultImagesDrop {
							assert.Equal(t, want, calls[0].ResultContent)
						} else {
							assert.Contains(t, calls[0].ResultContent, `"image_ref":"asset://`)
						}
						count := 1
						if late {
							count = 2
						}
						require.Len(t, calls[0].ResultEvents, count)
						for _, event := range calls[0].ResultEvents {
							if mode == config.ToolResultImagesDrop {
								assert.Equal(t, want, event.Content)
							} else {
								assert.Contains(t, event.Content, `"image_ref":"asset://`)
							}
							assert.Equal(t, len(event.Content), event.ContentLength)
						}
					}
				})
			}
		})
	}
}

func TestToolResultImagesOffloadFullIngest(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ToolResultImages: config.ToolResultImages("offload"), AssetsDir: t.TempDir()})
	t.Cleanup(engine.Close)
	outcome := engine.writer.WriteBatchBulkWithOutcome([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{ID: "offload-full", Project: "project", Machine: "local", Agent: parser.AgentCodex, StartedAt: time.Unix(1, 0)},
		Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, Content: "answer", ToolCalls: []parser.ParsedToolCall{{ToolUseID: "image", ToolName: "Bash", Category: "Bash", ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "image", Source: "tool", Status: "completed", Content: `[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="},{"type":"text","text":"AKIA7QHWN2DKR4FYPLJM"}]`}}}}}},
	}}, false)
	require.NotNil(t, outcome)
	messages, err := database.GetAllMessages(t.Context(), "offload-full")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Len(t, messages[0].ToolCalls[0].ResultEvents, 1)
	require.Contains(t, messages[0].ToolCalls[0].ResultEvents[0].Content, `"image_ref":"asset://`)
	page, err := database.ListSecretFindings(t.Context(), db.SecretFindingFilter{})
	require.NoError(t, err)
	require.Len(t, page.Findings, 1)
	finding := page.Findings[0]
	content := messages[0].ToolCalls[0].ResultEvents[0].Content
	require.LessOrEqual(t, finding.MatchEnd, len(content))
	assert.Equal(t, "AKIA7QHWN2DKR4FYPLJM", content[finding.MatchStart:finding.MatchEnd],
		"secret offsets must address the stored content after image offload")
	objects, err := os.ReadDir(database.AssetsDir())
	require.NoError(t, err)
	require.Len(t, objects, 1)
	body, err := os.ReadFile(filepath.Join(database.AssetsDir(), objects[0].Name()))
	require.NoError(t, err)
	require.Len(t, body, 68)
	assert.Equal(t, []byte{137, 80, 78, 71, 13, 10, 26, 10}, body[:8])
}

func TestToolResultImagesRejectedSessionDoesNotPublishAsset(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	assetsDir := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:            "local",
		ToolResultImages:   config.ToolResultImagesOffload,
		AssetsDir:          assetsDir,
		IncludeCwdPrefixes: []string{"/allowed"},
	})
	t.Cleanup(engine.Close)

	_, _, verdict := engine.writer.PrepareSessionWrite(sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "rejected-offload", Project: "project", Machine: "local",
			Agent: parser.AgentCodex, Cwd: "/rejected", StartedAt: time.Unix(1, 0),
		},
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant, Content: "answer",
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "image", ToolName: "Bash", Category: "Bash",
				ResultEvents: []parser.ParsedToolResultEvent{{
					ToolUseID: "image", Source: "tool", Status: "completed",
					Content: `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
				}},
			}},
		}},
	}, nil)

	assert.Equal(t, sessionwrite.SessionWriteCwdFiltered, verdict)
	entries, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestToolResultImagesStagedRoute(t *testing.T) {
	t.Parallel()
	for _, omitted := range []bool{false, true} {
		for _, blocked := range []bool{false, true} {
			t.Run(fmt.Sprintf("omitted=%t/blocked=%t", omitted, blocked), func(t *testing.T) {
				t.Parallel()
				database := dbtest.OpenTestDB(t)
				database.SetAssetsDir(t.TempDir())
				if omitted {
					database.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				sink, err := sessionwrite.NewCodexStagingSink(t.Context(), t.TempDir(), map[string]bool{"Bash": blocked})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sink.Close()) })
				sink.Database = database
				sink.ToolResultImages = config.ToolResultImagesOffload
				sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", Category: "Bash"}}})
				const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
				sink.AppendToolResultEvent(t.Context(), "call", nil, parser.ParsedToolResultEvent{ToolUseID: "call", Source: "function_call_output", Content: raw})
				require.NoError(t, sink.Err())
				entries, err := os.ReadDir(database.AssetsDir())
				require.NoError(t, err)
				assert.Empty(t, entries)
				require.NoError(t, sink.PublishToolResultImages(t.Context()))
				var content string
				var length int
				require.NoError(t, sink.Scratch.QueryRowContext(t.Context(), "SELECT content, content_length FROM stage_events LIMIT 1").Scan(&content, &length))
				entries, err = os.ReadDir(database.AssetsDir())
				require.NoError(t, err)
				if blocked || omitted {
					assert.Empty(t, entries)
				} else {
					require.Len(t, entries, 1)
					body, err := os.ReadFile(filepath.Join(database.AssetsDir(), entries[0].Name()))
					require.NoError(t, err)
					assert.Equal(t, []byte{0, 1, 2}, body)
					assert.Contains(t, content, `"image_ref":"asset://`)
					assert.Equal(t, len(content), length)
				}
				if omitted {
					assert.NotContains(t, content, "data:image/png;base64,AAEC")
					if !blocked {
						assert.Equal(t, len(content), length)
						assert.Contains(t, content, "agentsview_image")
						assert.NotContains(t, content, `"image_ref":"asset://`)
					}
				}
				if blocked {
					assert.Empty(t, content)
					assert.Equal(t, len(raw), length)
				}
			})
		}
	}
}

func TestToolResultImagesOffloadFrictionUsesStoredContent(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ToolResultImages: config.ToolResultImages("offload"), AssetsDir: t.TempDir(), FrictionEnabled: true})
	t.Cleanup(engine.Close)
	engine.writer.WriteBatchBulkWithOutcome([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{ID: "offload-friction", Project: "project", Machine: "local", Agent: parser.AgentCodex, StartedAt: time.Unix(1, 0)},
		Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, Content: "answer", ToolCalls: []parser.ParsedToolCall{{ToolUseID: "image", ToolName: "Bash", Category: "Bash", ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "image", Source: "tool", Status: "errored", Content: `[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="},{"type":"text","text":"render failed"}]`}}}}}},
	}}, false)
	_, err := engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	stored, err := database.SessionFrictionFindings(t.Context(), "offload-friction")
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.NotContains(t, stored[0].Text, "data:image", "findings come from the offloaded rows the archive stores")
}

func TestClaudeToolResultImagesRetainedOffloadedAndIndexed(t *testing.T) {
	pngB64 := testjsonl.SolidPNGBase64(1, 1, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	rawPNG, err := base64.StdEncoding.DecodeString(pngB64)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		policy config.ToolResultImages
	}{
		{name: "keep", policy: config.ToolResultImagesKeep},
		{name: "offload", policy: config.ToolResultImagesOffload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			claudeProject := filepath.Join(root, "proj")
			require.NoError(t, os.MkdirAll(claudeProject, 0o755))

			sessionID := "11111111-1111-4111-8111-111111111111"
			lines := testjsonl.JoinJSONL(
				`{"type":"user","uuid":"u0","parentUuid":null,"sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:00Z","message":{"role":"user","content":"Take screenshot"}}`,
				`{"type":"assistant","uuid":"a1","parentUuid":"u0","sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_shot_1","name":"Bash","input":{"command":"shot"}}]}}`,
				`{"type":"user","uuid":"u1","parentUuid":"a1","sessionId":"`+sessionID+`","timestamp":"2026-11-24T01:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_shot_1","content":[{"type":"text","text":"shot saved"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngB64+`"}}]}]}}`,
			)
			require.NoError(t, os.WriteFile(filepath.Join(claudeProject, sessionID+".jsonl"), []byte(lines), 0o644))

			database := dbtest.OpenTestDB(t)
			assetsDir := filepath.Join(root, "assets")
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs:        map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:          "local",
				ToolResultImages: tc.policy,
				AssetsDir:        assetsDir,
			})
			t.Cleanup(engine.Close)

			stats := engine.SyncAll(t.Context(), nil)
			require.Equal(t, 1, stats.Synced)
			require.Zero(t, stats.Failed)
			require.NoError(t, database.BackfillImageTextOccurrences(t.Context()))

			var eventContent string
			var resultContentLen int
			require.NoError(t, database.Reader().QueryRowContext(
				t.Context(),
				`SELECT content FROM tool_result_events WHERE tool_use_id = ?`,
				"toolu_shot_1",
			).Scan(&eventContent))
			require.NoError(t, database.Reader().QueryRowContext(
				t.Context(),
				`SELECT COALESCE(result_content_length, 0) FROM tool_calls WHERE tool_use_id = ?`,
				"toolu_shot_1",
			).Scan(&resultContentLen))
			require.NotEmpty(t, eventContent)
			assert.Positive(t, resultContentLen)
			assert.Contains(t, eventContent, "shot saved")
			if tc.policy == config.ToolResultImagesOffload {
				assert.Contains(t, eventContent, `"type":"agentsview_image"`)
				assert.Contains(t, eventContent, `"image_ref":"asset://`)
				entries, readErr := os.ReadDir(assetsDir)
				require.NoError(t, readErr)
				require.Len(t, entries, 1)
			} else {
				assert.Contains(t, eventContent, `"type":"input_image"`)
			}

			retained := db.RetainedToolResultImages(eventContent)
			require.Len(t, retained, 1)

			pending, err := database.PendingImageText(t.Context(), "test-proc", time.Now().Add(time.Minute), 10)
			require.NoError(t, err)
			require.Equal(t, []string{retained[0].SHA256}, pending)

			gotPNG, err := db.ReadRetainedImage(t.Context(), eventContent, retained[0].Index, assetsDir, 1<<20)
			require.NoError(t, err)
			assert.Equal(t, rawPNG, gotPNG)
		})
	}
}
