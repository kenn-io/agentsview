package remotesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/atomicfile"
)

const originMetadataCacheVersion = 1

type originMetadataCache struct {
	Version               int                                         `json:"version"`
	HasDB                 bool                                        `json:"has_db,omitempty"`
	UsageOnly             bool                                        `json:"usage_only,omitempty"`
	MirrorScanned         bool                                        `json:"mirror_scanned,omitempty"`
	DatabaseID            string                                      `json:"database_id,omitempty"`
	SnapshotRevision      int64                                       `json:"snapshot_revision,omitempty"`
	SessionChangeRevision int64                                       `json:"session_change_revision,omitempty"`
	ObservationRevision   int64                                       `json:"observation_revision,omitempty"`
	TouchID               int64                                       `json:"touch_id,omitempty"`
	TouchChangeRevision   int64                                       `json:"touch_change_revision,omitempty"`
	AppliedDigest         string                                      `json:"applied_digest,omitempty"`
	Sessions              map[string]db.RemoteOriginSessionIdentity   `json:"sessions,omitempty"`
	Paths                 map[string]db.RemoteOriginPathIdentity      `json:"paths,omitempty"`
	Touches               map[string][]db.RemoteOriginRepositoryTouch `json:"touches,omitempty"`
}

func newOriginMetadataCache() *originMetadataCache {
	return &originMetadataCache{
		Version:  originMetadataCacheVersion,
		Sessions: make(map[string]db.RemoteOriginSessionIdentity),
		Paths:    make(map[string]db.RemoteOriginPathIdentity),
		Touches:  make(map[string][]db.RemoteOriginRepositoryTouch),
	}
}

func loadOriginMetadataCache(mirrorRoot string) *originMetadataCache {
	if mirrorRoot == "" {
		return newOriginMetadataCache()
	}
	data, err := os.ReadFile(mirrorOriginMetadataPath(mirrorRoot))
	if err != nil {
		return newOriginMetadataCache()
	}
	var loaded originMetadataCache
	if err := json.Unmarshal(data, &loaded); err != nil || loaded.Version != originMetadataCacheVersion {
		return newOriginMetadataCache()
	}
	if loaded.Sessions == nil {
		loaded.Sessions = make(map[string]db.RemoteOriginSessionIdentity)
	}
	if loaded.Paths == nil {
		loaded.Paths = make(map[string]db.RemoteOriginPathIdentity)
	}
	if loaded.Touches == nil {
		loaded.Touches = make(map[string][]db.RemoteOriginRepositoryTouch)
	}
	return &loaded
}

func saveOriginMetadataCache(mirrorRoot string, cache *originMetadataCache) error {
	if mirrorRoot == "" || cache == nil {
		return nil
	}
	cache.Version = originMetadataCacheVersion
	data, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("encode origin metadata cache: %w", err)
	}
	if err := atomicfile.WriteFile(mirrorOriginMetadataPath(mirrorRoot), data, atomicfile.WithPrivate()); err != nil {
		return fmt.Errorf("persist origin metadata cache: %w", err)
	}
	return nil
}

func (c *originMetadataCache) isEmpty() bool {
	return c == nil || (len(c.Sessions) == 0 && len(c.Paths) == 0 && len(c.Touches) == 0)
}

