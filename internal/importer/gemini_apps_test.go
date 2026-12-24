package importer

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

const sanitizedGeminiAppsImportHTML = `<!doctype html>
<html><head><title>My Activity History</title></head><body>
<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;first prompt<br>Jan 2, 2025, 3:04:05 PM EDT<br><p>first answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>
<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Created a canvas<br>Jan 3, 2025, 3:04:05 PM PST<br><p>canvas</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>
<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Gave feedback: Good response<br>Jan 4, 2025, 3:04:05 PM PST<br></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>
<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;second prompt<br>Jan 5, 2025, 3:04:05 PM PST<br><p>second answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>
<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Unknown activity<br>Jan 6, 2025, 3:04:05 PM PST<br><p>unknown</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>
</body></html>`

func TestImportGeminiApps(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	require.NoError(t, os.WriteFile(
		path, []byte(sanitizedGeminiAppsImportHTML), 0o644,
	))

	d := testDB(t)
	stats, err := ImportGeminiApps(
		t.Context(), d, root, nil, "test-machine",
	)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Imported)
	assert.Equal(t, 0, stats.Updated)
	assert.Equal(t, 3, stats.Skipped)
	assert.Zero(t, stats.Errors)

	sessions, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	assert.Len(t, sessions.Sessions, 2)
	assert.Equal(t, "test-machine", sessions.Sessions[0].Machine)

	rejectSessionUpdates(t, d)
	stats, err = ImportGeminiApps(t.Context(), d, root, nil, "test-machine")
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 5, stats.Skipped)
}

func TestImportGeminiAppsIgnoresOtherProductsThroughPublicPath(t *testing.T) {
	root := t.TempDir()
	gemini := geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:05 PM EDT", `See <a href="https://example.invalid">source</a> for details`)
	other := strings.ReplaceAll(
		geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:05 PM XYZ", "video title"),
		"Gemini Apps", "YouTube",
	)
	path := filepath.Join(root, "activity.html")
	require.NoError(t, os.WriteFile(
		path,
		[]byte(`<!doctype html><html><head><title>My Activity History</title></head><body>`+gemini+other+`</body></html>`),
		0o644,
	))

	d := testDB(t)
	stats, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)
	assert.Zero(t, stats.Skipped)
	assert.Zero(t, stats.Errors)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	messages, err := d.GetAllMessages(t.Context(), page.Sessions[0].ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "See source for details", messages[0].Content)
}

func TestImportGeminiAppsReimportUpdatesResponseWithStableID(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	initial := strings.ReplaceAll(
		sanitizedGeminiAppsImportHTML,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Created a canvas<br>Jan 3, 2025, 3:04:05 PM PST<br><p>canvas</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	initial = strings.ReplaceAll(initial,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Gave feedback: Good response<br>Jan 4, 2025, 3:04:05 PM PST<br></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	initial = strings.ReplaceAll(initial,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;second prompt<br>Jan 5, 2025, 3:04:05 PM PST<br><p>second answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	initial = strings.ReplaceAll(initial,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Unknown activity<br>Jan 6, 2025, 3:04:05 PM PST<br><p>unknown</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	d := testDB(t)
	first, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, first.Imported)
	initialPage, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, initialPage.Sessions, 1)
	initialID := initialPage.Sessions[0].ID

	updated := strings.ReplaceAll(initial, "first answer", "updated answer")
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644))
	second, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, second.Imported)
	assert.Equal(t, 1, second.Updated)
	assert.Zero(t, second.Skipped)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, initialID, page.Sessions[0].ID)
	messages, err := d.GetAllMessages(t.Context(), page.Sessions[0].ID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "first prompt", messages[0].Content)
	assert.Equal(t, "user", messages[0].Role)
	assert.Equal(t, "updated answer", messages[1].Content)
	assert.Equal(t, "assistant", messages[1].Role)
}

// geminiAppsImportPromptedCell renders one Prompted record in the cell layout
// Google Takeout writes.
func geminiAppsImportPromptedCell(timestamp, prompt string) string {
	return `<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid">` +
		`<div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div>` +
		`<div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;` + prompt + `<br>` + timestamp + `<br></div>` +
		`<div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div>` +
		`</div></div>`
}

