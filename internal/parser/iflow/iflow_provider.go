package iflow

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// iFlow stores each chat as a JSONL transcript named session-<id>.jsonl in a
// per-project directory. It is a directory-of-files provider: discovery,
// watching, change classification, lookup, and fingerprinting come from
// DirectoryJSONLSourceSet. The ParseFile option makes that source set a full
// SourceSet so it rides the generic factory; RawSessionIDForLookup strips the
// subagent suffix from stored IDs so FindSource still matches the base file.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		iflowProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newIflowSourceSet(cfg.Roots) },
	)
}

func newIflowSourceSet(roots []string) sourceset.DirectoryJSONLSourceSet {
	return sourceset.NewDirectoryJSONLSourceSet(parser.AgentIflow, roots,
		sourceset.WithContentHashing(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isIflowSourcePath),
		sourceset.WithSessionIDFromPath(iflowSessionIDFromPath),
		sourceset.WithRawSessionIDForLookup(extractIflowBaseSessionID),
		sourceset.WithParseFile(iflowParseFile),
	)
}

func iflowParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	project := iflowResolveProject(ctx, req.Source, path)
	results, err := parseIflowSession(ctx, path, project, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if len(results) == 0 {
		return nil, nil, nil
	}
	// Mirror the legacy sync path: derive continuation/subagent
	// relationship types from parent linkage before emitting.
	parser.InferRelationshipTypes(results)
	if req.Fingerprint.Hash != "" {
		for i := range results {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}
	return results, nil, nil
}

// iflowResolveProject mirrors the legacy sync project resolution for iFlow:
// start from the project directory name, then prefer a canonical project
// derived from the session's recorded cwd and git branch when available.
func iflowResolveProject(
	ctx context.Context,
	source parser.SourceRef,
	path string,
) string {
	dirName := parser.FirstNonEmptyJSONLString(
		source.ProjectHint,
		sourceset.DirectoryJSONLProjectFromPath(path),
	)
	project := parser.GetProjectName(dirName)

	cwd, gitBranch := ExtractIflowProjectHints(path)
	if cwd != "" {
		if p := parser.ExtractProjectFromCwdWithBranchContext(
			ctx, cwd, gitBranch,
		); p != "" {
			project = p
		}
	}
	return project
}

func isIflowSourcePath(root, path string) bool {
	name := filepath.Base(path)
	return strings.HasPrefix(name, "session-") &&
		strings.HasSuffix(name, ".jsonl")
}

func iflowSessionIDFromPath(root, path string) string {
	if !isIflowSourcePath(root, path) {
		return ""
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	return strings.TrimPrefix(stem, "session-")
}

func iflowProviderCapabilities() parser.Capabilities {
	return sourceset.WithPollMetadataScan(parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			Thinking:     parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
		},
	})
}
