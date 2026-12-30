package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

func writeFirstImportClaudeSession(t *testing.T, project string, i int, mtime time.Time) {
	t.Helper()
	path := filepath.Join(project, fmt.Sprintf("session-%03d.jsonl", i))
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "hello").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	if !mtime.IsZero() {
		require.NoError(t, os.Chtimes(path, mtime, mtime))
	}
}

func TestFirstImportStagedFailureLeavesNoSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const id = "019eb791-cf7d-75c1-8439-9ed74c122c80"
	path := filepath.Join(root, "2026", "08", "01", "rollout-2026-08-01T10-00-00-"+id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	source := fmt.Sprintf("{\"type\":\"session_meta\",\"timestamp\":\"2026-08-01T10:00:00Z\",\"payload\":{\"id\":%q,\"cwd\":%q,\"originator\":\"codex_cli_rs\"}}\n", id, root) +
		`{"type":"response_item","timestamp":"2026-08-01T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Check this code"}]}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	archive := openTestDB(t)
	raw, err := sql.Open("sqlite3", archive.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER fail_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'blocked message'); END`)
	require.NoError(t, err)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", DeferStartupMaintenance: true, StagedCodexParseMinBytes: 1, CodexStagingDir: t.TempDir(),
	})
	t.Cleanup(engine.Close)
	stats := engine.syncNewest(t.Context(), nil, nil)
	require.Positive(t, stats.Failed)
	session, err := archive.GetSession(t.Context(), "codex:"+id)
	require.NoError(t, err)
	require.Nil(t, session)
}

func TestFirstImportRefreshesWhileOlderSessionsAreWritten(t *testing.T) {
	// The import publishes one wave of the newest sessions first, then writes
	// batches; make both the same size, so the pauses below fall on batch ends.
	useSmallImportWave(t)
	wave := firstImportWaveSize
	for _, tc := range []struct {
		name           string
		count, pauseAt int
		cancel         bool
	}{
		{"resume", 5 * wave / 2, 2 * wave, false},
		{"cancel", 7 * wave / 2, 2 * wave, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(project, 0o755))
			for i := range tc.count {
				writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
			}
			synctest.Test(t, func(t *testing.T) {
				archive := openTestDB(t)
				refresh := make(chan struct{}, 1)
				releaseRefresh := make(chan struct{})
				paused := make(chan int, 2)
				resumeFirst := make(chan struct{})
				resumeSecond := make(chan struct{})
				var fallback atomic.Bool
				var events atomic.Int32
				engine := NewEngine(t.Context(), archive, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DeferStartupMaintenance: true,
					Emitter: emitterFunc(func(scope string) {
						if scope != "sessions" || !fallback.Load() {
							return
						}
						if tc.cancel {
							if events.Add(1) == 1 {
								refresh <- struct{}{}
								<-releaseRefresh
							}
						} else {
							page, err := archive.ListSessions(t.Context(), db.SessionFilter{Limit: 300})
							if err == nil && len(page.Sessions) > wave && events.CompareAndSwap(0, 1) {
								refresh <- struct{}{}
							}
						}
					}),
				})
				t.Cleanup(engine.Close)
				engine.writer.WorkerCountOverride = 1
				engine.pendingBatchOverride = wave
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := engine.RunFirstImport(ctx, func(progress Progress) {
						if progress.Phase == PhaseSyncing && progress.SessionsTotal == tc.count {
							fallback.Store(true)
						}
						if progress.Phase == PhaseSyncing && progress.SessionsDone == tc.pauseAt {
							paused <- progress.SessionsDone
							<-resumeFirst
						}
						if tc.cancel && progress.Phase == PhaseSyncing && progress.SessionsDone == tc.pauseAt+wave {
							paused <- progress.SessionsDone
							<-resumeSecond
						}
					})
					done <- err
				}()
				finished := false
				unblockRefresh := sync.OnceFunc(func() { close(releaseRefresh) })
				unblockFirst := sync.OnceFunc(func() { close(resumeFirst) })
				unblockSecond := sync.OnceFunc(func() { close(resumeSecond) })
				t.Cleanup(func() {
					cancel()
					unblockRefresh()
					unblockFirst()
					unblockSecond()
					if !finished {
						<-done
					}
				})
				select {
				case got := <-paused:
					require.Equal(t, tc.pauseAt, got)
				case <-time.After(30 * time.Second):
					require.FailNow(t, "import did not reach the pause")
				}
				select {
				case <-refresh:
				case <-time.After(30 * time.Second):
					require.FailNow(t, "no refresh while importing older sessions")
				}
				if tc.cancel {
					// Advance one more batch while the first refresh emitter call
					// is still held so another refresh is queued behind the throttle.
					unblockFirst()
					select {
					case got := <-paused:
						require.Equal(t, tc.pauseAt+wave, got)
					case <-time.After(30 * time.Second):
						require.FailNow(t, "import did not reach the second pause")
					}
				}
				marker, err := archive.GetSyncState(t.Context(), "first_import_pending")
				require.NoError(t, err)
				require.Equal(t, "1", marker)
				if tc.cancel {
					// Let the emitter finish its first call and enter the throttle
					// wait for the queued refresh before cancelling.
					unblockRefresh()
					synctest.Wait()
					cancelAt := time.Now()
					cancel()
					unblockSecond()
					select {
					case err := <-done:
						finished = true
						require.ErrorIs(t, err, context.Canceled)
					case <-time.After(30 * time.Second):
						require.FailNow(t, "canceled import did not finish")
					}
					assert.Zero(t, time.Since(cancelAt), "pending refresh delayed cancellation")
					assert.EqualValues(t, 1, events.Load())
				} else {
					page, err := archive.ListSessions(t.Context(), db.SessionFilter{Limit: 300})
					require.NoError(t, err)
					assert.Greater(t, len(page.Sessions), wave)
					assert.Less(t, len(page.Sessions), tc.count)
					newer, err := archive.GetSession(t.Context(), fmt.Sprintf("session-%03d", tc.count-wave-1))
					require.NoError(t, err)
					older, err := archive.GetSession(t.Context(), "session-000")
					require.NoError(t, err)
					require.NotNil(t, newer)
					require.Nil(t, older)
					unblockRefresh()
					unblockFirst()
					unblockSecond()
					select {
					case err := <-done:
						finished = true
						require.NoError(t, err)
					case <-time.After(30 * time.Second):
						require.FailNow(t, "import did not finish")
					}
				}
				marker, err = archive.GetSyncState(t.Context(), "first_import_pending")
				require.NoError(t, err)
				if tc.cancel {
					assert.Equal(t, "1", marker)
				} else {
					assert.Empty(t, marker)
				}
			})
		})
	}
}