func geminiAppsImportDocument(cells ...string) string {
	return `<!doctype html><html><head><title>My Activity History</title></head><body>` +
		strings.Join(cells, "") + `</body></html>`
}

func geminiAppsSessionIDs(t *testing.T, d *db.DB) map[string]bool {
	t.Helper()
	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	ids := make(map[string]bool, len(page.Sessions))
	for _, session := range page.Sessions {
		ids[session.ID] = true
	}
	return ids
}

func TestImportGeminiAppsReimportAfterPrependKeepsExistingSessions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	first := geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:05 PM EDT", "first")
	second := geminiAppsImportPromptedCell("Jan 3, 2025, 3:04:05 PM EDT", "second")
	prepended := geminiAppsImportPromptedCell("Jan 1, 2025, 3:04:05 PM EDT", "prepended")
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(first, second)), 0o644))

	d := testDB(t)
	initial, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, initial.Imported)
	initialIDs := geminiAppsSessionIDs(t, d)

	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(prepended, first, second)), 0o644))
	secondImport, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, secondImport.Imported)
	assert.Zero(t, secondImport.Updated)
	assert.Equal(t, 2, secondImport.Skipped)
	assert.Zero(t, secondImport.Errors)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 3)
	finalIDs := geminiAppsSessionIDs(t, d)
	for id := range initialIDs {
		assert.True(t, finalIDs[id])
	}
}

// Same-second activities share a timestamp and differ only by rank, so
// deleting the first upstream hands the second its ID. The re-import must
// refuse that ID rather than overwrite the archived first activity.
func TestImportGeminiAppsReimportAfterSameSecondDeletionKeepsBothActivities(t *testing.T) {
	t.Parallel()
	const timestamp = "Jan 2, 2025, 3:04:05 PM EDT"
	prompt := geminiAppsImportPromptedCell(timestamp, "same")
	answer := func(value string) string {
		return strings.Replace(prompt, "<br></div>", "<br><pre><code>"+value+"</code></pre></div>", 1)
	}
	const indented, unindented = "if ok:\n    run()", "if ok:\nrun()"
	for _, tc := range []struct {
		name, first, second string
		want                []string
	}{
		{"different prompts", geminiAppsImportPromptedCell(timestamp, "alpha"), geminiAppsImportPromptedCell(timestamp, "beta"), []string{"alpha", "beta"}},
		{"same prompt", answer("alpha"), answer("beta"), []string{"alpha", "beta"}},
		{"added answer", prompt, answer("beta"), []string{"same", "beta"}},
		{"code indentation", answer(indented), answer(unindented), []string{indented, unindented}},
		{"prompt indentation", geminiAppsImportPromptedCell(timestamp, "<pre>"+indented+"</pre>"), geminiAppsImportPromptedCell(timestamp, "<pre>"+unindented+"</pre>"), []string{indented, unindented}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "activity.html")
			require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(tc.first, tc.second)), 0o644))

			d := testDB(t)
			initial, err := ImportGeminiApps(t.Context(), d, root, nil)
			require.NoError(t, err)
			require.Equal(t, 2, initial.Imported)

			require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(tc.second)), 0o644))
			reimport, err := ImportGeminiApps(t.Context(), d, root, nil)
			require.NoError(t, err)
			assert.Zero(t, reimport.Imported)
			assert.Zero(t, reimport.Updated)
			assert.Equal(t, 1, reimport.Errors)
			require.Len(t, reimport.Refusals, 1)
			assert.Equal(t, RefusalDiverged, reimport.Refusals[0].Reason)

			page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
			require.NoError(t, err)
			var contents []string
			for _, session := range page.Sessions {
				messages, err := d.GetAllMessages(t.Context(), session.ID)
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				contents = append(contents, messages[len(messages)-1].Content)
			}
			assert.ElementsMatch(t, tc.want, contents)
		})
	}
}

