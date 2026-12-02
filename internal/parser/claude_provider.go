package parser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

var (
	_ Provider                          = (*claudeProvider)(nil)
	_ S3Provider                        = (*claudeProvider)(nil)
	_ RawCaptureProvider                = (*claudeProvider)(nil)
	_ RawCaptureSourceProvider          = (*claudeProvider)(nil)
	_ StreamingRawCaptureSourceProvider = (*claudeProvider)(nil)
)

type claudeProviderFactory struct {
	def AgentDef
}

func newClaudeProviderFactory(def AgentDef) ProviderFactory {
	return claudeProviderFactory{def: cloneAgentDef(def)}
}

func (f claudeProviderFactory) Definition() AgentDef {
	return cloneAgentDef(f.def)
}

func (f claudeProviderFactory) Capabilities() Capabilities {
	return claudeProviderCapabilities()
}

func (f claudeProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg = cfg.Clone()
	return &claudeProvider{
		Def:     cloneAgentDef(f.def),
		Caps:    claudeProviderCapabilities(),
		Config:  cfg,
		sources: newClaudeSourceSet(cfg.Roots),
	}
}

type claudeProvider struct {
	ProviderBase
	sources claudeSourceSet
}

func (p *claudeProvider) Discover(ctx context.Context) ([]SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *claudeProvider) DiscoverEach(ctx context.Context, yield func(SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *claudeProvider) DiscoverScopesEach(ctx context.Context, scopes []ReconciliationScope, yield func(SourceRef) error) error {
	return p.sources.DiscoverScopesEach(ctx, scopes, yield)
}

func (p *claudeProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(SourceRef) error,
) (bool, error) {
	ctx = withRawCaptureStreamingTraversal(ctx)
	var incomplete error
	for rootIndex, root := range p.sources.roots {
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		if isS3URI(root) {
			continue
		}
		err := p.sources.discoverEachRoot(ctx, root, func(source SourceRef) error {
			for _, earlierRoot := range p.sources.roots[:rootIndex] {
				earlier, ok := p.sources.sourceRefFromPath(
					earlierRoot, source.DisplayPath,
				)
				if ok && earlier.Key == source.Key {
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
		rootErr, ok := rawCaptureIncompleteRootError(p.Def.Type, root, err)
		if !ok {
			return false, err
		}
		incomplete = errors.Join(incomplete, rootErr)
	}
	return incomplete == nil, incomplete
}

func (p *claudeProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return p.sources.RawCaptureSourcesForChangedPath(ctx, req)
}

func (p *claudeProvider) WatchPlan(ctx context.Context) (WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *claudeProvider) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *claudeProvider) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	req = ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *claudeProvider) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *claudeProvider) PlanRawCapture(
	ctx context.Context,
	source SourceRef,
) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(claudeSource)
	if !ok || src.Root == "" || src.Path == "" || isS3URI(src.Root) {
		return RawCapturePlan{}, invalidRawCapturePlan("claude source is not a local discovered transcript")
	}
	rel, err := filepath.Rel(src.Root, src.Path)
	if err != nil {
		return RawCapturePlan{}, invalidRawCapturePlan(
			"resolve claude source path: %s", rawCaptureFilesystemError(err),
		)
	}
	entries := []RawCaptureEntry{{
		Path:       filepath.ToSlash(rel),
		LocalPath:  src.Path,
		Appendable: true,
	}}
	// Background-fork lineage resolution reads sibling top-level project
	// transcripts, so a project-level capture must carry them as appendable
	// inputs. Provider ownership stays here: no hosted parser or classifier
	// duplicates this set.
	if claudeSourceIsProjectLevel(source, src.Path) {
		siblings, err := claudeLineageCaptureSiblings(ctx, src.Path)
		if err != nil {
			return RawCapturePlan{}, err
		}
		for _, sibling := range siblings {
			siblingRel, err := filepath.Rel(src.Root, sibling)
			if err != nil {
				return RawCapturePlan{}, invalidRawCapturePlan(
					"resolve Claude lineage sibling: %s", rawCaptureFilesystemError(err),
				)
			}
			entries = append(entries, RawCaptureEntry{
				Path: filepath.ToSlash(siblingRel), LocalPath: sibling, Appendable: true,
			})
		}
	}
	sidecars, err := claudeLayoutSidecarFiles(ctx, src.Path)
	if err != nil {
		return RawCapturePlan{}, invalidRawCapturePlan(
			"read Claude tool results: %s", rawCaptureFilesystemError(err),
		)
	}
	if metaPath, ok := ClaudeSubagentMetaPath(src.Path); ok && IsRegularFile(metaPath) {
		sidecars = append(sidecars, metaPath)
		slices.Sort(sidecars)
		sidecars = slices.Compact(sidecars)
	}
	for _, path := range sidecars {
		rel, err := filepath.Rel(src.Root, path)
		if err != nil {
			return RawCapturePlan{}, invalidRawCapturePlan(
				"resolve Claude tool result: %s", rawCaptureFilesystemError(err),
			)
		}
		entries = append(entries, RawCaptureEntry{
			Path: filepath.ToSlash(rel), LocalPath: path,
		})
	}
	return RawCapturePlan{
		ConfiguredRoot: src.Root,
		CaptureRoot:    src.Root,
		SourceKey:      source.Key,
		Entries:        entries,
	}, nil
}

// ComputeMultiFileStatHash implements parser.MultiFileStatHasher for the
// Claude transcript. Tool-result companions are immutable and do not affect
// the transcript freshness gate; raw capture enumerates them separately.
// Subagent transcripts fold their sibling .meta.json so a sidecar written
// after the initial parse invalidates stat-verified freshness.
// digest exists so stat-verified freshness persists in provider_freshness
// across process restarts, sparing a fresh engine (daemon restart or a
// one-shot CLI sync) the full-content hash that Fingerprint performs for
// every unchanged transcript. The ctime term in the tuple preserves the
// in-place-rewrite detection the content hash provided.
func claudeMultiFileStatHash(idx *ClaudeSubagentIndex, chatPath string) uint64 {
	metaPaths, err := claudeSubagentMetaPaths(idx, chatPath)
	if err != nil {
		return 0
	}
	return fileStatTupleDigest(0xC1, append([]string{chatPath}, metaPaths...)...)
}

func (p *claudeProvider) ComputeMultiFileStatHash(chatPath string) uint64 {
	return claudeMultiFileStatHash(nil, chatPath)
}

// ClaudeMultiFileStatHash computes the same multi-file stat digest as
// claudeProvider.ComputeMultiFileStatHash while reusing any pass-scoped
// ClaudeSubagentIndex attached to ctx.
func ClaudeMultiFileStatHash(ctx context.Context, chatPath string) uint64 {
	return claudeMultiFileStatHash(claudeSubagentIndexFrom(ctx), chatPath)
}

func (p *claudeProvider) ParseSourceSize(ctx context.Context, source SourceRef) (int64, error) {
	path, ok := p.sources.pathFromSource(source)
	if !ok {
		return 0, errors.New("claude source path unavailable")
	}
	paths, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
	if err != nil {
		return 0, err
	}
	return claudeLayoutParseSourceSize(ctx, append(paths, path))
}

func (p *claudeProvider) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return ParseOutcome{}, errors.New("claude source path unavailable")
	}
	machine := firstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	project := claudeProviderProject(ctx, req.Source.ProjectHint, path)
	var persistedOutputPathResolver func(string) (string, bool)
	if req.StoredPathResolver != nil {
		// Stored companions can carry a canonical machine-qualified
		// spelling (remote mirrors) or the raw recorded path (hosted raw
		// materializations); try both before falling back to the on-disk
		// layout, mirroring the shared Claude-layout provider contract.
		persistedOutputPathResolver = func(path string) (string, bool) {
			if local, ok := req.StoredPathResolver(path); ok {
				return local, true
			}
			return req.StoredPathResolver(machine + ":" + path)
		}
	}
	opts := claudeParseOptions{
		siblingLineage:              claudeSourceIsProjectLevel(req.Source, path),
		persistedOutputPathResolver: persistedOutputPathResolver,
		aiTitleFallback:             true,
		subagentMetaTitle:           true,
	}
	results, excludedIDs, err := claudeParseFile(ctx, path, project, machine, opts)
	if err != nil {
		return ParseOutcome{}, err
	}
	if req.Fingerprint.Hash != "" {
		for i := range results {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}
	// A sub-agent that ran again under a second parent session wrote a second
	// transcript with the same name. Both are the same sub-agent session, so the
	// later entries are appended here rather than colliding with the first
	// file's session row and replacing it.
	results, joined, err := p.joinClaudeSubagentContinuations(
		ctx, path, project, machine, opts, results,
	)
	if err != nil {
		return ParseOutcome{}, err
	}
	InferRelationshipTypes(results)
	out := make([]ParseResultOutcome, 0, len(results))
	for _, result := range results {
		if _, _, subagent := claudeSubagentTranscriptRel(result.Session.File.Path); subagent &&
			result.Session.ClaudeSubagentSources == nil {
			result.Session.ClaudeSubagentSources = []string{result.Session.File.Path}
		}
		out = append(out, ParseResultOutcome{
			Result:      result,
			DataVersion: DataVersionCurrent,
		})
	}
	return ParseOutcome{
		Results:            out,
		ExcludedSessionIDs: excludedIDs,
		ResultSetComplete:  true,
		ForceReplace:       joined,
	}, nil
}

