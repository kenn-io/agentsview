package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var (
	_ parser.Provider                          = (*codexProvider)(nil)
	_ parser.ActivityHintProvider              = (*codexProvider)(nil)
	_ parser.ChangedPathRelevanceProvider      = (*codexProvider)(nil)
	_ parser.S3Provider                        = (*codexProvider)(nil)
	_ parser.RawCaptureProvider                = (*codexProvider)(nil)
	_ parser.RawCaptureSourceProvider          = (*codexProvider)(nil)
	_ parser.StreamingRawCaptureSourceProvider = (*codexProvider)(nil)
	_ parser.ReconciliationSourceResolver      = (*codexProvider)(nil)
	_ parser.ReconciliationSourceRanker        = (*codexProvider)(nil)
)

// codexProviderSpec parameterizes the one shared Codex-format provider
// implementation for Codex and its forks. All of them reuse the same
// discovery, source-lookup, fingerprinting, and parsing code; they differ
// only in the agent label and ID prefix applied via relabel. TraeX parses
// through the Codex rollout reader and then relabels the result onto its
// own agent and ID prefix.
type codexProviderSpec struct {
	agent parser.AgentType
	// relabel rewrites a parsed Codex-format result onto this agent's
	// identity (session fields, message subagent links, and the incremental
	// path's late tool-result updates) before anything is persisted.
	// The session is nil on the
	// incremental path, which keeps the stored session ID and only needs
	// the appended message rows relabeled.
	relabel func(*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedToolCallUpdate)
}

func codexProviderSpecForAgent(agent parser.AgentType) codexProviderSpec {
	switch agent {
	case parser.AgentTraeX:
		return codexProviderSpec{
			agent:   parser.AgentTraeX,
			relabel: relabelCodexResultAsTraeX,
		}
	case parser.AgentAugureCode:
		return codexProviderSpec{
			agent:   parser.AgentAugureCode,
			relabel: relabelCodexResultAsAugureCode,
		}
	case parser.AgentInterpreter:
		return codexProviderSpec{
			agent:   parser.AgentInterpreter,
			relabel: relabelCodexResultAsOpenInterpreter,
		}
	default:
		return codexProviderSpec{agent: parser.AgentCodex}
	}
}

type codexProviderFactory struct {
	def             parser.AgentDef
	spec            codexProviderSpec
	cursorCache     *codexCursorCache
	parentTurnCache *codexParentTurnCache
	threadFiles     codexThreadFileCache
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return &codexProviderFactory{
		def:             parser.CloneAgentDef(def),
		spec:            codexProviderSpecForAgent(parser.AgentCodex),
		cursorCache:     newProductionCodexCursorCache(),
		parentTurnCache: newCodexProductionParentTurnCache(),
	}
}

// NewTraeXProviderFactory serves TRAE CLI's rollout archive with the Codex
// provider, relabeling every parsed session onto the traex: ID prefix.
func NewTraeXProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return &codexProviderFactory{
		def:             parser.CloneAgentDef(def),
		spec:            codexProviderSpecForAgent(parser.AgentTraeX),
		cursorCache:     newProductionCodexCursorCache(),
		parentTurnCache: newCodexProductionParentTurnCache(),
	}
}

// NewAugureCodeProviderFactory serves Augure Code's rollout archive with the
// Codex provider, relabeling every parsed session onto the augure-code: ID
// prefix.
func NewAugureCodeProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return &codexProviderFactory{
		def:             parser.CloneAgentDef(def),
		spec:            codexProviderSpecForAgent(parser.AgentAugureCode),
		cursorCache:     newProductionCodexCursorCache(),
		parentTurnCache: newCodexProductionParentTurnCache(),
	}
}

// NewOpenInterpreterProviderFactory serves Open Interpreter's rollout archive
// with the Codex provider, relabeling every parsed session onto the
// open-interpreter: ID prefix.
func NewOpenInterpreterProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return &codexProviderFactory{
		def:             parser.CloneAgentDef(def),
		spec:            codexProviderSpecForAgent(parser.AgentInterpreter),
		cursorCache:     newProductionCodexCursorCache(),
		parentTurnCache: newCodexProductionParentTurnCache(),
	}
}

func (f *codexProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f *codexProviderFactory) Capabilities() parser.Capabilities {
	caps := codexProviderCapabilities()
	if f.spec.agent == parser.AgentCodex {
		caps.Source.S3Discovery = parser.CapabilitySupported
		caps.Source.PollMetadataScan = parser.CapabilitySupported
		// Only Codex watches its home directory; see ChangedPathRelevance.
		caps.Source.ChangedPathRelevance = parser.CapabilitySupported
	} else {
		caps.RawCapture = parser.RawCaptureCapabilities{}
	}
	return caps
}

func (f *codexProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	sources := newCodexSourceSet(f.spec.agent, cfg.Roots)
	sources.metadata = CodexMetadata{roots: cfg.MetadataDirs}
	sources.threadFiles = &f.threadFiles
	return &codexProvider{
		Def:             parser.CloneAgentDef(f.def),
		Caps:            f.Capabilities(),
		Config:          cfg,
		spec:            f.spec,
		sources:         sources,
		cursorCache:     f.cursorCache,
		parentTurnCache: f.parentTurnCache,
	}
}

type codexProvider struct {
	parser.ProviderBase
	spec            codexProviderSpec
	sources         codexSourceSet
	cursorCache     *codexCursorCache
	parentTurnCache *codexParentTurnCache
}

func (p *codexProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *codexProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *codexProvider) ReconciliationSourceRank(source parser.SourceRef) parser.ReconciliationSourceRank {
	return CodexSourceRank(source)
}