// Changing the storage setting removes or restores text, which is not
// evidence that a record is a different activity.
func TestImportGeminiAppsReimportAfterStorageSettingChange(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second config.ArchiveContent
		want          []string
	}{
		{"full to usage", config.ArchiveContentFull, config.ArchiveContentUsage, []string{""}},
		{"usage to full", config.ArchiveContentUsage, config.ArchiveContentFull, []string{"first prompt", "first answer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "activity.html"), []byte(geminiAppsSinglePromptHTML()), 0o644))
			// A handle only tightens its setting, so each import opens the
			// archive again, as a restart would.
			path := filepath.Join(t.TempDir(), "sessions.db")
			open := func(policy config.ArchiveContent) *db.DB {
				d, err := db.Open(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, d.Close()) })
				d.SetArchiveContent(policy)
				return d
			}
			d := open(tc.first)
			_, err := ImportGeminiApps(t.Context(), d, root, nil)
			require.NoError(t, err)

			d = open(tc.second)
			stats, err := ImportGeminiApps(t.Context(), d, root, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Updated)

			page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
			require.NoError(t, err)
			require.Len(t, page.Sessions, 1)
			messages, err := d.GetAllMessages(t.Context(), page.Sessions[0].ID)
			require.NoError(t, err)
			var contents []string
			for _, message := range messages {
				contents = append(contents, strings.TrimSpace(message.Content))
			}
			assert.Equal(t, tc.want, contents)
		})
	}
}

func TestImportGeminiAppsReimportAfterReorderKeepsExistingSessions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	first := geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:05 PM EDT", "first")
	second := geminiAppsImportPromptedCell("Jan 3, 2025, 3:04:05 PM EDT", "second")
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(first, second)), 0o644))

	d := testDB(t)
	initial, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, initial.Imported)
	initialIDs := geminiAppsSessionIDs(t, d)

	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(second, first)), 0o644))
	reordered, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Zero(t, reordered.Imported)
	assert.Zero(t, reordered.Updated)
	assert.Equal(t, 2, reordered.Skipped)
	assert.Zero(t, reordered.Errors)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 2)
	finalIDs := geminiAppsSessionIDs(t, d)
	for id := range initialIDs {
		assert.True(t, finalIDs[id])
	}
}

func TestImportGeminiAppsUnknownZoneDoesNotWriteSession(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	html := strings.ReplaceAll(
		sanitizedGeminiAppsImportHTML,
		"EDT", "XYZ",
	)
	html = strings.ReplaceAll(html,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Created a canvas<br>Jan 3, 2025, 3:04:05 PM PST<br><p>canvas</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	html = strings.ReplaceAll(html,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Gave feedback: Good response<br>Jan 4, 2025, 3:04:05 PM PST<br></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	html = strings.ReplaceAll(html,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;second prompt<br>Jan 5, 2025, 3:04:05 PM PST<br><p>second answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	html = strings.ReplaceAll(html,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Unknown activity<br>Jan 6, 2025, 3:04:05 PM PST<br><p>unknown</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	require.NoError(t, os.WriteFile(path, []byte(html), 0o644))

	d := testDB(t)
	stats, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.Error(t, err)
	assert.Zero(t, stats.Errors)
	page, listErr := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, listErr)
	assert.Empty(t, page.Sessions)
}

func TestImportGeminiAppsWholeHourZonePersistsCorrectTimestamp(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	valid := geminiAppsImportPromptedCell(
		"Jan 2, 2025, 3:04:05 PM GMT+8", "prompt",
	)
	malformed := geminiAppsImportPromptedCell(
		"Jan 3, 2025, 3:04:05 PM GMT+8junk", "malformed",
	)
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(valid)), 0o644))

	d := testDB(t)
	stats, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	stored, err := d.GetSessionFull(t.Context(), page.Sessions[0].ID)
	require.NoError(t, err)
	require.NotNil(t, stored.StartedAt)
	require.NotNil(t, stored.EndedAt)
	assert.Equal(t, "2025-01-02T07:04:05Z", *stored.StartedAt)
	assert.Equal(t, *stored.StartedAt, *stored.EndedAt)
	messages, err := d.GetAllMessages(t.Context(), page.Sessions[0].ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, *stored.StartedAt, messages[0].Timestamp)

	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(malformed)), 0o644))
	stats, err = ImportGeminiApps(t.Context(), d, root, nil)
	require.Error(t, err)
	assert.Zero(t, stats.Imported)
	assert.Zero(t, stats.Updated)
	assert.Zero(t, stats.Errors)
	page, err = d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 1)
}

