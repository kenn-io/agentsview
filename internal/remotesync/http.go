package remotesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.kenn.io/kit/spill"

	"go.kenn.io/agentsview/internal/archivedb"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// RemoteSyncLifecycle observes the preparation and atomic rebuild work for one
// remote host. Callbacks run synchronously around the operation they describe.
type RemoteSyncLifecycle struct {
	PrepareStarted  func()
	PrepareFinished func(error)
	RebuildStarted  func()
	RebuildFinished func(syncpkg.SyncStats, error)
}

type RemoteSync struct {
	Host string
	// Source fetches the remote half of the sync. Required.
	Source                  Source
	Full                    bool
	FullReason              FullImportReason
	DataDir                 string
	DB                      *archivedb.DB
	BlockedResultCategories []string
	Progress                syncpkg.ProgressFunc
	Lifecycle               *RemoteSyncLifecycle
	runPrepare              func(context.Context) (*PreparedRemote, error)
	removeArchiveSpool      func(string) error
	acquireMirrorLock       func(context.Context, string) (*MirrorLockHandle, error)
}

// forceParseRequested distinguishes an operator-requested full sync from a
// complete source scan required by an automatic data rebuild. A blank reason
// retains the historical meaning of Full for direct callers.
func (hs RemoteSync) forceParseRequested() bool {
	return hs.Full && (hs.FullReason == "" || hs.FullReason == FullImportExplicit)
}

func (hs RemoteSync) forceFullParseAfterCacheRequested() bool {
	return hs.Full && !hs.forceParseRequested()
}

// PreparedCleanupError reports an operation failure while retaining a prepared
// HTTP source whose cleanup still needs to be retried. RetryCleanup is safe to
// call more than once. Error matching traverses the original operation and
// cleanup causes through Unwrap.
type PreparedCleanupError struct {
	mu       sync.Mutex
	cause    error
	primary  error
	prepared *PreparedRemote
}

func (e *PreparedCleanupError) Error() string { return e.cause.Error() }

func (e *PreparedCleanupError) Unwrap() error { return e.cause }

// RetryCleanup retries release of the source retained by this error.
func (e *PreparedCleanupError) RetryCleanup() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.prepared == nil {
		return nil
	}
	if err := e.prepared.Close(); err != nil {
		return err
	}
	e.prepared = nil
	return nil
}

func (hs RemoteSync) Run(ctx context.Context) (stats SyncStats, err error) {
	defer func() { hs.recordOutcome(ctx, err) }()
	prepare := hs.Prepare
	if hs.runPrepare != nil {
		prepare = hs.runPrepare
	}
	prepared, prepareErr := prepare(ctx)
	if prepareErr != nil {
		prepareErr = syncLimitError(ctx, prepareErr, "remote sync ran out of time before importing sessions")
		if prepared == nil {
			return SyncStats{}, prepareErr
		}
		cleanupErr := prepared.Close()
		if cleanupErr == nil {
			return SyncStats{}, prepareErr
		}
		return SyncStats{}, &PreparedCleanupError{
			cause: errors.Join(prepareErr, cleanupErr), primary: prepareErr, prepared: prepared,
		}
	}
	defer func() {
		if cleanupErr := prepared.Close(); cleanupErr != nil {
			err = &PreparedCleanupError{
				cause: errors.Join(err, cleanupErr), primary: err, prepared: prepared,
			}
		}
	}()
	stats, err = prepared.ImportActive(ctx)
	return stats, syncLimitError(ctx, err, "remote sync ran out of time while importing sessions or waiting for another save to finish")
}

func (hs RemoteSync) recordOutcome(ctx context.Context, err error) {
	if hs.DB == nil || hs.DB.ReadOnly() || ((errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled)) && len(cleanupRetriers(err)) == 0) {
		return
	}
	summary := ""
	if err != nil {
		summary = FailureSummary(err)
	}
	// Wait for the archive independently of the sync that just ended.
	if recordErr := serialize(syncpkg.WithFreshWriteTurn(context.WithoutCancel(ctx)), func() error {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return hs.DB.RecordRemoteSyncOutcome(writeCtx, hs.Host, time.Now(), summary)
	}); recordErr != nil {
		log.Printf("remote sync status for %s: %v", hs.Host, recordErr)
	}
}

func (hs RemoteSync) importRoot(
	ctx context.Context, targets TargetSet, root string, originMetadata sessionwrite.OriginMetadataProvider,
) (SyncStats, error) {
	stats, err := Importer{
		Host:                    hs.Host,
		Full:                    hs.Full,
		RequireComplete:         true,
		completeSourceMirror:    true,
		DB:                      hs.DB,
		BlockedResultCategories: hs.BlockedResultCategories,
		Progress:                hs.Progress,
		OriginMetadata:          originMetadata,
	}.ImportExtracted(ctx, targets, root)
	stats.FullReason = hs.FullReason
	if stats.FullReason == "" {
		stats.FullReason = FullImportLegacy
	}
	if err != nil {
		return stats, err
	}
	detail := fmt.Sprintf("Synced %d sessions from %s (%d unchanged", stats.SessionsSynced, hs.Host, stats.Skipped)
	if stats.Failed > 0 {
		detail += fmt.Sprintf(", %d files skipped", stats.Failed)
		log.Printf("remote sync %s: %d files skipped", hs.Host, stats.Failed)
	}
	hs.report(syncpkg.Progress{Detail: detail + ")"})
	return stats, nil
}

