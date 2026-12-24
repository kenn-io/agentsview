package opencodereview

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSourceSetFactory(
		def,
		openCodeReviewProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet {
			return newOpenCodeReviewSourceSet(cfg.Roots)
		},
	)
}

func newOpenCodeReviewSourceSet(roots []string) parser.DirectoryJSONLSourceSet {
	return parser.NewDirectoryJSONLSourceSet(
		parser.AgentOpenCodeReview,
		roots,
		parser.WithSymlinkFollowing(),
		parser.WithIncludePath(isOpenCodeReviewSourcePath),
		parser.WithSessionIDFromPath(openCodeReviewSessionIDFromPath),
		parser.WithParseFile(openCodeReviewParseFile),
		parser.WithForceReplace(),
	)
}

func isOpenCodeReviewSourcePath(root, path string) bool {
	if !parser.IsDirectoryJSONLPath(root, path) || filepath.Ext(path) != ".jsonl" {
		return false
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	return parser.IsValidSessionID(stem)
}

func openCodeReviewSessionIDFromPath(root, path string) string {
	if !isOpenCodeReviewSourcePath(root, path) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func openCodeReviewParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	result, err := parseOpenCodeReviewFile(
		ctx, path, req.Source.ProjectHint, req.Machine, req.Fingerprint,
	)
	if err != nil {
		return nil, nil, err
	}
	if result == nil {
		return nil, nil, nil
	}
	return []parser.ParseResult{*result}, nil, nil
}

func openCodeReviewProviderCapabilities() parser.Capabilities {
	source := parser.JSONLFileProviderSourceCapabilities()
	source.ForceReplaceOnParse = parser.CapabilitySupported
	return parser.WithPollMetadataScan(parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			TruncationStatus:     parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	})
}
