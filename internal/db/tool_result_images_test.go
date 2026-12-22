package db

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/config"
)

func TestReadRetainedImageLimit(t *testing.T) {
	t.Parallel()
	t.Run("inline", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), 1024*1024)
		uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(body)
		raw, err := json.Marshal(uri)
		require.NoError(t, err)
		content := fmt.Sprintf(`[{"type":"input_image","image_url":%s}]`, raw)
		_, err = ReadRetainedImage(t.Context(), content, 0, "", 32)
		require.ErrorContains(t, err, "exceeds 32 bytes")
		require.ErrorIs(t, err, ErrImageTooLarge)
		got, err := ReadRetainedImage(t.Context(), content, 0, "", int64(len(body)))
		require.NoError(t, err)
		require.Equal(t, body, got)
		encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 8<<20))
		invalid := `[{"type":"input_image","image_url":"data:image/png;base64,` + encoded[:len(encoded)-4] + `%%%"},{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`
		got, err = ReadRetainedImage(t.Context(), invalid, 0, "", 32)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2, 3}, got)
	})
	t.Run("asset", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), 1024*1024)
		dir := t.TempDir()
		ref, _, err := assets.Put(dir, "image/png", body)
		require.NoError(t, err)
		asset := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":%d}]`, ref, len(body))
		_, err = ReadRetainedImage(t.Context(), asset, 0, dir, 32)
		require.ErrorContains(t, err, "exceeds 32 bytes")
		require.ErrorIs(t, err, ErrImageTooLarge)
		smallRef, _, err := assets.Put(dir, "image/png", []byte("x"))
		require.NoError(t, err)
		corrupt := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":1}]`, smallRef)
		require.NoError(t, os.Truncate(filepath.Join(dir, strings.TrimPrefix(smallRef, "asset://")), int64(len(body))))
		_, err = ReadRetainedImage(t.Context(), corrupt, 0, dir, 32)
		require.ErrorContains(t, err, "exceeds 32 bytes")
		require.NotErrorIs(t, err, ErrImageTooLarge)
	})
	t.Run("oversized_buffer", func(t *testing.T) {
		encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 1024))
		content := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"},{"type":"input_image","image_url":"data:image/png;base64,%%%%%%"},{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`, encoded)
		body, err := ReadRetainedImage(t.Context(), content, 1, "", 32)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2, 3}, body)
		_, err = ReadRetainedImage(t.Context(), content, 0, "", 32)
		require.ErrorContains(t, err, "exceeds 32 bytes")
		require.ErrorIs(t, err, ErrImageTooLarge)
	})
}

func BenchmarkReadRetainedImageOversized(b *testing.B) {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 8<<20))
	content := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"},{"type":"input_image","image_url":"data:image/png;base64,%%%%%%"},{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`, encoded)
	for _, tc := range []struct {
		name    string
		index   int
		wantErr bool
	}{
		{name: "valid_after_oversized", index: 1},
		{name: "reject_oversized", index: 0, wantErr: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				body, err := ReadRetainedImage(b.Context(), content, tc.index, "", 32)
				if tc.wantErr {
					require.ErrorIs(b, err, ErrImageTooLarge)
				} else {
					require.NoError(b, err)
					require.Equal(b, []byte{1, 2, 3}, body)
				}
			}
		})
	}
}

