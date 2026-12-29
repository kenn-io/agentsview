package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/imagetext"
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

func TestImageTextJobKeepsDaemonAwake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":"glm-ocr","deployment_fingerprint":%q,"json_result":[[{"index":0,"label":"text","content":"known"}]]}`, glmocr.DefaultDeploymentFingerprint)
	}))
	t.Cleanup(srv.Close)
	body := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage"))
	content := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"}]`, body)
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "one", Project: "demo", Agent: "test", MessageCount: 1}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "one", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	manager, err := setupImageText(t.Context(), config.Config{ImageText: config.ImageTextConfig{Enabled: true, Endpoint: srv.URL + "/glmocr/parse"}}, d)
	require.NoError(t, err)
	idled := make(chan struct{})
	tracker := server.NewIdleTracker(time.Second, func() { close(idled) })
	finished := make(chan error, 1)
	go func() { finished <- imageTextJob(manager, tracker).Run(ctx) }()
	<-started
	trackerDone := make(chan struct{})
	go func() { tracker.Run(ctx); close(trackerDone) }()
	select {
	case <-idled:
		require.FailNow(t, "daemon idled during OCR")
	case <-time.After(2 * time.Second):
	}
	close(release)
	require.NoError(t, <-finished)
	policy, err := (config.ImageTextConfig{Enabled: true}).Policy()
	require.NoError(t, err)
	var processor string
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT processor FROM image_text_cache`).Scan(&processor))
	require.Equal(t, policy.Fingerprint(), processor)
	cancel()
	<-trackerDone
}

func TestImageTextReaderSelection(t *testing.T) {
	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	cfg := config.Config{ImageText: config.ImageTextConfig{Enabled: true}}
	manager, err := setupDaemonImageText(cfg, d)
	require.NoError(t, err)
	require.IsType(t, &glmocr.Client{}, manager.Client)
	policy, err := cfg.ImageText.Policy()
	require.NoError(t, err)
	require.Equal(t, policy.Fingerprint(), manager.Processor)

	cfg.ImageText.Local = true
	manager, err = setupDaemonImageText(cfg, d)
	require.NoError(t, err)
	require.IsType(t, &imagetext.LocalReader{}, manager.Client)
	require.Empty(t, manager.Processor)
}
