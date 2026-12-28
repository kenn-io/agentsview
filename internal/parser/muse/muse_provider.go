package muse

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Muse Code logs each session under a local-date directory tree:
// <root>/YYYY/MM/DD/<session-id>/session.jsonl, with subagent logs at
// <session-dir>/subagent/<child-id>/session.jsonl. Discovery descends only
// into that shape, which keeps tool output spills, approval-review logs, and
// the derived .msp-view-v1 cache out of the scan.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		museProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newMuseSourceSet(cfg.Roots) },
	)
}

func newMuseSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentMuse, roots,
		sourceset.WithRecursive(),
		sourceset.WithDescendPath(isMuseDescendPath),
		sourceset.WithIncludePath(isMuseSourcePath),
		sourceset.WithProjectHint(func(root, path string) string { return "" }),
		sourceset.WithSessionIDFromPath(func(root, path string) string {
			if !isMuseSourcePath(root, path) {
				return ""
			}
			return museSessionIDFromLogPath(path)
		}),
		sourceset.WithParseFile(museParseFile),
		// The fold can move usage between a message and a standalone usage
		// event as a response's later records arrive, so each parse
		// replaces the stored session.
		sourceset.WithForceReplace(),
	)
}

func museParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	result, err := parseMuseSession(ctx, path, req.Machine)
	if err != nil || result == nil {
		return nil, nil, err
	}
	if req.Fingerprint.Hash != "" {
		result.Session.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{*result}, nil, nil
}

// museRelParts splits path into components relative to root, or returns
// nil when path is not below root.
func museRelParts(root, path string) []string {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	return strings.Split(filepath.ToSlash(rel), "/")
}

// isMuseDirChain reports whether parts is a prefix of the Muse session
// directory shape: year, month, day, session ID, then any number of
// subagent/<child-id> pairs.
func isMuseDirChain(parts []string) bool {
	for i, part := range parts {
		var ok bool
		switch {
		case i == 0:
			ok = museDigits(part, 4)
		case i == 1 || i == 2:
			ok = museDigits(part, 2)
		case i == 3:
			ok = parser.IsValidSessionID(part)
		case i%2 == 0:
			ok = part == museSubagentDirName
		default:
			ok = parser.IsValidSessionID(part)
		}
		if !ok {
			return false
		}
	}
	return true
}

func isMuseDescendPath(root, path string) bool {
	parts := museRelParts(root, path)
	return parts != nil && isMuseDirChain(parts)
}

func isMuseSourcePath(root, path string) bool {
	parts := museRelParts(root, path)
	if len(parts) < 5 || parts[len(parts)-1] != museLogName {
		return false
	}
	dirs := parts[:len(parts)-1]
	// A session directory ends on an ID, never on a bare subagent/ folder.
	return len(dirs)%2 == 0 && isMuseDirChain(dirs)
}

func museDigits(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func museProviderCapabilities() parser.Capabilities {
	caps := parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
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
			AggregateUsageEvents: parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
	caps.Source.ForceReplaceOnParse = parser.CapabilitySupported
	return sourceset.WithPollMetadataScan(caps)
}
