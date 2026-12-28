package parser

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const StreamingDirectoryBatchSize = 64

// StreamingDirectoryBatchSizeKey lets tests cross batch boundaries with a few files.
type StreamingDirectoryBatchSizeKey struct{}

var (
	ErrStopStreamingDiscovery    = errors.New("stop streaming discovery")
	ErrStreamingDirectoryChanged = errors.New("streaming directory changed during discovery")
)

// DiscoveryIncompleteError reports a bounded traversal that stopped before it
// could authoritatively enumerate its configured scope. Callers must retain the
// watcher reconciliation marker and retry rather than acknowledging a partial
// result.
type DiscoveryIncompleteError struct {
	Provider AgentType
	Reason   string
}

func (err DiscoveryIncompleteError) Error() string {
	if err.Provider == "" {
		return "discovery incomplete: " + err.Reason
	}
	return string(err.Provider) + " discovery incomplete: " + err.Reason
}

type discoveryIncompleteError struct {
	incomplete DiscoveryIncompleteError
	cause      error
}

func (err discoveryIncompleteError) Error() string { return err.incomplete.Error() }

func (err discoveryIncompleteError) Unwrap() []error {
	return []error{err.incomplete, err.cause}
}

func (err discoveryIncompleteError) incompleteDiscoveryCause() (DiscoveryIncompleteError, error) {
	return err.incomplete, err.cause
}

type DiscoveryYieldError struct{ Cause error }

func (err DiscoveryYieldError) Error() string { return err.Cause.Error() }
func (err DiscoveryYieldError) Unwrap() error { return err.Cause }

func IncompleteDiscoveryError(
	provider AgentType, reason string, cause error,
) error {
	if _, ok := errors.AsType[DiscoveryIncompleteError](cause); ok {
		return cause
	}
	return discoveryIncompleteError{
		incomplete: DiscoveryIncompleteError{
			Provider: provider,
			Reason:   reason + ": " + cause.Error(),
		},
		cause: cause,
	}
}

func DiscoveryYieldCause(err error) (error, bool) {
	yieldErr, hasYieldErr := errors.AsType[DiscoveryYieldError](err)
	if !hasYieldErr {
		return nil, false
	}
	return yieldErr.Cause, true
}

type DiscoveryTraversalLimits struct {
	MaxDirs  int
	MaxFiles int
	Expired  func() bool
}

type discoveryTraversalLimitsContextKey struct{}

func WithDiscoveryTraversalLimits(
	ctx context.Context, limits DiscoveryTraversalLimits,
) context.Context {
	return context.WithValue(ctx, discoveryTraversalLimitsContextKey{}, limits)
}

func DiscoveryTraversalLimitsFor(ctx context.Context) DiscoveryTraversalLimits {
	limits, _ := ctx.Value(discoveryTraversalLimitsContextKey{}).(DiscoveryTraversalLimits)
	return limits
}

type StreamingDirectoryReader func(
	context.Context, string, func(os.DirEntry) error,
) error

type StreamingDirectoryReaderContextKey struct{}

func WithStreamingDirectoryReader(
	ctx context.Context, reader StreamingDirectoryReader,
) context.Context {
	return context.WithValue(ctx, StreamingDirectoryReaderContextKey{}, reader)
}

type (
	streamingDiscoveryBufferObserverKey     struct{}
	streamingRetainedBytesObserverKey       struct{}
	sharedContainerScanObserverKey          struct{}
	reconciliationRetainedMemberObserverKey struct{}
)

// WithStreamingDiscoveryBufferObserver attaches instrumentation to direct
// provider discovery. Providers report actual bounded read/source batches at
// the allocation boundary rather than letting the sync engine infer them from
// its downstream spool page size.
func WithStreamingDiscoveryBufferObserver(
	ctx context.Context, observe func(int),
) context.Context {
	return context.WithValue(ctx, streamingDiscoveryBufferObserverKey{}, observe)
}

func ObserveStreamingDiscoveryBuffer(ctx context.Context, buffered int) {
	if buffered <= 0 {
		return
	}
	if observe, ok := ctx.Value(streamingDiscoveryBufferObserverKey{}).(func(int)); ok {
		observe(buffered)
	}
}

// WithStreamingRetainedBytesObserver records provider-owned byte buffers by
// lifetime. Providers call the observer with a positive delta when a bounded
// chunk or decoded member becomes live and the matching negative delta when it
// is released. The sync engine aggregates concurrent workers into a real peak,
// rather than treating a row count as a proxy for memory.
func WithStreamingRetainedBytesObserver(
	ctx context.Context, observe func(int64),
) context.Context {
	return context.WithValue(ctx, streamingRetainedBytesObserverKey{}, observe)
}