func TestEmitFirstImportRefreshesSkipsEmitAfterCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var emitted atomic.Int32
		engine := bareEngine(&Engine{
			emitter: emitterFunc(func(string) {
				emitted.Add(1)
			}),
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		refresh := make(chan struct{}, 1)
		refresh <- struct{}{}
		done := make(chan struct{})
		go engine.emitFirstImportRefreshes(ctx, refresh, done)
		<-done

		assert.Zero(t, emitted.Load())
	})
}

type firstImportFailingProvider struct {
	parser.Provider
}

func (p *firstImportFailingProvider) Capabilities() parser.Capabilities {
	caps := p.Provider.Capabilities()
	caps.Source.StreamingDiscovery = parser.CapabilitySupported
	return caps
}

func (p *firstImportFailingProvider) DiscoverEach(context.Context, func(parser.SourceRef) error) error {
	return errors.New("listing unavailable")
}

type firstImportFailingFactory struct{ provider *firstImportFailingProvider }

func (f firstImportFailingFactory) Definition() parser.AgentDef { return f.provider.Definition() }

func (f firstImportFailingFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f firstImportFailingFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.provider
}

func TestFirstImportNewestWaveSurvivesListingFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "project", "healthy.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "hello").String()), 0o600))
	for i := range 100 {
		writeFirstImportClaudeSession(t, filepath.Dir(path), i, time.Unix(int64(i+1), 0))
	}
	require.NoError(t, os.Chtimes(path, time.Unix(101, 0), time.Unix(101, 0)))
	archive := openTestDB(t)
	warp, ok := providers.FactoryByType(parser.AgentWarp)
	require.True(t, ok)
	provider := &firstImportFailingProvider{warp.NewProvider(parser.ProviderConfig{})}
	claude, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentWarp: {t.TempDir()}}, Machine: "local", DeferStartupMaintenance: true,
		ProviderFactories: []parser.ProviderFactory{claude, firstImportFailingFactory{provider}},
	})
	t.Cleanup(engine.Close)

	engine.syncNewest(t.Context(), nil, nil)
	healthy, err := archive.GetSession(t.Context(), "healthy")
	require.NoError(t, err)
	require.NotNil(t, healthy)
	older, err := archive.GetSession(t.Context(), "session-000")
	require.NoError(t, err)
	require.Nil(t, older)
	_, _, err = engine.RunFirstImport(t.Context(), nil)
	require.NoError(t, err)
	marker, err := archive.GetSyncState(t.Context(), "first_import_pending")
	require.NoError(t, err)
	require.Equal(t, "1", marker)
}

