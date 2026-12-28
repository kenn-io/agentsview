package sourcefile

import (
	"context"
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
	FetchS3Object       = parser.FetchS3Object
	StatS3Object        = parser.StatS3Object
	StatClaudeS3Session = claude.StatClaudeS3Session
	statCodexS3Session  = codex.StatCodexS3Session
	LookupS3Provider    = providers.S3ProviderFor
)

func s3ProviderFor(agent parser.AgentType) (parser.S3Provider, bool) {
	return LookupS3Provider(agent)
}

func S3SourceFileInfo(file parser.DiscoveredFile) (os.FileInfo, error) {
	size := file.SourceSize
	mtime := file.SourceMtime
	if mtime == 0 {
		obj, err := StatS3SourceObject(file)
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
		obj, err := StatS3SourceObject(file)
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

func StatS3SourceObject(file parser.DiscoveredFile) (parser.S3Object, error) {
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
	case IsClaudeFormatAgent(file.Agent):
		return StatClaudeS3Session(file.Path)
	case file.Agent == parser.AgentCodex:
		return statCodexS3Session(file.Path)
	}
	return p.S3StatSession(file.Path)
}

func S3DiscoveredSessionID(file parser.DiscoveredFile) string {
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
	return sessionwrite.ApplyIDPrefixToID(S3SessionIDPrefix(file.Machine), id)
}

func (fp *Processor) S3SourceMetadataChanged(ctx context.Context, file parser.DiscoveredFile) bool {
	if file.SourceMtime == 0 {
		return false
	}
	p, ok := s3ProviderFor(file.Agent)
	if !ok {
		return false
	}
	storedID, err := fp.s3StoredSessionID(ctx, file, p)
	if err != nil || storedID == "" {
		return true
	}
	changed, _ := fp.s3SourceMetadataChangedFromInfo(ctx,
		file, storedID, file.SourceSize, file.SourceMtime, file.SourceFingerprint,
	)
	return changed
}

func (fp *Processor) s3SourceMetadataChangedFromInfo(ctx context.Context,
	file parser.DiscoveredFile, sessionID string,
	size, mtime int64, sourceFingerprint string,
) (changed, stored bool) {
	if sessionID == "" {
		return false, false
	}
	storedSize, storedMtime, ok := fp.Writer.DB.GetSessionFileInfo(ctx, sessionID)
	if !ok {
		return true, false
	}
	if !providers.SharesSessionIDs(file.Agent) && fp.Writer.DB.GetSessionFilePath(ctx, sessionID) != file.Path {
		return true, true
	}
	if storedSize != size || storedMtime != mtime {
		return true, true
	}
	if sourceFingerprint != "" {
		storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, sessionID)
		if !ok || storedHash != sourceFingerprint {
			return true, true
		}
	}
	return false, true
}

