package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

var (
	fetchS3Object       = parser.FetchS3Object
	statS3Object        = parser.StatS3Object
	statClaudeS3Session = claude.StatClaudeS3Session
	statCodexS3Session  = codex.StatCodexS3Session
	lookupS3Provider    = providers.S3ProviderFor
)

func s3ProviderFor(agent parser.AgentType) (parser.S3Provider, bool) {
	return lookupS3Provider(agent)
}

func s3SourceFileInfo(file parser.DiscoveredFile) (os.FileInfo, error) {
	size := file.SourceSize
	mtime := file.SourceMtime
	if mtime == 0 {
		obj, err := statS3SourceObject(file)
		if err != nil {
			return nil, err
		}
		size = obj.Size
		mtime = obj.LastModified.UnixNano()
	}
	return fakeSnapshotInfo{
		fName:  path.Base(file.Path),
		fSize:  size,
		fMtime: mtime,
	}, nil
}

func s3SourceFingerprint(file parser.DiscoveredFile) string {
	fingerprint := file.SourceFingerprint
	size := file.SourceSize
	if fingerprint == "" && file.SourceMtime == 0 {
		obj, err := statS3SourceObject(file)
		if err != nil {
			return ""
		}
		fingerprint, size = obj.Fingerprint, obj.Size
	}
	if file.Agent == parser.AgentCursor {
		// The Cursor transcript cap decides whether an object imports, so it
		// is part of the skip-cache identity of an oversized object, and of
		// any object without a fingerprint of its own: an empty fingerprint
		// would let the cached skip survive a raised cap.
		limit := cursor.CursorMaxTranscriptBytes()
		capIdentity := "cursor_max_bytes=" + strconv.FormatInt(limit, 10)
		if fingerprint == "" {
			return capIdentity
		}
		if size > limit {
			return fingerprint + "|" + capIdentity
		}
	}
	return fingerprint
}

func statS3SourceObject(file parser.DiscoveredFile) (parser.S3Object, error) {
	p, ok := s3ProviderFor(file.Agent)
	if !ok {
		return parser.S3Object{}, fmt.Errorf("unsupported s3 agent type: %s", file.Agent)
	}
	return statS3SourceObjectWithProvider(file, p)
}

func statS3SourceObjectWithProvider(
	file parser.DiscoveredFile, p parser.S3Provider,
) (parser.S3Object, error) {
	// Keep Claude-format/Codex package-level hooks so existing tests can stub
	// sidecar-aware stats without replacing the provider. ICodeMate CLI
	// transcripts share Claude's sidecar-aware stat and its seam.
	switch {
	case isClaudeFormatAgent(file.Agent):
		return statClaudeS3Session(file.Path)
	case file.Agent == parser.AgentCodex:
		return statCodexS3Session(file.Path)
	}
	return p.S3StatSession(file.Path)
}

func s3DiscoveredSessionID(file parser.DiscoveredFile) string {
	p, ok := s3ProviderFor(file.Agent)
	if !ok {
		return ""
	}
	return s3DiscoveredSessionIDWithProvider(file, p)
}

func s3DiscoveredSessionIDWithProvider(
	file parser.DiscoveredFile, p parser.S3Provider,
) string {
	id := p.S3SessionID(file.Path)
	if id == "" {
		return ""
	}
	return sessionwrite.ApplyIDPrefixToID(s3SessionIDPrefix(file.Machine), id)
}

func (e *Engine) s3SourceMetadataChanged(ctx context.Context, file parser.DiscoveredFile) bool {
	if file.SourceMtime == 0 {
		return false
	}
	p, ok := s3ProviderFor(file.Agent)
	if !ok {
		return false
	}
	storedID, err := e.s3StoredSessionID(ctx, file, p)
	if err != nil || storedID == "" {
		return true
	}
	changed, _ := e.s3SourceMetadataChangedFromInfo(ctx,
		file, storedID, file.SourceSize, file.SourceMtime, file.SourceFingerprint,
	)
	return changed
}