func TestFirstImportPublishesBatchesBeforeReconciliation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	for i := range 101 {
		writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
	}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DeferStartupMaintenance: true})
	t.Cleanup(engine.Close)
	paused := make(chan int, 1)
	resume := make(chan struct{})
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		stage := 0
		_, _, _ = engine.RunFirstImport(t.Context(), func(p Progress) {
			if p.Phase == PhaseSyncing && ((stage == 0 && p.SessionsDone == 10) || (stage == 1 && p.SessionsTotal == 101 && p.SessionsDone == 0)) {
				stage++
				paused <- p.SessionsTotal
				<-resume
			}
		})
	}()
	t.Cleanup(func() { close(resume); <-done })
	select {
	case <-paused:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "import did not pause")
	}
	page, err := archive.ListSessions(t.Context(), db.SessionFilter{Limit: 101})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(page.Sessions), 10)
	require.Less(t, len(page.Sessions), 100)
	messages, err := archive.GetMessages(t.Context(), "session-100", 0, 100, true)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	t.Logf("first 10 sessions readable after %s", time.Since(started))
	resume <- struct{}{}
	select {
	case total := <-paused:
		require.Equal(t, 101, total)
	case <-time.After(15 * time.Second):
		require.FailNow(t, "reconciliation did not start")
	}
	page, err = archive.ListSessions(t.Context(), db.SessionFilter{Limit: 101})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 100)
	t.Logf("100 newest sessions readable after %s", time.Since(started))
	oldest, err := archive.GetSession(t.Context(), "session-000")
	require.NoError(t, err)
	require.Nil(t, oldest)
}

type firstImportBrokenSource struct {
	parser.Provider
	broken *atomic.Bool
}

func (p firstImportBrokenSource) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if p.broken.Load() {
		return parser.ParseOutcome{}, errors.New("source unavailable")
	}
	return p.Provider.Parse(ctx, req)
}

func (p firstImportBrokenSource) DiscoverEach(ctx context.Context, fn func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, fn)
}

type firstImportBrokenFactory struct {
	parser.ProviderFactory
	broken *atomic.Bool
}

func (f firstImportBrokenFactory) NewProvider(c parser.ProviderConfig) parser.Provider {
	return firstImportBrokenSource{f.ProviderFactory.NewProvider(c), f.broken}
}

func TestFirstImportClearsMarkerAfterSourceFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	writeFirstImportClaudeSession(t, project, 1, time.Now())
	zcode := filepath.Join(t.TempDir(), ".zcode", "cli")
	writeProcessProviderZCodeDB(t, zcode)
	archive := openTestDB(t)
	claude, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	factory, ok := providers.FactoryByType(parser.AgentZCode)
	require.True(t, ok)
	var broken atomic.Bool
	broken.Store(true)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentZCode: {zcode}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: []parser.ProviderFactory{claude, firstImportBrokenFactory{factory, &broken}}}
	engine := NewEngine(t.Context(), archive, config)
	var markerDuringImport string
	stats, _, err := engine.RunFirstImport(t.Context(), func(p Progress) {
		if p.Phase == PhaseSyncing && markerDuringImport == "" {
			markerDuringImport, _ = archive.GetSyncState(t.Context(), "first_import_pending")
		}
	})
	require.NoError(t, err)
	require.Equal(t, "1", markerDuringImport)
	require.Positive(t, stats.Failed)
	healthy, err := archive.GetSession(t.Context(), "session-001")
	require.NoError(t, err)
	require.NotNil(t, healthy)
	marker, err := archive.GetSyncState(t.Context(), "first_import_pending")
	require.NoError(t, err)
	require.Empty(t, marker)
	engine.Close()
	broken.Store(false)
	restarted := NewEngine(t.Context(), archive, config)
	t.Cleanup(restarted.Close)
	_, _, err = restarted.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	repaired, err := archive.GetSession(t.Context(), "zcode:session-001")
	require.NoError(t, err)
	require.NotNil(t, repaired)
}

// useSmallImportWave lets a few sessions cross a wave. The test must not run in
// parallel, because other tests read the size.
func useSmallImportWave(t *testing.T) {
	t.Helper()
	wave := firstImportWaveSize
	firstImportWaveSize = 16
	t.Cleanup(func() { firstImportWaveSize = wave })
}

func importStartupSessions(t *testing.T, count int) (*archivedb.DB, string) {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0o700))
	for i := range count {
		writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
	}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DeferStartupMaintenance: true,
	})
	defer engine.Close()
	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, count, initial.Synced)
	return archive, project
}

func TestStartupRefreshesRecentFilesTogether(t *testing.T) {
	t.Parallel()
	archive, project := importStartupSessions(t, 3)
	recent := time.Now().Add(time.Minute)
	writeFirstImportClaudeSession(t, project, 999, recent)
	reply := filepath.Join(project, "session-002.jsonl")
	testutil.AppendFile(t, reply, testjsonl.NewSessionBuilder().AddClaudeAssistant("2026-01-01T00:00:01Z", "reply").String())
	require.NoError(t, os.Chtimes(reply, recent, recent))
	old := filepath.Join(project, "session-000.jsonl")
	require.NoError(t, os.WriteFile(old, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "rewritten").String()), 0o600))
	require.NoError(t, os.Chtimes(old, time.Unix(1, 0), time.Unix(1, 0)))

	factory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	refreshes := 0
	engine := NewEngine(ctx, archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Dir(project)}}, Machine: "local", DeferStartupMaintenance: true,
		ProviderFactories: []parser.ProviderFactory{syncfixture.CountingDBFactory{ProviderFactory: factory, Wait: release, WaitFor: func(name string) bool { return name == "session-000.jsonl" }}},
		Emitter: emitterFunc(func(scope string) {
			if scope != "startup" {
				return
			}
			refreshes++
			for id, count := range map[string]int{"session-999": 1, "session-002": 2} {
				session, err := archive.GetSession(ctx, id)
				if assert.NoError(t, err) && assert.NotNil(t, session) {
					assert.Equal(t, count, session.MessageCount)
				}
			}
		}),
	})
	t.Cleanup(engine.Close)
	stats, ran, err := engine.RunStartupSyncFallback(ctx, func(p Progress) {
		if p.Phase == PhaseSyncing && p.SessionsDone == 3 {
			close(release)
		}
	})
	require.NoError(t, err)
	require.True(t, ran)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, refreshes)
}