// ClaudeUploadParser is implemented by the Claude provider to parse a
// standalone, out-of-root Claude transcript file (such as an HTTP upload)
// under a caller-supplied project name. Uploads do not live under a
// configured root, so the normal discovery/source-resolution path does not
// apply; callers obtain this via NewProvider(AgentClaude, ...) and a type
// assertion.
type ClaudeUploadParser interface {
	// ParseUploadedTranscript parses the transcript at path and files the
	// resulting sessions under project. The project is authoritative: unlike
	// the discovered-session Parse path, it is not overridden by any cwd
	// recorded in the transcript, because an upload is filed under a
	// user-chosen project rather than a workspace path on this machine.
	ParseUploadedTranscript(ctx context.Context, path, project, machine string) ([]ParseResult, error)
}

func (p *claudeProvider) ParseUploadedTranscript(
	ctx context.Context, path, project, machine string,
) ([]ParseResult, error) {
	machine = firstNonEmptyJSONLString(machine, p.Config.Machine)
	results, _, err := claudeParseFile(ctx, path, project, machine, claudeParseOptions{
		uploadIdentity: true,
	})
	if err != nil {
		return nil, err
	}
	InferRelationshipTypes(results)
	return results, nil
}

func (p *claudeProvider) ParseIncremental(
	ctx context.Context,
	req IncrementalRequest,
) (IncrementalOutcome, IncrementalStatus, error) {
	if err := ctx.Err(); err != nil {
		return IncrementalOutcome{}, IncrementalUnsupported, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return IncrementalOutcome{}, IncrementalUnsupported,
			errors.New("claude source path unavailable")
	}
	if req.Offset > 0 && req.Fingerprint.Size < req.Offset {
		return IncrementalOutcome{ForceReplace: true},
			IncrementalNeedsFullParse, nil
	}
	if req.Fingerprint.Size == req.Offset {
		return IncrementalOutcome{}, IncrementalNoNewData, nil
	}
	siblings, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
	if err != nil {
		return IncrementalOutcome{}, IncrementalNeedsFullParse, err
	}
	if len(siblings) > 0 {
		// This sub-agent session's messages end in a companion transcript under
		// another parent, so an offset into this file is not the end of the
		// session: appending its tail would interleave with entries that already
		// carry later ordinals. The session rebuilds authoritatively. The check
		// sits after the no-new-data arm so an unchanged transcript never pays
		// for the companion lookup.
		return IncrementalOutcome{ForceReplace: true},
			IncrementalNeedsFullParse, nil
	}
	newMsgs, links, endedAt, consumed, err := claudeParseSessionFrom(
		ctx,
		path,
		req.Offset,
		claudeIncrementalScan{
			startOrdinal:  req.StartOrdinal,
			lastEntryUUID: req.LastEntryUUID,
			stored: claudeStoredIdentity{
				agentLabel:  req.StoredAgentLabel,
				entrypoint:  req.StoredEntrypoint,
				sessionKind: req.StoredSessionKind,
			},
			storedLinearParse:         req.StoredClaudeLinearParse,
			storedTailClaudeMessageID: req.StoredLastClaudeMessageID,
			storedTailTimestamp:       req.StoredTailTimestamp,
			storedSessionName:         req.StoredSessionName,
			storedPRLinks:             req.StoredPRLinks,
		},
	)
	if err != nil {
		if IsIncrementalFullParseFallback(err) || errorsIsClaudeDAG(err) {
			// Both fallbacks require a replacing write. Explicit
			// fallbacks update already-stored rows; a detected DAG
			// fork means the full parse may drop or re-branch stored
			// messages (small-gap retries follow the latest child),
			// which the append-only write path would silently retain.
			return IncrementalOutcome{ForceReplace: true},
				IncrementalNeedsFullParse, nil
		}
		return IncrementalOutcome{}, IncrementalNeedsFullParse, err
	}
	if len(newMsgs) == 0 {
		if consumed > 0 {
			return IncrementalOutcome{
				SessionID:     req.SessionID,
				SubagentLinks: links,
				EndedAt:       endedAt,
				ConsumedBytes: consumed,
			}, IncrementalApplied, nil
		}
		return IncrementalOutcome{}, IncrementalNoNewData, nil
	}
	if req.StoredUserMessageCount == 0 && req.StoredSessionKind == "" && req.StoredEntrypoint == "sdk-cli" && slices.ContainsFunc(newMsgs, isRealClaudeUserMessage) {
		return IncrementalOutcome{ForceReplace: true}, IncrementalNeedsFullParse, nil
	}
	totalOut, peakCtx, hasTotalOut, hasPeakCtx := claudeProviderTokenTotals(newMsgs)
	return IncrementalOutcome{
		SessionID:            req.SessionID,
		Messages:             newMsgs,
		SubagentLinks:        links,
		EndedAt:              endedAt,
		ConsumedBytes:        consumed,
		MessageCount:         len(newMsgs),
		UserMessageCount:     claudeProviderUserMessageCount(newMsgs),
		TotalOutputTokens:    totalOut,
		PeakContextTokens:    peakCtx,
		HasTotalOutputTokens: hasTotalOut,
		HasPeakContextTokens: hasPeakCtx,
	}, IncrementalApplied, nil
}

