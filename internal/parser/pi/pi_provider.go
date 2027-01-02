package pi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*piProvider)(nil)

type piProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return piProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f piProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f piProviderFactory) Capabilities() parser.Capabilities {
	return piProviderCapabilities(f.def.Type)
}

func (f piProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &piProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    piProviderCapabilities(f.def.Type),
		Config:  cfg,
		sources: newPiSourceSet(f.def.Type, cfg.Roots),
	}
}

type piProvider struct {
	parser.ProviderBase
	sources sourceset.JSONLSourceSet
}

func (p *piProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	sources, err := p.sources.Discover(ctx)
	if err != nil {
		return nil, err
	}
	return p.filterDiscoveredSources(sources), nil
}

func (p *piProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, func(source parser.SourceRef) error {
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok || !IsPiSessionFile(src.Path) {
			return nil
		}
		return yield(source)
	})
}

func (p *piProvider) DiscoverScopesEach(ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverScopesEach(ctx, scopes, func(source parser.SourceRef) error {
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok || !IsPiSessionFile(src.Path) {
			return nil
		}
		return yield(source)
	})
}

func (p *piProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	plan, err := p.sources.WatchPlan(ctx)
	if err != nil {
		return parser.WatchPlan{}, err
	}
	if p.Def.Type == parser.AgentPi {
		for i := range plan.Roots {
			plan.Roots[i].FollowSymlinkFiles = p.sources.Options.FollowSymlinkFiles
		}
	}
	if p.Def.Type == parser.AgentOMO {
		for i := range plan.Roots {
			if isOMOProjectsRoot(plan.Roots[i].Path) {
				plan.Roots[i].IncludeGlobs = []string{"*.jsonl", "*.json"}
			}
		}
	}
	return plan, nil
}

func (p *piProvider) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	excluded := false
	for _, root := range p.sources.Roots {
		if req.WatchRoot != "" && !parser.SamePath(root, filepath.Clean(req.WatchRoot)) {
			continue
		}
		if !p.sources.PathAllowedByRoot(root, req.Path) {
			continue
		}
		if p.Def.Type == parser.AgentOMO && isOMOTaskMetadataPath(root, req.Path) {
			return parser.ChangedPathDataBearing, nil
		}
		if p.sources.SourcePathAllowedByDescendPath(root, req.Path) {
			return parser.ChangedPathUnclassified, nil
		}
		excluded = true
	}
	if excluded {
		return parser.ChangedPathNonData, nil
	}
	return parser.ChangedPathUnclassified, nil
}

func (p *piProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	// When an OMO task metadata file changes under <stateDir>/tasks/<taskId>.json,
	// map the event to the delegated child transcript(s) whose parent link and
	// title depend on it.
	if p.Def.Type == parser.AgentOMO {
		if taskSources := p.omoSourcesForTaskMetadataPath(ctx, req); len(taskSources) > 0 {
			return taskSources, nil
		}
	}
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(sources) > 0 && !sourceset.JSONLMissingPathFallbackAllowed(req) {
		sources = p.filterDiscoveredSources(sources)
	}
	// When a Prime Agent parent session updates (e.g. appending
	// child_usage_attributed), also return any discovered child sessions under
	// session-artifacts/<parent_id>/ so their fingerprints re-evaluate.
	if p.Def.Type == parser.AgentPrimeAgent && len(sources) > 0 {
		sources = p.appendPrimeArtifactChildren(ctx, sources)
	}
	return sources, nil
}

func (p *piProvider) omoSourcesForTaskMetadataPath(
	ctx context.Context, req parser.ChangedPathRequest,
) []parser.SourceRef {
	cleanPath := filepath.Clean(req.Path)
	if filepath.Ext(cleanPath) != ".json" || filepath.Base(filepath.Dir(cleanPath)) != "tasks" {
		return nil
	}
	taskID := strings.TrimSuffix(filepath.Base(cleanPath), ".json")
	if taskID == "" {
		return nil
	}
	stateDir := filepath.Dir(filepath.Dir(cleanPath))
	childSessionsDir := filepath.Join(stateDir, "children", taskID, "sessions", taskID)
	entries, err := os.ReadDir(childSessionsDir)
	if err != nil {
		return nil
	}
	var out []parser.SourceRef
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		candidate := filepath.Join(childSessionsDir, entry.Name())
		if !IsPiSessionFile(candidate) {
			continue
		}
		if src, ok, err := p.sources.SourceForPath(ctx, candidate); err == nil && ok {
			out = append(out, src)
		}
	}
	return out
}

