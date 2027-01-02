package sessionwrite

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
)

// ProviderAgentSkipCacheKey prevents providers with overlapping roots or a
// shared on-disk format from inheriting another agent's cached source state.
// The path stays first so remote-cache path translation remains valid.
func ProviderAgentSkipCacheKey(key string, agent parser.AgentType) string {
	if key == "" || agent == "" {
		return key
	}
	return key + db.ProviderAgentSkipMarker + string(agent)
}

const SourceHashSkipMarker = "?source_hash="

// longerCopySkipMarker keys the entry of a file that lost to a longer copy.
const longerCopySkipMarker = "?longer_copy"

// AppendOnlyTranscripts reports whether an agent only ever adds to a session
// file, rewinds and compactions included, so that of two copies the one with
// more messages is the newer one. Other agents can drop messages from a file:
// VS Code Copilot when a prompt is edited, Oh My Pi when it discards a failed
// reply (discardEntryDurably in can1357/oh-my-pi at 197d70f47b60), and Codex
// when a rollout is migrated (rollout_migration.rs in openai/codex at
// f8cc658d4616). For Codex, KeepBetterCopy compares the ends instead.
//
// Checked in the producers' sources on 2026-12-25:
//   - Pi rewrites a file only to upgrade its version, which keeps all messages:
//     core/session-manager.ts in earendil-works/pi at 0c50accd9388.
//   - Qwen Code never rewrites a chat, and a rewind is a record:
//     services/chatRecordingService.ts in QwenLM/qwen-code at eca367e6527f.
//
// Rovo CLI is the exception: it has no public source, and its /prune command
// can trim a file. It is listed because it copies Rovo Dev sessions, and when
// one copy is deleted the other must not replace a longer archived history. A
// shorter rewrite of the archived file, or a copy from an earlier root, still
// replaces the archive.
func AppendOnlyTranscripts(agent parser.AgentType) bool {
	return agent == parser.AgentPi || agent == parser.AgentQwen || agent == parser.AgentRovo
}

// ComparesCopies reports whether copies of an agent's session file in several
// folders are compared, so that an older one does not replace the archive.
func ComparesCopies(agent parser.AgentType) bool {
	return AppendOnlyTranscripts(agent) || agent == parser.AgentCodex
}

// KeepBetterCopy marks a write of s to yield to a better copy. A migrated Codex
// rollout is shorter than a backup from before and still the newer one, so there
// the later end decides.
func KeepBetterCopy(s *db.Session) {
	if s.Agent == string(parser.AgentCodex) {
		s.KeepLaterCopy()
	} else {
		s.KeepLongerCopy()
	}
}

// keepLongerCopy marks a write of s to yield to a better copy, and reports
// whether the archive already holds one. A rebuild first compares the copies it
// reads with each other, so there it only notes the session.
func (w *Writer) keepLongerCopy(ctx context.Context, s *db.Session) (bool, error) {
	stored, err := w.historyStore().GetSessionFull(ctx, s.ID)
	if err == nil && stored != nil && w.fromEarlierRovoRoot(s, stored) {
		return false, nil
	}
	// Discovery ranks a labeled Codex run home before the other copies.
	if s.Agent == string(parser.AgentCodex) && s.FilePath != nil &&
		codex.CodexLabeledSource(w.Sources().AgentDirs[parser.AgentCodex], *s.FilePath) {
		return false, nil
	}
	KeepBetterCopy(s)
	if err != nil || stored == nil || !s.YieldsTo(*stored) {
		return false, err
	}
	if w.LongerArchived != nil {
		w.LongerArchived.Store(s.ID, nil)
	}
	return w.ArchiveStore == nil, nil
}

// fromEarlierRovoRoot reports whether s comes from a Rovo root configured
// before the root of the stored copy. Rovo's first root wins whatever its
// length, because /prune can shorten the session there. Both roots must be
// configured: a stored copy from a removed root keeps its longer history.
func (w *Writer) fromEarlierRovoRoot(s, stored *db.Session) bool {
	if s.Agent != string(parser.AgentRovo) || s.FilePath == nil || stored.FilePath == nil {
		return false
	}
	_, id, _ := strings.Cut(s.ID, "rovo:")
	var copies []string
	for _, root := range w.Sources().AgentDirs[parser.AgentRovo] {
		path := filepath.Join(root, id, "session_context.json")
		if w.PathRewriter != nil {
			path = w.PathRewriter(path)
		}
		copies = append(copies, path)
	}
	incoming := slices.Index(copies, *s.FilePath)
	return incoming >= 0 && incoming < slices.Index(copies, *stored.FilePath)
}

