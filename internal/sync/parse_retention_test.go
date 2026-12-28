package sync

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// parseRetentionFinalizerMarker is padded past 16 bytes so the runtime cannot
// batch it into a tiny allocation slot with a live neighbor, which would stop
// its finalizer from ever running (see runtime.SetFinalizer).
type parseRetentionFinalizerMarker struct {
	value bool
	_     [16]byte
}

func TestClaudeContinuationRetentionIncludesCompanion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths := make([]string, 2)
	var total int64
	sizes := make([]int64, 2)
	for i, parent := range []string{"first-parent", "second-parent"} {
		path := filepath.Join(root, "project", parent, "subagents", "agent-reviewer.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(fmt.Sprintf("2026-08-05T03:%02d:00Z", 40+i*2), "review").
			AddClaudeAssistant(fmt.Sprintf("2026-08-05T03:%02d:00Z", 41+i*2), strings.Repeat("reply ", 1+i*10000)).String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		paths[i], sizes[i] = path, int64(len(content))
		total += sizes[i]
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	for i, path := range paths {
		result, used := engine.processProviderFile(t.Context(), parser.DiscoveredFile{
			Path: path, Agent: parser.AgentClaude, SourceSize: sizes[i], ForceParse: true,
		})
		require.True(t, used)
		require.NoError(t, result.err)
		t.Cleanup(result.retentionLease.Release)
		require.Len(t, result.results, 1)
		assert.Len(t, result.results[0].Messages, 4)
		assert.Equal(t, sizes[i], result.results[0].Session.File.Size,
			"stored source size still describes the selected transcript")
		assert.Equal(t, total, result.sourceBytes,
			"pending writes must carry all parsed source bytes")
		require.NotNil(t, result.retentionLease)
		assert.Equal(t, int64(65536)+4*total, result.retentionLease.retainedBytes,
			"admission must charge both transcripts before parsing")
	}
}

// newWarmBenchEngine builds a small already-synced Claude archive and
// returns an engine watching it, mirroring the fixture shape
// BenchmarkSyncAllWarmNoop uses. Five sessions exercise the per-source
// skip gates a warm no-op pass runs.
func newWarmBenchEngine(t *testing.T) (*Engine, context.Context) {
	t.Helper()
	dir := t.TempDir()
	proj := filepath.Join(dir, "warm-project")
	require.NoError(t, os.MkdirAll(proj, 0o755))
	for s := range 5 {
		builder := testjsonl.NewSessionBuilder()
		for m := 0; m < 6; m += 2 {
			ts := fmt.Sprintf("2026-06-20T10:%02d:00Z", m)
			builder.AddClaudeUser(ts, fmt.Sprintf(
				"user message %d in session %d", m, s,
			))
			builder.AddClaudeAssistant(ts, fmt.Sprintf(
				"assistant reply %d in session %d", m, s,
			))
		}
		path := filepath.Join(proj, fmt.Sprintf("warm-%04d.jsonl", s))
		require.NoError(t, os.WriteFile(
			path, []byte(builder.String()), 0o644,
		))
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {dir},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	return engine, t.Context()
}

func TestWarmNoopSyncAcquiresNoRetentionLeases(t *testing.T) {
	t.Parallel()
	e, ctx := newWarmBenchEngine(t)
	e.SyncAll(ctx, nil) // cold pass parses, acquires leases
	require.NotNil(t, e.bulkRetentionBudget,
		"a full sync pass must run under the bulk retention budget")
	before := e.bulkRetentionBudget.acquired.Load()
	require.Positive(t, before, "cold pass must acquire bulk leases")
	stats := e.SyncAll(ctx, nil) // warm pass: everything skips
	require.Equal(t, 0, stats.Synced)
	assert.Equal(t, before, e.bulkRetentionBudget.acquired.Load(),
		"warm no-op pass must not acquire parse-retention leases")
}

func TestBulkCollectorReleasesFlushedParsedBatch(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged_%t", staged), func(t *testing.T) {
			engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)

			flushed := make(chan struct{})
			engine.writeBatchOverride = func(
				pending []pendingWrite, _ syncWriteMode, _ bool,
			) (int, int, int, int) {
				close(flushed)
				return len(pending), 0, 0, 0
			}

			results := make(chan syncJob, batchSize+1)
			finalized := make(chan struct{})
			func() {
				if staged {
					sink, err := newCodexStagingSink(t.Context(), t.TempDir(), nil)
					require.NoError(t, err)
					runtime.SetFinalizer(sink, func(*codexStagingSink) { close(finalized) })
					results <- syncJob{
						staged: sink,
						results: []parser.ParseResult{{Session: parser.ParsedSession{
							ID: "first", Agent: parser.AgentCodex,
						}}},
					}
					return
				}
				marker := &parseRetentionFinalizerMarker{}
				runtime.SetFinalizer(marker, func(*parseRetentionFinalizerMarker) {
					close(finalized)
				})
				results <- syncJob{
					results: []parser.ParseResult{{
						Session: parser.ParsedSession{
							ID: "first", Agent: parser.AgentClaude,
							ClaudeLinearParse: &marker.value,
						},
					}},
				}
			}()
			for i := 1; i < batchSize; i++ {
				results <- syncJob{
					results: []parser.ParseResult{{
						Session: parser.ParsedSession{
							ID:    fmt.Sprintf("session-%d", i),
							Agent: parser.AgentClaude,
						},
					}},
				}
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				engine.collectAndBatch(
					t.Context(), results, batchSize+1, batchSize+1,
					nil, syncWriteBulk,
				)
			}()
			select {
			case <-flushed:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "collector did not flush the full parsed batch")
			}

			assert.Eventually(t, func() bool {
				runtime.GC()
				runtime.Gosched()
				select {
				case <-finalized:
					return true
				default:
					return false
				}
			}, 2*time.Second, 10*time.Millisecond,
				"flushed parsed batch remained live while the collector awaited more results")

			results <- syncJob{err: errors.New("finish")}
			close(results)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "collector did not finish")
			}
		})
	}
}

func TestFullSyncPassUsesBoundedRetentionAndScavengesOnce(t *testing.T) {
	t.Parallel()
	e, ctx := newWarmBenchEngine(t)
	var scavenges int
	e.bulkRetentionBudget = newBulkParseRetentionBudget(
		defaultBulkParseRetentionBytes,
	)
	e.bulkRetentionBudget.scavenge = func() { scavenges++ }

	e.SyncAll(ctx, nil) // cold pass parses every source
	acquired := e.bulkRetentionBudget.acquired.Load()
	require.Positive(t, acquired,
		"full pass must admit parses through the bulk budget")
	require.NotNil(t, e.bulkRetentionBudget.weighted,
		"full pass must use byte-weighted parse admission")
	assert.Equal(t, defaultBulkParseRetentionBytes, e.bulkRetentionBudget.capacity)
	if e.parseRetentionBudget != nil {
		assert.Zero(t, e.parseRetentionBudget.acquired.Load(),
			"full pass must not consume the bounded daemon budget")
	}
	assert.Equal(t, 1, scavenges,
		"a parse-bearing bulk pass must release memory once at the end")

	stats := e.SyncAll(ctx, nil) // warm pass: everything skips
	require.Equal(t, 0, stats.Synced)
	assert.Equal(t, 1, scavenges,
		"a warm no-op pass must not force another scavenge")
	assert.Nil(t, e.activeRetention.Load(),
		"bulk budget must be uninstalled after the pass")
}

