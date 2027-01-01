package claude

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

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var (
	_ parser.Provider                          = (*claudeProvider)(nil)
	_ parser.S3Provider                        = (*claudeProvider)(nil)
	_ parser.RawCaptureProvider                = (*claudeProvider)(nil)
	_ parser.RawCaptureSourceProvider          = (*claudeProvider)(nil)
	_ parser.StreamingRawCaptureSourceProvider = (*claudeProvider)(nil)
)

type claudeProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return claudeProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f claudeProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f claudeProviderFactory) Capabilities() parser.Capabilities {
	return claudeProviderCapabilities()
}

func (f claudeProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &claudeProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    claudeProviderCapabilities(),
		Config:  cfg,
		sources: newClaudeSourceSet(cfg.Roots),
	}
}

type claudeProvider struct {
	parser.ProviderBase
	sources ClaudeSourceSet
}

func (p *claudeProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *claudeProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *claudeProvider) DiscoverScopesEach(ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverScopesEach(ctx, scopes, yield)
}

func (p *claudeProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	ctx = parser.WithRawCaptureStreamingTraversal(ctx)
	var incomplete error
	for rootIndex, root := range p.sources.Roots {
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		if parser.IsS3URI(root) {
			continue
		}
		err := p.sources.discoverEachRoot(ctx, root, func(source parser.SourceRef) error {
			for _, earlierRoot := range p.sources.Roots[:rootIndex] {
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
		rootErr, ok := parser.RawCaptureIncompleteRootError(p.Def.Type, root, err)
		if !ok {
			return false, err
		}
		incomplete = errors.Join(incomplete, rootErr)
	}
	return incomplete == nil, incomplete
}

func (p *claudeProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.RawCaptureSourcesForChangedPath(ctx, req)
}

func (p *claudeProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *claudeProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *claudeProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *claudeProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *claudeProvider) PlanRawCapture(
	ctx context.Context,
	source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(ClaudeSource)
	if !ok || src.Root == "" || src.Path == "" || parser.IsS3URI(src.Root) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("claude source is not a local discovered transcript")
	}
	rel, err := filepath.Rel(src.Root, src.Path)
	if err != nil {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
			"resolve claude source path: %s", parser.RawCaptureFilesystemError(err),
		)
	}
	entries := []parser.RawCaptureEntry{{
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
			return parser.RawCapturePlan{}, err
		}
		for _, sibling := range siblings {
			siblingRel, err := filepath.Rel(src.Root, sibling)
			if err != nil {
				return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
					"resolve Claude lineage sibling: %s", parser.RawCaptureFilesystemError(err),
				)
			}
			entries = append(entries, parser.RawCaptureEntry{
				Path: filepath.ToSlash(siblingRel), LocalPath: sibling, Appendable: true,
			})
		}
	}
	sidecars, err := ClaudeLayoutSidecarFiles(ctx, src.Path)
	if err != nil {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
			"read Claude tool results: %s", parser.RawCaptureFilesystemError(err),
		)
	}
	if metaPath, ok := ClaudeSubagentMetaPath(src.Path); ok && parser.IsRegularFile(metaPath) {
		sidecars = append(sidecars, metaPath)
		slices.Sort(sidecars)
		sidecars = slices.Compact(sidecars)
	}
	for _, path := range sidecars {
		rel, err := filepath.Rel(src.Root, path)
		if err != nil {
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
				"resolve Claude tool result: %s", parser.RawCaptureFilesystemError(err),
			)
		}
		entries = append(entries, parser.RawCaptureEntry{
			Path: filepath.ToSlash(rel), LocalPath: path,
		})
	}
	return parser.RawCapturePlan{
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
	return parser.FileStatTupleDigest(0xC1, append([]string{chatPath}, metaPaths...)...)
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

func (p *claudeProvider) ParseSourceSize(ctx context.Context, source parser.SourceRef) (int64, error) {
	path, ok := p.sources.PathFromSource(source)
	if !ok {
		return 0, errors.New("claude source path unavailable")
	}
	paths, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
	if err != nil {
		return 0, err
	}
	return ClaudeLayoutParseSourceSize(ctx, append(paths, path))
}

func (p *claudeProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := p.sources.PathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("claude source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	project := ClaudeProviderProject(ctx, req.Source.ProjectHint, path)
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
	_, materialized := req.Source.Opaque.(sourceset.MaterializedFileSource)
	opts := ClaudeParseOptions{
		snapshot:                    req.Fingerprint,
		siblingLineage:              claudeSourceIsProjectLevel(req.Source, path),
		recordedLineage:             materialized,
		PersistedOutputPathResolver: persistedOutputPathResolver,
		aiTitleFallback:             true,
		subagentMetaTitle:           true, claudeCode: true,
	}
	results, excludedIDs, err := ClaudeParseFile(ctx, path, project, machine, opts)
	if err != nil {
		return parser.ParseOutcome{}, err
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
		return parser.ParseOutcome{}, err
	}
	parser.InferRelationshipTypes(results)
	out := make([]parser.ParseResultOutcome, 0, len(results))
	for _, result := range results {
		if _, _, subagent := claudeSubagentTranscriptRel(result.Session.File.Path); subagent &&
			result.Session.ClaudeSubagentSources == nil {
			result.Session.ClaudeSubagentSources = []string{result.Session.File.Path}
		}
		out = append(out, parser.ParseResultOutcome{
			Result:      result,
			DataVersion: parser.DataVersionCurrent,
		})
	}
	return parser.ParseOutcome{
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
	ParseUploadedTranscript(ctx context.Context, path, project, machine string) ([]parser.ParseResult, error)
}

func (p *claudeProvider) ParseUploadedTranscript(
	ctx context.Context, path, project, machine string,
) ([]parser.ParseResult, error) {
	machine = parser.FirstNonEmptyJSONLString(machine, p.Config.Machine)
	results, _, err := ClaudeParseFile(ctx, path, project, machine, ClaudeParseOptions{
		uploadIdentity:  true,
		recordedLineage: true, claudeCode: true,
	})
	if err != nil {
		return nil, err
	}
	parser.InferRelationshipTypes(results)
	return results, nil
}

func claudeIncrementalScanFor(req parser.IncrementalRequest) claudeIncrementalScan {
	return claudeIncrementalScan{
		limit:         req.Fingerprint.Size,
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
		newPRLinks:                &parser.PRLinkCollector{},
		persistedSizes:            req.PersistedToolResultSizes,
	}
}

func (p *claudeProvider) ParseIncremental(
	ctx context.Context,
	req parser.IncrementalRequest,
) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	if err := ctx.Err(); err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported, err
	}
	path, ok := p.sources.PathFromSource(req.Source)
	if !ok {
		return parser.IncrementalOutcome{}, parser.IncrementalUnsupported,
			errors.New("claude source path unavailable")
	}
	if req.Offset > 0 && req.Fingerprint.Size < req.Offset {
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "file truncated"},
			parser.IncrementalNeedsFullParse, nil
	}
	if req.Fingerprint.Size == req.Offset {
		return parser.IncrementalOutcome{}, parser.IncrementalNoNewData, nil
	}
	siblings, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
	if err != nil {
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	if len(siblings) > 0 {
		// This sub-agent session's messages end in a companion transcript under
		// another parent, so an offset into this file is not the end of the
		// session: appending its tail would interleave with entries that already
		// carry later ordinals. The session rebuilds authoritatively. The check
		// sits after the no-new-data arm so an unchanged transcript never pays
		// for the companion lookup.
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "sibling subagent transcript"},
			parser.IncrementalNeedsFullParse, nil
	}
	parsed, err := claudeParseIncrementalFrom(
		ctx,
		path,
		req.Offset,
		scan,
	)
	if err != nil {
		if parser.IsIncrementalFullParseFallback(err) || errorsIsClaudeDAG(err) {
			// Both fallbacks require a replacing write. Explicit
			// fallbacks update already-stored rows; a detected DAG
			// fork means the full parse may drop or re-branch stored
			// messages (small-gap retries follow the latest child),
			// which the append-only write path would silently retain.
			return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: parser.FullParseReason(err)},
				parser.IncrementalNeedsFullParse, nil
		}
		return parser.IncrementalOutcome{}, parser.IncrementalNeedsFullParse, err
	}
	newMsgs := parsed.msgs
	lateHookMsgs := parsed.lateHookMsgs
	links := parsed.links
	prLinks := parsed.prLinks
	webSearchCounts := parsed.webSearchCounts
	endedAt := parsed.endedAt
	consumed := parsed.consumed
	sessionTotal := parsed.sessionTotal
	// The full parser gives the total to the file's own session. A fork can be
	// the only one here, as when its main session is in Trash.
	if !strings.HasSuffix(req.SessionID, strings.TrimSuffix(filepath.Base(path), ".jsonl")) {
		sessionTotal = nil
	}
	if len(newMsgs) == 0 && len(lateHookMsgs) == 0 {
		if consumed > 0 {
			outcome := parser.IncrementalOutcome{
				SessionID:       req.SessionID,
				PRLinks:         prLinks,
				WebSearchCounts: webSearchCounts,
				SubagentLinks:   links,
				EndedAt:         endedAt,
				ConsumedBytes:   consumed,
				SessionTotal:    sessionTotal,
			}
			if req.Offset+consumed < req.Fingerprint.Size {
				// A half-written record follows; the stored status can't be kept.
				outcome.TerminationStatus = new(parser.TerminationStatus)
			}
			return outcome, parser.IncrementalApplied, nil
		}
		return parser.IncrementalOutcome{}, parser.IncrementalNoNewData, nil
	}
	if req.StoredUserMessageCount == 0 && req.StoredSessionKind == "" && req.StoredEntrypoint == "sdk-cli" && slices.ContainsFunc(newMsgs, parser.IsRealClaudeUserMessage) {
		return parser.IncrementalOutcome{ForceReplace: true, FullParseReason: "first real prompt"}, parser.IncrementalNeedsFullParse, nil
	}
	outcome := claudeAppendOutcome(newMsgs)
	outcome.LateHookMessages = lateHookMsgs
	outcome.MessageCount = len(newMsgs) + len(lateHookMsgs)
	outcome.PRLinks = prLinks
	outcome.WebSearchCounts = webSearchCounts
	outcome.SessionID, outcome.SubagentLinks = req.SessionID, links
	outcome.EndedAt, outcome.ConsumedBytes = endedAt, consumed
	outcome.SessionTotal = sessionTotal
	return outcome, parser.IncrementalApplied, nil
}