// SourceForReconciliation follows in-place compression and restoration
// while retaining the discovered session identity.
// Only existing files qualify, including when checking for deleted sources.
func (p *codexProvider) SourceForReconciliation(
	ctx context.Context, path, _ string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	path = CodexCurrentRolloutPath(path)
	for _, root := range p.sources.roots {
		source, ok := p.sources.sourceRef(root, path, true)
		if !ok {
			source, ok = p.sources.directPathSource(root, path, true)
		}
		if ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (p *codexProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	ctx = parser.WithRawCaptureStreamingTraversal(ctx)
	var incomplete error
	for index, root := range p.sources.roots {
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		if parser.IsS3URI(root) {
			continue
		}
		err := p.sources.discoverEachRoot(ctx, root, func(source parser.SourceRef) error {
			if isCompressedCodexRolloutPath(source.DisplayPath) &&
				parser.IsRegularFile(codexPlainRolloutPath(source.DisplayPath)) {
				return nil
			}
			// The first root accepting this layout owns the physical file for
			// the whole pass, including across audit batches. Checking roots
			// avoids retaining a set that grows with the transcript archive.
			for _, previous := range p.sources.roots[:index] {
				if parser.IsS3URI(previous) {
					continue
				}
				if _, _, supported := parser.CodexSessionPathInfo(previous, source.DisplayPath); supported {
					return nil
				}
			}
			return yield(source)
		})
		if err == nil {
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		rootErr, ok := parser.RawCaptureIncompleteRootError(p.Def.Type, root, err)
		if !ok {
			return false, err
		}
		incomplete = errors.Join(incomplete, rootErr)
	}
	return incomplete == nil, incomplete
}

func (p *codexProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.sources.ownsCodexSidecars() &&
		filepath.Base(req.Path) == parser.CodexSessionIndexFilename {
		return nil, nil
	}
	req.Path = CodexCurrentRolloutPath(req.Path)
	roots := p.sources.roots
	if req.WatchRoot != "" {
		roots = nil
		for _, root := range p.sources.roots {
			if parser.SamePath(root, req.WatchRoot) {
				roots = append(roots, root)
			}
		}
	}
	for _, root := range roots {
		source, ok := p.sources.sourceRef(root, req.Path, true)
		if !ok {
			source, ok = p.sources.directPathSource(root, req.Path, true)
		}
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (p *codexProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *codexProvider) ActivityHintSources(
	ctx context.Context,
) ([]parser.ActivityHintSource, error) {
	seen := make(map[string]struct{}, len(p.sources.roots))
	sources := make([]parser.ActivityHintSource, 0, len(p.sources.roots))
	for _, root := range p.sources.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(root, "s3://") {
			continue
		}
		// Alias homes share the transcripts but may keep their own hint
		// log, so every sidecar directory contributes. Resolve links so a
		// shared history.jsonl is read once.
		for _, dir := range p.sources.metadata.dirs(root) {
			path := filepath.Join(dir, "history.jsonl")
			key := path
			if resolved, err := filepath.EvalSymlinks(path); err == nil {
				key = resolved
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			sources = append(sources, parser.ActivityHintSource{Path: path})
		}
	}
	return sources, nil
}

func (p *codexProvider) DecodeActivityHint(line []byte) (parser.ActivityHint, bool) {
	var row struct {
		SessionID string `json:"session_id"`
		Timestamp int64  `json:"ts"`
	}
	if jsonutil.Unmarshal(line, &row) != nil ||
		!isCodexHistorySessionID(row.SessionID) ||
		row.Timestamp <= 0 {
		return parser.ActivityHint{}, false
	}
	return parser.ActivityHint{
		RawSessionID: row.SessionID,
		Timestamp:    time.Unix(row.Timestamp, 0).UTC(),
	}, true
}

func isCodexHistorySessionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') &&
				(c < 'a' || c > 'f') &&
				(c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}

func (p *codexProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *codexProvider) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	return p.sources.ChangedPathRelevance(ctx, req)
}

func (p *codexProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

// AllSourcePathsForUUID returns every on-disk Codex transcript path under the
// provider's roots whose filename carries the given session UUID, without the
// live-over-archived deduplication Discover applies. A UUID can exist as both a
// live dated copy and a flat archived copy under the same root; the sync engine
// uses the full set so an mtime cutoff can judge each copy independently. A
// compressed copy beside its plain file is left out: the plain file is the one
// Codex appends to, so no cutoff may choose the compressed one over it.
func (p *codexProvider) AllSourcePathsForUUID(uuid string) []string {
	if uuid == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, root := range p.sources.roots {
		for _, path := range p.sources.discoverSessionPaths(root) {
			if parser.CodexSessionUUIDFromFilename(filepath.Base(path)) != uuid {
				continue
			}
			clean := filepath.Clean(path)
			if _, ok := seen[clean]; ok {
				continue
			}
			if isCompressedCodexRolloutPath(clean) &&
				parser.IsRegularFile(codexPlainRolloutPath(clean)) {
				continue
			}
			seen[clean] = struct{}{}
			paths = append(paths, path)
		}
	}
	return paths
}

// SourceRefForPath builds a SourceRef pinned to the exact transcript path,
// without live-over-archived canonicalization. Discovery, raw-ID lookup, and
// fresh stored-source lookup still prefer the live dated transcript, but
// changed-path events and non-fresh stored paths preserve the already-selected
// on-disk copy. The sync engine uses this when its DB-aware or mtime-aware
// logic has chosen a duplicated Codex UUID source (e.g. a stored archived copy
// or the cutoff-newer copy), so that choice is honored instead of being flipped
// back to the preferred dated layout. Returns false when the path is not a
// recognizable Codex source.
func (p *codexProvider) SourceRefForPath(path string) (parser.SourceRef, bool) {
	for _, root := range p.sources.roots {
		if source, ok := p.sources.sourceRef(root, path, true); ok {
			return source, true
		}
		if source, ok := p.sources.directPathSource(root, path, true); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (p *codexProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

// parentRoots includes the labeled home that owns a discovered child.
func (p *codexProvider) parentRoots(path string) []string {
	for _, root := range p.sources.roots {
		if _, sessions := parser.CodexLabeledSession(root, path); sessions != "" {
			return append(slices.Clone(p.sources.roots), sessions)
		}
	}
	return p.sources.roots
}

func (p *codexProvider) PlanRawCapture(
	ctx context.Context,
	source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	ctx = p.parentInventoryContext(ctx)
	if p.spec.agent != parser.AgentCodex {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("provider does not own Codex raw companions")
	}
	src, ok := source.Opaque.(codexSource)
	if !ok || src.Root == "" || src.Path == "" || parser.IsS3URI(src.Root) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("codex source is not a local discovered transcript")
	}
	captureRoot := filepath.Clean(src.Root)
	indexPath := parser.CodexSessionIndexPath(src.Path)
	if indexPath != "" && parser.CodexSourceLabel(src.Root, src.Path) == "" {
		// The provider reads this named sibling as session metadata, so raw
		// capture widens only far enough to preserve the same parse inputs.
		captureRoot = filepath.Dir(indexPath)
	}
	metadataPath := parser.CodexRunMetadataPath(src.Path)
	if metadataPath != "" {
		info, err := os.Stat(metadataPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			metadataPath = ""
		case err != nil:
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("stat Codex run metadata: %s", parser.RawCaptureFilesystemError(err))
		case !info.Mode().IsRegular():
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Codex run metadata is not a regular file")
		}
	}
	// Keep the marked home in replay paths without widening the physical root.
	pathRoot := captureRoot
	if home := parser.CodexRunHome(src.Path); home != "" && parser.RawCapturePathWithin(home, captureRoot) {
		pathRoot = filepath.Dir(home)
		if metadataPath != "" {
			captureRoot = pathRoot
		}
	}
	rel, err := filepath.Rel(pathRoot, src.Path)
	if err != nil {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
			"resolve Codex source path: %s", parser.RawCaptureFilesystemError(err),
		)
	}
	entries := []parser.RawCaptureEntry{{
		Path:       filepath.ToSlash(rel),
		LocalPath:  src.Path,
		Appendable: true,
	}}
	var sidecarRoots []string
	if metadataPath != "" {
		metadataRel, err := filepath.Rel(captureRoot, metadataPath)
		if err != nil {
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Codex run metadata is outside its capture root")
		}
		entries = append(entries, parser.RawCaptureEntry{Path: filepath.ToSlash(metadataRel), LocalPath: metadataPath})
	}
	if parentID, usageBase := CodexForkReplay(ctx, src.Path); parentID != "" {
		resolvedSource, err := filepath.EvalSymlinks(src.Path)
		if err != nil {
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
				"resolve Codex source: %s", parser.RawCaptureFilesystemError(err),
			)
		}
		seen := map[string]bool{resolvedSource: true}
		// Ancestors above the parent are captured only until one holds the
		// fork's usage base, matching the parser's walk.
		threads := map[string]bool{}
		for thread := parentID; thread != "" && !threads[thread]; {
			threads[thread] = true
			var threadPaths []string
			for _, root := range p.parentRoots(src.Path) {
				if err := ctx.Err(); err != nil {
					return parser.RawCapturePlan{}, err
				}
				// Match parentTurnResolver: a fork can replay turns from the
				// original rollout and any page in any configured root.
				parentPaths, err := p.sources.findThreadSourceFiles(ctx, root, thread)
				if err != nil {
					return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
						"find Codex replay parent: %s", parser.RawCaptureFilesystemError(err),
					)
				}
				threadPaths = append(threadPaths, parentPaths...)
				for _, parentPath := range parentPaths {
					parentPath = filepath.Clean(parentPath)
					// Match the file identity used by raw-capture validation.
					resolvedParent, err := filepath.EvalSymlinks(parentPath)
					if err != nil {
						return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
							"resolve Codex replay parent: %s", parser.RawCaptureFilesystemError(err),
						)
					}
					if seen[resolvedParent] {
						continue
					}
					seen[resolvedParent] = true
					// Separate flat roots preserve even same-named external
					// rollouts and let hosted discovery find every captured file.
					parentRel := filepath.Join(fmt.Sprintf("replay-parent-%d", len(entries)), filepath.Base(parentPath))
					if parser.RawCapturePathWithin(captureRoot, parentPath) {
						parentRel, err = filepath.Rel(pathRoot, parentPath)
						if err != nil {
							return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
								"resolve Codex replay parent: %s", parser.RawCaptureFilesystemError(err),
							)
						}
					} else {
						sidecarRoots = append(sidecarRoots, filepath.Dir(parentPath))
					}
					entries = append(entries, parser.RawCaptureEntry{
						Path: filepath.ToSlash(parentRel), LocalPath: parentPath,
					})
				}
			}
			thread = CodexForkUsageNextAncestor(ctx, usageBase, thread, threadPaths)
		}
	}
	for i, candidate := range p.sources.metadata.IndexPaths(src.Path) {
		info, err := os.Stat(candidate)
		switch {
		case err == nil && info.Mode().IsRegular():
			// The home's own index keeps its name; each alias home's index
			// is captured under a distinct logical path so parse inputs
			// that came from another home travel with the transcript.
			logical := parser.CodexSessionIndexFilename
			if i > 0 {
				logical = fmt.Sprintf("alias-homes/%d/%s", i, parser.CodexSessionIndexFilename)
			}
			if (p.Config.StableSourceSnapshots || i == 0 && (pathRoot != captureRoot || metadataPath != "" || parser.CodexSourceLabel(src.Root, src.Path) != "")) &&
				parser.RawCapturePathWithin(captureRoot, candidate) {
				// Materialized aliases already have custody paths. Keep their
				// original ordinals even when missing indexes left gaps.
				rel, err := filepath.Rel(pathRoot, candidate)
				if err != nil {
					return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
						"resolve Codex session index: %s", parser.RawCaptureFilesystemError(err),
					)
				}
				logical = filepath.ToSlash(rel)
			}
			if filepath.Dir(candidate) != captureRoot {
				sidecarRoots = append(sidecarRoots, filepath.Dir(candidate))
			}
			entries = append(entries, parser.RawCaptureEntry{
				Path:      logical,
				LocalPath: candidate,
			})
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
				"stat Codex session index: %s", parser.RawCaptureFilesystemError(err),
			)
		default:
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Codex session index is not a regular file")
		}
	}
	return parser.RawCapturePlan{
		ConfiguredRoot: src.Root,
		CaptureRoot:    captureRoot,
		SourceKey:      source.Key,
		Entries:        entries,
		SidecarRoots:   sidecarRoots,
	}, nil
}

