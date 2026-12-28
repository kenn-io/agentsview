package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/icodemate"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

func (e *Engine) expandClaudeDuplicateCandidates(
	ctx context.Context,
	files []parser.DiscoveredFile,
) ([]parser.DiscoveredFile, error) {
	sessionIDs := make(map[parser.AgentType]map[string]struct{})
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		seen[string(file.Agent)+"\x00"+file.Path] = struct{}{}
		if !sourcefile.IsClaudeFormatTranscriptFile(file) {
			continue
		}
		sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
		if sessionID == "" {
			continue
		}
		if sessionIDs[file.Agent] == nil {
			sessionIDs[file.Agent] = make(map[string]struct{})
		}
		sessionIDs[file.Agent][sessionID] = struct{}{}
	}
	if len(sessionIDs) == 0 {
		return files, nil
	}

	out := files
	for agent, ids := range sessionIDs {
		for _, root := range e.writer.Sources().AgentDirs[agent] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var candidates []parser.DiscoveredFile
			if agent == parser.AgentClaude && e.claudeProjectSessionFiles != nil {
				candidates = e.claudeProjectSessionFiles(root)
			} else {
				candidates = icodemate.ProjectJSONLSessionCandidates(root, agent, ids)
			}
			for _, candidate := range candidates {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				sessionID := sourcefile.ClaudeSessionIDFromPath(candidate.Path)
				if _, ok := ids[sessionID]; !ok {
					continue
				}
				key := string(candidate.Agent) + "\x00" + candidate.Path
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, candidate)
			}
		}
	}
	return out, nil
}

func (e *Engine) dedupeClaudeDiscoveredFiles(ctx context.Context,
	files []parser.DiscoveredFile,
) []parser.DiscoveredFile {
	byKey := make(map[string][]parser.DiscoveredFile)
	sessionIDByKey := make(map[string]string)
	for _, file := range files {
		if !sourcefile.IsClaudeFormatTranscriptFile(file) {
			continue
		}
		sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
		if sessionID == "" {
			continue
		}
		key := claudeDiscoveredFileKey(file, sessionID)
		byKey[key] = append(byKey[key], file)
		sessionIDByKey[key] = sessionID
	}
	if len(byKey) == 0 {
		return files
	}

	preferred := make(map[string]parser.DiscoveredFile, len(byKey))
	for key, candidates := range byKey {
		preferred[key] = e.files.PickPreferredClaudeDiscoveredFile(ctx,
			sessionIDByKey[key], candidates,
		)
	}

	out := files[:0]
	seen := make(map[string]struct{}, len(preferred))
	for _, file := range files {
		if !sourcefile.IsClaudeFormatTranscriptFile(file) {
			out = append(out, file)
			continue
		}
		sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
		if sessionID == "" {
			out = append(out, file)
			continue
		}
		key := claudeDiscoveredFileKey(file, sessionID)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, preferred[key])
	}
	return out
}

func claudeDiscoveredFileKey(
	file parser.DiscoveredFile, sessionID string,
) string {
	return string(file.Agent) + "\x00" + discoveredFileIDPrefix(file) + "\x00" + sessionID
}
