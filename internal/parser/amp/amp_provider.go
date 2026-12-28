package amp

import (
	"context"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
)

// Amp stores each thread as a single JSON file in a directory. It is a
// directory-of-files provider: discovery, watching, change classification,
// lookup, and fingerprinting come from JSONLSourceSet, and the ParseFile option
// makes that source set a full SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSourceSetFactory(
		def,
		ampProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet { return newAmpSourceSet(cfg.Roots) },
	)
}

func newAmpSourceSet(roots []string) parser.JSONLSourceSet {
	return parser.NewJSONLSourceSet(parser.AgentAmp, roots,
		parser.WithExtensions(".json"),
		parser.WithFollowSymlinkFiles(),
		parser.WithContentHashing(),
		parser.WithIncludePath(isAmpSourcePath),
		parser.WithSessionIDFromPath(func(root, path string) string {
			return ampThreadIDFromPath(path)
		}),
		parser.WithParseFile(ampParseFile),
	)
}

func ampParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseAmpSession(ctx, path, req.Machine)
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

func isAmpSourcePath(root, path string) bool {
	return IsAmpThreadFileName(filepath.Base(path))
}

func ampProviderCapabilities() parser.Capabilities {
	return parser.WithPollMetadataScan(parser.Capabilities{
		Source: parser.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	})
}
