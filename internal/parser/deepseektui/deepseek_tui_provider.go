package deepseektui

import (
	"context"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
)

// DeepSeek TUI stores each session as a single JSON file in a directory. It is
// a directory-of-files provider: discovery, watching, change classification,
// lookup, and fingerprinting come from JSONLSourceSet, and the ParseFile option
// makes that source set a full SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSourceSetFactory(
		def,
		deepSeekTUIProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet { return newDeepSeekTUISourceSet(cfg.Roots) },
	)
}

func newDeepSeekTUISourceSet(roots []string) parser.JSONLSourceSet {
	return parser.NewJSONLSourceSet(parser.AgentDeepSeekTUI, roots,
		parser.WithExtensions(".json"),
		parser.WithFollowSymlinkFiles(),
		parser.WithContentHashing(),
		parser.WithIncludePath(isDeepSeekTUISourcePath),
		parser.WithSessionIDFromPath(func(root, path string) string {
			return deepSeekTUISessionIDFromPath(path)
		}),
		parser.WithParseFile(deepSeekTUIParseFile),
	)
}

func deepSeekTUIParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseDeepSeekTUISession(ctx, path, req.Machine)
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

func isDeepSeekTUISourcePath(root, path string) bool {
	return isDeepSeekTUISessionFile(filepath.Base(path))
}

func deepSeekTUIProviderCapabilities() parser.Capabilities {
	return parser.WithPollMetadataScan(parser.Capabilities{
		Source: parser.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			SessionName:  parser.CapabilitySupported,
			Cwd:          parser.CapabilitySupported,
			Model:        parser.CapabilitySupported,
			Thinking:     parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
		},
	})
}