// claudeAppendOutcome reports what appended messages add to a session.
// An assistant message with a stop reason says how the last turn stopped; one
// without is still being written, so only a pending tool call is known. Tool results or a new
// prompt without one make the status unknown, since the append may not show
// whether every tool call has finished. Other system rows keep the stored status.
func claudeAppendOutcome(newMsgs []parser.ParsedMessage) parser.IncrementalOutcome {
	totalOut, peakCtx, hasTotalOut, hasPeakCtx := claudeProviderTokenTotals(newMsgs)
	outcome := parser.IncrementalOutcome{
		Messages:             newMsgs,
		MessageCount:         len(newMsgs),
		UserMessageCount:     claudeProviderUserMessageCount(newMsgs),
		TotalOutputTokens:    totalOut,
		PeakContextTokens:    peakCtx,
		HasTotalOutputTokens: hasTotalOut,
		HasPeakContextTokens: hasPeakCtx,
	}
	if slices.ContainsFunc(newMsgs, func(m parser.ParsedMessage) bool { return !m.IsSystem }) {
		var status parser.TerminationStatus
		if stop := claudeStopReason(newMsgs); stop != "" {
			status = parser.Classify(newMsgs, stop, false)
		} else if parser.HasOrphanedToolCall(newMsgs) {
			status = parser.TerminationToolCallPending
		}
		outcome.TerminationStatus = &status
	}
	return outcome
}

