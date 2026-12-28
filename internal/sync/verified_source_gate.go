package sync

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// verifiedSourceRecord deliberately combines trust, invalidation, and pass
// bookkeeping in one map value. Unknown-path invalidations also live here so a
// concurrent stale promotion cannot recreate trust after the event.
type verifiedSourceRecord struct {
	signature       sessionwrite.VerifiedSourceSignature
	invalidationGen uint64
	lastSeenPass    uint64
	trusted         bool
}

// captureVerifiedSource records that a full pass saw path, snapshots its
// invalidation coordinates before verification, and reports whether the same
// signature was previously promoted.
func (e *Engine) captureVerifiedSource(
	agent parser.AgentType,
	path string,
	signature sessionwrite.VerifiedSourceSignature,
) (sessionwrite.VerifiedSourceCapture, bool) {
	if agent == "" || path == "" {
		return sessionwrite.VerifiedSourceCapture{}, false
	}
	key := sessionwrite.VerifiedSourceKey{Agent: agent, Path: path}
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	if e.verifiedSources == nil {
		e.verifiedSources = make(map[sessionwrite.VerifiedSourceKey]verifiedSourceRecord)
	}
	record := e.verifiedSources[key]
	if e.verifiedSourceActivePass != 0 {
		record.lastSeenPass = e.verifiedSourceActivePass
	}
	matched := record.trusted && record.signature == signature
	if record.trusted && !matched {
		// Drop stale trust for the previous signature so a later revert (such
		// as creating and then deleting a companion file) cannot false-match
		// the pre-change signature after the DB moved on.
		record.trusted = false
	}
	e.verifiedSources[key] = record
	return sessionwrite.VerifiedSourceCapture{
		Key:          key,
		Signature:    signature,
		Epoch:        e.verifiedSourceEpoch,
		Invalidation: record.invalidationGen,
	}, matched
}

// promoteVerifiedSource trusts a capture only when no path invalidation,
// global clear, or completed-pass pruning landed after capture.
func (e *Engine) promoteVerifiedSource(capture sessionwrite.VerifiedSourceCapture) {
	if capture.Key.Agent == "" || capture.Key.Path == "" {
		return
	}
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	record, ok := e.verifiedSources[capture.Key]
	if !ok ||
		capture.Epoch != e.verifiedSourceEpoch ||
		capture.Invalidation != record.invalidationGen {
		return
	}
	record.signature = capture.Signature
	record.trusted = true
	e.verifiedSources[capture.Key] = record
}

// invalidateVerifiedSource drops one path's trust and advances its generation.
// During an active full pass the invalidation record is marked seen so pruning
// cannot erase the generation before a stale in-flight promotion observes it.
func (e *Engine) invalidateVerifiedSource(agent parser.AgentType, path string) {
	if agent == "" || path == "" {
		return
	}
	key := sessionwrite.VerifiedSourceKey{Agent: agent, Path: path}
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	if e.verifiedSources == nil {
		e.verifiedSources = make(map[sessionwrite.VerifiedSourceKey]verifiedSourceRecord)
	}
	record := e.verifiedSources[key]
	record.trusted = false
	record.invalidationGen++
	if e.verifiedSourceActivePass != 0 {
		record.lastSeenPass = e.verifiedSourceActivePass
	}
	e.verifiedSources[key] = record
}

// clearVerifiedSources invalidates every trusted source and vetoes all
// captures taken before the clear without retaining per-path tombstones.
func (e *Engine) clearVerifiedSources() {
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	e.verifiedSources = nil
	e.verifiedSourceEpoch++
}

// beginVerifiedSourcePass starts the seen-generation used by one full source
// discovery. Changed-path and scoped passes do not call it and never prune.
func (e *Engine) beginVerifiedSourcePass() uint64 {
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	e.verifiedSourcePass++
	if e.verifiedSourcePass == 0 {
		e.verifiedSourcePass++
	}
	e.verifiedSourceActivePass = e.verifiedSourcePass
	return e.verifiedSourceActivePass
}

// finishVerifiedSourcePass prunes records absent from a completed full
// discovery. Incomplete or superseded passes leave existing trust untouched.
func (e *Engine) finishVerifiedSourcePass(pass uint64, complete bool) {
	if pass == 0 {
		return
	}
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	if e.verifiedSourceActivePass != pass {
		return
	}
	if complete {
		for key, record := range e.verifiedSources {
			if record.lastSeenPass != pass {
				delete(e.verifiedSources, key)
			}
		}
	}
	e.verifiedSourceActivePass = 0
}

