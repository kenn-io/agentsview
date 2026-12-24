package sync_test

import (
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestOpenClawShortenedLegacySourcePreservesArchive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		remote bool
	}{
		{name: "full sync"},
		{name: "changed path"},
		{name: "single session"},
		{name: "remote changed path", remote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, other := t.TempDir(), t.TempDir()
			path := filepath.Join(root, "main", "sessions", "shortened.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			const shortened = `{"type":"session","version":3,"id":"shortened","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question","timestamp":"2026-09-22T10:00:01Z"}}
`
			const complete = shortened + `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":"saved response","timestamp":"2026-09-22T10:00:02Z"}}
`
			require.NoError(t, os.WriteFile(path, []byte(complete), 0o600))
			base := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(path, base, base))
			database := dbtest.OpenTestDB(t)
			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root, other}},
				Machine:   "local",
			}
			sessionID := "openclaw:main:shortened"
			if tc.remote {
				cfg.IDPrefix = "host~"
				cfg.PathRewriter = func(path string) string { return "host:" + path }
				cfg.StoredPathResolver = func(path string) (string, bool) { return strings.CutPrefix(path, "host:") }
				sessionID = "host~" + sessionID
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			require.NoError(t, os.WriteFile(path, []byte(shortened), 0o600))
			shortenedAt := base.Add(time.Hour)
			require.NoError(t, os.Chtimes(path, shortenedAt, shortenedAt))
			switch tc.name {
			case "full sync":
				stats := engine.SyncAll(t.Context(), nil)
				require.False(t, stats.Aborted)
				require.Zero(t, stats.Failed)
			case "single session":
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
			default:
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			}
			assertMessageContent(t, database, sessionID, "saved question", "saved response")
			session, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 2, session.MessageCount)
			assert.Equal(t, 1, session.UserMessageCount)

			// A preferred different source is still an authoritative replacement.
			replacement := filepath.Join(other, "main", "sessions", "shortened.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(replacement), 0o755))
			require.NoError(t, os.WriteFile(replacement,
				[]byte(strings.Replace(shortened, "saved question", "replacement question", 1)), 0o600))
			replacedAt := base.Add(2 * time.Hour)
			require.NoError(t, os.Chtimes(replacement, replacedAt, replacedAt))
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{replacement}))
			assertMessageContent(t, database, sessionID, "replacement question")
			session, err = database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 1, session.MessageCount)
			assert.Equal(t, 1, session.UserMessageCount)
			if tc.remote {
				replacement = cfg.PathRewriter(replacement)
			}
			assert.Equal(t, replacement, database.GetSessionFilePath(t.Context(), sessionID))
		})
	}
}

func TestReconcileWatchRootsOpenClawRanksAcrossRoots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		firstSuffix  string
		preferredAge time.Duration
	}{
		{name: "live beats archive", firstSuffix: ".deleted.2026-09-22T10-00-00.000Z", preferredAge: -time.Hour},
		{name: "newer live copy", preferredAge: time.Hour},
		{name: "equal timestamps use path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			first, preferred := filepath.Join(root, "z-first"), filepath.Join(root, "a-preferred")
			firstPath := filepath.Join(first, "main", "sessions", "duplicate.jsonl"+tc.firstSuffix)
			preferredPath := filepath.Join(preferred, "main", "sessions", "duplicate.jsonl")
			for _, path := range []string{firstPath, preferredPath} {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(`{"type":"session","version":3,"id":"duplicate","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question","timestamp":"2026-09-22T10:00:01Z"}}
`), 0o600))
			}
			base := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(firstPath, base, base))
			preferredTime := base.Add(tc.preferredAge)
			require.NoError(t, os.Chtimes(preferredPath, preferredTime, preferredTime))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {first, preferred}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{first, preferred}, false))
			assert.Equal(t, preferredPath, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
		})
	}
}

func TestOpenClawSQLiteInlineImageUpgradeWithStrippedNavigation(t *testing.T) {
	t.Parallel()
	const (
		id            = "image-upgrade"
		sessionID     = "openclaw:main:" + id
		legacyCaption = "Screenshot: workspace"
		png           = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jX8sAAAAASUVORK5CYII="
		resultStart   = `{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[`
	)
	imageBytes, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)

	for _, tc := range []struct {
		name         string
		policy       config.ToolResultImages
		archive      config.ArchiveContent
		blocked      []string
		previousUser bool
		replaceText  bool
		stripResult  bool
	}{
		{name: "keep", policy: config.ToolResultImagesKeep},
		{name: "offload", policy: config.ToolResultImagesOffload},
		{name: "missing archived message", policy: config.ToolResultImagesKeep, previousUser: true},
		{name: "changed caption", policy: config.ToolResultImagesKeep, replaceText: true},
		{name: "transcripts", archive: config.ArchiveContentTranscripts},
		{name: "blocked read", blocked: []string{"Read"}},
		{name: "transcripts changed caption length", archive: config.ArchiveContentTranscripts, replaceText: true},
		{name: "blocked read missing result", blocked: []string{"Read"}, stripResult: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
			source, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, source.Close()) })

			execSQL := func(query string, args ...any) {
				t.Helper()
				_, err := source.ExecContext(t.Context(), query, args...)
				require.NoError(t, err)
			}
			execSQL(`CREATE TABLE transcript_events (
				session_id TEXT NOT NULL, seq INTEGER NOT NULL, event_json TEXT,
				created_at INTEGER NOT NULL, event_zstd BLOB, navigation_json TEXT,
				PRIMARY KEY (session_id, seq)
			) STRICT`)
			execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
				(?, 0, ?, 1700000000000, NULL), (?, 1, NULL, 1700000000001, ?),
				(?, 2, ?, 1700000000002, NULL), (?, 3, ?, 1700000000003, NULL)`,
				id, `{"type":"session","version":3,"id":"image-upgrade","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				id, `{"version":1,"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[]}}}`,
				id, `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_img","name":"read","arguments":{"path":"img.png"}}]}}`,
				id, resultStart+`{"type":"text","text":"Screenshot: "},{"type":"text","text":"workspace"}]}}`,
			)
			if tc.previousUser {
				execSQL(`UPDATE transcript_events SET event_json = ? WHERE session_id = ? AND seq = 1`,
					`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"previously archived prompt"}}`, id)
			}

			database := dbtest.OpenTestDB(t)
			assetsDir := t.TempDir()
			database.SetAssetsDir(assetsDir)
			database.SetToolResultImages(tc.policy)
			cfg := sync.EngineConfig{
				AgentDirs:               map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:                 "local",
				ToolResultImages:        tc.policy,
				AssetsDir:               assetsDir,
				ArchiveContent:          tc.archive,
				BlockedResultCategories: tc.blocked,
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			const appended = "appended after screenshot"
			getCall := func(wantAppended bool) db.ToolCall {
				t.Helper()
				msgs := fetchMessages(t, database, sessionID)
				wantCount := 1
				if tc.previousUser {
					wantCount++
				}
				if wantAppended {
					wantCount++
				}
				require.Len(t, msgs, wantCount)
				if tc.previousUser {
					assert.Equal(t, "previously archived prompt", msgs[0].Content)
				}
				if wantAppended {
					assert.Equal(t, appended, msgs[len(msgs)-1].Content)
				}
				calls := toolCallsOf(msgs)
				require.Len(t, calls, 1)
				return calls[0]
			}
			redacted := tc.archive.OmitsToolContent() || len(tc.blocked) > 0
			legacy := getCall(false)
			if redacted {
				require.Empty(t, legacy.ResultContent)
				legacyLength := len(legacyCaption)
				if len(tc.blocked) > 0 {
					legacyLength++ // The original parser joined caption blocks with a newline.
				}
				require.Equal(t, legacyLength, legacy.ResultContentLength)
			} else {
				require.Equal(t, legacyCaption, legacy.ResultContent)
			}
			require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 252))
			if tc.previousUser {
				execSQL(`UPDATE transcript_events SET event_json = NULL WHERE session_id = ? AND seq = 1`, id)
			}
			caption := "workspace"
			if tc.replaceText {
				caption = "other workspace"
			}
			if tc.stripResult {
				execSQL(`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = ? AND seq = 3`,
					`{"version":1,"model":`+resultStart+`]}}}`, id)
			} else {
				execSQL(`UPDATE transcript_events SET event_json = ? WHERE session_id = ? AND seq = 3`,
					resultStart+`{"type":"text","text":"Screenshot: "},{"type":"image","mimeType":"image/png","data":"`+png+
						`"},{"type":"text","text":"`+caption+`"}]}}`, id)
			}
			execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 4, ?, 1700000000004)`,
				id, `{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"`+appended+`"}}`)

			stats := engine.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted)
			require.Zero(t, stats.Failed)

			preserve := tc.previousUser || tc.replaceText || tc.stripResult
			call := getCall(!preserve)
			if preserve {
				assert.Equal(t, legacy.ResultContent, call.ResultContent)
				assert.Equal(t, legacy.ResultContentLength, call.ResultContentLength)
				return
			}
			assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), sessionID))
			if redacted {
				assert.Empty(t, call.ResultContent)
				assert.Greater(t, call.ResultContentLength, legacy.ResultContentLength)
				return
			}
			result := call.ResultContent
			assert.Contains(t, result, `"text":"Screenshot: "`)
			assert.Contains(t, result, `"text":"workspace"`)
			require.Len(t, db.RetainedToolResultImages(result), 1)
			got, err := db.ReadRetainedImage(t.Context(), result, 0, assetsDir, 1024)
			require.NoError(t, err)
			assert.Equal(t, imageBytes, got)
		})
	}
}

func TestOpenClawSQLiteInlineImageUpgradeKeepsEscapedControlCaption(t *testing.T) {
	t.Parallel()
	const (
		id            = "control-caption"
		sessionID     = "openclaw:main:" + id
		legacyCaption = "Screenshot: workspace"
		png           = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	)
	imageBytes, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)

	root := t.TempDir()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	source, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, source.Close()) })
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := source.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	execSQL(`CREATE TABLE transcript_events (
		session_id TEXT NOT NULL, seq INTEGER NOT NULL, event_json TEXT,
		created_at INTEGER NOT NULL, event_zstd BLOB, navigation_json TEXT,
		PRIMARY KEY (session_id, seq)
	) STRICT`)
	// The caption carries a bell rune that OpenClaw stores as a JSON escape;
	// the write path strips it from archived text, so the stored caption
	// reads "Screenshot: workspace" while parsed blocks decode the escape.
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
		(?, 0, ?, 1700000000000, NULL), (?, 1, NULL, 1700000000001, ?),
		(?, 2, ?, 1700000000002, NULL), (?, 3, ?, 1700000000003, NULL)`,
		id, `{"type":"session","version":3,"id":"control-caption","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		id, `{"version":1,"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[]}}}`,
		id, `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_img","name":"read","arguments":{"path":"img.png"}}]}}`,
		id, `{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[{"type":"text","text":"Screenshot: \u0007"},{"type":"text","text":"workspace"}]}}`,
	)

	database := dbtest.OpenTestDB(t)
	assetsDir := t.TempDir()
	database.SetAssetsDir(assetsDir)
	database.SetToolResultImages(config.ToolResultImagesKeep)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:        map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:          "local",
		ToolResultImages: config.ToolResultImagesKeep,
		AssetsDir:        assetsDir,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	msgs := fetchMessages(t, database, sessionID)
	calls := toolCallsOf(msgs)
	require.Len(t, calls, 1)
	require.Equal(t, legacyCaption, calls[0].ResultContent)

	require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 252))
	execSQL(`UPDATE transcript_events SET event_json = ? WHERE session_id = ? AND seq = 3`,
		`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[{"type":"text","text":"Screenshot: \u0007"},{"type":"image","mimeType":"image/png","data":"`+png+`"},{"type":"text","text":"workspace"}]}}`, id)
	const appended = "appended after screenshot"
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 4, ?, 1700000000004)`,
		id, `{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"`+appended+`"}}`)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)

	msgs = fetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	require.Equal(t, appended, msgs[len(msgs)-1].Content)
	calls = toolCallsOf(msgs)
	require.Len(t, calls, 1)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), sessionID))
	result := calls[0].ResultContent
	assert.Contains(t, result, `"text":"Screenshot: \u0007"`)
	assert.Contains(t, result, `"text":"workspace"`)
	require.Len(t, db.RetainedToolResultImages(result), 1)
	got, err := db.ReadRetainedImage(t.Context(), result, 0, assetsDir, 1024)
	require.NoError(t, err)
	assert.Equal(t, imageBytes, got)
}

func TestOpenClawSQLiteInlineImageUpgradeKeepsLegacyImageJSONArchive(t *testing.T) {
	t.Parallel()
	const (
		id        = "legacy-image-json"
		sessionID = "openclaw:main:" + id
		png       = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	)
	nested := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`
	native := `{"type":"image","mimeType":"image/png","data":"` + png + `"}`
	// What a pre-normalization build stored: the nested image decoded and
	// the native image omitted.
	legacy := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,` + png +
		`","type":"input_image"},{"text":"workspace","type":"text"}]`
	// What the current parser stores: both images normalized.
	full := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,` + png +
		`","type":"input_image"},{"image_url":"data:image/png;base64,` + png +
		`","type":"input_image"},{"text":"workspace","type":"text"}]`
	imageBytes, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)

	root := t.TempDir()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	source, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, source.Close()) })
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := source.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	execSQL(`CREATE TABLE transcript_events (
		session_id TEXT NOT NULL, seq INTEGER NOT NULL, event_json TEXT,
		created_at INTEGER NOT NULL, event_zstd BLOB, navigation_json TEXT,
		PRIMARY KEY (session_id, seq)
	) STRICT`)
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
		(?, 0, ?, 1700000000000, NULL), (?, 1, NULL, 1700000000001, ?),
		(?, 2, ?, 1700000000002, NULL), (?, 3, ?, 1700000000003, NULL)`,
		id, `{"type":"session","version":3,"id":"legacy-image-json","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		id, `{"version":1,"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[]}}}`,
		id, `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_img","name":"read","arguments":{"path":"img.png"}}]}}`,
		id, `{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[{"type":"text","text":"Screenshot: "},`+nested+","+native+`,{"type":"text","text":"workspace"}]}}`,
	)

	database := dbtest.OpenTestDB(t)
	assetsDir := t.TempDir()
	database.SetAssetsDir(assetsDir)
	database.SetToolResultImages(config.ToolResultImagesKeep)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:        map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:          "local",
		ToolResultImages: config.ToolResultImagesKeep,
		AssetsDir:        assetsDir,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate an archive written before native image normalization: the
	// stored body keeps the nested image and omits the native one.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE tool_calls SET result_content = ?, result_content_length = ?
			 WHERE session_id = ? AND tool_use_id = 'call_img'`,
			legacy, len(legacy), sessionID)
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 257))

	const appended = "appended after screenshot"
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 4, ?, 1700000000004)`,
		id, `{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"`+appended+`"}}`)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)

	msgs := fetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	require.Equal(t, appended, msgs[len(msgs)-1].Content)
	calls := toolCallsOf(msgs)
	require.Len(t, calls, 1)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), sessionID))
	assert.Equal(t, full, calls[0].ResultContent)
	require.Len(t, db.RetainedToolResultImages(calls[0].ResultContent), 2)
	got, err := db.ReadRetainedImage(t.Context(), calls[0].ResultContent, 0, assetsDir, 1024)
	require.NoError(t, err)
	assert.Equal(t, imageBytes, got)
}