func TestScopedSyncKeepsBoundedRetentionBudget(t *testing.T) {
	t.Parallel()
	e, ctx := newWarmBenchEngine(t)
	cutoff := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	stats := e.SyncAllSince(ctx, cutoff, nil) // cutoff-scoped daemon churn
	require.Positive(t, stats.Synced)
	require.NotNil(t, e.parseRetentionBudget,
		"a cutoff-scoped pass must use the bounded budget")
	assert.Positive(t, e.parseRetentionBudget.acquired.Load(),
		"scoped pass parses must be admitted by the bounded budget")
	assert.Nil(t, e.bulkRetentionBudget,
		"a cutoff-scoped pass must not create the bulk budget")
}

func TestBulkParseRetentionBudgetBoundsConcurrentSourceWeight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
		first, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)
		t.Cleanup(first.Release)

		acquired := make(chan *parseRetentionLease, 1)
		go func() {
			second, acquireErr := budget.acquire(
				t.Context(), defaultParseRetentionBytes,
			)
			if acquireErr == nil {
				acquired <- second
			}
		}()

		synctest.Wait()
		assert.True(t, budget.underPressure(),
			"second bulk parse must wait for retained capacity")
		select {
		case second := <-acquired:
			second.Release()
			require.FailNow(t, "second bulk parse admitted above the retention limit")
		default:
		}

		first.Release()
		synctest.Wait()
		select {
		case second := <-acquired:
			second.Release()
		default:
			require.FailNow(t, "second bulk parse was not admitted after capacity was released")
		}
		assert.Equal(t, int64(2), budget.acquired.Load())
	})
}

func TestBulkParseRetentionBudgetAdmitsWorkerPoolForMediumSources(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		for range maxWorkers {
			lease, err := budget.acquire(ctx, 6<<20)
			require.NoError(t, err,
				"bulk admission must preserve the full worker pool for medium sources")
			t.Cleanup(lease.Release)
		}
	})
}

func TestBulkParseRetentionBudgetScavengesOncePerParseBearingPass(t *testing.T) {
	t.Parallel()
	budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
	var scavenges int
	budget.scavenge = func() { scavenges++ }

	budget.scavengeIfNeeded()
	assert.Zero(t, scavenges, "a pass with no parses must not scavenge")

	lease, err := budget.acquire(
		t.Context(), parseRetentionScavengeThreshold,
	)
	require.NoError(t, err)
	lease.Release()
	budget.scavengeIfNeeded()
	budget.scavengeIfNeeded()
	assert.Equal(t, 1, scavenges,
		"one parse-bearing pass needs exactly one end-of-pass scavenge")
}

func TestBulkParseRetentionBudgetChargesUnknownSourceConservatively(t *testing.T) {
	t.Parallel()
	budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
	lease, err := budget.acquire(t.Context(), 0)
	require.NoError(t, err)
	t.Cleanup(lease.Release)

	assert.Equal(t, budget.capacity, lease.weight,
		"an unknown source must reserve all active parse capacity")
	assert.GreaterOrEqual(t, lease.retainedBytes, budget.pendingCapacity,
		"an unknown source must trigger a standalone pending write")
}

func TestCollectAndBatchFlushesOnByteCap(t *testing.T) {
	t.Parallel()
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	var batchLengths []int
	engine.writeBatchOverride = func(
		batch []pendingWrite, _ syncWriteMode, _ bool,
	) (int, int, int, int) {
		batchLengths = append(batchLengths, len(batch))
		return len(batch), 0, 0, 0
	}
	results := make(chan syncJob, 2)
	for i := range 2 {
		results <- syncJob{
			path:        fmt.Sprintf("/sessions/large-%d.jsonl", i),
			sourceBytes: parseBatchBytesLimit,
			results: []parser.ParseResult{{
				Session: parser.ParsedSession{
					ID:    fmt.Sprintf("byte-cap-%d", i),
					Agent: parser.AgentClaude,
				},
			}},
		}
	}
	close(results)

	stats := engine.collectAndBatch(
		t.Context(), results, 2, 2, nil, syncWriteDefault,
	)

	assert.Equal(t, []int{1, 1}, batchLengths,
		"each oversized pending result must flush its own batch")
	assert.Equal(t, 2, stats.Synced)
}

func TestParseRetentionBudgetBoundsConcurrentSourceWeight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		first, err := budget.acquire(t.Context(), 7<<20)
		require.NoError(t, err)
		second, err := budget.acquire(t.Context(), 7<<20)
		require.NoError(t, err)
		t.Cleanup(first.Release)
		t.Cleanup(second.Release)

		acquired := make(chan *parseRetentionLease, 1)
		go func() {
			lease, acquireErr := budget.acquire(t.Context(), 7<<20)
			if acquireErr == nil {
				acquired <- lease
			}
		}()

		synctest.Wait()
		select {
		case lease := <-acquired:
			lease.Release()
			require.FailNow(t, "third parse admitted above the weighted retention limit")
		default:
		}

		first.Release()
		synctest.Wait()
		select {
		case lease := <-acquired:
			lease.Release()
		default:
			require.FailNow(t, "third parse was not admitted after capacity was released")
		}
	})
}

func TestParseRetentionBudgetRunsOversizedSourceExclusively(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		oversized, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)
		t.Cleanup(oversized.Release)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		acquired := make(chan error, 1)
		go func() {
			_, acquireErr := budget.acquire(ctx, 1)
			acquired <- acquireErr
		}()
		synctest.Sleep(50 * time.Millisecond)
		synctest.Wait()
		select {
		case err = <-acquired:
		default:
			require.FailNow(t, "oversized source admission did not reach its deadline")
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)

		oversized.Release()
		lease, err := budget.acquire(t.Context(), 1)
		require.NoError(t, err)
		lease.Release()
	})
}

func TestParseRetentionBudgetScavengesOnceAfterKnownLargeSource(t *testing.T) {
	t.Parallel()
	budget := newParseRetentionBudget(defaultParseRetentionBytes)
	var scavenges int
	budget.scavenge = func() { scavenges++ }

	unknown, err := budget.acquire(t.Context(), 0)
	require.NoError(t, err)
	unknown.Release()
	budget.scavengeIfNeeded()
	assert.Zero(t, scavenges, "unknown sources must not force GC on every virtual event")

	large, err := budget.acquire(t.Context(), parseRetentionScavengeThreshold)
	require.NoError(t, err)
	large.Release()
	budget.scavengeIfNeeded()
	budget.scavengeIfNeeded()
	assert.Equal(t, 1, scavenges, "one large batch needs one post-write scavenge")
}

