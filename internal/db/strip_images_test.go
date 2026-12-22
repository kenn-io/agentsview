package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/secrets"
)

func TestStripToolImagesScope(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "alpha", "alpha")
	insertSession(t, d, "beta", "beta")
	insertSession(t, d, "parent", "alpha", func(s *Session) {
		s.MessageCount = 1
	})
	child := "parent"
	insertSession(t, d, "child", "alpha", func(s *Session) {
		s.ParentSessionID = &child
	})
	sourcePath := t.TempDir() + "\\missing.jsonl"
	sourceMissingAt := "2026-01-01T00:00:00Z"
	insertSession(t, d, "source-missing", "alpha", func(s *Session) {
		s.FilePath = &sourcePath
	})
	_, err := d.getWriter().Exec(t.Context(),
		"UPDATE sessions SET source_missing_at = ? WHERE id = ?",
		sourceMissingAt, "source-missing",
	)
	require.NoError(t, err)
	insertSession(t, d, "trashed", "alpha")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
	insertSession(t, d, "lookalike", "alpha")
	insertMessages(t, d,
		testImageMessage("alpha"),
		testImageMessage("beta"),
		testImageMessage("parent"),
		testImageMessage("child"),
		testImageMessage("source-missing"),
		testImageMessage("trashed"),
		Message{SessionID: "lookalike", Ordinal: 0, Role: "assistant", ToolCalls: []ToolCall{{
			ResultContent: "ordinary input_image text",
			ResultEvents:  []ToolResultEvent{{Content: "ordinary input_image text"}},
		}}},
	)

	report, err := d.PreviewStripToolImages(t.Context(), StripImagesFilter{Project: "alpha"})
	require.NoError(t, err)
	assert.Equal(t, 5, report.Sessions)
	assert.Equal(t, 5, report.Changed)
	assert.Len(t, report.Projects, 1)
	assert.Equal(t, "alpha", report.Projects[0].Project)

	report, err = d.StripToolImages(t.Context(), StripImagesFilter{Project: "alpha"})
	require.NoError(t, err)
	assert.Equal(t, 5, report.Changed)

	alpha, err := d.GetAllMessages(t.Context(), "alpha")
	require.NoError(t, err)
	assert.NotContains(t, alpha[0].ToolCalls[0].ResultContent, "input_image")
	beta, err := d.GetAllMessages(t.Context(), "beta")
	require.NoError(t, err)
	assert.Contains(t, beta[0].ToolCalls[0].ResultContent, "input_image")
	for _, id := range []string{"source-missing", "trashed"} {
		messages, err := d.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		assert.NotContains(t, messages[0].ToolCalls[0].ResultContent, "input_image", id)
	}
	sourceSession, err := d.GetSessionFull(t.Context(), "source-missing")
	require.NoError(t, err)
	require.NotNil(t, sourceSession)
	assert.NotNil(t, sourceSession.SourceMissingAt)
	trashSession, err := d.GetSessionFull(t.Context(), "trashed")
	require.NoError(t, err)
	require.NotNil(t, trashSession)
	assert.NotNil(t, trashSession.DeletedAt)
}

