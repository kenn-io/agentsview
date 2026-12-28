package junie

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

type junieSourceSet struct {
	sourceset.JSONLSourceSet
	indexCache *junieIndexCache
}

var errInvalidJunieIndex = errors.New("invalid Junie index")

type junieIndexSummary struct {
	ProjectDir string `json:"projectDir,omitempty"`
	TaskName   string `json:"taskName,omitempty"`
	CreatedAt  int64  `json:"createdAt,omitempty"`
	UpdatedAt  int64  `json:"updatedAt,omitempty"`
}

type junieCachedSummary struct {
	hash    string
	summary junieIndexSummary
	present bool
}

type junieRootState struct {
	watchSummaries  map[string]junieIndexSummary
	activeSummaries map[string]junieIndexSummary
	parseSummaries  map[string]junieCachedSummary
}

type junieIndexCache struct {
	mu    sync.Mutex
	roots map[string]*junieRootState
}

func (c *junieIndexCache) stateLocked(root string) *junieRootState {
	root = filepath.Clean(root)
	if c.roots == nil {
		c.roots = make(map[string]*junieRootState)
	}
	state := c.roots[root]
	if state == nil {
		state = &junieRootState{}
		c.roots[root] = state
	}
	return state
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	indexCache := new(junieIndexCache)
	return sourceset.NewSourceSetFactory(
		def,
		junieProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return newJunieSourceSetWithCache(cfg.Roots, indexCache)
		},
	)
}

func newJunieSourceSetWithCache(
	roots []string, indexCache *junieIndexCache,
) junieSourceSet {
	return junieSourceSet{
		JSONLSourceSet: sourceset.NewDirectoryJSONLSourceSet(parser.AgentJunie, roots,
			sourceset.WithPrepareDiscovery(indexCache.prepareDiscovery),
			sourceset.WithIncludePath(func(_, path string) bool {
				return filepath.Base(path) == "events.jsonl"
			}),
			sourceset.WithSessionIDFromPath(func(_, path string) string {
				return filepath.Base(filepath.Dir(path))
			}),
			sourceset.WithParseFile(indexCache.parseFile),
			sourceset.WithForceReplace(),
		).JSONLSourceSet,
		indexCache: indexCache,
	}
}

func (s junieSourceSet) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	lookup := s.JSONLSourceSet
	lookup.Options.PrepareDiscovery = nil
	source, found, err := lookup.FindSource(ctx, req)
	if err != nil || !found {
		return source, found, err
	}
	src, ok := source.Opaque.(sourceset.JSONLSource)
	if !ok {
		return parser.SourceRef{}, false, errors.New("junie source path unavailable")
	}
	indexPath := filepath.Join(filepath.Dir(filepath.Dir(src.Path)), "index.jsonl")
	snapshot, present, err := loadJunieIndexSnapshot(ctx, indexPath, openJunieRoot)
	if err != nil {
		return parser.SourceRef{}, false, err
	}
	if !present {
		snapshot = make(map[string]junieIndexSummary)
	}
	s.indexCache.setActiveSnapshot(indexPath, snapshot)
	return source, true, nil
}

func (s junieSourceSet) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	root, indexPath, ok := s.indexPath(req.Path)
	if !ok {
		return s.JSONLSourceSet.SourcesForChangedPath(ctx, req)
	}
	changedIDs, snapshot, _, err := s.indexCache.indexChange(ctx, indexPath)
	if err != nil {
		return nil, err
	}
	sources, err := s.sourcesForSessionIDs(root, changedIDs)
	if err != nil {
		return nil, err
	}
	if snapshot != nil {
		s.indexCache.mu.Lock()
		state := s.indexCache.stateLocked(root)
		state.watchSummaries = snapshot
		state.activeSummaries = snapshot
		s.indexCache.mu.Unlock()
	}
	// ponytail: failed metadata-only syncs wait for the next full sync or
	// transcript write; compare against the archive if faster retries are needed.
	return sources, nil
}

func (s junieSourceSet) ChangedPathRelevance(
	ctx context.Context, req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	_, indexPath, ok := s.indexPath(req.Path)
	if !ok {
		return parser.ChangedPathUnclassified, nil
	}
	changedIDs, snapshot, hasBaseline, err := s.indexCache.indexChange(ctx, indexPath)
	// A fresh provider can't tell whether an empty index removed session metadata.
	if err != nil || (snapshot != nil && !hasBaseline) {
		return parser.ChangedPathUnclassified, err
	}
	if len(changedIDs) == 0 {
		return parser.ChangedPathNonData, nil
	}
	return parser.ChangedPathDataBearing, nil
}

func (s junieSourceSet) indexPath(path string) (string, string, bool) {
	for _, root := range s.Roots {
		indexPath := filepath.Join(root, "index.jsonl")
		if parser.SamePath(path, indexPath) {
			return root, indexPath, true
		}
	}
	return "", "", false
}

