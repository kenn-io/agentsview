package searchdb

import (
	"database/sql"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/docbank/document/ocr"
)

func TestImageTextDisableClearsSearchAndCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	coretest.InsertSession(t, d.DB, "image", "demo")
	content := coretest.TestInlineImageContent()
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice", false))
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET sync_marker='2000-01-01T00:00:00.000Z' WHERE id='image'`)
	require.NoError(t, err)
	require.NoError(t, d.ClearImageText(ctx))
	page, err := d.Search(ctx, db.SearchFilter{Query: "invoice"})
	require.NoError(t, err)
	require.Empty(t, page.Results)
	var count int
	var marker string
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT sync_marker FROM sessions WHERE id='image'`).Scan(&marker))
	require.Greater(t, marker, "2000-01-01T00:00:00.000Z")
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	pending, _, err := d.PendingImageText(ctx, identity.Fingerprint, time.Now(), time.Now(), 20)
	require.NoError(t, err)
	require.Len(t, pending, 1)
}

func TestImageTextIndexRebuild(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	dCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := New(dCore)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	t.Cleanup(func() {
		if d != nil {
			_ = d.Close()
		}
	})
	coretest.InsertSession(t, d.DB, "image", "demo")
	content := coretest.TestInlineImageContent()
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice 中文搜索", false))
	t.Run("CJK reopen", func(t *testing.T) {
		if !db.SimpleFTSRuntimeConfig.Available() {
			t.Skip("simple FTS runtime is not installed")
		}
		require.NoError(t, d.Close())
		dReopened69, err := db.Open(ctx, path)
		require.NoError(t, err)
		d = New(dReopened69)
		page, err := d.Search(ctx, db.SearchFilter{Query: "中文搜索"})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		for _, reopen := range []func() error{d.Reopen, func() error {
			if err := d.CloseWriter(); err != nil {
				return err
			}
			return d.ReopenWriter()
		}} {
			require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice", false))
			require.NoError(t, reopen())
			require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice 中文搜索", false))
			page, err = d.Search(ctx, db.SearchFilter{Query: "中文搜索"})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
		}
		_, err = d.Writer().Exec(ctx, `DROP TABLE messages_cjk_fts`)
		require.NoError(t, err)
		require.NoError(t, d.Close())
		dReopened90, err := db.Open(ctx, path)
		require.NoError(t, err)
		d = New(dReopened90)
		page, err = d.Search(ctx, db.SearchFilter{Query: "中文搜索"})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
	})
	require.NoError(t, d.DropFTS(ctx))
	require.NoError(t, d.RebuildFTS(ctx))
	queries := []string{"invoice"}
	if db.SimpleFTSRuntimeConfig.Available() {
		queries = append(queries, "中文搜索")
	}
	for _, query := range queries {
		page, err := d.Search(ctx, db.SearchFilter{Query: query})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.Equal(t, "image", page.Results[0].SessionID)
	}
}