type claudeSource struct {
	Root string
	Path string
}

// claudeSourceIsProjectLevel reports whether a discovered local source
// is a top-level project transcript (root/<project>/<session>.jsonl).
// Only those participate in background-fork sibling lineage: subagent
// transcripts, materialized s3 objects, and uploads never do.
func claudeSourceIsProjectLevel(source SourceRef, path string) bool {
	var root string
	switch src := source.Opaque.(type) {
	case claudeSource:
		root = src.Root
	case *claudeSource:
		if src == nil {
			return false
		}
		root = src.Root
	default:
		return false
	}
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 2 && strings.HasSuffix(parts[1], ".jsonl") &&
		!strings.HasPrefix(parts[1], "agent-")
}

// claudeLayoutSpec parameterizes claudeSourceSet over the agents that store
// transcripts in Claude Code's projects layout
// (<root>/<project>/<session>.jsonl with optional subagents/ trees and
// per-session tool-results/ companion directories). Discovery, watch,
// changed-path classification, find, and fingerprint plumbing are identical
// across these agents; only the labels and the sidecar-freshness contract
// differ. Parse semantics stay on each provider: Claude keeps incremental
// appends and sibling lineage, while ICodeMate CLI relabels the shared DAG
// parse onto its own agent and ID prefix.
type claudeLayoutSpec struct {
	agent         AgentType
	dirLabel      string
	debounceScope string
	watchGlobs    []string
	listFiles     func(string) []DiscoveredFile
	// sidecarSources includes persisted tool-result companions in source
	// fingerprints and, for sync, maps a root session's companion to its
	// subagent transcripts too. The Claude provider keeps this off: its
	// stored fingerprints hash only the transcript, and switching to
	// composite hashes would invalidate every archived Claude fingerprint and
	// force a full reparse. Every spec maps a companion to its owning
	// transcript, because a remote mirror journal lists companions and the
	// local watcher delivers every file under the root. Raw capture always
	// maps a root companion to the subagents, whose capture plans upload it.
	sidecarSources bool
}