func TestOpenClawSQLiteInlineImageUpgradeRecoversUnblockedWithheldResult(t *testing.T) {
	t.Parallel()
	const (
		id        = "unblocked-withheld"
		sessionID = "openclaw:main:" + id
		caption   = "Screenshot: workspace"
		png       = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	)
	// What the current parser stores with the category unblocked.
	full := `[{"text":"Screenshot: ","type":"text"},{"image_url":"data:image/png;base64,` + png +
		`","type":"input_image"},{"text":"workspace","type":"text"}]`
	imageBytes, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)

	root := t.TempDir()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	source, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, source.Close()) })
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := source.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	execSQL(`CREATE TABLE transcript_events (
		session_id TEXT NOT NULL, seq INTEGER NOT NULL, event_json TEXT,
		created_at INTEGER NOT NULL, event_zstd BLOB, navigation_json TEXT,
		PRIMARY KEY (session_id, seq)
	) STRICT`)
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
		(?, 0, ?, 1700000000000, NULL), (?, 1, NULL, 1700000000001, ?),
		(?, 2, ?, 1700000000002, NULL), (?, 3, ?, 1700000000003, NULL)`,
		id, `{"type":"session","version":3,"id":"unblocked-withheld","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		id, `{"version":1,"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[]}}}`,
		id, `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_img","name":"read","arguments":{"path":"img.png"}}]}}`,
		id, `{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[{"type":"text","text":"Screenshot: "},{"type":"image","mimeType":"image/png","data":"`+png+`"},{"type":"text","text":"workspace"}]}}`,
	)

	database := dbtest.OpenTestDB(t)
	assetsDir := t.TempDir()
	database.SetAssetsDir(assetsDir)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate an archive written by an older build with the category
	// blocked: the body was withheld and only the caption length remained.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE tool_calls SET result_content = '', result_content_length = ?
			 WHERE session_id = ? AND tool_use_id = 'call_img'`,
			len(caption), sessionID)
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 257))

	const appended = "appended after screenshot"
	execSQL(`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, 4, ?, 1700000000004)`,
		id, `{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"`+appended+`"}}`)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)

	msgs := fetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	require.Equal(t, appended, msgs[len(msgs)-1].Content)
	calls := toolCallsOf(msgs)
	require.Len(t, calls, 1)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), sessionID))
	assert.Equal(t, full, calls[0].ResultContent)
	require.Len(t, db.RetainedToolResultImages(calls[0].ResultContent), 1)
	got, err := db.ReadRetainedImage(t.Context(), calls[0].ResultContent, 0, assetsDir, 1024)
	require.NoError(t, err)
	assert.Equal(t, imageBytes, got)
}

func TestOpenClawSQLiteStrippedNavigationPreservesArchivedTextAndAllowsInitialMixed(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sync func(t *testing.T, engine *sync.Engine, dbPath, sessionID string)
	}{
		{
			name: "full sync",
			sync: func(t *testing.T, engine *sync.Engine, _, _ string) {
				t.Helper()
				stats := engine.SyncAll(t.Context(), nil)
				require.False(t, stats.Aborted, "sync aborted: %+v", stats)
				require.Zero(t, stats.Failed)
			},
		},
		{
			name: "changed path",
			sync: func(t *testing.T, engine *sync.Engine, dbPath, _ string) {
				t.Helper()
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
			},
		},
		{
			name: "single session",
			sync: func(t *testing.T, engine *sync.Engine, _, sessionID string) {
				t.Helper()
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

			execSQL := func(query string, args ...any) {
				sqlDB, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				defer sqlDB.Close()
				_, err = sqlDB.ExecContext(t.Context(), query, args...)
				require.NoError(t, err)
			}

			execSQL(`
				CREATE TABLE transcript_events (
					session_id TEXT NOT NULL,
					seq INTEGER NOT NULL,
					event_json TEXT,
					created_at INTEGER NOT NULL,
					event_zstd BLOB,
					navigation_json TEXT,
					PRIMARY KEY (session_id, seq)
				) STRICT
			`)
			for seq, raw := range []string{
				`{"type":"session","version":3,"id":"strip-test","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question one","timestamp":"2026-09-22T10:00:01Z"}}`,
				`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":10,"output":25},"content":[{"type":"text","text":"saved reply two"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
				`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
				`{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"/workspace/project-a"}]}}`,
			} {
				execSQL(
					`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('strip-test', ?, ?, ?)`,
					seq, raw, 1_700_000_000_000+int64(seq),
				)
			}
			// Include a separate session whose initial import already contains
			// a pre-stripped metadata-only navigation_json row alongside a full message,
			// plus an intact session that will receive legitimate edits and deletes.
			execSQL(
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
					('initial-mixed', 0, ?, 1700000000000, NULL),
					('initial-mixed', 1, NULL, 1700000000001, ?),
					('initial-mixed', 2, ?, 1700000000002, NULL)`,
				`{"type":"session","version":3,"id":"initial-mixed","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				`{"version":1,"model":{"type":"message","id":"im1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user"}}}`,
				`{"type":"message","id":"im2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"initial visible reply"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
			)
			for seq, raw := range []string{
				`{"type":"session","version":3,"id":"editable","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				`{"type":"message","id":"e1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"original three"}}`,
				`{"type":"message","id":"e2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"ephemeral four"}]}}`,
			} {
				execSQL(
					`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('editable', ?, ?, ?)`,
					seq, raw, 1_700_000_000_000+int64(seq),
				)
			}

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			stats := engine.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
			require.Zero(t, stats.Failed)

			const sid = "openclaw:main:strip-test"
			assertMessageContent(t, database, "openclaw:main:initial-mixed", "initial visible reply")

			// Strip seq=1 (omitted user), seq=2 (usage-only assistant with a
			// differing outer timestamp), and seq=4 (toolResult) in strip-test.
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, event_zstd = NULL, navigation_json = ? WHERE session_id = 'strip-test' AND seq = 1`,
				`{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-22T10:00:01Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:59Z","message":{"role":"user","timestamp":"2026-09-22T10:00:01Z"}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, event_zstd = NULL, navigation_json = ? WHERE session_id = 'strip-test' AND seq = 2`,
				`{"version":1,"model":{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:58Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":10,"output":25},"content":[]}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, event_zstd = NULL, navigation_json = ? WHERE session_id = 'strip-test' AND seq = 4`,
				`{"version":1,"model":{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","toolCallId":"call_1","content":[]}}}`,
			)
			tc.sync(t, engine, dbPath, sid)

			msgs, err := database.GetMessages(t.Context(), sid, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, msgs, 3)
			assert.Equal(t, "saved question one", msgs[0].Content)
			assert.Equal(t, "saved reply two", msgs[1].Content)
			assert.False(t, msgs[1].IsSystem, "preserved assistant text must remain visible")
			require.Len(t, msgs[2].ToolCalls, 1)
			assert.Equal(t, "/workspace/project-a", msgs[2].ToolCalls[0].ResultContent)

			// Appending a new turn to initial-mixed still syncs cleanly even
			// though seq=1 remains a pre-stripped navigation_json row.
			execSQL(
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('initial-mixed', 3, ?, 1700000000003)`,
				`{"type":"message","id":"im3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"user","content":"follow-up turn"}}`,
			)
			tc.sync(t, engine, dbPath, "openclaw:main:initial-mixed")
			assertMessageContent(t, database, "openclaw:main:initial-mixed", "initial visible reply", "follow-up turn")

			// Legitimate edits and deletes still apply when no stripped navigation rows exist.
			execSQL(
				`UPDATE transcript_events SET event_json = ? WHERE session_id = 'editable' AND seq = 1`,
				`{"type":"message","id":"e1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"edited three"}}`,
			)
			execSQL(`DELETE FROM transcript_events WHERE session_id = 'editable' AND seq = 2`)
			tc.sync(t, engine, dbPath, "openclaw:main:editable")
			assertMessageContent(t, database, "openclaw:main:editable", "edited three")
		})
	}
}