type ClaudeSource struct {
	Root string
	Path string
}

// claudeSourceIsProjectLevel reports whether a discovered local source
// is a top-level project transcript (root/<project>/<session>.jsonl).
// Only those participate in background-fork sibling lineage: subagent
// transcripts, materialized s3 objects, and uploads never do.
func claudeSourceIsProjectLevel(source parser.SourceRef, path string) bool {
	var root string
	switch src := source.Opaque.(type) {
	case ClaudeSource:
		root = src.Root
	case *ClaudeSource:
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

// ClaudeLayoutSpec parameterizes ClaudeSourceSet over the agents that store
// transcripts in Claude Code's projects layout
// (<root>/<project>/<session>.jsonl with optional subagents/ trees and
// per-session tool-results/ companion directories). Discovery, watch,
// changed-path classification, find, and fingerprint plumbing are identical
// across these agents; only the labels and the sidecar-freshness contract
// differ. Parse semantics stay on each provider: Claude keeps incremental
// appends and sibling lineage, while ICodeMate CLI relabels the shared DAG
// parse onto its own agent and ID prefix.
type ClaudeLayoutSpec struct {
	Agent         parser.AgentType
	DirLabel      string
	DebounceScope string
	watchGlobs    []string
	S3Scanner     func() parser.S3SessionScanner
	// SidecarSources includes persisted tool-result companions in source
	// fingerprints and, for sync, maps a root session's companion to its
	// subagent transcripts too. The Claude provider keeps this off: its
	// stored fingerprints hash only the transcript, and switching to
	// composite hashes would invalidate every archived Claude fingerprint and
	// force a full reparse. Every spec maps a companion to its owning
	// transcript, because a remote mirror journal lists companions and the
	// local watcher delivers every file under the root. Raw capture always
	// maps a root companion to the subagents, whose capture plans upload it.
	SidecarSources bool
}

func claudeLayoutSpecClaude() ClaudeLayoutSpec {
	return ClaudeLayoutSpec{
		Agent:         parser.AgentClaude,
		DirLabel:      "Claude project directory",
		DebounceScope: "projects",
		watchGlobs:    []string{"*.jsonl", "agent-*.meta.json"},
		S3Scanner:     ClaudeS3Scanner,
	}
}

type ClaudeSourceSet struct {
	spec  ClaudeLayoutSpec
	Roots []string
}

func newClaudeSourceSet(roots []string) ClaudeSourceSet {
	return NewClaudeLayoutSourceSet(claudeLayoutSpecClaude(), roots)
}

func NewClaudeLayoutSourceSet(
	spec ClaudeLayoutSpec, roots []string,
) ClaudeSourceSet {
	return ClaudeSourceSet{spec: spec, Roots: sourceset.CleanJSONLRoots(roots)}
}

func (s ClaudeSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	subagentIdx := claudeSubagentIndexFrom(ctx)
	if s.spec.Agent != parser.AgentClaude {
		subagentIdx = nil
	}
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		files, err := ProjectJSONLSessionFiles(root, s.spec.Agent, s.spec.S3Scanner, nil, subagentIdx)
		if err != nil {
			parser.RecordS3ListingErrors(ctx, err.Error())
			continue
		}
		for _, file := range files {
			source, ok := s.discoveredSourceRef(root, file)
			if !ok {
				continue
			}
			parser.AddJSONLSource(source, &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s ClaudeSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.discoverEachRoot(ctx, root, yield); err != nil {
			return err
		}
	}
	return nil
}

func (s ClaudeSourceSet) DiscoverScopesEach(
	ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error,
) error {
	paths := make(map[string][]string)
	for _, scope := range scopes {
		for _, root := range scope.TraversalRoots {
			configuredRoot, ok := s.matchingScopeRoot(root)
			if !ok {
				continue
			}
			cleanRoot := parser.CleanReconciliationScopeRoot(configuredRoot)
			for _, proof := range scope.PhysicalProofScopes {
				path := filepath.Clean(proof.Path)
				if !parser.ReconciliationScopeWithinOrSame(parser.CleanReconciliationScopeRoot(path), cleanRoot) {
					continue
				}
				paths[configuredRoot] = append(paths[configuredRoot], path)
			}
		}
	}
	var incomplete error
	emit := func(source parser.SourceRef) error {
		if err := yield(source); err != nil {
			return parser.DiscoveryYieldError{Cause: err}
		}
		return nil
	}
	for _, root := range slices.Sorted(maps.Keys(paths)) {
		slices.Sort(paths[root])
		var covered []string
		for _, path := range paths[root] {
			if slices.ContainsFunc(covered, func(parent string) bool {
				return parser.ReconciliationScopeWithinOrSame(path, parent)
			}) {
				continue
			}
			covered = append(covered, path)
			var err error
			if parser.ReconciliationScopeSamePath(parser.CleanReconciliationScopeRoot(root), parser.CleanReconciliationScopeRoot(path)) {
				err = s.discoverEachRoot(ctx, root, emit)
			} else {
				err = s.streamLocalSubtree(ctx, root, path, true, yield)
			}
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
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

func (s ClaudeSourceSet) matchingScopeRoot(candidate string) (string, bool) {
	cleanCandidate := parser.CleanReconciliationScopeRoot(candidate)
	for _, root := range s.Roots {
		if parser.ReconciliationScopeSamePath(parser.CleanReconciliationScopeRoot(root), cleanCandidate) {
			return root, true
		}
	}
	return "", false
}

func (s ClaudeSourceSet) discoverEachRoot(
	ctx context.Context,
	root string,
	yield func(parser.SourceRef) error,
) error {
	if strings.HasPrefix(root, "s3://") {
		files, err := ProjectJSONLSessionFiles(root, s.spec.Agent, s.spec.S3Scanner, nil, nil)
		if err != nil {
			parser.RecordS3ListingErrors(ctx, err.Error())
			return nil
		}
		for _, file := range files {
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

func (s ClaudeSourceSet) streamLocalRoot(
	ctx context.Context, root string, yield func(parser.SourceRef) error,
) error {
	var incomplete error
	err := parser.StreamDirectoryEntries(ctx, root, func(project os.DirEntry) error {
		isProjectDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			s.spec.Agent, s.spec.DirLabel, project, root,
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
		if _, ok := parser.DiscoveryYieldCause(err); ok {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		incomplete = errors.Join(incomplete, err)
		return nil
	})
	if cause, ok := parser.DiscoveryYieldCause(err); ok {
		return cause
	}
	return errors.Join(incomplete, err)
}

func (s ClaudeSourceSet) streamLocalSubtree(ctx context.Context, root, path string, allowMissing bool, yield func(parser.SourceRef) error) error {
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
		return parser.IncompleteDiscoveryError(s.spec.Agent, "resolve "+s.spec.DirLabel+" "+path, err)
	}
	emit := func(path string, entry os.DirEntry) error {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		if source, ok := s.SourceRef(root, path); ok {
			return yield(source)
		}
		return nil
	}
	if !info.IsDir() {
		if !allowMissing {
			return parser.IncompleteDiscoveryError(s.spec.Agent, "resolve "+s.spec.DirLabel+" "+path, syscall.ENOTDIR)
		}
		if err := emit(path, fs.FileInfoToDirEntry(info)); err != nil {
			return parser.DiscoveryYieldError{Cause: err}
		}
		return nil
	}
	return parser.StreamDirectoryTreeRecursive(ctx, path, emit)
}

// discoveredSourceRef builds the SourceRef for one enumerated session file.
// Local files resolve through the regular file-backed source ref; s3://
// objects (which ProjectJSONLSessionFiles enumerates via the agent's S3 scanner) carry
// their durable object metadata in the Opaque payload, because the
// IsRegularFile gate that SourceRef applies to a local path would otherwise drop
// every remote object.
func (s ClaudeSourceSet) discoveredSourceRef(
	root string, file parser.DiscoveredFile,
) (parser.SourceRef, bool) {
	if strings.HasPrefix(file.Path, "s3://") {
		return parser.S3SourceRefFromDiscoveredFile(root, file), true
	}
	return s.SourceRef(root, file.Path)
}

func (s ClaudeSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.Roots))
	for _, root := range s.Roots {
		if parser.IsS3URI(root) {
			continue
		}
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: s.spec.watchGlobs,
			DebounceKey: string(s.spec.Agent) + ":" +
				s.spec.DebounceScope + ":" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s ClaudeSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return s.sourcesForChangedPath(ctx, req, s.spec.SidecarSources)
}

// RawCaptureSourcesForChangedPath also maps a root session's tool result to
// its subagent transcripts, because a subagent's raw capture plan uploads the
// parent session's tool results.
func (s ClaudeSourceSet) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return s.sourcesForChangedPath(ctx, req, true)
}

func (s ClaudeSourceSet) sourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
	subagentResults bool,
) ([]parser.SourceRef, error) {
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
	allowMissing := sourceset.JSONLMissingPathFallbackAllowed(req) ||
		ClaudeChangedPathPresentButUnstatable(req.Path)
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
			return []parser.SourceRef{source}, nil
		}
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if !ok {
			return nil, nil
		}
		return []parser.SourceRef{source}, nil
	}
	for _, root := range s.Roots {
		if sources, err := s.sourcesForToolResultPath(
			root, req.Path, subagentResults,
		); err != nil || len(sources) > 0 {
			return sources, err
		}
		if source, ok := s.sourceForSubagentMetaPath(root, req.Path); ok {
			return []parser.SourceRef{source}, nil
		}
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s ClaudeSourceSet) sourceForSubagentMetaPath(
	root, changedPath string,
) (parser.SourceRef, bool) {
	if s.spec.Agent != parser.AgentClaude || !strings.HasSuffix(changedPath, ".meta.json") {
		return parser.SourceRef{}, false
	}
	jsonlPath := strings.TrimSuffix(changedPath, ".meta.json") + ".jsonl"
	if _, _, ok := claudeSubagentTranscriptRel(jsonlPath); !ok {
		return parser.SourceRef{}, false
	}
	return s.SourceRef(root, jsonlPath)
}

func (s ClaudeSourceSet) FindSource(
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
		for _, root := range s.Roots {
			if source, ok := s.sourceForPath(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.Roots {
		path := parser.ClaudeFindSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.SourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s ClaudeSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.PathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf(
			"%s source path unavailable", s.spec.Agent,
		)
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	var hash string
	if s.spec.SidecarSources {
		hash, size, mtime, err = claudeLayoutCompositeFingerprint(ctx, path, info)
	} else {
		hash, err = sourceset.HashJSONLSourcePrefix(ctx, path, size)
	}
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	inode, device := parser.SourceFileIdentity(info)
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    size,
		MTimeNS: mtime,
		Inode:   inode,
		Device:  device,
		Hash:    hash,
	}, nil
}

func (s ClaudeSourceSet) PathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case ClaudeSource:
		return src.Path, src.Path != ""
	case *ClaudeSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	case sourceset.MaterializedFileSource:
		return src.Path, src.Path != ""
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		for _, root := range s.Roots {
			if ref, ok := s.sourceForPath(root, candidate); ok {
				src := ref.Opaque.(ClaudeSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s ClaudeSourceSet) sourceForPath(root, path string) (parser.SourceRef, bool) {
	return s.sourceForChangedPath(root, path, false)
}

func (s ClaudeSourceSet) sourceForChangedPath(
	root,
	path string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if allowMissing {
		return s.sourceRefFromPath(root, path)
	}
	return s.SourceRef(root, path)
}

func (s ClaudeSourceSet) SourceRef(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	return s.sourceRefFromPath(root, path)
}

func (s ClaudeSourceSet) sourceRefFromPath(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	project, ok := ClaudeProjectHintFromPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	return parser.SourceRef{
		Provider:       s.spec.Agent,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: ClaudeSource{
			Root: root,
			Path: path,
		},
	}, true
}

func (s ClaudeSourceSet) hasRoot(root string) bool {
	for _, configured := range s.Roots {
		if parser.SamePath(root, configured) {
			return true
		}
	}
	return false
}

// ClaudeChangedPathPresentButUnstatable reports whether a changed path
// resolves to something on disk that cannot be stat'd right now for a
// reason other than not existing (for example a parent directory with no
// read/exec permission). In that case the legacy classifier still
// recognized the path by shape, so the provider must classify it too.
func ClaudeChangedPathPresentButUnstatable(path string) bool {
	if path == "" {
		return false
	}
	if parser.IsRegularFile(path) {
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

func ClaudeProjectHintFromPath(root, path string) (string, bool) {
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

func ClaudeProviderProject(ctx context.Context, projectHint, path string) string {
	project := parser.GetProjectName(projectHint)
	cwd, gitBranch := ExtractClaudeProjectHints(path)
	if cwd != "" {
		if p := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, gitBranch); p != "" {
			project = p
		}
	}
	return project
}

func errorsIsClaudeDAG(err error) bool {
	return errors.Is(err, ErrDAGDetected)
}

func claudeProviderUserMessageCount(msgs []parser.ParsedMessage) int {
	count := 0
	for _, msg := range msgs {
		if msg.Role == parser.RoleUser && !msg.IsSystem && len(msg.ToolResults) == 0 {
			count++
		}
	}
	return count
}

func claudeProviderTokenTotals(
	msgs []parser.ParsedMessage,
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

func claudeProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilitySupported,
			MultiSessionSource:   parser.CapabilitySupported,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilitySupported,
			ForceReplaceOnParse:  parser.CapabilitySupported,
			VerifiedLocalStat:    parser.CapabilitySupported,
			MultiFileStatHash:    parser.CapabilitySupported,
			S3Discovery:          parser.CapabilitySupported,
			PollMetadataScan:     parser.CapabilitySupported,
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
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		RawCapture: parser.RawCaptureCapabilities{
			Support:  parser.CapabilitySupported,
			Shape:    parser.RawCaptureShapeFiles,
			Append:   parser.RawCaptureAppendMany,
			Snapshot: parser.RawCaptureSnapshotNone,
		},
	}
}