func claudeLayoutSpecClaude() claudeLayoutSpec {
	return claudeLayoutSpec{
		agent:         AgentClaude,
		dirLabel:      "Claude project directory",
		debounceScope: "projects",
		watchGlobs:    []string{"*.jsonl", "agent-*.meta.json"},
		listFiles:     ClaudeProjectSessionFiles,
	}
}

type claudeSourceSet struct {
	spec  claudeLayoutSpec
	roots []string
}

func newClaudeSourceSet(roots []string) claudeSourceSet {
	return newClaudeLayoutSourceSet(claudeLayoutSpecClaude(), roots)
}

func newClaudeLayoutSourceSet(
	spec claudeLayoutSpec, roots []string,
) claudeSourceSet {
	return claudeSourceSet{spec: spec, roots: cleanJSONLRoots(roots)}
}

func (s claudeSourceSet) Discover(ctx context.Context) ([]SourceRef, error) {
	var sources []SourceRef
	seen := make(map[string]struct{})
	subagentIdx := claudeSubagentIndexFrom(ctx)
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var files []DiscoveredFile
		if s.spec.agent == AgentClaude && subagentIdx != nil {
			files = projectJSONLSessionFiles(root, AgentClaude, claudeS3Scanner, nil, subagentIdx)
		} else {
			files = s.spec.listFiles(root)
		}
		for _, file := range files {
			source, ok := s.discoveredSourceRef(root, file)
			if !ok {
				continue
			}
			addJSONLSource(source, &sources, seen)
		}
	}
	sortJSONLSources(sources)
	return sources, nil
}