func (hs RemoteSync) downloadIntoMirror(
	ctx context.Context,
	targets TargetSet,
	fetch []string,
	full bool,
	mirrorRoot string,
) error {
	return hs.downloadFilesIntoMirror(
		ctx, targets, fetch, full, mirrorRoot,
		fmt.Sprintf("%d changed files", len(fetch)),
	)
}

// downloadFilesIntoMirror is downloadIntoMirror with files naming the fetched
// files in its progress labels.
func (hs RemoteSync) downloadFilesIntoMirror(
	ctx context.Context,
	targets TargetSet,
	fetch []string,
	full bool,
	mirrorRoot string,
	files string,
) (err error) {
	request := ArchiveRequest{TargetSet: targets}
	downloadLabel := fmt.Sprintf("Downloading %s from %s", files, hs.Host)
	extractLabel := fmt.Sprintf("Extracting %s from %s", files, hs.Host)
	if full {
		downloadLabel = "Downloading session archive from " + hs.Host
		extractLabel = "Extracting session archive from " + hs.Host
	} else {
		request.DeltaFiles = fetch
		request.DeltaAppends = mirrorDeltaAppends(mirrorRoot, fetch)
	}
	downloadStarted := time.Now()
	stream, err := hs.Source.Archive(ctx, request)
	if err != nil {
		return err
	}
	archive, err := hs.downloadArchive(
		ctx, stream, downloadLabel, filepath.Dir(mirrorRoot),
	)
	if err != nil {
		return err
	}
	downloadDuration := time.Since(downloadStarted)
	defer func() {
		if cleanupErr := archive.Close(); cleanupErr != nil {
			err = retainDownloadedArchiveCleanup(
				errors.Join(err, cleanupErr), archive, "",
			)
		}
	}()
	// A file offered for append keeps its mirror copy: an appended entry
	// continues it, and a whole-file entry replaces it.
	if err := RemoveMirrorFetchFiles(
		mirrorRoot, filesWithoutAppends(fetch, request.DeltaAppends),
	); err != nil {
		return err
	}
	extractStarted := time.Now()
	var extractErr error
	if full && fetch != nil {
		selected := make(map[string]struct{}, len(fetch))
		for _, remotePath := range fetch {
			name, nameErr := safeRemotePathArchiveName(remotePath)
			if nameErr != nil {
				return nameErr
			}
			selected[filepath.ToSlash(filepath.Clean(name))] = struct{}{}
		}
		extractErr = archive.extractSelected(
			ctx, mirrorRoot, selected, hs.Progress, extractLabel,
		)
	} else if len(request.DeltaAppends) == 0 {
		extractErr = archive.extract(ctx, mirrorRoot, hs.Progress, extractLabel)
	} else {
		// Only a request that offered appends needs the extracted names. Its
		// archive holds at most the batch of files it asked for, so the set
		// stays as small as the batch. A full archive never records names.
		var extracted map[string]struct{}
		extracted, extractErr = archive.extractRecording(
			ctx, mirrorRoot, hs.Progress, extractLabel,
		)
		if extractErr == nil {
			// A file that vanished remotely after the manifest has no entry.
			// Drop its kept copy, as the up-front eviction does for the rest.
			extractErr = RemoveMirrorFetchFiles(
				mirrorRoot, omittedAppends(request.DeltaAppends, extracted),
			)
		}
	}
	hs.logArchiveTransfer(archive, downloadDuration, extractStarted)
	if extractErr != nil {
		return fmt.Errorf("extract archive into mirror: %w", extractErr)
	}
	return nil
}

// applyLargeMirrorChange applies a change too large to hold in memory, one
// batch of paths at a time. Deletions go first so remote file/directory type
// changes cannot wedge the mirror. Fetches go out as delta archive requests
// of at most mirrorBatchBytes of paths each. When every manifest file
// changed, or the remote refuses a delta request, one full archive replaces
// the fetched files instead. The journal is a full import by then, so
// extracting the whole archive leaves nothing unrecorded.
func (hs RemoteSync) applyLargeMirrorChange(
	ctx context.Context,
	targets TargetSet,
	delta MirrorDelta,
	mirrorRoot string,
) error {
	for batch, err := range pathBatches(delta.Deletions, mirrorBatchBytes) {
		if err != nil {
			return err
		}
		if err := ApplyMirrorDeletions(mirrorRoot, batch); err != nil {
			return err
		}
	}
	if delta.Fetch.Len() == 0 {
		return nil
	}
	// Changed SQLite databases are refreshed with sqlite3_rsync first. They
	// stay in delta.Fetch, which the import journal was built from, but the
	// archive requests below skip the ones it refreshed.
	refreshed, err := hs.rsyncLargeSQLiteSnapshots(ctx, targets, delta, mirrorRoot)
	if err != nil {
		return err
	}
	if delta.Fetch.Len()-len(refreshed) == 0 {
		return nil
	}
	if delta.Fetch.Len()-len(refreshed) < delta.Total {
		refused, err := hs.downloadMirrorBatches(ctx, targets, delta.Fetch, refreshed, mirrorRoot)
		if err != nil || !refused {
			return err
		}
		hs.reportProgressDetail(hs.Host +
			" refused a partial download; downloading the full session archive instead")
	}
	// The full archive omits a file that vanished after the manifest listed
	// it, so the old copies go first.
	for batch, err := range pathBatches(delta.Fetch, mirrorBatchBytes) {
		if err != nil {
			return err
		}
		if err := RemoveMirrorTypeConflicts(mirrorRoot, batch); err != nil {
			return err
		}
		if err := RemoveMirrorFetchFiles(mirrorRoot, batch); err != nil {
			return err
		}
	}
	return hs.downloadIntoMirror(ctx, targets, nil, true, mirrorRoot)
}

