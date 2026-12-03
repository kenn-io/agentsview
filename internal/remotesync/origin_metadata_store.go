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
	Version             int                                         `json:"version"`
	HasDB               bool                                        `json:"has_db,omitempty"`
	DatabaseID          string                                      `json:"database_id,omitempty"`
	SnapshotRevision    int64                                       `json:"snapshot_revision,omitempty"`
	ObservationRevision int64                                       `json:"observation_revision,omitempty"`
	TouchID             int64                                       `json:"touch_id,omitempty"`
	TouchChangeRevision int64                                       `json:"touch_change_revision,omitempty"`
	AppliedDigest       string                                      `json:"applied_digest,omitempty"`
	Sessions            map[string]db.RemoteOriginSessionIdentity   `json:"sessions,omitempty"`
	Paths               map[string]db.RemoteOriginPathIdentity      `json:"paths,omitempty"`
	Touches             map[string][]db.RemoteOriginRepositoryTouch `json:"touches,omitempty"`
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
	fmt.Fprintf(h, "%d|%t|%s|%d|%d|%d|%d|",
		c.Version, c.HasDB, c.DatabaseID,
		c.SnapshotRevision, c.ObservationRevision, c.TouchID, c.TouchChangeRevision)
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
		if resp.Full {
			clear(c.Sessions)
			clear(c.Touches)
			// Keep resolved paths from prior live probes only if not replaced.
			clear(c.Paths)
		}
		c.DatabaseID = resp.DatabaseID
		c.SnapshotRevision = resp.SnapshotRevision
		c.ObservationRevision = resp.ObservationRevision
		c.TouchID = resp.TouchID
		c.TouchChangeRevision = resp.TouchChangeRevision
		for _, id := range resp.SessionDeletes {
			delete(c.Sessions, id)
			delete(c.Touches, id)
		}
		for _, sess := range resp.Sessions {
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
			key := normalizeCachePathKey(item.Path)
			if key == "" {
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
	after := c.digest()
	return delta, after != before
}

func (c *originMetadataCache) fullApply() db.RemoteOriginMetadataApply {
	if c == nil {
		return db.RemoteOriginMetadataApply{}
	}
	out := db.RemoteOriginMetadataApply{
		Sessions:       make([]db.RemoteOriginSessionIdentity, 0, len(c.Sessions)),
		PathIdentities: maps.Clone(c.Paths),
	}
	for _, id := range slices.Sorted(maps.Keys(c.Sessions)) {
		out.Sessions = append(out.Sessions, c.Sessions[id])
	}
	for _, id := range slices.Sorted(maps.Keys(c.Touches)) {
		out.RepositoryTouches = append(out.RepositoryTouches, c.Touches[id]...)
	}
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
	return &originMetadataLookup{cache: c}
}

type originMetadataLookup struct {
	cache *originMetadataCache
}

func (l *originMetadataLookup) SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := l.cache.Sessions[rawSessionID]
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
	for _, item := range items {
		if item.MessageOrdinal == ordinal && item.CallIndex == callIndex && item.ToolUseID == toolUseID {
			return item.RepositoryTouches, true
		}
		if toolUseID != "" && item.ToolUseID == toolUseID && item.CallIndex == callIndex {
			idMatches = append(idMatches, item)
		}
	}
	if len(idMatches) == 1 {
		return idMatches[0].RepositoryTouches, true
	}
	return nil, false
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

// collectUncachedMirrorPaths parses a bounded set of mirrored session files
// locally (with filesystem discovery disabled) to extract remote working
// directories and Claude/Codex tool-call touch locations not yet present in
// cache. Used only when a remote host has no local SQLite archive of its own.
func collectUncachedMirrorPaths(
	ctx context.Context,
	host string,
	targets TargetSet,
	mirrorRoot string,
	changedRelPaths []string,
	cache *originMetadataCache,
) []string {
	layout, err := newImportLayout(targets, mirrorRoot)
	if err != nil {
		return nil
	}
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
	lookup := &originMetadataLookup{cache: cache}
	var paths []string
	addPath := func(raw string) {
		key := normalizeCachePathKey(raw)
		if key == "" {
			return
		}
		if _, ok := lookup.PathIdentity(key); ok {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		paths = append(paths, key)
	}

	parseCtx := parser.WithoutFilesystemProjectDiscovery(ctx)
	for agent, dirs := range layout.engineDirs {
		if len(dirs) == 0 {
			continue
		}
		provider, ok := parser.NewProvider(agent, parser.ProviderConfig{
			Roots:        dirs,
			MetadataDirs: layout.metadataDirs[agent],
			Machine:      host,
			PathRewriter: layout.paths.pathRewriter(),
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
				return paths
			}
			if changedSet != nil {
				if _, hit := changedSet[filepath.Clean(src.DisplayPath)]; !hit {
					if _, hitFP := changedSet[filepath.Clean(src.FingerprintKey)]; !hitFP {
						continue
					}
				}
			}
			if src.CwdResolution.State == parser.SourceCwdResolved && src.CwdResolution.Path != "" {
				addPath(src.CwdResolution.Path)
			}
			outcome, parseErr := provider.Parse(parseCtx, parser.ParseRequest{
				Source:  src,
				Machine: host,
			})
			if parseErr != nil {
				continue
			}
			for _, res := range outcome.Results {
				sess := res.Result.Session
				if cache.HasDB && len(cache.Sessions) > 0 {
					if _, known := cache.Sessions[sess.ID]; known {
						continue
					}
				}
				if sess.Cwd != "" {
					addPath(sess.Cwd)
				}
				if agent != parser.AgentClaude && agent != parser.AgentCodex {
					continue
				}
				for _, msg := range res.Result.Messages {
					for _, tc := range msg.ToolCalls {
						for _, loc := range syncpkg.RepositoryTouchLocations(sess.Cwd, db.ToolCall{
							FilePath:  tc.FilePath,
							InputJSON: tc.InputJSON,
						}) {
							addPath(loc)
						}
					}
				}
			}
		}
	}
	slices.Sort(paths)
	return paths
}