func (s claudeSourceSet) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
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

func (s claudeSourceSet) DiscoverScopesEach(
	ctx context.Context, scopes []ReconciliationScope, yield func(SourceRef) error,
) error {
	paths := make(map[string][]string)
	for _, scope := range scopes {
		for _, root := range scope.TraversalRoots {
			configuredRoot, ok := s.matchingScopeRoot(root)
			if !ok {
				continue
			}
			cleanRoot := cleanReconciliationScopeRoot(configuredRoot)
			for _, proof := range scope.PhysicalProofScopes {
				path := filepath.Clean(proof.Path)
				if !reconciliationScopeWithinOrSame(cleanReconciliationScopeRoot(path), cleanRoot) {
					continue
				}
				paths[configuredRoot] = append(paths[configuredRoot], path)
			}
		}
	}
	var incomplete error
	emit := func(source SourceRef) error {
		if err := yield(source); err != nil {
			return discoveryYieldError{cause: err}
		}
		return nil
	}
	for _, root := range slices.Sorted(maps.Keys(paths)) {
		slices.Sort(paths[root])
		var covered []string
		for _, path := range paths[root] {
			if slices.ContainsFunc(covered, func(parent string) bool {
				return reconciliationScopeWithinOrSame(path, parent)
			}) {
				continue
			}
			covered = append(covered, path)
			var err error
			if reconciliationScopeSamePath(cleanReconciliationScopeRoot(root), cleanReconciliationScopeRoot(path)) {
				err = s.discoverEachRoot(ctx, root, emit)
			} else {
				err = s.streamLocalSubtree(ctx, root, path, true, yield)
			}
			if cause, ok := discoveryYieldCause(err); ok {
				return cause
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
	}
	return incomplete
}

func (s claudeSourceSet) matchingScopeRoot(candidate string) (string, bool) {
	cleanCandidate := cleanReconciliationScopeRoot(candidate)
	for _, root := range s.roots {
		if reconciliationScopeSamePath(cleanReconciliationScopeRoot(root), cleanCandidate) {
			return root, true
		}
	}
	return "", false
}

func (s claudeSourceSet) discoverEachRoot(
	ctx context.Context,
	root string,
	yield func(SourceRef) error,
) error {
	if strings.HasPrefix(root, "s3://") {
		for _, file := range s.spec.listFiles(root) {
			source, ok := s.discoveredSourceRef(root, file)
			if ok {
				if err := yield(source); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return s.streamLocalRoot(ctx, root, yield)
}

func (s claudeSourceSet) streamLocalRoot(
	ctx context.Context, root string, yield func(SourceRef) error,
) error {
	var incomplete error
	err := streamDirectoryEntries(ctx, root, func(project os.DirEntry) error {
		isProjectDir, dirErr := streamingDirCandidateOrIncomplete(
			s.spec.agent, s.spec.dirLabel, project, root,
		)
		if dirErr != nil {
			incomplete = errors.Join(incomplete, dirErr)
			return nil
		}
		if !isProjectDir {
			return nil
		}
		projectRoot := filepath.Join(root, project.Name())
		err := s.streamLocalSubtree(ctx, root, projectRoot, false, yield)
		if err == nil {
			return nil
		}
		if _, ok := discoveryYieldCause(err); ok {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		incomplete = errors.Join(incomplete, err)
		return nil
	})
	if cause, ok := discoveryYieldCause(err); ok {
		return cause
	}
	return errors.Join(incomplete, err)
}

func (s claudeSourceSet) streamLocalSubtree(ctx context.Context, root, path string, allowMissing bool, yield func(SourceRef) error) error {
	info, err := os.Stat(path)
	if allowMissing && errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if allowMissing && errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		return incompleteDiscoveryError(s.spec.agent, "resolve "+s.spec.dirLabel+" "+path, err)
	}
	emit := func(path string, entry os.DirEntry) error {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		if source, ok := s.sourceRef(root, path); ok {
			return yield(source)
		}
		return nil
	}
	if !info.IsDir() {
		if !allowMissing {
			return incompleteDiscoveryError(s.spec.agent, "resolve "+s.spec.dirLabel+" "+path, syscall.ENOTDIR)
		}
		if err := emit(path, fs.FileInfoToDirEntry(info)); err != nil {
			return discoveryYieldError{cause: err}
		}
		return nil
	}
	return streamDirectoryTreeRecursive(ctx, path, emit)
}

// discoveredSourceRef builds the SourceRef for one enumerated session file.
// Local files resolve through the regular file-backed source ref; s3://
// objects (which spec.listFiles enumerates via the agent's S3 scanner) carry
// their durable object metadata in the Opaque payload, because the
// IsRegularFile gate that sourceRef applies to a local path would otherwise drop
// every remote object.
func (s claudeSourceSet) discoveredSourceRef(
	root string, file DiscoveredFile,
) (SourceRef, bool) {
	if strings.HasPrefix(file.Path, "s3://") {
		return s3SourceRefFromDiscoveredFile(root, file), true
	}
	return s.sourceRef(root, file.Path)
}

func (s claudeSourceSet) WatchPlan(context.Context) (WatchPlan, error) {
	roots := make([]WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		if isS3URI(root) {
			continue
		}
		roots = append(roots, WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: s.spec.watchGlobs,
			DebounceKey: string(s.spec.agent) + ":" +
				s.spec.debounceScope + ":" + root,
		})
	}
	return WatchPlan{Roots: roots}, nil
}

func (s claudeSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return s.sourcesForChangedPath(ctx, req, s.spec.sidecarSources)
}

// RawCaptureSourcesForChangedPath also maps a root session's tool result to
// its subagent transcripts, because a subagent's raw capture plan uploads the
// parent session's tool results.
func (s claudeSourceSet) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return s.sourcesForChangedPath(ctx, req, true)
}

func (s claudeSourceSet) sourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
	subagentResults bool,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The legacy classifier resolved Claude paths purely from their
	// project/session shape and only treated a stat failure as
	// "missing" when it was a definitive IsNotExist. A transient stat
	// error (for example a parent directory the watcher cannot read this
	// instant) must still classify so the change is not silently dropped.
	// Fall back to path-shape classification whenever the path is not
	// known to be absent.
	allowMissing := jsonlMissingPathFallbackAllowed(req) ||
		claudeChangedPathPresentButUnstatable(req.Path)
	if req.WatchRoot != "" {
		root := filepath.Clean(req.WatchRoot)
		if !s.hasRoot(root) {
			return nil, nil
		}
		if sources, err := s.sourcesForToolResultPath(
			root, req.Path, subagentResults,
		); err != nil || len(sources) > 0 {
			return sources, err
		}
		if source, ok := s.sourceForSubagentMetaPath(root, req.Path); ok {
			return []SourceRef{source}, nil
		}
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if !ok {
			return nil, nil
		}
		return []SourceRef{source}, nil
	}
	for _, root := range s.roots {
		if sources, err := s.sourcesForToolResultPath(
			root, req.Path, subagentResults,
		); err != nil || len(sources) > 0 {
			return sources, err
		}
		if source, ok := s.sourceForSubagentMetaPath(root, req.Path); ok {
			return []SourceRef{source}, nil
		}
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if ok {
			return []SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s claudeSourceSet) sourceForSubagentMetaPath(
	root, changedPath string,
) (SourceRef, bool) {
	if s.spec.agent != AgentClaude || !strings.HasSuffix(changedPath, ".meta.json") {
		return SourceRef{}, false
	}
	jsonlPath := strings.TrimSuffix(changedPath, ".meta.json") + ".jsonl"
	if _, _, ok := claudeSubagentTranscriptRel(jsonlPath); !ok {
		return SourceRef{}, false
	}
	return s.sourceRef(root, jsonlPath)
}

func (s claudeSourceSet) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceForPath(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := claudeFindSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return SourceRef{}, false, nil
}

func (s claudeSourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return SourceFingerprint{}, fmt.Errorf(
			"%s source path unavailable", s.spec.agent,
		)
	}
	info, err := os.Stat(path)
	if err != nil {
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	var hash string
	if s.spec.sidecarSources {
		hash, size, mtime, err = claudeLayoutCompositeFingerprint(ctx, path, info)
	} else {
		hash, err = hashJSONLSourceFileContext(ctx, path)
	}
	if err != nil {
		return SourceFingerprint{}, err
	}
	inode, device := sourceFileIdentity(info)
	return SourceFingerprint{
		Key:     firstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    size,
		MTimeNS: mtime,
		Inode:   inode,
		Device:  device,
		Hash:    hash,
	}, nil
}

func (s claudeSourceSet) pathFromSource(source SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case claudeSource:
		return src.Path, src.Path != ""
	case *claudeSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	case MaterializedFileSource:
		return src.Path, src.Path != ""
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		for _, root := range s.roots {
			if ref, ok := s.sourceForPath(root, candidate); ok {
				src := ref.Opaque.(claudeSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s claudeSourceSet) sourceForPath(root, path string) (SourceRef, bool) {
	return s.sourceForChangedPath(root, path, false)
}

func (s claudeSourceSet) sourceForChangedPath(
	root,
	path string,
	allowMissing bool,
) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if allowMissing {
		return s.sourceRefFromPath(root, path)
	}
	return s.sourceRef(root, path)
}

func (s claudeSourceSet) sourceRef(root, path string) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !IsRegularFile(path) {
		return SourceRef{}, false
	}
	return s.sourceRefFromPath(root, path)
}

func (s claudeSourceSet) sourceRefFromPath(root, path string) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	project, ok := claudeProjectHintFromPath(root, path)
	if !ok {
		return SourceRef{}, false
	}
	source := SourceRef{
		Provider:       s.spec.agent,
		ConfiguredRoot: root,
		ContentPaths: func(ctx context.Context) ([]string, error) {
			paths, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
			if err != nil {
				return nil, err
			}
			paths = append(paths, path)
			var content []string
			for _, transcript := range paths {
				content = append(content, transcript)
				if meta, ok := ClaudeSubagentMetaPath(transcript); ok {
					content = append(content, meta)
				}
				if s.spec.agent != AgentClaude {
					sidecars, err := claudeLayoutSidecarFiles(ctx, transcript)
					if err != nil {
						return nil, err
					}
					content = append(content, sidecars...)
				}
			}
			if s.spec.agent == AgentCodeBuddy && filepath.Base(root) == "projects" && claudeSourceIsProjectLevel(SourceRef{Opaque: claudeSource{Root: root, Path: path}}, path) {
				catalog := filepath.Join(filepath.Dir(root), codebuddyCatalogDBName)
				content = append(content, SQLiteDBJournalPaths(catalog)...)
			}
			return content, nil
		},
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: claudeSource{
			Root: root,
			Path: path,
		},
	}
	if s.spec.agent == AgentClaude || s.spec.sidecarSources {
		source.ContentExcluded = func(ctx context.Context, matches func(string) bool) (bool, error) {
			if s.spec.agent == AgentClaude && claudeSourceIsProjectLevel(source, path) {
				excluded, err := claudeLineageExcluded(ctx, path, matches)
				if excluded || err != nil {
					return excluded, err
				}
			}
			transcripts, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
			if err != nil {
				return false, err
			}
			transcripts = append(transcripts, path)
			for _, transcript := range transcripts {
				check := claudeReferencedSidecarExcluded
				if s.spec.agent == AgentCodeBuddy {
					check = codebuddyReferencedSidecarExcluded
				}
				excluded, err := check(ctx, transcript, matches)
				if excluded || err != nil {
					return excluded, err
				}
			}
			return false, nil
		}
	}
	return source, true
}

func (s claudeSourceSet) hasRoot(root string) bool {
	for _, configured := range s.roots {
		if samePath(root, configured) {
			return true
		}
	}
	return false
}

// claudeChangedPathPresentButUnstatable reports whether a changed path
// resolves to something on disk that cannot be stat'd right now for a
// reason other than not existing (for example a parent directory with no
// read/exec permission). In that case the legacy classifier still
// recognized the path by shape, so the provider must classify it too.
func claudeChangedPathPresentButUnstatable(path string) bool {
	if path == "" {
		return false
	}
	if IsRegularFile(path) {
		return false
	}
	_, err := os.Lstat(path)
	if err == nil {
		// Present (lstat succeeded) but not a regular file via Stat,
		// e.g. stat blocked by parent-directory permissions.
		return true
	}
	return !os.IsNotExist(err)
}

func claudeProjectHintFromPath(root, path string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || rel == "" {
		return "", false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 2 && strings.HasSuffix(parts[1], ".jsonl") {
		stem := strings.TrimSuffix(parts[1], ".jsonl")
		if strings.HasPrefix(stem, "agent-") {
			return "", false
		}
		return parts[0], true
	}
	if len(parts) >= 4 && parts[2] == "subagents" &&
		strings.HasSuffix(parts[len(parts)-1], ".jsonl") {
		stem := strings.TrimSuffix(parts[len(parts)-1], ".jsonl")
		if strings.HasPrefix(stem, "agent-") {
			return parts[0], true
		}
	}
	return "", false
}

func claudeProviderProject(ctx context.Context, projectHint, path string) string {
	project := GetProjectName(projectHint)
	cwd, gitBranch := ExtractClaudeProjectHints(path)
	if cwd != "" {
		if p := ExtractProjectFromCwdWithBranchContext(ctx, cwd, gitBranch); p != "" {
			project = p
		}
	}
	return project
}

func errorsIsClaudeDAG(err error) bool {
	return errors.Is(err, ErrDAGDetected)
}

func claudeProviderUserMessageCount(msgs []ParsedMessage) int {
	count := 0
	for _, msg := range msgs {
		if msg.Role == RoleUser && !msg.IsSystem && len(msg.ToolResults) == 0 {
			count++
		}
	}
	return count
}

func claudeProviderTokenTotals(
	msgs []ParsedMessage,
) (totalOut int, peakCtx int, hasTotalOut bool, hasPeakCtx bool) {
	for _, msg := range msgs {
		msgHasCtx, msgHasOut := msg.TokenPresence()
		if msgHasOut {
			totalOut += msg.OutputTokens
			hasTotalOut = true
		}
		if msgHasCtx && (!hasPeakCtx || msg.ContextTokens > peakCtx) {
			peakCtx = msg.ContextTokens
			hasPeakCtx = true
		}
	}
	return totalOut, peakCtx, hasTotalOut, hasPeakCtx
}

func claudeProviderCapabilities() Capabilities {
	return Capabilities{
		Source: SourceCapabilities{
			DiscoverSources:      CapabilitySupported,
			StreamingDiscovery:   CapabilitySupported,
			WatchSources:         CapabilitySupported,
			ClassifyChangedPath:  CapabilitySupported,
			FindSource:           CapabilitySupported,
			CompositeFingerprint: CapabilitySupported,
			IncrementalAppend:    CapabilitySupported,
			MultiSessionSource:   CapabilitySupported,
			PerSessionErrors:     CapabilityNotApplicable,
			ExcludedSessions:     CapabilitySupported,
			ForceReplaceOnParse:  CapabilitySupported,
			VerifiedLocalStat:    CapabilitySupported,
			MultiFileStatHash:    CapabilitySupported,
			S3Discovery:          CapabilitySupported,
			PollMetadataScan:     CapabilitySupported,
		},
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			GitBranch:            CapabilitySupported,
			Relationships:        CapabilitySupported,
			Subagents:            CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			TerminationStatus:    CapabilitySupported,
			MalformedLineCount:   CapabilitySupported,
			Model:                CapabilitySupported,
			StopReason:           CapabilitySupported,
		},
		Sync: ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		RawCapture: RawCaptureCapabilities{
			Support:  CapabilitySupported,
			Shape:    RawCaptureShapeFiles,
			Append:   RawCaptureAppendMany,
			Snapshot: RawCaptureSnapshotNone,
		},
	}
}

// claudeReferencedSidecarExcluded reads a transcript only when a sidecar could match.
func claudeReferencedSidecarExcluded(ctx context.Context, path string, matches func(string) bool) (bool, error) {
	possible, err := claudeSidecarMayMatch(ctx, path, matches)
	if err != nil || !possible {
		return false, err
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	reader := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(reader)
	outputs := newClaudeSavedOutputs()
	matched := false
	check := func(ctx context.Context, sessionPath, resultPath string) (string, bool, error) {
		matched = matched || claudeSidecarPathMatches(sessionPath, resultPath, matches)
		return "", false, ctx.Err()
	}
	for {
		line, ok := reader.nextBytes()
		if !ok {
			break
		}
		if _, err := resolveClaudePersistedToolResultsWithReader(ctx, path, string(line), excludedContentPathResolver(ctx), outputs, check); err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, reader.Err()
}

// Providers that parse local paths directly do not apply the stored-path mapping.
func claudeLocalReferencedSidecarExcluded(ctx context.Context, path string, matches func(string) bool) (bool, error) {
	return claudeReferencedSidecarExcluded(WithExcludedContentPathResolver(ctx, nil), path, matches)
}

// A symlink can lead to a file the parser reads, including through a directory.
// Scan the transcript when one is present; the reference check decides whether it matches.
func claudeSidecarMayMatch(ctx context.Context, path string, matches func(string) bool) (bool, error) {
	for _, dir := range claudeToolResultDirs(path) {
		possible := false
		err := filepath.WalkDir(dir, func(candidate string, entry fs.DirEntry, err error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 || (!entry.IsDir() && matches(candidate)) {
				possible = true
				return fs.SkipAll
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if possible {
			return true, nil
		}
	}
	return false, nil
}

func claudeSidecarPathMatches(sessionPath, resultPath string, matches func(string) bool) bool {
	if !filepath.IsAbs(resultPath) {
		return false
	}
	for _, dir := range claudeToolResultDirs(sessionPath) {
		if pathWithinDir(filepath.Clean(resultPath), dir) && matches(resultPath) {
			return true
		}
	}
	return false
}