func ObserveStreamingRetainedBytes(ctx context.Context, delta int64) {
	if delta == 0 {
		return
	}
	if observe, ok := ctx.Value(streamingRetainedBytesObserverKey{}).(func(int64)); ok {
		observe(delta)
	}
}

// ConservativeDecodedRetainedBytes charges enough space for the encoded
// member, transient encoded copies, decoded strings/slices/maps, and fixed Go
// object overhead. It intentionally overestimates provider-owned live bytes;
// reconciliation metrics must never present payload length as actual retained
// memory when decoded builders and copies coexist with it.
func ConservativeDecodedRetainedBytes(encoded int64) int64 {
	if encoded <= 0 {
		return 0
	}
	return encoded*4 + 4*1024
}

// WithReconciliationRetainedMemberObserver observes a worker after it has
// charged one cached shared-container member and before it decodes that member.
// Tests use this operation boundary to prove concurrent aggregate retention;
// production callers normally leave it unset.
func WithReconciliationRetainedMemberObserver(
	ctx context.Context, observe func(AgentType, int64),
) context.Context {
	return context.WithValue(ctx, reconciliationRetainedMemberObserverKey{}, observe)
}

func ObserveReconciliationRetainedMember(
	ctx context.Context, provider AgentType, retained int64,
) {
	if observe, ok := ctx.Value(reconciliationRetainedMemberObserverKey{}).(func(AgentType, int64)); ok {
		observe(provider, retained)
	}
}

func StreamingRegularFileCandidate(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, lstatErr := os.Lstat(path); lstatErr == nil {
			return false, err
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return false, lstatErr
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func StreamingDirOrSymlinkCandidate(
	entry os.DirEntry, parentDir string,
) (bool, error) {
	if entry.IsDir() {
		return true, nil
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false, nil
	}
	info, err := os.Stat(filepath.Join(parentDir, entry.Name()))
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// StreamingDirCandidateOrIncomplete resolves whether entry is a directory or
// a followed directory symlink during streaming discovery. A followed symlink
// whose target cannot be resolved (dangling link, unreadable parent) surfaces
// DiscoveryIncompleteError instead of reading as absent: reconciliation
// treats a clean streaming discovery as authoritative and would tombstone
// every session beneath the symlink.
func StreamingDirCandidateOrIncomplete(
	provider AgentType, what string, entry os.DirEntry, parentDir string,
) (bool, error) {
	ok, err := StreamingDirOrSymlinkCandidate(entry, parentDir)
	if err != nil {
		return false, IncompleteDiscoveryError(
			provider,
			"resolve "+what+" "+filepath.Join(parentDir, entry.Name()),
			err,
		)
	}
	return ok, nil
}

// WithSharedContainerScanObserver counts physical shared-container traversals.
// Tests use it to distinguish one discovery scan from per-member rescans.
func WithSharedContainerScanObserver(
	ctx context.Context, observe func(),
) context.Context {
	return context.WithValue(ctx, sharedContainerScanObserverKey{}, observe)
}

func ObserveSharedContainerScan(ctx context.Context) {
	if observe, ok := ctx.Value(sharedContainerScanObserverKey{}).(func()); ok {
		observe()
	}
}

// StreamDirectoryEntries reads a directory in fixed-size batches. os.ReadDir
// and filepath.WalkDir retain every entry in one directory so a single flat
// archive can defeat an otherwise streaming provider walker.
func StreamDirectoryEntries(
	ctx context.Context, dir string, yield func(os.DirEntry) error,
) error {
	if reader, ok := ctx.Value(StreamingDirectoryReaderContextKey{}).(StreamingDirectoryReader); ok {
		return reader(ctx, dir, yield)
	}
	return StreamDirectoryEntriesDirect(ctx, dir, yield)
}

func StreamDirectoryEntriesDirect(
	ctx context.Context, dir string, yield func(os.DirEntry) error,
) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	file, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// Root.Open on Windows establishes the directory file with delete sharing,
	// while OpenRoot's traversal handle itself does not. Once the directory
	// file is open, retaining the root handle adds no confinement and would
	// prevent a paused bounded audit from allowing that directory to be renamed.
	if err := root.Close(); err != nil {
		_ = file.Close()
		return err
	}
	defer file.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchSize := StreamingDirectoryBatchSize
		if size, ok := ctx.Value(StreamingDirectoryBatchSizeKey{}).(int); ok {
			batchSize = size
		}
		entries, readErr := file.ReadDir(batchSize)
		ObserveStreamingDiscoveryBuffer(ctx, len(entries))
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := yield(entry); err != nil {
				return err
			}
		}
		switch {
		case readErr == nil:
			continue
		case errors.Is(readErr, io.EOF):
			return nil
		default:
			return readErr
		}
	}
}

