package sync

import (
	"context"
	"os"
	"runtime/debug"
	gosync "sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"golang.org/x/sync/semaphore"
)

const (
	defaultParseRetentionBytes = int64(64 << 20)
	// Keep all eight workers available for roughly 6 MiB sources under the
	// four-times-source-size estimate. Active parses and pending writes have
	// nominal budgets totaling 384 MiB. An indivisible oversized or unknown
	// source may exceed the pending budget before its standalone batch is
	// written; these estimates are not a hard heap limit.
	defaultBulkParseRetentionBytes   = int64(256 << 20)
	defaultBulkPendingRetentionBytes = int64(128 << 20)
	parseRetentionFixedBytes         = int64(64 << 10)
	parseRetentionMultiplier         = int64(4)
	parsedPayloadRetentionMultiplier = int64(2)
	defaultBulkWriteBatchBytesLimit  = defaultBulkPendingRetentionBytes / parsedPayloadRetentionMultiplier
	parseRetentionScavengeThreshold  = int64(16 << 20)
	// Bound pending daemon writes by source bytes as well as session count.
	parseBatchBytesLimit = defaultParseRetentionBytes
)

// bulkPendingRetentionBytes is the pending-result budget each new bulk budget
// receives. It is a variable only so benchmarks can compare budgets over the
// same fixture; rebuild contributor engines construct their own budgets, so a
// per-engine field would not reach them.
var bulkPendingRetentionBytes = defaultBulkPendingRetentionBytes

type parseRetentionBudget struct {
	capacity             int64
	pendingCapacity      int64
	weighted             *semaphore.Weighted
	pressure             chan struct{}
	waiters              atomic.Int64
	scavengeEveryAcquire bool
	scavengePending      atomic.Bool
	scavenge             func()
	acquired             atomic.Int64 // total successful acquisitions, for tests
}

func newParseRetentionBudget(capacity int64) *parseRetentionBudget {
	if capacity <= 0 {
		capacity = defaultParseRetentionBytes
	}
	return &parseRetentionBudget{
		capacity: capacity,
		weighted: semaphore.NewWeighted(capacity),
		pressure: make(chan struct{}, 1),
		scavenge: debug.FreeOSMemory,
	}
}

// newBulkParseRetentionBudget returns the byte-weighted budget archive-scale
// passes use (full sync, resync rebuild, remote import processing). Active and
// queued parses use the weighted semaphore while completed results transfer to
// a separately bounded collector batch. It keeps the bulk pass's end-of-pass
// scavenge even when every admitted source is smaller than the default
// budget's large-source threshold.
func newBulkParseRetentionBudget(capacity int64) *parseRetentionBudget {
	budget := newParseRetentionBudget(capacity)
	budget.pendingCapacity = bulkPendingRetentionBytes
	budget.scavengeEveryAcquire = true
	return budget
}

func (budget *parseRetentionBudget) acquire(
	ctx context.Context, sourceBytes int64,
) (*parseRetentionLease, error) {
	weight := budget.weight(sourceBytes)
	retainedBytes := budget.retainedBytes(sourceBytes)
	if budget.weighted.TryAcquire(weight) {
		budget.noteKnownLargeSource(sourceBytes)
		budget.acquired.Add(1)
		return &parseRetentionLease{
			budget: budget, weight: weight, retainedBytes: retainedBytes,
		}, nil
	}
	budget.waiters.Add(1)
	defer budget.waiters.Add(-1)
	select {
	case budget.pressure <- struct{}{}:
	default:
	}
	if err := budget.weighted.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	budget.noteKnownLargeSource(sourceBytes)
	budget.acquired.Add(1)
	return &parseRetentionLease{
		budget: budget, weight: weight, retainedBytes: retainedBytes,
	}, nil
}

// tryAcquire reserves sourceBytes only when capacity is free right now. It
// never waits, so a caller already holding a lease cannot deadlock against
// other holders doing the same.
func (budget *parseRetentionBudget) tryAcquire(
	sourceBytes int64,
) *parseRetentionLease {
	weight := budget.weight(sourceBytes)
	if !budget.weighted.TryAcquire(weight) {
		return nil
	}
	budget.noteKnownLargeSource(sourceBytes)
	budget.acquired.Add(1)
	return &parseRetentionLease{
		budget: budget, weight: weight,
		retainedBytes: budget.retainedBytes(sourceBytes),
	}
}

func (budget *parseRetentionBudget) noteKnownLargeSource(sourceBytes int64) {
	if budget.scavengeEveryAcquire || sourceBytes >= parseRetentionScavengeThreshold {
		budget.scavengePending.Store(true)
	}
}

func (budget *parseRetentionBudget) scavengeIfNeeded() {
	if budget == nil || !budget.scavengePending.Swap(false) || budget.scavenge == nil {
		return
	}
	budget.scavenge()
}

func (budget *parseRetentionBudget) pressureSignal() <-chan struct{} {
	if budget == nil {
		return nil
	}
	return budget.pressure
}

func (budget *parseRetentionBudget) underPressure() bool {
	return budget != nil && budget.waiters.Load() > 0
}

func (budget *parseRetentionBudget) weight(sourceBytes int64) int64 {
	return min(budget.retainedBytes(sourceBytes), budget.capacity)
}