func TestStripToolImagesBeforeUsesSessionTimestampFallbacks(t *testing.T) {
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesKeep)

	const boundary = "2026-02-01"
	tests := []struct {
		id       string
		ended    string
		started  string
		created  string
		selected bool
	}{
		{id: "old-ended", ended: "2026-01-15T00:00:00Z", started: "2026-02-15T00:00:00Z", created: "2026-02-15T00:00:00Z", selected: true},
		{id: "new-ended", ended: "2026-02-15T00:00:00Z", started: "2026-01-15T00:00:00Z", created: "2026-01-15T00:00:00Z"},
		{id: "old-started", ended: "", started: "2026-01-15T00:00:00Z", created: "2026-02-15T00:00:00Z", selected: true},
		{id: "new-started", ended: "", started: "2026-02-15T00:00:00Z", created: "2026-01-15T00:00:00Z"},
		{id: "old-created", ended: "", started: "", created: "2026-01-15T00:00:00Z", selected: true},
		{id: "new-created", ended: "", started: "", created: "2026-02-15T00:00:00Z"},
	}
	for _, tt := range tests {
		insertSession(t, d, tt.id, "project", func(s *Session) {
			s.EndedAt = new(tt.ended)
			s.StartedAt = new(tt.started)
		})
		_, err := d.getWriter().Exec(t.Context(),
			"UPDATE sessions SET created_at = ? WHERE id = ?",
			tt.created, tt.id,
		)
		require.NoError(t, err)
	}
	messages := make([]Message, 0, len(tests))
	for _, tt := range tests {
		messages = append(messages, testImageMessage(tt.id))
	}
	insertMessages(t, d, messages...)

	preview, err := d.PreviewStripToolImages(
		t.Context(), StripImagesFilter{Before: boundary},
	)
	require.NoError(t, err)
	assert.Equal(t, 3, preview.Sessions)
	assert.Equal(t, 3, preview.Changed)

	report, err := d.StripToolImages(
		t.Context(), StripImagesFilter{Before: boundary},
	)
	require.NoError(t, err)
	assert.Equal(t, 3, report.Sessions)
	assert.Equal(t, 3, report.Changed)

	for _, tt := range tests {
		got, err := d.GetAllMessages(t.Context(), tt.id)
		require.NoError(t, err)
		require.Len(t, got, 1)
		if tt.selected {
			assert.NotContains(t, got[0].ToolCalls[0].ResultContent, "input_image", tt.id)
		} else {
			assert.Contains(t, got[0].ToolCalls[0].ResultContent, "input_image", tt.id)
		}
	}
}

func TestStripToolImagesRejectsInvalidBefore(t *testing.T) {
	d := testDB(t)
	_, err := d.PreviewStripToolImages(
		t.Context(), StripImagesFilter{Before: "2026-02-30"},
	)
	require.EqualError(t, err,
		`invalid --before date "2026-02-30", expected YYYY-MM-DD`,
	)
}

func TestStripToolImagesUpdatesDeduplicatedCallLength(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "deduped", "project")
	insertMessages(t, d, testTimedImageMessage("deduped"))

	var storedCall string
	var beforeLength int
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT COALESCE(result_content, ''), result_content_length
		FROM tool_calls WHERE session_id = ?`, "deduped").Scan(
		&storedCall, &beforeLength,
	))
	assert.Empty(t, storedCall)
	assert.Positive(t, beforeLength)

	_, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)

	var callContent, eventContent string
	var callLength, eventLength int
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT COALESCE(tc.result_content, ''), tc.result_content_length,
		       ev.content, ev.content_length
		FROM tool_calls tc
		JOIN tool_result_events ev
		  ON ev.session_id = tc.session_id
		 AND ev.tool_call_message_ordinal = 0
		 AND ev.call_index = tc.call_index
		WHERE tc.session_id = ? AND COALESCE(ev.content, '') <> ''`, "deduped").Scan(
		&callContent, &callLength, &eventContent, &eventLength,
	))
	assert.Empty(t, callContent)
	assert.Equal(t, len(eventContent), callLength)
	assert.Equal(t, len(eventContent), eventLength)
}

func TestStripToolImagesPublication(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "publish", "project")
	d.SetToolResultImages(config.ToolResultImagesKeep)
	insertMessages(t, d, testImageMessage("publish"))
	preview, err := d.PreviewStripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), preview.Payloads)

	var before string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "publish",
	).Scan(&before))
	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Changed)
	assert.Equal(t, preview.Payloads, report.Payloads)
	assert.Equal(t, preview.StoredBytes, report.StoredBytes)
	assert.Equal(t, preview.DecodedBytes, report.DecodedBytes)

	var after string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "publish",
	).Scan(&after))
	assert.NotEqual(t, before, after)

	report, err = d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Equal(t, 0, report.Changed)
	var repeat string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "publish",
	).Scan(&repeat))
	assert.Equal(t, after, repeat)
}

