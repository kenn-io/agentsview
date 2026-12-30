package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/imagetext"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/ocr"
)

func TestImageTextRespectsArchiveContent(t *testing.T) {
	logs := testutil.CaptureLog(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name                           string
		configContent, databaseContent config.ArchiveContent
		wantEnabled                    bool
	}{
		{"config transcripts", config.ArchiveContentTranscripts, config.ArchiveContentFull, true},
		{"archive transcripts", config.ArchiveContentFull, config.ArchiveContentTranscripts, true},
		{"config usage", config.ArchiveContentUsage, config.ArchiveContentFull, false},
		{"archive usage", config.ArchiveContentFull, config.ArchiveContentUsage, false},
		{"disabled", config.ArchiveContentFull, config.ArchiveContentFull, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			require.NoError(t, d.BackfillImageTextOccurrences(ctx))
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "one", Project: "demo", Agent: "test"}))
			content := "![image](data:image/png;base64,iVBORw0KGgppbWFnZQ==)\nquestion"
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Role: "user", Content: content}}))
			identity, err := ocr.NewIdentity("test", "model", "revision")
			require.NoError(t, err)
			require.NoError(t, d.SaveImageText(ctx, db.MarkdownAssetImages(content)[0].SHA256, identity, "invoice", false))
			d.SetArchiveContent(tc.databaseContent)
			cfg := config.Config{ArchiveContent: tc.configContent, ImageText: config.ImageTextConfig{Enabled: tc.name != "disabled"}}
			logs.Take()
			manager, err := setupImageText(ctx, cfg, d)
			require.NoError(t, err)
			if tc.wantEnabled {
				require.NotNil(t, manager)
			} else if cfg.ImageText.Enabled {
				require.Nil(t, manager)
				require.Contains(t, logs.String(), "image_text: disabled because archive_content is usage")
			} else {
				require.Nil(t, manager)
				require.Empty(t, logs.String())
			}
			var count int
			require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache`).Scan(&count))
			if tc.wantEnabled {
				require.Equal(t, 1, count)
			} else {
				require.Zero(t, count)
			}
		})
	}
}

type slowImageReader struct {
	ocr.Processor
	delay time.Duration
}

func (r slowImageReader) Process(_ context.Context, source ocr.Source) (ocr.Result, error) {
	defer source.Content.Close()
	<-time.After(r.delay)
	return ocr.Result{}, nil
}

func TestImageTextJobKeepsDaemonAwake(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		body := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage"))
		content := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"}]`, body)
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "one", Project: "demo", Agent: "test", MessageCount: 1}))
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
		manager, err := setupImageText(t.Context(), config.Config{ImageText: config.ImageTextConfig{Enabled: true, Endpoint: "http://127.0.0.1:1234/glmocr/parse"}}, d)
		require.NoError(t, err)
		manager.OnBattery = func() bool { return false }
		manager.Client = slowImageReader{manager.Client, 2 * time.Second}
		idled := make(chan time.Time, 1)
		tracker := server.NewIdleTracker(time.Second, func() { idled <- time.Now() })
		go tracker.Run(ctx)
		start := time.Now()
		require.NoError(t, (&imageTextRuntime{manager: manager}).job(tracker).Run(ctx))
		synctest.Wait()
		select {
		case at := <-idled:
			require.GreaterOrEqual(t, at.Sub(start), 2*time.Second)
		default:
			require.FailNow(t, "daemon did not idle after OCR")
		}
		policy, err := (config.ImageTextConfig{Enabled: true}).Policy()
		require.NoError(t, err)
		var processor string
		require.NoError(t, d.Reader().QueryRow(ctx, `SELECT processor FROM image_text_cache`).Scan(&processor))
		require.Equal(t, policy.Fingerprint(), processor)
	})
}