// LongerCopySkipKey carries the size as a source hash, so an entry for another
// size of the file is replaced.
func LongerCopySkipKey(path string, agent parser.AgentType, size int64) string {
	return ProviderAgentSkipCacheKey(path, agent) + longerCopySkipMarker +
		SourceHashSkipMarker + strconv.FormatInt(size, 10)
}

// CacheLongerCopyKept remembers a file whose session has a longer copy in the
// archive. No stored row has its path, so the checks that compare a file with
// its row would parse it again on every pass.
func (w *Writer) CacheLongerCopyKept(pw PendingWrite) {
	file := pw.Sess.File
	info, err := os.Stat(file.Path)
	// The parsed time and size also cover the metadata file next to a Qwen Code
	// subagent's transcript, so they can exceed those of the transcript. Lower
	// ones mean that the transcript changed after it was read.
	if err != nil || info.ModTime().UnixNano() > file.Mtime || info.Size() > file.Size {
		return
	}
	w.CacheSkip(LongerCopySkipKey(file.Path, pw.Sess.Agent, info.Size()), info.ModTime().UnixNano())
}

// NormalizeSourceHashSkipCache performs the one archive-sized pass needed to
// repair legacy duplicate source-hash entries and build the watcher-time
// sibling index. A family with multiple hashed keys is ambiguous: same-mtime
// rewrites are why the hash exists, so no stored key can safely be called
// current. Drop that family so the source reparses once and establishes a
// trustworthy key.
func NormalizeSourceHashSkipCache(
	cache map[string]int64, fingerprints map[string]string,
) (map[string]string, map[string]struct{}) {
	index := make(map[string]string)
	counts := make(map[string]int)
	ambiguous := make(map[string]struct{})
	for path := range cache {
		base, _, hashed := strings.Cut(path, SourceHashSkipMarker)
		if !hashed {
			continue
		}
		counts[base]++
		if counts[base] == 1 {
			index[base] = path
		}
	}
	for path := range cache {
		base, _, hashed := strings.Cut(path, SourceHashSkipMarker)
		if hashed && counts[base] > 1 {
			delete(cache, path)
			ambiguous[base] = struct{}{}
			if fingerprints != nil {
				delete(fingerprints, path)
			}
		}
	}
	for base := range index {
		delete(cache, base)
		if fingerprints != nil {
			delete(fingerprints, base)
		}
		if counts[base] > 1 {
			delete(index, base)
		}
	}
	return index, ambiguous
}

// CacheSkip records a file so it won't be retried until its mtime changes.
// It finds an older entry of the same source through SkipHashKeys and never
// scans the cache, so a watcher event costs the same in every archive.
func (w *Writer) CacheSkip(
	path string, mtime int64, sourceFingerprint ...string,
) {
	w.SkipMu.Lock()
	old, exists := w.SkipCache[path]
	previousSize, previouslyDirty := len(w.SkipCache), w.SkipCacheDirty
	w.RemoveSkipHashSiblingsLocked(path)
	if !exists || old != mtime {
		w.SkipCacheDirty = true
	}
	w.SkipCache[path] = mtime
	if exists && old == mtime && len(w.SkipCache) == previousSize {
		w.SkipCacheDirty = previouslyDirty
	}
	if base, _, hashed := strings.Cut(path, SourceHashSkipMarker); hashed {
		w.SkipHashKeys[base] = path
	}
	fingerprint := ""
	if len(sourceFingerprint) > 0 {
		fingerprint = sourceFingerprint[0]
	}
	if fingerprint != "" {
		if w.SkipFingerprints == nil {
			w.SkipFingerprints = make(map[string]string)
		}
		w.SkipFingerprints[path] = fingerprint
	} else if w.SkipFingerprints != nil {
		delete(w.SkipFingerprints, path)
	}
	w.SkipMu.Unlock()
}

func (w *Writer) RemoveSkipHashSiblingsLocked(path string) {
	before := len(w.SkipCache)
	defer func() { w.SkipCacheDirty = w.SkipCacheDirty || len(w.SkipCache) != before }()
	if w.SkipHashKeys == nil {
		w.SkipHashKeys, _ = NormalizeSourceHashSkipCache(
			w.SkipCache, w.SkipFingerprints,
		)
	}
	base, _, hasHash := strings.Cut(path, SourceHashSkipMarker)
	if !hasHash {
		if sibling, ok := w.SkipHashKeys[path]; ok {
			delete(w.SkipCache, sibling)
			delete(w.SkipFingerprints, sibling)
			delete(w.SkipHashKeys, path)
		}
		return
	}
	delete(w.SkipCache, base)
	delete(w.SkipFingerprints, base)
	if sibling, ok := w.SkipHashKeys[base]; ok {
		delete(w.SkipCache, sibling)
		delete(w.SkipFingerprints, sibling)
		delete(w.SkipHashKeys, base)
	}
}