// ComputeMultiFileStatHash implements parser.MultiFileStatHasher over the
// rollout transcript plus its session_index.jsonl sidecar, mirroring the
// sidecar folding of the verified-source gate: an index-only change (a
// thread title rename) breaks the digest even when the transcript is
// byte-identical, so the warm short-circuit can never mask a metadata
// refresh. An absent index contributes a stable all-zero tuple, which
// matches modern Codex releases that no longer write the index. The
// digest persists stat-verified freshness in provider_freshness across
// process restarts, sparing a fresh engine the full-content hash that
// Fingerprint performs for every unchanged rollout.
func (p *codexProvider) ComputeMultiFileStatHash(chatPath string) uint64 {
	paths := append([]string{chatPath}, p.sources.metadata.IndexPaths(chatPath)...)
	if len(paths) == 1 {
		paths = append(paths, "")
	}
	return parser.FileStatTupleDigest(0xC2, paths...)
}

// ParseSourceSize reports decoded size for memory admission and staging.
// Codex writes one zstd frame; older frames may omit its decoded size.
func (p *codexProvider) ParseSourceSize(ctx context.Context, source parser.SourceRef) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	path, ok := p.sources.pathFromSource(source)
	if !ok {
		return 0, errors.New("codex source path unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !isCompressedCodexRolloutPath(path) {
		return info.Size(), nil
	}
	var prefix [zstd.HeaderMaxSize]byte
	n, err := io.ReadFull(f, prefix[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, err
	}
	var header zstd.Header
	if err := header.Decode(prefix[:n]); err != nil {
		return 0, fmt.Errorf("read codex rollout size: %w", err)
	}
	if !header.HasFCS || header.FrameContentSize > math.MaxInt64 {
		return -1, nil
	}
	return int64(header.FrameContentSize), nil
}

func (p *codexProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	// Materialized roots are removed before the engine batch completes.
	if _, materialized := req.Source.Opaque.(sourceset.MaterializedFileSource); materialized {
		ctx = context.WithValue(ctx, codexThreadInventoryContextKey{}, (*codexThreadInventoryBatch)(nil))
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("codex source path unavailable")
	}
	if req.ForceParse && p.spec.agent == parser.AgentCodex {
		for _, index := range p.sources.metadata.IndexPaths(path) {
			EvictCodexSessionIndex(index)
		}
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, cursor, safe, hashState, anchorDigest, retryReason, err := p.parseSessionWithCursor(ctx, path, machine, false)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if p.spec.relabel != nil {
		p.spec.relabel(sess, msgs, nil)
	}
	var checkpoint []byte
	if safe {
		checkpoint, err = cursor.MarshalBinary()
		if err != nil {
			return parser.ParseOutcome{}, fmt.Errorf(
				"encoding codex checkpoint %s: %w", path, err,
			)
		}
	}
	result := parser.ParseResultOutcome{
		Result: parser.ParseResult{
			Session:                *sess,
			Messages:               msgs,
			Checkpoint:             checkpoint,
			CheckpointHashState:    hashState,
			CheckpointAnchorDigest: anchorDigest,
		},
		DataVersion: parser.DataVersionCurrent,
	}
	if retryReason != "" {
		result.DataVersion = parser.DataVersionNeedsRetry
		result.RetryReason = retryReason
	}
	return parser.ParseOutcome{
		Results:           []parser.ParseResultOutcome{result},
		ResultSetComplete: true,
		// A requested full parse is the authoritative message set, so
		// force-replace the stored rows; this remains distinct from the provider's
		// incremental append path and preserves the legacy behavior where a late
		// token_count line appended to
		// an existing turn rewrites the stored message instead of being dropped by
		// an append-only write.
		ForceReplace: true,
	}, nil
}

// ParseCodexSessionStreaming decodes one Codex snapshot, emitting every
// normalized operation into sink instead of accumulating the message slice
// inside the parser. It returns the assembled session, the finalized
// message slice (result-event content omitted for staging sinks), the
// marshaled continuation cursor, the single-pass hash state and anchor
// digest covering the snapshot, and a retry reason when an explicit fork
// parent could not be resolved. The cursor, hash state, and anchor digest
// are empty when the snapshot does not end at a safe resume boundary.
//
// Pass the caller's long-lived Codex provider. Fork parses list the Codex
// thread directories into its factory's cache, and the sync batch keeps every
// cache it sees until the batch ends, so a new provider per parse would keep
// one inventory of the whole archive per fork.
func ParseCodexSessionStreaming(
	ctx context.Context,
	provider parser.Provider,
	machine string,
	source parser.SourceRef,
	sink CodexSessionSink,
) (*parser.ParsedSession, []parser.ParsedMessage, []byte, []byte, string, string, error) {
	// Materialized roots disappear before the enclosing sync batch completes.
	if _, materialized := source.Opaque.(sourceset.MaterializedFileSource); materialized {
		ctx = context.WithValue(ctx, codexThreadInventoryContextKey{}, (*codexThreadInventoryBatch)(nil))
	}
	cp, ok := provider.(*codexProvider)
	if !ok || cp.spec.agent != parser.AgentCodex {
		return nil, nil, nil, nil, "", "",
			fmt.Errorf("unexpected codex provider type %T", provider)
	}
	path, ok := cp.sources.pathFromSource(source)
	if !ok {
		return nil, nil, nil, nil, "", "",
			errors.New("codex source path unavailable")
	}
	snapshot, err := openCodexRollout(ctx, path)
	if err != nil {
		return nil, nil, nil, nil, "", "", err
	}
	defer snapshot.Close()
	sess, msgs, cursor, safe, hashState, anchorDigest, retryReason, err := cp.parseCodexSessionSnapshotStreaming(
		ctx, path,
		parser.FirstNonEmptyJSONLString(machine, cp.Config.Machine),
		false, *snapshot, sink,
	)
	if err != nil {
		return nil, nil, nil, nil, "", "", err
	}
	if sess == nil {
		return nil, nil, nil, nil, "", "", fmt.Errorf(
			"codex session unavailable in %s", path,
		)
	}
	var cursorBlob []byte
	if safe {
		cursorBlob, err = cursor.MarshalBinary()
		if err != nil {
			return nil, nil, nil, nil, "", "", fmt.Errorf(
				"encoding codex checkpoint %s: %w", path, err,
			)
		}
	}
	return sess, msgs, cursorBlob, hashState, anchorDigest,
		retryReason, nil
}

func (p *codexProvider) ParseIncremental(
	ctx context.Context,
	req parser.IncrementalRequest,
) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	if err := ctx.Err(); err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported,
			errors.New("codex source path unavailable")
	}
	if req.Offset < 0 || req.Fingerprint.Size < req.Offset {
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "file truncated"},
			parser.IncrementalNeedsFullParse, nil
	}
	if isCompressedCodexRolloutPath(path) {
		// A compressed rollout has no byte offsets the stored session could
		// resume from: it is parsed in full and replaces the stored rows.
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "compressed transcript"},
			parser.IncrementalNeedsFullParse, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	inode, device := parser.SourceFileIdentityForFile(f, info)
	if (req.Fingerprint.Inode != 0 && req.Fingerprint.Inode != inode) ||
		(req.Fingerprint.Device != 0 && req.Fingerprint.Device != device) ||
		info.Size() < req.Fingerprint.Size {
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "file replaced or shrank"},
			parser.IncrementalNeedsFullParse, nil
	}
	safe, err := codexSafeResumeOffsetFile(f, req.Offset)
	if err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	if !safe {
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "unsafe resume offset"},
			parser.IncrementalNeedsFullParse, nil
	}
	if req.Fingerprint.Size == req.Offset {
		return parser.IncrementalOutcome{}, parser.IncrementalNoNewData, nil
	}

	targets := codexStoredUsageTargets{
		pending:   req.StoredPendingUsageOrdinal,
		reasoning: req.StoredReasoningOrdinal,
		exact:     req.StoredUsageTargetsExact,
		command:   req.StoredCommand,
		earlier:   req.EarlierUsageTarget,
	}
	var result codexIncrementalParseResult
	if len(req.Seed) > 0 {
		var seed parser.CodexCursorState
		if err := seed.UnmarshalBinary(req.Seed); err != nil {
			// A persisted cursor the current binary cannot decode must not
			// resume; rebuild the transcript authoritatively.
			return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "unreadable checkpoint"},
				parser.IncrementalNeedsFullParse, nil
		}
		result, err = p.parseSessionFromCheckpoint(ctx,
			path,
			req.Offset,
			req.StartOrdinal,
			false,
			f,
			info,
			req.Fingerprint.Size,
			seed,
			targets,
		)
	} else {
		result, err = p.parseSessionFromSnapshot(ctx,
			path,
			req.Offset,
			req.StartOrdinal,
			false,
			f,
			info,
			req.Fingerprint.Size,
			!req.ForbidPrefixRescan,
			targets,
		)
	}
	if err != nil {
		if parser.IsIncrementalFullParseFallback(err) {
			return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: parser.FullParseReason(err)},
				parser.IncrementalNeedsFullParse, nil
		}
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	p.cursorCache.Put(
		path,
		req.Offset,
		result.inode,
		result.device,
		result.initialCursor,
	)
	if result.consumedBytes == 0 {
		return parser.IncrementalOutcome{}, parser.IncrementalNoNewData, nil
	}
	p.cursorCache.Put(
		path,
		req.Offset+result.consumedBytes,
		result.inode,
		result.device,
		result.cursor,
	)

	if p.spec.relabel != nil {
		p.spec.relabel(nil, result.messages, result.toolCallUpdates)
	}

	totalOut, peakCtx, hasTotalOut, hasPeakCtx := codexProviderTokenTotals(result.messages)
	termination := codexIncrementalTermination(result.cursor.LastTaskEvent)
	var nextCursor []byte
	if !result.cursor.PendingCallsOverflow {
		nextCursor, err = result.cursor.MarshalBinary()
		if err != nil {
			return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, fmt.Errorf(
				"encoding codex cursor %s: %w", path, err,
			)
		}
	}
	return parser.IncrementalOutcome{
		SessionID:                req.SessionID,
		Messages:                 result.messages,
		ToolCallUpdates:          result.toolCallUpdates,
		MessageTokenUsageUpdates: result.messageUsageUpdates,
		NextCursor:               nextCursor,
		EndedAt:                  result.endedAt,
		ConsumedBytes:            result.consumedBytes,
		MessageCount:             len(result.messages),
		UserMessageCount:         codexProviderUserMessageCount(result.messages),
		TotalOutputTokens:        totalOut,
		PeakContextTokens:        peakCtx,
		HasTotalOutputTokens:     hasTotalOut,
		HasPeakContextTokens:     hasPeakCtx,
		TerminationStatus:        termination,
	}, parser.IncrementalApplied, nil
}