func TestImageTextMembershipAndPruning(t *testing.T) {
	for _, mode := range []string{"replace", "delete"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
			shared := coretest.TestInlineImageContent()
			exclusive := `[{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`
			unrelated := `[{"type":"input_image","image_url":"data:image/png;base64,BAUG"}]`
			for _, id := range []string{"one", "two", "unrelated"} {
				coretest.InsertSession(t, d.DB, id, "demo")
				content := shared
				if id == "unrelated" {
					content = unrelated
				}
				require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
			}
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: exclusive}}}}))
			identity, err := ocr.NewIdentity("test", "model", "revision")
			require.NoError(t, err)
			sharedHash, exclusiveHash, unrelatedHash := db.RetainedToolResultImages(shared)[0].SHA256, db.RetainedToolResultImages(exclusive)[0].SHA256, db.RetainedToolResultImages(unrelated)[0].SHA256
			for _, hash := range []string{sharedHash, exclusiveHash, unrelatedHash} {
				require.NoError(t, d.SaveImageText(ctx, hash, identity, "invoice", false))
			}
			for _, step := range []struct {
				id     string
				shared int
			}{{"one", 1}, {"two", 0}} {
				if mode == "replace" {
					messages := []db.Message{{SessionID: step.id, Role: "assistant", Content: "removed"}}
					if step.id == "one" {
						messages[0].ToolCalls = []db.ToolCall{{ToolName: "Read", ResultContent: "text only"}}
						messages = append(messages, db.Message{SessionID: step.id, Ordinal: 1, Role: "assistant", Content: "removed"})
					}
					require.NoError(t, d.ReplaceSessionMessages(ctx, step.id, messages))
					var count int
					require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_occurrences WHERE session_id=?`, step.id).Scan(&count))
					require.Zero(t, count)
				} else {
					require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, step.id)
						return err
					}))
					var count int
					require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache WHERE image_hash=?`, sharedHash).Scan(&count))
					require.Equal(t, step.shared, count)
				}
				require.NoError(t, d.BackfillImageTextOccurrences(ctx))
				for hash, want := range map[string]int{sharedHash: step.shared, exclusiveHash: 0, unrelatedHash: 1} {
					var count int
					require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache WHERE image_hash=?`, hash).Scan(&count))
					require.Equal(t, want, count)
				}
			}
			require.NoError(t, d.SaveImageText(ctx, sharedHash, identity, "late", false))
			var count int
			require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache WHERE image_hash=?`, sharedHash).Scan(&count))
			require.Zero(t, count)
		})
	}
	t.Run("copy", func(t *testing.T) {
		ctx := t.Context()
		src := testDB(t)
		require.NoError(t, src.BackfillImageTextOccurrences(t.Context()))
		dst := testDB(t)
		require.NoError(t, dst.BackfillImageTextOccurrences(t.Context()))
		first := coretest.TestInlineImageContent()
		terminal := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
		orphan := `[{"type":"input_image","image_url":"data:image/png;base64,BgcI"}]`
		for _, item := range []struct{ id, content string }{{"success", first}, {"terminal", terminal}, {"orphan", orphan}} {
			coretest.InsertSession(t, src.DB, item.id, "demo")
			require.NoError(t, src.InsertMessages(ctx, []db.Message{{SessionID: item.id, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: item.content}}}}))
			if item.id != "orphan" {
				coretest.InsertSession(t, dst.DB, item.id, "demo")
				require.NoError(t, dst.InsertMessages(ctx, []db.Message{{SessionID: item.id, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: item.content}}}}))
			}
		}
		identity, err := ocr.NewIdentity("test", "model", "revision")
		require.NoError(t, err)
		for _, content := range []string{first, orphan} {
			require.NoError(t, src.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice", false))
		}
		require.NoError(t, src.SaveImageText(ctx, db.RetainedToolResultImages(terminal)[0].SHA256, identity, "", false))
		_, err = dst.CopyImageTextFrom(ctx, src.Path())
		require.NoError(t, err)
		page, err := dst.Search(ctx, db.SearchFilter{Query: "invoice"})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.Equal(t, "success", page.Results[0].SessionID)
		pending, _, err := dst.PendingImageText(ctx, identity.Fingerprint, time.Now(), time.Now(), 20)
		require.NoError(t, err)
		require.Empty(t, pending)
		var count int
		require.NoError(t, dst.BackfillImageTextOccurrences(ctx))
		require.NoError(t, dst.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache`).Scan(&count))
		require.Equal(t, 2, count)
	})

	t.Run("shared writes", imageTextSharedAcrossSessionWrites)
}

func imageTextSharedAcrossSessionWrites(t *testing.T) {
	for _, mode := range []string{"atomic batch", "trashed copy"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
			content := coretest.TestInlineImageContent()
			coretest.InsertSession(t, d.DB, "a", "demo")
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "a", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
			identity, err := ocr.NewIdentity("test", "model", "revision")
			require.NoError(t, err)
			hash := db.RetainedToolResultImages(content)[0].SHA256
			require.NoError(t, d.SaveImageText(ctx, hash, identity, "invoice", false))
			want := []string{"b"}
			switch mode {
			case "atomic batch":
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
					{Session: db.Session{ID: "a", Project: "demo", Agent: "test"}, ReplaceMessages: true, Messages: []db.Message{{SessionID: "a", Role: "assistant", Content: "removed"}}},
					{Session: db.Session{ID: "b", Project: "demo", Agent: "test"}, ReplaceMessages: true, Messages: []db.Message{{SessionID: "b", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}},
				})
				require.NoError(t, err)
			case "trashed copy":
				copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{Session: db.Session{ID: "a", Project: "demo", Agent: "test"}, Messages: []db.Message{{SessionID: "a", Role: "assistant", Content: "removed"}}})
				require.NoError(t, err)
				_, err = d.RestoreSession(ctx, copyID)
				require.NoError(t, err)
				want = []string{copyID}
			}
			page, err := d.Search(ctx, db.SearchFilter{Query: "invoice"})
			require.NoError(t, err)
			var got []string
			for _, result := range page.Results {
				got = append(got, result.SessionID)
			}
			require.ElementsMatch(t, want, got)
			pending, _, err := d.PendingImageText(ctx, identity.Fingerprint, time.Now(), time.Now(), 20)
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestImageTextProcessorReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d.DB, "image", "demo")
	coretest.InsertMessages(t, d.DB, coretest.TestImageMessage("image"))
	images := db.RetainedToolResultImages(coretest.TestInlineImageContent())
	require.Len(t, images, 1)
	old, err := ocr.NewIdentity("test", "model", "old")
	require.NoError(t, err)
	current, err := ocr.NewIdentity("test", "model", "new")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, images[0].SHA256, old, "old words", false))
	require.NoError(t, d.SaveImageText(ctx, images[0].SHA256, current, "new words", false))
	page, err := d.Search(ctx, db.SearchFilter{Query: "old"})
	require.NoError(t, err)
	require.Empty(t, page.Results)
	page, err = d.Search(ctx, db.SearchFilter{Query: "new"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	var count int
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestImageTextSearchQuotedAndColumnFiltered(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d.DB, "image", "demo")
	coretest.InsertMessages(t, d.DB, coretest.TestImageMessage("image"))
	image := db.RetainedToolResultImages(coretest.TestInlineImageContent())[0]
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, image.SHA256, identity, "content:invoice", false))
	page, err := d.Search(ctx, db.SearchFilter{Query: `"content:invoice"`})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	page, err = d.Search(ctx, db.SearchFilter{Query: `"absent" OR content:invoice`})
	require.NoError(t, err)
	require.Empty(t, page.Results)
	for _, query := range []string{`"invoice" OR content:absent`, `"invoice" OR content:"absent phrase"`, `"invoice" OR content:(absent OR missing)`, `"invoice" NOT content:invoice`} {
		page, err = d.Search(ctx, db.SearchFilter{Query: query})
		require.NoError(t, err, query)
		require.Len(t, page.Results, 1, query)
		require.Equal(t, "image", page.Results[0].SessionID)
	}
	page, err = d.Search(ctx, db.SearchFilter{Query: `"invoice" AND rendered:invoice`})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	require.Equal(t, "image", page.Results[0].SessionID)
	page, err = d.Search(ctx, db.SearchFilter{Query: `"invoice" AND content:invoice`})
	require.NoError(t, err)
	require.Empty(t, page.Results)
}

func TestImageTextSearchContent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d.DB, "session", "demo")
	content := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	messages := []db.Message{
		{SessionID: "session", Ordinal: 1, Role: "assistant", Content: "main", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}},
		{SessionID: "session", Ordinal: 2, Role: "assistant", Content: "side", IsSidechain: true, ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}},
	}
	require.NoError(t, d.InsertMessages(ctx, messages))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	text := "invoice 42\n-----BEGIN RSA PRIVATE KEY-----\nMIIBSECRETKEYMATERIAL0123456789ABCDEF\nMIIBSECRETKEYMATERIAL0123456789ABCDEF\nMIIBSECRETKEYMATERIAL0123456789ABCDEF\nMIIBSECRETKEYMATERIAL0123456789ABCDEF\nMIIBSECRETKEYMATERIAL0123456789ABCDEF\n-----END RSA PRIVATE KEY-----"
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, text, false))
	results, err := d.Search(ctx, db.SearchFilter{Query: "invoice 42"})
	require.NoError(t, err)
	require.Len(t, results.Results, 1)
	pageContent := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"},{"type":"input_image","image_url":"data:image/png;base64,BgcI"}]`
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "session", Ordinal: 3, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: pageContent}}}}))
	images := db.RetainedToolResultImages(pageContent)
	require.NoError(t, d.SaveImageText(ctx, images[0].SHA256, identity, "needle zebra", false))
	require.NoError(t, d.SaveImageText(ctx, images[1].SHA256, identity, "needle apple", false))
	for _, mode := range []string{"substring", "regex"} {
		filter := db.ContentSearchFilter{Pattern: "invoice 42", Mode: mode, Sources: []string{"tool_result"}, Scope: "subordinate", IncludeOneShot: true, IncludeAutomated: true}
		page, err := d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		require.Equal(t, 2, page.Matches[0].Ordinal)
		require.True(t, page.Matches[0].Sidechain)
		require.Contains(t, page.Matches[0].Snippet, "[redacted private key block]")
		require.NotContains(t, page.Matches[0].Snippet, "MIIBSECRETKEYMATERIAL")
		filter.Scope = ""
		filter.Project = "missing"
		page, err = d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, page.Matches)
		filter = db.ContentSearchFilter{Pattern: "needle", Mode: mode, Sources: []string{"tool_result"}, Limit: 1, IncludeOneShot: true, IncludeAutomated: true}
		page, err = d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		require.Contains(t, page.Matches[0].Snippet, "apple")
		require.NotZero(t, page.NextCursor)
		filter.Cursor = page.NextCursor
		page, err = d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		require.Contains(t, page.Matches[0].Snippet, "zebra")
		require.Zero(t, page.NextCursor)
	}
}

func TestImageTextSearchUsesCurrentResultEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	coretest.InsertSession(t, d.DB, "session", "demo")
	stale := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	current := `[{"type":"input_image","image_url":"data:image/png;base64,AwQF"}]`
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "session", Ordinal: 1, Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "call", ResultContent: stale, ResultEvents: []db.ToolResultEvent{{ToolUseID: "call", Source: "tool", Status: "completed", Content: current}}}}}}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(stale)[0].SHA256, identity, "staleimageword", false))
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(current)[0].SHA256, identity, "currentimageword", false))
	page, err := d.Search(ctx, db.SearchFilter{Query: "staleimageword"})
	require.NoError(t, err)
	require.Empty(t, page.Results)
	page, err = d.Search(ctx, db.SearchFilter{Query: "currentimageword"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	require.Equal(t, "session", page.Results[0].SessionID)
	require.Equal(t, 1, page.Results[0].Ordinal)
	require.Contains(t, page.Results[0].Snippet, "<mark>currentimageword</mark>")
}

func TestImageTextSearchRespectsMessageVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	content := coretest.TestInlineImageContent()
	for _, tc := range []struct {
		id, role, body string
		system         bool
	}{
		{"hidden-call", "system", "hidden", true},
		{"prefix-call", "user", "<system-reminder>hidden</system-reminder>", false},
		{"visible-call", "assistant", "answer", false},
	} {
		coretest.InsertSession(t, d.DB, tc.id, "demo")
		call := db.ToolCall{ToolName: "Read", ToolUseID: "call", ResultContent: content}
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: tc.id, Ordinal: 1, Role: tc.role, Content: tc.body, IsSystem: tc.system, ToolCalls: []db.ToolCall{call}}}))
	}
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice", false))
	page, err := d.Search(ctx, db.SearchFilter{Query: "invoice"})
	require.NoError(t, err)
	var ids []string
	for _, result := range page.Results {
		ids = append(ids, result.SessionID)
	}
	require.ElementsMatch(t, []string{"visible-call"}, ids)
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "hidden-call", Ordinal: 2, Role: "assistant", Content: "visible reply"}}))
	_, err = d.Writer().Exec(ctx, `UPDATE sessions SET display_name='invoice' WHERE id='hidden-call'`)
	require.NoError(t, err)
	page, err = d.Search(ctx, db.SearchFilter{Query: "invoice"})
	require.NoError(t, err)
	ids = nil
	for _, result := range page.Results {
		ids = append(ids, result.SessionID)
	}
	require.ElementsMatch(t, []string{"visible-call", "hidden-call"}, ids)
}