func TestOpenClawSQLiteSameTimestampAndMultiResultStrippingPreserveArchive(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	execSQL := func(query string, args ...any) {
		sqlDB, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		defer sqlDB.Close()
		_, err = sqlDB.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}

	execSQL(`
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			navigation_json TEXT,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)
	for seq, raw := range []string{
		`{"type":"session","version":3,"id":"same-ts","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"prompt"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"earlier archived reply"}]}}`,
		`{"type":"message","id":"a2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"later original reply"}]}}`,
	} {
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('same-ts', ?, ?, ?)`,
			seq, raw, 1_700_000_000_000+int64(seq),
		)
	}
	for seq, raw := range []string{
		`{"type":"session","version":3,"id":"multi-res","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"run"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"make"}}]}}`,
		`{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"early verbose partial output longer than final"}]}}`,
		`{"type":"message","id":"r2","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"final ok"}]}}`,
	} {
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('multi-res', ?, ?, ?)`,
			seq, raw, 1_700_000_000_000+int64(seq),
		)
	}
	for seq, raw := range []string{
		`{"type":"session","version":3,"id":"spaced-empty-res","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"check"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_spaced","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
		`{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_spaced","content":[{"type":"text","text":"/workspace/project-a"}]}}`,
	} {
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('spaced-empty-res', ?, ?, ?)`,
			seq, raw, 1_700_000_000_000+int64(seq),
		)
	}

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)

	// Same-timestamp earlier assistant stripped to usage-only while later
	// assistant is edited to match earlier text.
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'same-ts' AND seq = 2`,
		`{"version":1,"model":{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":10,"output":20},"content":[]}}}`,
	)
	execSQL(
		`UPDATE transcript_events SET event_json = ? WHERE session_id = 'same-ts' AND seq = 3`,
		`{"type":"message","id":"a2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"earlier archived reply"}]}}`,
	)

	// Later toolResult for call_1 stripped without toolCallId while earlier longer
	// partial result stays intact.
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'multi-res' AND seq = 4`,
		`{"version":1,"model":{"type":"message","id":"r2","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","content":[]}}}`,
	)

	// Sole stripped row is a whitespace-formatted empty array `[ ]`.
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'spaced-empty-res' AND seq = 3`,
		`{"version":1,"model":{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_spaced","content":[ ]}}}`,
	)

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)

	assertMessageContent(t, database, "openclaw:main:same-ts",
		"prompt",
		"earlier archived reply",
		"later original reply",
	)

	msgs, err := database.GetMessages(t.Context(), "openclaw:main:multi-res", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "final ok", msgs[1].ToolCalls[0].ResultContent)

	spacedMsgs, err := database.GetMessages(t.Context(), "openclaw:main:spaced-empty-res", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, spacedMsgs, 2)
	require.Len(t, spacedMsgs[1].ToolCalls, 1)
	assert.Equal(t, "/workspace/project-a", spacedMsgs[1].ToolCalls[0].ResultContent)
}

