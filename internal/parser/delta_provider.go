package parser

import (
	"context"
	"crypto/sha256"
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
// (<data dir>/<account>/data.sqlite). The store is a versioned CRDT database,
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
				WithChangedPathTombstonesOnly(),
				WithMemberLookup(deltaFindMember),
				WithContextFingerprint(deltaFingerprintSource),
				WithContainerParseOutcome(deltaParseContainer),
				WithContextMemberParse(deltaParseMember),
				WithMemberPresence(deltaMemberPresent),
				WithBatchMemberPresence(deltaBatchMemberPresent),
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
// directory under a Delta root. Path-like, empty, and non-account values are
// rejected, matching the `user_*` account directories the store lookups accept.
func deltaCurrentUser(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, deltaCurrentUserFile))
	if err != nil {
		return ""
	}
	user := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(user, "user_") ||
		strings.ContainsAny(user, `/\`) {
		return ""
	}
	return user
}

// deltaStoreUnderRoot reports whether path is the conversation store of an
// account directory directly under root.
func deltaStoreUnderRoot(root, path string) bool {
	rel, ok := relUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[1] != deltaStoreDBName ||
		!strings.HasPrefix(parts[0], "user_") {
		return false
	}
	if user := deltaCurrentUser(root); user != "" && parts[0] != user {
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
// virtual member source. A root with no Delta store yields nothing. A root that
// does hold a store but cannot be listed through the CLI is an error: an empty
// discovery would be read as proof of absence and retire every archived Delta
// session, while an error defers the scope to a later pass.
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

// deltaWatchRoots returns no watch roots. Delta's store is written
// continuously while an agent streams, and one conversation read already costs
// a CLI call, so reacting to store writes would rescan every thread of the
// account. Delta is a persistent-polling provider instead (FileBased: false with
// no watch roots): the unwatched-dir poller reconciles it every
// unwatchedPollInterval, and that reconcile fingerprints each thread through
// the CLI.
func deltaWatchRoots(roots []string) []WatchRoot {
	return nil
}

// deltaClassifyPath maps a stored or changed path to its account store and
// thread. allowMissing relaxes the regular-file check so a store delete and its
// WAL/SHM sibling events still classify for tombstones. A store change is
// classified with WithChangedPathTombstonesOnly: it yields deleted-thread
// tombstones without fanning out every surviving thread.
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
	store := path
	if strings.HasPrefix(filepath.Base(path), deltaStoreDBName+"-") {
		// Only changed-path classification resolves a WAL/SHM sibling; strict
		// lookups accept the store itself.
		if !allowMissing {
			return multiSessionMatch{}, false
		}
		store = filepath.Join(filepath.Dir(path), deltaStoreDBName)
	}
	if !deltaStoreUnderRoot(root, store) {
		return multiSessionMatch{}, false
	}
	if !allowMissing && !IsRegularFile(store) {
		return multiSessionMatch{}, false
	}
	return multiSessionMatch{Path: store, Container: store}, true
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

// deltaBatchMemberPresent resolves membership for every stored member of one
// changed store from a single snapshot, so a tombstone pass costs one listing
// instead of one per member. The base keys its lookup by source path, which for
// a member is the virtual "<store>#<threadID>" path. Members it cannot check
// count as present, matching deltaMemberPresent.
func deltaBatchMemberPresent(
	ctx context.Context, container multiSessionSource, members []multiSessionSource,
) map[string]bool {
	present := make(map[string]bool, len(members))
	snapshot, err := deltaSnapshot(ctx, container.Container)
	if err != nil {
		for _, member := range members {
			present[member.Path] = true
		}
		return present
	}
	for _, member := range members {
		_, present[member.Path] = snapshot.threads[member.MemberID]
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
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	if src.MemberID == "" {
		mtime := info.ModTime().UnixNano()
		if composite, err := sqliteDBCompositeMtime(
			src.Container, sqliteDBJournalSuffixes,
		); err == nil {
			mtime = composite
		}
		return SourceFingerprint{Size: info.Size(), MTimeNS: mtime}, nil
	}
	details, err := deltaThreadDetailsFor(ctx, src.Container, src.MemberID)
	if err != nil {
		return SourceFingerprint{}, err
	}
	if details.absent {
		// The thread is gone from a store that is still present: return a
		// keyed-empty fingerprint so the engine reaches Parse and retires the
		// archived session instead of keeping stale content.
		return SourceFingerprint{}, nil
	}
	// The details carry the store's own freshness when the thread has no message
	// boundary of its own, and a digest over the boundaries and the metadata the
	// parse emits, so the parsed session's File.Mtime and File.Hash report the
	// same pair the engine's unchanged-skip compares.
	return SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: details.mtimeNS,
		Hash:    details.hash,
	}, nil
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
	read, err := deltaReadThread(
		ctx, src.Container, deltaDataDir(src.Container), src.MemberID,
	)
	if err != nil {
		return nil, err
	}
	if read.details.absent {
		// A thread Delta no longer lists has been deleted from a store that is
		// still present: report a clean no-session so the engine retires the
		// archived row instead of writing a session with no name, no project, and
		// no lineage.
		return nil, nil
	}
	result := deltaBuildParseResult(
		req.Machine, src.Container, info, src.MemberID, read.details,
		deltaConversationFromItems(read.items),
	)
	return &result, nil
}

// deltaParseContainer parses every thread of one store. Individual thread
// failures become per-session source errors so one unreadable thread cannot
// fail the rest of the store.
func deltaParseContainer(
	ctx context.Context, src multiSessionSource, req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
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
	dataDir := deltaDataDir(src.Container)
	outcome := ParseOutcome{ResultSetComplete: true, ForceReplace: true}
	sourceError := func(rawID string, err error) {
		path := VirtualSourcePath(src.Container, rawID)
		outcome.SourceErrors = append(outcome.SourceErrors, SourceError{
			SourceKey:   path,
			DisplayPath: path,
			SessionID:   deltaSessionID(rawID),
			Err:         err,
			Retryable:   errors.Is(err, errDeltaCLITimeout),
		})
	}
	for _, rawID := range snapshot.order {
		// A cancelled pass abandons the store instead of recording every
		// remaining thread as a failed source; the caller retries the whole scope.
		if err := ctx.Err(); err != nil {
			return ParseOutcome{}, err
		}
		read, err := deltaReadThread(ctx, src.Container, dataDir, rawID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ParseOutcome{}, ctxErr
			}
			sourceError(rawID, err)
			continue
		}
		if read.details.absent {
			// Deleted while the fan-out was running; the store version that listed
			// it is no longer current, so leave it to the next pass.
			continue
		}
		result := deltaBuildParseResult(
			req.Machine, src.Container, info, rawID, read.details,
			deltaConversationFromItems(read.items),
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
	source.PerSessionErrors = CapabilitySupported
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
		// A container fan-out stamps every session with the per-thread message
		// watermark and boundary digest its fingerprint already carries, so the
		// engine can skip rewriting unchanged sessions while still picking up a
		// turn that is streaming in place.
		Sync: ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    UnchangedResultMTimeAndHash,
		},
	}
}

// deltaThreadDetails is the per-thread metadata a parse needs: the listed
// thread metadata, its lineage row, its project attribution, the message
// watermark, and the freshness digest the fingerprint also carries. version is
// the store snapshot version those reads came from, so a caller can tell whether
// the state it replayed a transcript from is still current. absent reports a
// thread the store no longer lists.
type deltaThreadDetails struct {
	meta    deltaThreadMeta
	lineage deltaLineageRow
	project string
	mtimeNS int64
	hash    string
	version int64
	absent  bool
}

// deltaLineageRow is one thread's place in its Delta thread tree.
type deltaLineageRow struct {
	ParentID     string
	AgentSpawned bool
}

// deltaThreadStamp is a thread's freshness watermark: the timestamp of its last
// persisted message, or absent when the store no longer holds the thread. hash
// digests the message boundaries, so content that grows inside the last
// boundary still reads as fresh.
type deltaThreadStamp struct {
	mtimeNS int64
	hash    string
	absent  bool
}

// deltaContainerSnapshot is the per-store metadata cache. Its version is the
// store's composite mtime, so any write the Delta app makes to the store
// invalidates the listing and lineage it produced. threads, order, and projects
// are immutable once the snapshot is published; only lineage and stamps are
// mutated, under mu.
type deltaContainerSnapshot struct {
	store    string
	version  int64
	threads  map[string]deltaThreadMeta
	order    []string
	projects map[string]string
	// projectsCarried marks a project map taken from an earlier snapshot because
	// this build's thread search failed, so a concurrent fresh build wins.
	projectsCarried bool

	mu      sync.Mutex
	lineage map[string]deltaLineageRow
	stamps  map[string]deltaThreadStamp
}

var deltaStoreCache = struct {
	mu         sync.Mutex
	containers map[string]*deltaContainerSnapshot
}{containers: map[string]*deltaContainerSnapshot{}}

// deltaSnapshot returns the store's cached listing, refreshing it when the
// store has changed since it was built. The cache lock never covers a CLI
// call, so one slow read cannot block the provider's other lookups.
func deltaSnapshot(
	ctx context.Context, store string,
) (*deltaContainerSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	version := deltaStoreVersion(store)
	deltaStoreCache.mu.Lock()
	if snapshot := deltaStoreCache.containers[store]; snapshot != nil &&
		snapshot.version == version {
		deltaStoreCache.mu.Unlock()
		return snapshot, nil
	}
	deltaStoreCache.mu.Unlock()

	dataDir := deltaDataDir(store)
	threads, err := deltaListThreads(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	snapshot := &deltaContainerSnapshot{
		store:    store,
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
	if projects, err := deltaSearchRepositories(ctx, dataDir); err == nil {
		snapshot.projects = projects
	} else {
		// A cancelled search is not a search that found nothing: abandon the
		// snapshot so a cancelled pass cannot look like an empty store.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// A failed search must not read as "no repositories". With a warm
		// snapshot the previous attribution is carried forward; without one
		// there is nothing trustworthy to report, so the failure stands and
		// the scope is retried instead of caching an account with no projects
		// (which would also move every thread's freshness digest).
		previous := deltaCachedProjects(store)
		if previous == nil {
			return nil, fmt.Errorf(
				"delta thread search: %w", err,
			)
		}
		snapshot.projects = previous
		snapshot.projectsCarried = true
	}

	return deltaPublishSnapshot(store, snapshot), nil
}

// deltaPublishSnapshot installs a freshly built snapshot and returns the one the
// cache now holds. The cache lock is never held across a CLI call, so two builds
// of one store can overlap: the newer version wins, and for the same version the
// build that read project attribution fresh wins over one that carried the
// previous map forward. Otherwise the installed snapshot stays, which keeps its
// cached lineage and stamps alive across a duplicate build.
func deltaPublishSnapshot(
	store string, snapshot *deltaContainerSnapshot,
) *deltaContainerSnapshot {
	// The installed snapshot's version is only worth keeping while the store on
	// disk still reports it: a composite mtime that went backwards (a restored or
	// replaced store, a removed journal sibling) would otherwise pin a snapshot
	// whose version never comes back, so every read would rebuild and discard.
	// The stat runs under the cache lock so it cannot go stale against a
	// concurrent publish.
	deltaStoreCache.mu.Lock()
	defer deltaStoreCache.mu.Unlock()
	if existing := deltaStoreCache.containers[store]; existing != nil {
		diskVersion := deltaStoreVersion(store)
		if existing.version > snapshot.version && diskVersion >= existing.version {
			return existing
		}
		if existing.version == snapshot.version &&
			(!existing.projectsCarried || snapshot.projectsCarried) {
			return existing
		}
	}
	deltaStoreCache.containers[store] = snapshot
	return snapshot
}

// deltaCachedProjects returns the project attribution of the cached snapshot
// for a store, if one exists. Published project maps are never mutated.
func deltaCachedProjects(store string) map[string]string {
	deltaStoreCache.mu.Lock()
	defer deltaStoreCache.mu.Unlock()
	if snapshot := deltaStoreCache.containers[store]; snapshot != nil {
		return snapshot.projects
	}
	return nil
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

// deltaThreadDetailsFor collects one thread's listing metadata, lineage,
// project attribution, watermark, and freshness digest from a single store
// snapshot, so a store write between two reads cannot mix metadata and
// watermark versions. A thread the snapshot no longer lists reports itself
// absent rather than resolving metadata for a deleted thread.
func deltaThreadDetailsFor(
	ctx context.Context, store, threadID string,
) (deltaThreadDetails, error) {
	snapshot, err := deltaSnapshot(ctx, store)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	if _, listed := snapshot.threads[threadID]; !listed {
		return deltaThreadDetails{absent: true}, nil
	}
	lineage, err := deltaLineageFor(ctx, snapshot, threadID)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	stamp, err := deltaThreadStampCached(ctx, snapshot, threadID)
	if err != nil {
		return deltaThreadDetails{}, err
	}
	details := deltaThreadDetails{
		meta:    snapshot.threads[threadID],
		lineage: lineage,
		project: snapshot.projects[threadID],
		mtimeNS: stamp.mtimeNS,
		version: snapshot.version,
	}
	details.hash = deltaThreadDigest(details, stamp.hash)
	return details, nil
}

// deltaThreadDigest digests everything the parse emits from the store's own
// metadata: the thread's names, creation time, and summary, its project
// attribution, its lineage, and the message-boundary digest. Emitted metadata
// counts because a rename, a new generated title, a project change, or a parent
// link that moves changes the stored session without touching a message
// boundary, and the creation time is the parse's start-time fallback for a
// thread with no timestamped item.
func deltaThreadDigest(details deltaThreadDetails, boundaryHash string) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%s\n",
		details.meta.Name,
		details.meta.GeneratedTitle,
		details.meta.Summary,
		details.meta.CreatedAtUTC,
		details.project,
		details.lineage.ParentID,
		details.lineage.AgentSpawned,
		boundaryHash,
	)
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// deltaLineageFor resolves one thread's parent row, fetching the thread tree
// that contains it once per store version. Delta's tree projection lists a
// tree's descendants and names its root, so the root is recorded as its own
// parentless row. A failing tree read degrades to "no parent": losing a parent
// link is better than losing the conversation, while a timeout or a cancelled
// context stays an error so it is not mistaken for a real absence.
func deltaLineageFor(
	ctx context.Context, snapshot *deltaContainerSnapshot, threadID string,
) (deltaLineageRow, error) {
	snapshot.mu.Lock()
	if row, ok := snapshot.lineage[threadID]; ok {
		snapshot.mu.Unlock()
		return row, nil
	}
	snapshot.mu.Unlock()

	rootID, rows, err := deltaThreadTree(
		ctx, deltaDataDir(snapshot.store), threadID,
	)
	if err != nil {
		if errors.Is(err, errDeltaCLITimeout) || ctx.Err() != nil {
			return deltaLineageRow{}, err
		}
		// Report "no parent" for this store version rather than losing the
		// conversation. The degrade is cached per thread with the snapshot, so a
		// persistently failing tree read costs one call per thread per store
		// version instead of one per thread read; the next store write rebuilds
		// the snapshot and retries it. A row a concurrent successful read already
		// resolved wins over the degrade, for this caller as well.
		snapshot.mu.Lock()
		row, ok := snapshot.lineage[threadID]
		if !ok {
			snapshot.lineage[threadID] = deltaLineageRow{}
		}
		snapshot.mu.Unlock()
		return row, nil
	}
	snapshot.mu.Lock()
	defer snapshot.mu.Unlock()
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
	if _, ok := snapshot.lineage[threadID]; !ok {
		snapshot.lineage[threadID] = deltaLineageRow{}
	}
	return snapshot.lineage[threadID], nil
}

// deltaThreadRead is one thread's replayed transcript together with the details
// and store snapshot version it was read against.
type deltaThreadRead struct {
	items   []deltaWatchItem
	details deltaThreadDetails
}

// deltaThreadReadAttempts bounds how often one thread read retries while the
// store keeps moving underneath it.
const deltaThreadReadAttempts = 5

// deltaReadThread replays a thread's transcript and resolves the metadata and
// freshness digest that describe the same store state. Reading them separately
// would let a store write in between stamp replayed content with a newer
// fingerprint, which the engine would then treat as already-parsed and skip, so
// the pair is re-read while the store keeps moving. A thread the store no longer
// lists reports itself absent without replaying anything.
func deltaReadThread(
	ctx context.Context, store, dataDir, threadID string,
) (deltaThreadRead, error) {
	for attempt := 0; attempt < deltaThreadReadAttempts; attempt++ {
		details, err := deltaThreadDetailsFor(ctx, store, threadID)
		if err != nil {
			return deltaThreadRead{}, err
		}
		if details.absent {
			return deltaThreadRead{details: details}, nil
		}
		items, err := deltaWatchThread(ctx, dataDir, threadID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return deltaThreadRead{}, ctxErr
			}
			// A thread deleted between the details read and the replay makes the CLI
			// refuse to replay it. Re-check membership before reporting a failure, so
			// the deletion retires the session instead of surfacing as a source error.
			next, detailsErr := deltaThreadDetailsFor(ctx, store, threadID)
			if detailsErr == nil && next.absent {
				return deltaThreadRead{details: next}, nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return deltaThreadRead{}, ctxErr
			}
			return deltaThreadRead{}, err
		}
		if deltaStoreVersion(store) == details.version {
			return deltaThreadRead{items: items, details: details}, nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return deltaThreadRead{}, ctxErr
	}
	return deltaThreadRead{}, fmt.Errorf(
		"delta store changed while reading thread %s", threadID,
	)
}

// deltaThreadStampCached resolves one thread's watermark against a store
// snapshot. A thread the store no longer lists has no transcript to read, so it
// reports itself absent instead of asking the CLI.
func deltaThreadStampCached(
	ctx context.Context, snapshot *deltaContainerSnapshot, threadID string,
) (deltaThreadStamp, error) {
	snapshot.mu.Lock()
	if stamp, ok := snapshot.stamps[threadID]; ok {
		snapshot.mu.Unlock()
		return stamp, nil
	}
	meta, listed := snapshot.threads[threadID]
	snapshot.mu.Unlock()
	if !listed {
		return deltaThreadStamp{absent: true}, nil
	}
	transcript, err := deltaThreadTranscriptSummary(
		ctx, deltaDataDir(snapshot.store), threadID,
	)
	if err != nil {
		return deltaThreadStamp{}, err
	}
	stamp := deltaStampFromTranscript(transcript, meta)
	if stamp.mtimeNS == 0 {
		// A thread with neither a message boundary nor a creation time still
		// needs a watermark; the store's own composite mtime is the one both the
		// fingerprint and the parse result can agree on.
		stamp.mtimeNS = snapshot.version
	}
	snapshot.mu.Lock()
	snapshot.stamps[threadID] = stamp
	snapshot.mu.Unlock()
	return stamp, nil
}

// deltaStampFromTranscript derives a thread's watermark and boundary digest from
// its message boundaries: the last persisted message time, falling back to the
// thread's creation time for a thread with no messages yet. A message boundary
// is stamped when the message starts, so the digest covers the boundary offsets
// too: a turn whose content is still streaming advances them while the last
// timestamp stays put.
func deltaStampFromTranscript(
	transcript *deltaThreadTranscript, meta deltaThreadMeta,
) deltaThreadStamp {
	var mtimeNS int64
	if created := deltaParseThreadTime(meta.CreatedAtUTC); !created.IsZero() {
		mtimeNS = created.UnixNano()
	}
	for i := len(transcript.Messages) - 1; i >= 0; i-- {
		if ts := deltaParseThreadTime(transcript.Messages[i].CreatedAtUTC); !ts.IsZero() {
			mtimeNS = ts.UnixNano()
			break
		}
	}
	hash := sha256.New()
	for _, msg := range transcript.Messages {
		fmt.Fprintf(hash, "%d\x00%s\x00%s\x00%d\x00%d\n",
			msg.Number, msg.Role, msg.CreatedAtUTC, msg.StartByte, msg.EndByte,
		)
	}
	return deltaThreadStamp{
		mtimeNS: mtimeNS,
		hash:    fmt.Sprintf("%x", hash.Sum(nil)),
	}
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
	if threadMtimeNS == 0 && !endedAt.IsZero() {
		// No watermark and no store mtime: fall back to the conversation's own
		// end so the row still carries a usable file time.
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
	relationship := RelNone
	if IsValidSessionID(details.lineage.ParentID) {
		parentSessionID = deltaSessionID(details.lineage.ParentID)
		// Only a well-formed parent ID may classify the thread as a child; a
		// malformed one leaves it a root rather than claiming a parent it has not
		// got.
		relationship = deltaRelationshipType(
			details.lineage.ParentID, details.lineage.AgentSpawned,
		)
	}
	sess := ParsedSession{
		ID:                 deltaSessionID(threadID),
		Project:            details.project,
		Machine:            machine,
		Agent:              AgentDelta,
		ParentSessionID:    parentSessionID,
		RelationshipType:   relationship,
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
			Hash:  details.hash,
		},
	}
	return ParseResult{Session: sess, Messages: conversation.Messages}
}
