package sourcefile

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/mattn/go-sqlite3"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/piebald"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

type piebaldFailureIdentity struct {
	dbPath     string
	dbSize     int64
	dbMtimeNS  int64
	walSize    int64
	walMtimeNS int64
}

// PiebaldFailureMemoEntry remembers a stable parse failure of one Piebald chat.
type PiebaldFailureMemoEntry struct {
	Identity    piebaldFailureIdentity
	Err         error
	RetryNeeded bool
}

type PiebaldFailureLookup struct {
	key        string
	identity   piebaldFailureIdentity
	identityOK bool
	Err        error
	Retry      bool
}

func (fp *Processor) PreparePiebaldFailure(
	ctx context.Context, source parser.SourceRef, force bool,
) (PiebaldFailureLookup, bool) {
	if fp.Writer.ForceParse {
		return PiebaldFailureLookup{}, false // Report-only parse-diff leaves caches untouched.
	}
	key, dbPath, ok := PiebaldFailureSourcePaths(source)
	if !ok {
		return PiebaldFailureLookup{}, false
	}
	failureKey := sessionwrite.ProviderAgentSkipCacheKey(key, parser.AgentPiebald)
	_, durable := fp.Failures.Lookup(failureKey)
	fp.Writer.SkipMu.RLock()
	_, remembered := fp.PiebaldFailureMemo[key]
	fp.Writer.SkipMu.RUnlock()
	retry := durable
	if force || (durable || remembered) && fp.pathNeedsCachedSkipBypass(ctx, parser.AgentPiebald, key) {
		retry = durable || remembered
		fp.ClearPiebaldFailure(source)
		fp.Failures.Clear(failureKey)
	}
	if retry {
		// A persisted failure must reach the fingerprint check before archive
		// freshness shortcuts, including after a restart. Keep retry intent if
		// stat, fingerprinting, or a transient parse fails along the way.
		fp.Writer.SkipMu.Lock()
		if fp.PiebaldFailureMemo == nil {
			fp.PiebaldFailureMemo = make(map[string]PiebaldFailureMemoEntry)
		}
		entry := fp.PiebaldFailureMemo[key]
		entry.Err = nil
		entry.RetryNeeded = true
		fp.PiebaldFailureMemo[key] = entry
		fp.Writer.SkipMu.Unlock()
	}
	identity, err := fp.CapturePiebaldFailureIdentity(dbPath)
	if err != nil {
		fp.Writer.SkipMu.Lock()
		entry, found := fp.PiebaldFailureMemo[key]
		if found {
			entry.Err = nil
			entry.RetryNeeded = true
			fp.PiebaldFailureMemo[key] = entry
		}
		fp.Writer.SkipMu.Unlock()
		return PiebaldFailureLookup{key: key, Retry: found}, found
	}
	lookup := PiebaldFailureLookup{
		key:        key,
		identity:   identity,
		identityOK: true,
	}

	fp.Writer.SkipMu.Lock()
	entry, found := fp.PiebaldFailureMemo[key]
	if found && entry.Identity != identity {
		fp.PiebaldFailureMemo[key] = PiebaldFailureMemoEntry{
			Identity:    identity,
			RetryNeeded: true,
		}
		lookup.Retry = true
	} else if found {
		lookup.Err = entry.Err
		lookup.Retry = entry.RetryNeeded
	}
	fp.Writer.SkipMu.Unlock()
	return lookup, true
}

func (fp *Processor) CapturePiebaldFailureIdentity(
	dbPath string,
) (piebaldFailureIdentity, error) {
	stat := os.Stat
	if fp != nil && fp.Writer.Stat != nil {
		stat = fp.Writer.Stat
	}
	dbInfo, err := stat(dbPath)
	if err != nil {
		return piebaldFailureIdentity{}, err
	}
	if dbInfo == nil {
		return piebaldFailureIdentity{}, errors.New("piebald source stat returned no file info")
	}
	walInfo, err := stat(dbPath + "-wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return piebaldFailureIdentity{}, err
	}
	if walInfo == nil && err == nil {
		return piebaldFailureIdentity{}, errors.New("piebald WAL stat returned no file info")
	}
	var walSize, walMtimeNS int64
	if walInfo != nil {
		walSize = walInfo.Size()
		walMtimeNS = walInfo.ModTime().UnixNano()
	}
	return piebaldFailureIdentity{
		dbPath:     filepath.Clean(dbPath),
		dbSize:     dbInfo.Size(),
		dbMtimeNS:  dbInfo.ModTime().UnixNano(),
		walSize:    walSize,
		walMtimeNS: walMtimeNS,
	}, nil
}