func (c *originMetadataCache) digest() string {
	if c == nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d|%t|%t|%s|%d|%d|%d|%d|%d|",
		c.Version, c.HasDB, c.UsageOnly, c.DatabaseID,
		c.SnapshotRevision, c.SessionChangeRevision,
		c.ObservationRevision, c.TouchID, c.TouchChangeRevision)
	for _, id := range slices.Sorted(maps.Keys(c.Sessions)) {
		b, _ := json.Marshal(c.Sessions[id])
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	for _, p := range slices.Sorted(maps.Keys(c.Paths)) {
		b, _ := json.Marshal(c.Paths[p])
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	for _, id := range slices.Sorted(maps.Keys(c.Touches)) {
		b, _ := json.Marshal(c.Touches[id])
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *originMetadataCache) merge(resp OriginMetadataResponse) (delta db.RemoteOriginMetadataApply, changed bool) {
	before := c.digest()
	c.HasDB = resp.HasDB
	if resp.HasDB {
		c.UsageOnly = resp.UsageOnly
		delta.SourceUsageOnly = resp.UsageOnly
		if resp.Full {
			clear(c.Sessions)
			clear(c.Touches)
			clear(c.Paths)
			c.MirrorScanned = false
		}
		c.DatabaseID = resp.DatabaseID
		c.SnapshotRevision = resp.SnapshotRevision
		c.SessionChangeRevision = resp.SessionChangeRevision
		c.ObservationRevision = resp.ObservationRevision
		c.TouchID = resp.TouchID
		c.TouchChangeRevision = resp.TouchChangeRevision
		for _, id := range resp.SessionDeletes {
			delete(c.Sessions, id)
			delete(c.Touches, id)
		}
		for _, sess := range resp.Sessions {
			sess.GitRemote = export.SanitizeGitRemoteForStorage(sess.GitRemote)
			c.Sessions[sess.SessionID] = sess
			delta.Sessions = append(delta.Sessions, sess)
		}
		if len(resp.RepositoryTouches) > 0 {
			bySession := make(map[string][]db.RemoteOriginRepositoryTouch)
			for _, touch := range resp.RepositoryTouches {
				bySession[touch.SessionID] = append(bySession[touch.SessionID], touch)
			}
			for sessionID, touches := range bySession {
				c.Touches[sessionID] = touches
				delta.RepositoryTouches = append(delta.RepositoryTouches, touches...)
			}
		}
	}
	if len(resp.PathIdentities) > 0 {
		delta.PathIdentities = make(map[string]db.RemoteOriginPathIdentity, len(resp.PathIdentities))
		for _, item := range resp.PathIdentities {
			item.GitRemote = export.SanitizeGitRemoteForStorage(item.GitRemote)
			key := normalizeCachePathKey(item.Path)
			if key == "" {
				continue
			}
			// Preserve saved evidence for a disappeared nested checkout rather
			// than overwriting it with a shallower ancestor repository.
			if existing, exists := c.Paths[key]; exists && existing.IsGitRepo &&
				isStrictRemoteAncestor(item.RootPath, existing.RootPath) {
				continue
			}
			c.Paths[key] = item
			delta.PathIdentities[key] = item
			if rootKey := normalizeCachePathKey(item.RootPath); rootKey != "" && rootKey != key {
				if _, exists := c.Paths[rootKey]; !exists || item.IsGitRepo {
					rootCopy := item
					rootCopy.Path = item.RootPath
					c.Paths[rootKey] = rootCopy
					delta.PathIdentities[rootKey] = rootCopy
				}
			}
		}
	}
	c.attachAuthoritativeCoverage(&delta)
	after := c.digest()
	return delta, after != before
}

func (c *originMetadataCache) attachAuthoritativeCoverage(apply *db.RemoteOriginMetadataApply) {
	if c == nil || apply == nil {
		return
	}
	apply.SourceUsageOnly = c.UsageOnly
	if len(c.Sessions) == 0 {
		return
	}
	apply.AuthoritativeSessionIDs = make(map[string]struct{}, len(c.Sessions))
	for id, sess := range c.Sessions {
		apply.AuthoritativeSessionIDs[id] = struct{}{}
		if fp := strings.TrimSpace(sess.FilePath); fp != "" {
			if apply.AuthoritativeFilePaths == nil {
				apply.AuthoritativeFilePaths = make(map[string]struct{})
			}
			apply.AuthoritativeFilePaths[fp] = struct{}{}
		}
	}
}

func mergeOriginApply(dst *db.RemoteOriginMetadataApply, src db.RemoteOriginMetadataApply) {
	if dst == nil {
		return
	}
	dst.SourceUsageOnly = dst.SourceUsageOnly || src.SourceUsageOnly
	if len(src.Sessions) > 0 {
		byID := make(map[string]int, len(dst.Sessions))
		for i, item := range dst.Sessions {
			byID[item.SessionID] = i
		}
		for _, item := range src.Sessions {
			if idx, ok := byID[item.SessionID]; ok {
				dst.Sessions[idx] = item
			} else {
				byID[item.SessionID] = len(dst.Sessions)
				dst.Sessions = append(dst.Sessions, item)
			}
		}
	}
	if len(src.RepositoryTouches) > 0 {
		replacedSessions := make(map[string]struct{})
		for _, item := range src.RepositoryTouches {
			replacedSessions[item.SessionID] = struct{}{}
		}
		kept := make([]db.RemoteOriginRepositoryTouch, 0, len(dst.RepositoryTouches)+len(src.RepositoryTouches))
		for _, item := range dst.RepositoryTouches {
			if _, replaced := replacedSessions[item.SessionID]; !replaced {
				kept = append(kept, item)
			}
		}
		kept = append(kept, src.RepositoryTouches...)
		dst.RepositoryTouches = kept
	}
	if len(src.PathIdentities) > 0 {
		if dst.PathIdentities == nil {
			dst.PathIdentities = make(map[string]db.RemoteOriginPathIdentity, len(src.PathIdentities))
		}
		maps.Copy(dst.PathIdentities, src.PathIdentities)
	}
	if len(src.AuthoritativeSessionIDs) > 0 {
		if dst.AuthoritativeSessionIDs == nil {
			dst.AuthoritativeSessionIDs = make(map[string]struct{}, len(src.AuthoritativeSessionIDs))
		}
		maps.Copy(dst.AuthoritativeSessionIDs, src.AuthoritativeSessionIDs)
	}
	if len(src.AuthoritativeFilePaths) > 0 {
		if dst.AuthoritativeFilePaths == nil {
			dst.AuthoritativeFilePaths = make(map[string]struct{}, len(src.AuthoritativeFilePaths))
		}
		maps.Copy(dst.AuthoritativeFilePaths, src.AuthoritativeFilePaths)
	}
}

func (c *originMetadataCache) fullApply() db.RemoteOriginMetadataApply {
	if c == nil {
		return db.RemoteOriginMetadataApply{}
	}
	out := db.RemoteOriginMetadataApply{
		SourceUsageOnly: c.UsageOnly,
		Sessions:        make([]db.RemoteOriginSessionIdentity, 0, len(c.Sessions)),
		PathIdentities:  maps.Clone(c.Paths),
	}
	for _, id := range slices.Sorted(maps.Keys(c.Sessions)) {
		out.Sessions = append(out.Sessions, c.Sessions[id])
	}
	for _, id := range slices.Sorted(maps.Keys(c.Touches)) {
		out.RepositoryTouches = append(out.RepositoryTouches, c.Touches[id]...)
	}
	c.attachAuthoritativeCoverage(&out)
	return out
}

func (c *originMetadataCache) pendingApply() bool {
	if c.isEmpty() {
		return false
	}
	return c.AppliedDigest != c.digest()
}

func (c *originMetadataCache) provider() syncpkg.OriginMetadataProvider {
	if c.isEmpty() {
		return nil
	}
	return newOriginMetadataLookup(c)
}

func newOriginMetadataLookup(c *originMetadataCache) *originMetadataLookup {
	lookup := &originMetadataLookup{cache: c}
	if c != nil && len(c.Sessions) > 0 {
		for _, sess := range c.Sessions {
			key := normalizeOriginFilePathKey(sess.FilePath)
			if key == "" {
				continue
			}
			if lookup.byFilePath == nil {
				lookup.byFilePath = make(map[string]db.RemoteOriginSessionIdentity)
			}
			lookup.byFilePath[key] = sess
		}
	}
	return lookup
}

type originMetadataLookup struct {
	cache      *originMetadataCache
	byFilePath map[string]db.RemoteOriginSessionIdentity
}

func (l *originMetadataLookup) SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := l.cache.Sessions[rawSessionID]
	return item, ok
}

func (l *originMetadataLookup) SessionIdentityByFilePath(remoteFilePath string) (db.RemoteOriginSessionIdentity, bool) {
	if len(l.byFilePath) == 0 {
		return db.RemoteOriginSessionIdentity{}, false
	}
	key := normalizeOriginFilePathKey(remoteFilePath)
	if key == "" {
		return db.RemoteOriginSessionIdentity{}, false
	}
	item, ok := l.byFilePath[key]
	return item, ok
}

func (l *originMetadataLookup) PathIdentity(remotePath string) (db.RemoteOriginPathIdentity, bool) {
	clean := normalizeCachePathKey(remotePath)
	if clean == "" {
		return db.RemoteOriginPathIdentity{}, false
	}
	if item, ok := l.cache.Paths[clean]; ok {
		return item, true
	}
	cur := clean
	for {
		parent, ok := remoteLookupParent(cur)
		if !ok {
			return db.RemoteOriginPathIdentity{}, false
		}
		if item, found := l.cache.Paths[parent]; found && item.IsGitRepo {
			return item, true
		}
		cur = parent
	}
}

func (l *originMetadataLookup) ToolCallTouches(
	rawSessionID string,
	ordinal, callIndex int,
	toolUseID string,
) ([]export.ProjectReference, bool) {
	items := l.cache.Touches[rawSessionID]
	if len(items) == 0 {
		return nil, false
	}
	var idMatches []db.RemoteOriginRepositoryTouch
	var posMatches []db.RemoteOriginRepositoryTouch
	for _, item := range items {
		if item.MessageOrdinal == ordinal && item.CallIndex == callIndex && item.ToolUseID == toolUseID {
			return item.RepositoryTouches, true
		}
		if toolUseID != "" && item.ToolUseID == toolUseID && item.CallIndex == callIndex {
			idMatches = append(idMatches, item)
		}
		if item.MessageOrdinal == ordinal && item.CallIndex == callIndex {
			posMatches = append(posMatches, item)
		}
	}
	if len(idMatches) == 1 {
		return idMatches[0].RepositoryTouches, true
	}
	// When the source archive is usage-only (opaque archive-salted tool_use_id)
	// or either side omits tool_use_id, fall back to an unambiguous
	// (message_ordinal, call_index) match without exposing raw identifiers.
	if len(posMatches) == 1 {
		candidate := posMatches[0]
		sourceOpaque := strings.HasPrefix(candidate.ToolUseID, "touch:")
		if l.cache.UsageOnly && (sourceOpaque || candidate.ToolUseID == "") ||
			sourceOpaque || candidate.ToolUseID == "" || toolUseID == "" {
			return candidate.RepositoryTouches, true
		}
	}
	return nil, false
}

func normalizeOriginFilePathKey(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	return strings.ReplaceAll(trimmed, `\`, "/")
}

func normalizeCachePathKey(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	for len(p) > 1 && (strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)) {
		if len(p) == 3 && p[1] == ':' {
			break
		}
		p = p[:len(p)-1]
	}
	return p
}

func isStrictRemoteAncestor(ancestor, descendant string) bool {
	anc := normalizeOriginFilePathKey(normalizeCachePathKey(ancestor))
	desc := normalizeOriginFilePathKey(normalizeCachePathKey(descendant))
	if anc == "" || desc == "" || anc == desc {
		return false
	}
	if anc == "/" {
		return strings.HasPrefix(desc, "/")
	}
	if strings.HasSuffix(anc, "/") {
		return strings.HasPrefix(desc, anc)
	}
	return strings.HasPrefix(desc, anc+"/")
}

func remoteLookupParent(p string) (string, bool) {
	idx := strings.LastIndexAny(p, `/\`)
	if idx < 0 {
		return "", false
	}
	if idx == 0 {
		if p == "/" {
			return "", false
		}
		return "/", true
	}
	if idx == 2 && p[1] == ':' {
		parent := p[:3]
		if parent == p {
			return "", false
		}
		return parent, true
	}
	return p[:idx], true
}

// collectMirrorOriginHints parses mirrored session files locally (with
// filesystem discovery disabled) to extract remote working directories and
// Claude/Codex tool-call touch locations that still need live resolution on
// the originating machine, along with call-location associations so idle
// catch-up on DB-less remotes can repair existing tool_calls rows.
//
// Only exact cache keys suppress probing (never ancestor matches) so nested
// checkouts are not masked by a parent repository. When revalidate is true,
// paths from changed transcripts are probed even if already cached so remote
// URL changes propagate to newly synced sessions while disappeared checkouts
// retain their previously cached identity.
func collectMirrorOriginHints(
	ctx context.Context,
	host string,
	targets TargetSet,
	mirrorRoot string,
	changedRelPaths []string,
	revalidate bool,
	cache *originMetadataCache,
) ([]string, []db.RemoteOriginCallLocations) {
	layout, err := newImportLayout(targets, mirrorRoot)
	if err != nil {
		return nil, nil
	}
	layout.paths.host = host
	rewriter := layout.paths.pathRewriter()

	var changedSet map[string]struct{}
	if len(changedRelPaths) > 0 {
		changedSet = make(map[string]struct{}, len(changedRelPaths))
		for _, rel := range changedRelPaths {
			if local, pathErr := safeLocalArchivePath(mirrorRoot, filepath.FromSlash(rel)); pathErr == nil {
				changedSet[filepath.Clean(local)] = struct{}{}
			}
		}
	}

	seen := make(map[string]struct{})
	lookup := newOriginMetadataLookup(cache)
	var paths []string
	var calls []db.RemoteOriginCallLocations
	addPath := func(raw string) {
		key := normalizeCachePathKey(raw)
		if key == "" {
			return
		}
		if !revalidate {
			if _, exact := cache.Paths[key]; exact {
				return
			}
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		paths = append(paths, key)
	}

	hostPrefix := host + ":"
	parseCtx := parser.WithoutFilesystemProjectDiscovery(ctx)
	for agent, dirs := range layout.engineDirs {
		if len(dirs) == 0 {
			continue
		}
		provider, ok := parser.NewProvider(agent, parser.ProviderConfig{
			Roots:        dirs,
			MetadataDirs: layout.metadataDirs[agent],
			Machine:      host,
			PathRewriter: rewriter,
		})
		if !ok {
			continue
		}
		sources, err := provider.Discover(parseCtx)
		if err != nil {
			continue
		}
		for _, src := range sources {
			if ctx.Err() != nil {
				return paths, calls
			}
			if changedSet != nil {
				if _, hit := changedSet[filepath.Clean(src.DisplayPath)]; !hit {
					if _, hitFP := changedSet[filepath.Clean(src.FingerprintKey)]; !hitFP {
						continue
					}
				}
			}
			outcome, parseErr := provider.Parse(parseCtx, parser.ParseRequest{
				Source:  src,
				Machine: host,
			})
			if parseErr != nil {
				if src.CwdResolution.State == parser.SourceCwdResolved && src.CwdResolution.Path != "" {
					addPath(src.CwdResolution.Path)
				}
				continue
			}
			anyUnknownSession := len(outcome.Results) == 0
			for _, res := range outcome.Results {
				sess := res.Result.Session
				_, knownSession := cache.Sessions[sess.ID]
				if !knownSession && sess.File.Path != "" {
					rewritten := rewriter(sess.File.Path)
					remoteFP := strings.TrimPrefix(rewritten, hostPrefix)
					if _, ok := lookup.SessionIdentityByFilePath(remoteFP); ok {
						knownSession = true
					}
				}
				if !knownSession {
					anyUnknownSession = true
					if sess.Cwd != "" {
						addPath(sess.Cwd)
					}
				}
				if agent != parser.AgentClaude && agent != parser.AgentCodex {
					continue
				}
				for _, msg := range res.Result.Messages {
					for callIdx, tc := range msg.ToolCalls {
						if _, hasTouch := lookup.ToolCallTouches(sess.ID, msg.Ordinal, callIdx, tc.ToolUseID); hasTouch {
							continue
						}
						locs := syncpkg.RepositoryTouchLocations(sess.Cwd, db.ToolCall{
							FilePath:  tc.FilePath,
							InputJSON: tc.InputJSON,
						})
						if len(locs) == 0 {
							continue
						}
						for _, loc := range locs {
							addPath(loc)
						}
						calls = append(calls, db.RemoteOriginCallLocations{
							SessionID:      sess.ID,
							MessageOrdinal: msg.Ordinal,
							CallIndex:      callIdx,
							ToolUseID:      tc.ToolUseID,
							Locations:      locs,
						})
					}
				}
			}
			if anyUnknownSession && src.CwdResolution.State == parser.SourceCwdResolved && src.CwdResolution.Path != "" {
				addPath(src.CwdResolution.Path)
			}
		}
	}
	slices.Sort(paths)
	return paths, calls
}