func TestStripToolImagesProjectsOrphanedStoredEvents(t *testing.T) {
	d := testDB(t)
	seedArtifactOrigin(t, d)
	insertSession(t, d, "event-only", "project")
	content := `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
	_, err := d.getWriter().Exec(t.Context(), `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, agent_id, subagent_session_id,
			 source, status, content, content_length, timestamp, event_index)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"event-only", 7, 2, "toolu-event", "agent-1", "child-1",
		"subagent_notification", "completed", content, len(content),
		"2026-01-01T00:00:00Z", 4,
	)
	require.NoError(t, err)
	clearArtifactExportQueue(t, d)
	_, err = d.getWriter().Exec(t.Context(), `
		UPDATE sessions SET
			last_write_incremental = 1,
			is_automated = 1,
			quality_signal_version = 7,
			secret_leak_count = 2,
			secrets_rules_version = 'rules'
		WHERE id = ?`, "event-only")
	require.NoError(t, err)
	var beforeRevision string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "event-only",
	).Scan(&beforeRevision))

	preview, err := d.PreviewStripToolImages(
		t.Context(), StripImagesFilter{},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, preview.Sessions)
	assert.Equal(t, 1, preview.Changed)

	report, err := d.StripToolImages(
		t.Context(), StripImagesFilter{},
	)
	require.NoError(t, err)
	assert.Equal(t, preview.Changed, report.Changed)
	assert.Equal(t, preview.Payloads, report.Payloads)
	assert.Equal(t, preview.StoredBytes, report.StoredBytes)
	assert.Equal(t, preview.DecodedBytes, report.DecodedBytes)
	assert.Equal(t, 1, report.Changed)

	var stored, source, status, toolUseID, agentID, childID, timestamp string
	var contentLength, eventIndex int
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT content, content_length, tool_use_id, agent_id,
		       subagent_session_id, source, status, timestamp, event_index
		FROM tool_result_events
		WHERE session_id = ?`, "event-only").Scan(
		&stored, &contentLength, &toolUseID, &agentID, &childID,
		&source, &status, &timestamp, &eventIndex,
	))
	assert.Contains(t, stored, `"text":"before"`)
	assert.Contains(t, stored, `"agentsview_image"`)
	assert.Contains(t, stored, `"text":"after"`)
	assert.Equal(t, len(stored), contentLength)
	assert.Equal(t, "toolu-event", toolUseID)
	assert.Equal(t, "agent-1", agentID)
	assert.Equal(t, "child-1", childID)
	assert.Equal(t, "subagent_notification", source)
	assert.Equal(t, "completed", status)
	assert.Equal(t, "2026-01-01T00:00:00Z", timestamp)
	assert.Equal(t, 4, eventIndex)

	var (
		afterRevision                                                      string
		lastWriteIncremental, isAutomated, qualityVersion, secretLeakCount int
	)
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT transcript_revision, last_write_incremental,
		       is_automated, quality_signal_version, secret_leak_count
		FROM sessions WHERE id = ?`, "event-only").Scan(
		&afterRevision, &lastWriteIncremental, &isAutomated,
		&qualityVersion, &secretLeakCount,
	))
	assert.NotEqual(t, beforeRevision, afterRevision)
	assert.Zero(t, lastWriteIncremental)
	assert.Zero(t, isAutomated)
	assert.Zero(t, qualityVersion)
	assert.Zero(t, secretLeakCount)
	var pending int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT pending FROM artifact_export_queue WHERE session_id = ?", "event-only",
	).Scan(&pending))
	assert.Equal(t, 1, pending)
}

func TestStripToolImagesRollsBackWhenEventUpdateFails(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "committed", "earlier-project")
	insertMessages(t, d, testImageMessage("committed"))
	insertSession(t, d, "rollback", "project")
	message := testImageMessage("rollback")
	message.ToolCalls[0].ResultContent = `[{"type":"text","text":"summary"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	insertMessages(t, d, message)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			CREATE TRIGGER fail_strip_event_update
			AFTER UPDATE OF content ON tool_result_events
			WHEN OLD.session_id = 'rollback'
			BEGIN
				SELECT RAISE(FAIL, 'forced strip event update failure');
			END`)
		return err
	}))

	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.Error(t, err)
	require.ErrorContains(t, err, "updating orphaned tool result event")
	assert.Equal(t, StripImagesReport{
		Sessions: 1, Changed: 1, Payloads: 1, StoredBytes: 26, DecodedBytes: 3,
		Projects: []StripImagesProjectReport{{
			Project: "earlier-project", Sessions: 1, Changed: 1,
			Payloads: 1, StoredBytes: 26, DecodedBytes: 3,
		}},
	}, report)
	var committedContent string
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT content FROM tool_result_events WHERE session_id = 'committed'`,
	).Scan(&committedContent))
	assert.Contains(t, committedContent, "agentsview_image")
	assert.NotContains(t, committedContent, "input_image")

	var storedCall, storedEvent string
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT result_content
		FROM tool_calls
		WHERE session_id = ?`, "rollback").Scan(&storedCall))
	require.NoError(t, d.getReader().QueryRow(t.Context(), `
		SELECT content
		FROM tool_result_events
		WHERE session_id = ?`, "rollback").Scan(&storedEvent))
	assert.Contains(t, storedCall, "input_image")
	assert.Contains(t, storedEvent, "input_image")
}

