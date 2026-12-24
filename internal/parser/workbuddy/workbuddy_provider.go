package workbuddy

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// WorkBuddy stores each session as a JSONL file in a project directory, with
// subagent transcripts nested under a "subagents" subdirectory. It is a
// directory-of-files provider: discovery, watching, change classification,
// lookup, and fingerprinting come from JSONLSourceSet, and the ParseFile option
// makes that source set a full SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		workBuddyProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newWorkBuddySourceSet(cfg.Roots) },
	)
}

func newWorkBuddySourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentWorkBuddy, roots,
		sourceset.WithRecursive(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithContentHashing(),
		sourceset.WithIncludePath(isWorkBuddySourcePath),
		sourceset.WithProjectHint(workBuddyProjectHintFromPath),
		sourceset.WithSessionIDFromPath(workBuddySessionIDFromPath),
		sourceset.WithLookupIDValid(isWorkBuddyLookupID),
		sourceset.WithParseFile(workBuddyParseFile),
	)
}

func workBuddyParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseWorkBuddySession(ctx, path, req.Source.ProjectHint, req.Machine)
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

func isWorkBuddySourcePath(root, path string) bool {
	parts, ok := workBuddyPathParts(root, path)
	if !ok {
		return false
	}
	switch len(parts) {
	case 2:
		stem, ok := strings.CutSuffix(parts[1], ".jsonl")
		return ok && parser.IsValidSessionID(stem)
	case 4:
		return parser.IsValidSessionID(parts[1]) &&
			parts[2] == "subagents" &&
			strings.HasSuffix(parts[3], ".jsonl")
	default:
		return false
	}
}

func workBuddyProjectHintFromPath(root, path string) string {
	parts, ok := workBuddyPathParts(root, path)
	if !ok || len(parts) < 2 {
		return ""
	}
	return parts[0]
}

func workBuddySessionIDFromPath(root, path string) string {
	if !isWorkBuddySourcePath(root, path) {
		return ""
	}
	parts, _ := workBuddyPathParts(root, path)
	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if len(parts) == 4 {
		return parts[1] + ":subagent:" + stem
	}
	return stem
}

func isWorkBuddyLookupID(rawID string) bool {
	if rawID == "" {
		return false
	}
	sessionID, subagentID, hasSubagent := strings.Cut(rawID, ":subagent:")
	if !parser.IsValidSessionID(sessionID) {
		return false
	}
	return !hasSubagent || parser.IsValidSessionID(subagentID)
}

func workBuddyPathParts(root, path string) ([]string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
	}
	return parts, true
}

func workBuddyProviderCapabilities() parser.Capabilities {
	return sourceset.WithPollMetadataScan(parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	})
}