func TestOpenClawSQLiteStrippedRestorationEnforcesBlockedResultCategories(
	t *testing.T,
) {
	t.Parallel()
	for _, mode := range []string{"full sync", "rebuild"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

			execSQL := func(query string, args ...any) {
				sqlDB, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				defer sqlDB.Close()
				_, err = sqlDB.ExecContext(t.Context(), query, args...)
				require.NoError(t, err)
			}

			execSQL(`
				CREATE TABLE transcript_events (
					session_id TEXT NOT NULL,
					seq INTEGER NOT NULL,
					event_json TEXT,
					created_at INTEGER NOT NULL,
					event_zstd BLOB,
					navigation_json TEXT,
					PRIMARY KEY (session_id, seq)
				) STRICT
			`)
			const (
				wholeBashOut = "secret whole-message bash output"
				wholeReadOut = "allowed whole-message read output"
				resBashOut   = "secret stripped-result bash output"
			)
			for seq, raw := range []string{
				`{"type":"session","version":3,"id":"blocked-cat","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"inspect"}}`,
				`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_bash_whole","name":"bash","arguments":{"cmd":"env"}},{"type":"toolCall","id":"call_read_whole","name":"read","arguments":{"path":"README.md"}}]}}`,
				`{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_bash_whole","content":[{"type":"text","text":"` + wholeBashOut + `"}]}}`,
				`{"type":"message","id":"r2","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","toolCallId":"call_read_whole","content":[{"type":"text","text":"` + wholeReadOut + `"}]}}`,
				`{"type":"message","id":"a2","timestamp":"2026-09-22T10:00:05Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_bash_res","name":"bash","arguments":{"cmd":"id"}}]}}`,
				`{"type":"message","id":"r3","timestamp":"2026-09-22T10:00:06Z","message":{"role":"toolResult","toolCallId":"call_bash_res","content":[{"type":"text","text":"` + resBashOut + `"}]}}`,
			} {
				execSQL(
					`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('blocked-cat', ?, ?, ?)`,
					seq, raw, 1_700_000_000_000+int64(seq),
				)
			}

			// Initial sync with no blocked categories archives all tool outputs.
			database := dbtest.OpenTestDB(t)
			initialEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:   "local",
			})
			stats := initialEngine.SyncAll(t.Context(), nil)
			initialEngine.Close()
			require.False(t, stats.Aborted)
			require.Zero(t, stats.Failed)

			// Strip whole assistant seq=2 plus toolResult rows seq=3, 4, 6.
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'blocked-cat' AND seq = 2`,
				`{"version":1,"model":{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[]}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'blocked-cat' AND seq = 3`,
				`{"version":1,"model":{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_bash_whole","content":[]}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'blocked-cat' AND seq = 4`,
				`{"version":1,"model":{"type":"message","id":"r2","timestamp":"2026-09-22T10:00:04Z","message":{"role":"toolResult","toolCallId":"call_read_whole","content":[]}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'blocked-cat' AND seq = 6`,
				`{"version":1,"model":{"type":"message","id":"r3","timestamp":"2026-09-22T10:00:06Z","message":{"role":"toolResult","toolCallId":"call_bash_res","content":[]}}}`,
			)

			// Now block Bash and run either full sync or rebuild.
			blockedEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs:               map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:                 "local",
				BlockedResultCategories: []string{"Bash"},
			})
			t.Cleanup(blockedEngine.Close)

			if mode == "rebuild" {
				stats = blockedEngine.ResyncAll(t.Context(), nil)
			} else {
				stats = blockedEngine.SyncAll(t.Context(), nil)
			}
			require.False(t, stats.Aborted)
			require.Zero(t, stats.Failed)

			const sid = "openclaw:main:blocked-cat"
			msgs, err := database.GetMessages(t.Context(), sid, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, msgs, 3)

			require.Len(t, msgs[1].ToolCalls, 2)
			assert.Empty(t, msgs[1].ToolCalls[0].ResultContent, "blocked Bash output on preserved message must be cleared")
			assert.Equal(t, len(wholeBashOut), msgs[1].ToolCalls[0].ResultContentLength)
			assert.Equal(t, wholeReadOut, msgs[1].ToolCalls[1].ResultContent, "unblocked Read output must remain preserved")
			assert.Equal(t, len(wholeReadOut), msgs[1].ToolCalls[1].ResultContentLength)

			require.Len(t, msgs[2].ToolCalls, 1)
			assert.Empty(t, msgs[2].ToolCalls[0].ResultContent, "blocked Bash output on stripped toolResult must be cleared")
			assert.Equal(t, len(resBashOut), msgs[2].ToolCalls[0].ResultContentLength)
		})
	}
}

