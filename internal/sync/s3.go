package sync

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

var findCodexS3ParentSessionObjects = parser.FindCodexS3ParentSessionObjects

func s3SessionIDPrefix(machine string) string {
	if machine == "" {
		return ""
	}
	return machine + "~"
}

func applyIDPrefixToID(prefix, id string) string {
	if prefix == "" || id == "" || strings.HasPrefix(id, prefix) {
		return id
	}
	return prefix + id
}

func applyIDPrefixToIDs(prefix string, ids []string) []string {
	if prefix == "" || len(ids) == 0 {
		return ids
	}
	prefixed := make([]string, len(ids))
	for i, id := range ids {
		prefixed[i] = applyIDPrefixToID(prefix, id)
	}
	return prefixed
}

func applyIDPrefixToParsedResult(
	prefix string, result *parser.ParseResult,
) {
	if prefix == "" {
		return
	}
	result.Session.ID = applyIDPrefixToID(prefix, result.Session.ID)
	result.Session.ParentSessionID = applyIDPrefixToID(
		prefix, result.Session.ParentSessionID,
	)
	result.Session.SourceSessionID = applyIDPrefixToID(
		prefix, result.Session.SourceSessionID,
	)
	result.Session.ForkedFromSessionID = applyIDPrefixToID(
		prefix, result.Session.ForkedFromSessionID,
	)
	result.Session.LaunchedRuns = applyIDPrefixToIDs(prefix, result.Session.LaunchedRuns)
	for i := range result.Messages {
		for j := range result.Messages[i].ToolCalls {
			call := &result.Messages[i].ToolCalls[j]
			call.SubagentSessionID = applyIDPrefixToID(
				prefix, call.SubagentSessionID,
			)
			for k := range call.ResultEvents {
				event := &call.ResultEvents[k]
				event.SubagentSessionID = applyIDPrefixToID(
					prefix, event.SubagentSessionID,
				)
			}
		}
	}
}

func safeS3TempRelPath(
	file parser.DiscoveredFile, p parser.S3Provider,
) (string, error) {
	return p.S3TempRelPath(file.Path)
}

func hydrateS3CodexSessionIndex(sessionPath, sessionURI string) (string, error) {
	indexURI, ok := parser.CodexS3SessionIndexURI(sessionURI)
	if !ok {
		return "", nil
	}
	local := localCodexSessionIndexPath(sessionPath)
	if local == "" {
		return "", nil
	}
	rc, err := fetchS3Object(indexURI)
	if err != nil {
		if isMissingS3Object(err) {
			return "", nil
		}
		return "", err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return "", err
	}
	f, err := os.Create(local)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		_ = os.Remove(local)
		if isMissingS3Object(err) {
			return "", nil
		}
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return local, nil
}