func (e *Engine) s3SourceMetadataChangedFromInfo(ctx context.Context,
	file parser.DiscoveredFile, sessionID string,
	size, mtime int64, sourceFingerprint string,
) (changed, stored bool) {
	if sessionID == "" {
		return false, false
	}
	storedSize, storedMtime, ok := e.writer.DB.GetSessionFileInfo(ctx, sessionID)
	if !ok {
		return true, false
	}
	if !providers.SharesSessionIDs(file.Agent) && e.writer.DB.GetSessionFilePath(ctx, sessionID) != file.Path {
		return true, true
	}
	if storedSize != size || storedMtime != mtime {
		return true, true
	}
	if sourceFingerprint != "" {
		storedHash, ok := e.writer.DB.GetSessionFileHash(ctx, sessionID)
		if !ok || storedHash != sourceFingerprint {
			return true, true
		}
	}
	return false, true
}

// Shared-ID sources must compare metadata with the row owned by this object.
func (e *Engine) s3StoredSessionID(ctx context.Context, file parser.DiscoveredFile, p parser.S3Provider) (string, error) {
	if providers.SharesSessionIDs(file.Agent) {
		records, err := e.writer.DB.ListSessionPathRecords(ctx, s3DiscoveredSessionIDWithProvider(file, p))
		if err != nil {
			return "", err
		}
		for _, r := range records {
			if !r.Excluded && r.FilePath == file.Path {
				return r.ID, nil
			}
		}
		return "", nil
	}
	return s3DiscoveredSessionIDWithProvider(file, p), nil
}

type s3CodexIndexSnapshot struct {
	mtime        int64
	statOK       bool
	missing      bool
	err          error
	titles       map[string]string
	titlesLoaded bool
}

func (e *Engine) resetS3CodexIndexCache() {
	e.s3CodexIndexMu.Lock()
	e.s3CodexIndexCache = make(map[string]s3CodexIndexSnapshot)
	e.s3CodexIndexMu.Unlock()
}

func (e *Engine) s3CodexIndexSnapshot(
	indexURI string, needTitles bool,
) s3CodexIndexSnapshot {
	e.s3CodexIndexMu.Lock()
	defer e.s3CodexIndexMu.Unlock()
	if e.s3CodexIndexCache == nil {
		e.s3CodexIndexCache = make(map[string]s3CodexIndexSnapshot)
	}

	snapshot, ok := e.s3CodexIndexCache[indexURI]
	if !ok {
		obj, err := statS3Object(indexURI)
		if err != nil {
			if isMissingS3Object(err) {
				snapshot = s3CodexIndexSnapshot{
					statOK:       true,
					missing:      true,
					titlesLoaded: true,
				}
			} else {
				snapshot.err = err
			}
			e.s3CodexIndexCache[indexURI] = snapshot
			return snapshot
		}
		snapshot = s3CodexIndexSnapshot{
			mtime:  obj.LastModified.UnixNano(),
			statOK: true,
		}
		e.s3CodexIndexCache[indexURI] = snapshot
	}

	if needTitles && snapshot.statOK && !snapshot.missing &&
		!snapshot.titlesLoaded && snapshot.err == nil {
		titles, err := fetchS3CodexSessionIndexTitles(indexURI)
		snapshot.titlesLoaded = err == nil
		if err == nil {
			snapshot.titles = titles
		} else if isMissingS3Object(err) {
			snapshot.missing = true
			snapshot.titlesLoaded = true
			snapshot.titles = nil
		} else {
			snapshot.err = err
		}
		e.s3CodexIndexCache[indexURI] = snapshot
	}

	return snapshot
}

func (e *Engine) s3CodexIndexNeedsRefreshSince(
	ctx context.Context,
	file parser.DiscoveredFile,
	cutoffNs int64,
) bool {
	uuid := parser.CodexSessionUUIDFromFilename(path.Base(file.Path))
	if uuid == "" {
		return false
	}
	indexURI, ok := codex.CodexS3SessionIndexURI(file.Path)
	if !ok {
		return false
	}
	snapshot := e.s3CodexIndexSnapshot(indexURI, false)
	if snapshot.err != nil {
		return true
	}
	if !snapshot.statOK {
		return false
	}
	if snapshot.missing {
		return false
	}
	if snapshot.mtime < cutoffNs {
		return false
	}

	snapshot = e.s3CodexIndexSnapshot(indexURI, true)
	if snapshot.err != nil {
		return true
	}
	if snapshot.missing {
		return false
	}
	if !snapshot.titlesLoaded {
		return false
	}

	title, ok := snapshot.titles[parser.CodexThreadIDFromSessionKey(uuid)]
	if !ok {
		return false
	}
	return e.s3CodexStoredNameDiffers(ctx, file, uuid, title)
}

