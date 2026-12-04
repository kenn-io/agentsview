package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type benchmarkRemoteSource struct {
	targets  remotesync.TargetSet
	manifest remotesync.Manifest
	url      string
}

func (s benchmarkRemoteSource) Targets(context.Context) (remotesync.TargetSet, error) {
	return s.targets, nil
}

func (s benchmarkRemoteSource) Manifest(_ context.Context, _ remotesync.TargetSet, visit func(remotesync.ManifestEntry) error) (bool, error) {
	for _, entry := range s.manifest.Files {
		if err := visit(entry); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s benchmarkRemoteSource) Archive(ctx context.Context, _ remotesync.ArchiveRequest) (*remotesync.ArchiveStream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(req) //nolint:bodyclose // The remote sync consumer closes the returned body.
	if err != nil {
		return nil, err
	}
	return &remotesync.ArchiveStream{Body: response.Body}, nil
}

// BenchmarkScheduledRemoteLocalWriteWait reports local write latency while a
// 3,000-session archive arrives over a deliberately slow loopback connection.
func BenchmarkScheduledRemoteLocalWriteWait(b *testing.B) {
	ctx := b.Context()
	root := b.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(b, os.MkdirAll(project, 0o700))
	for i := range 3000 {
		body := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "synthetic session").String()
		require.NoError(b, os.WriteFile(filepath.Join(project, fmt.Sprintf("%04d.jsonl", i)), []byte(body), 0o600))
	}
	targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	manifest, err := remotesync.BuildManifest(ctx, targets)
	require.NoError(b, err)
	var archive bytes.Buffer
	require.NoError(b, remotesync.WriteArchive(ctx, &archive, targets))
	var totalWait, totalApplyWait, totalFinalWait, totalImport time.Duration
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		database := dbtest.OpenTestDB(b)
		engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Machine: "local"})
		dataDir := b.TempDir()
		b.StartTimer()
		started := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			body := archive.Bytes()
			_, _ = w.Write(body[:1024])
			w.(http.Flusher).Flush()
			close(started)
			time.Sleep(2 * time.Second) //nolint:kennlint // sleeptest: keep the archive transfer open for the measurement
			_, _ = io.Copy(w, bytes.NewReader(body[1024:]))
		}))
		source := benchmarkRemoteSource{targets: targets, manifest: manifest, url: server.URL}
		type waitResult struct {
			duration time.Duration
			err      error
		}
		applyWait, finalWait := make(chan waitResult, 1), make(chan waitResult, 1)
		var applyOnce, finalOnce sync.Once
		measure := func(result chan<- waitResult) {
			started := make(chan struct{})
			go func() {
				start := time.Now()
				close(started)
				err := engine.RunExclusive(func() error {
					_, err := database.InsertInsight(ctx, db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
					return err
				})
				result <- waitResult{time.Since(start), err}
			}()
			<-started
		}
		progress := func(p agentsync.Progress) {
			if p.Phase == agentsync.PhaseSyncing && p.SessionsDone > 0 {
				applyOnce.Do(func() { measure(applyWait) })
			}
			if p.Phase == agentsync.PhaseSyncing && p.SessionsTotal > 0 && p.SessionsDone == p.SessionsTotal {
				finalOnce.Do(func() { measure(finalWait) })
			}
		}
		remote := remoteHostSyncFunc(ctx, config.Config{}, database, engine, config.RemoteHost{Host: "remote"},
			func(ctx context.Context, _ config.Config, db *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
				return (remotesync.RemoteSync{Host: "remote", Source: source, DB: db, DataDir: dataDir, Progress: progress}).Run(ctx)
			})
		done := make(chan error, 1)
		start := time.Now()
		go func() { _, err := remote(); done <- err }()
		<-started
		waitStart := time.Now()
		err := engine.RunExclusive(func() error {
			_, err := database.InsertInsight(ctx, db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
			return err
		})
		totalWait += time.Since(waitStart)
		require.NoError(b, err)
		require.NoError(b, <-done)
		totalImport += time.Since(start)
		apply := <-applyWait
		final := <-finalWait
		require.NoError(b, apply.err)
		require.NoError(b, final.err)
		totalApplyWait += apply.duration
		totalFinalWait += final.duration
		server.Close()
		engine.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(totalWait.Microseconds())/float64(b.N)/1000, "local_wait_ms")
	b.ReportMetric(float64(totalApplyWait.Microseconds())/float64(b.N)/1000, "apply_wait_ms")
	b.ReportMetric(float64(totalFinalWait.Microseconds())/float64(b.N)/1000, "final_wait_ms")
	b.ReportMetric(float64(totalImport.Microseconds())/float64(b.N)/1000, "import_ms")
}