func TestOpenClawSQLiteStrippedOnlyArchiveRebuildAndReducedToolCallAndOffload(
	t *testing.T,
) {
	t.Parallel()

	t.Run("rebuild containing only preserved stripped OpenClaw session succeeds", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

		execSQL := func(query string, args ...any) {
			sqlDB, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			defer sqlDB.Close()
			_, err = sqlDB.ExecContext(t.Context(), query, args...)
			require.NoError(t, err)
		}
		execSQL(`
			CREATE TABLE transcript_events (
				session_id TEXT NOT NULL,
				seq INTEGER NOT NULL,
				event_json TEXT,
				created_at INTEGER NOT NULL,
				event_zstd BLOB,
				navigation_json TEXT,
				PRIMARY KEY (session_id, seq)
			) STRICT
		`)
		for seq, raw := range []string{
			`{"type":"session","version":3,"id":"only-stripped","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
			`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved prompt"}}`,
			`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"saved answer"},{"type":"toolCall","id":"call-nav-1","name":"read","arguments":{"path":"README.md"}}]}}`,
		} {
			execSQL(
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('only-stripped', ?, ?, ?)`,
				seq, raw, 1_700_000_000_000+int64(seq),
			)
		}

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted)
		require.Zero(t, stats.Failed)

		// Reduce seq=2 to a navToolCall shape (name+id only, text and arguments dropped).
		execSQL(
			`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'only-stripped' AND seq = 2`,
			`{"version":1,"model":{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-nav-1","name":"read"}]}}}`,
		)

		// Rebuild with unchanged category/image policies must not abort even when
		// the only session in the archive is preserved.
		stats = engine.ResyncAll(t.Context(), nil)
		require.False(t, stats.Aborted, "rebuild aborted: %+v", stats)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetMessages(t.Context(), "openclaw:main:only-stripped", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "saved prompt", msgs[0].Content)
		assert.Contains(t, msgs[1].Content, "saved answer")
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.JSONEq(t, `{"path":"README.md"}`, msgs[1].ToolCalls[0].InputJSON)
		assert.Equal(t, "README.md", msgs[1].ToolCalls[0].FilePath)
	})

	t.Run("offload image policy allows appended messages alongside pre-stripped row", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		assetsDir := t.TempDir()
		dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

		execSQL := func(query string, args ...any) {
			sqlDB, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			defer sqlDB.Close()
			_, err = sqlDB.ExecContext(t.Context(), query, args...)
			require.NoError(t, err)
		}
		execSQL(`
			CREATE TABLE transcript_events (
				session_id TEXT NOT NULL,
				seq INTEGER NOT NULL,
				event_json TEXT,
				created_at INTEGER NOT NULL,
				event_zstd BLOB,
				navigation_json TEXT,
				PRIMARY KEY (session_id, seq)
			) STRICT
		`)
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
				('offload-mixed', 0, ?, 1700000000000, NULL),
				('offload-mixed', 1, NULL, 1700000000001, ?),
				('offload-mixed', 2, ?, 1700000000002, NULL),
				('offload-mixed', 3, ?, 1700000000003, NULL)`,
			`{"type":"session","version":3,"id":"offload-mixed","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
			`{"version":1,"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[]}}}`,
			`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_img","name":"read","arguments":{"path":"img.png"}}]}}`,
			`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_img","content":[{"type":"text","text":"[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,aGVsbG8=\"}]"}]}}`,
		)

		database := dbtest.OpenTestDB(t)
		database.SetAssetsDir(assetsDir)
		database.SetToolResultImages(config.ToolResultImagesOffload)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs:        map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
			Machine:          "local",
			ToolResultImages: config.ToolResultImagesOffload,
			AssetsDir:        assetsDir,
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted)
		require.Zero(t, stats.Failed)

		// Append a new user turn while the pre-stripped row and offloaded image stay.
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('offload-mixed', 4, ?, 1700000000004)`,
			`{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"appended after image offload"}}`,
		)
		stats = engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted)
		require.Zero(t, stats.Failed)

		msgs, err := database.GetMessages(t.Context(), "openclaw:main:offload-mixed", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[0].ToolCalls, 1)
		assert.Contains(t, msgs[0].ToolCalls[0].ResultContent, "agentsview_image")
		assert.Equal(t, "appended after image offload", msgs[1].Content)
	})

	t.Run("fully stripped session skips initial import and survives sync and rebuild", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

		execSQL := func(query string, args ...any) {
			sqlDB, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			defer sqlDB.Close()
			_, err = sqlDB.ExecContext(t.Context(), query, args...)
			require.NoError(t, err)
		}
		execSQL(`
			CREATE TABLE transcript_events (
				session_id TEXT NOT NULL,
				seq INTEGER NOT NULL,
				event_json TEXT,
				created_at INTEGER NOT NULL,
				event_zstd BLOB,
				navigation_json TEXT,
				PRIMARY KEY (session_id, seq)
			) STRICT
		`)
		// Seed one pre-stripped session with no usable message rows alongside
		// one normal session. Initial import must skip the pre-stripped session
		// instead of inserting an empty 0-message session row.
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
				('initial-empty-stripped', 0, ?, 1700000000000, NULL),
				('initial-empty-stripped', 1, NULL, 1700000000001, ?),
				('initial-empty-stripped', 2, NULL, 1700000000002, ?),
				('archived-then-all-stripped', 0, ?, 1700000000000, NULL),
				('archived-then-all-stripped', 1, ?, 1700000000001, NULL),
				('archived-then-all-stripped', 2, ?, 1700000000002, NULL)`,
			`{"type":"session","version":3,"id":"initial-empty-stripped","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
			`{"version":1,"report":{"kind":"canonical","entry":{"id":"ie1","timestamp":"2026-09-22T10:00:01Z","type":"message"}},"navigation":{"type":"message","id":"ie1","message":{"role":"user"}},"model":null}`,
			`{"version":1,"model":{"type":"message","id":"ie2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[]}}}`,
			`{"type":"session","version":3,"id":"archived-then-all-stripped","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
			`{"type":"message","id":"u1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"archived prompt"}}`,
			`{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"archived reply"}]}}`,
		)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		unrecoverable, err := database.GetSessionFull(t.Context(), "openclaw:main:initial-empty-stripped")
		require.NoError(t, err)
		assert.Nil(t, unrecoverable, "initial import must skip fully-stripped sessions with no archived history")

		assertMessageContent(t, database, "openclaw:main:archived-then-all-stripped",
			"archived prompt",
			"archived reply",
		)

		// Now strip ALL message rows in archived-then-all-stripped to omitted
		// metadata-only navigation_json placeholders (no usage, no tool calls),
		// so the parser emits zero messages with HasOpenClawStrippedNavigation.
		execSQL(
			`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'archived-then-all-stripped' AND seq = 1`,
			`{"version":1,"report":{"kind":"canonical","entry":{"id":"u1","timestamp":"2026-09-22T10:00:01Z","type":"message"}},"navigation":{"type":"message","id":"u1","message":{"role":"user"}},"model":null}`,
		)
		execSQL(
			`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'archived-then-all-stripped' AND seq = 2`,
			`{"version":1,"model":{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[]}}}`,
		)

		// Normal sync preserves the archived session.
		stats = engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted, "normal sync aborted: %+v", stats)
		require.Zero(t, stats.Failed)
		assertMessageContent(t, database, "openclaw:main:archived-then-all-stripped",
			"archived prompt",
			"archived reply",
		)

		// Rebuild containing ONLY the fully-stripped session (plus the skipped
		// initial-empty-stripped session) must succeed and preserve its archive.
		stats = engine.ResyncAll(t.Context(), nil)
		require.False(t, stats.Aborted, "rebuild aborted: %+v", stats)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		unrecoverable, err = database.GetSessionFull(t.Context(), "openclaw:main:initial-empty-stripped")
		require.NoError(t, err)
		assert.Nil(t, unrecoverable)

		assertMessageContent(t, database, "openclaw:main:archived-then-all-stripped",
			"archived prompt",
			"archived reply",
		)
	})

	t.Run("zero-argument navigation toolCall updates partial result and appends subsequent turns", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

		execSQL := func(query string, args ...any) {
			sqlDB, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			defer sqlDB.Close()
			_, err = sqlDB.ExecContext(t.Context(), query, args...)
			require.NoError(t, err)
		}
		execSQL(`
			CREATE TABLE transcript_events (
				session_id TEXT NOT NULL,
				seq INTEGER NOT NULL,
				event_json TEXT,
				created_at INTEGER NOT NULL,
				event_zstd BLOB,
				navigation_json TEXT,
				PRIMARY KEY (session_id, seq)
			) STRICT
		`)
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
				('empty-args-nav', 0, ?, 1700000000000, NULL),
				('empty-args-nav', 1, NULL, 1700000000001, ?),
				('empty-args-nav', 2, NULL, 1700000000002, ?)`,
			`{"type":"session","version":3,"id":"empty-args-nav","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
			`{"version":1,"model":{"type":"message","id":"a1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_status","name":"get_status","arguments":{}}]}}}`,
			`{"version":1,"model":{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"toolResult","toolCallId":"call_status","content":[{"type":"text","text":"running..."}]}}}`,
		)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted)
		require.Zero(t, stats.Failed)

		// Replace the partial tool result with the final result and append a new turn.
		execSQL(
			`UPDATE transcript_events SET navigation_json = ? WHERE session_id = 'empty-args-nav' AND seq = 2`,
			`{"version":1,"model":{"type":"message","id":"r1","timestamp":"2026-09-22T10:00:02Z","message":{"role":"toolResult","toolCallId":"call_status","content":[{"type":"text","text":"final status ok"}]}}}`,
		)
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('empty-args-nav', 3, ?, 1700000000003)`,
			`{"type":"message","id":"u2","timestamp":"2026-09-22T10:00:03Z","message":{"role":"user","content":"next turn after status"}}`,
		)

		stats = engine.SyncAll(t.Context(), nil)
		require.False(t, stats.Aborted)
		require.Zero(t, stats.Failed)

		msgs, err := database.GetMessages(t.Context(), "openclaw:main:empty-args-nav", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[0].ToolCalls, 1)
		assert.Equal(t, "final status ok", msgs[0].ToolCalls[0].ResultContent)
		assert.Equal(t, "next turn after status", msgs[1].Content)
	})
}