func testInlineImageContent() string {
	return `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
}

func testImageMessage(sessionID string) Message {
	content := testInlineImageContent()
	return Message{
		SessionID: sessionID,
		Ordinal:   0,
		Role:      "assistant",
		Content:   "answer",
		ToolCalls: []ToolCall{{
			ToolName:      "Read",
			Category:      "Read",
			ToolUseID:     "call-1",
			ResultContent: content,
			ResultEvents: []ToolResultEvent{{
				ToolUseID: "call-1",
				Source:    "tool",
				Status:    "completed",
				Content:   content,
			}},
		}},
	}
}

func testTimedImageMessage(sessionID string) Message {
	message := testImageMessage(sessionID)
	message.ToolCalls[0].ResultEvents = append(
		[]ToolResultEvent{{ToolUseID: "call-1", Source: "tool_execution", Status: "started"}},
		message.ToolCalls[0].ResultEvents...,
	)
	return message
}

func TestStripToolResultImages(t *testing.T) {
	t.Parallel()
	content := testInlineImageContent()
	got, stats := StripToolResultImages(content)
	assert.Equal(t, int64(1), stats.Payloads)
	assert.Equal(t, int64(3), stats.DecodedBytes)
	assert.Equal(t, int64(len("data:image/png;base64,AAEC")), stats.StoredBytes)
	assert.NotContains(t, got, "input_image")
	assert.Contains(t, got, `"type":"agentsview_image"`)
	assert.Contains(t, got, `"version":1`)
	assert.Contains(t, got, `"media_type":"image/png"`)
	assert.Contains(t, got, `"byte_size":3`)
	assert.Contains(t, got, `"sha256":""`)
	assert.Contains(t, got, `"text":"before"`)
	assert.Contains(t, got, `"text":"after"`)
	assert.Equal(t, got, mustStripImage(t, got))

	var blocks []map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &blocks))
	assert.Equal(t, "agentsview_image", blocks[1]["type"])

	withMarkup := `[{"type":"text","text":"<b> & redirect >"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	got, _ = StripToolResultImages(withMarkup)
	assert.Contains(t, got, `<b> & redirect >`)
	assert.NotContains(t, got, `\u003c`)

	withUnknownFields := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC","detail":"high","vendor":{"mode":"full"}}]`
	got, _ = StripToolResultImages(withUnknownFields)
	assert.Contains(t, got, `"detail":"high"`)
	assert.Contains(t, got, `"vendor":{"mode":"full"}`)

	withSHA256 := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC","sha256":"abc123"}]`
	got, _ = StripToolResultImages(withSHA256)
	assert.Contains(t, got, `"sha256":"abc123"`)

	withCaseVariantKeys := `[{"TYPE":"input_image","IMAGE_URL":"data:image/png;base64,AAEC"}]`
	got, stats = StripToolResultImages(withCaseVariantKeys)
	assert.Equal(t, int64(1), stats.Payloads)
	assert.NotContains(t, got, "data:image/png")
	assert.Contains(t, got, `"type":"agentsview_image"`)

	multiAgent := "agent-a:\n" + content + "\n\nagent-b:\n" + content
	got, stats = StripToolResultImages(multiAgent)
	assert.Equal(t, int64(2), stats.Payloads)
	assert.NotContains(t, got, "input_image")
	assert.Contains(t, got, "agent-a:\n")
	assert.Contains(t, got, "agent-b:\n")
}

func TestStripToolResultImagesAcceptsEscapedType(t *testing.T) {
	t.Parallel()
	content := `[{"type":"input_\u0069mage","image_url":"data:image/png;base64,AAEC"}]`
	got, stats := StripToolResultImages(content)
	assert.Equal(t, int64(1), stats.Payloads)
	assert.NotContains(t, got, "input_image")
}

func mustStripImage(t *testing.T, content string) string {
	t.Helper()
	got, stats := StripToolResultImages(content)
	assert.Zero(t, stats)
	return got
}

func TestStripToolResultImagesNegativeSpace(t *testing.T) {
	t.Parallel()
	tests := []string{
		`ordinary data:image/png;base64,AAEC text`,
		`[{"type":"input_image","image_url":"https://example.test/image.png"}]`,
		`[{"type":"input_image","image_url":"data:text/plain;base64,AAEC"}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,%%%"}]`,
		`[{"type":"agentsview_image","version":1,"text":"[Image]","media_type":"image/png","byte_size":3,"sha256":"abc"}]`,
		`[{"type":"text","text":"data:image/png;base64,AAEC"}]`,
	}
	for _, content := range tests {
		got, stats := StripToolResultImages(content)
		assert.Equal(t, content, got)
		assert.Zero(t, stats)
	}
}

func TestStripToolResultImagesRemovesOffloadReference(t *testing.T) {
	t.Parallel()
	content := `[{"byte_size":3,"image_ref":"asset://abc.png","media_type":"image/png","sha256":"abc","text":"![Image: image/png, 3 bytes](asset://abc.png)","type":"agentsview_image","version":1}]`

	got, stats := StripToolResultImages(content)

	assert.Equal(t, int64(1), stats.Payloads)
	assert.Contains(t, got, `"text":"[Image: image/png, 3 bytes]"`)
	assert.NotContains(t, got, "image_ref")
	assert.NotContains(t, got, "asset://")
}

func TestDowngradeOffloadedToolResultImagesKeepsInlineImages(t *testing.T) {
	t.Parallel()
	content := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"byte_size":3,"image_ref":"asset://abc.png","media_type":"image/png","sha256":"abc","text":"![Image: image/png, 3 bytes](asset://abc.png)","type":"agentsview_image","version":1}]`

	got, stats := DowngradeOffloadedToolResultImages(content)

	assert.Equal(t, int64(1), stats.Payloads)
	assert.Contains(t, got, "data:image/png;base64,AAEC")
	assert.Contains(t, got, `"text":"[Image: image/png, 3 bytes]"`)
	assert.NotContains(t, got, "image_ref")
	assert.NotContains(t, got, "asset://")
}

func TestDBPolicyZeroValue(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	assert.Equal(t, config.ToolResultImagesKeep, d.ToolResultImages())
	insertSession(t, d, "keep", "project")
	insertMessages(t, d, testImageMessage("keep"))
	got, err := d.GetAllMessages(t.Context(), "keep")
	require.NoError(t, err)
	assert.Contains(t, got[0].ToolCalls[0].ResultContent, "input_image")

	d.SetToolResultImages(config.ToolResultImagesDrop)
	assert.Equal(t, config.ToolResultImagesDrop, d.ToolResultImages())
}

func TestProjectToolResultImagesForComparisonDoesNotWriteAssets(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetAssetsDir(t.TempDir())

	projected, _ := d.ProjectToolResultImagesForComparison(
		[]Message{testImageMessage("comparison")},
		config.ToolResultImagesOffload,
	)

	assert.Contains(t, projected[0].ToolCalls[0].ResultContent, `"image_ref":"asset://`)
	entries, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestProjectToolResultImagesNormalizesNilForOmittedArchives(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)

	projected, stats := d.ProjectToolResultImagesWithPolicy(
		nil, config.ToolResultImagesKeep,
	)

	assert.NotNil(t, projected)
	assert.Empty(t, projected)
	assert.Zero(t, stats)
}

