package imagetext

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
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
		require.NoError(t, d.InsertMessages(ctx, []db.Message{m}))
	}
	return d
}

func testReader(t *testing.T, url, model string) *LocalReader {
	t.Helper()
	r := NewLocalReader()
	r.recommend = func(context.Context) (string, error) { return model, nil }
	r.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		dir, err := embedlocal.DefaultDir()
		require.NoError(t, err)
		if model == embedlocal.TinyOCRModel {
			require.Equal(t, filepath.Join(dir, "ocr-tiny"), opts.DataDir)
		} else {
			require.Equal(t, filepath.Join(dir, "ocr"), opts.DataDir)
		}
		require.Equal(t, model, opts.Model)
		ok, err := opts.Confirm(ctx, 1_400_000_000)
		require.NoError(t, err)
		require.True(t, ok)
		return embedlocal.Installation{DataDir: opts.DataDir, Executable: "reader"}, nil
	}
	r.endpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, model, opts.Model)
		require.Equal(t, "reader", opts.Executable)
		require.Equal(t, r.installed.DataDir, opts.DataDir)
		return url + "/v1", nil
	}
	return r
}

func readerServer(t *testing.T, model string, status int, finish string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
		}
		if assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			assert.Equal(t, model, request.Model)
		}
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

func TestLocalImageTextReader(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := localArchive(t, pngHeader+"read", pngHeader+"legacy-empty", pngHeader+"failed", pngHeader+"new")
	limited, limitedCalls := readerServer(t, embedlocal.OCRModel, 200, "length")
	full := testReader(t, limited.URL, embedlocal.OCRModel)
	require.NoError(t, full.choose(ctx))
	// Older builds saved a cut-off GLM-OCR response as an empty success.
	for i, text := range []string{"original error", "", ""} {
		var hash string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT image_hash FROM image_text_occurrences WHERE session_id=?", fmt.Sprintf("session%d", i)).Scan(&hash))
		require.NoError(t, d.SaveImageText(ctx, hash, full.Identity(), text, i == 2))
	}
	m := Manager{DB: d, Client: full}
	require.NoError(t, m.Run(ctx))
	require.NoError(t, m.Run(ctx))
	require.EqualValues(t, 1, limitedCalls.Load())

	tiny, tinyCalls := readerServer(t, embedlocal.TinyOCRModel, 200, "stop")
	reader := testReader(t, tiny.URL, embedlocal.TinyOCRModel)
	probes := 0
	reader.recommend = func(context.Context) (string, error) {
		probes++
		return embedlocal.TinyOCRModel, nil
	}
	m.Client = reader
	require.NoError(t, m.Run(ctx))
	require.NoError(t, m.Run(ctx))
	require.Equal(t, 1, probes)
	require.EqualValues(t, 3, tinyCalls.Load())
	for _, id := range []string{"session1", "session2", "session3"} {
		rows, err := d.SessionImageTextRows(ctx, id)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, embedclient.ImageReader{Model: embedassets.TinyOCRModel}.Processor(), rows[0].Processor)
		assert.Equal(t, embedassets.TinyOCRModel, rows[0].Model)
		assert.Equal(t, embedassets.TinyOCRRevision, rows[0].Revision)
	}
	for query, count := range map[string]int{"original error": 1, "connection refused": 3} {
		page, err := searchdb.New(d).Search(ctx, db.SearchFilter{Query: query})
		require.NoError(t, err)
		assert.Len(t, page.Results, count)
	}
	glm, glmCalls := readerServer(t, embedlocal.OCRModel, 200, "stop")
	m.Client = testReader(t, glm.URL, embedlocal.OCRModel)
	require.NoError(t, m.Run(ctx))
	require.EqualValues(t, 3, glmCalls.Load())
}

func TestLocalImageTextReaderRejectedImage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := localArchive(t, pngHeader+"too large")
	glm, calls := readerServer(t, embedlocal.OCRModel, http.StatusRequestEntityTooLarge, "")
	m := Manager{DB: d, Client: testReader(t, glm.URL, embedlocal.OCRModel)}
	require.NoError(t, m.Run(ctx))
	require.EqualValues(t, 1, calls.Load())

	tiny, _ := readerServer(t, embedlocal.TinyOCRModel, 200, "stop")
	m.Client = testReader(t, tiny.URL, embedlocal.TinyOCRModel)
	require.NoError(t, m.Run(ctx))
	page, err := searchdb.New(d).Search(ctx, db.SearchFilter{Query: "connection refused"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
}

func TestLocalImageTextSearch(t *testing.T) {
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"one", pngHeader+"two")
	first, a := readerServer(t, embedlocal.OCRModel, 200, "stop")
	second, b := readerServer(t, embedlocal.OCRModel, 200, "stop")
	r := testReader(t, first.URL, embedlocal.OCRModel)
	install, endpoint := r.install, r.endpoint
	installs := 0
	r.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		installs++
		return install(ctx, opts)
	}
	r.endpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, 1, installs)
		require.True(t, opts.EphemeralPort, "leave the configured port for meaning search")
		if a.Load() > 0 {
			return second.URL + "/v1", nil
		}
		return endpoint(ctx, opts)
	}
	m := Manager{DB: d, Client: r}
	require.NoError(t, m.Run(t.Context()))
	require.EqualValues(t, 1, a.Load())
	require.EqualValues(t, 1, b.Load())
	logs.Take()
	page, err := searchdb.New(d).Search(t.Context(), db.SearchFilter{Query: "connection refused"})
	require.NoError(t, err)
	require.Len(t, page.Results, 2)
	m.Client = testReader(t, first.URL, embedlocal.OCRModel)
	require.NoError(t, m.Run(t.Context()))
	require.Empty(t, logs.String())
	require.EqualValues(t, 1, a.Load())
}