func (s junieSourceSet) sourcesForSessionIDs(
	root string, sessionIDs []string,
) ([]parser.SourceRef, error) {
	sources := make([]parser.SourceRef, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		path := filepath.Join(root, sessionID, "events.jsonl")
		if !sourceset.IsDirectoryJSONLPath(root, path) {
			continue
		}
		dirPath := filepath.Dir(path)
		dirInfo, err := os.Lstat(dirPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("stat Junie session directory %s: %w", dirPath, err)
			}
			continue
		}
		if !dirInfo.IsDir() {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("stat Junie event stream %s: %w", path, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		source, ok := s.SourceRef(root, path, info)
		if !ok {
			continue
		}
		sources = append(sources, source)
	}
	return sources, nil
}

// indexChange compares the current index without consuming the watcher baseline.
func (c *junieIndexCache) indexChange(
	ctx context.Context, indexPath string,
) ([]string, map[string]junieIndexSummary, bool, error) {
	current, present, err := loadJunieIndexSnapshot(ctx, indexPath, openJunieRoot)
	if err != nil || !present {
		// A missing index is not a replacement snapshot during watcher updates.
		return nil, nil, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var previous map[string]junieIndexSummary
	if state := c.roots[filepath.Dir(indexPath)]; state != nil {
		previous = state.watchSummaries
	}
	return changedJunieSummaryIDs(previous, current), current, previous != nil, nil
}

func (s junieSourceSet) Fingerprint(
	ctx context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := source.Opaque.(sourceset.JSONLSource)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("junie source path unavailable")
	}
	f, err := openJunieEventStream(src.Path, openJunieRoot)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("open %s: %w", src.Path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	inode, device := parser.SourceFileIdentity(info)
	h := sha256.New()
	n, err := io.Copy(h, ctxio.Reader{Context: ctx, Reader: f})
	parser.RecordContentRead(ctx, n)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("hash %s: %w", src.Path, err)
	}
	fingerprint := parser.SourceFingerprint{
		Key:  parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path),
		Hash: hex.EncodeToString(h.Sum(nil)),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
		Inode: inode, Device: device,
	}

	indexPath := filepath.Join(filepath.Dir(filepath.Dir(src.Path)), "index.jsonl")
	sessionID := filepath.Base(filepath.Dir(src.Path))
	summary, present, err := s.indexCache.activeSummary(ctx, indexPath, sessionID)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if present {
		// Scope shared index metadata to this session so one summary update does not
		// invalidate every transcript under the Junie root.
		// Match the v1 encoding used by existing source fingerprints.
		data, err := json.Marshal(summary,
			json.OmitZeroStructFields(true),
			jsontext.EscapeForHTML(true),
			jsontext.EscapeForJS(true),
			jsontext.AllowInvalidUTF8(true),
		)
		if err != nil {
			return parser.SourceFingerprint{}, fmt.Errorf("marshal Junie index summary: %w", err)
		}
		sum := sha256.Sum256([]byte(fingerprint.Hash + "\x00" + string(data)))
		fingerprint.Hash = hex.EncodeToString(sum[:])
	}
	s.indexCache.rememberParseSummary(src.Path, fingerprint.Hash, summary, present)
	return fingerprint, nil
}

func changedJunieSummaryIDs(
	previous, current map[string]junieIndexSummary,
) []string {
	changed := make([]string, 0)
	for sessionID, summary := range current {
		if previous[sessionID] != summary {
			changed = append(changed, sessionID)
		}
	}
	for sessionID := range previous {
		if _, present := current[sessionID]; !present {
			changed = append(changed, sessionID)
		}
	}
	sort.Strings(changed)
	return changed
}