func TestIngestWithDropRemovesInlineImagesFromBothTables(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	insertSession(t, d, "ingest", "project")
	message := testImageMessage("ingest")
	original := message
	insertMessages(t, d, message)
	assert.Equal(t, original.ToolCalls[0].ResultContent, message.ToolCalls[0].ResultContent)

	got, err := d.GetAllMessages(t.Context(), "ingest")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.NotContains(t, got[0].ToolCalls[0].ResultContent, "input_image")
	assert.NotContains(t, got[0].ToolCalls[0].ResultEvents[0].Content, "input_image")
	assert.Contains(t, got[0].ToolCalls[0].ResultContent, "agentsview_image")
	assert.Contains(t, got[0].ToolCalls[0].ResultEvents[0].Content, "agentsview_image")
}

func TestToolResultImagesWriteRoutes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)

	insertSession(t, d, "direct", "project")
	direct := testImageMessage("direct")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{direct}))

	insertSession(t, d, "incremental", "project")
	_, err := d.WriteSessionIncremental(t.Context(),
		"incremental", []Message{testImageMessage("incremental")}, IncrementalSessionUpdate{},
	)
	require.NoError(t, err)

	insertSession(t, d, "replacement", "project")
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "replacement", []Message{testImageMessage("replacement")}))
	require.NoError(t, d.ReplaceSessionContent(t.Context(), "replacement", []Message{testImageMessage("replacement")}, SessionSignalUpdate{}, nil))

	insertSession(t, d, "batch", "project")
	_, err = d.WriteSessionBatch([]SessionBatchWrite{{
		Session:  Session{ID: "batch", Project: "project", Machine: "local", Agent: "codex"},
		Messages: []Message{testImageMessage("batch")},
	}})
	require.NoError(t, err)

	for _, sessionID := range []string{"direct", "incremental", "replacement", "batch"} {
		messages, err := d.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err, sessionID)
		require.Len(t, messages, 1, sessionID)
		assert.NotContains(t, messages[0].ToolCalls[0].ResultContent, "input_image", sessionID)
	}

	insertSession(t, d, "incremental-link", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{testImageMessage("incremental-link")}))
	links := []ToolCallSubagentLink{{
		ToolUseID:        "call-1",
		ResultContent:    testInlineImageContent(),
		ResultContentLen: len(testInlineImageContent()),
		HasResult:        true,
	}}
	originalLinks := append([]ToolCallSubagentLink(nil), links...)
	_, err = d.WriteSessionIncremental(t.Context(),
		"incremental-link", nil, IncrementalSessionUpdate{SubagentLinks: links},
	)
	require.NoError(t, err)
	assert.Equal(t, originalLinks, links)
	messages, err := d.GetAllMessages(t.Context(), "incremental-link")
	require.NoError(t, err)
	assert.NotContains(t, messages[0].ToolCalls[0].ResultContent, "input_image")
}

func TestWriteSessionBatchAtomicWithDropProjectsStoredToolRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	message := testImageMessage("atomic-images")
	message.ToolCalls[0].ResultContent = `[{"type":"text","text":"summary"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	originalCallContent := message.ToolCalls[0].ResultContent
	originalEventContent := message.ToolCalls[0].ResultEvents[0].Content

	result, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{{
		Session: Session{
			ID: "atomic-images", Project: "project", Machine: "local", Agent: "codex",
		},
		Messages:        []Message{message},
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	assert.Equal(t, 1, result.WrittenSessions)
	assert.Equal(t, originalCallContent, message.ToolCalls[0].ResultContent)
	assert.Equal(t, originalEventContent, message.ToolCalls[0].ResultEvents[0].Content)

	var storedCall, storedEvent string
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT COALESCE(tc.result_content, ''), ev.content
		FROM tool_calls tc
		JOIN tool_result_events ev
		  ON ev.session_id = tc.session_id
		 AND ev.tool_call_message_ordinal = 0
		 AND ev.call_index = tc.call_index
		WHERE tc.session_id = ?`, "atomic-images").Scan(
		&storedCall, &storedEvent,
	))
	assert.NotContains(t, storedCall, "input_image")
	assert.NotContains(t, storedEvent, "input_image")
	assert.Contains(t, storedEvent, "agentsview_image")
}

func TestToolResultImagesDedupAndLengths(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	insertSession(t, d, "lengths", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{testImageMessage("lengths")}))

	var summaryLength, eventLength int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT result_content_length FROM tool_calls WHERE session_id = ?", "lengths",
	).Scan(&summaryLength))
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT content_length FROM tool_result_events WHERE session_id = ?", "lengths",
	).Scan(&eventLength))
	assert.Positive(t, summaryLength)
	assert.Positive(t, eventLength)
	assert.Equal(t, eventLength, summaryLength)
}