func TestCollectAndBatchRetainsParseLeaseThroughWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		lease, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)

		writeEntered := make(chan struct{})
		allowWrite := make(chan struct{})
		engine.writeBatchOverride = func(
			batch []pendingWrite, _ syncWriteMode, _ bool,
		) (int, int, int, int) {
			assert.Len(t, batch, 1)
			close(writeEntered)
			<-allowWrite
			return len(batch), 0, 0, 0
		}
		results := make(chan syncJob, 1)
		results <- syncJob{
			path:           "/sessions/one.jsonl",
			retentionLease: lease,
			results: []parser.ParseResult{{
				Session: parser.ParsedSession{ID: "one", Agent: parser.AgentClaude},
			}},
		}
		close(results)
		done := make(chan struct{})
		go func() {
			engine.collectAndBatch(
				t.Context(), results, 1, 1, nil, syncWriteDefault,
			)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-writeEntered:
		default:
			require.FailNow(t, "collector did not enter write")
		}

		secondAcquired := make(chan *parseRetentionLease, 1)
		go func() {
			second, acquireErr := budget.acquire(t.Context(), 1)
			if acquireErr == nil {
				secondAcquired <- second
			}
		}()
		synctest.Wait()
		select {
		case second := <-secondAcquired:
			second.Release()
			require.FailNow(t, "next parse admitted while the prior parse payload was being written")
		default:
		}

		close(allowWrite)
		synctest.Wait()
		select {
		case second := <-secondAcquired:
			second.Release()
		default:
			require.FailNow(t, "parse lease was not released after the database write completed")
		}
		<-done
	})
}

func TestArchiveCollectorReleasesParseLeaseBeforeWrite(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode syncWriteMode
	}{
		{name: "default-write", mode: syncWriteDefault},
		{name: "bulk-write", mode: syncWriteBulk},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
				t.Cleanup(engine.Close)
				restore := engine.beginBulkRetentionPass()
				t.Cleanup(restore)
				budget := engine.retentionBudget()
				lease, err := budget.acquire(
					t.Context(), defaultBulkParseRetentionBytes,
				)
				require.NoError(t, err)

				writeEntered := make(chan struct{})
				allowWrite := make(chan struct{})
				var releaseWriteOnce sync.Once
				releaseWrite := func() {
					releaseWriteOnce.Do(func() { close(allowWrite) })
				}
				t.Cleanup(releaseWrite)
				engine.writeBatchOverride = func(
					batch []pendingWrite, _ syncWriteMode, _ bool,
				) (int, int, int, int) {
					assert.Len(t, batch, 1)
					close(writeEntered)
					<-allowWrite
					return len(batch), 0, 0, 0
				}
				results := make(chan syncJob, 1)
				results <- syncJob{
					path:           "/sessions/one.jsonl",
					retentionLease: lease,
					results: []parser.ParseResult{{
						Session: parser.ParsedSession{
							ID: "one", Agent: parser.AgentClaude,
						},
					}},
				}
				close(results)
				done := make(chan struct{})
				go func() {
					engine.collectAndBatch(
						t.Context(), results, 1, 1, nil, tt.mode,
					)
					close(done)
				}()
				synctest.Wait()
				select {
				case <-writeEntered:
				default:
					require.FailNow(t, "collector did not enter write")
				}

				acquireCtx, cancel := context.WithTimeout(
					t.Context(), time.Second,
				)
				t.Cleanup(cancel)
				acquired := make(chan struct {
					next *parseRetentionLease
					err  error
				}, 1)
				go func() {
					next, acquireErr := budget.acquire(acquireCtx, 1)
					acquired <- struct {
						next *parseRetentionLease
						err  error
					}{next: next, err: acquireErr}
				}()
				synctest.Wait()
				var acquireResult struct {
					next *parseRetentionLease
					err  error
				}
				select {
				case acquireResult = <-acquired:
				default:
					require.FailNow(t, "archive writes must not retain active parse admission")
				}
				cancel()
				if acquireResult.next != nil {
					acquireResult.next.Release()
				}
				releaseWrite()
				synctest.Wait()
				select {
				case <-done:
				default:
					require.FailNow(t, "collector did not finish")
				}
				assert.NoError(t, acquireResult.err,
					"archive writes must not retain active parse admission")
			})
		})
	}
}

func TestBulkCollectorBoundsPendingParsedBytesBetweenWrites(t *testing.T) {
	t.Parallel()
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.bulkRetentionBudget = newBulkParseRetentionBudget(128 << 20)
	engine.bulkRetentionBudget.pendingCapacity = 100 << 20
	restore := engine.beginBulkRetentionPass()
	t.Cleanup(restore)
	budget := engine.retentionBudget()

	const sourceBytes = 15 << 20
	first, err := budget.acquire(t.Context(), sourceBytes)
	require.NoError(t, err)
	second, err := budget.acquire(t.Context(), sourceBytes)
	require.NoError(t, err)
	results := make(chan syncJob, 2)
	for i, lease := range []*parseRetentionLease{first, second} {
		results <- syncJob{
			path:           fmt.Sprintf("/sessions/%d.jsonl", i),
			retentionLease: lease,
			results: []parser.ParseResult{{Session: parser.ParsedSession{
				ID: fmt.Sprintf("session-%d", i), Agent: parser.AgentClaude,
			}}},
		}
	}
	close(results)

	var batchLengths []int
	engine.writeBatchOverride = func(
		batch []pendingWrite, _ syncWriteMode, _ bool,
	) (int, int, int, int) {
		batchLengths = append(batchLengths, len(batch))
		return len(batch), 0, 0, 0
	}
	stats := engine.collectAndBatch(
		t.Context(), results, 2, 2, nil, syncWriteBulk,
	)

	assert.Equal(t, []int{1, 1}, batchLengths)
	assert.Equal(t, 2, stats.Synced)
}

func TestCollectAndBatchReportsSubagentRepairProgress(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	ids := make([]string, 501)
	for i := range ids {
		ids[i] = fmt.Sprintf("queued-%03d", i)
	}
	require.NoError(t, database.QueueSubagentParentRepairs(t.Context(), ids))
	results := make(chan syncJob)
	close(results)
	var counts [][2]int
	var details []string
	stats := engine.collectAndBatch(t.Context(), results, 0, 0, func(p Progress) {
		if p.Detail == "Finalizing sync: repairing subagent relationships" && p.SessionsTotal > 0 {
			counts = append(counts, [2]int{p.SessionsDone, p.SessionsTotal})
			current, ok := engine.CurrentProgress()
			require.True(t, ok)
			assert.Equal(t, p.SessionsDone, current.SessionsDone)
		}
		details = append(details, p.Detail)
	}, syncWriteBulk)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, [][2]int{{0, 501}, {250, 501}, {500, 501}, {501, 501}}, counts)
	assert.Contains(t, details, "Finalizing sync: saving repaired subagent relationships")
}

