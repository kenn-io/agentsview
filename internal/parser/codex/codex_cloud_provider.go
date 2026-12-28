package codex

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// codexCloudMirrorSuffix ends every Codex cloud mirror file. Fetcher state
// files sit beside them and never match.
const codexCloudMirrorSuffix = ".jsonl.zstd"

func NewCodexCloudProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return codexCloudProviderFactory{parser.NewSourceSetFactory(
		def,
		codexCloudProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet {
			return newCodexCloudSourceSet(cfg.Roots)
		},
	)}
}

// codexCloudProviderFactory adds raw capture of mirror files to the
// source set provider.
type codexCloudProviderFactory struct{ parser.ProviderFactory }

func (f codexCloudProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &codexCloudProvider{f.ProviderFactory.NewProvider(cfg).(*parser.SourceSetProvider)}
}

type codexCloudProvider struct{ *parser.SourceSetProvider }

var _ parser.StreamingRawCaptureSourceProvider = (*codexCloudProvider)(nil)

func (p *codexCloudProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) (bool, error) {
	err := p.DiscoverEach(parser.WithRawCaptureStreamingTraversal(ctx), yield)
	return err == nil, err
}

// PlanRawCapture captures the mirror file alone. Fetcher state files hold
// offsets and cursors for this machine only, so they never travel.
func (p *codexCloudProvider) PlanRawCapture(
	ctx context.Context, source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(parser.JSONLSource)
	if !ok || src.Root == "" || src.Path == "" || parser.IsS3URI(src.Root) ||
		!isCodexCloudMirrorPath(src.Root, src.Path) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("codex-cloud source is not a local mirror file")
	}
	info, err := os.Lstat(src.Path)
	if err != nil {
		return parser.RawCapturePlan{}, err
	}
	if !info.Mode().IsRegular() {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("codex-cloud mirror is not a regular file")
	}
	rel, err := filepath.Rel(src.Root, src.Path)
	if err != nil {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan(
			"resolve codex-cloud mirror path: %s", parser.RawCaptureFilesystemError(err),
		)
	}
	return parser.RawCapturePlan{
		ConfiguredRoot: src.Root,
		CaptureRoot:    src.Root,
		SourceKey:      source.Key,
		// The fetcher only appends whole zstd frames, apart from cutting a
		// torn tail; the capturer's prefix check turns that into a replace.
		Entries: []parser.RawCaptureEntry{{
			Path: filepath.ToSlash(rel), LocalPath: src.Path, Appendable: true,
		}},
	}, nil
}

func newCodexCloudSourceSet(roots []string) parser.JSONLSourceSet {
	return parser.NewJSONLSourceSet(parser.AgentCodexCloud, roots,
		parser.WithRecursive(),
		// filepath.Ext of a mirror file is ".zstd"; the default list is
		// ".jsonl" only.
		parser.WithExtensions(".zstd"),
		parser.WithIncludePath(isCodexCloudMirrorPath),
		parser.WithSessionIDFromPath(codexCloudThreadIDFromPath),
		parser.WithLookupIDValid(func(rawID string) bool {
			return strings.TrimSpace(rawID) != ""
		}),
		parser.WithParseFile(codexCloudParseFile),
		parser.WithForceReplace(),
	)
}

func isCodexCloudMirrorPath(_, path string) bool {
	return codexCloudThreadIDFromPath("", path) != ""
}

func codexCloudThreadIDFromPath(_, path string) string {
	id, ok := strings.CutSuffix(filepath.Base(path), codexCloudMirrorSuffix)
	if !ok {
		return ""
	}
	return id
}

func codexCloudParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	result, ok, err := ParseCodexCloudFile(ctx, path, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		// The monitor writes thread metadata before anything else, so a
		// file without it was written by a broken or older fetcher.
		log.Printf("codex-cloud: skipping %s: no thread metadata record", path)
		return nil, nil, nil
	}
	if req.Fingerprint.Hash != "" {
		result.Session.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{result}, nil, nil
}

func codexCloudProviderCapabilities() parser.Capabilities {
	source := parser.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	return parser.WithPollMetadataScan(parser.Capabilities{
		RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported,
			Shape:   parser.RawCaptureShapeFiles,
			Append:  parser.RawCaptureAppendOne,
		},
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	})
}