func TestDropImagesPreservesEmptySummaryMeaning(t *testing.T) {
	t.Parallel()
	const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const projected = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
	for _, tt := range []struct {
		name          string
		summaryLength int
		events        []ToolResultEvent
		wantLength    int
		wantEvent     string
		wantEventLen  int
	}{
		{
			name: "deduplicated", summaryLength: len(raw),
			events:     []ToolResultEvent{{Content: raw, ContentLength: len(raw)}},
			wantLength: len(projected), wantEvent: projected, wantEventLen: len(projected),
		},
		{
			name:      "genuinely empty",
			events:    []ToolResultEvent{{Content: raw, ContentLength: len(raw)}},
			wantEvent: projected, wantEventLen: len(projected),
		},
		{
			name: "blocked", summaryLength: len(raw),
			events:     []ToolResultEvent{{ContentLength: len(raw)}},
			wantLength: len(raw), wantEventLen: len(raw),
		},
		{
			name: "multiple events", summaryLength: len(raw),
			events:     []ToolResultEvent{{Content: raw}, {Content: "later"}},
			wantLength: len(raw), wantEvent: projected, wantEventLen: len(projected),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			d.SetToolResultImages(config.ToolResultImagesDrop)
			insertSession(t, d, "empty-summary", "project")
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{
				SessionID: "empty-summary", Role: "assistant",
				ToolCalls: []ToolCall{{
					ToolUseID: "call", ResultContentLength: tt.summaryLength,
					ResultEvents: tt.events,
				}},
			}}))

			var summary, event string
			var summaryLength, eventLength int
			require.NoError(t, d.getReader().QueryRow(t.Context(), `
				SELECT COALESCE(tc.result_content, ''), COALESCE(tc.result_content_length, 0),
				       ev.content, ev.content_length
				FROM tool_calls tc
				JOIN tool_result_events ev
				  ON ev.session_id = tc.session_id AND ev.call_index = tc.call_index
				WHERE tc.session_id = 'empty-summary' AND ev.event_index = 0`,
			).Scan(&summary, &summaryLength, &event, &eventLength))
			assert.Empty(t, summary)
			assert.Equal(t, tt.wantLength, summaryLength)
			assert.Equal(t, tt.wantEvent, event)
			assert.Equal(t, tt.wantEventLen, eventLength)
		})
	}
}

func TestDropImagesLateResultsRetainRawIdentity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	insertSession(t, d, "late-images", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{
		SessionID: "late-images", Role: "assistant",
		ToolCalls: []ToolCall{{
			ToolUseID: "call", ToolName: "exec_command", Category: "Bash",
		}},
	}}))
	const first = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const second = `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
	update := IncrementalSessionUpdate{
		MsgCount: 1, NextOrdinal: 1,
		ToolCallResultUpdates: []ToolCallResultUpdate{{
			ToolUseID: "call", Events: []ToolResultEvent{
				{Content: first, Source: "function_call_output"},
				{Content: second, Source: "function_call_output"},
			},
		}},
	}
	_, err := d.WriteSessionIncremental(t.Context(), "late-images", nil, update)
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), "late-images")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	require.Len(t, call.ResultEvents, 2)
	const want = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
	assert.Equal(t, want, call.ResultContent)
	for _, event := range call.ResultEvents {
		assert.Equal(t, want, event.Content)
		assert.Equal(t, len(want), event.ContentLength)
	}
	assert.NotEqual(t, call.ResultEvents[0].RawContentDigest, call.ResultEvents[1].RawContentDigest)
	before, err := d.GetSessionFull(t.Context(), "late-images")
	require.NoError(t, err)
	_, err = d.WriteSessionIncremental(t.Context(), "late-images", nil, update)
	require.NoError(t, err)
	after, err := d.GetSessionFull(t.Context(), "late-images")
	require.NoError(t, err)
	assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision, "raw replay must remain a no-op after projection")
	assert.Equal(t, first, update.ToolCallResultUpdates[0].Events[0].Content)
}

func TestStripToolImagesMixedSummary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "mixed", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "mixed", Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}}}}))
	raw := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	_, err := d.WriteSessionIncremental(t.Context(), "mixed", nil, IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "call", Events: []ToolResultEvent{
		{AgentID: "agent-a", Content: raw, Source: "function_call_output"},
		{AgentID: "agent-b", Content: "plain result", Source: "function_call_output"},
		{Content: raw, Source: "function_call_output"},
	}}}})
	require.NoError(t, err)
	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	var after string
	require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT result_content FROM tool_calls WHERE session_id = ?", "mixed").Scan(&after))
	assert.NotContains(t, after, "input_image")
	assert.Equal(t, int64(4), report.Payloads)
}

func TestDropImagesLateSummaryWithExistingRawEvent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "late-existing", "project")
	raw := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "late-existing", Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}}}}))
	_, firstErr := d.WriteSessionIncremental(t.Context(), "late-existing", nil, IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "call", Events: []ToolResultEvent{{AgentID: "agent-a", Content: raw, Source: "function_call_output"}}}}})
	require.NoError(t, firstErr)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	_, err := d.WriteSessionIncremental(t.Context(), "late-existing", nil, IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "call", Events: []ToolResultEvent{{AgentID: "agent-b", Content: raw, Source: "function_call_output"}}}}})
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), "late-existing")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	require.Len(t, call.ResultEvents, 2)
	assert.NotContains(t, call.ResultEvents[1].Content, "input_image")
	assert.NotContains(t, call.ResultContent, "input_image")
	assert.Equal(t, len(call.ResultContent), call.ResultContentLength)
	assert.Contains(t, call.ResultContent, "agent-a:")
	assert.Contains(t, call.ResultContent, "agent-b:")
	assert.Contains(t, call.ResultEvents[0].Content, "input_image")
}

func TestStripToolResultSummarySections(t *testing.T) {
	t.Parallel()
	const raw = `[
 {"type":"text","text":"before"},

 {"type":"input_image","image_url":"data:image/png;base64,AAEC"}
]`
	for _, tt := range []struct {
		content  string
		payloads int64
	}{
		{"agent-a:\nplain text\n\nagent-b:\n" + raw + "\n\n" + raw, 2},
		{raw + "\n\n" + raw, 2},
		{"plain text\n\n" + raw, 1},
	} {
		projected, stats := StripToolResultImages(tt.content)
		assert.NotContains(t, projected, "input_image")
		assert.Contains(t, projected, `"text":"before"`)
		assert.Equal(t, tt.payloads, stats.Payloads)
		again, repeated := StripToolResultImages(projected)
		assert.Equal(t, projected, again)
		assert.Zero(t, repeated)
	}
}

func TestStripToolResultSummaryPreservesSectionBoundaries(t *testing.T) {
	t.Parallel()
	const image = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const splitImage = `[{"type":
"input_image","image_url":"data:image/png;base64,AAEC"}]`
	const placeholder = `[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`
	const unsupported = `[{"type":"input_image","image_url":"https://example.com/image.png"}]`
	for _, tt := range []struct{ name, content, want string }{
		{"anonymous split property", "plain\n\n" + splitImage, "plain\n\n" + placeholder},
		{"trailing newline", "agent-a:\nplain result\n\n\nagent-b:\n" + image, "agent-a:\nplain result\n\n\nagent-b:\n" + placeholder},
		{"unsupported neighboring result", "agent-a:\n" + unsupported + "\n\n" + image, "agent-a:\n" + unsupported + "\n\n" + placeholder},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, stats := StripToolResultImages(tt.content)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, int64(1), stats.Payloads)
		})
	}
}

func assertOffloadedImage(t *testing.T, content, dir string) {
	t.Helper()

	var blocks []struct {
		Ref string `json:"image_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(content), &blocks))
	var ref string
	for _, block := range blocks {
		if block.Ref != "" {
			ref = block.Ref
		}
	}
	require.True(t, strings.HasPrefix(ref, "asset://"), content)
	body, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(ref, "asset://")))
	require.NoError(t, err)
	assert.Equal(t, []byte{0, 1, 2}, body)
}