func localCodexSessionIndexPath(sessionPath string) string {
	dir := filepath.Dir(sessionPath)
	for dir != "" {
		base := filepath.Base(dir)
		if base == "sessions" || base == "archived_sessions" {
			return filepath.Join(
				filepath.Dir(dir), parser.CodexSessionIndexFilename,
			)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// hydrateS3CodexParent downloads every rollout of a fork's replay parent (the
// thread's own rollout and its revert pages) next to the child, so the parser
// can recognize replayed turns. A partial set would end the replay early, so
// any failed download removes the files already written and leaves the parent
// unresolved. When ctx carries a pass-scoped parent cache, children of the same
// parent reuse one download. Older ancestors follow until one holds the fork's
// usage base, as the parser's walk does; a failed ancestor stops there and
// keeps what was written, so the parser reports its retry.
func hydrateS3CodexParent(
	ctx context.Context,
	tempDir, childPath, configuredRoot, childURI string,
	p parser.S3Provider,
) bool {
	parentID, resolutionNeeded := parser.CodexReplayParentID(childPath)
	if !resolutionNeeded {
		return false
	}
	cache := s3CodexParentCacheFor(ctx)
	usageBase := parser.CodexForkUsageBase(ctx, childPath)
	seen := map[string]bool{}
	hydrated := false
	for thread := parentID; thread != "" && !seen[thread]; {
		seen[thread] = true
		var written []string
		for _, parent := range findCodexS3ParentSessionObjects(
			configuredRoot, childURI, thread,
		) {
			if parent.URI == childURI {
				continue
			}
			parentPath, ok := hydrateS3CodexParentObject(
				ctx, cache, tempDir, parent, p,
			)
			if !ok {
				for _, path := range written {
					_ = os.Remove(path)
				}
				return hydrated
			}
			written = append(written, parentPath)
		}
		if thread == parentID {
			hydrated = len(written) > 0
			if !hydrated {
				return false
			}
		}
		thread = parser.CodexForkUsageNextAncestor(ctx, usageBase, thread, written)
	}
	return hydrated
}

func hydrateS3CodexParentObject(
	ctx context.Context, cache *s3CodexParentCache,
	tempDir string, parent parser.S3Object, p parser.S3Provider,
) (string, bool) {
	relPath, err := safeS3TempRelPath(parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  parent.URI,
	}, p)
	if err != nil {
		return "", false
	}
	parentPath := filepath.Join(tempDir, filepath.Base(relPath))
	if err := os.MkdirAll(filepath.Dir(parentPath), 0o755); err != nil {
		return "", false
	}
	if err := cache.materialize(ctx, parent, parentPath); err != nil {
		return "", false
	}
	return parentPath, true
}

// processS3Session reads a session JSONL directly from object
// storage (in-process, no persistent local mirror): download the object's
// bytes, buffer them to a transient temp file so the existing path-based
// parsers (incremental offsets, subagent layout) work unchanged, run the
// normal per-agent processor, then delete the temp file.
func (e *Engine) processS3Session(
	ctx context.Context, file parser.DiscoveredFile, sourceInfo os.FileInfo,
	p parser.S3Provider,
) processResult {
	idPrefix := s3SessionIDPrefix(file.Machine)
	sourceFingerprint := s3SourceFingerprint(file)
	storedID, lookupErr := e.s3StoredSessionID(ctx, file, p)
	sourceChanged := true
	var stored bool
	var metadataReason string
	if lookupErr == nil && storedID != "" {
		sourceChanged, stored = e.s3SourceMetadataChangedFromInfo(ctx,
			file, storedID, sourceInfo.Size(), sourceInfo.ModTime().UnixNano(), sourceFingerprint,
		)
	}

	switch file.Agent {
	case parser.AgentClaude:
		sessionID := strings.TrimSuffix(sourceInfo.Name(), ".jsonl")
		fullID := applyIDPrefixToID(idPrefix, sessionID)
		primaryPath := e.db.GetSessionFilePathNotSourceMissing(ctx, fullID)
		if primaryPath == "" && !e.forceParse {
			fresh, _ := e.claudeSourceFreshWithoutPrimary(
				ctx, file.Path, file.Path, sourceInfo, sourceFingerprint,
			)
			if fresh {
				return processResult{skip: true}
			}
		}
		if e.shouldSkipFileWithPrefix(ctx,
			idPrefix, sessionID, sourceInfo, sourceFingerprint,
		) &&
			primaryPath == file.Path &&
			!e.claudeSourceNeedsStaleForkReconciliation(ctx, file.Path) {
			sess, _ := e.db.GetSession(ctx, fullID)
			if sess != nil &&
				sess.Project != "" &&
				!parser.NeedsProjectReparse(sess.Project) {
				return processResult{skip: true}
			}
		}
	case parser.AgentIcodemate:
		sessionID := claudeFormatArchiveSessionID(
			file.Agent, strings.TrimSuffix(sourceInfo.Name(), ".jsonl"),
		)
		fullID := applyIDPrefixToID(idPrefix, sessionID)
		if e.shouldSkipFileWithPrefix(ctx,
			idPrefix, sessionID, sourceInfo, sourceFingerprint,
		) &&
			e.db.GetSessionFilePathNotSourceMissing(ctx, fullID) == file.Path &&
			e.db.GetDataVersionByAgentPath(ctx,
				file.Path, string(parser.AgentIcodemate),
			) >= db.CurrentDataVersion() {
			sess, _ := e.db.GetSession(ctx, fullID)
			if sess != nil && sess.Project != "" &&
				!parser.NeedsProjectReparse(sess.Project) {
				return processResult{skip: true}
			}
		}
	case parser.AgentCodex:
		if uuid := parser.CodexSessionUUIDFromFilename(
			path.Base(file.Path),
		); uuid != "" {
			sessionID := "codex:" + uuid
			fullID := applyIDPrefixToID(idPrefix, sessionID)
			if e.shouldSkipFileWithPrefix(ctx,
				idPrefix, sessionID, sourceInfo, sourceFingerprint,
			) &&
				e.db.GetSessionFilePath(ctx, fullID) == file.Path {
				sess, _ := e.db.GetSession(ctx, fullID)
				indexNameChanged := false
				if sess != nil &&
					sess.Project != "" &&
					!parser.NeedsProjectReparse(sess.Project) {
					var indexErr error
					indexNameChanged, indexErr = e.s3CodexIndexSessionNameChanged(ctx, file, uuid)
					if indexErr != nil {
						return processResult{
							err:         indexErr,
							noCacheSkip: true,
						}
					}
				}
				if indexNameChanged {
					metadataReason = "session index title changed"
				}
				if sess != nil &&
					sess.Project != "" &&
					!parser.NeedsProjectReparse(sess.Project) &&
					!indexNameChanged {
					return processResult{skip: true}
				}
			}
		}
	default:
		fullID := storedID
		if fullID != "" {
			if !e.forceParseRequested(file) && !sourceChanged &&
				e.shouldSkipFileWithPrefix(ctx,
					"", fullID, sourceInfo, sourceFingerprint,
				) {
				sess, _ := e.db.GetSession(ctx, fullID)
				if sess != nil &&
					sess.Project != "" &&
					!parser.NeedsProjectReparse(sess.Project) {
					return processResult{skip: true}
				}
			}
		}
	}

	relPath, err := safeS3TempRelPath(file, p)
	if err != nil {
		return processResult{err: err}
	}
	// Legacy/S3 parse seam: the per-agent skip gates above return lease-free,
	// so acquire the retention lease that bounds the materialized-and-parsed
	// payload just before the object is fetched and parsed. Every result from
	// here carries the lease; releaseRetention frees it after consumption.
	sourceBytes := e.parseRetentionSourceBytes(file)
	lease, err := e.retentionBudget().acquire(ctx, sourceBytes)
	if err != nil {
		return processResult{err: err}
	}
	if file.Agent == parser.AgentClaude || file.Agent == parser.AgentCodex {
		restored := lookupErr == nil && storedID != "" && !stored && e.db.GetSessionFilePath(ctx, storedID) == file.Path
		if restored {
			log.Printf("full parse %s %s: source restored", file.Agent, file.Path)
		} else if sourceChanged && stored {
			log.Printf("full parse %s %s: source changed", file.Agent, file.Path)
		} else if stored {
			if metadataReason == "" {
				sess, _ := e.db.GetSession(ctx, storedID)
				if sess != nil && (sess.Project == "" || parser.NeedsProjectReparse(sess.Project)) {
					metadataReason = "project needs reparse"
				} else {
					metadataReason = "session metadata changed"
				}
			}
			log.Printf("full parse %s %s: %s", file.Agent, file.Path, metadataReason)
		}
	}
	rc, err := fetchS3Object(file.Path)
	if err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	defer rc.Close()
	dir, err := os.MkdirTemp("", "avs3-")
	if err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	f, err := os.Create(tmp)
	if err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	// Stream the object straight to disk so a large session never has to be
	// held whole in memory.
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	if err := f.Close(); err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	hydratedToolResults := false
	sawPersistedToolResults := false
	switch {
	case isClaudeFormatAgent(file.Agent):
		rewrote, sawPersisted, err := hydrateS3ClaudeToolResults(tmp, file.Path)
		if err != nil {
			return processResult{err: err, noCacheSkip: true, retentionLease: lease}
		}
		hydratedToolResults = rewrote
		sawPersistedToolResults = sawPersisted
		if file.Agent == parser.AgentClaude {
			if err := hydrateS3ClaudeSubagentMeta(tmp, file.Path); err != nil {
				return processResult{err: err, noCacheSkip: true, retentionLease: lease}
			}
		}
	case file.Agent == parser.AgentCodex:
		configuredRoot := ""
		if file.ProviderSource != nil {
			configuredRoot = file.ProviderSource.ConfiguredRoot
		}
		hydrateS3CodexParent(ctx, dir, tmp, configuredRoot, file.Path, p)
		indexPath, err := hydrateS3CodexSessionIndex(tmp, file.Path)
		if err != nil {
			return processResult{err: err, noCacheSkip: true, retentionLease: lease}
		}
		if indexPath != "" {
			defer parser.EvictCodexSessionIndex(indexPath)
		}
	default:
		configuredRoot := ""
		if file.ProviderSource != nil {
			configuredRoot = file.ProviderSource.ConfiguredRoot
		}
		if err := p.S3PostFetchHydrate(dir, tmp, configuredRoot, file.Path); err != nil {
			return processResult{err: err, noCacheSkip: true, retentionLease: lease}
		}
	}
	if err := os.Chtimes(tmp, sourceInfo.ModTime(), sourceInfo.ModTime()); err != nil {
		return processResult{
			err:            fmt.Errorf("setting S3 source modification time: %w", err),
			noCacheSkip:    true,
			retentionLease: lease,
		}
	}
	if sizer, ok := p.(parser.ParseSourceSizer); ok && file.Agent == parser.AgentCodex {
		sourceBytes, err = sizer.ParseSourceSize(ctx, parser.SourceRef{
			Provider: file.Agent, Opaque: parser.MaterializedFileSource{Path: tmp},
		})
		if err != nil {
			return processResult{err: err, noCacheSkip: true, retentionLease: lease}
		}
		// Release the download lease before acquiring a larger parse lease;
		// several workers upgrading while holding their old leases can deadlock.
		lease.Release()
		lease, err = e.retentionBudget().acquire(ctx, sourceBytes)
		if err != nil {
			return processResult{err: err, noCacheSkip: true}
		}
	}
	res, err := e.parseMaterializedS3Source(ctx, file, dir, tmp, sourceBytes)
	if err != nil {
		return processResult{err: err, noCacheSkip: true, retentionLease: lease}
	}
	// Persist object metadata instead of transient materialization metadata.
	for i := range res.results {
		applyIDPrefixToParsedResult(idPrefix, &res.results[i])
		res.results[i].Session.File.Size = sourceInfo.Size()
		res.results[i].Session.File.Mtime = sourceInfo.ModTime().UnixNano()
		if sourceFingerprint != "" {
			res.results[i].Session.File.Hash = sourceFingerprint
		}
	}
	if len(res.retrySessionIDs) > 0 && idPrefix != "" {
		prefixed := make(map[string]bool, len(res.retrySessionIDs))
		for id := range res.retrySessionIDs {
			prefixed[applyIDPrefixToID(idPrefix, id)] = true
		}
		res.retrySessionIDs = prefixed
	}
	if sourceChanged || hydratedToolResults || sawPersistedToolResults {
		res.forceReplace = true
	}
	res.excludedSessionIDs = applyIDPrefixToIDs(
		idPrefix, res.excludedSessionIDs,
	)
	res.sourceBytes = max(sourceBytes, 0)
	switch file.Agent {
	case parser.AgentClaude:
		missing, err := e.claudeSourceMissingSessionOwnershipsForCompleteResult(
			ctx,
			file.Path,
			res.excludedSessionIDs,
			res.results,
		)
		if err != nil {
			return processResult{
				err:            err,
				noCacheSkip:    true,
				retentionLease: lease,
			}
		}
		res.sourceMissingMembers = missing
		if !e.forceParseRequested(file) &&
			!res.suppressPresenceSweep && res.providerFailureCount == 0 &&
			len(res.retrySessionIDs) == 0 && !res.noCacheSkip {
			res.claudeRowlessFreshnessKey = e.claudeRowlessFreshnessCacheKey(file.Path, sourceFingerprint)
		}
	case parser.AgentIcodemate:
		if res.suppressPresenceSweep || res.providerWideFailureCount > 0 {
			break
		}
		missing, err := e.completeMultiSessionSourceMissingMembers(
			ctx,
			file.Agent,
			file.Path,
			res.excludedSessionIDs,
			res.results,
		)
		if err != nil {
			return processResult{
				err:            err,
				noCacheSkip:    true,
				retentionLease: lease,
			}
		}
		res.sourceMissingMembers = missing
	default:
		// Other providers do not derive missing members from S3 results.
	}
	res.retentionLease = lease
	return res
}

// parseMaterializedS3Source parses an s3:// object that has been materialized to
// a local temp file through the normal provider parse path, instead of a
// per-agent S3 parse method. The temp file is laid out under tempDir at the
// prefix-anchored path the parser expects (so the filename-derived session
// identity and any companion lookups resolve), and the provider is configured
// with tempDir as its root so pathFromSource resolves the temp path. This is the
// same parse a local source of the same agent would get; the only S3-specific
// handling (machine-ID namespacing, recording the s3:// URI as the source path,
// and forced replacement on source change) is applied by the caller.
func (e *Engine) parseMaterializedS3Source(
	ctx context.Context,
	file parser.DiscoveredFile,
	tempDir, tempPath string,
	sourceBytes int64,
) (processResult, error) {
	machine := e.machine
	if file.Machine != "" {
		machine = file.Machine // the s3 source machine overrides the host
	}
	providerConfig := parser.ProviderConfig{
		Roots:   []string{tempDir},
		Machine: machine,
	}
	provider, ok := parser.NewProvider(file.Agent, providerConfig)
	if !ok {
		return processResult{}, fmt.Errorf(
			"no provider for s3 agent %s", file.Agent,
		)
	}
	source := parser.SourceRef{
		Provider:       file.Agent,
		Key:            tempPath,
		DisplayPath:    tempPath,
		FingerprintKey: tempPath,
		ProjectHint:    file.Project,
		Opaque:         parser.MaterializedFileSource{Path: tempPath},
	}
	var outcome parser.ParseOutcome
	var err error
	var staged processResult
	defer func() { staged.releaseStaged() }()
	if file.Agent == parser.AgentCodex && !e.forceParse &&
		(sourceBytes < 0 || sourceBytes > e.stagedCodexMin) {
		staged.staged, err = newCodexStagingSink(ctx,
			e.stagedCodexDir, e.blockedResultCategories, max(sourceBytes, 0),
		)
		if err != nil {
			return processResult{}, err
		}
		staged.staged.toolResultImages = e.toolResultImages
		staged.staged.database = e.db
		staged.staged.idPrefix = s3SessionIDPrefix(file.Machine)
		if !strings.HasPrefix(staged.staged.idPrefix, e.idPrefix) {
			staged.staged.idPrefix = e.idPrefix + staged.staged.idPrefix
		}
		staged.staged.disableSignals = e.disableSignalRecompute
		staged.stagedGCRelease = beginStagedColdSync()
		outcome, err = stagedCodexParseOutcome(ctx, provider, machine, source, staged.staged)
	} else {
		outcome, err = provider.Parse(ctx, parser.ParseRequest{
			Source:     source,
			Machine:    machine,
			ForceParse: true,
		})
	}
	if err != nil {
		return processResult{}, err
	}
	providerWideFailureCount := len(outcome.SourceErrors)
	if !outcome.ResultSetComplete {
		providerWideFailureCount++
	}
	providerFailureCount := providerWideFailureCount
	retrySessionIDs := make(map[string]bool)
	deferredCount := 0
	var retryCauses []retryCause
	for _, result := range outcome.Results {
		if result.DataVersion == parser.DataVersionNeedsRetry {
			retrySessionIDs[result.Result.Session.ID] = true
			retryCauses = append(retryCauses, retryCause{
				sessionID: result.Result.Session.ID,
				path:      file.Path,
				reason:    result.RetryReason,
			})
			if isCodexFormatAgent(file.Agent) {
				deferredCount++
			} else {
				providerFailureCount++
			}
		}
	}
	if len(retrySessionIDs) == 0 {
		retrySessionIDs = nil
	}
	// Do not short-circuit on an empty Results slice: a content-free source can
	// still carry ExcludedSessionIDs (a Claude /usage probe parses to no live
	// session but excludes its ID), and the caller needs those IDs to drop the
	// previously-archived row on resync. ForceReplace must survive too.
	res := processResult{
		// An oversized source holds nothing this pass can ingest. Treat it
		// as a skip so the first pass counts it and the skip cache keeps
		// the object from being fetched again while it is unchanged.
		skip:                       outcome.SkipReason == parser.SkipOversized && !outcome.ForceReplace,
		results:                    parseOutcomeResults(outcome.Results),
		excludedSessionIDs:         append([]string(nil), outcome.ExcludedSessionIDs...),
		emptyPlaceholderSessionIDs: append([]string(nil), outcome.EmptyPlaceholderSessionIDs...),
		forceReplace:               outcome.ForceReplace,
		retrySessionIDs:            retrySessionIDs,
		suppressPresenceSweep:      skipSuppressesPresenceSweep(outcome.SkipReason) || !outcome.ResultSetComplete,
		providerFailureCount:       providerFailureCount,
		providerWideFailureCount:   providerWideFailureCount,
		noCacheSkip:                !providerOutcomeAllowsCleanSkipCache(outcome),
		deferredCount:              deferredCount,
		retryCauses:                retryCauses,
	}
	for i := range res.results {
		res.results[i].Session.File.Path = file.Path
		// An unscoped object has no proven machine of origin, even though
		// parsing uses the host's machine as a fallback.
		if file.Machine == "" {
			res.results[i].Session.StartCwd = ""
		}
	}
	if collisionPolicyApplies(provider) {
		e.applyProviderFilePathPolicies(ctx, provider, file.Agent, file.Path, &res, s3SessionIDPrefix(file.Machine))
	}
	res.staged, res.stagedGCRelease = staged.staged, staged.stagedGCRelease
	staged.staged, staged.stagedGCRelease = nil, nil
	return res, nil
}