func (c *junieIndexCache) prepareDiscovery(ctx context.Context, preparation sourceset.JSONLDiscoveryPreparation) error {
	root := preparation.Root
	indexPath := filepath.Join(root, "index.jsonl")
	snapshot, present, err := loadJunieIndexSnapshot(ctx, indexPath, openJunieRoot)
	if err != nil {
		if !errors.Is(err, errInvalidJunieIndex) {
			return err
		}
		// Keep the last complete snapshot. A root without one will fail
		// its own fingerprint reads without blocking healthy roots.
		log.Printf("Junie index refresh: %v", err)
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.stateLocked(root)
	if !present {
		snapshot = map[string]junieIndexSummary{}
	}
	if preparation.FullRoot {
		state.watchSummaries = snapshot
	}
	state.activeSummaries = snapshot
	return nil
}

func (c *junieIndexCache) activeSummary(
	ctx context.Context, indexPath, sessionID string,
) (junieIndexSummary, bool, error) {
	root := filepath.Dir(indexPath)
	c.mu.Lock()
	state := c.stateLocked(root)
	snapshot := state.activeSummaries
	c.mu.Unlock()

	if snapshot == nil {
		loaded, present, err := loadJunieIndexSnapshot(ctx, indexPath, openJunieRoot)
		if err != nil {
			return junieIndexSummary{}, false, err
		}
		if !present {
			loaded = map[string]junieIndexSummary{}
		}
		c.mu.Lock()
		state = c.stateLocked(root)
		if state.activeSummaries == nil {
			state.activeSummaries = loaded
		}
		snapshot = state.activeSummaries
		c.mu.Unlock()
	}

	summary, present := snapshot[sessionID]
	return summary, present, nil
}

func (c *junieIndexCache) setActiveSnapshot(
	indexPath string, snapshot map[string]junieIndexSummary,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.stateLocked(filepath.Dir(indexPath))
	state.activeSummaries = snapshot
}

func (c *junieIndexCache) rememberParseSummary(
	path, hash string, summary junieIndexSummary, present bool,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.stateLocked(filepath.Dir(filepath.Dir(path)))
	if state.parseSummaries == nil {
		state.parseSummaries = make(map[string]junieCachedSummary)
	}
	state.parseSummaries[path] = junieCachedSummary{
		hash: hash, summary: summary, present: present,
	}
}

func (c *junieIndexCache) parseSummary(
	ctx context.Context, path, hash string,
) (junieIndexSummary, bool, error) {
	root := filepath.Dir(filepath.Dir(path))
	c.mu.Lock()
	cached, ok := c.stateLocked(root).parseSummaries[path]
	c.mu.Unlock()
	if ok && cached.hash == hash {
		return cached.summary, cached.present, nil
	}
	indexPath := filepath.Join(root, "index.jsonl")
	return c.activeSummary(ctx, indexPath, filepath.Base(filepath.Dir(path)))
}

func loadJunieIndexSnapshot(
	ctx context.Context, path string, openRoot junieRootOpener,
) (map[string]junieIndexSummary, bool, error) {
	root, err := openRoot(filepath.Dir(path))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open Junie index root %s: %w", path, err)
	}
	defer root.Close()

	name := filepath.Base(path)
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("stat Junie index %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("junie index %s is not a regular file", path)
	}
	f, err := openJuniePinnedFile(root, name, info)
	if err != nil {
		return nil, false, fmt.Errorf("open Junie index %s: %w", path, err)
	}
	defer f.Close()

	summaries := make(map[string]junieIndexSummary)
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	lineNumber := 0
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		lineNumber++
		if err := parser.ContextErrEvery(ctx, lineNumber); err != nil {
			return nil, false, err
		}
		if !gjson.Valid(line) {
			return nil, false, fmt.Errorf("%w %s: invalid JSON at line %d", errInvalidJunieIndex, path, lineNumber)
		}
		sessionID := gjson.Get(line, "sessionId").Str
		if sessionID == "" {
			return nil, false, fmt.Errorf("%w %s: missing sessionId at line %d", errInvalidJunieIndex, path, lineNumber)
		}
		summaries[sessionID] = parseJunieIndexSummary(line)
	}
	if err := lr.Err(); err != nil {
		return nil, false, fmt.Errorf("reading Junie index %s: %w", path, err)
	}
	if lr.SkippedLines() > 0 {
		return nil, false, fmt.Errorf("%w %s: record exceeds %d bytes", errInvalidJunieIndex, path, parser.MaxLineSize)
	}
	return summaries, true, nil
}

func parseJunieIndexSummary(line string) junieIndexSummary {
	summary := parseJunieSessionSummary(line)
	var createdAt, updatedAt int64
	if !summary.createdAt.IsZero() {
		createdAt = summary.createdAt.UnixMilli()
	}
	if !summary.updatedAt.IsZero() {
		updatedAt = summary.updatedAt.UnixMilli()
	}
	return junieIndexSummary{
		ProjectDir: summary.projectDir,
		TaskName:   summary.taskName,
		CreatedAt:  createdAt,
		UpdatedAt:  updatedAt,
	}
}

func (c *junieIndexCache) parseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	indexSummary, present, err := c.parseSummary(ctx, path, req.Fingerprint.Hash)
	if err != nil {
		return nil, nil, err
	}
	summary := junieSessionSummary{}
	if present {
		summary = indexSummary.sessionSummary()
	}
	sess, msgs, err := parseJunieSessionWithSummary(
		ctx, path, req.Machine, summary, present, openJunieRoot,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	return []parser.ParseResult{{Session: *sess, Messages: msgs, UsageEvents: sess.UsageEvents}}, nil, nil
}

func junieProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.ChangedPathRelevance = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
		},
	}
}