func TestCollectAndBatchReportsFinalizingOnlyBeforeBulkTerminalFlush(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mode       syncWriteMode
		jobs       int
		wantPhase  Phase
		wantDetail string
	}{
		{
			name: "bulk terminal flush", mode: syncWriteBulk, jobs: 1,
			wantPhase:  PhaseFinalizing,
			wantDetail: "Finalizing sync: committing session writes",
		},
		{
			name: "bulk mid-loop flush", mode: syncWriteBulk, jobs: batchSize,
			wantPhase: PhaseSyncing,
		},
		{
			name: "default terminal flush", mode: syncWriteDefault, jobs: 1,
			wantPhase: PhaseSyncing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
				t.Cleanup(engine.Close)
				writeEntered := make(chan struct{})
				allowWrite := make(chan struct{})
				engine.writeBatchOverride = func(
					batch []pendingWrite, _ syncWriteMode, _ bool,
				) (int, int, int, int) {
					close(writeEntered)
					<-allowWrite
					return len(batch), 0, 0, 0
				}
				results := make(chan syncJob, tt.jobs)
				for i := range tt.jobs {
					results <- syncJob{
						path: fmt.Sprintf("/sessions/%03d.jsonl", i),
						results: []parser.ParseResult{{Session: parser.ParsedSession{
							ID: fmt.Sprintf("session-%03d", i), Agent: parser.AgentClaude,
						}}},
					}
				}
				close(results)
				progress := make(chan Progress, tt.jobs+8)
				done := make(chan struct{})
				go func() {
					engine.collectAndBatch(
						t.Context(), results, tt.jobs, tt.jobs,
						func(p Progress) { progress <- p }, tt.mode,
					)
					close(done)
				}()
				synctest.Wait()
				select {
				case <-writeEntered:
				default:
					require.FailNow(t, "collector did not enter write")
				}
				var last Progress
			drain:
				for {
					select {
					case last = <-progress:
					default:
						break drain
					}
				}
				assert.Equal(t, tt.wantPhase, last.Phase)
				assert.Equal(t, tt.wantDetail, last.Detail)
				close(allowWrite)
				synctest.Wait()
				select {
				case <-done:
				default:
					require.FailNow(t, "collector did not finish")
				}
			})
		})
	}
}

func TestCollectAndBatchReportsOrderedBulkFinalization(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		restore := engine.beginBulkRetentionPass()
		defer restore()
		budget := engine.retentionBudget()
		// Parsing a source arms the end-of-pass bulk memory scavenge.
		lease, err := budget.acquire(t.Context(), parseRetentionScavengeThreshold)
		require.NoError(t, err)

		scavengeEntered := make(chan struct{})
		allowScavenge := make(chan struct{})
		budget.scavenge = func() {
			close(scavengeEntered)
			<-allowScavenge
		}
		engine.writeBatchOverride = func(
			batch []pendingWrite, _ syncWriteMode, _ bool,
		) (int, int, int, int) {
			return len(batch), 0, 0, 0
		}
		results := make(chan syncJob, 1)
		results <- syncJob{
			path: "/sessions/one.jsonl", retentionLease: lease,
			results: []parser.ParseResult{{Session: parser.ParsedSession{
				ID: "one", Agent: parser.AgentClaude,
			}}},
		}
		close(results)
		progress := make(chan Progress, 16)
		done := make(chan struct{})
		go func() {
			engine.collectAndBatch(
				t.Context(), results, 1, 1,
				func(p Progress) { progress <- p }, syncWriteBulk,
			)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-scavengeEntered:
		default:
			require.FailNow(t, "collector did not enter memory scavenge")
		}
		var events []Progress
	drain:
		for {
			select {
			case event := <-progress:
				events = append(events, event)
			default:
				break drain
			}
		}
		require.NotEmpty(t, events)
		assert.Equal(t, "Finalizing sync: releasing parsed-session memory",
			events[len(events)-1].Detail)
		close(allowScavenge)
		synctest.Wait()
		select {
		case <-done:
		default:
			require.FailNow(t, "collector did not finish after memory scavenge")
		}
		var details []string
		for _, event := range events {
			if event.Phase == PhaseFinalizing {
				details = append(details, event.Detail)
			}
		}
		assert.Equal(t, []string{
			"Finalizing sync: committing session writes",
			"Finalizing sync: saving session source state",
			"Finalizing sync: linking file-backed subagent sessions",
			"Finalizing sync: repairing subagent relationships",
			"Finalizing sync: releasing parsed-session memory",
		}, details)
	})
}

func TestCollectAndBatchDiscardsPendingResultAfterCancellation(t *testing.T) {
	t.Parallel()
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		Machine:                      "local",
		DiscardPendingWritesOnCancel: true,
	})
	t.Cleanup(engine.Close)
	budget := newParseRetentionBudget(defaultParseRetentionBytes)
	lease, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
	require.NoError(t, err)

	results := make(chan syncJob, 2)
	results <- syncJob{
		results: []parser.ParseResult{{
			Session: parser.ParsedSession{ID: "one", Agent: parser.AgentClaude},
		}},
		path:           "/sessions/one.jsonl",
		retentionLease: lease,
	}
	results <- syncJob{
		results: []parser.ParseResult{{
			Session: parser.ParsedSession{ID: "two", Agent: parser.AgentClaude},
		}},
		path: "/sessions/two.jsonl",
	}
	close(results)
	ctx, cancel := context.WithCancel(t.Context())
	writes := 0
	engine.writeBatchOverride = func(
		[]pendingWrite, syncWriteMode, bool,
	) (int, int, int, int) {
		writes++
		return 1, 0, 0, 0
	}

	observed := 0
	stats := engine.collectAndBatchWithOptions(
		ctx, results, 2, 2, nil, syncWriteDefault,
		collectAndBatchOptions{observeResult: func(syncJob) {
			observed++
			if observed == 2 {
				cancel()
			}
		}},
	)

	assert.True(t, stats.Aborted)
	assert.Zero(t, writes, "cancellation must not flush parsed scratch rows")
	next, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
	require.NoError(t, err, "discarded parse data must release its retention lease")
	next.Release()
}

func TestDrainResultsReleasesParseLeases(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		lease, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)
		results := make(chan syncJob, 1)
		results <- syncJob{retentionLease: lease}
		close(results)

		drainResults(results, 1)

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		next, err := budget.acquire(ctx, defaultParseRetentionBytes)
		require.NoError(t, err)
		next.Release()
	})
}

func TestCollectAndBatchPromotesClaudeSourceAfterShutdownCancellation(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	for _, id := range []string{"root", "fork"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "project-a", Machine: "local", Agent: "claude",
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			id, db.CurrentDataVersion(),
		))
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithCancel(t.Context())
	engine.writeBatchOverride = func(
		batch []pendingWrite, _ syncWriteMode, _ bool,
	) (int, int, int, int) {
		cancel()
		return len(batch), 0, 0, 0
	}
	results := make(chan syncJob, 1)
	results <- syncJob{
		results: []parser.ParseResult{
			{Session: parser.ParsedSession{ID: "root", Agent: parser.AgentClaude}},
			{Session: parser.ParsedSession{ID: "fork", Agent: parser.AgentClaude}},
		},
		agent: parser.AgentClaude,
		path:  "/sessions/root.jsonl",
	}
	close(results)

	engine.collectAndBatch(ctx, results, 1, 2, nil, syncWriteDefault)

	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), "root"))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), "fork"))
}

func TestCollectAndBatchKeepsFanoutUnderOneLeaseUntilOneWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		lease, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)

		parsed := make([]parser.ParseResult, batchSize+1)
		for i := range parsed {
			parsed[i].Session = parser.ParsedSession{
				ID: fmt.Sprintf("fanout-%03d", i), Agent: parser.AgentKiro,
			}
		}
		var batchLengths []int
		engine.writeBatchOverride = func(
			batch []pendingWrite, _ syncWriteMode, _ bool,
		) (int, int, int, int) {
			batchLengths = append(batchLengths, len(batch))
			return len(batch), 0, 0, 0
		}
		results := make(chan syncJob, 1)
		results <- syncJob{
			path:           "/sessions/data.sqlite3",
			retentionLease: lease,
			results:        parsed,
		}
		close(results)

		stats := engine.collectAndBatch(
			t.Context(), results, 1, 1, nil, syncWriteDefault,
		)

		assert.Equal(t, []int{batchSize + 1}, batchLengths)
		assert.Equal(t, batchSize+1, stats.Synced)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		next, err := budget.acquire(ctx, defaultParseRetentionBytes)
		require.NoError(t, err)
		next.Release()
	})
}