func TestStartupRetriesRecentFileAfterInterruptedScan(t *testing.T) {
	t.Parallel()
	archive, project := importStartupSessions(t, 1)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Dir(project)}}, Machine: "local", DeferStartupMaintenance: true}
	finished := time.Now().Add(-time.Hour)
	require.NoError(t, archive.SetSyncState(t.Context(), syncStateFinishedAt, finished.Format(time.RFC3339Nano)))
	writeFirstImportClaudeSession(t, project, 999, finished.Add(time.Minute))
	first := NewEngine(t.Context(), archive, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stats, _, _ := first.RunStartupSyncFallback(ctx, func(p Progress) {
		if p.Phase == PhaseDiscovering {
			cancel()
		}
	})
	first.Close()
	require.True(t, stats.Aborted)
	emitter := &syncfixture.Emitter{}
	cfg.Emitter = emitter
	retry := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(retry.Close)
	stats, ran, err := retry.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, 1, stats.Synced)
	assert.Contains(t, emitter.Scopes(), "startup")
}

func TestStartupWaitsForEveryRecentResult(t *testing.T) {
	t.Parallel()
	archive, project := importStartupSessions(t, 4)
	reply := filepath.Join(project, "session-003.jsonl")
	testutil.AppendFile(t, reply, testjsonl.NewSessionBuilder().AddClaudeAssistant("2026-01-01T00:00:01Z", "reply").String())
	writeFirstImportClaudeSession(t, project, 999, time.Now())
	emitter := &syncfixture.Emitter{}
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Dir(project)}}, Machine: "local", Emitter: emitter,
	})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	process := func(name string) FileResult {
		file := parser.DiscoveredFile{Agent: parser.AgentClaude, Path: filepath.Join(project, name)}
		return <-engine.startWorkers(ctx, []parser.DiscoveredFile{file})
	}
	results := make(chan FileResult)
	job := process("session-003.jsonl")
	require.NotNil(t, job.Incremental)
	// An unbuffered send keeps the next result out of the collector
	// until the progress callback has inspected the preceding writes.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(results)
		results <- job
		for _, name := range []string{"session-002.jsonl", "session-999.jsonl", "session-001.jsonl", "session-000.jsonl"} {
			results <- process(name)
		}
	}()
	recent := map[firstImportSource]struct{}{
		{parser.AgentClaude, reply}:                                       {},
		{parser.AgentClaude, filepath.Join(project, "session-999.jsonl")}: {},
	}
	checked := false
	stats := engine.collectAndBatchWithOptions(ctx, results, 5, 5, func(p Progress) {
		if p.Phase != PhaseSyncing {
			return
		}
		switch p.SessionsDone {
		case 2:
			assert.Empty(t, emitter.Scopes())
		case 3:
			assert.Equal(t, []string{"startup"}, emitter.Scopes())
			for id, count := range map[string]int{"session-999": 1, "session-003": 2} {
				session, err := archive.GetSession(ctx, id)
				if assert.NoError(t, err) && assert.NotNil(t, session) {
					assert.Equal(t, count, session.MessageCount)
				}
			}
			checked = true
		}
	}, sessionwrite.ModeDefault, collectAndBatchOptions{recent: recent})
	<-done
	assert.True(t, checked)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, []string{"startup"}, emitter.Scopes())
}

func TestStartupSkipsRefreshForUnchangedFiles(t *testing.T) {
	t.Parallel()
	archive, project := importStartupSessions(t, 3)
	emitter := &syncfixture.Emitter{}
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Dir(project)}}, Machine: "local", Emitter: emitter,
	})
	t.Cleanup(engine.Close)
	stats, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, ran)
	assert.Zero(t, stats.Synced)
	assert.NotContains(t, emitter.Scopes(), "startup")
}

