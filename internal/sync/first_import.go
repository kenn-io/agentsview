package sync

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// firstImportWaveSize is how many sources a first import scans before it
// publishes what it has. It is a variable so a test can cross it cheaply.
var firstImportWaveSize = 100

// FirstImportPendingKey records an interrupted or ongoing initial import.
const FirstImportPendingKey = "first_import_pending"

type firstImportWave struct {
	limit    int
	selected map[firstImportSource]struct{}
	partial  bool
	onWrite  func()
}

type firstImportContextKey struct{}

func firstImportFromContext(ctx context.Context) *firstImportWave {
	wave, _ := ctx.Value(firstImportContextKey{}).(*firstImportWave)
	return wave
}

func (e *Engine) syncNewest(ctx context.Context, onProgress ProgressFunc, onWrite func()) SyncStats {
	wave := &firstImportWave{limit: firstImportWaveSize, onWrite: onWrite}
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	defer e.clearCurrentProgress()
	ctx = context.WithValue(ctx, firstImportContextKey{}, wave)
	return e.syncAllLocked(ctx, onProgress, time.Time{}, nil, sessionwrite.ModeFirstImport, false, false)
}

// RunFirstImport publishes recent sessions before completing startup reconciliation.
// Text remains searchable by scan until the background index build finishes.
func (e *Engine) RunFirstImport(ctx context.Context, onProgress ProgressFunc) (SyncStats, bool, error) {
	pending, err := e.writer.DB.GetSyncState(ctx, FirstImportPendingKey)
	if err != nil {
		return SyncStats{}, false, err
	}
	// The marker can outlive the index build, so a built index is never dropped.
	if pending == "" || !e.writer.DB.ToolIndexReady(ctx) {
		if err := e.writer.DB.SetSyncState(ctx, FirstImportPendingKey, "1"); err != nil {
			return SyncStats{}, false, err
		}
		if err := e.writer.DB.SuspendImportIndexes(ctx); err != nil {
			log.Printf("first import: defer text indexing: %v", err)
		}
		defer func() {
			if err := e.writer.DB.ResumeImportIndexes(context.WithoutCancel(ctx)); err != nil {
				log.Printf("first import: queue index build: %v", err)
			}
		}()
	}
	refresh := make(chan struct{}, 1)
	done := make(chan struct{})
	go e.emitFirstImportRefreshes(ctx, refresh, done)
	defer func() { close(refresh); <-done }()
	onWrite := func() {
		select {
		case refresh <- struct{}{}:
		default:
		}
	}
	stats := e.syncNewest(ctx, onProgress, onWrite)
	if ctx.Err() != nil {
		return stats, true, ctx.Err()
	}
	ctx = context.WithValue(ctx, firstImportContextKey{}, &firstImportWave{onWrite: onWrite})
	return e.RunStartupSyncFallback(ctx, onProgress)
}

func (e *Engine) emitFirstImportRefreshes(ctx context.Context, refresh <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	var lastRefresh time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-refresh:
			if !ok {
				return
			}
		}
		if delay := time.Until(lastRefresh.Add(time.Second)); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return
		}
		e.emit("sessions")
		lastRefresh = time.Now()
	}
}

type firstImportSource struct {
	agent parser.AgentType
	path  string
}

type firstImportCandidate struct {
	source firstImportSource
	mtime  int64
}

func (e *Engine) firstImportSelect(ctx context.Context, files []parser.DiscoveredFile, scope *rootSyncScope, wave *firstImportWave) error {
	candidates := make([]firstImportCandidate, 0, len(files))
	for _, file := range files {
		mtime := discoveredFileOrderingMtime(ctx, file)
		candidates = append(candidates, firstImportCandidate{firstImportSource{file.Agent, file.Path}, max(mtime, 0)})
	}
	err := e.forEachFirstImportDBFile(ctx, scope, func(file parser.DiscoveredFile) {
		candidates = append(candidates, firstImportCandidate{firstImportSource{file.Agent, file.Path}, max(file.ProviderSource.DiscoveryMTimeNS, 0)})
	}, nil)
	if err != nil {
		return err
	}
	wave.partial = len(candidates) > wave.limit
	slices.SortFunc(candidates, func(a, b firstImportCandidate) int {
		if a.mtime != b.mtime {
			if a.mtime > b.mtime {
				return -1
			}
			return 1
		}
		if c := strings.Compare(string(a.source.agent), string(b.source.agent)); c != 0 {
			return c
		}
		return strings.Compare(a.source.path, b.source.path)
	})
	wave.selected = make(map[firstImportSource]struct{}, min(len(candidates), wave.limit))
	for _, candidate := range candidates {
		if len(wave.selected) >= wave.limit {
			break
		}
		wave.selected[candidate.source] = struct{}{}
	}
	return nil
}

func (e *Engine) forEachFirstImportDBFile(ctx context.Context, scope *rootSyncScope, visit func(parser.DiscoveredFile), done func(parser.AgentType, error)) error {
	for _, agent := range []parser.AgentType{
		parser.AgentWarp, parser.AgentForge, parser.AgentPiebald,
		parser.AgentZCode, parser.AgentGoose, parser.AgentCrush,
		parser.AgentFreebuffDesktop, parser.AgentAlma,
	} {
		var roots []string
		for _, root := range e.writer.Sources().AgentDirs[agent] {
			if root != "" && scope.includes(root) {
				roots = append(roots, root)
			}
		}
		factory := e.writer.Sources().ProviderFactories[agent]
		if len(roots) == 0 || factory == nil {
			continue
		}
		provider := factory.NewProvider(parser.ProviderConfig{Roots: roots, Machine: e.writer.Machine, SourceMachines: e.writer.Sources().SourceMachines[agent]})
		discoverer, ok := provider.(parser.StreamingDiscoverer)
		if !ok || provider.Capabilities().Source.StreamingDiscovery != parser.CapabilitySupported {
			continue
		}
		err := discoverer.DiscoverEach(ctx, func(source parser.SourceRef) error {
			visit(parser.DiscoveredFile{Agent: agent, Path: sourcefile.ProviderDiscoveredPath(source), ProviderSource: &source, ProviderProcess: true})
			return ctx.Err()
		})
		if done != nil {
			done(agent, err)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, permErr, otherErr := parser.SplitDiscoveryPermissionErrors(err); otherErr != nil || permErr == nil {
				log.Printf("sync %s first import discovery: %v", agent, err)
			}
		}
	}
	return nil
}