func TestStartWorkersKeepsBulkBatchingIndependentOfParseAdmission(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mode       syncWriteMode
		wantWrites int
	}{
		{name: "default", mode: syncWriteDefault, wantWrites: 2},
		{name: "bulk", mode: syncWriteBulk, wantWrites: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const agent parser.AgentType = "retention-test"
				provider := &directStreamingProvider{
					Def: parser.AgentDef{Type: agent},
					parseOutcome: parser.ParseOutcome{
						Results: []parser.ParseResultOutcome{{
							Result: parser.ParseResult{Session: parser.ParsedSession{
								ID: "retention-test:session", Agent: agent,
							}},
						}},
						ResultSetComplete: true,
					},
				}
				engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
					Machine: "local",
					ProviderFactories: []parser.ProviderFactory{
						directStreamingFactory{provider},
					},
					ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
						agent: parser.ProviderMigrationProviderAuthoritative,
					},
				})
				t.Cleanup(engine.Close)
				if tt.mode == syncWriteBulk {
					restore := engine.beginBulkRetentionPass()
					t.Cleanup(restore)
				}
				engine.workerCountOverride = 2
				var writes int
				engine.writeBatchOverride = func(
					batch []pendingWrite, _ syncWriteMode, _ bool,
				) (int, int, int, int) {
					writes++
					return len(batch), 0, 0, 0
				}

				files := make([]parser.DiscoveredFile, 2)
				for i := range files {
					path := filepath.Join(t.TempDir(), fmt.Sprintf("large-%d.jsonl", i))
					file, err := os.Create(path)
					require.NoError(t, err)
					// Two ~48 MiB estimates overflow the default parse budget
					// but fit together within the bulk pending budget.
					require.NoError(t, file.Truncate(12<<20))
					require.NoError(t, file.Close())
					source := parser.SourceRef{
						Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
					}
					files[i] = parser.DiscoveredFile{
						Path: path, Agent: agent, ProviderSource: &source,
						ProviderProcess: true, ForceParse: true,
					}
				}

				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				stats := engine.collectAndBatch(
					ctx, engine.startWorkers(ctx, files), len(files), len(files), nil,
					tt.mode,
				)

				assert.False(t, stats.Aborted)
				assert.Equal(t, 2, stats.Synced)
				assert.Equal(t, tt.wantWrites, writes,
					"bulk parse admission must not fragment the database batch")
			})
		})
	}
}

func TestStartWorkersCancellationReleasesAdmissionWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "retention-cancel-test"
		provider := &directStreamingProvider{
			Def: parser.AgentDef{Type: agent},
			parseOutcome: parser.ParseOutcome{
				Results: []parser.ParseResultOutcome{{
					Result: parser.ParseResult{Session: parser.ParsedSession{
						ID: "retention-cancel-test:session", Agent: agent,
					}},
				}},
				ResultSetComplete: true,
			},
		}
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
			Machine:           "local",
			ProviderFactories: []parser.ProviderFactory{directStreamingFactory{provider}},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				agent: parser.ProviderMigrationProviderAuthoritative,
			},
		})
		t.Cleanup(engine.Close)
		engine.workerCountOverride = 2
		budget := newParseRetentionBudget(defaultParseRetentionBytes)
		engine.parseRetentionBudget = budget

		holder, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err)
		files := make([]parser.DiscoveredFile, 2)
		for i := range files {
			// A provider-authoritative, force-parsed source reaches the provider
			// parse seam where the lease is acquired; a trivial file would return
			// through a skip gate before the admission wait now that acquisition
			// follows the gates.
			path := filepath.Join(t.TempDir(), fmt.Sprintf("waiting-%d.jsonl", i))
			require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
			source := parser.SourceRef{
				Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
			}
			files[i] = parser.DiscoveredFile{
				Path: path, Agent: agent, ProviderSource: &source,
				ProviderProcess: true, ForceParse: true,
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		results := engine.startWorkers(ctx, files)
		synctest.Wait()
		assert.True(t, budget.underPressure(),
			"workers must reach the admission wait before cancellation")
		cancel()
		synctest.Wait()

		for range files {
			job := <-results
			require.ErrorIs(t, job.err, context.Canceled)
			job.releaseRetention()
		}
		holder.Release()
		next, err := budget.acquire(t.Context(), defaultParseRetentionBytes)
		require.NoError(t, err, "canceled waiters must not leak weighted capacity")
		next.Release()
	})
}

// newSQLiteContainerMemberFixture builds a container-shaped fixture: one real
// file named for an OpenCode-family container, truncated to containerBytes,
// fanned into members virtual sources registered with a live container pass.
func newSQLiteContainerMemberFixture(
	t *testing.T, containerBytes int64, members int,
) (*Engine, []parser.DiscoveredFile, string) {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "mimocode.db")
	handle, err := os.Create(dbPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(containerBytes))
	require.NoError(t, handle.Close())

	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	files := make([]parser.DiscoveredFile, members)
	engine.beginStreamingSQLiteContainerPass(nil)
	for i := range files {
		files[i] = parser.DiscoveredFile{
			Path:  parser.VirtualSourcePath(dbPath, fmt.Sprintf("ses-%03d", i)),
			Agent: parser.AgentMiMoCode,
		}
		engine.noteSQLiteContainerDiscovery(files[i])
	}
	engine.finishStreamingSQLiteContainerDiscovery()
	return engine, files, dbPath
}

func TestBulkAdmissionAdmitsWorkerPoolForSQLiteContainerMembers(t *testing.T) {
	t.Parallel()
	engine, files, _ := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	synctest.Test(t, func(t *testing.T) {
		budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		admitted := 0
		for i := range maxWorkers {
			lease, err := budget.acquire(
				ctx, engine.parseRetentionSourceBytes(files[i]),
			)
			if err != nil {
				break
			}
			admitted++
			t.Cleanup(lease.Release)
		}
		assert.Equal(t, maxWorkers, admitted,
			"members of one shared SQLite container must not serialize bulk admission")
	})
}

func TestParseRetentionChargesContainerMemberItsShare(t *testing.T) {
	t.Parallel()
	engine, files, _ := newSQLiteContainerMemberFixture(t, 64<<20, 64)

	assert.Equal(t, int64(1048576), engine.parseRetentionSourceBytes(files[0]),
		"a member must be charged its share of the container, not the whole file")

	var total int64
	for _, file := range files {
		total += engine.parseRetentionSourceBytes(file)
	}
	assert.Equal(t, int64(67108864), total,
		"member shares must sum back to the container they partition")
}