func TestImportGeminiAppsPersistenceGuards(t *testing.T) {
	t.Run("unchanged and superset preserve revision", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "activity.html")
		initial := strings.ReplaceAll(
			sanitizedGeminiAppsImportHTML,
			`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Created a canvas<br>Jan 3, 2025, 3:04:05 PM PST<br><p>canvas</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
			"",
		)
		initial = strings.ReplaceAll(initial,
			`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Gave feedback: Good response<br>Jan 4, 2025, 3:04:05 PM PST<br></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
			"",
		)
		initial = strings.ReplaceAll(initial,
			`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;second prompt<br>Jan 5, 2025, 3:04:05 PM PST<br><p>second answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
			"",
		)
		initial = strings.ReplaceAll(initial,
			`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Unknown activity<br>Jan 6, 2025, 3:04:05 PM PST<br><p>unknown</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
			"",
		)
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
		d := testDB(t)
		require.True(t, d.HasFTS(t.Context()))
		indexing := 0
		first, err := ImportGeminiApps(t.Context(), d, root, &ImportCallbacks{
			OnIndexing: func() { indexing++ },
		})
		require.NoError(t, err)
		assert.Equal(t, 1, first.Imported)
		assert.Equal(t, 1, indexing)

		page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		id := page.Sessions[0].ID
		stored, err := d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored.TranscriptRevision)
		revision := *stored.TranscriptRevision

		indexing = 0
		unchanged, err := ImportGeminiApps(t.Context(), d, root, &ImportCallbacks{
			OnIndexing: func() { indexing++ },
		})
		require.NoError(t, err)
		assert.Equal(t, 1, unchanged.Skipped)
		assert.Zero(t, indexing)
		stored, err = d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored.TranscriptRevision)
		assert.Equal(t, revision, *stored.TranscriptRevision)

		require.NoError(t, os.WriteFile(path, []byte(sanitizedGeminiAppsImportHTML), 0o644))
		indexing = 0
		superset, err := ImportGeminiApps(t.Context(), d, root, &ImportCallbacks{
			OnIndexing: func() { indexing++ },
		})
		require.NoError(t, err)
		assert.Equal(t, 1, superset.Imported)
		assert.Equal(t, 4, superset.Skipped)
		assert.Zero(t, indexing)
		stored, err = d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored.TranscriptRevision)
		assert.Equal(t, revision, *stored.TranscriptRevision)
	})

	t.Run("excluded sessions stay excluded", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "activity.html")
		fixture := geminiAppsSinglePromptHTML()
		require.NoError(t, os.WriteFile(path, []byte(fixture), 0o644))
		d := testDB(t)
		_, err := ImportGeminiApps(t.Context(), d, root, nil)
		require.NoError(t, err)
		page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		id := page.Sessions[0].ID
		require.NoError(t, d.DeleteSession(t.Context(), id))
		assert.True(t, d.IsSessionExcluded(t.Context(), id))

		indexing := 0
		stats, err := ImportGeminiApps(t.Context(), d, root, &ImportCallbacks{
			OnIndexing: func() { indexing++ },
		})
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Skipped)
		assert.Zero(t, stats.Errors)
		assert.Empty(t, stats.Refusals)
		assert.Zero(t, indexing)
		page, err = d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
		require.NoError(t, err)
		assert.Empty(t, page.Sessions)
	})
}