type codexSource struct {
	Root   string
	Path   string
	UUID   string
	Layout parser.CodexLayout
}

type codexSourceSet struct {
	// agent labels the sources this set emits. Codex-format forks share
	// the layout but must not share a discovery namespace: keying sources
	// by agent keeps a TraeX UUID from colliding with a Codex one.
	agent       parser.AgentType
	roots       []string
	metadata    CodexMetadata
	threadFiles *codexThreadFileCache
}

func newCodexSourceSet(agent parser.AgentType, roots []string) codexSourceSet {
	if agent == "" {
		agent = parser.AgentCodex
	}
	return codexSourceSet{agent: agent, roots: sourceset.CleanJSONLRoots(roots)}
}

// ownsCodexSidecars reports whether this source set's agent is the one that
// owns Codex's out-of-band files: the session_index.jsonl sidecar and the
// s3://.../raw/codex/... archive layout. Only Codex does. A fork writes
// neither, so it must not watch, fan out on, or import them -- importing an
// s3:// root through the Codex S3 scanner would stamp AgentCodex and silently
// move the sessions into Codex's identity namespace.
func (s codexSourceSet) ownsCodexSidecars() bool {
	return s.agent == parser.AgentCodex
}

func (s codexSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return s.discover(ctx, func(string) bool { return true }, true)
}