func TestParseRetentionFloorsContainerMemberShareAboveZero(t *testing.T) {
	t.Parallel()
	// A container smaller than its membership divides to zero, which
	// retainedBytes reads as an unknown source and charges the whole budget:
	// the exact fault per-member sizing removes. The floor is what prevents it,
	// so pin it with a fixture the share test's 64 MiB container cannot reach.
	engine, files, _ := newSQLiteContainerMemberFixture(t, 32, 64)

	charged := engine.parseRetentionSourceBytes(files[0])
	assert.Equal(t, int64(1), charged,
		"a member share must floor at one byte, never divide to zero")

	budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
	assert.Equal(t, parseRetentionFixedBytes+parseRetentionMultiplier, budget.weight(charged),
		"the floored share must weigh as a known small source")
	assert.Equal(t, defaultBulkParseRetentionBytes, budget.weight(0),
		"a zero estimate would instead charge the whole admission capacity")

	first, err := budget.acquire(t.Context(), charged)
	require.NoError(t, err)
	defer first.Release()
	second, err := budget.acquire(t.Context(), charged)
	require.NoError(t, err,
		"a floored member share must not hold the budget exclusively")
	second.Release()
}

func TestParseRetentionKeepsDaemonScavengeForLargeNonMembers(t *testing.T) {
	t.Parallel()
	// Preservation invariant: correcting the estimate narrows which sources
	// clear the daemon scavenge threshold. A member's share may now fall below
	// it, which is coherent with the smaller parse, but a genuinely large
	// non-member source must still mark a scavenge.
	engine, files, dbPath := newSQLiteContainerMemberFixture(t, 64<<20, 64)

	memberBytes := engine.parseRetentionSourceBytes(files[0])
	assert.Less(t, memberBytes, parseRetentionScavengeThreshold,
		"a member share below the threshold is what narrows daemon scavenging")

	plainPath := filepath.Join(filepath.Dir(dbPath), "large.jsonl")
	handle, err := os.Create(plainPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(64<<20)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())
	plain := parser.DiscoveredFile{Path: plainPath, Agent: parser.AgentClaude}

	daemon := newParseRetentionBudget(defaultParseRetentionBytes)
	daemon.scavenge = func() {}
	lease, err := daemon.acquire(t.Context(), engine.parseRetentionSourceBytes(plain))
	require.NoError(t, err)
	defer lease.Release()
	assert.True(t, daemon.scavengePending.Load(),
		"a large non-member source must still mark a daemon scavenge")
}

func TestParseRetentionKeepsWholeFileSourceExclusive(t *testing.T) {
	t.Parallel()
	engine, _, dbPath := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	plainPath := filepath.Join(filepath.Dir(dbPath), "whole.jsonl")
	handle, err := os.Create(plainPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(67108864)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())
	plain := parser.DiscoveredFile{Path: plainPath, Agent: parser.AgentClaude}

	sourceBytes := engine.parseRetentionSourceBytes(plain)
	assert.Equal(t, int64(67108864), sourceBytes,
		"a plain source must keep its whole-file size")

	synctest.Test(t, func(t *testing.T) {
		budget := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
		assert.Equal(t, defaultBulkParseRetentionBytes, budget.weight(sourceBytes))

		first, acquireErr := budget.acquire(t.Context(), sourceBytes)
		require.NoError(t, acquireErr)
		t.Cleanup(first.Release)

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, acquireErr = budget.acquire(ctx, sourceBytes)
		assert.ErrorIs(t, acquireErr, context.DeadlineExceeded,
			"a second whole-file source must still block on the bulk budget")
	})
}