func TestStripToolImagesCopiedSessionsOnly(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	for _, id := range []string{"orphan", "trashed", "fresh", "excluded"} {
		insertSession(t, source, id, "project")
		message := testImageMessage(id)
		if id == "orphan" || id == "trashed" {
			message = testTimedImageMessage(id)
		}
		insertMessages(t, source, message)
	}
	require.NoError(t, source.SoftDeleteSession(ctx, "trashed"))
	sourcePath := source.Path()
	require.NoError(t, source.Close())

	destination := testDB(t)
	trashedIDs, err := destination.CopyTrashedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	insertSession(t, destination, "fresh", "project")
	insertMessages(t, destination, testImageMessage("fresh"))
	orphanIDs, err := destination.CopyOrphanedDataFromExcluding(t.Context(), sourcePath, []string{"excluded"})
	require.NoError(t, err)
	assert.Equal(t, []string{"trashed"}, trashedIDs)
	assert.Equal(t, []string{"orphan"}, orphanIDs)
	require.NoError(t, destination.StripToolImagesForSessions(ctx, nil))
	require.NoError(t, destination.StripToolImagesForSessions(ctx, append(trashedIDs, orphanIDs...)))

	for _, id := range []string{"orphan", "trashed", "fresh"} {
		messages, err := destination.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		require.Len(t, messages[0].ToolCalls, 1)
		if id == "fresh" {
			assert.Contains(t, messages[0].ToolCalls[0].ResultContent, "input_image")
		} else {
			assert.Contains(t, messages[0].ToolCalls[0].ResultContent, "agentsview_image")
			var callLength, eventLength int
			require.NoError(t, destination.getReader().QueryRow(ctx, `
				SELECT tc.result_content_length, ev.content_length
				FROM tool_calls tc JOIN tool_result_events ev
				  ON ev.session_id = tc.session_id
				 AND ev.tool_call_message_ordinal = 0
				 AND ev.call_index = tc.call_index
				WHERE tc.session_id = ? AND COALESCE(ev.content, '') <> ''`, id,
			).Scan(&callLength, &eventLength))
			assert.Equal(t, eventLength, callLength)
		}
	}
	excluded, err := destination.GetSessionFull(ctx, "excluded")
	require.NoError(t, err)
	assert.Nil(t, excluded)
}