func TestProjectToolResultImageContent(t *testing.T) {
	t.Parallel()
	raw := testInlineImageContent()
	for _, mode := range []config.ToolResultImages{config.ToolResultImagesKeep, config.ToolResultImagesDrop, config.ToolResultImagesOffload, "unknown"} {
		t.Run(string(mode), func(t *testing.T) {
			dir := t.TempDir()
			got := ProjectToolResultImageContent(raw, mode, dir)
			if mode == config.ToolResultImagesOffload {
				assertOffloadedImage(t, got, dir)
				assert.Contains(t, got, `"text":"before"`)
				assert.Contains(t, got, `"text":"after"`)
			} else {
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Empty(t, entries)
				if mode == config.ToolResultImagesDrop {
					assert.Contains(t, got, `"type":"agentsview_image"`)
					assert.NotContains(t, got, "image_ref")
				} else {
					assert.Equal(t, raw, got)
				}
			}
		})
	}
	for _, raw := range []string{"", "ordinary text", `[{"type":"input_image","image_url":"data:image/svg+xml;base64,AAEC"}]`, `[{"type":"input_image","image_url":"data:image/png;base64,!!!"}]`, `[{"type":"input_image","image_url":"data:image/png,AAEC"}]`} {
		dir := t.TempDir()
		assert.Equal(t, raw, ProjectToolResultImageContent(raw, config.ToolResultImagesOffload, dir))
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, []byte("occupied"), 0o600))
	assert.Equal(t, raw, ProjectToolResultImageContent(raw, config.ToolResultImagesOffload, blocked))
	assert.Equal(t, raw, ProjectToolResultImageContent(raw, config.ToolResultImagesOffload, ""))
}

func TestToolResultImagesOffloadWriteRoutes(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"insert", "incremental", "replacement", "content", "batch", "atomic"} {
		t.Run(route, func(t *testing.T) {
			d := testDB(t)
			d.SetToolResultImages(config.ToolResultImagesOffload)
			d.SetAssetsDir(t.TempDir())
			insertSession(t, d, route, "project")
			messages := []Message{testImageMessage(route)}
			switch route {
			case "insert":
				require.NoError(t, d.InsertMessages(t.Context(), messages))
			case "incremental":
				_, err := d.WriteSessionIncremental(t.Context(), route, messages, IncrementalSessionUpdate{})
				require.NoError(t, err)
			case "replacement":
				require.NoError(t, d.ReplaceSessionMessages(t.Context(), route, messages))
			case "content":
				require.NoError(t, d.ReplaceSessionContent(t.Context(), route, messages, SessionSignalUpdate{}, nil))
			default:
				writes := []SessionBatchWrite{{Session: Session{ID: route, Project: "project", Machine: "local", Agent: "codex"}, Messages: messages}}
				var result SessionBatchResult
				var err error
				if route == "atomic" {
					result, err = d.WriteSessionBatchAtomic(t.Context(), writes)
				} else {
					result, err = d.WriteSessionBatch(writes)
				}
				require.NoError(t, err)
				require.Equal(t, 1, result.WrittenSessions)
			}
			stored, err := d.GetAllMessages(t.Context(), route)
			require.NoError(t, err)
			require.Len(t, stored, 1)
			call := stored[0].ToolCalls[0]
			assertOffloadedImage(t, call.ResultContent, d.AssetsDir())
			require.Len(t, call.ResultEvents, 1)
			assertOffloadedImage(t, call.ResultEvents[0].Content, d.AssetsDir())
			assert.Equal(t, len(call.ResultEvents[0].Content), call.ResultEvents[0].ContentLength)
			assert.Equal(t, testInlineImageContent(), messages[0].ToolCalls[0].ResultEvents[0].Content)
		})
	}
}