func (s codexSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.discoverEachRoot(ctx, root, yield); err != nil {
			return err
		}
	}
	return nil
}

func (s codexSourceSet) discoverEachRoot(
	ctx context.Context,
	root string,
	yield func(parser.SourceRef) error,
) error {
	if strings.HasPrefix(root, "s3://") {
		if !s.ownsCodexSidecars() {
			return nil
		}
		files, err := parser.S3PrefixScan(root, codexS3Scanner())
		if err != nil {
			parser.RecordS3ListingErrors(ctx, err.Error())
			return nil
		}
		for _, file := range codexS3PreferredFiles(files) {
			if err := yield(parser.S3SourceRefFromDiscoveredFile(root, file)); err != nil {
				return err
			}
		}
		return nil
	}
	return parser.StreamDirectoryTree(ctx, root, func(path string, entry os.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !parser.IsCodexSessionFilename(entry.Name()) || !entry.Type().IsRegular() {
			return nil
		}
		// ReadDir already classified the entry without following symlinks.
		// Reuse that result instead of issuing another lstat per rollout.
		source, ok := s.sourceRef(root, path, false)
		if !ok {
			if _, _, supported := parser.CodexSessionPathInfo(root, path); supported {
				source, ok = s.directPathSource(root, path, false)
			}
		}
		if !ok {
			return nil
		}
		return yield(source)
	})
}