func TestScopedUpgradeRefreshesRecentFilesFirst(t *testing.T) {
	useSmallImportWave(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	// Each provider alone has more sessions than one wave.
	const count, forgeCount = 40, 40
	for i := range count {
		writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
	}
	forgeRoot := t.TempDir()
	forgePath := syncfixture.WriteForgeDB(t, forgeRoot)
	forge, err := sql.Open("sqlite3", forgePath)
	require.NoError(t, err)
	forgeTx, err := forge.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	for i := 2; i <= forgeCount; i++ {
		id := fmt.Sprintf("conv-%03d", i)
		_, err = forgeTx.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id = 'conv-001'`, id, id)
		require.NoError(t, err)
	}
	require.NoError(t, forgeTx.Commit())
	require.NoError(t, forge.Close())
	claudeFactory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	forgeFactory, ok := providers.FactoryByType(parser.AgentForge)
	require.True(t, ok)
	factories := []parser.ProviderFactory{claudeFactory, forgeFactory}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentForge: {forgeRoot}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: factories,
	})
	t.Cleanup(engine.Close)
	engine.writer.WorkerCountOverride = 1
	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, count+forgeCount, initial.Synced)
	forge, err = sql.Open("sqlite3", forgePath)
	require.NoError(t, err)
	_, err = forge.ExecContext(t.Context(), `UPDATE conversations SET context = REPLACE(context, 'Run provider process.', 'Refreshed database.'), updated_at = '2030-01-01 00:00:00' WHERE conversation_id IN ('conv-001', 'conv-002')`)
	require.NoError(t, err)
	require.NoError(t, forge.Close())
	for i := count - 20; i < count; i++ {
		path := filepath.Join(project, fmt.Sprintf("session-%03d.jsonl", i))
		content := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "refreshed").String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		mtime := time.Unix(1800000000+int64(i), 0)
		require.NoError(t, os.Chtimes(path, mtime, mtime))
	}
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = ? WHERE (agent = 'claude' AND id >= 'session-020') OR id IN ('forge:conv-001', 'forge:conv-002')`, db.CurrentDataVersion()-1)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
		return err
	}))
	engine.Close()
	refresh := make(chan string, 1)
	firstCollected := make(chan struct{})
	engine = NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentForge: {forgeRoot}}, Machine: "local", DeferStartupMaintenance: true,
		ProviderFactories: []parser.ProviderFactory{syncfixture.CountingDBFactory{ProviderFactory: claudeFactory, Wait: firstCollected, WaitFor: func(name string) bool { return name != "session-039.jsonl" }}, forgeFactory},
		Emitter: emitterFunc(func(scope string) {
			if scope == "sessions" {
				select {
				case refresh <- scope:
				default:
				}
			}
		}),
	})
	t.Cleanup(engine.Close)
	engine.writer.WorkerCountOverride = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	paused := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan SyncStats, 1)
	go func() {
		done <- engine.SyncAll(ctx, func(p Progress) {
			if p.Phase == PhaseSyncing && p.SessionsDone == 3 {
				close(firstCollected)
			}
			if p.Phase == PhaseSyncing && p.SessionsDone == 10 {
				close(paused)
				<-resume
			}
		})
	}()
	finished := false
	var resumeOnce sync.Once
	release := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(func() {
		cancel()
		release()
		if !finished {
			<-done
		}
	})
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "sync did not reach the first batch")
	}
	select {
	case scope := <-refresh:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "open consumer did not receive a refresh")
	}
	var refreshed int
	err = archive.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE content IN ('Refreshed database.', 'refreshed')`).Scan(&refreshed)
	require.NoError(t, err)
	assert.Equal(t, 10, refreshed)
	for _, id := range []string{"forge:conv-001", "forge:conv-002", "session-039"} {
		session, err := archive.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		require.NotNil(t, session.FirstMessage)
		if id == "session-039" {
			assert.Equal(t, "refreshed", *session.FirstMessage)
		} else {
			assert.Equal(t, "Refreshed database.", *session.FirstMessage)
		}
	}
	cancel()
	release()
	stats := <-done
	finished = true
	assert.True(t, stats.Aborted)
	engine.writer.WorkerCountOverride = 4
	var finalProgress Progress
	retry := engine.SyncAll(t.Context(), func(p Progress) {
		if p.Phase == PhaseDone {
			finalProgress = p
		}
	})
	assert.Equal(t, count+forgeCount, finalProgress.SessionsTotal)
	assert.Equal(t, finalProgress.SessionsTotal, finalProgress.SessionsDone)
	assert.False(t, retry.Aborted)
	assert.Zero(t, retry.Failed)
	assert.Positive(t, retry.Synced)
	assert.Less(t, retry.Synced, 22, "retry should retain the already committed batch")
	pending, err := archive.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestScopedUpgradeDoesNotRetryFailedDatabaseSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := syncfixture.WriteForgeDB(t, root)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	for _, id := range []string{"conv-002", "conv-003"} {
		_, err = source.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id='conv-001'`, id, id)
		require.NoError(t, err)
	}
	factory, ok := providers.FactoryByType(parser.AgentForge)
	require.True(t, ok)
	var discovered atomic.Int32
	var broken atomic.Bool
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{firstImportBrokenFactory{syncfixture.CountingDBFactory{ProviderFactory: factory, Discovered: &discovered}, &broken}}})
	t.Cleanup(engine.Close)
	engine.writer.WorkerCountOverride = 1
	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	discovered.Store(0)
	_, err = source.ExecContext(t.Context(), `UPDATE conversations SET context=REPLACE(context, 'Run provider process.', 'Changed source.'), updated_at='2030-01-01 00:00:00' WHERE conversation_id='conv-001'`)
	require.NoError(t, err)
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE id='forge:conv-001';
			INSERT OR REPLACE INTO stats(key,value) VALUES('scoped_upgrade_pending',?)`, db.CurrentDataVersion()-1, db.CurrentDataVersion())
		return err
	}))
	broken.Store(true)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Failed)
	pending, err := archive.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending)
	assert.EqualValues(t, 3, discovered.Load())
	assert.Equal(t, db.CurrentDataVersion()-1, archive.GetSessionDataVersion(t.Context(), "forge:conv-001"))
	messages, err := archive.GetAllMessages(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "Run provider process.", messages[0].Content)
	broken.Store(false)
	retry := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, retry.Failed)
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), "forge:conv-001"))
	messages, err = archive.GetAllMessages(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "Changed source.", messages[0].Content)
}

func TestSortDiscoveredFilesByMtime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files func(t *testing.T) []parser.DiscoveredFile
		check func(t *testing.T, files []parser.DiscoveredFile)
	}{
		{name: "agent recency", files: func(t *testing.T) []parser.DiscoveredFile {
			t.Helper()
			return []parser.DiscoveredFile{
				{Agent: parser.AgentForge, Path: "same", ProviderSource: &parser.SourceRef{DiscoveryMTimeNS: 30}},
				{Agent: parser.AgentZCode, Path: "same", ProviderSource: &parser.SourceRef{DiscoveryMTimeNS: 10}},
				{Agent: parser.AgentForge, Path: "middle", ProviderSource: &parser.SourceRef{DiscoveryMTimeNS: 20}},
			}
		}, check: func(t *testing.T, files []parser.DiscoveredFile) {
			t.Helper()
			assert.Equal(t, []string{"same", "middle", "same"}, []string{files[0].Path, files[1].Path, files[2].Path})
			assert.Equal(t, parser.AgentForge, files[0].Agent)
			assert.Equal(t, parser.AgentZCode, files[2].Agent)
		}},
		{name: "Claude companion", files: func(t *testing.T) []parser.DiscoveredFile {
			t.Helper()
			dir := filepath.Join(t.TempDir(), "project", "parent", "subagents")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			var files []parser.DiscoveredFile
			for _, id := range []string{"old", "recent"} {
				path := filepath.Join(dir, "agent-"+id+".jsonl")
				require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
				fileTime := time.Unix(1700000000, 0)
				require.NoError(t, os.Chtimes(path, fileTime, fileTime))
				meta := filepath.Join(dir, "agent-"+id+".meta.json")
				require.NoError(t, os.WriteFile(meta, []byte(`{"description":"title"}`), 0o600))
				when := time.Now().Add(time.Hour)
				if id == "recent" {
					when = when.Add(time.Hour)
				}
				require.NoError(t, os.Chtimes(meta, when, when))
				files = append(files, parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path})
			}
			return files
		}, check: func(t *testing.T, files []parser.DiscoveredFile) {
			t.Helper()
			assert.Contains(t, files[0].Path, "agent-recent.jsonl")
		}},
		{name: "watermark only", files: func(t *testing.T) []parser.DiscoveredFile {
			t.Helper()
			dbPath, conn := newCompositeContainerTestDB(t)
			const sessionRow = int64(1779012000000)
			const childWrite = int64(1779012500000)
			_, err := conn.ExecContext(t.Context(), "INSERT INTO session (id, project_id, time_created, time_updated) VALUES ('ses-1', 'proj', ?, ?)", sessionRow, sessionRow)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), "INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES ('msg-1', 'ses-1', '{}', ?, ?)", childWrite, childWrite)
			require.NoError(t, err)
			root := filepath.Dir(dbPath)
			provider, ok := providers.New(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: dbPath, WatchRoot: root, AllowWatermarkOnlySources: true})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			return []parser.DiscoveredFile{{Agent: parser.AgentOpenCode, Path: sources[0].DisplayPath, ProviderSource: &sources[0], ProviderProcess: true}}
		}, check: func(t *testing.T, files []parser.DiscoveredFile) {
			t.Helper()
			carried, ok := opencode.SourceWatermarkOnlyMTimeNS(*files[0].ProviderSource)
			require.True(t, ok)
			assert.Equal(t, carried, discoveredFileOrderingMtime(t.Context(), files[0]))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files(t)
			SortDiscoveredFilesByMtime(t.Context(), files)
			tc.check(t, files)
		})
	}
}

func TestScopedUpgradePrioritizesChangedCurrentDatabaseSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := syncfixture.WriteForgeDB(t, root)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	_, err = source.ExecContext(t.Context(), `INSERT INTO conversations SELECT 'conv-002', title, workspace_id, REPLACE(context, 'conv-001', 'conv-002'), created_at, updated_at, metrics FROM conversations WHERE conversation_id='conv-001'`)
	require.NoError(t, err)
	for i := 3; i <= 25; i++ {
		id := fmt.Sprintf("conv-%03d", i)
		_, err = source.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id='conv-001'`, id, id)
		require.NoError(t, err)
	}
	zcodeRoot := t.TempDir()
	zcodePath := writeProcessProviderZCodeDB(t, zcodeRoot)
	zcode, err := sql.Open("sqlite3", zcodePath)
	require.NoError(t, err)
	defer zcode.Close()
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {root}, parser.AgentZCode: {zcodeRoot}}, Machine: "local", DeferStartupMaintenance: true}
	engine := NewEngine(t.Context(), archive, cfg)
	engine.writer.WorkerCountOverride = 1
	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, 26, initial.Synced)
	engine.Close()
	_, err = source.ExecContext(t.Context(), `UPDATE conversations SET context=REPLACE(context, 'Run provider process.', 'Changed source.'), updated_at=CASE conversation_id WHEN 'conv-001' THEN '2030-01-01 00:00:00' WHEN 'conv-002' THEN '2020-01-01 00:00:00' ELSE '2029-01-01 00:00:00' END`)
	require.NoError(t, err)
	_, err = zcode.ExecContext(t.Context(), `UPDATE session SET title='Changed Z Code', time_updated='2031-01-01 00:00:00' WHERE id='session-001'`)
	require.NoError(t, err)
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE id='forge:conv-002'; INSERT OR REPLACE INTO stats(key,value) VALUES('scoped_upgrade_pending',?)`, db.CurrentDataVersion()-1, db.CurrentDataVersion())
		return err
	}))
	firstZCode := ""
	firstOld := ""
	var committed []int
	done := false
	firstCollected := make(chan struct{})
	forgeFactory, ok := providers.FactoryByType(parser.AgentForge)
	require.True(t, ok)
	zcodeFactory, ok := providers.FactoryByType(parser.AgentZCode)
	require.True(t, ok)
	cfg.ProviderFactories = []parser.ProviderFactory{syncfixture.CountingDBFactory{ProviderFactory: forgeFactory, Wait: firstCollected}, zcodeFactory}
	cfg.Emitter = emitterFunc(func(scope string) {
		if scope != "sessions" || done {
			return
		}
		var n int
		err := archive.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE content = 'Changed source.'`).Scan(&n)
		require.NoError(t, err)
		committed = append(committed, n)
		if len(committed) > 1 {
			return
		}
		name, found, err := archive.GetSessionName(t.Context(), "zcode:session-001")
		if err != nil {
			firstZCode = err.Error()
		} else if found {
			firstZCode = name
		}
		old, err := archive.GetSession(t.Context(), "forge:conv-002")
		if err == nil && old != nil && old.FirstMessage != nil {
			firstOld = *old.FirstMessage
		}
	})
	engine = NewEngine(t.Context(), archive, cfg)
	defer engine.Close()
	engine.writer.WorkerCountOverride = 1
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result := engine.SyncAll(ctx, func(p Progress) {
		if p.Phase == PhaseSyncing && p.SessionsDone == 1 {
			close(firstCollected)
		}
		if p.Phase == PhaseDone {
			done = true
		}
	})
	require.Zero(t, result.Failed)
	require.Equal(t, "Changed Z Code", firstZCode)
	require.Equal(t, "Run provider process.", firstOld)
	require.GreaterOrEqual(t, len(committed), 2)
	assert.Positive(t, committed[0])
	assert.Less(t, committed[0], 25)
	assert.Equal(t, 25, committed[len(committed)-1])
}