func TestToolResultImagesOffloadLateAndLinked(t *testing.T) {
	t.Parallel()
	for _, blocked := range []bool{false, true} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("blocked=%t/linked=%t", blocked, linked), func(t *testing.T) {
				d := testDB(t)
				d.SetToolResultImages(config.ToolResultImagesOffload)
				d.SetAssetsDir(t.TempDir())
				insertSession(t, d, "late", "project")
				require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "late", Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", Category: "Bash"}}}}))
				raw := testInlineImageContent()
				update := IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, BlockedResultCategories: map[string]bool{"Bash": blocked}}
				if linked {
					update.SubagentLinks = []ToolCallSubagentLink{{ToolUseID: "call", HasResult: true, ResultContent: raw, ResultContentLen: len(raw)}}
				} else {
					update.ToolCallResultUpdates = []ToolCallResultUpdate{{ToolUseID: "call", Events: []ToolResultEvent{{Content: raw, Source: "function_call_output"}}}}
				}
				_, err := d.WriteSessionIncremental(t.Context(), "late", nil, update)
				require.NoError(t, err)
				stored, err := d.GetAllMessages(t.Context(), "late")
				require.NoError(t, err)
				call := stored[0].ToolCalls[0]
				if blocked {
					assert.Empty(t, call.ResultContent)
					assert.Equal(t, len(raw), call.ResultContentLength)
					entries, err := os.ReadDir(d.AssetsDir())
					require.NoError(t, err)
					assert.Empty(t, entries)
				} else {
					assertOffloadedImage(t, call.ResultContent, d.AssetsDir())
					assert.Equal(t, len(call.ResultContent), call.ResultContentLength)
				}
				before, err := d.GetSessionFull(t.Context(), "late")
				require.NoError(t, err)
				_, err = d.WriteSessionIncremental(t.Context(), "late", nil, update)
				require.NoError(t, err)
				after, err := d.GetSessionFull(t.Context(), "late")
				require.NoError(t, err)
				assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision)
			})
		}
	}
}

func TestToolResultImagesResyncRoute(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		t.Run(strconv.FormatBool(failed), func(t *testing.T) {
			d := testDB(t)
			dir := t.TempDir()
			if failed {
				dir = filepath.Join(dir, "file")
				require.NoError(t, os.WriteFile(dir, []byte("occupied"), 0o600))
			}
			d.SetAssetsDir(dir)
			for _, id := range []string{"copied", "untouched"} {
				insertSession(t, d, id, "project")
				require.NoError(t, d.InsertMessages(t.Context(), []Message{testImageMessage(id)}))
			}
			d.SetToolResultImages(config.ToolResultImagesOffload)
			require.NoError(t, d.ProjectToolImagesForSessions(t.Context(), []string{"copied"}))
			for _, id := range []string{"copied", "untouched"} {
				messages, err := d.GetAllMessages(t.Context(), id)
				require.NoError(t, err)
				if id == "copied" && !failed {
					assertOffloadedImage(t, messages[0].ToolCalls[0].ResultContent, dir)
				} else {
					assert.Equal(t, testInlineImageContent(), messages[0].ToolCalls[0].ResultContent)
				}
			}
		})
	}
}