// s3CodexCachedSkipIndexChanged reports whether session_index.jsonl renamed
// the Codex session behind a cached S3 skip. The rollout fingerprint does not
// cover the index, so a cached skip must check it the way processS3Session
// does for an unchanged rollout.
func (e *Engine) s3CodexCachedSkipIndexChanged(
	ctx context.Context, file parser.DiscoveredFile,
) (bool, error) {
	if file.Agent != parser.AgentCodex {
		return false, nil
	}
	uuid := parser.CodexSessionUUIDFromFilename(path.Base(file.Path))
	if uuid == "" {
		return false, nil
	}
	return e.s3CodexIndexSessionNameChanged(ctx, file, uuid)
}

func (e *Engine) s3CodexIndexSessionNameChanged(
	ctx context.Context, file parser.DiscoveredFile, uuid string,
) (bool, error) {
	indexURI, ok := codex.CodexS3SessionIndexURI(file.Path)
	if !ok {
		return false, nil
	}
	snapshot := e.s3CodexIndexSnapshot(indexURI, true)
	if snapshot.err != nil {
		return false, snapshot.err
	}
	if snapshot.missing {
		return false, nil
	}
	if !snapshot.statOK || !snapshot.titlesLoaded {
		return false, nil
	}
	title, ok := snapshot.titles[parser.CodexThreadIDFromSessionKey(uuid)]
	if !ok {
		return false, nil
	}
	return e.s3CodexStoredNameDiffers(ctx, file, uuid, title), nil
}

func (e *Engine) s3CodexStoredNameDiffers(
	ctx context.Context, file parser.DiscoveredFile, uuid, indexTitle string,
) bool {
	sessionID := sessionwrite.ApplyIDPrefixToID(
		s3SessionIDPrefix(file.Machine), "codex:"+uuid,
	)
	return e.codexStoredNameDiffersBySessionID(
		ctx, sessionID, indexTitle, false,
	)
}

func fetchS3CodexSessionIndexTitles(
	indexURI string,
) (map[string]string, error) {
	rc, err := fetchS3Object(indexURI)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return codex.ParseCodexSessionIndexTitles(rc)
}

func (e *Engine) shouldSkipFileWithPrefix(ctx context.Context,
	prefix, sessionID string, info os.FileInfo, sourceFingerprint ...string,
) bool {
	if e.writer.ForceParse {
		return false
	}
	fullID := sessionwrite.ApplyIDPrefixToID(prefix, sessionID)
	storedSize, storedMtime, ok := e.writer.DB.GetSessionFileInfo(ctx,
		fullID,
	)
	if !ok {
		return false
	}
	if storedSize != info.Size() ||
		storedMtime != info.ModTime().UnixNano() {
		return false
	}
	if len(sourceFingerprint) > 0 && sourceFingerprint[0] != "" {
		storedHash, ok := e.writer.DB.GetSessionFileHash(ctx, fullID)
		if !ok || storedHash != sourceFingerprint[0] {
			return false
		}
	}
	if e.writer.DB.GetSessionDataVersion(ctx, fullID) <
		db.CurrentDataVersion() {
		return false
	}
	return true
}

func s3MachineFromRoot(root string) string {
	segs := strings.Split(strings.TrimPrefix(root, "s3://"), "/")
	for i := len(segs) - 2; i > 1; i-- {
		if segs[i] == "raw" && isS3AgentRootSegment(segs[i+1]) {
			return segs[i-1]
		}
	}
	return ""
}

func isS3AgentRootSegment(seg string) bool {
	return providers.AgentSupportsS3Discovery(parser.AgentType(seg))
}

func s3RelFromRoot(root, uri string) (string, bool) {
	prefix := strings.TrimSuffix(root, "/")
	if !strings.HasPrefix(uri, prefix+"/") {
		return "", false
	}
	return strings.TrimPrefix(uri, prefix+"/"), true
}

