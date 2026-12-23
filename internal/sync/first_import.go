package sync

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

const firstImportWaveSize = 100

// FirstImportPendingKey records whether initial reconciliation still needs to run.
const FirstImportPendingKey = "first_import_pending"

// firstImportSynced keeps partial index builds across discovery retries.
const firstImportSynced = "2"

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
	return e.syncAllLocked(ctx, onProgress, time.Time{}, nil, syncWriteFirstImport, false, false)
}

// RunFirstImport publishes recent sessions before completing startup reconciliation.
// Tool text remains searchable by scan until the background index build finishes.
func (e *Engine) RunFirstImport(ctx context.Context, onProgress ProgressFunc) (SyncStats, bool, error) {
	pending, err := e.db.GetSyncState(ctx, FirstImportPendingKey)
	if err != nil {
		return SyncStats{}, false, err
	}
	// Incomplete discovery can keep the marker set after repair finishes.
	if pending != firstImportSynced {
		if err := e.db.SetSyncState(ctx, FirstImportPendingKey, "1"); err != nil {
			return SyncStats{}, false, err
		}
		if err := e.db.DropToolIndex(ctx); err != nil {
			log.Printf("first import: defer tool indexing: %v", err)
		} else {
			defer func() {
				if err := e.db.QueueToolIndexRepair(context.WithoutCancel(ctx)); err != nil {
					log.Printf("first import: queue tool index repair: %v", err)
				}
			}()
		}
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
	stats, ran, err := e.RunStartupSyncFallback(ctx, onProgress)
	if err == nil && ctx.Err() == nil && !stats.Aborted && pending != firstImportSynced {
		marker, markerErr := e.db.GetSyncState(ctx, FirstImportPendingKey)
		if markerErr == nil && marker == "1" {
			markerErr = e.db.SetSyncState(ctx, FirstImportPendingKey, firstImportSynced)
		}
		if markerErr != nil {
			log.Printf("first import: record completed sync: %v", markerErr)
		}
	}
	return stats, ran, err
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
		parser.AgentFreebuffDesktop,
	} {
		var roots []string
		for _, root := range e.sources().agentDirs[agent] {
			if root != "" && scope.includes(root) {
				roots = append(roots, root)
			}
		}
		factory := e.sources().providerFactories[agent]
		if len(roots) == 0 || factory == nil {
			continue
		}
		provider := factory.NewProvider(parser.ProviderConfig{Roots: roots, Machine: e.machine, SourceMachines: e.sources().sourceMachines[agent]})
		discoverer, ok := provider.(parser.StreamingDiscoverer)
		if !ok || provider.Capabilities().Source.StreamingDiscovery != parser.CapabilitySupported {
			continue
		}
		err := discoverer.DiscoverEach(ctx, func(source parser.SourceRef) error {
			visit(parser.DiscoveredFile{Agent: agent, Path: providerDiscoveredPath(source), ProviderSource: &source, ProviderProcess: true})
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