// verifiedProviderSourceState captures the local stat/ctime signature before
// any content verification. Providers must opt in explicitly; forced,
// path-rewritten, non-regular, and unreliable-change-time sources bypass the
// gate and retain their existing verification path.
func (e *Engine) verifiedProviderSourceState(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
	file parser.DiscoveredFile,
) (sessionwrite.VerifiedSourceCapture, int64, bool, bool) {
	if e.forceParseRequested(file) || e.writer.PathRewriter != nil ||
		provider.Capabilities().Source.VerifiedLocalStat !=
			parser.CapabilitySupported {
		return sessionwrite.VerifiedSourceCapture{}, 0, false, false
	}
	path := providerDiscoveredPath(source)
	if path == "" || strings.HasPrefix(path, "s3://") {
		return sessionwrite.VerifiedSourceCapture{}, 0, false, false
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return sessionwrite.VerifiedSourceCapture{}, 0, false, false
	}
	changeTime, ok := filestat.ChangeTime(path, info)
	if !ok {
		return sessionwrite.VerifiedSourceCapture{}, 0, false, false
	}
	inode, device := filestat.Identity(path, info)
	mtime := info.ModTime().UnixNano()
	sidecar := sessionwrite.VerifiedSourceSignature{}
	latestIndexMtime := int64(0)
	switch provider.Definition().Type {
	case parser.AgentCodex:
		var ok bool
		sidecar, latestIndexMtime, ok = codexSidecarSignature(path, e.writer.CodexMetadata())
		if !ok {
			return sessionwrite.VerifiedSourceCapture{}, 0, false, false
		}
	case parser.AgentClaude:
		var ok bool
		sidecar, ok = claudeSubagentMetaSidecarSignature(ctx, path)
		if !ok {
			return sessionwrite.VerifiedSourceCapture{}, 0, false, false
		}
	default:
	}
	agent := provider.Definition().Type
	capture, fresh := e.captureVerifiedSource(agent, path, sessionwrite.VerifiedSourceSignature{
		Size:              info.Size(),
		Mtime:             mtime,
		Inode:             inode,
		Device:            device,
		ChangeTime:        changeTime,
		SidecarSize:       sidecar.SidecarSize,
		SidecarMtime:      sidecar.SidecarMtime,
		SidecarInode:      sidecar.SidecarInode,
		SidecarDevice:     sidecar.SidecarDevice,
		SidecarChangeTime: sidecar.SidecarChangeTime,
		SidecarAliases:    sidecar.SidecarAliases,
	})
	// Stored rows carry CodexEffectiveMtime, the newest of the transcript
	// and every index it reads, so the trusted mtime must use the same
	// rule or an alias index that is newer than the primary would reject
	// warm trust on every sync.
	if latestIndexMtime > mtime {
		mtime = latestIndexMtime
	}
	return capture, mtime, fresh, true
}

// verifiedProviderSourceFreshInDB preserves the self-healing checks that run
// below the verified-source fast path. A matching filesystem signature cannot
// hide a missing active row, forced file-metadata reset, old parser data
// version, or project value that the current parser knows how to repair.
func (e *Engine) verifiedProviderSourceFreshInDB(ctx context.Context,
	agent parser.AgentType,
	source parser.SourceRef,
	wantSize, wantMtime int64,
) bool {
	path := providerDiscoveredPath(source)
	if path == "" {
		return false
	}
	project, dataVersion, storedSize, storedMtime, ok := e.writer.DB.GetSourceRepairStateByAgentPath(ctx, path, string(agent))
	if !ok || parser.NeedsProjectReparse(project) {
		return false
	}
	return storedSize == wantSize &&
		storedMtime == wantMtime &&
		dataVersion >= db.CurrentDataVersion()
}

func (e *Engine) verifiedLocalStatSupported(agent parser.AgentType) bool {
	factory, ok := e.writer.Sources().ProviderFactories[agent]
	return ok && factory != nil &&
		factory.Capabilities().Source.VerifiedLocalStat ==
			parser.CapabilitySupported
}

func (e *Engine) markVerifiedSourceSeen(agent parser.AgentType, path string) {
	if agent == "" || path == "" {
		return
	}
	path = filepath.Clean(path)
	key := sessionwrite.VerifiedSourceKey{Agent: agent, Path: path}
	e.verifiedSourceMu.Lock()
	defer e.verifiedSourceMu.Unlock()
	if e.verifiedSourceActivePass == 0 {
		return
	}
	record, ok := e.verifiedSources[key]
	if !ok {
		return
	}
	record.lastSeenPass = e.verifiedSourceActivePass
	e.verifiedSources[key] = record
}

// markVerifiedDiscoveredSources preserves trusted records for gateable sources
// present in the full pre-filter discovery set, including files omitted later
// by a quick-sync cutoff.
func (e *Engine) markVerifiedDiscoveredSources(files []parser.DiscoveredFile) {
	if e.writer.PathRewriter != nil {
		return
	}
	for _, file := range files {
		if e.verifiedLocalStatSupported(file.Agent) {
			e.markVerifiedSourceSeen(file.Agent, file.Path)
		}
	}
}