func TestStripToolImagesRefreshesSecretFindings(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "secrets", "project")
	key := "AKIA" + "7QHWN2DKR4FYPLJA"
	message := testImageMessage("secrets")
	message.Content = "message key: " + key
	content := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"` + key + `"}]`
	message.ToolCalls[0].ResultContent = content
	message.ToolCalls[0].ResultEvents[0].Content = content
	insertMessages(t, d, message)
	// Seed the existing event finding at its pre-strip offset. The rescan must
	// relocate it after the larger placeholder and retain the message finding.
	require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "secrets", []SecretFinding{
		{RuleName: "aws-access-key", Confidence: "definite", LocationKind: "message", MatchStart: len("message key: "), MatchEnd: len(message.Content)},
		{RuleName: "aws-access-key", Confidence: "definite", LocationKind: "tool_result_event", CallIndex: new(0), EventIndex: new(0), MatchStart: strings.Index(content, key), MatchEnd: strings.Index(content, key) + len(key)},
	}, 2, secrets.RulesVersion()))
	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	require.Equal(t, 1, report.Changed)
	findings, err := d.SessionSecretFindings(t.Context(), "secrets")
	require.NoError(t, err)
	require.Len(t, findings, 2)
	locations := []string{}
	for _, finding := range findings {
		locations = append(locations, finding.LocationKind)
		source, ok, err := d.SecretFindingSource(t.Context(), finding)
		require.NoError(t, err)
		require.True(t, ok)
		require.LessOrEqual(t, finding.MatchEnd, len(source))
		assert.Equal(t, key, source[finding.MatchStart:finding.MatchEnd])
		assert.Equal(t, secrets.RulesVersion(), finding.RulesVersion)
	}
	assert.ElementsMatch(t, []string{"message", "tool_result_event"}, locations)
	session, err := d.GetSessionFull(t.Context(), "secrets")
	require.NoError(t, err)
	assert.Equal(t, 2, session.SecretLeakCount)
	assert.Equal(t, secrets.RulesVersion(), session.SecretsRulesVersion)
	report, err = d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Zero(t, report.Changed)
	after, err := d.SessionSecretFindings(t.Context(), "secrets")
	require.NoError(t, err)
	assert.Equal(t, findings, after)
}

func TestStripToolImagesRescansStoredEventCoordinates(t *testing.T) {
	for _, orphan := range []bool{false, true} {
		name := "attached"
		if orphan {
			name = "orphan"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "coordinates", "project")
			message := testImageMessage("coordinates")
			key := "AKIA" + "7QHWN2DKR4FYPLJA"
			content := message.ToolCalls[0].ResultEvents[0].Content
			content = strings.TrimSuffix(content, "]") + `,{"type":"text","text":"` + key + `"}]`
			message.ToolCalls[0].ResultContent = content
			message.ToolCalls[0].ResultEvents[0].Content = content
			insertMessages(t, d, message)
			// Copied archives keep stored event IDs, including rows with no call.
			_, err := d.getWriter().Exec(t.Context(), "UPDATE tool_result_events SET event_index = 4 WHERE session_id = ?", "coordinates")
			require.NoError(t, err)
			if orphan {
				_, err = d.getWriter().Exec(t.Context(), "DELETE FROM tool_calls WHERE session_id = ?", "coordinates")
				require.NoError(t, err)
			}
			report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
			require.NoError(t, err)
			require.Equal(t, 1, report.Changed)
			findings, err := d.SessionSecretFindings(t.Context(), "coordinates")
			require.NoError(t, err)
			require.Len(t, findings, 1)
			finding := findings[0]
			require.NotNil(t, finding.EventIndex)
			assert.Equal(t, 4, *finding.EventIndex)
			assert.Equal(t, "tool_result_event", finding.LocationKind)
			var stored string
			require.NoError(t, d.getReader().QueryRow(t.Context(),
				"SELECT content FROM tool_result_events WHERE session_id = ? AND event_index = ?",
				finding.SessionID, *finding.EventIndex).Scan(&stored))
			assert.Equal(t, key, stored[finding.MatchStart:finding.MatchEnd])
			if !orphan {
				source, ok, err := d.SecretFindingSource(t.Context(), finding)
				require.NoError(t, err)
				require.True(t, ok)
				assert.Equal(t, stored, source)
			}
		})
	}
}

// TestStripToolResultImagesGolden covers placeholders, unsupported headers,
// mixed blocks, and summaries with anonymous sections.
func TestStripToolResultImagesGolden(t *testing.T) {
	inputs := []string{
		// 1. Simple PNG inline.
		`[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
		// 2. WebP with charset parameter — parseInlineImageHeader requires exactly
		// two semicolon-delimited parts before the comma, so this passes through.
		`[{"type":"input_image","image_url":"data:image/webp;charset=utf-8;base64,AAEC"}]`,
		// 3. Already-stripped placeholder (no-op for strip).
		`[{"type":"agentsview_image","version":1,"text":"[Image: image/png, 3 bytes]","media_type":"image/png","byte_size":3,"sha256":""}]`,
		// 4. Mixed array with non-image blocks.
		`[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`,
		// 5. Labeled summary with anonymous trailing section.
		"agent-a:\n[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AAEC\"}]\n\n[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AAEC\"}]",
		// 6. Plain text with no images.
		`plain text, no images`,
	}
	want := []string{
		// 1. PNG stripped to placeholder.
		`[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`,
		// 2. WebP with charset passes through unchanged (3-part header rejected).
		`[{"type":"input_image","image_url":"data:image/webp;charset=utf-8;base64,AAEC"}]`,
		// 3. Already-stripped placeholder passes through unchanged.
		`[{"type":"agentsview_image","version":1,"text":"[Image: image/png, 3 bytes]","media_type":"image/png","byte_size":3,"sha256":""}]`,
		// 4. Mixed array: image stripped, text blocks pass through.
		`[{"type":"text","text":"before"},{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1},{"type":"text","text":"after"}]`,
		// 5. Both labeled sections stripped.
		"agent-a:\n[{\"byte_size\":3,\"media_type\":\"image/png\",\"sha256\":\"\",\"text\":\"[Image: image/png, 3 bytes]\",\"type\":\"agentsview_image\",\"version\":1}]\n\n[{\"byte_size\":3,\"media_type\":\"image/png\",\"sha256\":\"\",\"text\":\"[Image: image/png, 3 bytes]\",\"type\":\"agentsview_image\",\"version\":1}]",
		// 6. Plain text passes through unchanged.
		`plain text, no images`,
	}

	for i, input := range inputs {
		got, _ := StripToolResultImages(input)
		assert.Equal(t, want[i], got, "input %d", i+1)
	}
}

