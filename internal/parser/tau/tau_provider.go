package tau

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSourceSetFactory(
		def,
		tauProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SourceSet { return newTauSourceSet(cfg) },
	)
}

func newTauSourceSet(cfg parser.ProviderConfig) parser.DirectoryJSONLSourceSet {
	return parser.NewDirectoryJSONLSourceSet(parser.AgentTau, cfg.Roots,
		parser.WithIncludePath(isTauSourcePath),
		parser.WithProjectHint(func(root, path string) string { return "" }),
		parser.WithSessionIDFromPath(func(root, path string) string {
			return tauSessionIDFromPathWithRewriter(root, path, cfg.PathRewriter)
		}),
		parser.WithLookupIDValid(isValidTauSessionID),
		parser.WithParseFile(func(ctx context.Context, path string, req parser.ParseRequest) (
			[]parser.ParseResult, []string, error,
		) {
			return tauParseFile(ctx, path, req, cfg.PathRewriter)
		}),
		parser.WithForceReplace(),
	)
}

func isTauSourcePath(root, path string) bool {
	name := filepath.Base(path)
	if name == "index.jsonl" || !strings.HasSuffix(name, ".jsonl") {
		return false
	}
	return isValidTauSessionID(tauSessionIDFromPath(root, path))
}

func tauSessionIDFromPath(root, path string) string {
	return tauSessionIDFromPathWithRewriter(root, path, nil)
}

func tauSessionIDFromPathWithRewriter(
	root, path string, pathRewriter func(string) string,
) string {
	name, ok := strings.CutSuffix(filepath.Base(path), ".jsonl")
	if !ok || name == "index" {
		return ""
	}
	if name != "default" {
		return name
	}
	if root == "" {
		root = filepath.Dir(filepath.Dir(path))
	}
	if pathRewriter != nil {
		root = pathRewriter(root)
	}
	rootHash := sha256.Sum256([]byte(filepath.Clean(root)))
	return "default-" + hex.EncodeToString([]byte(filepath.Base(filepath.Dir(path)))) + "-" +
		hex.EncodeToString(rootHash[:16])
}

func isValidTauSessionID(rawID string) bool {
	if rawID == "" {
		return false
	}
	for _, c := range rawID {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func tauParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
	pathRewriter func(string) string,
) ([]parser.ParseResult, []string, error) {
	session, messages, err := parseTauSession(
		ctx, path, req.Machine, pathRewriter,
	)
	if err != nil {
		return nil, nil, err
	}
	if session == nil {
		return nil, nil, nil
	}
	if req.Fingerprint.Hash != "" {
		session.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{{Session: *session, Messages: messages}}, nil, nil
}

func tauProviderCapabilities() parser.Capabilities {
	caps := parser.Capabilities{
		Source: parser.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
	}
	caps.Source.ForceReplaceOnParse = parser.CapabilitySupported
	return parser.WithPollMetadataScan(caps)
}