func TestToolResultImagesOffloadOmittedArchives(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetToolResultImages(config.ToolResultImagesOffload)
			d.SetAssetsDir(t.TempDir())
			d.SetArchiveContent(policy)
			insertSession(t, d, "omitted", "project")
			message := testImageMessage("omitted")
			message.ToolCalls[0].ResultEvents = nil
			require.NoError(t, d.InsertMessages(t.Context(), []Message{message}))
			_, err := d.WriteSessionIncremental(t.Context(), "omitted", nil, IncrementalSessionUpdate{SubagentLinks: []ToolCallSubagentLink{{ToolUseID: "call-1", HasResult: true, ResultContent: testInlineImageContent()}}, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "call-1", Events: []ToolResultEvent{{Content: testInlineImageContent()}}}}})
			require.NoError(t, err)
			require.NoError(t, d.ProjectToolImagesForSessions(t.Context(), []string{"omitted"}))
			entries, err := os.ReadDir(d.AssetsDir())
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestToolResultImagesOffloadPublishesBeforeInsert(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	insertSession(t, d, "ordered", "project")
	conn, err := d.getWriter().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		return driverConn.(*sqlite3.SQLiteConn).RegisterFunc("asset_published", func(content string) bool {
			const object = "ae4b3280e56e2faf83f414a6e3dabe9d5fbe18976544c05fed121accb85b53fc.png"
			body, err := os.ReadFile(filepath.Join(d.AssetsDir(), object))
			return err == nil && string(body) == "\x00\x01\x02" && strings.Contains(content, "asset://"+object)
		}, false)
	}))
	require.NoError(t, conn.Close())
	_, err = d.getWriter().Exec(t.Context(), `CREATE TEMP TRIGGER require_asset BEFORE INSERT ON tool_result_events WHEN NOT asset_published(NEW.content) BEGIN SELECT RAISE(ABORT, 'asset missing before insert'); END`)
	require.NoError(t, err)
	require.NoError(t, d.InsertMessages(t.Context(), []Message{testImageMessage("ordered")}))
	var count int
	require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT COUNT(*) FROM tool_result_events WHERE session_id = 'ordered'").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestOffloadLinkedSummaryKeepsReferenceWithOlderInlineEvent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "older", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{testImageMessage("older")}))
	d.SetToolResultImages(config.ToolResultImagesOffload)
	d.SetAssetsDir(t.TempDir())
	_, err := d.WriteSessionIncremental(t.Context(), "older", nil, IncrementalSessionUpdate{SubagentLinks: []ToolCallSubagentLink{{ToolUseID: "call-1", HasResult: true, ResultContent: testInlineImageContent()}}})
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), "older")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	assertOffloadedImage(t, call.ResultContent, d.AssetsDir())
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, testInlineImageContent(), call.ResultEvents[0].Content)
	assert.Equal(t, len(call.ResultContent), call.ResultContentLength)
}

func TestOffloadOmittedLateResultDoesNotPublishOlderImages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "retained", "project")
	message := testImageMessage("retained")
	PrepareToolResultEvent(&message.ToolCalls[0].ResultEvents[0])
	require.NoError(t, d.InsertMessages(t.Context(), []Message{message}))
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err := d.WriteSessionIncremental(t.Context(), "retained", nil, IncrementalSessionUpdate{ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "call-1", Events: []ToolResultEvent{{Content: "later result", Source: "function_call_output"}}}}})
	require.NoError(t, err)
	objects, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	assert.Empty(t, objects)
}

func TestToolImageDelimiterVariantsRemovePayload(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"image-url", "imageurl", "IMAGE_URL"} {
		t.Run(field, func(t *testing.T) {
			content := `[{"type":"input_image","` + field + `":"data:image/png;base64,AAEC"}]`
			stripped, stats := StripToolResultImages(content)
			assert.Equal(t, int64(1), stats.Payloads)
			assert.NotContains(t, stripped, "base64")
			migrated, err := migrateToolResultImages(content, fakePut)
			require.NoError(t, err)
			assert.Contains(t, migrated, "asset://fake.png")
			assert.NotContains(t, migrated, "base64")
		})
	}
	content := `[{"type":"agentsview_image","image-ref":"asset://abc.png","media_type":"image/png","byte_size":3}]`
	stripped, stats := DowngradeOffloadedToolResultImages(content)
	assert.Equal(t, int64(1), stats.Payloads)
	assert.NotContains(t, stripped, "asset://")
}

func TestRetainedToolResultImages(t *testing.T) {
	t.Parallel()
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	inline := `[{"type":"input_image","image_url":"data:image/png;base64,YWJj"}]`
	offloaded := `[{"type":"agentsview_image","version":1,"image_ref":"asset://` + digest + `.png","media_type":"image/png","byte_size":3}]`
	images := RetainedToolResultImages("agent-a:\n" + inline + "\n\nagent-b:\n" + offloaded)
	require.Len(t, images, 2)
	for i, image := range images {
		assert.Equal(t, i, image.Index)
		assert.Equal(t, digest, image.SHA256)
		require.NotNil(t, image.Size)
		assert.Equal(t, int64(3), *image.Size)
		assert.Equal(t, "image/png", image.MediaType)
	}
	for _, content := range []string{
		strings.Replace(offloaded, `"version":1`, `"version":2`, 1),
		strings.Replace(offloaded, `"version":1`, `"version":0`, 1),
		`[{"type":"agentsview_image","version":2,"media_type":"image/png","byte_size":3}]`,
		`[{"type":"input_image","image_url":"data:text/plain;base64,YWJj"}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,!!"}]`,
		`[{"type":"agentsview_image","image_ref":"asset://bad.png","media_type":"image/png","byte_size":3}]`,
		`[{`,
	} {
		assert.Empty(t, RetainedToolResultImages(content))
	}
}

func TestMarkdownAssetImages(t *testing.T) {
	t.Parallel()
	const ref = "asset://ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad.png"
	images := MarkdownAssetImages("![pasted](" + ref + ") [link](" + ref + ") ![remote](https://example.com/image.png) `![code](" + ref + ")`")
	require.Len(t, images, 1)
	assert.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", images[0].SHA256)
	assert.Nil(t, images[0].Size)
	assert.Equal(t, "image/png", images[0].MediaType)
	inline := MarkdownAssetImages("![chart](data:image/png;base64,YWJj)")
	require.Len(t, inline, 1)
	assert.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", inline[0].SHA256)
}