// geminiAppsSinglePromptHTML keeps only the first Prompted record of the sanitized fixture.
func geminiAppsSinglePromptHTML() string {
	fixture := strings.ReplaceAll(
		sanitizedGeminiAppsImportHTML,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Created a canvas<br>Jan 3, 2025, 3:04:05 PM PST<br><p>canvas</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	fixture = strings.ReplaceAll(fixture,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Gave feedback: Good response<br>Jan 4, 2025, 3:04:05 PM PST<br></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	fixture = strings.ReplaceAll(fixture,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;second prompt<br>Jan 5, 2025, 3:04:05 PM PST<br><p>second answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	fixture = strings.ReplaceAll(fixture,
		`<div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Unknown activity<br>Jan 6, 2025, 3:04:05 PM PST<br><p>unknown</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div>`,
		"",
	)
	return fixture
}

func TestImportGeminiAppsFailedMiddleWriteKeepsSameSecondAnswers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	const timestamp = "Jan 2, 2025, 3:04:05 PM EDT"
	prompt := geminiAppsImportPromptedCell(timestamp, "same")
	first := strings.Replace(prompt, "<br></div>", "<br><p>first answer</p></div>", 1)
	const failedWrites = 99
	middle := strings.Repeat(geminiAppsImportPromptedCell(timestamp, "middle"), failedWrites)
	last := strings.Replace(prompt, "<br></div>", "<br><p>last answer</p></div>", 1)
	other := geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:06 PM EDT", "other")
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_middle BEFORE INSERT ON messages
			WHEN NEW.content = 'middle' BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		return err
	}))
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(first, middle, other, last)), 0o644))
	initial, err := ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	require.Equal(t, 3, initial.Imported)
	require.Len(t, initial.Refusals, failedWrites)
	assert.Equal(t, RefusalTransient, initial.Refusals[0].Reason)

	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TRIGGER fail_middle")
		return err
	}))
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(last)), 0o644))
	reimport, err := ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	require.Len(t, reimport.Refusals, 1)
	assert.Equal(t, RefusalDiverged, reimport.Refusals[0].Reason)
	page, err := d.ListSessions(ctx, db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	var answers []string
	for _, session := range page.Sessions {
		messages, err := d.GetAllMessages(ctx, session.ID)
		require.NoError(t, err)
		if len(messages) == 2 {
			answers = append(answers, messages[1].Content)
		}
	}
	assert.ElementsMatch(t, []string{"first answer", "last answer"}, answers)
}

func TestImportGeminiAppsFailedMessageWrite(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	require.NoError(t, os.WriteFile(path, []byte(geminiAppsSinglePromptHTML()), 0o644))
	d := testDB(t)
	ctx := t.Context()
	_, err := ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	before, err := d.ListSessions(ctx, db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, before.Sessions, 1)
	id := before.Sessions[0].ID
	session, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	messages, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	_, err = d.PinMessage(ctx, id, messages[0].ID, nil)
	require.NoError(t, err)
	pins, err := d.GetPinnedMessageIDs(ctx, id)
	require.NoError(t, err)
	failMessageWrites(t, d)
	input := strings.ReplaceAll(sanitizedGeminiAppsImportHTML, "first answer", "updated answer")
	require.NoError(t, os.WriteFile(path, []byte(input), 0o644))
	stats, err := ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Errors)
	assert.Len(t, stats.Refusals, 2)
	for _, refusal := range stats.Refusals {
		assert.Equal(t, RefusalTransient, refusal.Reason)
	}
	after, err := d.ListSessions(ctx, db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	assert.Len(t, after.Sessions, 1)
	stored, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, session, stored)
	storedMessages, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, messages, storedMessages)
	storedPins, err := d.GetPinnedMessageIDs(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, pins, storedPins)
}

func TestImportGeminiAppsReportsTrashedSession(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "activity.html"), []byte(geminiAppsSinglePromptHTML()), 0o644))
	d := testDB(t)
	_, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	id := page.Sessions[0].ID
	require.NoError(t, d.SoftDeleteSession(t.Context(), id))
	stats, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Errors)
	assert.Equal(t, []ImportRefusal{{SessionID: id, Reason: RefusalTrashed}}, stats.Refusals)
}

func TestImportGeminiAppsTakeoutFixture(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "gemini-apps", "MyActivity.html"))
	require.NoError(t, err)
	root := t.TempDir()
	activityDir := filepath.Join(root, "Takeout", "My Activity", "Gemini Apps")
	require.NoError(t, os.MkdirAll(activityDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(activityDir, "MyActivity.html"), fixture, 0o644))

	d := testDB(t)
	stats, err := ImportGeminiApps(t.Context(), d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, stats.Imported)
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Errors)

	page, err := d.ListSessions(t.Context(), db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 3)
	var haiku *db.Session
	for i := range page.Sessions {
		if page.Sessions[i].FirstMessage != nil && *page.Sessions[i].FirstMessage == "Write a haiku about rain.\nKeep it short." {
			haiku = &page.Sessions[i]
		}
	}
	require.NotNil(t, haiku)
	messages, err := d.GetAllMessages(t.Context(), haiku.ID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "user", messages[0].Role)
	assert.Equal(t, "assistant", messages[1].Role)
	assert.Equal(t, "Soft rain on the roof\nthe gutters hum their one song\nmorning smells of earth", messages[1].Content)
}

