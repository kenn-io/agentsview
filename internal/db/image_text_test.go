package db_test

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/docbank/document/ocr"
)

func TestImageTextBackfillAndCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "image", "demo")
	content := coretest.TestInlineImageContent()
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	_, err := d.Writer().ExecContext(ctx, `CREATE TRIGGER fail_image_backfill BEFORE INSERT ON image_text_occurrences BEGIN SELECT RAISE(ABORT,'backfill interrupted'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, d.BackfillImageTextOccurrences(ctx), "backfill interrupted")
	_, err = d.Writer().ExecContext(ctx, `DROP TRIGGER fail_image_backfill`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	pending, err := d.PendingImageText(ctx, "test", time.Now(), 20)
	require.NoError(t, err)
	require.Equal(t, []string{db.RetainedToolResultImages(content)[0].SHA256}, pending)
	disabledSource, disabledDest := coretest.Open(t), coretest.Open(t)
	require.NoError(t, disabledDest.CopyImageTextWithOccurrencesFrom(ctx, disabledSource.Path()))
	coretest.InsertSession(t, disabledDest, "new-image", "demo")
	require.NoError(t, disabledDest.InsertMessages(ctx, []db.Message{{SessionID: "new-image", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	pending, err = disabledDest.PendingImageText(ctx, "processor", time.Now(), 20)
	require.NoError(t, err)
	require.Empty(t, pending)
	source := coretest.Open(t)
	require.NoError(t, source.BackfillImageTextOccurrences(ctx))
	dest := coretest.Open(t)
	require.NoError(t, dest.CopyImageTextWithOccurrencesFrom(ctx, source.Path()))
	coretest.InsertSession(t, dest, "new-image", "demo")
	require.NoError(t, dest.InsertMessages(ctx, []db.Message{{SessionID: "new-image", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	pending, err = dest.PendingImageText(ctx, "processor", time.Now(), 20)
	require.NoError(t, err)
	require.Equal(t, []string{db.RetainedToolResultImages(content)[0].SHA256}, pending)
}

func TestImageTextRebuildRollsBackInterruptedScan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source, dest := coretest.Open(t), coretest.Open(t)
	require.NoError(t, source.BackfillImageTextOccurrences(ctx))
	for _, id := range []string{"first", "last"} {
		coretest.InsertSession(t, dest, id, "demo")
		coretest.InsertMessages(t, dest, coretest.TestImageMessage(id))
	}
	_, err := dest.Writer().ExecContext(ctx, `CREATE TRIGGER interrupt_rebuild BEFORE INSERT ON image_text_occurrences
		WHEN NEW.session_id='last' BEGIN SELECT RAISE(ABORT,'rebuild interrupted'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, dest.CopyImageTextWithOccurrencesFrom(ctx, source.Path()), "rebuild interrupted")
	var count int
	require.NoError(t, dest.Reader().QueryRow(ctx, "SELECT count(*) FROM image_text_occurrences").Scan(&count))
	require.Zero(t, count)
}

func insertDistinctImage(t *testing.T, d *db.DB, id string, ordinal int) string {
	t.Helper()
	data := fmt.Appendf(nil, "\x89PNG\r\n\x1a\n%s:%d", id, ordinal)
	content := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"}]`, base64.StdEncoding.EncodeToString(data))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: ordinal, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	return db.RetainedToolResultImages(content)[0].SHA256
}

func TestImageTextBackfillNewestFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	// First import publishes recent sessions before older ones.
	coretest.InsertSession(t, d, "newer", "demo", func(s *db.Session) { s.EndedAt = new("2026-12-01T12:00:00Z") })
	newest := insertDistinctImage(t, d, "newer", 0)
	coretest.InsertSession(t, d, "older", "demo", func(s *db.Session) { s.StartedAt = new("2025-12-01T12:00:00Z") })
	insertDistinctImage(t, d, "older", 0)

	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	pending, err := d.PendingImageText(ctx, "test", time.Now(), 1)
	require.NoError(t, err)
	require.Equal(t, []string{newest}, pending)
}

func TestImageTextBackfillResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	checkImages := func(want ...string) {
		t.Helper()
		rows, err := d.Reader().Query(ctx, "SELECT image_hash FROM image_text_occurrences")
		require.NoError(t, err)
		got, err := db.ScanStrings(rows)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}

	var images []string
	for _, id := range []string{"01", "02", "03", "04", "05"} {
		coretest.InsertSession(t, d, id, "demo")
		images = append(images, insertDistinctImage(t, d, id, 0))
	}
	_, err := d.Writer().ExecContext(ctx, `CREATE TRIGGER fail_image_backfill BEFORE INSERT ON image_text_occurrences
		WHEN NEW.session_id='03' BEGIN SELECT RAISE(ABORT,'backfill interrupted'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, d.BackfillImageTextOccurrences(ctx), "backfill interrupted")
	checkImages(images[:2]...)

	coretest.InsertSession(t, d, "06", "demo")
	images = append(images, insertDistinctImage(t, d, "06", 0), insertDistinctImage(t, d, "02", 1))
	checkImages(images[0], images[1], images[5], images[6])
	_, err = d.Writer().ExecContext(ctx, `DROP TRIGGER fail_image_backfill;
		CREATE TRIGGER reject_rescan BEFORE INSERT ON image_text_occurrences
		WHEN NEW.session_id IN ('01','02') BEGIN SELECT RAISE(ABORT,'rescanned session'); END`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	checkImages(images...)
	var state int
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", db.ImageTextBackfillKey).Scan(&state))
	require.Equal(t, 2, state)
}

func TestCopyImageTextDuringBackfill(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		state  int
		cached bool
	}{
		{"interrupted first scan", -1, false},
		{"before prompt images", 1, true},
		{"interrupted rescan", -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			source, dest := coretest.Open(t), coretest.Open(t)
			_, err := source.Writer().ExecContext(ctx, "INSERT INTO stats(key,value) VALUES (?,?)", db.ImageTextBackfillKey, tc.state)
			require.NoError(t, err)
			msg := coretest.TestImageMessage("image")
			hash := db.RetainedToolResultImages(msg.ToolCalls[0].ResultContent)[0].SHA256
			if tc.cached {
				_, err = source.Writer().ExecContext(ctx, `INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded) VALUES (?, 'test','test','model','revision','saved',1)`, hash)
				require.NoError(t, err)
			}
			coretest.InsertSession(t, dest, "image", "demo")
			coretest.InsertMessages(t, dest, msg)
			require.NoError(t, dest.CopyImageTextWithOccurrencesFrom(ctx, source.Path()))
			if tc.cached {
				rows, err := dest.SessionImageTextRows(ctx, "image")
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "saved", rows[0].Text)
				return
			}
			var state int
			require.ErrorIs(t, dest.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", db.ImageTextBackfillKey).Scan(&state), sql.ErrNoRows)
			require.NoError(t, dest.BackfillImageTextOccurrences(ctx))
			pending, err := dest.PendingImageText(ctx, "test", time.Now(), 20)
			require.NoError(t, err)
			require.Equal(t, []string{hash}, pending)
		})
	}
}

func TestImageTextPendingPrefersUnattempted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d, "image", "demo")
	var hashes []string
	for i := range 3 {
		hashes = append(hashes, insertDistinctImage(t, d, "image", i))
	}
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	pending, err := d.PendingImageText(ctx, identity.Fingerprint, time.Now(), 20)
	require.NoError(t, err)
	require.Equal(t, []string{hashes[2], hashes[1], hashes[0]}, pending)
	slices.Sort(hashes)
	for _, hash := range hashes[:2] {
		require.NoError(t, d.SaveImageText(ctx, hash, identity, "", true))
	}
	_, err = d.Writer().Exec(ctx, `UPDATE image_text_cache SET retry_at=CASE image_hash WHEN ? THEN '2000-01-02T00:00:00Z' ELSE '2000-01-01T00:00:00Z' END`, hashes[0])
	require.NoError(t, err)
	pending, err = d.PendingImageText(ctx, identity.Fingerprint, time.Now(), 20)
	require.NoError(t, err)
	require.Equal(t, []string{hashes[2], hashes[1], hashes[0]}, pending)
}

func TestImageTextMirrorRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d, "image", "demo")
	content := coretest.TestInlineImageContent()
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image", Ordinal: 3, Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{
		{ToolName: "Read", ToolUseID: "call", ResultContent: content},
		{ToolName: "Read", ToolUseID: "call", ResultEvents: []db.ToolResultEvent{{ToolUseID: "call", Source: "tool", Status: "completed", Content: content}}},
	}}}))
	hash := db.RetainedToolResultImages(content)[0].SHA256
	var before struct{ marker, modified string }
	var revision int64
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT sync_marker,COALESCE(local_modified_at,''),transcript_revision FROM sessions WHERE id='image'`).Scan(&before.marker, &before.modified, &revision))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, hash, identity, "", true))
	var marker, modified string
	var afterRevision int64
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT sync_marker FROM sessions WHERE id='image'`).Scan(&marker))
	require.Equal(t, before.marker, marker)
	rows, err := d.SessionImageTextRows(ctx, "image")
	require.NoError(t, err)
	require.Empty(t, rows)

	require.NoError(t, d.SaveImageText(ctx, hash, identity, "invoice 4827", false))
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT sync_marker,COALESCE(local_modified_at,''),transcript_revision FROM sessions WHERE id='image'`).Scan(&marker, &modified, &afterRevision))
	require.Greater(t, marker, before.marker)
	require.Equal(t, before.modified, modified)
	require.Equal(t, revision, afterRevision)
	row := db.ImageTextRow{SessionID: "image", MessageOrdinal: 3, ImageHash: hash, Processor: identity.Fingerprint, Provider: identity.Provider, Model: identity.Model, Revision: identity.Revision, Text: "invoice 4827"}
	event, call := row, row
	event.SourceKind, event.CallIndex = "event", 1
	call.SourceKind = "tool_call"
	rows, err = d.SessionImageTextRows(ctx, "image")
	require.NoError(t, err)
	require.Equal(t, []db.ImageTextRow{event, call}, rows)
	snapshot, err := d.LoadSessionMirrorSnapshot(ctx, "image")
	require.NoError(t, err)
	require.Equal(t, rows, snapshot.ImageText)

	next, err := ocr.NewIdentity("second", "model", "revision")
	require.NoError(t, err)
	pending, err := d.PendingImageText(ctx, next.Fingerprint, time.Now(), 1)
	require.NoError(t, err)
	require.Equal(t, []string{hash}, pending)
	for _, failure := range []bool{true, false} {
		require.NoError(t, d.SaveImageText(ctx, hash, next, "", failure))
		kept, err := d.SessionImageTextRows(ctx, "image")
		require.NoError(t, err)
		require.Equal(t, rows, kept)
	}
	require.NoError(t, d.SaveImageText(ctx, hash, next, "replacement", false))
	replaced, err := d.SessionImageTextRows(ctx, "image")
	require.NoError(t, err)
	require.Len(t, replaced, len(rows))
	for _, row := range replaced {
		require.Equal(t, next.Fingerprint, row.Processor)
		require.Equal(t, "replacement", row.Text)
	}
}

func TestMirrorImageTextDataVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		version int
		hasText bool
		want    int
	}{{169, false, 169}, {169, true, db.ImageTextDataVersion}, {172, true, db.ImageTextDataVersion}, {174, true, 174}, {203, false, 203}, {204, false, 204}, {207, false, 206}} {
		require.Equal(t, tc.want, db.MirrorDataVersion(tc.version, tc.hasText))
	}
}

func TestImageTextBatchFillsStoredResult(t *testing.T) {
	for _, kind := range []string{"tool result", "prompt"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			d := coretest.Open(t)
			require.NoError(t, d.BackfillImageTextOccurrences(ctx))
			coretest.InsertSession(t, d, "image", "demo")
			msg := db.Message{SessionID: "image", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "call"}}}
			if kind == "prompt" {
				msg = db.Message{SessionID: "image", Ordinal: 0, Role: "user", Content: "[image unavailable]\nquestion"}
			}
			require.NoError(t, d.InsertMessages(ctx, []db.Message{msg}))
			var hash string
			if kind == "prompt" {
				msg.PriorContent = msg.Content
				msg.Content = "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nrestored")) + ")\nquestion"
				hash = db.MarkdownAssetImages(msg.Content)[0].SHA256
			} else {
				msg.ToolCalls[0].ResultContent = coretest.TestInlineImageContent()
				hash = db.RetainedToolResultImages(msg.ToolCalls[0].ResultContent)[0].SHA256
			}
			_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: db.Session{ID: "image", Project: "demo", Agent: coretest.DefaultAgent, Machine: coretest.DefaultMachine}, Messages: []db.Message{msg}, CompleteStoredRows: true}})
			require.NoError(t, err)
			pending, err := d.PendingImageText(ctx, "processor", time.Now(), 10)
			require.NoError(t, err)
			require.Equal(t, []string{hash}, pending)
		})
	}
}