func (p *piProvider) appendPrimeArtifactChildren(
	ctx context.Context, sources []parser.SourceRef,
) []parser.SourceRef {
	seen := make(map[string]struct{}, len(sources))
	for _, s := range sources {
		seen[s.Key] = struct{}{}
	}
	var extra []parser.SourceRef
	for _, s := range sources {
		src, ok := s.Opaque.(sourceset.JSONLSource)
		if !ok {
			continue
		}
		var parentID string
		if _, parentRawID, isChild := primeAgentArtifactParentForRoots(src.Path, p.Config.Roots); isChild {
			parentID = parentRawID
		} else {
			var valid bool
			parentID, valid = piSessionHeaderID(ctx, src.Path)
			if !valid {
				continue
			}
			if parentID == "" {
				parentID = piSessionIDFromPath("", src.Path)
			}
		}
		if parentID == "" {
			continue
		}
		for _, root := range p.Config.Roots {
			var parentArtifactsDir string
			if isPrimeAgentArtifactsRoot(root) {
				parentArtifactsDir = filepath.Join(root, parentID)
			} else {
				parentArtifactsDir = filepath.Join(root, "session-artifacts", parentID)
			}
			childDirs, err := os.ReadDir(parentArtifactsDir)
			if err != nil {
				continue
			}
			for _, childDir := range childDirs {
				if !childDir.IsDir() {
					continue
				}
				subDir := filepath.Join(parentArtifactsDir, childDir.Name())
				files, err := os.ReadDir(subDir)
				if err != nil {
					continue
				}
				for _, f := range files {
					if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
						continue
					}
					candidate := filepath.Join(subDir, f.Name())
					if !IsPiSessionFile(candidate) {
						continue
					}
					if childRef, ok, err := p.sources.SourceForPath(ctx, candidate); err == nil && ok {
						if _, dup := seen[childRef.Key]; !dup {
							seen[childRef.Key] = struct{}{}
							extra = append(extra, childRef)
						}
					}
				}
			}
		}
	}
	return append(sources, extra...)
}

