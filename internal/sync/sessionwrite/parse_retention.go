package sessionwrite

import (
	"context"
	gosync "sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"golang.org/x/sync/semaphore"
)

const (
	DefaultParseRetentionBytes = int64(64 << 20)
	// Keep all eight workers available for roughly 6 MiB sources under the
	// four-times-source-size estimate. Active parses and pending writes have
	// nominal budgets totaling 384 MiB. An indivisible oversized or unknown
	// source may exceed the pending budget before its standalone batch is
	// written; these estimates are not a hard heap limit.
	DefaultBulkParseRetentionBytes   = int64(256 << 20)
	defaultBulkPendingRetentionBytes = int64(128 << 20)
	ParseRetentionFixedBytes         = int64(64 << 10)
	ParseRetentionMultiplier         = int64(4)
	parsedPayloadRetentionMultiplier = int64(2)
	defaultBulkWriteBatchBytesLimit  = defaultBulkPendingRetentionBytes / parsedPayloadRetentionMultiplier
	ParseRetentionScavengeThreshold  = int64(16 << 20)
	// Bound pending daemon writes by source bytes as well as session count.
	ParseBatchBytesLimit = DefaultParseRetentionBytes
)

// BulkPendingRetentionBytes is the pending-result budget each new bulk budget
// receives. It is a variable only so benchmarks can compare budgets over the
// same fixture; rebuild contributor engines construct their own budgets, so a
// per-engine field would not reach them.
var BulkPendingRetentionBytes = defaultBulkPendingRetentionBytes

// ParseRetentionBudget bounds the memory held by parsed sessions that are not
// written yet.
type ParseRetentionBudget struct {
	Capacity             int64
	PendingCapacity      int64
	Weighted             *semaphore.Weighted
	pressure             chan struct{}
	waiters              atomic.Int64
	scavengeEveryAcquire bool
	ScavengePending      atomic.Bool
	Scavenge             func()
	Acquired             atomic.Int64 // total successful acquisitions, for tests
}

func NewParseRetentionBudget(capacity int64) *ParseRetentionBudget {
	if capacity <= 0 {
		capacity = DefaultParseRetentionBytes
	}
	return &ParseRetentionBudget{
		Capacity: capacity,
		Weighted: semaphore.NewWeighted(capacity),
		pressure: make(chan struct{}, 1),
		Scavenge: func() { ReleaseMemory() },
	}
}

// NewBulkParseRetentionBudget returns the byte-weighted budget archive-scale
// passes use (full sync, resync rebuild, remote import processing). Active and
// queued parses use the weighted semaphore while completed results transfer to
// a separately bounded collector batch. It keeps the bulk pass's end-of-pass
// scavenge even when every admitted source is smaller than the default
// budget's large-source threshold.
func NewBulkParseRetentionBudget(capacity int64) *ParseRetentionBudget {
	budget := NewParseRetentionBudget(capacity)
	budget.PendingCapacity = BulkPendingRetentionBytes
	budget.scavengeEveryAcquire = true
	return budget
}

func (budget *ParseRetentionBudget) Acquire(
	ctx context.Context, sourceBytes int64,
) (*ParseRetentionLease, error) {
	weight := budget.Weight(sourceBytes)
	retainedBytes := budget.RetainedBytes(sourceBytes)
	if budget.Weighted.TryAcquire(weight) {
		budget.noteKnownLargeSource(sourceBytes)
		budget.Acquired.Add(1)
		return &ParseRetentionLease{
			Budget: budget, Weight: weight, RetainedBytes: retainedBytes,
		}, nil
	}
	budget.waiters.Add(1)
	defer budget.waiters.Add(-1)
	select {
	case budget.pressure <- struct{}{}:
	default:
	}
	if err := budget.Weighted.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	budget.noteKnownLargeSource(sourceBytes)
	budget.Acquired.Add(1)
	return &ParseRetentionLease{
		Budget: budget, Weight: weight, RetainedBytes: retainedBytes,
	}, nil
}