func (e *Engine) hydrateS3DiscoveredFile(
	ctx context.Context, sessionID string, file *parser.DiscoveredFile,
) {
	if !sessionwrite.IsS3SourcePath(file.Path) {
		return
	}
	if sess, _ := e.writer.DB.GetSession(ctx, sessionID); sess != nil {
		if sess.Project != "" &&
			!parser.NeedsProjectReparse(sess.Project) {
			file.Project = sess.Project
		}
	}
	for _, root := range e.writer.Sources().AgentDirs[file.Agent] {
		if !sessionwrite.IsS3SourcePath(root) {
			continue
		}
		rel, ok := s3RelFromRoot(root, file.Path)
		if !ok {
			continue
		}
		if file.Machine == "" {
			file.Machine = s3MachineFromRoot(root)
		}
		if file.Project == "" {
			if p, ok := s3ProviderFor(file.Agent); ok {
				scan := p.S3Scanner()
				if scan.Project != nil && strings.Contains(rel, "/") {
					segs := strings.Split(rel, "/")
					file.Project = scan.Project(rel, segs)
				}
			}
		}
		break
	}
	if file.Machine == "" {
		if host, _ := parser.StripHostPrefix(sessionID); host != "" {
			file.Machine = host
		}
	}
	if file.SourceMtime == 0 {
		obj, err := statS3SourceObject(*file)
		if err == nil {
			file.SourceSize = obj.Size
			file.SourceMtime = obj.LastModified.UnixNano()
			file.SourceFingerprint = obj.Fingerprint
		}
	}
}

// SyncS3SubagentTranscriptsContext ingests the given s3:// Claude-compatible
// subagent transcript objects. The changed-path pipeline
// (SyncPathsContext) classifies by statting local files, so it cannot
// route s3:// objects; the on-demand subagent refresh behind `session
// usage` syncs them here instead, one process-and-write per object with
// the project, machine, and object-metadata hydration the s3 discovery
// path would apply. Work is bounded by the given objects, never by
// archive size. Objects that fail to sync are reported joined; the
// remaining objects still sync. parentSessionID preserves the stored
// parent's machine namespace when its original S3 root is no longer
// configured.
func (e *Engine) SyncS3SubagentTranscriptsContext(
	ctx context.Context, parentSessionID string, parentAgent parser.AgentType,
	paths []string,
) error {
	return e.syncS3SubagentTranscriptsContext(ctx, parentSessionID, parentAgent, paths, false)
}

func (e *Engine) syncS3SubagentTranscriptsContext(ctx context.Context, parentSessionID string, parentAgent parser.AgentType, paths []string, try bool) error {
	if e.sourceSyncErr != nil {
		return e.sourceSyncErr
	}
	if e.refuseWriteInForceParse("SyncS3SubagentTranscripts") {
		return nil
	}
	if !isClaudeFormatAgent(parentAgent) {
		return fmt.Errorf("sync s3 subagent transcripts: unsupported parent agent %q", parentAgent)
	}
	if err := e.lockSync(try); err != nil {
		return err
	}
	synced := false
	sessionsChanged := false
	// Defers run LIFO: emit runs after syncMu.Unlock, matching the
	// other sync entry points.
	defer func() {
		if synced {
			e.emit("messages")
		}
		if sessionsChanged {
			e.emit("sessions")
		}
	}()
	defer e.syncMu.Unlock()

	parentMachine, _ := parser.StripHostPrefix(parentSessionID)
	parentProject := ""
	if parent, _ := e.writer.DB.GetSession(ctx, parentSessionID); parent != nil &&
		parent.Project != "" &&
		!parser.NeedsProjectReparse(parent.Project) {
		parentProject = parent.Project
	}
	var errs error
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return errors.Join(errs, err)
		}
		if !sessionwrite.IsS3SourcePath(p) {
			continue
		}
		file := parser.DiscoveredFile{
			Path: p, Agent: parentAgent, Machine: parentMachine,
		}
		childID := s3DiscoveredSessionID(file)
		if childID == "" {
			continue
		}
		e.hydrateS3DiscoveredFile(ctx, childID, &file)
		if file.Project == "" {
			file.Project = parentProject
		}
		preserved, sourceSessionsChanged, err := e.processAndWriteSessionFile(
			ctx, file, childID,
		)
		sessionsChanged = sessionsChanged || sourceSessionsChanged
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf(
				"sync subagent transcript %s: %w", p, err))
			continue
		}
		if !preserved {
			synced = true
		}
	}
	return errs
}