func (p *piProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	for _, path := range []string{
		req.StoredFilePath,
		req.FingerprintKey,
	} {
		if path == "" {
			continue
		}
		if source, ok, err := p.sources.SourceForPath(ctx, path); err != nil {
			return parser.SourceRef{}, false, err
		} else if ok {
			if p.Def.Type != parser.AgentPrimeAgent || req.RawSessionID == "" {
				return source, true, nil
			}
			src, isJSONL := source.Opaque.(sourceset.JSONLSource)
			if !isJSONL {
				continue
			}
			headerID, valid := piSessionHeaderID(ctx, src.Path)
			if valid && (headerID == req.RawSessionID ||
				(headerID == "" &&
					piSessionIDFromPath("", src.Path) == req.RawSessionID)) {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" || !parser.IsValidSessionID(req.RawSessionID) {
		return parser.SourceRef{}, false, nil
	}
	if p.Def.Type == parser.AgentPrimeAgent {
		return p.sourceForPrimeSessionID(ctx, req.RawSessionID)
	}
	if p.Def.Type == parser.AgentOMP {
		return p.sourceForHeaderSessionID(ctx, req.RawSessionID)
	}
	for _, root := range p.Config.Roots {
		source, ok, err := p.sourceForSessionID(ctx, root, req.RawSessionID)
		if err != nil || ok {
			return source, ok, err
		}
	}
	// Native Pi, OMO, StepCode, and Direct API default filenames are
	// timestamp-prefixed, so a bare header UUID lookup finds nothing by
	// filename. Fall back to scanning session headers only after the
	// filename/directory lookup misses, so files with no header still
	// resolve by their filename-derived identity.
	if p.Def.Type == parser.AgentPi || p.Def.Type == parser.AgentOMO ||
		p.Def.Type == parser.AgentStepCode ||
		p.Def.Type == parser.AgentDirectAPI {
		return p.sourceForHeaderSessionID(ctx, req.RawSessionID)
	}
	return parser.SourceRef{}, false, nil
}

func (p *piProvider) sourceForPrimeSessionID(
	ctx context.Context,
	sessionID string,
) (parser.SourceRef, bool, error) {
	for _, root := range p.Config.Roots {
		direct := filepath.Join(root, sessionID+".jsonl")
		source, ok, err := p.sources.SourceForPath(ctx, direct)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if !ok {
			continue
		}
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok {
			continue
		}
		headerID, valid := piSessionHeaderID(ctx, src.Path)
		if valid && (headerID == "" || headerID == sessionID) {
			return source, true, nil
		}
	}
	return p.sourceForHeaderSessionID(ctx, sessionID)
}

func (p *piProvider) sourceForSessionID(
	ctx context.Context,
	root string,
	sessionID string,
) (parser.SourceRef, bool, error) {
	direct := filepath.Join(root, sessionID+".jsonl")
	if source, ok, err := p.sources.SourceForPath(ctx, direct); err != nil || ok {
		return source, ok, err
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return parser.SourceRef{}, false, nil //nolint:nilerr // Unavailable optional discovery roots have no matching source.
	}
	target := sessionID + ".jsonl"
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		if !parser.IsDirOrSymlink(entry, root) {
			continue
		}
		candidate := filepath.Join(root, entry.Name(), target)
		source, ok, err := p.sources.SourceForPath(ctx, candidate)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (p *piProvider) sourceForHeaderSessionID(
	ctx context.Context,
	sessionID string,
) (parser.SourceRef, bool, error) {
	sources, err := p.sources.Discover(ctx)
	if err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok {
			continue
		}
		headerID, ok := piSessionHeaderID(ctx, src.Path)
		if !ok {
			continue
		}
		if headerID == sessionID ||
			(headerID == "" && piSessionIDFromPath("", src.Path) == sessionID) {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (p *piProvider) ComputeMultiFileStatHash(path string) uint64 {
	if p.Def.Type != parser.AgentOMO {
		return 0
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return 0
	}
	paths := []string{path}
	if stateDir, taskID, isChild := omoDelegatedTaskInfo(path); isChild {
		recordPath := filepath.Join(stateDir, "tasks", taskID+".json")
		if info, err := os.Lstat(recordPath); err == nil && !info.Mode().IsRegular() {
			return 0
		}
		paths = append(paths, recordPath)
	}
	return parser.FileStatTupleDigest(0x4F, paths...)
}

func (p *piProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	fp, err := p.sources.Fingerprint(ctx, source)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok, err := p.sources.PathFromSource(ctx, source)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if !ok {
		return fp, nil
	}
	switch p.Def.Type { //nolint:exhaustive // Only Prime Agent and OMO fold companion sidecars into fingerprints.
	case parser.AgentPrimeAgent:
		if artifactsDir, parentRawID, isChild := primeAgentArtifactParentForRoots(path, p.Config.Roots); isChild {
			sidecar := p.sidecarLookup(ctx, nil)
			state, attr := primeParentAttributionInfo(
				ctx, artifactsDir, parentRawID, p.Config.Roots, nil, sidecar,
			)
			siblings := primeSiblingArtifactsFingerprint(
				ctx, artifactsDir, parentRawID, path, p.Config.Roots, sidecar,
			)
			h := sha256.New()
			_, _ = fmt.Fprintf(h, "%s\x00prime_parent_attribution=%d\x00%s\x00siblings=%s", fp.Hash, state, attr.FingerprintString(), siblings)
			fp.Hash = hex.EncodeToString(h.Sum(nil))
		}
	case parser.AgentOMO:
		if stateDir, taskID, isChild := omoDelegatedTaskInfo(path); isChild {
			recordPath := filepath.Join(stateDir, "tasks", taskID+".json")
			var data []byte
			if sidecar := p.sidecarLookup(ctx, nil); sidecar != nil {
				data, _ = sidecar(recordPath)
			} else if info, statErr := os.Stat(recordPath); statErr == nil && !info.IsDir() {
				data, _ = os.ReadFile(recordPath)
			}
			// Fold task metadata into the hash only so fp.Size and fp.MTimeNS
			// stay aligned with the persisted transcript stat metadata while
			// FingerprintHashRequiredForFreshness catches any metadata update.
			h := sha256.New()
			_, _ = fmt.Fprintf(h, "%s\x00omo_task=", fp.Hash)
			_, _ = h.Write(data)
			fp.Hash = hex.EncodeToString(h.Sum(nil))
		}
	}
	return fp, nil
}

func (p *piProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok, err := p.sources.PathFromSource(ctx, req.Source)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if !ok {
		return parser.ParseOutcome{}, errors.New("pi source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	var resolver func(string) (string, bool)
	if req.StoredPathResolver != nil {
		// Stored parents can carry a bare recorded path (hosted raw replay) or
		// a machine-qualified path (legacy remote imports); try both.
		resolver = func(stored string) (string, bool) {
			if local, ok := req.StoredPathResolver(stored); ok {
				return local, true
			}
			return req.StoredPathResolver(machine + ":" + stored)
		}
	}
	sess, msgs, err := parsePiLikeSessionContext(
		ctx, path, req.Source.ProjectHint, machine, p.Def.Type, p.Def.IDPrefix,
		p.parentHeaderLookup(ctx, resolver), resolver, p.sidecarLookup(ctx, resolver),
		p.Config.Roots,
	)
	if err != nil {
		// Hosted raw capture uploads physical .jsonl files without header filtering,
		// so non-session or malformed files skip cleanly during materialized replay.
		if errors.Is(err, errNotPiSession) && p.Config.StableSourceSnapshots && p.Config.PathRewriter != nil {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: sess.UsageEvents,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      p.Def.Type == parser.AgentPrimeAgent,
	}, nil
}

func (p *piProvider) filterDiscoveredSources(sources []parser.SourceRef) []parser.SourceRef {
	filtered := sources[:0]
	for _, source := range sources {
		src, ok := source.Opaque.(sourceset.JSONLSource)
		if !ok || !IsPiSessionFile(src.Path) {
			continue
		}
		filtered = append(filtered, source)
	}
	return filtered
}

func newPiSourceSet(agent parser.AgentType, roots []string) sourceset.JSONLSourceSet {
	// Prime Agent writes main sessions directly under its flat sessions root
	// and delegated RLM child sessions under sibling
	// session-artifacts/<parent>/<child>/*.jsonl. Keep flat sessions roots
	// non-descending so legacy per-project layouts stay excluded while
	// session-artifacts roots discover child transcripts.
	if agent == parser.AgentPrimeAgent {
		return sourceset.NewJSONLSourceSet(agent, roots,
			sourceset.WithRecursive(),
			sourceset.WithFollowSymlinkFiles(),
			sourceset.WithDescendPath(primeAgentDescendPath),
			sourceset.WithIncludePath(isPrimeAgentSourcePath),
			sourceset.WithProjectHint(func(root, path string) string { return "" }),
			sourceset.WithSessionIDFromPath(piSessionIDFromPath),
			sourceset.WithContentHashing(),
		)
	}

	// OMO writes main sessions under ~/.omo/agent/sessions and delegated
	// senpi-task child sessions under
	// ~/.omo/agent/projects/<project>/senpi-task/children/<task>/sessions/<task>/*.jsonl.
	if agent == parser.AgentOMO {
		return sourceset.NewJSONLSourceSet(agent, roots,
			sourceset.WithRecursive(),
			sourceset.WithSymlinkFollowing(),
			sourceset.WithDescendPath(omoDescendPath),
			sourceset.WithIncludePath(isOMOSourcePath),
			sourceset.WithProjectHint(func(root, path string) string { return "" }),
			sourceset.WithSessionIDFromPath(piSessionIDFromPath),
			sourceset.WithContentHashing(),
		)
	}

	// Pi's native session-dir override writes transcripts directly into the
	// chosen directory, and default homes group them by project. The
	// pi-subagents extension nests subagent runs several levels below the
	// project directory, so transcript depth is not capped. StepCode and
	// Direct API reuse Pi's JSONL format and layout, so they share the set.
	if agent == parser.AgentPi || agent == parser.AgentStepCode ||
		agent == parser.AgentDirectAPI {
		return sourceset.NewJSONLSourceSet(agent, roots,
			sourceset.WithRecursive(),
			sourceset.WithSymlinkFollowing(),
			sourceset.WithDescendPath(func(_, path string) bool {
				return filepath.Base(path) != "subagent-artifacts"
			}),
			sourceset.WithIncludePath(isPiSourcePathAtAnyDepth),
			sourceset.WithProjectHint(func(root, path string) string { return "" }),
			sourceset.WithSessionIDFromPath(piSessionIDFromPath),
			sourceset.WithContentHashing(),
		)
	}

	// OMP nests subagent transcripts one directory deeper than the main
	// session (<project>/<session>/<agent>.jsonl), so it cannot use the
	// strict two-segment DirectoryJSONLSourceSet layout the other pi-family
	// agents rely on. It gets a recursive set that accepts any nested .jsonl.
	if agent == parser.AgentOMP {
		return sourceset.NewJSONLSourceSet(agent, roots,
			sourceset.WithRecursive(),
			sourceset.WithSymlinkFollowing(),
			sourceset.WithIncludePath(isOMPSourcePath),
			sourceset.WithProjectHint(func(root, path string) string { return "" }),
			sourceset.WithSessionIDFromPath(piSessionIDFromPath),
			sourceset.WithContentHashing(),
		)
	}
	return sourceset.NewDirectoryJSONLSourceSet(agent, roots,
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isPiSourcePath),
		sourceset.WithProjectHint(func(root, path string) string { return "" }),
		// Pi/OMP persisted a full-file content hash (file_hash) in the legacy
		// per-agent parse. Without this the provider fingerprint hash is empty
		// and a resync clears the stored file_hash to NULL.
		sourceset.WithSessionIDFromPath(piSessionIDFromPath),
		sourceset.WithContentHashing(),
	).JSONLSourceSet
}

func isPiSourcePath(root, path string) bool {
	return strings.HasSuffix(filepath.Base(path), ".jsonl")
}

func isPrimeAgentArtifactsRoot(root string) bool {
	return filepath.Base(filepath.Clean(root)) == "session-artifacts"
}

func primeAgentDescendPath(root, path string) bool {
	rel, ok := parser.RelUnder(root, path)
	if !ok || rel == "." {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if slices.Contains(parts, primeCapturedParentDirName) {
		return false
	}
	if isPrimeAgentArtifactsRoot(root) {
		return len(parts) <= 2
	}
	if parts[0] == "session-artifacts" {
		return len(parts) <= 3
	}
	// Hosted replay materializes a captured session-artifacts root under a
	// generic directory name (<root>/<parent>/<child>/<file>.jsonl). Allow
	// descending up to depth 2 while isPrimeAgentSourcePath still rejects
	// legacy depth-2 per-project paths (<root>/<project>/<session>.jsonl).
	return len(parts) <= 2
}

func isPrimeAgentSourcePath(root, path string) bool {
	if !isPiSourcePath(root, path) {
		return false
	}
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if slices.Contains(parts, primeCapturedParentDirName) {
		return false
	}
	if isPrimeAgentArtifactsRoot(root) {
		return len(parts) == 3 && parts[0] != "" && parts[1] != ""
	}
	if len(parts) == 4 && parts[0] == "session-artifacts" && parts[1] != "" && parts[2] != "" {
		return true
	}
	if len(parts) == 3 && parts[0] != "" && parts[1] != "" {
		return true
	}
	return len(parts) == 1
}

func isOMOProjectsRoot(root string) bool {
	return filepath.Base(filepath.Clean(root)) == "projects"
}

func isOMOTaskMetadataPath(root, path string) bool {
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if isOMOProjectsRoot(root) {
		return len(parts) == 4 &&
			parts[0] != "" &&
			parts[1] == "senpi-task" &&
			parts[2] == "tasks" &&
			strings.HasSuffix(parts[3], ".json")
	}
	return len(parts) >= 2 &&
		parts[len(parts)-2] == "tasks" &&
		strings.HasSuffix(parts[len(parts)-1], ".json")
}

func omoDescendPath(root, path string) bool {
	if !isOMOProjectsRoot(root) {
		return filepath.Base(path) != "subagent-artifacts"
	}
	rel, ok := parser.RelUnder(root, path)
	if !ok || rel == "." {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	switch len(parts) {
	case 1:
		return parts[0] != ""
	case 2:
		return parts[1] == "senpi-task"
	case 3:
		return parts[1] == "senpi-task" && parts[2] == "children"
	case 4:
		return parts[1] == "senpi-task" && parts[2] == "children" && parts[3] != ""
	case 5:
		return parts[1] == "senpi-task" && parts[2] == "children" && parts[3] != "" && parts[4] == "sessions"
	case 6:
		return parts[1] == "senpi-task" && parts[2] == "children" && parts[3] != "" && parts[4] == "sessions" && parts[5] == parts[3]
	default:
		return false
	}
}

func isOMOSourcePath(root, path string) bool {
	if !isPiSourcePath(root, path) {
		return false
	}
	if !isOMOProjectsRoot(root) {
		return isPiSourcePathAtAnyDepth(root, path)
	}
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 7 &&
		parts[0] != "" &&
		parts[1] == "senpi-task" &&
		parts[2] == "children" &&
		parts[3] != "" &&
		parts[4] == "sessions" &&
		parts[5] == parts[3]
}

// isPiSourcePathAtAnyDepth accepts a Pi transcript anywhere under a configured
// sessions root: directly inside it (the native session-dir override), one
// project directory down (default homes), or deeper, where pi-subagents keeps
// each run's child session under the parent transcript's name
// (<project>/<parent>/<runId>/run-N/session.jsonl). A delegated child can
// spawn its own children, so the depth is not capped; only empty and traversal
// segments are rejected. IsPiSessionFile still filters the file contents, so a
// nested .jsonl that is not a Pi session is not indexed.
func isPiSourcePathAtAnyDepth(root, path string) bool {
	if !isPiSourcePath(root, path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// isOMPSourcePath accepts OMP transcripts at the main-session depth
// (<project>/<session>.jsonl) and at any deeper subagent depth
// (<project>/<session>/<agent>.jsonl and further nesting). Non-.jsonl
// companions (.md, .bash.log) and root-level files are rejected.
func isOMPSourcePath(root, path string) bool {
	if !strings.HasSuffix(filepath.Base(path), ".jsonl") {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func piSessionIDFromPath(root, path string) string {
	if !isPiSourcePath(root, path) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func piProviderCapabilities(agent parser.AgentType) parser.Capabilities {
	caps := parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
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
	}
	if parser.IsPiRawCaptureAgent(agent) {
		caps.RawCapture = parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported,
			Shape:   parser.RawCaptureShapeFiles,
			Append:  parser.RawCaptureAppendMany,
		}
	}
	caps.Source.StreamingDiscovery = parser.CapabilitySupported
	if agent == parser.AgentPi || agent == parser.AgentOMO || agent == parser.AgentStepCode {
		caps.Source.ChangedPathRelevance = parser.CapabilitySupported
	}
	if agent == parser.AgentPrimeAgent {
		caps.Source.ForceReplaceOnParse = parser.CapabilitySupported
	}
	if agent == parser.AgentPrimeAgent || agent == parser.AgentOMO {
		// Prime Agent children fold parent child_usage_attributed state into
		// their fingerprint, and OMO children fold senpi-task/tasks/<id>.json,
		// so freshness must compare the composite hash rather than relying on
		// single-file stat metadata alone.
		caps.Source.CompositeFingerprint = parser.CapabilitySupported
		if agent == parser.AgentOMO {
			caps.Source.MultiFileStatHash = parser.CapabilitySupported
		}
		caps.Sync.FingerprintHashRequiredForFreshness = true
		return caps
	}
	return sourceset.WithPollMetadataScan(caps)
}