func TestScopedUpgradeSkipsUnchangedZCode(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeProcessProviderZCodeDB(t, root)
	factory, ok := providers.FactoryByType(parser.AgentZCode)
	require.True(t, ok)
	var parses atomic.Int32
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentZCode: {root}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: []parser.ProviderFactory{syncfixture.CountingDBFactory{ProviderFactory: factory, Parses: &parses}}}
	engine := NewEngine(t.Context(), archive, cfg)
	defer engine.Close()
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	parses.Store(0)
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key,value) VALUES('scoped_upgrade_pending',?)`, db.CurrentDataVersion())
		return err
	}))
	result := engine.SyncAll(t.Context(), nil)
	require.Zero(t, result.Failed)
	assert.Zero(t, parses.Load())
	assert.Zero(t, result.Synced)
}

func TestScopedUpgradeFlushesWithinScanWindow(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	defer engine.Close()
	const total = 252
	results := make(chan FileResult, total)
	for i := range total {
		job := FileResult{Skip: true}
		if i == 0 || i == 100 || i == 200 {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("%d.jsonl", i))
			job = FileResult{Results: []parser.ParseResult{{Session: parser.ParsedSession{ID: fmt.Sprintf("session-%d", i), Project: "project", Machine: "local", Agent: parser.AgentClaude, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}}}}, agent: parser.AgentClaude, Path: path, machine: "local"}
		}
		results <- job
	}
	close(results)
	seen := 0
	var commits []int
	engine.collectAndBatchWithOptions(t.Context(), results, total, total, nil, sessionwrite.ModeDefault, collectAndBatchOptions{
		flushOnNoWrite: true,
		observeResult:  func(FileResult) { seen++ },
		afterWrite:     func() { commits = append(commits, seen) },
	})
	require.GreaterOrEqual(t, len(commits), 2)
	assert.LessOrEqual(t, commits[1]-commits[0], firstImportWaveSize)
	assert.LessOrEqual(t, len(commits), 3)
}

const textIndexObjects = `SELECT count(*) FROM sqlite_master WHERE
	(type='table' AND (name GLOB 'tool_*_trigram_fts' OR name IN ('message_trigram_fts', 'thinking_trigram_fts'))) OR
	(type='trigger' AND (name GLOB 'tool_*_trigram_fts_a?' OR name GLOB 'messages_trigram_a?'))`

func TestFirstImportTextIndexes(t *testing.T) {
	useSmallImportWave(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0o700))
	count := firstImportWaveSize + 1
	session := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "run pwd").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "tool-1", "name": "Bash", "input": map[string]string{"command": "pwd"},
		}}, "2026-01-01T00:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("tool-1", "findoutput", "2026-01-01T00:00:03Z")).String()
	for i := range count {
		require.NoError(t, os.WriteFile(filepath.Join(project, fmt.Sprintf("session-%03d.jsonl", i)), []byte(session), 0o600))
	}

	for _, tc := range []struct {
		name             string
		interrupt, built bool
	}{
		{"complete", false, false}, {"resume", true, true}, {"resume before the index is built", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			open := func() *archivedb.DB {
				archive, err := archivedb.Wrap(db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil))
				require.NoError(t, err)
				return archive
			}
			archive := open()
			defer func() { require.NoError(t, archive.Close()) }()
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			defer raw.Close()
			run := func(c context.Context, progress ProgressFunc) error {
				engine := NewEngine(c, archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DeferStartupMaintenance: true})
				defer engine.Close()
				engine.writer.WorkerCountOverride = 1
				_, _, err := engine.RunFirstImport(c, progress)
				return err
			}
			require.NoError(t, archive.RepairMessageFTS(ctx))
			select {
			case <-archive.SearchRepairQueued():
			default:
			}
			c, cancel := context.WithCancel(ctx)
			defer cancel()
			paused := false
			checkProgress := func(p Progress) {
				if paused || p.Phase != PhaseSyncing || p.SessionsTotal != count || p.SessionsDone != 0 {
					return
				}
				paused = true
				var tables int
				require.NoError(t, raw.QueryRowContext(ctx, textIndexObjects).Scan(&tables))
				assert.Zero(t, tables)
				for source, pattern := range map[string]string{"tool_result": "findoutput", "messages": "un pw"} {
					page, err := archive.SearchContent(ctx, db.ContentSearchFilter{Sources: []string{source}, Pattern: pattern, Limit: count, IncludeOneShot: true})
					require.NoError(t, err)
					assert.Len(t, page.Matches, firstImportWaveSize, source)
				}
				if tc.interrupt {
					cancel()
				}
			}
			err = run(c, checkProgress)
			require.True(t, paused)
			select {
			case <-archive.SearchRepairQueued():
			default:
				require.FailNow(t, "first import didn't signal the search repair loop")
			}
			if tc.interrupt {
				require.ErrorIs(t, err, context.Canceled)
				require.NoError(t, archive.Close())
				archive = open()
				if tc.built {
					require.NoError(t, archive.RepairMessageFTS(ctx))
				}
				marker, err := archive.GetSyncState(ctx, FirstImportPendingKey)
				require.NoError(t, err)
				require.Equal(t, "1", marker)
				deferred := false
				require.NoError(t, run(ctx, func(p Progress) {
					if p.Phase != PhaseSyncing {
						return
					}
					var tables int
					require.NoError(t, raw.QueryRowContext(ctx, textIndexObjects).Scan(&tables))
					deferred = deferred || tables == 0
				}))
				assert.Equal(t, !tc.built, deferred)
				assert.Equal(t, !tc.built, archive.SearchRepairPending())
			} else {
				require.NoError(t, err)
				assert.True(t, archive.SearchRepairPending())
			}
			require.NoError(t, archive.RepairMessageFTS(ctx))
			var objects int
			require.NoError(t, raw.QueryRowContext(ctx, textIndexObjects).Scan(&objects))
			assert.Equal(t, 17, objects)
		})
	}
}