func TestImageTextAppendKeepsUntouchedOccurrences(t *testing.T) {
	for _, mode := range []string{"insert", "replace messages", "replace content", "batch append", "batch replace", "incremental", "metadata messages", "metadata content", "metadata batch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			require.NoError(t, d.BackfillImageTextOccurrences(ctx))
			coretest.InsertSession(t, d.DB, "image", "demo")
			content := coretest.TestInlineImageContent()
			first := db.Message{SessionID: "image", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "old", ResultContent: content}}}
			if strings.HasPrefix(mode, "metadata ") {
				first.ToolCalls[0].ResultEvents = []db.ToolResultEvent{{ToolUseID: "old", Source: "tool", Status: "completed", Content: content}}
			}
			require.NoError(t, d.InsertMessages(ctx, []db.Message{first}))
			if mode == "batch replace" {
				require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image", Ordinal: 1, Role: "assistant", Content: "new text"}}))
			}
			hash := db.RetainedToolResultImages(content)[0].SHA256
			identity, err := ocr.NewIdentity("test", "model", "revision")
			require.NoError(t, err)
			require.NoError(t, d.SaveImageText(ctx, hash, identity, "invoice", false))
			if strings.HasPrefix(mode, "metadata ") {
				coretest.InsertSession(t, d.DB, "other", "demo")
				require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "other", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "other", ResultContent: "other", ResultEvents: []db.ToolResultEvent{{ToolUseID: "other", Content: "other"}}}}}}))
				var before, after int64
				require.NoError(t, d.Reader().QueryRow(ctx, `SELECT transcript_revision FROM sessions WHERE id='image'`).Scan(&before))
				first.SourceParentUUID = "parent"
				session := db.Session{ID: "image", Project: "demo", Agent: coretest.DefaultAgent, Machine: coretest.DefaultMachine, MessageCount: 1}
				switch mode {
				case "metadata messages":
					err = d.ReplaceSessionMessages(ctx, "image", []db.Message{first})
				case "metadata content":
					err = d.ReplaceSessionContent(ctx, "image", []db.Message{first}, db.SessionSignalUpdate{}, nil)
				case "metadata batch":
					_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, ReplaceMessages: true, Messages: []db.Message{first}}})
				}
				require.NoError(t, err)
				require.NoError(t, d.Reader().QueryRow(ctx, `SELECT transcript_revision FROM sessions WHERE id='image'`).Scan(&after))
				require.Equal(t, before, after)
				if mode == "metadata batch" {
					_, err = d.Writer().ExecContext(ctx, `CREATE TABLE image_refresh_count(n INTEGER); INSERT INTO image_refresh_count VALUES (0); CREATE TRIGGER image_refresh_count_insert AFTER INSERT ON image_text_occurrences BEGIN UPDATE image_refresh_count SET n=n+1; END`)
					require.NoError(t, err)
					first.SourceUUID = "source-1"
					_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, ReplaceMessages: true, Messages: []db.Message{first}}})
					require.NoError(t, err)
					var count int
					require.NoError(t, d.Reader().QueryRow(ctx, `SELECT n FROM image_refresh_count`).Scan(&count))
					require.Equal(t, 1, count)
				}
				page, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: "invoice", Mode: "substring", Sources: []string{"tool_result"}, IncludeOneShot: true, IncludeAutomated: true})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				rows, err := d.SessionImageTextRows(ctx, "image")
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "invoice", rows[0].Text)
				return
			}
			_, err = d.Writer().Exec(ctx, `CREATE TRIGGER preserve_old BEFORE DELETE ON image_text_occurrences WHEN old.image_hash='`+hash+`' BEGIN SELECT RAISE(ABORT, 'unrelated image refreshed'); END`)
			require.NoError(t, err)
			appendMessage := db.Message{SessionID: "image", Ordinal: 1, Role: "assistant", Content: "new text"}
			session := db.Session{ID: "image", Project: "demo", Agent: coretest.DefaultAgent, Machine: coretest.DefaultMachine}
			switch mode {
			case "insert":
				err = d.InsertMessages(ctx, []db.Message{appendMessage})
			case "incremental":
				_, err = d.WriteSessionIncremental(ctx, "image", []db.Message{appendMessage}, db.IncrementalSessionUpdate{})
			case "replace messages":
				err = d.ReplaceSessionMessages(ctx, "image", []db.Message{first, appendMessage})
			case "replace content":
				err = d.ReplaceSessionContent(ctx, "image", []db.Message{first, appendMessage}, db.SessionSignalUpdate{}, nil)
			case "batch append":
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, Messages: []db.Message{appendMessage}}})
			case "batch replace":
				appendMessage.SourceUUID = "source-1"
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, ReplaceMessages: true, Messages: []db.Message{first, appendMessage}}})
			}
			require.NoError(t, err)
			page, err := d.Search(ctx, db.SearchFilter{Query: "invoice"})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			require.Equal(t, 0, page.Results[0].Ordinal)
			if mode == "incremental" {
				second := `[{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`
				_, err = d.WriteSessionIncremental(ctx, "image", []db.Message{{SessionID: "image", Ordinal: 2, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "new", ResultContent: second}}}}, db.IncrementalSessionUpdate{})
				require.NoError(t, err)
				pending, _, err := d.PendingImageText(ctx, "processor", time.Now(), time.Now(), 10)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{hash, db.RetainedToolResultImages(second)[0].SHA256}, pending)
				updated := `[{"type":"input_image","image_url":"data:image/png;base64,BAUG"}]`
				_, err = d.WriteSessionIncremental(ctx, "image", nil, db.IncrementalSessionUpdate{ToolCallResultUpdates: []db.ToolCallResultUpdate{{ToolUseID: "new", Position: db.ToolCallPosition{MessageOrdinal: 2}, Events: []db.ToolResultEvent{{Source: "tool", Content: updated}}}}})
				require.NoError(t, err)
				pending, _, err = d.PendingImageText(ctx, "processor", time.Now(), time.Now(), 10)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{hash, db.RetainedToolResultImages(updated)[0].SHA256}, pending)
			}
		})
	}
}

func TestPromptImageTextBackfillAndLifecycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	dCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := New(dCore)
	coretest.InsertSession(t, d.DB, "prompt", "demo")
	data := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nshared"))
	content := "![image](data:image/png;base64," + data + ")\nquestion"
	tool := `[{"type":"input_image","image_url":"data:image/png;base64,` + data + `"}]`
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "prompt", Ordinal: 0, Role: "user", Content: content}, {SessionID: "prompt", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: tool}}}}))
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	hash := db.MarkdownAssetImages(content)[0].SHA256
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, hash, identity, "shared words", false))
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM image_text_occurrences WHERE message_id IS NOT NULL; UPDATE stats SET value=1 WHERE key=?; ALTER TABLE image_text_occurrences DROP COLUMN message_id`, db.ImageTextBackfillKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	dReopened547, err := db.Open(ctx, path)
	require.NoError(t, err)
	d = New(dReopened547)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	rows, err := d.SessionImageTextRows(ctx, "prompt")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "prompt", Ordinal: 2, Role: "user", Content: content}}))
	rows, err = d.SessionImageTextRows(ctx, "prompt")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "prompt", []db.Message{{SessionID: "prompt", Ordinal: 0, Role: "user", Content: "edited"}, {SessionID: "prompt", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: tool}}}}))
	rows, err = d.SessionImageTextRows(ctx, "prompt")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "tool_call", rows[0].SourceKind)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "prompt", []db.Message{{SessionID: "prompt", Ordinal: 0, Role: "user", Content: content}}))
	page, err := d.Search(ctx, db.SearchFilter{Query: "shared words"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	rows, err = d.SessionImageTextRows(ctx, "prompt")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "message", rows[0].SourceKind)
	require.Equal(t, 0, rows[0].MessageOrdinal)
	for _, mode := range []string{"", "substring", "regex"} {
		filter := db.ContentSearchFilter{Pattern: "shared words", Mode: mode, Sources: []string{"messages"}, IncludeOneShot: true, IncludeAutomated: true}
		matches, err := d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Len(t, matches.Matches, 1)
		require.Equal(t, 0, matches.Matches[0].Ordinal)
		require.Contains(t, matches.Matches[0].Snippet, "shared words")
		filter.Project = "missing"
		matches, err = d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, matches.Matches)
		filter.Project = ""
		filter.Sources = []string{"tool_result"}
		matches, err = d.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, matches.Matches)
	}
}