func (budget *parseRetentionBudget) retainedBytes(sourceBytes int64) int64 {
	limit := max(budget.capacity, budget.pendingCapacity)
	if sourceBytes <= 0 {
		return limit
	}
	if sourceBytes >= (limit-parseRetentionFixedBytes)/parseRetentionMultiplier {
		return limit
	}
	return parseRetentionFixedBytes + sourceBytes*parseRetentionMultiplier
}

func (budget *parseRetentionBudget) payloadRetainedBytes(payloadBytes int64) int64 {
	if payloadBytes <= 0 {
		return 0
	}
	limit := max(budget.capacity, budget.pendingCapacity)
	if payloadBytes >= (limit-parseRetentionFixedBytes)/parsedPayloadRetentionMultiplier {
		return limit
	}
	return parseRetentionFixedBytes + payloadBytes*parsedPayloadRetentionMultiplier
}

func (budget *parseRetentionBudget) writeBatchBytesLimit() int64 {
	if budget != nil && budget.pendingCapacity > 0 {
		return max(budget.pendingCapacity/parsedPayloadRetentionMultiplier, 1)
	}
	return defaultBulkWriteBatchBytesLimit
}

func parseResultPayloadBytes(pr parser.ParseResult) int64 {
	var total int64
	for i := range pr.Messages {
		m := &pr.Messages[i]
		total += int64(len(m.Content) + len(m.ThinkingText) + len(m.TokenUsage))
		if m.DialogueText != nil {
			total += int64(len(*m.DialogueText))
		}
		for j := range m.ToolCalls {
			tc := &m.ToolCalls[j]
			total += int64(len(tc.InputJSON) + len(tc.Rendering))
			for k := range tc.ResultEvents {
				total += int64(len(tc.ResultEvents[k].Content))
			}
		}
		for j := range m.ToolResults {
			total += int64(len(m.ToolResults[j].ContentRaw) + len(m.ToolResults[j].ContentText))
		}
	}
	return total
}

func parsedResultsPayloadBytes(results []parser.ParseResult) int64 {
	var total int64
	for i := range results {
		total += parseResultPayloadBytes(results[i])
	}
	return total
}

func preparedSessionPayloadBytes(msgs []db.Message) int64 {
	var total int64
	for i := range msgs {
		m := &msgs[i]
		total += int64(len(m.Content) + len(m.ThinkingText) + len(m.TokenUsage))
		if m.DialogueText != nil {
			total += int64(len(*m.DialogueText))
		}
		for j := range m.ToolCalls {
			tc := &m.ToolCalls[j]
			total += int64(len(tc.InputJSON) + len(tc.ResultContent))
			for k := range tc.ResultEvents {
				total += int64(len(tc.ResultEvents[k].Content))
			}
		}
	}
	return total
}

type parseRetentionLease struct {
	budget *parseRetentionBudget
	weight int64
	// retainedBytes estimates the parsed payload transferred to an archive-scale
	// collector. It may exceed weight because an oversized source acquires the
	// active parse budget exclusively but must still count at full cost against
	// the collector's separate pending-data bound.
	retainedBytes int64
	once          gosync.Once
}

func (lease *parseRetentionLease) Release() {
	if lease == nil || lease.budget == nil || lease.weight <= 0 {
		return
	}
	lease.once.Do(func() {
		lease.budget.weighted.Release(lease.weight)
	})
}

// absorb moves extra's reservation into lease, so one Release frees both.
func (lease *parseRetentionLease) absorb(extra *parseRetentionLease) {
	lease.weight += extra.weight
	lease.retainedBytes += extra.retainedBytes
	extra.once.Do(func() {})
}

func releaseParseRetentionLeases(leases []*parseRetentionLease) {
	for _, lease := range leases {
		lease.Release()
	}
}

// parseRetentionSourceBytes estimates the bytes one discovered source
// contributes to a parse. A shared SQLite container fans into one virtual
// source per session row and every member stats back to the same container
// file, so the raw size would charge each member for rows only its siblings
// hold. Members partition the container, so the container size divided by the
// sessions this pass discovered in it sums back to the container across the
// whole membership. An unknown or partial count returns a larger share and
// therefore admits fewer parses, never more.
func (e *Engine) parseRetentionSourceBytes(file parser.DiscoveredFile) int64 {
	if file.SourceSize > 0 {
		return file.SourceSize
	}
	path := file.Path
	if file.ProviderSource != nil {
		if providerPath := providerDiscoveredPath(*file.ProviderSource); providerPath != "" {
			path = providerPath
		}
	}
	info, err := os.Stat(validatedProviderSourceStatPath(path))
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	// Membership follows the same resolved path as the stat: a virtual member
	// promoted to its storage JSON shadow stats the shadow, so dividing that
	// size by the container's membership would undercharge the parse.
	resolved := parser.DiscoveredFile{Agent: file.Agent, Path: path}
	if members := e.sqliteContainerDiscoveredMembers(resolved); members > 1 {
		// Sole-member containers keep the raw size so a zero-byte container
		// still reports zero, which retainedBytes reads as an unknown source.
		// Above one member the share floors at a byte instead, because a
		// non-positive estimate would charge the whole budget: the fault this
		// fixes.
		return max(info.Size()/int64(members), 1)
	}
	return info.Size()
}