func TestPromptImageTextOnlyIndexesAttachments(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	coretest.InsertSession(t, d, "prompt", "demo")
	image := "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage")) + ")"
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "prompt", Ordinal: 0, Role: "user", Content: "text\n" + image}, {SessionID: "prompt", Ordinal: 1, Role: "assistant", Content: image}, {SessionID: "prompt", Ordinal: 2, Role: "user", Content: image + "\nquestion"}}))
	pending, err := d.PendingImageText(ctx, "processor", time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	sources, err := d.ImageTextSources(ctx, pending[0])
	require.NoError(t, err)
	require.Len(t, sources, 2)
	source, err := d.ImageTextSource(ctx, pending[0], sources[0])
	require.NoError(t, err)
	require.Equal(t, "text\n"+image, source.Content)
	_, err = db.ReadPromptImage(ctx, source.Content, 0, "", 1)
	require.ErrorIs(t, err, db.ErrImageTooLarge)
}

func TestImageTextSourcesOrder(t *testing.T) {
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage"))
	prompt := "![image](" + uri + ")"
	result := func(text string) string {
		return fmt.Sprintf(`[{"type":"input_text","text":%q},{"type":"input_image","image_url":%q}]`, text, uri)
	}
	for _, id := range []string{"b", "a"} {
		coretest.InsertSession(t, d, id, "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{
				{ToolName: "Read", ResultContent: result(id + " call")},
				{ToolName: "Read", ToolUseID: "use", ResultEvents: []db.ToolResultEvent{{ToolUseID: "use", Source: "tool", Status: "completed", Content: result(id + " event")}}},
			}},
			{SessionID: id, Ordinal: 1, Role: "user", Content: id + " prompt\n" + prompt},
		}))
	}
	pending, err := d.PendingImageText(ctx, "processor", time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	sources, err := d.ImageTextSources(ctx, pending[0])
	require.NoError(t, err)
	var got []string
	for _, id := range sources {
		source, err := d.ImageTextSource(ctx, pending[0], id)
		require.NoError(t, err)
		got = append(got, source.Content)
	}
	require.Equal(t, []string{
		"a prompt\n" + prompt, result("a event"), result("a call"),
		"b prompt\n" + prompt, result("b event"), result("b call"),
	}, got)
}

func TestImageTextSourceSkipsReplacedImage(t *testing.T) {
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	prompt := func(name string) string {
		return "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n"+name)) + ")"
	}
	for _, id := range []string{"kept", "replaced"} {
		coretest.InsertSession(t, d, id, "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "user", Content: prompt("original")}}))
	}
	pending, err := d.PendingImageText(ctx, "processor", time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	sources, err := d.ImageTextSources(ctx, pending[0])
	require.NoError(t, err)
	require.Len(t, sources, 2)

	require.NoError(t, d.ReplaceSessionMessages(ctx, "replaced", []db.Message{{SessionID: "replaced", Role: "user", Content: prompt("other")}}))
	kept, err := d.ImageTextSource(ctx, pending[0], sources[0])
	require.NoError(t, err)
	require.Equal(t, prompt("original"), kept.Content)
	_, err = d.ImageTextSource(ctx, pending[0], sources[1])
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestPromptImagesAfterText(t *testing.T) {
	ctx := t.Context()
	first := []byte("\x89PNG\r\n\x1a\nfirst")
	second := []byte("\x89PNG\r\n\x1a\nsecond")
	image := func(b []byte) string {
		return "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString(b) + ")"
	}
	content := "Hello\n![remote](https://example.com/image.png)\n" + image(first) + "\n```\n" + image([]byte("ignored")) + "\n```\n" + image(second)
	t.Run("index", func(t *testing.T) {
		d := coretest.Open(t)
		require.NoError(t, d.BackfillImageTextOccurrences(ctx))
		coretest.InsertSession(t, d, "prompt-after-text", "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "prompt-after-text", Role: "user", Content: content}}))
		pending, err := d.PendingImageText(ctx, "processor", time.Now(), 10)
		require.NoError(t, err)
		require.Len(t, pending, 2)
	})
	t.Run("read", func(t *testing.T) {
		for i, want := range [][]byte{first, second} {
			got, err := db.ReadPromptImage(ctx, content, i, "", 1024)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	})
}