func TestParseRetentionIgnoresNonFamilyVirtualPath(t *testing.T) {
	t.Parallel()
	engine, _, dbPath := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	otherPath := filepath.Join(filepath.Dir(dbPath), "other.db")
	handle, err := os.Create(otherPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(67108864)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	assert.Equal(t, int64(67108864), engine.parseRetentionSourceBytes(
		parser.DiscoveredFile{
			Path:  parser.VirtualSourcePath(otherPath, "ses-1"),
			Agent: parser.AgentMiMoCode,
		}),
		"a virtual path over a non-family container base must keep the stat size")
}

func TestParseRetentionKeepsCodexSourceBytesForStagingThreshold(t *testing.T) {
	t.Parallel()
	engine, _, dbPath := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	codexPath := filepath.Join(filepath.Dir(dbPath), "rollout.jsonl")
	handle, err := os.Create(codexPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(67108864)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	assert.Equal(t, int64(67108864), engine.parseRetentionSourceBytes(
		parser.DiscoveredFile{Path: codexPath, Agent: parser.AgentCodex}),
		"the Codex staging threshold input must keep the whole-file size")
}

func TestParseRetentionChargesPromotedStorageShadowWholeSize(t *testing.T) {
	t.Parallel()
	engine, files, _ := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	storagePath := filepath.Join(t.TempDir(), "ses-000.json")
	require.NoError(t, os.WriteFile(storagePath, make([]byte, 4096), 0o644))

	promoted := files[0]
	promoted.ProviderSource = &parser.SourceRef{DisplayPath: storagePath}

	assert.Equal(t, int64(4096), engine.parseRetentionSourceBytes(promoted),
		"a member promoted to its storage shadow is charged the shadow, not a container share")
}

type retentionSourceTestProvider struct {
	parser.ProviderBase
	source parser.SourceRef
}

func (p *retentionSourceTestProvider) FindSource(
	context.Context, parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return p.source, true, nil
}

func (p *retentionSourceTestProvider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{}, nil
}

func (p *retentionSourceTestProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{ResultSetComplete: true}, nil
}

type retentionSourceTestFactory struct {
	provider *retentionSourceTestProvider
}

func (f retentionSourceTestFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f retentionSourceTestFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f retentionSourceTestFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.provider
}

func TestProcessProviderFileUsesResolvedSourceAfterStaleMetadataDiscard(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mimocode.db")
	handle, err := os.Create(dbPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(64<<20)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	shadowPath := filepath.Join(t.TempDir(), "session.json")
	handle, err = os.Create(shadowPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(64<<20)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	virtualPath := parser.VirtualSourcePath(dbPath, "session")
	virtual := parser.SourceRef{
		Provider:       parser.AgentMiMoCode,
		DisplayPath:    virtualPath,
		FingerprintKey: virtualPath,
		Key:            virtualPath,
	}
	provider := &retentionSourceTestProvider{
		source: parser.SourceRef{
			Provider:       parser.AgentMiMoCode,
			DisplayPath:    shadowPath,
			FingerprintKey: shadowPath,
			Key:            shadowPath,
		},
	}
	provider.ProviderBase = parser.ProviderBase{
		Def: parser.AgentDef{Type: parser.AgentMiMoCode},
		Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{
				FindSource: parser.CapabilitySupported,
			},
		},
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentMiMoCode: {filepath.Dir(dbPath)},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{retentionSourceTestFactory{provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentMiMoCode: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	before := parser.SQLiteContainerState{
		DBInode: 1, DBDevice: 2, DBChangeCounter: 3,
	}
	engine.beginStreamingSQLiteContainerPass(map[string]parser.SQLiteContainerState{
		dbPath: before,
	})
	engine.noteSQLiteContainerDiscovery(parser.DiscoveredFile{
		Agent: parser.AgentMiMoCode,
		Path:  virtualPath,
	})
	for i := range 63 {
		engine.noteSQLiteContainerDiscovery(parser.DiscoveredFile{
			Agent: parser.AgentMiMoCode,
			Path:  parser.VirtualSourcePath(dbPath, fmt.Sprintf("sibling-%02d", i)),
		})
	}

	origStat := statSQLiteContainerState
	t.Cleanup(func() { statSQLiteContainerState = origStat })
	statSQLiteContainerState = func(path string) (parser.SQLiteContainerState, bool) {
		if path == dbPath {
			changed := before
			changed.DBChangeCounter++
			return changed, true
		}
		return origStat(path)
	}

	results := engine.startWorkers(t.Context(), []parser.DiscoveredFile{{
		Agent:           parser.AgentMiMoCode,
		Path:            virtualPath,
		ProviderSource:  &virtual,
		ProviderProcess: true,
	}})
	job, ok := <-results
	require.True(t, ok)
	require.NoError(t, job.err)
	assert.Equal(t, int64(64<<20), job.sourceBytes,
		"a source resolved after stale metadata discard must size from the resolved path")
	assert.Equal(t, shadowPath, job.containerResultPath(),
		"container completion must use the resolved source path")
	engine.noteSQLiteContainerResult(job.containerResultPath(), true)
	engine.containerMu.Lock()
	completed := engine.containerPass.completed[dbPath]
	engine.containerMu.Unlock()
	assert.Zero(t, completed,
		"a storage shadow must not count as a completed SQLite member")
	job.releaseAll()
}

func TestRehydrateStorageShadowRemovesSQLiteMembership(t *testing.T) {
	t.Parallel()
	engine, files, dbPath := newSQLiteContainerMemberFixture(t, 64<<20, 64)
	shadowPath := filepath.Join(filepath.Dir(dbPath), "storage", "session.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(shadowPath), 0o755))
	handle, err := os.Create(shadowPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(64<<20)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	provider := &reconciliationSourceStateTestProvider{
		source: parser.SourceRef{
			Provider:    parser.AgentMiMoCode,
			DisplayPath: shadowPath,
		},
	}
	rehydrated, _, err := engine.rehydrateReconciliationPage(
		t.Context(), []reconciliationCandidate{{
			Provider: parser.AgentMiMoCode,
			Identity: "session",
			Path:     files[0].Path,
		}},
		map[parser.AgentType]parser.Provider{
			parser.AgentMiMoCode: provider,
		},
		false,
	)
	require.NoError(t, err)
	require.Len(t, rehydrated, 1)
	assert.Equal(t, 63, engine.sqliteContainerDiscoveredMembers(files[0]),
		"a storage-promoted candidate must leave the remaining SQLite member count")
	assert.Equal(t, int64(64<<20), engine.parseRetentionSourceBytes(rehydrated[0]),
		"a storage-promoted candidate must keep its resolved file size")
}

func TestParseRetentionFallsBackToContainerSizeWithoutPass(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "mimocode.db")
	handle, err := os.Create(dbPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(67108864)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	require.Nil(t, engine.containerPass)

	assert.Equal(t, int64(67108864), engine.parseRetentionSourceBytes(
		parser.DiscoveredFile{
			Path:  parser.VirtualSourcePath(dbPath, "ses-001"),
			Agent: parser.AgentMiMoCode,
		}),
		"a pass tracking no membership must keep the whole-container size")
}

func TestParseRetentionBudgetAdmissionWeights(t *testing.T) {
	t.Parallel()
	bulk := newBulkParseRetentionBudget(defaultBulkParseRetentionBytes)
	daemon := newParseRetentionBudget(defaultParseRetentionBytes)
	for _, tc := range []struct {
		name         string
		budget       *parseRetentionBudget
		sourceBytes  int64
		wantWeight   int64
		wantRetained int64
	}{
		{"bulk_one_byte", bulk, 1, 65540, 65540},
		{"bulk_six_mib", bulk, 6291456, 25231360, 25231360},
		{"bulk_below_clamp", bulk, 67092479, 268435452, 268435452},
		{"bulk_at_clamp", bulk, 67092480, 268435456, 268435456},
		{"bulk_saturated", bulk, 134217728, 268435456, 268435456},
		{"bulk_unknown", bulk, 0, 268435456, 268435456},
		{"bulk_negative", bulk, -1, 268435456, 268435456},
		{"daemon_sixty_four_mib", daemon, 67108864, 67108864, 67108864},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.wantWeight, tc.budget.weight(tc.sourceBytes))
			assert.Equal(t, tc.wantRetained, tc.budget.retainedBytes(tc.sourceBytes))
		})
	}
}

func TestCollectAndBatchFlushesUnderestimatedParsedPayload(t *testing.T) {
	prevPending := bulkPendingRetentionBytes
	bulkPendingRetentionBytes = 4 << 20
	t.Cleanup(func() { bulkPendingRetentionBytes = prevPending })

	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	budget := newBulkParseRetentionBudget(8 << 20)
	engine.bulkRetentionBudget = budget
	engine.activeRetention.Store(budget)

	var batchSizes []int
	engine.writeBatchOverride = func(pending []pendingWrite, _ syncWriteMode, _ bool) (int, int, int, int) {
		batchSizes = append(batchSizes, len(pending))
		return len(pending), 0, 0, 0
	}

	const jobCount = 5
	bigRaw := `"` + strings.Repeat("x", 1500<<10) + `"`
	results := make(chan syncJob, jobCount)
	for i := range jobCount {
		lease, err := budget.acquire(t.Context(), 1024) // severely underestimated source size
		require.NoError(t, err)
		results <- syncJob{
			agent:          parser.AgentClaude,
			path:           fmt.Sprintf("/sessions/s-%d.jsonl", i),
			sourceBytes:    1024,
			retentionLease: lease,
			results: []parser.ParseResult{{
				Session: parser.ParsedSession{ID: fmt.Sprintf("s-%d", i), Agent: parser.AgentClaude},
				Messages: []parser.ParsedMessage{{
					Role:        parser.RoleUser,
					ToolResults: []parser.ParsedToolResult{{ToolUseID: "t1", ContentRaw: bigRaw}},
				}},
			}},
		}
	}
	close(results)

	stats := engine.collectAndBatchWithOptions(
		t.Context(), results, jobCount, jobCount, nil, syncWriteBulk, collectAndBatchOptions{},
	)
	assert.Equal(t, jobCount, stats.Synced)
	assert.GreaterOrEqual(t, len(batchSizes), 3,
		"underestimated sources with large parsed payloads must flush before accumulating in pending: %v", batchSizes)
	for _, n := range batchSizes {
		assert.LessOrEqual(t, n, 2, "each flushed batch must stay within pending payload budget")
	}
}

func TestWriteBatchBulkBoundsRestoredPersistedToolResults(t *testing.T) {
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	prevPending := bulkPendingRetentionBytes
	bulkPendingRetentionBytes = 2 << 20 // writeBatchBytesLimit = 1 MiB
	t.Cleanup(func() { bulkPendingRetentionBytes = prevPending })
	budget := newBulkParseRetentionBudget(4 << 20)
	engine.bulkRetentionBudget = budget
	engine.activeRetention.Store(budget)

	const sessionCount = 4
	restoredText := strings.Repeat("archived tool output line\n", 22000) // ~572 KiB per session
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	batch := make([]pendingWrite, 0, sessionCount)
	for i := range sessionCount {
		sid := fmt.Sprintf("restored-%d", i)
		path := filepath.Join(t.TempDir(), sid+".jsonl")
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: sid, Project: "proj", Machine: "local", Agent: string(parser.AgentClaude),
			FilePath: new(path), MessageCount: 2,
		}))
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
			{
				SessionID: sid, Ordinal: 0, Role: "assistant", Content: "[Bash]", HasToolUse: true,
				Timestamp: ts.Format(time.RFC3339Nano),
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "toolu_1",
					ToolName:            "Bash",
					Category:            "Bash",
					ResultContent:       restoredText,
					ResultContentLength: len(restoredText),
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:           "toolu_1",
						Source:              "tool_result",
						Content:             restoredText,
						ContentLength:       len(restoredText),
						EventIndex:          0,
						Timestamp:           ts.Add(time.Second).Format(time.RFC3339Nano),
						SummaryParticipates: new(true),
					}},
				}},
			},
			{
				SessionID: sid, Ordinal: 1, Role: "user", Content: "",
				Timestamp: ts.Add(time.Second).Format(time.RFC3339Nano),
			},
		}))
		batch = append(batch, pendingWrite{
			sess: parser.ParsedSession{
				ID: sid, Project: "proj", Machine: "local", Agent: parser.AgentClaude,
				File: parser.FileInfo{Path: path, Size: 512, Mtime: ts.UnixNano()},
			},
			msgs: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "[Bash]", HasToolUse: true, Timestamp: ts,
					ToolCalls: []parser.ParsedToolCall{{ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash"}},
				},
				{
					Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID:                 "toolu_1",
						Source:                    "tool_result",
						ContentRaw:                `"<persisted-output>placeholder</persisted-output>"`,
						ContentLength:             len("<persisted-output>placeholder</persisted-output>"),
						PersistedOutputUnresolved: true,
					}},
				},
			},
			forceReplace: true,
		})
	}

	outcome := engine.writeBatchBulkWithOutcomeContext(t.Context(), batch, true)
	require.NoError(t, outcome.err)
	assert.Equal(t, sessionCount, outcome.writtenSessions)
	assert.Zero(t, outcome.failedSessions)
	assert.GreaterOrEqual(t, engine.phaseStats.Batches.Load(), int64(2),
		"restored persisted tool results must flush in bounded chunks instead of one huge batch")

	for i := range sessionCount {
		msgs, err := database.GetAllMessages(t.Context(), fmt.Sprintf("restored-%d", i))
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolCalls, 1)
		assert.Equal(t, restoredText, msgs[0].ToolCalls[0].ResultContent)
	}
}