// TestStripPublicationSequence verifies that stripping changes stored content
// and its revision once, while a second strip is a no-op.
func TestStripPublicationSequence(t *testing.T) {
	d := testDB(t)
	seedArtifactOrigin(t, d)
	insertSession(t, d, "pub-unchanged", "project")
	insertMessages(t, d, testImageMessage("pub-unchanged"))
	tx, err := d.getWriter().Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, ensureToolCallAgentStateTx(t.Context(), tx, "pub-unchanged", ToolCallPosition{}))
	require.NoError(t, tx.Commit())
	clearArtifactExportQueue(t, d)

	var before string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "pub-unchanged",
	).Scan(&before))

	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Changed)
	assert.Equal(t, int64(1), report.Payloads)

	var after string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "pub-unchanged",
	).Scan(&after))
	assert.NotEqual(t, before, after)

	// testImageMessage seeds the mixed-array format: text+image+text.
	const wantStripped = `[{"type":"text","text":"before"},{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1},{"type":"text","text":"after"}]`
	var eventContent string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT content FROM tool_result_events WHERE session_id = ?", "pub-unchanged",
	).Scan(&eventContent))
	assert.Equal(t, wantStripped, eventContent, "post-strip content preserves text around the placeholder")
	var stateRows int
	require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT count(*) FROM tool_call_occurrence_agent_state WHERE session_id='pub-unchanged'").Scan(&stateRows))
	assert.Zero(t, stateRows)
	tx, err = d.getWriter().Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, ensureToolCallAgentStateTx(t.Context(), tx, "pub-unchanged", ToolCallPosition{}))
	require.NoError(t, tx.Commit())

	// Second strip: no change, revision stays.
	report2, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Zero(t, report2.Changed)

	var after2 string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT transcript_revision FROM sessions WHERE id = ?", "pub-unchanged",
	).Scan(&after2))
	assert.Equal(t, after, after2)
}

func TestStripPromptImagesAndUnusedAssets(t *testing.T) {
	d := testDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	name := func(c string) string { return strings.Repeat(c, 64) + ".png" }
	for _, n := range []string{name("a"), name("b"), name("c"), name("d"), name("e"), "other.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), []byte("image"), 0o600))
	}
	insertSession(t, d, "selected", "alpha")
	insertSession(t, d, "other", "beta")
	image := func(n string) string { return "![image](asset://" + n + ")" }
	content := image(name("a")) + "\n![image](data:image/png;base64,YWJj)\n" + image(name("b")) + "\n\nhello\n\n" + image(name("c"))
	insertMessages(t, d, Message{SessionID: "selected", Role: "user", Content: content}, Message{SessionID: "other", Role: "user", Content: image(name("b"))}, Message{SessionID: "other", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ResultContent: "screenshot " + image(name("e"))}}})
	preview, err := d.PreviewStripToolImages(t.Context(), StripImagesFilter{Project: "alpha"})
	require.NoError(t, err)
	require.EqualValues(t, 3, preview.Payloads)
	assert.FileExists(t, filepath.Join(dir, name("d")))
	migrate, err := d.PreviewMigrateToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.Zero(t, migrate.Payloads)
	report, err := d.StripToolImages(t.Context(), StripImagesFilter{Project: "alpha"})
	require.NoError(t, err)
	assert.EqualValues(t, 3, report.Payloads)
	messages, err := d.GetAllMessages(t.Context(), "selected")
	require.NoError(t, err)
	want := "[image unavailable]\n[image unavailable]\n[image unavailable]\n\nhello\n\n" + image(name("c"))
	require.Equal(t, want, messages[0].Content)
	assert.Equal(t, len(want), messages[0].ContentLength)
	assert.NoFileExists(t, filepath.Join(dir, name("a")))
	assert.NoFileExists(t, filepath.Join(dir, name("d")))
	for _, n := range []string{name("b"), name("c"), name("e"), "other.txt"} {
		assert.FileExists(t, filepath.Join(dir, n))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name("d")), nil, 0o600))
	report, err = d.StripToolImages(t.Context(), StripImagesFilter{Project: "alpha"})
	require.NoError(t, err)
	assert.Zero(t, report.Sessions)
	assert.NoFileExists(t, filepath.Join(dir, name("d")))
	d.SetAssetsDir(filepath.Join(dir, "missing"))
	_, err = d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
}