func TestLocalImageTextInstallRecovery(t *testing.T) {
	ctx := t.Context()
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"prompt")
	server, _ := readerServer(t, embedlocal.OCRModel, 200, "stop")
	r := testReader(t, server.URL, embedlocal.OCRModel)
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
		require.EqualValues(t, 1_631_000_000, r.downloading.Load())
		return embedlocal.Installation{}, errors.New("download failed")
	}
	m := Manager{DB: d, Client: r}
	for range 3 {
		require.NoError(t, m.Run(ctx))
	}
	status, err := m.Status(ctx)
	require.NoError(t, err)
	require.Zero(t, status.DownloadBytes)
	require.Contains(t, status.Error, "download failed")
	require.Equal(t, 1, strings.Count(logs.String(), "download failed"))
	var count int
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM image_text_cache").Scan(&count))
	require.Zero(t, count)
	r.install = install
	endpoint := r.endpoint
	r.endpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", errors.New("endpoint unavailable")
	}
	require.NoError(t, m.Run(ctx))
	r.endpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", &embedlocal.RestartRequiredError{PID: 1732}
	}
	for range 2 {
		require.NoError(t, m.Run(ctx))
	}
	require.Equal(t, 1, strings.Count(logs.String(), "1400 MB"))
	require.Equal(t, 1, strings.Count(logs.String(), "231 MB"))
	require.Equal(t, 1, strings.Count(logs.String(), "endpoint unavailable"))
	require.Equal(t, 1, strings.Count(logs.String(), "PID 1732"))
	r.endpoint = endpoint
	require.NoError(t, m.Run(ctx))
	status, err = m.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Error)
	rows, err := d.SessionImageTextRows(ctx, "session0")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, embedclient.OCRProcessor, rows[0].Processor)
}

func TestLocalImageTextDisconnect(t *testing.T) {
	logs := testutil.CaptureLog(t)
	d := localArchive(t, pngHeader+"one", pngHeader+"two")
	server, _ := readerServer(t, embedlocal.OCRModel, 0, "")
	m := Manager{DB: d, Client: testReader(t, server.URL, embedlocal.OCRModel)}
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
			server, _ := readerServer(t, embedlocal.OCRModel, tc.status, tc.finish)
			reader := testReader(t, server.URL, embedlocal.OCRModel)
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

func TestImageTextOffer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	pack, hasPack := embedassets.GPUPackByName(embedassets.PackLlamaCUDA, runtime.GOOS, runtime.GOARCH)
	for _, model := range []string{embedlocal.TinyOCRModel, embedlocal.OCRModel} {
		r := testReader(t, "", model)
		tiny := model == embedlocal.TinyOCRModel
		for _, size := range []int64{71_000_000, 0} {
			r.inspect = func(_ context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
				require.Equal(t, model, opts.Model)
				return embedlocal.Status{DownloadBytes: size}, nil
			}
			got, bytes, err := r.Offer(t.Context())
			require.NoError(t, err)
			require.Equal(t, tiny, got)
			want := size
			if hasPack && !tiny {
				want += pack.TotalSize()
			}
			require.Equal(t, want, bytes)
		}
	}
}

func TestImageTextDeletedWhileWaiting(t *testing.T) {
	t.Parallel()
	for _, battery := range []bool{false, true} {
		ctx := t.Context()
		d := localArchive(t, pngHeader+"one")
		r := testReader(t, "", embedlocal.OCRModel)
		r.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			return embedlocal.Installation{}, errors.New("offline")
		}
		m := Manager{DB: d, Client: r, OnBattery: func() bool { return battery }}
		require.NoError(t, m.Run(ctx))
		status, err := m.Status(ctx)
		require.NoError(t, err)
		if battery {
			require.True(t, status.WaitingForPower)
		} else {
			require.Contains(t, status.Error, "offline")
		}
		require.NoError(t, d.DeleteSession(ctx, "session0"))
		require.NoError(t, m.Run(ctx))
		status, err = m.Status(ctx)
		require.NoError(t, err)
		require.Zero(t, status.Left)
		require.False(t, status.WaitingForPower)
		require.Empty(t, status.Error)
	}
}