func (s codexSourceSet) discover(
	ctx context.Context,
	includeRoot func(string) bool,
	withLabeled bool,
) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	byKey := make(map[string]parser.SourceRef)
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !includeRoot(root) {
			continue
		}
		if strings.HasPrefix(root, "s3://") {
			// s3:// roots have no local layout to walk: enumerate the objects
			// directly and carry each one's durable metadata in the Opaque
			// payload. Each object is its own session keyed by URI, so the
			// live-over-archived preference (which inspects a local codexSource
			// layout) does not apply here; only a compressed object beside its
			// plain one is folded into it.
			if !s.ownsCodexSidecars() {
				continue
			}
			files, err := parser.S3PrefixScan(root, codexS3Scanner())
			if err != nil {
				parser.RecordS3ListingErrors(ctx, err.Error())
				continue
			}
			for _, file := range codexS3PreferredFiles(files) {
				source := parser.S3SourceRefFromDiscoveredFile(root, file)
				if _, ok := byKey[source.Key]; ok {
					continue
				}
				byKey[source.Key] = source
			}
			continue
		}
		paths := s.discoverSessionPaths(root)
		if withLabeled {
			dirs, err := labeledSessionDirs(ctx, root)
			if err != nil {
				return nil, err
			}
			for _, dir := range dirs {
				paths = append(paths, s.discoverSessionPaths(dir)...)
			}
		}
		for _, path := range paths {
			source, ok := s.sourceRef(root, path, true)
			if !ok {
				source, ok = s.directPathSource(root, path, true)
			}
			if !ok {
				continue
			}
			if current, ok := byKey[source.Key]; ok &&
				!preferCodexSource(source, current) {
				continue
			}
			byKey[source.Key] = source
		}
	}
	for _, source := range byKey {
		sources = append(sources, source)
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func labeledSessionDirs(ctx context.Context, root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // Keep available sessions when a path is unreadable.
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".codex-run-v1-") {
			dirs = append(dirs, filepath.Join(path, "sessions"))
			return filepath.SkipDir
		}
		return nil
	})
	return dirs, err
}

// discoverSessionPaths finds all Codex JSONL session file paths under
// sessionsDir, covering both the standard year/month/day layout and a flat
// archived directory. Paths are returned sorted for deterministic discovery,
// matching the behavior the package-level entrypoint provided before the fold.
func (s codexSourceSet) discoverSessionPaths(sessionsDir string) []string {
	var paths []string

	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !parser.IsCodexSessionFilename(entry.Name()) {
			continue
		}
		paths = append(paths, filepath.Join(sessionsDir, entry.Name()))
	}

	walkCodexDayDirs(sessionsDir, func(dayPath string) bool {
		dayEntries, err := os.ReadDir(dayPath)
		if err != nil {
			return true
		}
		for _, sf := range dayEntries {
			if sf.IsDir() {
				continue
			}
			if !parser.IsCodexSessionFilename(sf.Name()) {
				continue
			}
			paths = append(paths, filepath.Join(dayPath, sf.Name()))
		}
		return true
	})

	slices.Sort(paths)
	return paths
}

// findSourceFile resolves a Codex session file by UUID under sessionsDir.
// It prefers the standard year/month/day live path when present, then falls
// back to a flat archived directory entry, matching the lookup precedence the
// package-level entrypoint provided before the fold.
func (s codexSourceSet) findSourceFile(sessionsDir, sessionID string) string {
	if !parser.IsValidSessionID(sessionID) {
		return ""
	}

	var archived string
	entries, err := os.ReadDir(sessionsDir)
	if err == nil {
		for _, f := range entries {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			if !parser.IsCodexSessionFilename(name) {
				continue
			}
			if parser.ExtractUUIDFromRollout(name) != sessionID {
				continue
			}
			candidate := filepath.Join(sessionsDir, name)
			if archived == "" || preferCodexRolloutPath(candidate, archived) {
				archived = candidate
			}
		}
	}

	var live string
	walkCodexDayDirs(sessionsDir, func(dayPath string) bool {
		dayEntries, err := os.ReadDir(dayPath)
		if err != nil {
			return true
		}
		for _, f := range dayEntries {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			if !parser.IsCodexSessionFilename(name) {
				continue
			}
			if parser.ExtractUUIDFromRollout(name) != sessionID {
				continue
			}
			candidate := filepath.Join(dayPath, name)
			if live == "" || preferCodexRolloutPath(candidate, live) {
				live = candidate
			}
		}
		// The first day directory holding the session has both its forms.
		return live == ""
	})
	if live != "" {
		return live
	}
	return archived
}

// CodexParentRolloutChecker reports whether the original rollout for a Codex
// fork's replay parent currently exists under the provider's roots.
type CodexParentRolloutChecker interface {
	HasCodexParentRollout(ctx context.Context, childPath, parentID string) (bool, error)
}

func (p *codexProvider) HasCodexParentRollout(
	ctx context.Context, childPath, parentID string,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if parentID == "" || !parser.IsValidSessionID(parentID) {
		return false, nil
	}
	ctx = p.parentInventoryContext(ctx)
	cleanChild := filepath.Clean(childPath)
	for _, root := range p.parentRoots(childPath) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if parser.IsS3URI(root) {
			// S3 parents live outside local directory inventories; let the
			// full parse hydrate and resolve them.
			return true, nil
		}
		parentPaths, err := p.sources.findThreadSourceFiles(ctx, root, parentID)
		if err != nil {
			return false, err
		}
		p.sources.threadFiles.recordParent(
			ctx, root, parentID, parentPaths,
			CodexParentInventorySource{Agent: p.spec.agent, Path: childPath},
		)
		for _, path := range parentPaths {
			if filepath.Clean(path) != cleanChild &&
				parser.CodexSessionUUIDFromFilename(filepath.Base(path)) == parentID {
				return true, nil
			}
		}
	}
	return false, nil
}

// findThreadSourceFiles returns every rollout of a thread under sessionsDir,
// live or archived: its own file and each revert page (<thread>_<rollout>).
func (s codexSourceSet) findThreadSourceFiles(ctx context.Context, sessionsDir, threadID string) ([]string, error) {
	if !parser.IsValidSessionID(threadID) {
		return nil, nil
	}
	return s.threadFiles.find(ctx, sessionsDir, threadID)
}

func (s codexSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*2)
	seenShallow := make(map[string]struct{})
	for _, root := range s.roots {
		if parser.IsS3URI(root) {
			continue
		}
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"*" + parser.CodexRolloutSuffix, "*" + parser.CodexCompressedRolloutSuffix},
			DebounceKey:  string(s.agent) + ":sessions:" + root,
		})
		if !s.ownsCodexSidecars() {
			continue
		}
		shallowRoots := s.metadata.dirs(root)
		for _, shallow := range shallowRoots {
			shallow = filepath.Clean(shallow)
			if _, ok := seenShallow[shallow]; ok {
				continue
			}
			seenShallow[shallow] = struct{}{}
			roots = append(roots, parser.WatchRoot{
				Path:         shallow,
				Recursive:    false,
				IncludeGlobs: []string{parser.CodexSessionIndexFilename},
				DebounceKey:  string(s.agent) + ":index:" + shallow,
			})
		}
	}
	return parser.WatchPlan{Roots: roots}, nil
}

