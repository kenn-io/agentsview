package commandcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var (
	_ parser.Provider         = (*commandCodeProvider)(nil)
	_ parser.WatchRootPlanner = (*commandCodeProvider)(nil)
)

type commandCodeProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return commandCodeProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f commandCodeProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f commandCodeProviderFactory) Capabilities() parser.Capabilities {
	return commandCodeProviderCapabilities()
}

func (f commandCodeProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &commandCodeProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    commandCodeProviderCapabilities(),
		Config:  cfg,
		sources: newCommandCodeSourceSet(cfg.Roots),
	}
}

type commandCodeProvider struct {
	parser.ProviderBase
	sources sourceset.DirectoryJSONLSourceSet
}

func (p *commandCodeProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *commandCodeProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *commandCodeProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *commandCodeProvider) WatchRoots(
	ctx context.Context,
) ([]parser.WatchRoot, error) {
	return p.sources.WatchRoots(ctx)
}

func (p *commandCodeProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *commandCodeProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return p.sources.FindSource(ctx, parser.ProviderFindRequestWithRawSessionID(p.Def, req))
}

func (p *commandCodeProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *commandCodeProvider) Parse(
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
		return parser.ParseOutcome{}, errors.New("commandcode source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSessionContext(ctx, path, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	// Use the shared fingerprint hash (which folds the .meta.json companion via
	// WithCompanionFiles + WithContentHashing) rather than recomputing a bespoke
	// transcript-only hash, so file_hash stays consistent with the fingerprint.
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	// Mirror the legacy effective-info behavior: the transcript's
	// freshness identity (size and mtime) includes the .meta.json
	// companion so a title-only rename triggers a reparse.
	if size, mtime, ok := commandCodeEffectiveFileInfo(path); ok {
		sess.File.Size = size
		sess.File.Mtime = mtime
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:  *sess,
				Messages: msgs,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

func newCommandCodeSourceSet(roots []string) sourceset.DirectoryJSONLSourceSet {
	return sourceset.NewDirectoryJSONLSourceSet(parser.AgentCommandCode, roots,
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isCommandCodeSourcePath),
		sourceset.WithProjectHint(func(root, path string) string { return "" }),
		sourceset.WithSessionIDFromPath(commandCodeSessionIDFromPath),
		// Command Code's .meta.json sidecar participates in source freshness, so
		// fold it into the shared fingerprint (size, mtime, and content hash) via
		// the framework companion hook instead of a bespoke Fingerprint.
		// WithContentHashing preserves the legacy per-agent file_hash, which a
		// resync would otherwise clear to NULL.
		sourceset.WithCompanionFiles(func(transcriptPath string) []string {
			return []string{commandCodeMetaCompanionPath(transcriptPath)}
		}),
		sourceset.WithCompanionTranscript(func(companionPath string) (string, bool) {
			stem, ok := strings.CutSuffix(companionPath, ".meta.json")
			return stem + ".jsonl", ok
		}),
		sourceset.WithContentHashing(),
	)
}

func isCommandCodeSourcePath(root, path string) bool {
	name := filepath.Base(path)
	if !strings.HasSuffix(name, ".jsonl") ||
		strings.HasSuffix(name, ".checkpoints.jsonl") ||
		strings.HasSuffix(name, ".prompts.jsonl") {
		return false
	}
	return parser.IsValidSessionID(strings.TrimSuffix(name, ".jsonl"))
}

func commandCodeSessionIDFromPath(root, path string) string {
	name := filepath.Base(path)
	if !isCommandCodeSourcePath(root, path) {
		return ""
	}
	return strings.TrimSuffix(name, ".jsonl")
}

func commandCodeMetaCompanionPath(path string) string {
	return strings.TrimSuffix(path, ".jsonl") + ".meta.json"
}

// commandCodeEffectiveFileInfo returns the combined size and mtime of the
// transcript and its optional .meta.json companion. The bool is false only
// when the transcript itself cannot be stat'd.
func commandCodeEffectiveFileInfo(path string) (int64, int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	if metaInfo, ok, err := commandCodeCompanionInfo(
		commandCodeMetaCompanionPath(path),
	); err == nil && ok && metaInfo != nil {
		size += metaInfo.Size()
		if metaMtime := metaInfo.ModTime().UnixNano(); metaMtime > mtime {
			mtime = metaMtime
		}
	}
	return size, mtime, true
}

func commandCodeCompanionInfo(path string) (os.FileInfo, bool, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return nil, false, nil
	}
	return info, true, nil
}

func commandCodeProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.WatchRoots = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