// invalidateVerifiedDiscoveredSource makes a concrete changed-path signal win
// over a matching stat signature. Only opted-in local providers allocate
// invalidation records.
func (e *Engine) invalidateVerifiedDiscoveredSource(file parser.DiscoveredFile) {
	if e.writer.PathRewriter != nil || !e.verifiedLocalStatSupported(file.Agent) {
		return
	}
	e.invalidateVerifiedSource(file.Agent, filepath.Clean(file.Path))
}

// codexSidecarSignature stats every session_index.jsonl that a Codex
// transcript's title lookup reads. The primary index fills the sidecar
// fields directly; alias-home indexes fold into one digest so a title
// written in a second home invalidates the trusted source like a rename in
// the primary home. A missing index contributes nothing; an index that is
// not a regular file or has no reliable change time fails closed. The
// second result is the newest mtime across every index, matching
// parser.CodexEffectiveMtime.
func codexSidecarSignature(path string, metadata codex.CodexMetadata) (sessionwrite.VerifiedSourceSignature, int64, bool) {
	sig := sessionwrite.VerifiedSourceSignature{}
	indexPaths := metadata.IndexPaths(path)
	if len(indexPaths) == 0 {
		return sig, 0, true
	}
	aliasDigest := fnv.New64a()
	aliasSeen := false
	latest := int64(0)
	for i, indexPath := range indexPaths {
		info, err := os.Stat(indexPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return sessionwrite.VerifiedSourceSignature{}, 0, false
		}
		changeTime, reliable := filestat.ChangeTime(indexPath, info)
		if !reliable {
			return sessionwrite.VerifiedSourceSignature{}, 0, false
		}
		inode, device := filestat.Identity(indexPath, info)
		latest = max(latest, info.ModTime().UnixNano())
		if i == 0 {
			sig.SidecarSize = info.Size()
			sig.SidecarMtime = info.ModTime().UnixNano()
			sig.SidecarInode = inode
			sig.SidecarDevice = device
			sig.SidecarChangeTime = changeTime
			continue
		}
		aliasSeen = true
		var buf [8 * 5]byte
		for j, v := range []int64{
			info.Size(), info.ModTime().UnixNano(), inode, device, changeTime,
		} {
			binary.LittleEndian.PutUint64(buf[j*8:], uint64(v))
		}
		_, _ = aliasDigest.Write([]byte(indexPath))
		_, _ = aliasDigest.Write(buf[:])
	}
	if aliasSeen {
		sig.SidecarAliases = aliasDigest.Sum64()
	}
	return sig, latest, true
}

// claudeSubagentMetaSidecarSignature stats a Claude subagent transcript's
// sibling agent-*.meta.json sidecar and, when continuation siblings exist,
// folds the combined parser.ClaudeSubagentMetaStatHash into SidecarAliases so
// a late-arriving, edited, or deleted sidecar invalidates in-memory
// verified-source trust without changing the transcript's own mtime or content
// hash. Non-regular files or unreliable change times fail closed.
func claudeSubagentMetaSidecarSignature(ctx context.Context, path string) (sessionwrite.VerifiedSourceSignature, bool) {
	metaPaths, err := claude.ClaudeSubagentMetaPaths(ctx, path)
	if err != nil {
		return sessionwrite.VerifiedSourceSignature{}, false
	}
	if len(metaPaths) == 0 {
		return sessionwrite.VerifiedSourceSignature{}, true
	}
	sig := sessionwrite.VerifiedSourceSignature{}
	if info, err := os.Stat(metaPaths[0]); err == nil {
		if !info.Mode().IsRegular() {
			return sessionwrite.VerifiedSourceSignature{}, false
		}
		changeTime, reliable := filestat.ChangeTime(metaPaths[0], info)
		if !reliable {
			return sessionwrite.VerifiedSourceSignature{}, false
		}
		inode, device := filestat.Identity(metaPaths[0], info)
		sig = sessionwrite.VerifiedSourceSignature{
			SidecarSize:       info.Size(),
			SidecarMtime:      info.ModTime().UnixNano(),
			SidecarInode:      inode,
			SidecarDevice:     device,
			SidecarChangeTime: changeTime,
			SidecarAliases:    1,
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return sessionwrite.VerifiedSourceSignature{}, false
	}
	if len(metaPaths) > 1 {
		digest := claude.ClaudeSubagentMetaStatHash(ctx, path)
		if digest == 0 {
			return sessionwrite.VerifiedSourceSignature{}, false
		}
		if digest <= 1 {
			digest += 2
		}
		sig.SidecarAliases = digest
	}
	return sig, true
}