// ChangedPathRelevance classifies the direct children of Codex's home
// directory, which the watch observes without recursion for the title
// index. Codex also keeps its own SQLite databases, logs, lock files, and
// caches there and changes them constantly; none of them holds session data.
// Activity hints in history.jsonl are polled separately and do not need the
// watch. The title index is data. A transcript root, or a directory that
// holds one, stays unclassified, as does everything under the transcript
// roots, for SourcesForChangedPath to map.
func (s codexSourceSet) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	if !s.ownsCodexSidecars() || req.WatchRoot == "" {
		return parser.ChangedPathUnclassified, nil
	}
	home := filepath.Clean(req.WatchRoot)
	path := filepath.Clean(req.Path)
	if filepath.Dir(path) != home || !s.isMetadataDir(home) {
		return parser.ChangedPathUnclassified, nil
	}
	if filepath.Base(path) == parser.CodexSessionIndexFilename {
		return parser.ChangedPathDataBearing, nil
	}
	for _, root := range s.roots {
		if !parser.IsS3URI(root) && parser.IsWithinRoot(path, root) {
			return parser.ChangedPathUnclassified, nil
		}
	}
	return parser.ChangedPathNonData, nil
}

// isMetadataDir reports whether dir is the metadata directory of a local
// transcript root, which the watch plan observes for the title index.
func (s codexSourceSet) isMetadataDir(dir string) bool {
	for _, root := range s.roots {
		if parser.IsS3URI(root) {
			continue
		}
		for _, candidate := range s.metadata.dirs(root) {
			if filepath.Clean(candidate) == dir {
				return true
			}
		}
	}
	return false
}

func (s codexSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ownsCodexSidecars() &&
		filepath.Base(req.Path) == parser.CodexSessionIndexFilename {
		return s.sourcesForIndexPath(ctx, req.Path)
	}
	compressed := isCompressedCodexRolloutPath(req.Path)
	req.Path = CodexCurrentRolloutPath(req.Path)
	for _, root := range s.roots {
		source, ok := s.sourceRef(root, req.Path, true)
		if !ok {
			source, ok = s.directPathSource(root, req.Path, true)
		}
		if !ok && sourceset.JSONLMissingPathFallbackAllowed(req) {
			source, ok = s.sourceRef(root, req.Path, false)
			if !ok {
				source, ok = s.directPathSource(root, req.Path, false)
			}
		}
		if ok {
			// Archiving preserves the rollout name. Probe the dated and flat
			// locations before a removal needs a lookup by UUID.
			if compressed || isCompressedCodexRolloutPath(req.Path) || req.EventKind == "remove" {
				preferred, err := s.preferredKnownRolloutSource(ctx, source)
				if err != nil {
					return nil, err
				}
				source = preferred
			}
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s codexSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		path = CodexCurrentRolloutPath(path)
		for _, root := range s.roots {
			if source, ok := s.sourceRef(root, path, true); ok {
				if !req.RequireFreshSource || req.PreferStoredSource {
					return source, true, nil
				}
				preferred, err := s.preferredKnownRolloutSource(ctx, source)
				return preferred, err == nil, err
			}
			if source, ok := s.directPathSource(root, path, true); ok {
				if !req.RequireFreshSource || req.PreferStoredSource {
					return source, true, nil
				}
				preferred, err := s.preferredKnownRolloutSource(ctx, source)
				return preferred, err == nil, err
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	return s.findCanonicalSource(ctx, req.RawSessionID)
}

func (s codexSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("codex source path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	inode, device := parser.SourceFileIdentityForPath(path, info)
	mtime := info.ModTime().UnixNano()
	if s.agent == parser.AgentCodex {
		mtime = s.metadata.EffectiveMtime(path, mtime)
	}
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    info.Size(),
		MTimeNS: mtime,
		Inode:   inode,
		Device:  device,
		Hash:    hash,
	}, nil
}

func (s codexSourceSet) pathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case codexSource:
		return CodexCurrentRolloutPath(src.Path), src.Path != ""
	case *codexSource:
		if src != nil && src.Path != "" {
			return CodexCurrentRolloutPath(src.Path), true
		}
	case sourceset.MaterializedFileSource:
		return src.Path, src.Path != ""
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		candidate = CodexCurrentRolloutPath(candidate)
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate, true); ok {
				src := ref.Opaque.(codexSource)
				return src.Path, true
			}
			if ref, ok := s.directPathSource(root, candidate, true); ok {
				src := ref.Opaque.(codexSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s codexSourceSet) sourcesForIndexPath(
	ctx context.Context,
	indexPath string,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	indexDir := filepath.Dir(indexPath)
	for _, root := range s.roots {
		if sessions := CodexLabeledIndexSessions(root, indexPath); sessions != "" {
			var sources []parser.SourceRef
			for _, path := range s.discoverSessionPaths(sessions) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if ref, ok := s.sourceRef(root, path, true); ok {
					sources = append(sources, ref)
				}
			}
			return sources, nil
		}
	}
	return s.discover(ctx, func(root string) bool {
		return slices.Contains(s.metadata.dirs(root), indexDir)
	}, false)
}

func (s codexSourceSet) sourceRef(
	root string,
	path string,
	requireRegular bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	layout, uuid, ok := parser.CodexSessionPathInfo(root, path)
	if !ok || uuid == "" {
		return parser.SourceRef{}, false
	}
	if requireRegular && !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	labelRoot, label := CodexSourceLabelRoot(s.roots, path)
	if label != "" {
		root = labelRoot
	}
	return parser.SourceRef{
		Provider:       s.agent,
		Key:            parser.CodexSourceKey(s.agent, uuid),
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: codexSource{
			Root:   root,
			Path:   path,
			UUID:   uuid,
			Layout: layout,
		},
	}, true
}

func (s codexSourceSet) directPathSource(
	root string,
	path string,
	requireRegular bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !parser.HasCodexRolloutSuffix(path) || !parser.PathUnderRoot(root, path) {
		return parser.SourceRef{}, false
	}
	if requireRegular && !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	return parser.SourceRef{
		Provider:       s.agent,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: codexSource{
			Root: root,
			Path: path,
		},
	}, true
}

// preferredKnownRolloutSource checks the known filename in each supported
// layout. Compression keeps that filename and only adds .zst. Do not turn a
// changed-path event into a UUID scan over every session in every root.
func (s codexSourceSet) preferredKnownRolloutSource(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceRef, error) {
	src, ok := source.Opaque.(codexSource)
	if !ok || src.UUID == "" {
		return source, nil
	}
	name := filepath.Base(codexPlainRolloutPath(src.Path))
	relativePaths := []string{name}
	if src.Layout == parser.CodexLayoutDated {
		if day, err := filepath.Rel(src.Root, filepath.Dir(src.Path)); err == nil {
			relativePaths = append(relativePaths, filepath.Join(day, name))
		}
	} else {
		// Flat archives retain the timestamp in the original rollout name.
		date, _, _ := strings.Cut(strings.TrimPrefix(name, "rollout-"), "T")
		if day, err := time.Parse("2006-01-02", date); err == nil {
			relativePaths = append(relativePaths, filepath.Join(day.Format("2006/01/02"), name))
		}
	}
	best := source
	found := false
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, err
		}
		if parser.IsS3URI(root) {
			continue
		}
		for _, relative := range relativePaths {
			for _, suffix := range []string{"", ".zst"} {
				candidate, ok := s.sourceRef(root, filepath.Join(root, relative)+suffix, true)
				if ok && (!found || preferCodexSource(candidate, best)) {
					best, found = candidate, true
				}
			}
		}
	}
	return best, nil
}

func (s codexSourceSet) findCanonicalSource(ctx context.Context, uuid string) (parser.SourceRef, bool, error) {
	var best parser.SourceRef
	foundExisting := false
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		paths := []string{s.findSourceFile(root, uuid)}
		if s.agent == parser.AgentCodex {
			dirs, err := labeledSessionDirs(ctx, root)
			if err != nil {
				return parser.SourceRef{}, false, err
			}
			for _, dir := range dirs {
				paths = append(paths, s.discoverSessionPaths(dir)...)
			}
		}
		for _, path := range paths {
			if parser.ExtractUUIDFromRollout(filepath.Base(path)) != uuid {
				continue
			}
			candidate, ok := s.sourceRef(root, path, true)
			if ok && (!foundExisting || preferCodexSource(candidate, best)) {
				best = candidate
				foundExisting = true
			}
		}
	}
	return best, foundExisting, nil
}

