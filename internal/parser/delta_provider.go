package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Delta keeps every conversation (root threads, agent-spawned subagents, and
// forked threads) as its own thread inside one replicated store per account
// (<data dir>/user_<id>/data.sqlite). The store is a versioned CRDT database,
// so this provider reads threads through the `delta` CLI and exposes them as a
// multi-session container: each thread is a virtual source
// ("<store>#<threadID>") of the store it lives in, matching how Zed and
// Shelley surface SQLite rows.
func newDeltaProviderFactory(def AgentDef) ProviderFactory {
	return NewMultiSessionProviderFactory(
		def,
		deltaProviderCapabilities(),
		func(cfg ProviderConfig) multiSessionContainerSourceSet {
			return NewMultiSessionContainerSourceSet(
				AgentDelta,
				cfg.Roots,
				WithContainerDiscovery(deltaDiscoverContainers),
				WithStreamingSourceDiscovery(deltaDiscoverEach),
				WithWatchRoots(deltaWatchRoots),
				WithChangedPathClassifier(deltaClassifyPath),
				WithMemberLookup(deltaFindMember),
				WithContextFingerprint(deltaFingerprintSource),
				WithContainerParseOutcome(deltaParseContainer),
				WithContextMemberParse(deltaParseMember),
				WithMemberPresence(deltaMemberPresent),
			)
		},
	)
}

// deltaStorePath returns the active account's conversation store under one
// Delta root. The current-user marker names the account directory the app is
// using; a root without it resolves only when exactly one account exists.
func deltaStorePath(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	if user := deltaCurrentUser(root); user != "" {
		store := filepath.Join(root, user, deltaStoreDBName)
		if IsRegularFile(store) {
			return store
		}
		return ""
	}
	matches, err := filepath.Glob(
		filepath.Join(root, "user_*", deltaStoreDBName),
	)
	if err != nil || len(matches) != 1 {
		return ""
	}
	if !IsRegularFile(matches[0]) {
		return ""
	}
	return matches[0]
}

// deltaCurrentUser reads the account marker that names the active account
// directory under a Delta root. Path-like or empty values are rejected.
func deltaCurrentUser(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, deltaCurrentUserFile))
	if err != nil {
		return ""
	}
	user := strings.TrimSpace(string(raw))
	if user == "" || user == "." || user == ".." ||
		strings.ContainsAny(user, `/\`) {
		return ""
	}
	return user
}

// deltaStoreUnderRoot reports whether path is the conversation store of an
// account directory directly under root.
func deltaStoreUnderRoot(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if filepath.Base(path) != deltaStoreDBName {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	account := filepath.Dir(rel)
	if account == "." || strings.ContainsRune(account, filepath.Separator) {
		return false
	}
	if user := deltaCurrentUser(root); user != "" && account != user {
		return false
	}
	return true
}

func deltaDiscoverContainers(root string) []string {
	if store := deltaStorePath(root); store != "" {
		return []string{store}
	}
	return nil
}

// deltaDiscoverEach lists every persisted thread in the root's store as one
// virtual member source. A root with no Delta store yields nothing, so a
// machine without Delta is a no-op rather than a failure.
func deltaDiscoverEach(
	ctx context.Context, root string, yield func(multiSessionMatch) error,
) error {
	store := deltaStorePath(root)
	if store == "" {
		return nil
	}
	snapshot, err := deltaSnapshot(ctx, store)
	if err != nil {
		return err
	}
	for _, rawID := range snapshot.order {
		observeStreamingDiscoveryBuffer(ctx, 1)
		match := multiSessionMatch{
			Path:      VirtualSourcePath(store, rawID),
			Container: store,
			MemberID:  rawID,
		}
		if project := snapshot.projects[rawID]; project != "" {
			match.ProjectHint = project
		}
		if err := yield(match); err != nil {
			return err
		}
	}
	return nil
}

// deltaWatchRoots watches the account store that the Delta app writes. Delta
// keeps working in a WAL database beside the store, so the journal siblings
// are watched as well, exactly as for the other SQLite container providers.
func deltaWatchRoots(roots []string) []WatchRoot {
	out := make([]WatchRoot, 0, len(roots))
	for _, root := range roots {
		store := deltaStorePath(root)
		if store == "" {
			out = append(out, WatchRoot{
				Path:         root,
				Recursive:    false,
				IncludeGlobs: []string{deltaCurrentUserFile},
				DebounceKey:  string(AgentDelta) + ":account:" + root,
			})
			continue
		}
		storeDir := filepath.Dir(store)
		out = append(out, WatchRoot{
			Path:         storeDir,
			Recursive:    false,
			IncludeGlobs: []string{deltaStoreDBName, deltaStoreDBName + "-*"},
			DebounceKey:  string(AgentDelta) + ":store:" + storeDir,
		})
	}
	return out
}

// deltaClassifyPath maps a stored or changed path to its account store and
// thread. allowMissing relaxes the regular-file check so a store delete and its
// WAL/SHM sibling events still classify for tombstones.
func deltaClassifyPath(root, path string, allowMissing bool) (multiSessionMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if store, memberID, ok := ParseVirtualSourcePathForBase(path, deltaStoreDBName); ok {
		if !IsValidSessionID(memberID) || !deltaStoreUnderRoot(root, store) {
			return multiSessionMatch{}, false
		}
		if !allowMissing && !IsRegularFile(store) {
			return multiSessionMatch{}, false
		}
		return multiSessionMatch{Path: path, Container: store, MemberID: memberID}, true
	}
	if deltaStoreUnderRoot(root, path) {
		if allowMissing || IsRegularFile(path) {
			return multiSessionMatch{Path: path, Container: path}, true
		}
		return multiSessionMatch{}, false
	}
	if allowMissing && strings.HasPrefix(filepath.Base(path), deltaStoreDBName+"-") {
		store := filepath.Join(filepath.Dir(path), deltaStoreDBName)
		if deltaStoreUnderRoot(root, store) {
			return multiSessionMatch{Path: store, Container: store}, true
		}
	}
	return multiSessionMatch{}, false
}

// deltaFindMember resolves a raw Delta thread ID to its virtual source inside
// the root's store.
func deltaFindMember(
	ctx context.Context, root, rawID string,
) (multiSessionMatch, bool) {
	if root == "" || !IsValidSessionID(rawID) {
		return multiSessionMatch{}, false
	}
	store := deltaStorePath(root)
	if store == "" {
		return multiSessionMatch{}, false
	}
	present, known := deltaMemberPresence(ctx, store, rawID)
	if !known || !present {
		return multiSessionMatch{}, false
	}
	return multiSessionMatch{
		Path:      VirtualSourcePath(store, rawID),
		Container: store,
		MemberID:  rawID,
	}, true
}

// deltaMemberPresent reports whether a stored thread still exists. When the
// CLI cannot answer, the thread counts as present so a transient failure never
// tombstones archived sessions.
func deltaMemberPresent(ctx context.Context, src multiSessionSource) bool {
	if src.MemberID == "" {
		return IsRegularFile(src.Container)
	}
	present, known := deltaMemberPresence(
		ctx, src.Container, src.MemberID,
	)
	if !known {
		return true
	}
	return present
}

// deltaFingerprintSource resolves freshness for a store or one thread in it.
// The store's own freshness is its file mtime across the WAL siblings. A thread
// has no stored update column, so its freshness is the timestamp of its last
// persisted message, read through the CLI.
func deltaFingerprintSource(
	ctx context.Context, src multiSessionSource,
) (SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	mtime := info.ModTime().UnixNano()
	if composite, err := sqliteDBCompositeMtime(
		src.Container, sqliteDBJournalSuffixes,
	); err == nil {
		mtime = composite
	}
	if src.MemberID == "" {
		return SourceFingerprint{Size: info.Size(), MTimeNS: mtime}, nil
	}
	stamp, err := deltaThreadStampFor(ctx, src.Container, src.MemberID)
	if err != nil {
		return SourceFingerprint{}, err
	}
	if stamp.absent {
		// The thread is gone from a store that is still present: return a
		// keyed-empty fingerprint so the engine reaches Parse and retires the
		// archived session instead of keeping stale content.
		return SourceFingerprint{}, nil
	}
	threadMtime := stamp.mtimeNS
	if threadMtime == 0 {
		threadMtime = mtime
	}
	return SourceFingerprint{Size: info.Size(), MTimeNS: threadMtime}, nil
}

// deltaParseMember parses one thread into a single session.
func deltaParseMember(
	ctx context.Context, src multiSessionSource, req ParseRequest,
) (*ParseResult, error) {
	if !IsValidSessionID(src.MemberID) {
		return nil, fmt.Errorf("invalid Delta session ID: %s", src.MemberID)
	}
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	// A thread Delta no longer lists has been deleted from a store that is still
	// present: report a clean no-session so the engine retires the archived row
	// instead of reading a transcript that no longer exists.
	present, known := deltaMemberPresence(ctx, src.Container, src.MemberID)
	if known && !present {
		return nil, nil
	}
	items, err := deltaWatchThread(ctx, src.MemberID)
	if err != nil {
		return nil, err
	}
	details, err := deltaThreadDetailsFor(ctx, src.Container, src.MemberID)
	if err != nil {
		return nil, err
	}
	result := deltaBuildParseResult(
		req.Machine, src.Container, info, src.MemberID, details,
		deltaConversationFromItems(items),
	)
	return &result, nil
}

// deltaParseContainer parses every thread of one store. Individual thread
// failures become per-session source errors so one unreadable thread cannot
// fail the rest of the store.
func deltaParseContainer(
	ctx context.Context, src multiSessionSource, req ParseRequest,
) (ParseOutcome, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			// The store is gone: the persistent archive keeps its sessions.
			return ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        SkipNoSession,
			}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	snapshot, err := deltaSnapshot(ctx, src.Container)
	if err != nil {
		return ParseOutcome{}, err
	}
	outcome := ParseOutcome{ResultSetComplete: true, ForceReplace: true}
	for _, rawID := range snapshot.order {
		items, err := deltaWatchThread(ctx, rawID)
		if err != nil {
			outcome.SourceErrors = append(outcome.SourceErrors, SourceError{
				SourceKey:   VirtualSourcePath(src.Container, rawID),
				DisplayPath: VirtualSourcePath(src.Container, rawID),
				SessionID:   deltaSessionID(rawID),
				Err:         err,
				Retryable:   errors.Is(err, errDeltaCLITimeout),
			})
			continue
		}
		details, err := deltaThreadDetailsFor(ctx, src.Container, rawID)
		if err != nil {
			outcome.SourceErrors = append(outcome.SourceErrors, SourceError{
				SourceKey:   VirtualSourcePath(src.Container, rawID),
				DisplayPath: VirtualSourcePath(src.Container, rawID),
				SessionID:   deltaSessionID(rawID),
				Err:         err,
				Retryable:   errors.Is(err, errDeltaCLITimeout),
			})
			continue
		}
		result := deltaBuildParseResult(
			req.Machine, src.Container, info, rawID, details,
			deltaConversationFromItems(items),
		)
		outcome.Results = append(outcome.Results, ParseResultOutcome{
			Result:      result,
			DataVersion: DataVersionCurrent,
		})
	}
	if len(outcome.Results) == 0 && len(outcome.SourceErrors) == 0 {
		// A present store with no readable thread retires every stored member of
		// it, matching the base's whole-container no-session outcome.
		return ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        SkipNoSession,
		}, nil
	}
	return outcome, nil
}

func deltaProviderCapabilities() Capabilities {
	source := multiSessionContainerSourceCapabilities(
		CapabilitySupported,
		CapabilitySupported,
	)
	source.PersistentArchive = CapabilitySupported
	return Capabilities{
		Source: source,
		Content: ContentCapabilities{
			FirstMessage:  CapabilitySupported,
			SessionName:   CapabilitySupported,
			Relationships: CapabilitySupported,
			Subagents:     CapabilitySupported,
			Thinking:      CapabilitySupported,
			ToolCalls:     CapabilitySupported,
			ToolResults:   CapabilitySupported,
			Model:         CapabilitySupported,
		},
	}
}

// deltaThreadDetails is the per-thread metadata a parse needs: the listed
// thread metadata, its lineage row, and its project attribution.
type deltaThreadDetails struct {
	meta    deltaThreadMeta
	lineage deltaLineageRow
	project string
	mtimeNS int64
}

// deltaLineageRow is one thread's place in its Delta thread tree.
type deltaLineageRow struct {
	ParentID     string
	AgentSpawned bool
}

// deltaThreadStamp is a thread's freshness watermark: the timestamp of its last
// persisted message, or absent when the store no longer holds the thread.
type deltaThreadStamp struct {
	mtimeNS int64
	absent  bool
}

// deltaContainerSnapshot is the per-store metadata cache. Its version is the
// store's composite mtime, so any write the Delta app makes to the store
// invalidates the listing and lineage it produced.
type deltaContainerSnapshot struct {
	version  int64
	threads  map[string]deltaThreadMeta
	order    []string
	projects map[string]string
	lineage  map[string]deltaLineageRow
	stamps   map[string]deltaThreadStamp
}

var deltaStoreCache = struct {
	mu         sync.Mutex
	containers map[string]*deltaContainerSnapshot
}{containers: map[string]*deltaContainerSnapshot{}}

// deltaSnapshot returns the store's cached listing, refreshing it when the
// store has changed since it was built.
func deltaSnapshot(
	ctx context.Context, store string,
) (*deltaContainerSnapshot, error) {
	deltaStoreCache.mu.Lock()
	defer deltaStoreCache.mu.Unlock()
	return deltaSnapshotLocked(ctx, store)
}

func deltaSnapshotLocked(
	ctx context.Context, store string,
) (*deltaContainerSnapshot, error) {
	version := deltaStoreVersion(store)
	if snapshot := deltaStoreCache.containers[store]; snapshot != nil &&
		snapshot.version == version {
		return snapshot, nil
	}
	threads, err := deltaListThreads(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := &deltaContainerSnapshot{
		version:  version,
		threads:  make(map[string]deltaThreadMeta, len(threads)),
		order:    make([]string, 0, len(threads)),
		projects: map[string]string{},
		lineage:  map[string]deltaLineageRow{},
		stamps:   map[string]deltaThreadStamp{},
	}
	for _, thread := range threads {
		if !IsValidSessionID(thread.ID) {
			continue
		}
		if _, seen := snapshot.threads[thread.ID]; seen {
			continue
		}
		snapshot.threads[thread.ID] = thread
		snapshot.order = append(snapshot.order, thread.ID)
	}
	if projects, err := deltaSearchRepositories(ctx); err == nil {
		snapshot.projects = projects
	}
	deltaStoreCache.containers[store] = snapshot
	return snapshot, nil
}

// deltaStoreVersion returns the store's composite mtime as the cache version.
func deltaStoreVersion(store string) int64 {
	composite, err := sqliteDBCompositeMtime(store, sqliteDBJournalSuffixes)
	if err != nil {
		return 0
	}
	return composite
}

// deltaMemberPresence reports whether a thread is currently listed. The second
// result is false when the CLI could not be asked.
func deltaMemberPresence(
	ctx context.Context, store, threadID string,
) (bool, bool) {
	snapshot, err := deltaSnapshot(ctx, store)
	if err != nil {
		return false, false
	}
	_, present := snapshot.threads[threadID]
	return present, true
}

// deltaThreadDetails collects one thread's listing metadata, lineage, and
// project attribution.
func deltaThreadDetailsFor(
	ctx context.Context, store, threadID string,
) (deltaThreadDetails, error) {
	deltaStoreCache.mu.Lock()
	defer deltaStoreCache.mu.Unlock()
	snapshot, err := deltaSnapshotLocked(ctx, store)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	lineage, err := deltaLineageLocked(ctx, snapshot, threadID)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	stamp, err := deltaThreadStampLocked(ctx, snapshot, threadID)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	return deltaThreadDetails{
		meta:    snapshot.threads[threadID],
		lineage: lineage,
		project: snapshot.projects[threadID],
		mtimeNS: stamp.mtimeNS,
	}, nil
}

// deltaLineageLocked resolves one thread's parent row, fetching the thread tree
// that contains it once per store version. Delta's tree projection lists
// descendants only, so the tree's root is recorded as its own parentless row.
func deltaLineageLocked(
	ctx context.Context, snapshot *deltaContainerSnapshot, threadID string,
) (deltaLineageRow, error) {
	if row, ok := snapshot.lineage[threadID]; ok {
		return row, nil
	}
	rootID, rows, err := deltaThreadTree(ctx, threadID)
	if err != nil {
		return deltaLineageRow{}, err
	}
	if rootID != "" {
		snapshot.lineage[rootID] = deltaLineageRow{}
	}
	for _, row := range rows {
		if !IsValidSessionID(row.ID) {
			continue
		}
		snapshot.lineage[row.ID] = deltaLineageRow{
			ParentID:     row.ParentID,
			AgentSpawned: row.AgentSpawned,
		}
	}
	return snapshot.lineage[threadID], nil
}

// deltaThreadStamp resolves one thread's freshness watermark, caching it per
// store version so a sync pass reads each thread once.
func deltaThreadStampFor(
	ctx context.Context, store, threadID string,
) (deltaThreadStamp, error) {
	deltaStoreCache.mu.Lock()
	defer deltaStoreCache.mu.Unlock()
	snapshot, err := deltaSnapshotLocked(ctx, store)
	if err != nil {
		return deltaThreadStamp{}, err
	}
	return deltaThreadStampLocked(ctx, snapshot, threadID)
}

// deltaThreadStampLocked resolves one thread's watermark against an already
// loaded store snapshot. A thread the store no longer lists has no transcript
// to read, so it reports itself absent instead of asking the CLI.
func deltaThreadStampLocked(
	ctx context.Context, snapshot *deltaContainerSnapshot, threadID string,
) (deltaThreadStamp, error) {
	if stamp, ok := snapshot.stamps[threadID]; ok {
		return stamp, nil
	}
	meta, listed := snapshot.threads[threadID]
	if !listed {
		stamp := deltaThreadStamp{absent: true}
		snapshot.stamps[threadID] = stamp
		return stamp, nil
	}
	transcript, err := deltaThreadTranscriptFull(ctx, threadID)
	if err != nil {
		return deltaThreadStamp{}, err
	}
	stamp := deltaStampFromTranscript(transcript, meta)
	snapshot.stamps[threadID] = stamp
	return stamp, nil
}

// deltaStampFromTranscript derives a thread's watermark from its message
// boundaries: the last persisted message time, falling back to the thread's
// creation time for a thread with no messages yet.
func deltaStampFromTranscript(
	transcript *deltaThreadTranscript, meta deltaThreadMeta,
) deltaThreadStamp {
	if transcript == nil {
		return deltaThreadStamp{absent: true}
	}
	mtimeNS := deltaParseThreadTime(meta.CreatedAtUTC).UnixNano()
	for i := len(transcript.Messages) - 1; i >= 0; i-- {
		if ts := deltaParseThreadTime(transcript.Messages[i].CreatedAtUTC); !ts.IsZero() {
			mtimeNS = ts.UnixNano()
			break
		}
	}
	return deltaThreadStamp{mtimeNS: mtimeNS}
}

// deltaParseThreadTime parses the timestamp layouts Delta emits: RFC 3339 for
// message boundaries and "YYYY-MM-DD HH:MM:SS UTC" for thread metadata.
func deltaParseThreadTime(ts string) time.Time {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse("2006-01-02 15:04:05 MST", ts); err == nil {
		return parsed.UTC()
	}
	return parseTimestamp(ts)
}

// deltaBuildParseResult normalizes one Delta thread into a session plus its
// messages.
func deltaBuildParseResult(
	machine, storePath string,
	info os.FileInfo,
	threadID string,
	details deltaThreadDetails,
	conversation deltaConversation,
) ParseResult {
	sessionName := details.meta.Name
	if sessionName == "" {
		sessionName = details.meta.GeneratedTitle
	}
	startedAt := conversation.StartedAt
	if startedAt.IsZero() {
		startedAt = deltaParseThreadTime(details.meta.CreatedAtUTC)
	}
	endedAt := conversation.EndedAt
	if endedAt.IsZero() {
		endedAt = startedAt
	}
	threadMtimeNS := details.mtimeNS
	if threadMtimeNS == 0 {
		threadMtimeNS = endedAt.UnixNano()
	}
	if stampTime := time.Unix(0, details.mtimeNS).UTC(); details.mtimeNS != 0 &&
		stampTime.After(endedAt) {
		// The stored transcript marks the end of the last message boundary, a
		// little after the last streamed item of that turn.
		endedAt = stampTime
	}
	firstMessage := conversation.FirstMessage
	if firstMessage == "" {
		firstMessage = truncate(details.meta.Summary, 300)
	}
	parentSessionID := ""
	if IsValidSessionID(details.lineage.ParentID) {
		parentSessionID = deltaSessionID(details.lineage.ParentID)
	}
	sess := ParsedSession{
		ID:                 deltaSessionID(threadID),
		Project:            details.project,
		Machine:            machine,
		Agent:              AgentDelta,
		ParentSessionID:    parentSessionID,
		RelationshipType:   deltaRelationshipType(details.lineage.ParentID, details.lineage.AgentSpawned),
		FirstMessage:       firstMessage,
		SessionName:        sessionName,
		SessionNamePresent: sessionName != "",
		StartedAt:          startedAt,
		EndedAt:            endedAt,
		MessageCount:       len(conversation.Messages),
		UserMessageCount:   conversation.UserMessages,
		File: FileInfo{
			Path:  VirtualSourcePath(storePath, threadID),
			Size:  info.Size(),
			Mtime: threadMtimeNS,
		},
	}
	return ParseResult{Session: sess, Messages: conversation.Messages}
}
