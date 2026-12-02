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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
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
	t.Parallel()
	for _, tc := range []struct {
		name           string
		count, pauseAt int
		cancel         bool
	}{
		{"resume", 250, 200, false},
		{"cancel", 450, 400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(project, 0o755))
			for i := range tc.count {
				writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
			}
			archive := openTestDB(t)
			refresh := make(chan struct{}, 1)
			releaseRefresh := make(chan struct{})
			paused := make(chan struct{}, 1)
			resume := make(chan struct{})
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
						if err == nil && len(page.Sessions) > 100 && events.CompareAndSwap(0, 1) {
							refresh <- struct{}{}
						}
					}
				}),
			})
			t.Cleanup(engine.Close)
			engine.workerCountOverride = 1
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, err := engine.RunFirstImport(ctx, func(progress Progress) {
					if progress.Phase == PhaseSyncing && progress.SessionsTotal == tc.count {
						fallback.Store(true)
					}
					if progress.Phase == PhaseSyncing && progress.SessionsDone == tc.pauseAt {
						paused <- struct{}{}
						<-resume
					}
				})
				done <- err
			}()
			finished := false
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseRefresh); close(resume) }) }
			t.Cleanup(func() {
				release()
				if !finished {
					<-done
				}
			})
			select {
			case <-refresh:
			case <-time.After(30 * time.Second):
				require.FailNow(t, "no refresh while importing older sessions")
			}
			select {
			case <-paused:
			case <-time.After(30 * time.Second):
				require.FailNow(t, "import did not reach the pause")
			}
			marker, err := archive.GetSyncState(t.Context(), "first_import_pending")
			require.NoError(t, err)
			require.Equal(t, "1", marker)
			if tc.cancel {
				cancel()
			} else {
				page, err := archive.ListSessions(t.Context(), db.SessionFilter{Limit: 300})
				require.NoError(t, err)
				assert.Greater(t, len(page.Sessions), 100)
				assert.Less(t, len(page.Sessions), tc.count)
				newer, err := archive.GetSession(t.Context(), "session-149")
				require.NoError(t, err)
				older, err := archive.GetSession(t.Context(), "session-000")
				require.NoError(t, err)
				require.NotNil(t, newer)
				require.Nil(t, older)
			}
			release()
			if tc.cancel {
				select {
				case <-done:
					finished = true
				case <-time.After(500 * time.Millisecond): //nolint:kennlint // deadlinetest: cancellation must finish within the deadline after the paused import and emitter are released
					<-done
					finished = true
					require.FailNow(t, "pending refresh delayed cancellation")
				}
			} else {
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
	}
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
	warp, ok := parser.ProviderFactoryByType(parser.AgentWarp)
	require.True(t, ok)
	provider := &firstImportFailingProvider{warp.NewProvider(parser.ProviderConfig{})}
	claude, ok := parser.ProviderFactoryByType(parser.AgentClaude)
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
	claude, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	factory, ok := parser.ProviderFactoryByType(parser.AgentZCode)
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

type countingDBProvider struct {
	parser.Provider
	discovered *atomic.Int32
}

func (p countingDBProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		if p.discovered != nil {
			p.discovered.Add(1)
		}
		return yield(source)
	})
}

type countingDBFactory struct {
	parser.ProviderFactory
	discovered *atomic.Int32
}

type countingParseProvider struct {
	parser.Provider
	parses *atomic.Int32
}

func (p countingParseProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	p.parses.Add(1)
	return p.Provider.Parse(ctx, req)
}

type countingParseFactory struct {
	parser.ProviderFactory
	parses *atomic.Int32
}

func (f countingParseFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return countingParseProvider{f.ProviderFactory.NewProvider(cfg), f.parses}
}

func (p countingParseProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, yield)
}

func (f countingDBFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return countingDBProvider{f.ProviderFactory.NewProvider(cfg), f.discovered}
}