const codexLabeledSourceClass = 2

// CodexLabeledSource reports whether a source belongs to a labeled run home.
func CodexLabeledSource(roots []string, path string) bool {
	return parser.CodexRunHome(path) != "" || CodexSourceLabelForRoots(roots, path) != ""
}

// CodexSourceRank ranks a source for duplicate selection.
func CodexSourceRank(source parser.SourceRef) parser.ReconciliationSourceRank {
	src, ok := source.Opaque.(codexSource)
	if !ok || !CodexLabeledSource([]string{src.Root}, src.Path) {
		return parser.ReconciliationSourceRank{}
	}
	path := src.Path
	if plain := codexPlainRolloutPath(path); isCompressedCodexRolloutPath(path) && parser.IsRegularFile(plain) {
		path = plain
	}
	var recency int64
	if info, err := os.Stat(path); err == nil {
		recency = info.ModTime().UnixNano()
	}
	tieBreak := int64(1)
	if isCompressedCodexRolloutPath(src.Path) {
		tieBreak = 0
	}
	return parser.ReconciliationSourceRank{
		Class: codexLabeledSourceClass, Recency: recency, TieBreak: tieBreak, Path: src.Path,
	}
}

// PreferLabeledCodexSource compares labeled copies, or leaves ordinary copies to the caller.
func PreferLabeledCodexSource(candidate, current parser.SourceRef) (preferred, compared bool) {
	candRank, currRank := CodexSourceRank(candidate), CodexSourceRank(current)
	if candRank.Class != 0 || currRank.Class != 0 {
		if candRank.Class != currRank.Class {
			return candRank.Class > currRank.Class, true
		}
		if candRank.Recency != currRank.Recency {
			return candRank.Recency > currRank.Recency, true
		}
		if candRank.TieBreak != currRank.TieBreak {
			return candRank.TieBreak > currRank.TieBreak, true
		}
		return candRank.Path < currRank.Path, true
	}
	return false, false
}

// preferCodexSource ranks labeled copies by recency and keeps ordinary layout precedence.
func preferCodexSource(candidate, current parser.SourceRef) bool {
	if preferred, compared := PreferLabeledCodexSource(candidate, current); compared {
		return preferred
	}
	if candidate.Provider == parser.AgentCodex {
		if later, compared := LaterRolloutCopy(candidate.DisplayPath, current.DisplayPath); compared {
			return later
		}
	}
	cand := candidate.Opaque.(codexSource)
	curr := current.Opaque.(codexSource)
	if cand.Layout != curr.Layout {
		return cand.Layout == parser.CodexLayoutDated
	}
	return preferCodexRolloutPath(candidate.DisplayPath, current.DisplayPath)
}

// preferCodexRolloutPath orders two files of one session within a layout:
// the plain rollout before the compressed one, because Codex appends to the
// plain file and unpacks a resumed thread back to it, then the lexically
// smaller path.
// This is representation precedence. A suffix alone does not establish which
// of two independently imported copies has newer content; Codex compression
// does not create divergent copies across configured roots.
func preferCodexRolloutPath(candidate, current string) bool {
	candCompressed := isCompressedCodexRolloutPath(candidate)
	currCompressed := isCompressedCodexRolloutPath(current)
	if candCompressed != currCompressed {
		return !candCompressed
	}
	return candidate < current
}

func codexProviderUserMessageCount(messages []parser.ParsedMessage) int {
	count := 0
	for _, message := range messages {
		if message.Role == parser.RoleUser && !message.IsSystem && message.SourceSubtype != parser.SourceSubtypeToolResult && message.Content != "" {
			count++
		}
	}
	return count
}

func codexProviderTokenTotals(
	messages []parser.ParsedMessage,
) (totalOut int, peakCtx int, hasTotalOut bool, hasPeakCtx bool) {
	for _, message := range messages {
		if message.HasOutputTokens {
			totalOut += message.OutputTokens
			hasTotalOut = true
		}
		if message.HasContextTokens &&
			(!hasPeakCtx || message.ContextTokens > peakCtx) {
			peakCtx = message.ContextTokens
			hasPeakCtx = true
		}
	}
	return totalOut, peakCtx, hasTotalOut, hasPeakCtx
}

func codexIncrementalTermination(
	lastTaskEvent string,
) *parser.TerminationStatus {
	status := classifyCodexTermination(lastTaskEvent)
	if status == "" {
		return nil
	}
	return &status
}

func codexProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ActivityHints:        parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilitySupported,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilitySupported,
			VerifiedLocalStat:    parser.CapabilitySupported,
			MultiFileStatHash:    parser.CapabilitySupported,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		RawCapture: parser.RawCaptureCapabilities{
			Support:  parser.CapabilitySupported,
			Shape:    parser.RawCaptureShapeFiles,
			Append:   parser.RawCaptureAppendOne,
			Snapshot: parser.RawCaptureSnapshotNone,
		},
	}
}

func (p *codexProvider) Metadata() CodexMetadata { return p.sources.metadata }
