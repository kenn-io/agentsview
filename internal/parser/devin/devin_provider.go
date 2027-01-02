package devin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return devinProviderFactory{def: parser.CloneAgentDef(def)}
}

type devinProviderFactory struct {
	def parser.AgentDef
}

func (f devinProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f devinProviderFactory) Capabilities() parser.Capabilities {
	return devinProviderCapabilities()
}

func (f devinProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &devinProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    devinProviderCapabilities(),
		Config:  cfg,
		sources: newDevinSourceSet(cfg.Roots),
	}
}

type devinProvider struct {
	parser.ProviderBase
	sources devinSourceSet
}

func (p *devinProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *devinProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *devinProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *devinProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *devinProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *devinProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *devinProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *devinProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", parser.AgentDevin)
	}
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	results, err := parseDevinSessionResults(ctx, src.DBPath, src.SessionID, machine)
	if errors.Is(err, sql.ErrNoRows) {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if transcriptErr, ok := errors.AsType[*devinTranscriptError](err); ok {
		return parser.ParseOutcome{}, transcriptErr
	}
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 {
		// An empty message-node fallback leaves the source row present.
		// Skip it without treating any archived transcript as missing.
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	outcomes := make([]parser.ParseResultOutcome, 0, len(results))
	for _, res := range results {
		if req.Fingerprint.Hash != "" {
			res.Session.File.Hash = req.Fingerprint.Hash
		}
		outcomes = append(outcomes, parser.ParseResultOutcome{
			Result:      res,
			DataVersion: parser.DataVersionCurrent,
		})
	}
	return parser.ParseOutcome{
		Results:           outcomes,
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

type devinSource struct {
	Root      string
	DBPath    string
	SessionID string
}

type devinSourceSet struct {
	roots []string
}

func newDevinSourceSet(roots []string) devinSourceSet {
	return devinSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s devinSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dbPath := devinDBPath(root)
		if dbPath == "" {
			continue
		}
		metas, err := ListDevinSessionMeta(ctx, dbPath)
		if err != nil {
			return nil, err
		}
		for _, meta := range metas {
			parser.AddJSONLSource(s.newSourceRefWithMTime(root, dbPath, meta.RawSessionID, meta.FileMtime), &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s devinSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dbPath := devinDBPath(root)
		if dbPath == "" {
			continue
		}
		if err := ForEachDevinSessionMeta(ctx, dbPath, func(meta DevinSessionMeta) error {
			return yield(s.newSourceRefWithMTime(root, dbPath, meta.RawSessionID, meta.FileMtime))
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s devinSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*2)
	for _, root := range s.roots {
		cliRoot := filepath.Join(root, "cli")
		roots = append(roots,
			parser.WatchRoot{
				Path:         cliRoot,
				Recursive:    false,
				IncludeGlobs: []string{devinDBFilename, devinDBFilename + "-*"},
				DebounceKey:  string(parser.AgentDevin) + ":db:" + root,
			},
			parser.WatchRoot{
				Path:         filepath.Join(cliRoot, "transcripts"),
				Recursive:    false,
				IncludeGlobs: []string{"*.json"},
				DebounceKey:  string(parser.AgentDevin) + ":transcripts:" + root,
			},
		)
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s devinSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, filepath.Join(root, "cli")) && !parser.SamePath(req.WatchRoot, filepath.Join(root, "cli", "transcripts")) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []parser.SourceRef{ref}, nil
		}
		if dbPath, ok := s.dbPathForEvent(root, req.Path); ok {
			metas, err := ListDevinSessionMeta(ctx, dbPath)
			if err != nil {
				return nil, err
			}
			sources := make([]parser.SourceRef, 0, len(metas))
			seen := make(map[string]struct{}, len(metas))
			for _, meta := range metas {
				parser.AddJSONLSource(s.newSourceRefWithMTime(root, dbPath, meta.RawSessionID, meta.FileMtime), &sources, seen)
			}
			for _, path := range req.StoredSourcePaths {
				ref, ok := s.sourceRef(root, path, true)
				if !ok {
					continue
				}
				src := ref.Opaque.(devinSource)
				if !parser.SamePath(src.DBPath, dbPath) {
					continue
				}
				parser.AddJSONLSource(ref, &sources, seen)
			}
			parser.SortJSONLSources(sources)
			return sources, nil
		}
		if sessionID, ok := s.transcriptSessionIDForEvent(root, req.Path); ok {
			if ref, ok, err := s.findByRawSessionID(ctx, root, sessionID, false); err != nil {
				return nil, err
			} else if ok {
				return []parser.SourceRef{ref}, nil
			}
			for _, path := range req.StoredSourcePaths {
				ref, ok := s.sourceRef(root, path, true)
				if !ok {
					continue
				}
				src := ref.Opaque.(devinSource)
				if src.SessionID == sessionID {
					return []parser.SourceRef{ref}, nil
				}
			}
		}
	}
	return nil, nil
}

func (s devinSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.roots {
		if req.WatchRoot != "" &&
			!parser.SamePath(req.WatchRoot, filepath.Join(root, "cli")) &&
			!parser.SamePath(req.WatchRoot, filepath.Join(root, "cli", "transcripts")) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []parser.StoredSourceHintScope{{Path: ref.DisplayPath}}
		}
		if dbPath, ok := s.dbPathForEvent(root, req.Path); ok {
			return []parser.StoredSourceHintScope{{
				Path: dbPath, IncludeVirtualMembers: true,
			}}
		}
		if sessionID, ok := s.transcriptSessionIDForEvent(root, req.Path); ok {
			dbPath := filepath.Join(root, "cli", devinDBFilename)
			return []parser.StoredSourceHintScope{{
				Path: parser.VirtualSourcePath(dbPath, sessionID),
			}}
		}
	}
	return nil
}

func (s devinSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	parentLookupID, subagentID, isSubagent := strings.Cut(req.RawSessionID, ":")
	if !isSubagent || parentLookupID == "" || subagentID == "" {
		parentLookupID, subagentID, isSubagent = req.RawSessionID, "", false
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			ref, ok := s.sourceRef(root, path, true)
			if !ok {
				continue
			}
			src := ref.Opaque.(devinSource)
			if req.RawSessionID != "" && src.SessionID != parentLookupID {
				continue
			}
			if req.RequireFreshSource {
				fresh, err := s.sourceExists(ctx, src)
				if err != nil {
					return parser.SourceRef{}, false, err
				}
				if !fresh {
					continue
				}
				if isSubagent {
					exists, err := devinSubagentHeadExists(ctx, src.DBPath, src.SessionID, subagentID)
					if err != nil {
						return parser.SourceRef{}, false, err
					}
					if !exists {
						continue
					}
				}
			}
			return ref, true, nil
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		ref, ok, err := s.findByRawSessionID(ctx, root, parentLookupID, req.RequireFreshSource)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if ok {
			if req.RequireFreshSource && isSubagent {
				src := ref.Opaque.(devinSource)
				exists, err := devinSubagentHeadExists(ctx, src.DBPath, src.SessionID, subagentID)
				if err != nil {
					return parser.SourceRef{}, false, err
				}
				if !exists {
					continue
				}
			}
			return ref, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s devinSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", parser.AgentDevin)
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.virtualPath())
	dbInfo, err := os.Stat(src.DBPath)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	meta, err := getDevinSessionMeta(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if meta == nil {
		return parser.SourceFingerprint{Key: key}, nil
	}
	fingerprint := parser.SourceFingerprint{Key: key}
	transcriptPath := filepath.Join(filepath.Dir(src.DBPath), "transcripts", src.SessionID+".json")
	transcriptInfo, err := os.Stat(transcriptPath)
	if err != nil && !os.IsNotExist(err) {
		return parser.SourceFingerprint{}, newDevinTranscriptError("stat", err)
	}
	fingerprint.MTimeNS = maxDevinFingerprintMTime(meta, dbInfo, transcriptInfo)
	hash, err := devinFingerprintHash(ctx, meta, src.DBPath, transcriptPath, transcriptInfo)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint.Hash = hash
	if transcriptInfo != nil {
		fingerprint.Size = transcriptInfo.Size()
	}
	return fingerprint, nil
}

func maxDevinFingerprintMTime(
	meta *DevinSessionMeta,
	dbInfo os.FileInfo,
	transcriptInfo os.FileInfo,
) int64 {
	var mtime int64
	if meta != nil {
		mtime = meta.FileMtime
		if created := meta.CreatedAt.UnixNano(); created > mtime {
			mtime = created
		}
		if lastActivity := meta.LastActivity.UnixNano(); lastActivity > mtime {
			mtime = lastActivity
		}
	}
	if dbInfo != nil {
		if dbMTime := dbInfo.ModTime().UnixNano(); dbMTime > mtime {
			mtime = dbMTime
		}
	}
	if transcriptInfo != nil {
		if transcriptMTime := transcriptInfo.ModTime().UnixNano(); transcriptMTime > mtime {
			mtime = transcriptMTime
		}
	}
	return mtime
}

func devinFingerprintHash(ctx context.Context,
	meta *DevinSessionMeta,
	dbPath string,
	transcriptPath string,
	transcriptInfo os.FileInfo,
) (string, error) {
	h := sha256.New()
	if _, err := fmt.Fprintf(
		h,
		"session\x00%s\x00created\x00%d\x00last_activity\x00%d\x00updated\x00%d\x00title\x00%s\x00cwd\x00%s\x00model\x00%s\x00",
		meta.RawSessionID,
		meta.CreatedAt.UnixMilli(),
		meta.LastActivity.UnixMilli(),
		meta.UpdatedAt.UnixMilli(),
		meta.Title,
		meta.CWD,
		meta.Model,
	); err != nil {
		return "", err
	}
	if transcriptInfo == nil {
		if _, err := fmt.Fprintf(
			h,
			"main_chain_valid\x00%t\x00main_chain\x00%d\x00",
			meta.MainChainID.Valid,
			meta.MainChainID.Int64,
		); err != nil {
			return "", err
		}
		if err := devinAppendMessageNodesFingerprint(ctx, h, dbPath, meta.RawSessionID); err != nil {
			return "", err
		}
		if err := devinAppendSubagentHeadsFingerprint(ctx, h, dbPath, meta.RawSessionID); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if _, err := fmt.Fprintf(
		h,
		"transcript_size\x00%d\x00transcript_mtime\x00%d\x00",
		transcriptInfo.Size(),
		transcriptInfo.ModTime().UnixNano(),
	); err != nil {
		return "", err
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return "", newDevinTranscriptError("open", err)
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return "", newDevinTranscriptError("hash", err)
	}
	if err := devinAppendSubagentHeadsFingerprint(ctx, h, dbPath, meta.RawSessionID); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func devinAppendSubagentHeadsFingerprint(ctx context.Context, h io.Writer, dbPath, rawSessionID string) error {
	heads, err := listDevinSubagentHeads(ctx, dbPath, rawSessionID)
	if err != nil {
		return err
	}
	if len(heads) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(h, "subagent_heads\x00count\x00%d\x00", len(heads)); err != nil {
		return err
	}
	for _, head := range heads {
		if _, err := fmt.Fprintf(h, "agent\x00%s\x00chain\x00%d\x00", head.AgentID, head.ChainNodeID); err != nil {
			return err
		}
	}
	return devinAppendMessageNodesFingerprint(ctx, h, dbPath, rawSessionID)
}

func devinAppendMessageNodesFingerprint(ctx context.Context, h io.Writer, dbPath, rawSessionID string) error {
	nodes, err := listDevinMessageNodes(ctx, dbPath, rawSessionID)
	if err != nil {
		return err
	}
	var maxCreatedAt int64
	for _, node := range nodes {
		if node.CreatedAt > maxCreatedAt {
			maxCreatedAt = node.CreatedAt
		}
	}
	if _, err := fmt.Fprintf(h, "message_nodes\x00count\x00%d\x00max_created\x00%d\x00", len(nodes), maxCreatedAt); err != nil {
		return err
	}
	for _, node := range nodes {
		if _, err := fmt.Fprintf(
			h,
			"row\x00%d\x00node\x00%d\x00parent_valid\x00%t\x00parent\x00%d\x00created\x00%d\x00chat_len\x00%d\x00",
			node.RowID,
			node.NodeID,
			node.ParentNodeID.Valid,
			node.ParentNodeID.Int64,
			node.CreatedAt,
			len(node.ChatMessage),
		); err != nil {
			return err
		}
		if _, err := io.WriteString(h, node.ChatMessage); err != nil {
			return err
		}
		if _, err := io.WriteString(h, "\x00"); err != nil {
			return err
		}
	}
	return nil
}

func (s devinSourceSet) sourceFromRef(source parser.SourceRef) (devinSource, bool) {
	switch src := source.Opaque.(type) {
	case devinSource:
		return src, src.DBPath != "" && src.SessionID != ""
	case *devinSource:
		if src != nil && src.DBPath != "" && src.SessionID != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate, true); ok {
				return ref.Opaque.(devinSource), true
			}
		}
	}
	return devinSource{}, false
}

func (s devinSourceSet) sourceRef(root, path string, allowMissing bool) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	dbPath, sessionID, ok := parser.ParseVirtualSourcePathForBase(path, devinDBFilename)
	if !ok || sessionID == "" {
		return parser.SourceRef{}, false
	}
	if !parser.SamePath(dbPath, filepath.Join(root, "cli", devinDBFilename)) {
		return parser.SourceRef{}, false
	}
	if !allowMissing && !parser.IsRegularFile(dbPath) {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(root, dbPath, sessionID), true
}

func (s devinSourceSet) dbPathForEvent(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	cliRoot := filepath.Join(root, "cli")
	rel, ok := parser.RelUnder(cliRoot, path)
	if !ok || strings.Contains(rel, string(filepath.Separator)) {
		return "", false
	}
	// A bare "-shm" event is ignored: the provider's own read connections
	// rewrite that index, and every committed write lands in the main file
	// or the WAL.
	if rel == devinDBFilename || rel == devinDBFilename+"-wal" {
		return filepath.Join(cliRoot, devinDBFilename), true
	}
	return "", false
}

func (s devinSourceSet) transcriptSessionIDForEvent(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(filepath.Join(root, "cli", "transcripts"), path)
	if !ok || strings.Contains(rel, string(filepath.Separator)) || filepath.Ext(rel) != ".json" {
		return "", false
	}
	return strings.TrimSuffix(rel, ".json"), true
}

func (s devinSourceSet) sourceExists(ctx context.Context, src devinSource) (bool, error) {
	if !parser.IsRegularFile(src.DBPath) {
		return false, nil
	}
	meta, err := getDevinSessionMeta(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return false, err
	}
	return meta != nil, nil
}

func (s devinSourceSet) findByRawSessionID(ctx context.Context, root, rawID string, requireFresh bool) (parser.SourceRef, bool, error) {
	if root == "" || rawID == "" {
		return parser.SourceRef{}, false, nil
	}
	dbPath := devinDBPath(root)
	if dbPath == "" {
		return parser.SourceRef{}, false, nil
	}
	meta, err := getDevinSessionMeta(ctx, dbPath, rawID)
	if err != nil {
		return parser.SourceRef{}, false, err
	}
	if meta == nil {
		return parser.SourceRef{}, false, nil
	}
	ref := s.newSourceRefWithMTime(root, dbPath, rawID, meta.FileMtime)
	if requireFresh {
		fresh, err := s.sourceExists(ctx, ref.Opaque.(devinSource))
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if !fresh {
			return parser.SourceRef{}, false, nil
		}
	}
	return ref, true, nil
}

func (s devinSourceSet) newSourceRef(root, dbPath, sessionID string) parser.SourceRef {
	return s.newSourceRefWithMTime(root, dbPath, sessionID, 0)
}

func (s devinSourceSet) newSourceRefWithMTime(root, dbPath, sessionID string, mtimeNS int64) parser.SourceRef {
	virtualPath := parser.VirtualSourcePath(dbPath, sessionID)
	return parser.SourceRef{
		Provider:         parser.AgentDevin,
		Key:              virtualPath,
		DisplayPath:      virtualPath,
		FingerprintKey:   virtualPath,
		DiscoveryMTimeNS: mtimeNS,
		Opaque: devinSource{
			Root:      root,
			DBPath:    dbPath,
			SessionID: sessionID,
		},
	}
}

func (s devinSource) virtualPath() string {
	return parser.VirtualSourcePath(s.DBPath, s.SessionID)
}

func devinProviderCapabilities() parser.Capabilities {
	source := sourceset.DBBackedSourceCapabilities(parser.CapabilityNotApplicable)
	source.StreamingDiscovery = parser.CapabilitySupported
	source.MultiSessionSource = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