// TryAcquire reserves sourceBytes only when capacity is free right now. It
// never waits, so a caller already holding a lease cannot deadlock against
// other holders doing the same.
func (budget *ParseRetentionBudget) TryAcquire(
	sourceBytes int64,
) *ParseRetentionLease {
	weight := budget.Weight(sourceBytes)
	if !budget.Weighted.TryAcquire(weight) {
		return nil
	}
	budget.noteKnownLargeSource(sourceBytes)
	budget.Acquired.Add(1)
	return &ParseRetentionLease{
		Budget: budget, Weight: weight,
		RetainedBytes: budget.RetainedBytes(sourceBytes),
	}
}

func (budget *ParseRetentionBudget) noteKnownLargeSource(sourceBytes int64) {
	if budget.scavengeEveryAcquire || sourceBytes >= ParseRetentionScavengeThreshold {
		budget.ScavengePending.Store(true)
	}
}

func (budget *ParseRetentionBudget) ScavengeIfNeeded() {
	if budget == nil || !budget.ScavengePending.Swap(false) || budget.Scavenge == nil {
		return
	}
	budget.Scavenge()
}

func (budget *ParseRetentionBudget) PressureSignal() <-chan struct{} {
	if budget == nil {
		return nil
	}
	return budget.pressure
}

func (budget *ParseRetentionBudget) UnderPressure() bool {
	return budget != nil && budget.waiters.Load() > 0
}

func (budget *ParseRetentionBudget) Weight(sourceBytes int64) int64 {
	return min(budget.RetainedBytes(sourceBytes), budget.Capacity)
}

func (budget *ParseRetentionBudget) RetainedBytes(sourceBytes int64) int64 {
	limit := max(budget.Capacity, budget.PendingCapacity)
	if sourceBytes <= 0 {
		return limit
	}
	if sourceBytes >= (limit-ParseRetentionFixedBytes)/ParseRetentionMultiplier {
		return limit
	}
	return ParseRetentionFixedBytes + sourceBytes*ParseRetentionMultiplier
}

func (budget *ParseRetentionBudget) PayloadRetainedBytes(payloadBytes int64) int64 {
	if payloadBytes <= 0 {
		return 0
	}
	limit := max(budget.Capacity, budget.PendingCapacity)
	if payloadBytes >= (limit-ParseRetentionFixedBytes)/parsedPayloadRetentionMultiplier {
		return limit
	}
	return ParseRetentionFixedBytes + payloadBytes*parsedPayloadRetentionMultiplier
}

func (budget *ParseRetentionBudget) writeBatchBytesLimit() int64 {
	if budget != nil && budget.PendingCapacity > 0 {
		return max(budget.PendingCapacity/parsedPayloadRetentionMultiplier, 1)
	}
	return defaultBulkWriteBatchBytesLimit
}

func ParseResultPayloadBytes(pr parser.ParseResult) int64 {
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

func ParsedResultsPayloadBytes(results []parser.ParseResult) int64 {
	var total int64
	for i := range results {
		total += ParseResultPayloadBytes(results[i])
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

// ParseRetentionLease is one source's share of a ParseRetentionBudget.
type ParseRetentionLease struct {
	Budget *ParseRetentionBudget
	Weight int64
	// retainedBytes estimates the parsed payload transferred to an archive-scale
	// collector. It may exceed weight because an oversized source acquires the
	// active parse budget exclusively but must still count at full cost against
	// the collector's separate pending-data bound.
	RetainedBytes int64
	once          gosync.Once
}

func (lease *ParseRetentionLease) Release() {
	if lease == nil || lease.Budget == nil || lease.Weight <= 0 {
		return
	}
	lease.once.Do(func() {
		lease.Budget.Weighted.Release(lease.Weight)
	})
}

// Absorb moves extra's reservation into lease, so one Release frees both.
func (lease *ParseRetentionLease) Absorb(extra *ParseRetentionLease) {
	lease.Weight += extra.Weight
	lease.RetainedBytes += extra.RetainedBytes
	extra.once.Do(func() {})
}

func ReleaseParseRetentionLeases(leases []*ParseRetentionLease) {
	for _, lease := range leases {
		lease.Release()
	}
}

func (w *Writer) RetentionBudget() *ParseRetentionBudget {
	if active := w.ActiveRetention.Load(); active != nil {
		return active
	}
	w.parseRetentionOnce.Do(func() {
		if w.ParseRetentionBudget == nil {
			w.ParseRetentionBudget = NewParseRetentionBudget(DefaultParseRetentionBytes)
		}
	})
	return w.ParseRetentionBudget
}