func TestStripCopiedPromptImagesWithoutToolContent(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "copied", "alpha")
	content := "![image](asset://" + strings.Repeat("a", 64) + ".png)\n\nhello"
	insertMessages(t, d, Message{SessionID: "copied", Role: "user", Content: content})
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	require.NoError(t, d.ProjectToolImagesForSessions(t.Context(), []string{"copied"}))
	messages, err := d.GetAllMessages(t.Context(), "copied")
	require.NoError(t, err)
	require.Equal(t, "[image unavailable]\n\nhello", messages[0].Content)
}

func TestStripPromptImageRefreshesConversationExport(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "export", "project")
	insertMessages(t, d, Message{SessionID: "export", Role: "user", Content: "![image](data:image/png;base64,YWJj)\n\nhello"})
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	_, err = d.StripToolImages(ctx, StripImagesFilter{})
	require.NoError(t, err)
	delta, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	var messages []ConversationChange
	for _, change := range delta.Changes {
		if change.Type == "message" {
			messages = append(messages, change)
		}
	}
	require.Len(t, messages, 1)
	message, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: delta.DatabaseID, SessionID: "export", MessageID: messages[0].MessageID, Revision: messages[0].Revision})
	require.NoError(t, err)
	require.NotNil(t, message.Text)
	assert.Equal(t, "[image unavailable]\n\nhello", *message.Text)
}

func TestStripMidMessagePromptImage(t *testing.T) {
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesKeep)
	insertSession(t, d, "mid", "project")
	uri := "data:image/png;base64,aGVsbG8="
	content := "![image](" + uri + ")\n\nSee this:\n```md\n![image](" + uri + ")\n```\n![image](asset://" + strings.Repeat("a", 64) + ".png)"
	insertMessages(t, d, Message{SessionID: "mid", Role: "user", Content: content, ContentLength: len(content)})
	preview, err := d.PreviewStripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, preview.Payloads)
	_, err = d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), "mid")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "[image unavailable]\n\nSee this:\n```md\n![image]("+uri+")\n```\n![image](asset://"+strings.Repeat("a", 64)+".png)", messages[0].Content)
	assert.Equal(t, len(messages[0].Content), messages[0].ContentLength)
}

func TestStripPromptDialogueImages(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "dialogue", "project")
	insertSession(t, d, "null-dialogue", "project")
	image := "![image](data:image/png;base64,YWJj)"
	dialogue := image + "\n\ndialogue"
	insertMessages(t, d, Message{SessionID: "dialogue", Role: "user", Content: "text", DialogueText: &dialogue}, Message{SessionID: "null-dialogue", Role: "user", Content: image})
	_, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	var got *string
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT dialogue_text FROM messages WHERE session_id = ? AND ordinal = 0`, "dialogue").Scan(&got))
	require.NotNil(t, got)
	assert.Equal(t, "[image unavailable]\n\ndialogue", *got)
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT dialogue_text FROM messages WHERE session_id = ? AND ordinal = 0`, "null-dialogue").Scan(&got))
	assert.Nil(t, got)
}

func TestStripToolImagesScansPatchOncePerCommand(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "patch", "project")
	message := testImageMessage("patch")
	key := "AKIA" + "7QHWN2DKR4FYPLJA"
	for _, path := range []string{"a", "b", "c"} {
		input := `{"input":"patch a and b: ` + key + `"}`
		if path == "c" {
			input = `{"input":"patch c: ` + key + `"}`
		}
		message.ToolCalls = append(message.ToolCalls, ToolCall{
			ToolName: "apply_patch", ToolUseID: "shared", Category: "Edit",
			FilePath: path, InputJSON: input, ResultContent: key,
		})
	}
	insertMessages(t, d, message)
	_, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	findings, err := d.SessionSecretFindings(t.Context(), "patch")
	require.NoError(t, err)
	var indexes []int
	for _, finding := range findings {
		indexes = append(indexes, *finding.CallIndex)
	}
	assert.ElementsMatch(t, []int{1, 1, 3, 3}, indexes)
}