func imageTextJobFixture(t *testing.T, enabled bool, images int) *imageTextRuntime {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(dir, "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "one", Project: "demo", Agent: "test", MessageCount: images}))
	for i := range images {
		image := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "\x89PNG\r\n\x1a\n%d", i))
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Ordinal: i, Role: "user", Content: "![image](data:image/png;base64," + image + ")\nquestion"}}))
	}
	data := fmt.Appendf(nil, "[image_text]\nenabled = %t\nendpoint = 'http://127.0.0.1:1234/glmocr/parse'\n", enabled)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), data, 0o600))
	cfg, err := config.LoadReadOnlyAt(dir)
	require.NoError(t, err)
	r, err := newImageTextRuntime(cfg, d)
	require.NoError(t, err)
	return r
}

func TestImageTextPauseBetweenPasses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		r := imageTextJobFixture(t, true, 18)
		r.manager.OnBattery = func() bool { return false }
		r.manager.Client = slowImageReader{r.manager.Client, 20 * time.Second}
		job := r.job(nil)
		require.NoError(t, job.Run(ctx))
		require.NoError(t, r.SetPaused(ctx, true))
		time.Sleep(24 * time.Hour)
		require.NoError(t, r.SetPaused(ctx, false))
		require.NoError(t, job.Run(ctx))
		status, err := r.Status(ctx)
		require.NoError(t, err)
		require.Equal(t, 6, status.Left)
		require.Equal(t, (2 * time.Minute).Milliseconds(), status.ETAMilliseconds)
	})
}

func TestImageTextTurnOnBeforeCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := imageTextJobFixture(t, false, 1)
	d := r.database
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	_, err := d.Writer().ExecContext(ctx, "CREATE TRIGGER block_cleanup BEFORE DELETE ON image_text_occurrences BEGIN SELECT RAISE(ABORT, 'cleanup blocked'); END")
	require.NoError(t, err)
	job := r.job(nil)
	require.NoError(t, r.SetPaused(ctx, false))
	r.manager.OnBattery = func() bool { return false }
	r.manager.Client = slowImageReader{r.manager.Client, 0}
	require.ErrorContains(t, job.Run(ctx), "cleanup blocked")
	status, err := r.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, status.Left)
	_, err = d.Writer().ExecContext(ctx, "DROP TRIGGER block_cleanup")
	require.NoError(t, err)
	require.NoError(t, job.Run(ctx))
	status, err = r.Status(ctx)
	require.NoError(t, err)
	require.Zero(t, status.Left)
}

func TestImageTextReaderSelection(t *testing.T) {
	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	cfg := config.Config{ImageText: config.ImageTextConfig{Enabled: true}}
	manager, err := setupDaemonImageText(cfg, d, imagetext.NewLocalReader())
	require.NoError(t, err)
	require.IsType(t, &glmocr.Client{}, manager.Client)

	cfg.ImageText.Local = true
	manager, err = setupDaemonImageText(cfg, d, imagetext.NewLocalReader())
	require.NoError(t, err)
	require.IsType(t, &imagetext.LocalReader{}, manager.Client)
	require.Empty(t, manager.Processor)
}

func TestImageTextTurnOnPauseRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(dir, "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	var calls atomic.Int32
	started, canceled := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-ctx.Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":"glm-ocr","deployment_fingerprint":%q,"json_result":[[{"index":0,"label":"text","content":"invoice"}]]}`, glmocr.DefaultDeploymentFingerprint)
	}))
	t.Cleanup(srv.Close)
	endpoint := srv.URL + "/glmocr/parse"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), fmt.Appendf(nil, "[image_text]\nendpoint = %q\n", endpoint), 0o600))
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "one", Project: "demo", Agent: "test", MessageCount: 2}))
	for i := range 2 {
		image := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "\x89PNG\r\n\x1a\n%d", i))
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Ordinal: i, Role: "user", Timestamp: time.Now().UTC().Format(time.RFC3339), Content: "![image](data:image/png;base64," + image + ")\nquestion"}}))
	}
	load := func() *imageTextRuntime {
		t.Helper()
		cfg, err := config.LoadReadOnlyAt(dir)
		require.NoError(t, err)
		require.Equal(t, endpoint, cfg.ImageText.Endpoint)
		r, err := newImageTextRuntime(cfg, d)
		require.NoError(t, err)
		require.NotNil(t, r)
		return r
	}
	r := load()
	status, err := r.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, imagetext.ImageTextStatus{Configured: true}, status)
	require.NoError(t, r.SetPaused(ctx, true))
	require.Nil(t, r.manager)
	start := func(r *imageTextRuntime) func() {
		ctx, cancel := context.WithCancel(ctx)
		job := r.job(nil)
		job.RunAtStart = false
		r.scheduler = poller.Start(ctx, job)
		stop := func() { cancel(); r.scheduler.Wait() }
		t.Cleanup(stop)
		return stop
	}
	stop := start(r)
	require.NoError(t, r.SetPaused(ctx, false))
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "reader did not start")
	}
	status, err = r.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, status.Left)
	require.NoError(t, r.SetPaused(ctx, true))
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "request not canceled")
	}
	stop()
	var count int
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT COUNT(*) FROM image_text_cache").Scan(&count))
	require.Equal(t, 1, count)
	r = load()
	require.NoError(t, r.job(nil).Run(ctx))
	status, err = r.Status(ctx)
	require.NoError(t, err)
	require.True(t, status.Paused)
	require.Equal(t, 1, status.Left)
	page, err := d.Search(ctx, db.SearchFilter{Query: "invoice"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	start(r)
	require.NoError(t, r.SetPaused(ctx, false))
	require.Eventually(t, func() bool {
		status, err := r.Status(ctx)
		return err == nil && !status.Paused && status.Left == 0
	}, 10*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 3, calls.Load())
}

func TestImageTextSavedReader(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const endpoint = "http://127.0.0.1:1234/glmocr/parse"
	for _, tc := range []struct {
		name, initial, saved string
	}{
		{"removed", endpoint, ""},
		{"added", "", endpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(dir, "archive.db")))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			cfg := config.Config{DataDir: dir, ImageText: config.ImageTextConfig{Endpoint: tc.initial}}
			r, err := newImageTextRuntime(cfg, d)
			require.NoError(t, err)
			path := filepath.Join(dir, "config.toml")
			data := fmt.Appendf(nil, "[image_text]\nendpoint = %q\n", tc.saved)
			require.NoError(t, os.WriteFile(path, data, 0o600))
			status, err := r.Status(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.saved != "", status.Configured)
			require.NoError(t, r.SetPaused(ctx, false))
			if tc.saved == "" {
				require.Same(t, r.offer, r.manager.Client)
			} else {
				require.IsType(t, &glmocr.Client{}, r.manager.Client)
			}
			saved, err := config.LoadReadOnlyAt(dir)
			require.NoError(t, err)
			require.Equal(t, config.ImageTextConfig{Enabled: true, Local: tc.saved == "", Endpoint: tc.saved}, saved.ImageText)
		})
	}
}

func TestImageTextInvalidSavedSettings(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Host: "127.0.0.1", DataDir: t.TempDir()}
	d := dbtest.OpenTestDB(t)
	r, err := newImageTextRuntime(cfg, d)
	require.NoError(t, err)
	handler := server.New(cfg, d, nil, server.WithBaseContext(t.Context()), server.WithImageTextRuntime(r)).Handler()
	const invalid = `[image_text]
local = true
endpoint = "http://127.0.0.1:1234/glmocr/parse"
`
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(invalid), 0o600))
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var body io.Reader
		if method == http.MethodPut {
			body = strings.NewReader(`{"paused":false}`)
		}
		req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/image-text", body)
		req.Host = "127.0.0.1:0"
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Origin", "http://127.0.0.1:0")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusInternalServerError, w.Code, method)
		assert.Contains(t, w.Body.String(), "image_text: local cannot be combined with endpoint", method)
	}
}
