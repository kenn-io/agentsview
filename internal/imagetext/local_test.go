package imagetext

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/docbank/document/ocr"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
)

const pngHeader = "\x89PNG\r\n\x1a\n"

func localArchive(t *testing.T, images ...string) *db.DB {
	t.Helper()
	d := imageTextTestDB(t)
	ctx := t.Context()
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	for i, image := range images {
		id := fmt.Sprintf("session%d", i)
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: id, Project: "demo", Agent: "test", MessageCount: 1}))
		url := "data:" + http.DetectContentType([]byte(image)) + ";base64," + base64.StdEncoding.EncodeToString([]byte(image))
		m := db.Message{SessionID: id, Role: "user", Content: "![image](" + url + ")\nquestion"}
		if i == 1 {
			m = db.Message{SessionID: id, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: fmt.Sprintf(`[{"type":"input_image","image_url":%q}]`, url)}}}
		}
		require.NoError(t, d.InsertMessages(ctx, []db.Message{m}))
	}
	return d
}

func testReader(t *testing.T, url string) *LocalReader {
	t.Helper()
	r := NewLocalReader()
	r.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		dir, err := embedlocal.DefaultDir()
		require.NoError(t, err)
		require.Equal(t, filepath.Join(dir, "ocr"), opts.DataDir)
		require.Equal(t, embedlocal.OCRModel, opts.Model)
		ok, err := opts.Confirm(ctx, 1_400_000_000)
		require.NoError(t, err)
		require.True(t, ok)
		return embedlocal.Installation{DataDir: t.TempDir(), Executable: "reader"}, nil
	}
	r.endpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, embedlocal.OCRModel, opts.Model)
		require.Equal(t, "reader", opts.Executable)
		require.Equal(t, r.installed.DataDir, opts.DataDir)
		return url + "/v1", nil
	}
	return r
}

func readerServer(t *testing.T, status int, finish string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"choices":[{"finish_reason":%q,"message":{"content":"connection refused"}}]}`, finish)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &calls
}

func TestLocalImageTextSearch(t *testing.T) {
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"prompt", pngHeader+"tool")
	first, a := readerServer(t, 200, "stop")
	second, b := readerServer(t, 200, "stop")
	r := testReader(t, first.URL)
	install, endpoint := r.install, r.endpoint
	installs := 0
	r.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		installs++
		return install(ctx, opts)
	}
	r.endpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, 1, installs)
		if a.Load() > 0 {
			return second.URL + "/v1", nil
		}
		return endpoint(ctx, opts)
	}
	m := Manager{DB: d, Client: r}
	require.NoError(t, m.Run(t.Context()))
	require.EqualValues(t, 1, a.Load())
	require.EqualValues(t, 1, b.Load())
	require.Contains(t, logs.Take(), "1400 MB")
	page, err := searchdb.New(d).Search(t.Context(), db.SearchFilter{Query: "connection refused"})
	require.NoError(t, err)
	require.Len(t, page.Results, 2)
	m.Client = testReader(t, first.URL)
	require.NoError(t, m.Run(t.Context()))
	require.Empty(t, logs.String())
	require.EqualValues(t, 1, a.Load())
}

func TestLocalImageTextInstallRecovery(t *testing.T) {
	ctx := t.Context()
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"prompt")
	hashes, err := d.PendingImageText(ctx, embedclient.OCRProcessor, time.Now(), 1)
	require.NoError(t, err)
	require.Len(t, hashes, 1)
	old, err := ocr.NewIdentity("previous", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, hashes[0], old, "previous text", false))
	server, _ := readerServer(t, 200, "stop")
	r := testReader(t, server.URL)
	install := r.install
	attempts := 0
	r.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		attempts++
		if attempts == 1 {
			return embedlocal.Installation{}, errors.New("download failed")
		}
		for _, size := range []int64{1_400_000_000, 231_000_000} {
			ok, err := opts.Confirm(ctx, size)
			require.NoError(t, err)
			require.True(t, ok)
		}
		return embedlocal.Installation{}, errors.New("download failed")
	}
	m := Manager{DB: d, Client: r}
	for range 3 {
		require.NoError(t, m.Run(ctx))
	}
	require.Equal(t, 1, strings.Count(logs.String(), "download failed"))
	var count int
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM image_text_cache WHERE processor=?", embedclient.OCRProcessor).Scan(&count))
	require.Zero(t, count)
	search := func(want int) {
		page, err := searchdb.New(d).Search(ctx, db.SearchFilter{Query: "previous text"})
		require.NoError(t, err)
		require.Len(t, page.Results, want)
	}
	search(1)
	r.install = install
	endpoint := r.endpoint
	r.endpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", &embedlocal.RestartRequiredError{PID: 1732}
	}
	for range 2 {
		require.NoError(t, m.Run(ctx))
	}
	require.Equal(t, 1, strings.Count(logs.String(), "1400 MB"))
	require.Equal(t, 1, strings.Count(logs.String(), "231 MB"))
	require.Equal(t, 1, strings.Count(logs.String(), "PID 1732"))
	r.endpoint = endpoint
	require.NoError(t, m.Run(ctx))
	search(0)
	rows, err := d.SessionImageTextRows(ctx, "session0")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, embedclient.OCRProcessor, rows[0].Processor)
}

func TestLocalImageTextDisconnect(t *testing.T) {
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"one", pngHeader+"two")
	server, _ := readerServer(t, 0, "")
	m := Manager{DB: d, Client: testReader(t, server.URL)}
	for i := 1; i <= 2; i++ {
		require.NoError(t, m.Run(t.Context()))
		var count int
		require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM image_text_cache WHERE failures=1 AND retry_at<>''`).Scan(&count))
		require.Equal(t, i, count)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "local reader disconnected"))
}

func TestLocalImageTextFailures(t *testing.T) {
	for _, tc := range []struct {
		name, image        string
		status             int
		finish             string
		successes, retries int
	}{
		{"WebP", "RIFF1234WEBPVP8 ", 200, "stop", 1, 0},
		{"bad input", pngHeader, 400, "", 1, 0},
		{"too large", pngHeader, 413, "", 1, 0},
		{"cut off", pngHeader, 200, "length", 1, 0},
		{"model unavailable", pngHeader, 424, "", 0, 0},
		{"server error", pngHeader, 500, "", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := localArchive(t, tc.image)
			server, _ := readerServer(t, tc.status, tc.finish)
			reader := testReader(t, server.URL)
			m := Manager{DB: d, Client: reader}
			err := m.Run(t.Context())
			if tc.name == "WebP" {
				require.Nil(t, reader.installed)
			}
			if tc.retries > 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			var total, successes, retries int
			require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*),count(*) FILTER(WHERE succeeded=1 AND text=''),count(*) FILTER(WHERE retry_at<>'') FROM image_text_cache`).Scan(&total, &successes, &retries))
			require.Equal(t, tc.successes+tc.retries, total)
			require.Equal(t, tc.successes, successes)
			require.Equal(t, tc.retries, retries)
		})
	}
}