func TestGeminiTakeoutDoesNotChangeResponseLatency(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	chat := `[{"uuid":"chat","name":"Chat","created_at":"2025-01-02T09:00:00Z","updated_at":"2025-01-02T09:01:00Z","chat_messages":[{"uuid":"u","sender":"human","text":"Hello","created_at":"2025-01-02T09:00:00Z"},{"uuid":"a","sender":"assistant","text":"Hello","created_at":"2025-01-02T09:01:00Z"}]}]`
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(chat), nil)
	require.NoError(t, err)
	root := t.TempDir()
	path := filepath.Join(root, "MyActivity.html")
	var cells strings.Builder
	for _, minute := range []string{"01", "02", "03", "04", "05"} {
		cells.WriteString(geminiAppsImportPromptedCell("Jan 2, 2025, 3:"+minute+":00 PM UTC", "prompt"))
	}
	wrap := func(s string) []byte {
		return []byte(`<!doctype html><html><head><title>My Activity History</title></head><body>` + s + `</body></html>`)
	}
	require.NoError(t, os.WriteFile(path, wrap(cells.String()), 0o644))
	stats, err := ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 5, stats.Imported)
	check := func() {
		t.Helper()
		v, err := d.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		assert.InDelta(t, 60.0, v.Overall.FirstResponseSec.P50, 0)
		assert.InDelta(t, 60.0, v.Overall.FirstResponseSec.P90, 0)
		assert.InDelta(t, 60.0, v.Overall.TurnCycleSec.P50, 0)
		stats, err := d.GetSessionStats(ctx, db.StatsFilter{Since: "2025-01-01", Until: "2025-01-03", IncludeOneShot: true})
		require.NoError(t, err)
		assert.InDelta(t, 60.0, stats.Velocity.FirstResponseSeconds.P50, 0)
	}
	check()
	updatedCells := strings.ReplaceAll(cells.String(), `</div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption">`, `<p>Detailed response.</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption">`)
	require.NoError(t, os.WriteFile(path, wrap(updatedCells), 0o644))
	stats, err = ImportGeminiApps(ctx, d, root, nil)
	require.NoError(t, err)
	assert.Equal(t, 5, stats.Updated)
	sessions, err := d.ListSessions(ctx, db.SessionFilter{Agent: "gemini-apps"})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 5)
	for _, session := range sessions.Sessions {
		messages, err := d.GetAllMessages(ctx, session.ID)
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, "Detailed response.", messages[1].Content)
		assert.Equal(t, messages[0].Timestamp, messages[1].Timestamp)
	}
	check()
}

func TestImportGeminiAppsRefreshesRenderedPrompt(t *testing.T) {
	d := testDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "activity.html")
	write := func(prompt, answer string) ImportStats {
		t.Helper()
		cell := geminiAppsImportPromptedCell("Jan 2, 2025, 3:04:05 PM EDT", prompt)
		cell = strings.Replace(cell, "<br></div>", "<br><p>"+answer+"</p></div>", 1)
		require.NoError(t, os.WriteFile(path, []byte(geminiAppsImportDocument(cell)), 0o644))
		stats, err := ImportGeminiApps(t.Context(), d, root, nil)
		require.NoError(t, err)
		require.Zero(t, stats.Errors)
		return stats
	}
	// Earlier versions separated cells and list items with blank lines.
	require.Equal(t, 1, write("A<br><br>B<br><br>one<br><br>two", "old").Imported)
	prompt := "<table><tr><td></td><td>A</td><td>B</td></tr></table><ol><li>one</li><li>two</li></ol>"
	require.Equal(t, 1, write(prompt, "new").Updated)
	require.Equal(t, 1, write(prompt, "new").Skipped)
	ids := geminiAppsSessionIDs(t, d)
	require.Len(t, ids, 1)
	for id := range ids {
		msgs, err := d.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, []string{"\u200b\tA\tB\none\ntwo", "new"}, messageContents(msgs))
	}
}
