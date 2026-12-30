package zencoder

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Zencoder stores each session as a single JSONL file in a directory. It is a
// directory-of-files provider: discovery, watching, change classification,
// lookup, and fingerprinting come from JSONLSourceSet, and the ParseFile option
// makes that source set a full SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		zencoderProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newZencoderSourceSet(cfg.Roots) },
	)
}

func newZencoderSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentZencoder, roots,
		sourceset.WithFollowSymlinkFiles(),
		sourceset.WithContentHashing(),
		sourceset.WithIncludePath(isZencoderSourcePath),
		sourceset.WithSessionIDFromPath(zencoderSessionIDFromPath),
		sourceset.WithParseFile(zencoderParseFile),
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
	return sourceset.WithPollMetadataScan(parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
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