func TestBulkSyncLogsPeriodicProgress(t *testing.T) {
	prevInterval := syncProgressLogInterval
	prevNow := syncProgressNow
	prevOut := log.Writer()
	t.Cleanup(func() {
		syncProgressLogInterval = prevInterval
		syncProgressNow = prevNow
		log.SetOutput(prevOut)
	})

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	syncProgressLogInterval = 10 * time.Second
	syncProgressNow = func() time.Time { return now }

	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	// Full/startup sync runs with syncWriteDefault under the bulk retention pass.
	finishBulk := engine.beginBulkRetentionPass()
	results := make(chan syncJob, 3)
	for i := range 3 {
		results <- syncJob{
			agent: parser.AgentClaude,
			path:  fmt.Sprintf("/sessions/skip-%d.jsonl", i),
			skip:  true,
		}
	}
	close(results)

	stats := engine.collectAndBatchWithOptions(
		t.Context(), results, 3, 3, nil, syncWriteDefault,
		collectAndBatchOptions{observeResult: func(syncJob) {
			now = now.Add(15 * time.Second)
		}},
	)
	finishBulk()
	assert.Equal(t, 3, stats.Skipped)
	assert.Contains(t, logBuf.String(), "sync progress: 1/3 files (0 synced, 1 skipped, 0 failed)")
	assert.Contains(t, logBuf.String(), "sync progress: 2/3 files (0 synced, 2 skipped, 0 failed)")

	// Non-bulk watcher syncs must not emit periodic bulk progress lines.
	logBuf.Reset()
	single := make(chan syncJob, 1)
	single <- syncJob{agent: parser.AgentClaude, path: "/sessions/watch.jsonl", skip: true}
	close(single)
	engine.collectAndBatchWithOptions(
		t.Context(), single, 1, 1, nil, syncWriteDefault,
		collectAndBatchOptions{observeResult: func(syncJob) {
			now = now.Add(60 * time.Second)
		}},
	)
	assert.NotContains(t, logBuf.String(), "sync progress:")
}

func TestIncompleteStartupSyncPreservesCommittedBatchesOnRestart(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	require.NoError(t, os.MkdirAll(proj, 0o755))
	// The pass is canceled when its first session commits. By then the
	// workers and their result queue can hold at most maxWorkers*3 more
	// sessions, so a larger archive always leaves some unparsed.
	const sessions = maxWorkers * 6
	for i := range sessions {
		path := filepath.Join(proj, fmt.Sprintf("sess-%d.jsonl", i))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(fmt.Sprintf("2026-11-01T00:%02d:00Z", i), fmt.Sprintf("prompt %d", i)).
			AddClaudeAssistant(fmt.Sprintf("2026-11-01T00:%02d:01Z", i), strings.Repeat("answer ", 4000)).
			String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}

	database := openTestDB(t)
	// Mark a pending scoped upgrade.
	err := database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(
			t.Context(),
			`INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`,
			db.CurrentDataVersion(),
		)
		return err
	})
	require.NoError(t, err)

	// Run a first pass that commits one session per batch and cancels after the
	// first committed batch, simulating an interrupted startup pass.
	prevPending := bulkPendingRetentionBytes
	bulkPendingRetentionBytes = 1024 // force flush after each session
	t.Cleanup(func() { bulkPendingRetentionBytes = prevPending })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstEngine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(firstEngine.Close)

	abortedStats := firstEngine.SyncAll(ctx, func(p Progress) {
		if p.Phase == PhaseSyncing && p.SessionsDone >= 1 {
			cancel()
		}
	})
	assert.True(t, abortedStats.Aborted)
	assert.GreaterOrEqual(t, abortedStats.Synced, 1, "at least one batch must commit before cancellation")
	assert.Less(t, abortedStats.Synced, sessions, "cancellation must interrupt the pass before all sessions finish")

	pending, err := database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending, "aborted pass must keep scoped_upgrade_pending set")

	committedBeforeRestart := abortedStats.Synced

	// A fresh engine (simulating daemon restart) must skip the already-committed
	// sessions and sync only the remaining ones, then clear scoped_upgrade_pending.
	bulkPendingRetentionBytes = prevPending
	restartedEngine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(restartedEngine.Close)

	resumed := restartedEngine.SyncAll(t.Context(), nil)
	assert.False(t, resumed.Aborted)
	assert.Zero(t, resumed.Failed)
	assert.Equal(t, committedBeforeRestart, resumed.Skipped,
		"restarted pass must skip sessions committed before the interruption")
	assert.Equal(t, sessions-committedBeforeRestart, resumed.Synced,
		"restarted pass must sync only the remaining sessions")

	pending, err = database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending, "completed pass must clear scoped_upgrade_pending")
}