func TestRetainedToolResultFilesProducerFixture(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../parser/testdata/opencode_v2/tool_files.json")
	require.NoError(t, err)
	var fixture struct {
		Content []struct {
			ID    string `json:"id"`
			State struct {
				Content json.RawMessage `json:"content"`
			} `json:"state"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	var content json.RawMessage
	for _, tool := range fixture.Content {
		if tool.ID == "call_files" {
			content = tool.State.Content
		}
	}
	require.NotEmpty(t, content)
	files := RetainedToolResultImages(string(content))
	require.Len(t, files, 2)
	assert.Equal(t, "application/pdf", files[0].MediaType)
	assert.Equal(t, new(int64(327)), files[0].Size)
	assert.Equal(t, "text/plain", files[1].MediaType)
	assert.Equal(t, new(int64(6)), files[1].Size)
	assert.Equal(t, "b6a98d9ce9a2d9149288fa3df42d377c3e42737afdcdaf714e33c0a100b51060", files[1].SHA256)
}

func TestProjectSessionPushImagesAssetFailures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ref, _, err := assets.Put(dir, "image/png", []byte{0, 1, 2})
	require.NoError(t, err)
	content := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":3}]`, ref)
	message := Message{ToolCalls: []ToolCall{{ResultContent: content, ResultEvents: []ToolResultEvent{{Content: "worker:\n" + content}}}}}
	_, err = ProjectSessionPushImages(t.Context(), []Message{message}, dir, 2000)
	require.ErrorIs(t, err, ErrImageTooLarge, "each occurrence consumes the shared budget")
	_, err = ProjectSessionPushImages(t.Context(), []Message{message}, t.TempDir(), 1<<20)
	require.Error(t, err)
	path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
	require.NoError(t, os.WriteFile(path, []byte{2, 1, 0}, 0o600))
	_, err = ProjectSessionPushImages(t.Context(), []Message{message}, dir, 1<<20)
	require.ErrorContains(t, err, "digest mismatch")
}

func TestProjectSessionPushImagesDeduplicatedSummaryLength(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ref, _, err := assets.Put(dir, "image/png", []byte{0, 1, 2})
	require.NoError(t, err)
	placeholder := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":3}]`, ref)
	message := Message{ToolCalls: []ToolCall{{
		ResultContentLength: len(placeholder),
		ResultEvents:        []ToolResultEvent{{Content: placeholder, ContentLength: len(placeholder)}},
	}}}
	out, err := ProjectSessionPushImages(t.Context(), []Message{message}, dir, 1<<20)
	require.NoError(t, err)
	call := out[0].ToolCalls[0]
	assert.Empty(t, call.ResultContent)
	assert.Contains(t, call.ResultEvents[0].Content, "data:image/png;base64,AAEC")
	assert.Equal(t, len(call.ResultEvents[0].Content), call.ResultContentLength,
		"the deduplicated summary length must follow the embedded image")
}

func TestProjectSessionPushImagesFollowsLinksInsideAssets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ref, _, err := assets.Put(dir, "image/png", []byte{0, 1, 2})
	require.NoError(t, err)
	name := strings.TrimPrefix(ref, "asset://")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs"), 0o700))
	require.NoError(t, os.Rename(filepath.Join(dir, name), filepath.Join(dir, "blobs", name)))
	require.NoError(t, os.Symlink(filepath.Join("blobs", name), filepath.Join(dir, name)))
	placeholder := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":3}]`, ref)
	message := Message{ToolCalls: []ToolCall{{ResultContent: placeholder}}}
	out, err := ProjectSessionPushImages(t.Context(), []Message{message}, dir, 1<<20)
	require.NoError(t, err, "a link to a valid file inside the asset directory is readable")
	assert.Contains(t, out[0].ToolCalls[0].ResultContent, "data:image/png;base64,AAEC")

	outside := t.TempDir()
	require.NoError(t, os.Rename(filepath.Join(dir, "blobs", name), filepath.Join(outside, name)))
	require.NoError(t, os.Remove(filepath.Join(dir, name)))
	require.NoError(t, os.Symlink(filepath.Join(outside, name), filepath.Join(dir, name)))
	_, err = ProjectSessionPushImages(t.Context(), []Message{message}, dir, 1<<20)
	require.Error(t, err, "a link leaving the asset directory is refused")
}

func TestProjectSessionPushImagesEvicted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ref, _, err := assets.Put(dir, "image/png", []byte{0, 1, 2})
	require.NoError(t, err)
	_, err = assets.EvictOldest(t.Context(), dir, 1, nil)
	require.NoError(t, err)
	block := fmt.Sprintf(`[{"type":"agentsview_image","version":1,"image_ref":%q,"media_type":"image/png","byte_size":3,"text":"image"}]`, ref)
	message := Message{Role: "user", Content: "question ![image](" + ref + ") end", ToolCalls: []ToolCall{{ResultContent: block}}}
	out, err := ProjectSessionPushImages(t.Context(), []Message{message}, dir, 1<<20)
	require.NoError(t, err)
	assert.Contains(t, out[0].Content, "[image unavailable]")
	assert.Contains(t, out[0].Content, "question")
	assert.Contains(t, out[0].ToolCalls[0].ResultContent, "[image unavailable]")
	assert.NotContains(t, out[0].ToolCalls[0].ResultContent, "image_ref")
}
