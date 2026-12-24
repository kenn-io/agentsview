package icodemate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Icodemate exposes two storage families under the single icodemate agent:
// the VSCode-extension plugin path (OpenCode storage on
// ~/.local/share/icodemate, owned by the OpenCode-format source set) and the
// terminal CLI path (~/.icodemate/cli/projects), whose per-session JSONL
// transcripts match Claude Code's project layout
// (<root>/<project>/<session>.jsonl). The CLI source set is the shared
// ClaudeSourceSet instantiated with Icodemate's layout spec; only Parse is
// owned here, relabeling every parsed session onto Icodemate's agent and
// icodemate: ID prefix.

var _ sourceset.SourceSet = (*icodemateCLISourceSet)(nil)

type icodemateCLISourceSet struct {
	claude.ClaudeSourceSet
}

func newIcodemateCLISourceSet(roots []string) *icodemateCLISourceSet {
	return &icodemateCLISourceSet{
		ClaudeSourceSet: claude.NewClaudeLayoutSourceSet(
			claudeLayoutSpecIcodemateCLI(), roots,
		),
	}
}

// claudeLayoutSpecIcodemateCLI adapts the shared Claude projects layout to
// the ICodeMate terminal CLI. Watch coverage carries no *.jsonl glob and
// SidecarSources is on because persisted tool-result companions participate
// in freshness: a sidecar-only change must invalidate the owning transcript.
func claudeLayoutSpecIcodemateCLI() claude.ClaudeLayoutSpec {
	return claude.ClaudeLayoutSpec{
		Agent:          parser.AgentIcodemate,
		DirLabel:       "IcodeMate CLI project directory",
		DebounceScope:  "cli-projects",
		ListFiles:      IcodemateCLIProjectSessionFiles,
		SidecarSources: true,
	}
}

func (s *icodemateCLISourceSet) ParseSourceSize(
	ctx context.Context, source parser.SourceRef,
) (int64, error) {
	path, ok := s.PathFromSource(source)
	if !ok {
		return 0, errors.New("icodemate cli source path unavailable")
	}
	return claude.ClaudeLayoutParseSourceSize(ctx, []string{path})
}

func (s *icodemateCLISourceSet) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := s.PathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("icodemate cli source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine)
	project := claude.ClaudeProviderProject(ctx, parser.FirstNonEmptyJSONLString(
		req.Source.ProjectHint,
		filepath.Base(filepath.Dir(path)),
	), path)
	var persistedOutputPathResolver func(string) (string, bool)
	if req.StoredPathResolver != nil {
		persistedOutputPathResolver = func(path string) (string, bool) {
			if local, ok := req.StoredPathResolver(path); ok {
				return local, true
			}
			return req.StoredPathResolver(machine + ":" + path)
		}
	}
	results, excludedIDs, err := parseIcodemateCLISession(
		ctx, path, project, machine, persistedOutputPathResolver,
	)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if slices.ContainsFunc(results, func(result parser.ParseResult) bool {
		return result.Session.IsTruncated
	}) {
		return parser.ParseOutcome{ResultSetComplete: false}, nil
	}
	for i := range results {
		if req.Fingerprint.Size != 0 {
			results[i].Session.File.Size = req.Fingerprint.Size
		}
		if req.Fingerprint.MTimeNS != 0 {
			results[i].Session.File.Mtime = req.Fingerprint.MTimeNS
		}
		if req.Fingerprint.Hash != "" {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}
	out := make([]parser.ParseResultOutcome, 0, len(results))
	for _, result := range results {
		out = append(out, parser.ParseResultOutcome{
			Result:      result,
			DataVersion: parser.DataVersionCurrent,
		})
	}
	return parser.ParseOutcome{
		Results:            out,
		ExcludedSessionIDs: excludedIDs,
		ResultSetComplete:  true,
		ForceReplace:       true,
	}, nil
}

// parseIcodemateCLISession parses one ICodeMate CLI JSONL transcript through
// the shared Claude graph parser, then moves every result into ICodeMate's
// namespace. Reusing the graph parser is required for fork selection,
// streaming assistant snapshots, and persisted tool-result sidecars to keep
// the same semantics as the compatible Claude transcript format.
func parseIcodemateCLISession(
	ctx context.Context, path, project, machine string,
	persistedOutputPathResolver func(string) (string, bool),
) ([]parser.ParseResult, []string, error) {
	results, excluded, err := claude.ClaudeParseFile(
		ctx, path, project, machine,
		claude.ClaudeParseOptions{
			CompatibleTitleEvents:       true,
			PersistedOutputPathResolver: persistedOutputPathResolver,
		},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("icodemate cli parse %s: %w", path, err)
	}

	parser.InferRelationshipTypes(results)
	applyIcodemateCLIIdentity(results)
	for i := range excluded {
		excluded[i] = icodemateCLISessionID(excluded[i])
	}
	return results, excluded, nil
}

func icodemateCLISessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "icodemate:") {
		return id
	}
	return "icodemate:" + id
}

func applyIcodemateCLIIdentity(results []parser.ParseResult) {
	for i := range results {
		result := &results[i]
		result.Session.Agent = parser.AgentIcodemate
		result.Session.ID = icodemateCLISessionID(result.Session.ID)
		result.Session.ParentSessionID = icodemateCLISessionID(
			result.Session.ParentSessionID,
		)
		result.Session.SourceSessionID = icodemateCLISessionID(
			result.Session.SourceSessionID,
		)
		for j := range result.Messages {
			for k := range result.Messages[j].ToolCalls {
				call := &result.Messages[j].ToolCalls[k]
				call.SubagentSessionID = icodemateCLISessionID(
					call.SubagentSessionID,
				)
				for n := range call.ResultEvents {
					call.ResultEvents[n].SubagentSessionID = icodemateCLISessionID(
						call.ResultEvents[n].SubagentSessionID,
					)
				}
			}
		}
	}
}