type rawCaptureTraversalKey struct{}

func RawCaptureTraversal(ctx context.Context) bool {
	active, _ := ctx.Value(rawCaptureTraversalKey{}).(bool)
	return active
}

func WithRawCaptureStreamingTraversal(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, rawCaptureTraversalKey{}, true)
	reader := StreamingDirectoryReader(StreamDirectoryEntriesDirect)
	if configured, ok := ctx.Value(
		StreamingDirectoryReaderContextKey{},
	).(StreamingDirectoryReader); ok {
		reader = configured
	}
	return WithStreamingDirectoryReader(ctx, func(
		readerCtx context.Context,
		dir string,
		yield func(os.DirEntry) error,
	) error {
		openedInfo, err := os.Stat(dir)
		if err != nil {
			return err
		}
		// Windows resolves Stat identity lazily from the path. Prime it before
		// traversal so a replacement cannot make openedInfo adopt the new ID.
		_ = os.SameFile(openedInfo, openedInfo)
		err = reader(readerCtx, dir, func(entry os.DirEntry) error {
			if err := ReportRawCaptureDiscoveryProgress(readerCtx); err != nil {
				return err
			}
			return yield(entry)
		})
		if err != nil {
			return err
		}
		currentInfo, err := os.Stat(dir)
		if err != nil {
			return errors.Join(ErrStreamingDirectoryChanged, err)
		}
		if !os.SameFile(openedInfo, currentInfo) {
			return ErrStreamingDirectoryChanged
		}
		return nil
	})
}

// StreamDirectoryTree walks a directory without filepath.WalkDir's
// whole-directory name sort. Only one fixed-size ReadDir batch per active
// directory and the directory-depth recursion stack are retained.
func StreamDirectoryTree(
	ctx context.Context,
	root string,
	yield func(path string, entry os.DirEntry) error,
) error {
	err := StreamDirectoryTreeRecursive(ctx, root, yield)
	if cause, ok := DiscoveryYieldCause(err); ok {
		return cause
	}
	return err
}

func StreamDirectoryTreeRecursive(
	ctx context.Context,
	root string,
	yield func(path string, entry os.DirEntry) error,
) error {
	var incomplete error
	err := StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		path := filepath.Join(root, entry.Name())
		if entry.IsDir() {
			err := StreamDirectoryTreeRecursive(ctx, path, yield)
			if err == nil {
				return nil
			}
			if _, ok := DiscoveryYieldCause(err); ok || ctx.Err() != nil {
				return err
			}
			incomplete = errors.Join(incomplete, err)
			return nil
		}
		if err := yield(path, entry); err != nil {
			return DiscoveryYieldError{Cause: err}
		}
		return nil
	})
	if err != nil {
		if _, ok := DiscoveryYieldCause(err); ok || ctx.Err() != nil {
			return err
		}
		incomplete = errors.Join(incomplete, IncompleteDiscoveryError(
			"", "read directory "+root, err,
		))
	}
	return incomplete
}

// StreamingDiscoverer incrementally yields source references without retaining
// the provider's full discovery result in memory. Implementations must walk
// their source directly; calling Discover from DiscoverEach defeats the
// capability's bounded-memory contract.
type StreamingDiscoverer interface {
	DiscoverEach(context.Context, func(SourceRef) error) error
}

// ScopedStreamingDiscoverer limits filesystem discovery to provider-issued proofs while preserving configured source identities.
type ScopedStreamingDiscoverer interface {
	DiscoverScopesEach(context.Context, []ReconciliationScope, func(SourceRef) error) error
}

func CollectDiscoveredSources(
	ctx context.Context,
	discover func(context.Context, func(SourceRef) error) error,
) ([]SourceRef, error) {
	var sources []SourceRef
	seen := make(map[string]struct{})
	err := discover(ctx, func(source SourceRef) error {
		AddJSONLSource(source, &sources, seen)
		return nil
	})
	if err != nil {
		return nil, err
	}
	SortJSONLSources(sources)
	return sources, nil
}