// downloadMirrorBatches fetches the listed files as delta archive requests,
// one batch at a time. It stops and reports refused when the remote refuses
// a delta request.
func (hs RemoteSync) downloadMirrorBatches(
	ctx context.Context,
	targets TargetSet,
	fetch *spill.List,
	skip map[string]struct{},
	mirrorRoot string,
) (refused bool, err error) {
	number, done := 0, 0
	total := fetch.Len() - len(skip)
	for batch, err := range pathBatches(fetch, mirrorBatchBytes) {
		if err != nil {
			return false, err
		}
		if len(skip) > 0 {
			kept := batch[:0:0]
			for _, path := range batch {
				if _, ok := skip[path]; !ok {
					kept = append(kept, path)
				}
			}
			if batch = kept; len(batch) == 0 {
				continue
			}
		}
		if err := RemoveMirrorTypeConflicts(mirrorRoot, batch); err != nil {
			return false, err
		}
		number++
		done += len(batch)
		files := fmt.Sprintf("%d changed files", len(batch))
		if number > 1 || done < total {
			files = fmt.Sprintf("batch %d (%d of %d changed files)", number, done, total)
		}
		err = hs.downloadFilesIntoMirror(ctx, targets, batch, false, mirrorRoot, files)
		if isRemoteRefusal(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func (hs RemoteSync) downloadAndExtract(
	ctx context.Context,
	targets TargetSet,
) (root string, err error) {
	downloadStarted := time.Now()
	stream, err := hs.Source.Archive(ctx, ArchiveRequest{TargetSet: targets})
	if err != nil {
		return "", err
	}
	downloadLabel := "Downloading session archive from " + hs.Host
	archive, err := hs.downloadArchive(ctx, stream, downloadLabel, os.TempDir())
	if err != nil {
		return "", err
	}
	downloadDuration := time.Since(downloadStarted)
	var tmpDir string
	defer func() {
		cleanupErr := archive.Close()
		if err == nil && cleanupErr == nil {
			return
		}
		var rootErr error
		if tmpDir != "" {
			rootErr = os.RemoveAll(tmpDir)
		}
		if cleanupErr != nil || rootErr != nil {
			var retainedArchive *downloadedArchive
			if cleanupErr != nil {
				retainedArchive = archive
			}
			var retainedRoot string
			if rootErr != nil {
				retainedRoot = tmpDir
			}
			err = retainDownloadedArchiveCleanup(
				errors.Join(err, cleanupErr, rootErr),
				retainedArchive, retainedRoot,
			)
		}
		root = ""
	}()
	tmpDir, err = os.MkdirTemp("", "agentsview-http-*")
	if err != nil {
		return "", fmt.Errorf("create temp dir: %w", err)
	}
	extractLabel := "Extracting session archive from " + hs.Host
	extractStarted := time.Now()
	extractErr := archive.extract(ctx, tmpDir, hs.Progress, extractLabel)
	hs.logArchiveTransfer(archive, downloadDuration, extractStarted)
	if extractErr != nil {
		return "", extractErr
	}
	return tmpDir, nil
}

// logArchiveTransfer records how one archive's download and extraction
// split their time, so slow syncs show which side to look at.
func (hs RemoteSync) logArchiveTransfer(
	archive *downloadedArchive, download time.Duration, extractStarted time.Time,
) {
	log.Printf("remote sync archive: host=%s encoding=%q wire_bytes=%d "+
		"download_duration=%s extract_duration=%s",
		hs.Host, archive.encoding, archive.bytes, download.Round(time.Millisecond),
		time.Since(extractStarted).Round(time.Millisecond))
}

func (hs RemoteSync) report(progress syncpkg.Progress) {
	if hs.Progress != nil {
		hs.Progress(progress)
	}
}

func (hs RemoteSync) reportProgressDetail(detail string) {
	hs.report(syncpkg.Progress{Detail: detail})
}

type progressReader struct {
	r      io.Reader
	done   int64
	total  int64
	report func(done, total int64)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.done += int64(n)
		r.report(r.done, r.total)
	}
	return n, err
}