// Shared-ID sources must compare metadata with the row owned by this object.
func (fp *Processor) s3StoredSessionID(ctx context.Context, file parser.DiscoveredFile, p parser.S3Provider) (string, error) {
	if providers.SharesSessionIDs(file.Agent) {
		records, err := fp.Writer.DB.ListSessionPathRecords(ctx, s3DiscoveredSessionIDWithProvider(file, p))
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

type S3CodexIndexSnapshot struct {
	mtime        int64
	statOK       bool
	missing      bool
	err          error
	titles       map[string]string
	titlesLoaded bool
}

// ResetS3CodexIndexCache drops the Codex session names read from S3.
func (fp *Processor) ResetS3CodexIndexCache() {
	fp.s3CodexIndexMu.Lock()
	fp.S3CodexIndexCache = make(map[string]S3CodexIndexSnapshot)
	fp.s3CodexIndexMu.Unlock()
}

func (fp *Processor) s3CodexIndexSnapshot(
	indexURI string, needTitles bool,
) S3CodexIndexSnapshot {
	fp.s3CodexIndexMu.Lock()
	defer fp.s3CodexIndexMu.Unlock()
	if fp.S3CodexIndexCache == nil {
		fp.S3CodexIndexCache = make(map[string]S3CodexIndexSnapshot)
	}

	snapshot, ok := fp.S3CodexIndexCache[indexURI]
	if !ok {
		obj, err := StatS3Object(indexURI)
		if err != nil {
			if isMissingS3Object(err) {
				snapshot = S3CodexIndexSnapshot{
					statOK:       true,
					missing:      true,
					titlesLoaded: true,
				}
			} else {
				snapshot.err = err
			}
			fp.S3CodexIndexCache[indexURI] = snapshot
			return snapshot
		}
		snapshot = S3CodexIndexSnapshot{
			mtime:  obj.LastModified.UnixNano(),
			statOK: true,
		}
		fp.S3CodexIndexCache[indexURI] = snapshot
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
		fp.S3CodexIndexCache[indexURI] = snapshot
	}

	return snapshot
}

func (fp *Processor) S3CodexIndexNeedsRefreshSince(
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
	snapshot := fp.s3CodexIndexSnapshot(indexURI, false)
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

	snapshot = fp.s3CodexIndexSnapshot(indexURI, true)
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
	return fp.s3CodexStoredNameDiffers(ctx, file, uuid, title)
}

// s3CodexCachedSkipIndexChanged reports whether session_index.jsonl renamed
// the Codex session behind a cached S3 skip. The rollout fingerprint does not
// cover the index, so a cached skip must check it the way ProcessS3Session
// does for an unchanged rollout.
func (fp *Processor) s3CodexCachedSkipIndexChanged(
	ctx context.Context, file parser.DiscoveredFile,
) (bool, error) {
	if file.Agent != parser.AgentCodex {
		return false, nil
	}
	uuid := parser.CodexSessionUUIDFromFilename(path.Base(file.Path))
	if uuid == "" {
		return false, nil
	}
	return fp.s3CodexIndexSessionNameChanged(ctx, file, uuid)
}

func (fp *Processor) s3CodexIndexSessionNameChanged(
	ctx context.Context, file parser.DiscoveredFile, uuid string,
) (bool, error) {
	indexURI, ok := codex.CodexS3SessionIndexURI(file.Path)
	if !ok {
		return false, nil
	}
	snapshot := fp.s3CodexIndexSnapshot(indexURI, true)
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
	return fp.s3CodexStoredNameDiffers(ctx, file, uuid, title), nil
}

func (fp *Processor) s3CodexStoredNameDiffers(
	ctx context.Context, file parser.DiscoveredFile, uuid, indexTitle string,
) bool {
	sessionID := sessionwrite.ApplyIDPrefixToID(
		S3SessionIDPrefix(file.Machine), "codex:"+uuid,
	)
	return fp.codexStoredNameDiffersBySessionID(
		ctx, sessionID, indexTitle, false,
	)
}

func fetchS3CodexSessionIndexTitles(
	indexURI string,
) (map[string]string, error) {
	rc, err := FetchS3Object(indexURI)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return codex.ParseCodexSessionIndexTitles(rc)
}

func (fp *Processor) shouldSkipFileWithPrefix(ctx context.Context,
	prefix, sessionID string, info os.FileInfo, sourceFingerprint ...string,
) bool {
	if fp.Writer.ForceParse {
		return false
	}
	fullID := sessionwrite.ApplyIDPrefixToID(prefix, sessionID)
	storedSize, storedMtime, ok := fp.Writer.DB.GetSessionFileInfo(ctx,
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
		storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, fullID)
		if !ok || storedHash != sourceFingerprint[0] {
			return false
		}
	}
	if fp.Writer.DB.GetSessionDataVersion(ctx, fullID) <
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

func (fp *Processor) HydrateS3DiscoveredFile(
	ctx context.Context, sessionID string, file *parser.DiscoveredFile,
) {
	if !sessionwrite.IsS3SourcePath(file.Path) {
		return
	}
	if sess, _ := fp.Writer.DB.GetSession(ctx, sessionID); sess != nil {
		if sess.Project != "" &&
			!parser.NeedsProjectReparse(sess.Project) {
			file.Project = sess.Project
		}
	}
	for _, root := range fp.Writer.Sources().AgentDirs[file.Agent] {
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
		obj, err := StatS3SourceObject(*file)
		if err == nil {
			file.SourceSize = obj.Size
			file.SourceMtime = obj.LastModified.UnixNano()
			file.SourceFingerprint = obj.Fingerprint
		}
	}
}
