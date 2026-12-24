package zencoder

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// Zencoder stores each session as a single JSONL file in a directory. It is a
// directory-of-files provider: discovery, watching, change classification,
// lookup, and fingerprinting come from JSONLSourceSet, and the ParseFile option
// makes that source set a full SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSourceSetFactory(
		def,
		zencoderProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet { return newZencoderSourceSet(cfg.Roots) },
	)
}

func newZencoderSourceSet(roots []string) parser.JSONLSourceSet {
	return parser.NewJSONLSourceSet(parser.AgentZencoder, roots,
		parser.WithFollowSymlinkFiles(),
		parser.WithContentHashing(),
		parser.WithIncludePath(isZencoderSourcePath),
		parser.WithSessionIDFromPath(zencoderSessionIDFromPath),
		parser.WithParseFile(zencoderParseFile),
	)
}

func zencoderParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseZencoderSession(ctx, path, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil, nil
}

func isZencoderSourcePath(root, path string) bool {
	return IsZencoderSessionFileName(filepath.Base(path))
}

func zencoderSessionIDFromPath(root, path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func zencoderProviderCapabilities() parser.Capabilities {
	return parser.WithPollMetadataScan(parser.Capabilities{
		Source: parser.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:  parser.CapabilitySupported,
			Cwd:           parser.CapabilitySupported,
			Relationships: parser.CapabilitySupported,
			Subagents:     parser.CapabilitySupported,
			Thinking:      parser.CapabilitySupported,
			ToolCalls:     parser.CapabilitySupported,
			ToolResults:   parser.CapabilitySupported,
		},
	})
}