func TestScopedUpgradeRefreshesRecentFilesFirst(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	const count = 250
	for i := range count {
		writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
	}
	forgeRoot := t.TempDir()
	forgePath := writeProcessProviderForgeDB(t, forgeRoot)
	forge, err := sql.Open("sqlite3", forgePath)
	require.NoError(t, err)
	forgeTx, err := forge.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	for i := 2; i <= 502; i++ {
		id := fmt.Sprintf("conv-%03d", i)
		_, err = forgeTx.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id = 'conv-001'`, id, id)
		require.NoError(t, err)
	}
	require.NoError(t, forgeTx.Commit())
	require.NoError(t, forge.Close())
	claudeFactory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	forgeFactory, ok := parser.ProviderFactoryByType(parser.AgentForge)
	require.True(t, ok)
	factories := []parser.ProviderFactory{claudeFactory, forgeFactory}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentForge: {forgeRoot}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: factories,
	})
	t.Cleanup(engine.Close)
	engine.workerCountOverride = 1
	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, count+502, initial.Synced)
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
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = ? WHERE (agent = 'claude' AND id >= 'session-230') OR id IN ('forge:conv-001', 'forge:conv-002')`, db.CurrentDataVersion()-1)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
		return err
	}))
	engine.Close()
	refresh := make(chan string, 1)
	engine = NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentForge: {forgeRoot}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: factories,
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
	engine.workerCountOverride = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	paused := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan SyncStats, 1)
	go func() {
		done <- engine.SyncAll(ctx, func(p Progress) {
			if p.Phase == PhaseSyncing && p.SessionsDone == 22 {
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
	refreshedDB, err := archive.GetSession(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, refreshedDB)
	require.NotNil(t, refreshedDB.FirstMessage)
	assert.Equal(t, "Refreshed database.", *refreshedDB.FirstMessage)
	secondDB, err := archive.GetSession(t.Context(), "forge:conv-002")
	require.NoError(t, err)
	require.NotNil(t, secondDB)
	require.NotNil(t, secondDB.FirstMessage)
	assert.Equal(t, "Refreshed database.", *secondDB.FirstMessage)
	newest, err := archive.GetSession(t.Context(), "session-249")
	require.NoError(t, err)
	require.NotNil(t, newest)
	require.NotNil(t, newest.FirstMessage)
	assert.Equal(t, "refreshed", *newest.FirstMessage)
	cancel()
	release()
	stats := <-done
	finished = true
	assert.True(t, stats.Aborted)
	engine.workerCountOverride = 4
	var finalProgress Progress
	retry := engine.SyncAll(t.Context(), func(p Progress) {
		if p.Phase == PhaseDone {
			finalProgress = p
		}
	})
	t.Run("progress totals", func(t *testing.T) {
		assert.Equal(t, count+502, finalProgress.SessionsTotal)
		assert.Equal(t, finalProgress.SessionsTotal, finalProgress.SessionsDone)
	})
	assert.False(t, retry.Aborted)
	assert.Zero(t, retry.Failed)
}

func TestScopedUpgradeDoesNotRetryFailedDatabaseSource(t *testing.T) {
	root := t.TempDir()
	path := writeProcessProviderForgeDB(t, root)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	for _, id := range []string{"conv-002", "conv-003"} {
		_, err = source.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id='conv-001'`, id, id)
		require.NoError(t, err)
	}
	factory, ok := parser.ProviderFactoryByType(parser.AgentForge)
	require.True(t, ok)
	var discovered atomic.Int32
	var broken atomic.Bool
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{firstImportBrokenFactory{countingDBFactory{ProviderFactory: factory, discovered: &discovered}, &broken}}})
	t.Cleanup(engine.Close)
	engine.workerCountOverride = 1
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
			provider, ok := parser.NewProvider(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: dbPath, WatchRoot: root, AllowWatermarkOnlySources: true})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			return []parser.DiscoveredFile{{Agent: parser.AgentOpenCode, Path: sources[0].DisplayPath, ProviderSource: &sources[0], ProviderProcess: true}}
		}, check: func(t *testing.T, files []parser.DiscoveredFile) {
			t.Helper()
			carried, ok := parser.SourceWatermarkOnlyMTimeNS(*files[0].ProviderSource)
			require.True(t, ok)
			assert.Equal(t, carried, discoveredFileOrderingMtime(t.Context(), files[0]))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files(t)
			sortDiscoveredFilesByMtime(t.Context(), files)
			tc.check(t, files)
		})
	}
}

func TestScopedUpgradePrioritizesChangedCurrentDatabaseSource(t *testing.T) {
	root := t.TempDir()
	path := writeProcessProviderForgeDB(t, root)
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
	engine.workerCountOverride = 1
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
	first := ""
	firstZCode := ""
	firstOld := ""
	done := false
	cfg.Emitter = emitterFunc(func(scope string) {
		if scope != "sessions" || first != "" || done {
			return
		}
		s, err := archive.GetSession(t.Context(), "forge:conv-001")
		if err != nil {
			first = err.Error()
			return
		}
		if s != nil && s.FirstMessage != nil {
			first = *s.FirstMessage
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
	engine.workerCountOverride = 1
	result := engine.SyncAll(t.Context(), func(p Progress) {
		if p.Phase == PhaseDone {
			done = true
		}
	})
	require.Zero(t, result.Failed)
	require.Equal(t, "Changed source.", first, "the newest changed session should be visible in the first published batch")
	require.Equal(t, "Changed Z Code", firstZCode)
	require.Equal(t, "Run provider process.", firstOld)
}

func TestScopedUpgradeSkipsUnchangedZCode(t *testing.T) {
	root := t.TempDir()
	writeProcessProviderZCodeDB(t, root)
	factory, ok := parser.ProviderFactoryByType(parser.AgentZCode)
	require.True(t, ok)
	var parses atomic.Int32
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentZCode: {root}}, Machine: "local", DeferStartupMaintenance: true, ProviderFactories: []parser.ProviderFactory{countingParseFactory{factory, &parses}}}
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

func TestScopedUpgradePublishesDatabaseBatches(t *testing.T) {
	root := t.TempDir()
	path := writeProcessProviderForgeDB(t, root)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	const count = 25
	for i := 2; i <= count; i++ {
		id := fmt.Sprintf("conv-%03d", i)
		_, err = source.ExecContext(t.Context(), `INSERT INTO conversations SELECT ?, title, workspace_id, REPLACE(context, 'conv-001', ?), created_at, updated_at, metrics FROM conversations WHERE conversation_id='conv-001'`, id, id)
		require.NoError(t, err)
	}
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {root}}, Machine: "local", DeferStartupMaintenance: true}
	engine := NewEngine(t.Context(), archive, cfg)
	engine.workerCountOverride = 1
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	engine.Close()
	_, err = source.ExecContext(t.Context(), `UPDATE conversations SET context=REPLACE(context, 'Run provider process.', 'Changed source.'), updated_at='2030-01-01 00:00:00'`)
	require.NoError(t, err)
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE id='forge:conv-003'; INSERT OR REPLACE INTO stats(key,value) VALUES('scoped_upgrade_pending',?)`, db.CurrentDataVersion()-1, db.CurrentDataVersion())
		return err
	}))
	var committed []int
	done := false
	cfg.Emitter = emitterFunc(func(scope string) {
		if scope != "sessions" || done {
			return
		}
		var n int
		err := archive.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE content = 'Changed source.'`).Scan(&n)
		require.NoError(t, err)
		committed = append(committed, n)
	})
	engine = NewEngine(t.Context(), archive, cfg)
	defer engine.Close()
	engine.workerCountOverride = 1
	result := engine.SyncAll(t.Context(), func(p Progress) {
		if p.Phase == PhaseDone {
			done = true
		}
	})
	require.Zero(t, result.Failed)
	require.GreaterOrEqual(t, len(committed), 2)
	assert.Positive(t, committed[0])
	assert.Less(t, committed[0], count)
	assert.Equal(t, count, committed[len(committed)-1])
}

func TestScopedUpgradeInterleavedRefreshCount(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	const count = 100
	for i := range count {
		writeFirstImportClaudeSession(t, project, i, time.Unix(1700000000+int64(i), 0))
	}
	archive := openTestDB(t)
	var emits atomic.Int32
	cfg := EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DeferStartupMaintenance: true,
		Emitter: emitterFunc(func(s string) {
			if s == "sessions" {
				emits.Add(1)
			}
		}),
	}
	engine := NewEngine(t.Context(), archive, cfg)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	engine.Close()
	for i := 0; i < count; i += 2 {
		p := filepath.Join(project, fmt.Sprintf("session-%03d.jsonl", i))
		c := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "changed message longer").String()
		require.NoError(t, os.WriteFile(p, []byte(c), 0o600))
		m := time.Unix(1700000000+int64(i), 0)
		require.NoError(t, os.Chtimes(p, m, m))
	}
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE CAST(substr(id,9) AS INTEGER)%2=0`, db.CurrentDataVersion()-1); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key,value) VALUES('scoped_upgrade_pending',?)`, db.CurrentDataVersion())
		return err
	}))
	emits.Store(0)
	engine = NewEngine(t.Context(), archive, cfg)
	defer engine.Close()
	st := engine.SyncAll(t.Context(), nil)
	require.Zero(t, st.Failed)
	assert.LessOrEqual(t, emits.Load(), int32(15))
}

func TestScopedUpgradeFlushesWithinScanWindow(t *testing.T) {
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	defer engine.Close()
	const total = 252
	results := make(chan syncJob, total)
	for i := range total {
		job := syncJob{skip: true}
		if i == 0 || i == 100 || i == 200 {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("%d.jsonl", i))
			job = syncJob{results: []parser.ParseResult{{Session: parser.ParsedSession{ID: fmt.Sprintf("session-%d", i), Project: "project", Machine: "local", Agent: parser.AgentClaude, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}}}}, agent: parser.AgentClaude, path: path, machine: "local"}
		}
		results <- job
	}
	close(results)
	seen := 0
	var commits []int
	engine.collectAndBatchWithOptions(t.Context(), results, total, total, nil, syncWriteDefault, collectAndBatchOptions{
		flushOnNoWrite: true,
		observeResult:  func(syncJob) { seen++ },
		afterWrite:     func() { commits = append(commits, seen) },
	})
	require.GreaterOrEqual(t, len(commits), 2)
	assert.LessOrEqual(t, commits[1], 201, "the second write must flush within 100 scanned results")
}

func TestFirstImportSelectsRecentSourceActivity(t *testing.T) {
	t.Run("Claude companion", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "project", "parent", "subagents")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		var files []parser.DiscoveredFile
		for i, id := range []string{"old", "recent"} {
			path := filepath.Join(dir, "agent-"+id+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
			fileTime := time.Unix(1700000000, 0)
			require.NoError(t, os.Chtimes(path, fileTime, fileTime))
			meta := filepath.Join(dir, "agent-"+id+".meta.json")
			require.NoError(t, os.WriteFile(meta, []byte(`{"description":"title"}`), 0o600))
			metaTime := time.Now().Add(time.Duration(i+1) * time.Hour)
			require.NoError(t, os.Chtimes(meta, metaTime, metaTime))
			files = append(files, parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path})
		}
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
		defer engine.Close()
		wave := &firstImportWave{limit: 1}
		require.NoError(t, engine.firstImportSelect(t.Context(), files, nil, wave))
		assert.Contains(t, wave.selected, firstImportSource{parser.AgentClaude, files[1].Path})
	})
	t.Run("Z Code session activity", func(t *testing.T) {
		root := t.TempDir()
		dbPath := writeProcessProviderZCodeDB(t, root)
		dbTime := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, os.Chtimes(dbPath, dbTime, dbTime))
		path := filepath.Join(t.TempDir(), "recent.jsonl")
		require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
		fileTime := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, os.Chtimes(path, fileTime, fileTime))
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentZCode: {root}}})
		defer engine.Close()
		wave := &firstImportWave{limit: 1}
		require.NoError(t, engine.firstImportSelect(t.Context(), []parser.DiscoveredFile{{Agent: parser.AgentClaude, Path: path}}, nil, wave))
		assert.Contains(t, wave.selected, firstImportSource{parser.AgentClaude, path})
	})
}