func PiebaldFailureSourcePaths(
	source parser.SourceRef,
) (virtualPath, dbPath string, ok bool) {
	if source.Provider != parser.AgentPiebald {
		return "", "", false
	}
	virtualPath = ProviderDiscoveredPath(source)
	dbPath, sessionID, ok := parser.ParseVirtualSourcePathForBase(
		virtualPath, piebald.PiebaldDBFilename,
	)
	if !ok {
		return "", "", false
	}
	dbPath = filepath.Clean(dbPath)
	return parser.VirtualSourcePath(dbPath, sessionID), dbPath, true
}

func (fp *Processor) RememberPiebaldParseFailure(
	ctx context.Context,
	source parser.SourceRef,
	pre PiebaldFailureLookup,
	parseErr error,
) {
	if parseErr == nil || !pre.identityOK {
		return
	}
	key, dbPath, ok := PiebaldFailureSourcePaths(source)
	if !ok || key != pre.key {
		return
	}
	post, err := fp.CapturePiebaldFailureIdentity(dbPath)
	if err != nil {
		return
	}
	if pre.identity != post {
		fp.setPiebaldRetry(key, post)
		return
	}
	if piebaldFailureIsTransient(ctx, parseErr) {
		return
	}

	fp.Writer.SkipMu.Lock()
	if fp.PiebaldFailureMemo == nil {
		fp.PiebaldFailureMemo = make(map[string]PiebaldFailureMemoEntry)
	}
	fp.PiebaldFailureMemo[key] = PiebaldFailureMemoEntry{
		Identity: post,
		Err:      parseErr,
	}
	fp.Writer.SkipMu.Unlock()
}

func (fp *Processor) setPiebaldRetry(
	key string, identity piebaldFailureIdentity,
) {
	fp.Writer.SkipMu.Lock()
	if fp.PiebaldFailureMemo == nil {
		fp.PiebaldFailureMemo = make(map[string]PiebaldFailureMemoEntry)
	}
	fp.PiebaldFailureMemo[key] = PiebaldFailureMemoEntry{
		Identity:    identity,
		RetryNeeded: true,
	}
	fp.Writer.SkipMu.Unlock()
}

func (fp *Processor) ClearPiebaldFailure(source parser.SourceRef) {
	key, _, ok := PiebaldFailureSourcePaths(source)
	if !ok {
		return
	}
	fp.Writer.SkipMu.Lock()
	delete(fp.PiebaldFailureMemo, key)
	fp.Writer.SkipMu.Unlock()
}

func (fp *Processor) ClearPiebaldFailureMemo() {
	fp.Writer.SkipMu.Lock()
	fp.PiebaldFailureMemo = make(map[string]PiebaldFailureMemoEntry)
	fp.Writer.SkipMu.Unlock()
}

func (fp *Processor) PrunePiebaldFailures(
	roots []string, discovered map[string]struct{},
) {
	fp.Writer.SkipMu.Lock()
	defer fp.Writer.SkipMu.Unlock()
	for key := range fp.PiebaldFailureMemo {
		dbPath, _, ok := parser.ParseVirtualSourcePathForBase(
			key, piebald.PiebaldDBFilename,
		)
		if !ok || !piebaldPathWithinRoots(dbPath, roots) {
			continue
		}
		if _, found := discovered[key]; !found {
			delete(fp.PiebaldFailureMemo, key)
		}
	}
}

func PiebaldAuthoritativeRoots(
	roots []string, stat func(string) (os.FileInfo, error),
) []string {
	authoritative := make([]string, 0, len(roots))
	for _, root := range roots {
		_, err := stat(filepath.Join(root, piebald.PiebaldDBFilename))
		if err == nil || errors.Is(err, os.ErrNotExist) {
			authoritative = append(authoritative, root)
		}
	}
	return authoritative
}

func piebaldPathWithinRoots(path string, roots []string) bool {
	path = filepath.Clean(path)
	for _, root := range roots {
		if filepath.Clean(filepath.Join(root, piebald.PiebaldDBFilename)) == path {
			return true
		}
	}
	return false
}

func piebaldFailureIsTransient(ctx context.Context, err error) bool {
	if err == nil {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrPermission) || os.IsTimeout(err) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, sql.ErrNoRows) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, os.ErrNotExist) {
		return true
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return true
	}

	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		return piebaldSQLiteErrorIsTransient(sqliteErr)
	}
	if sqliteErrPtr, ok := errors.AsType[*sqlite3.Error](err); ok &&
		sqliteErrPtr != nil {
		return piebaldSQLiteErrorIsTransient(*sqliteErrPtr)
	}
	return false
}

func piebaldSQLiteErrorIsTransient(err sqlite3.Error) bool {
	switch err.Code {
	case sqlite3.ErrBusy, sqlite3.ErrLocked, sqlite3.ErrInterrupt,
		sqlite3.ErrIoErr, sqlite3.ErrFull,
		sqlite3.ErrNomem:
		return true
	default:
		return false
	}
}
