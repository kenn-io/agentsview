package sourcefile

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// IsClaudeFormatAgent reports whether an agent stores sessions as Claude
// projects-layout JSONL transcripts parsed by the shared Claude DAG pipeline.
// Like IsCodexFormatAgent for TraeX, it gates the format-shaped branches
// (duplicate expansion and dedup, reconciliation identity, atomic
// multi-session DAG completion, S3 transcript stat and hydration) so the
// ICodeMate terminal CLI gets the same handling as Claude. Branches tied to
// Claude's legacy archive semantics (stale-fork-only cleanup) or to
// ICodeMate's sidecar-composite freshness stay keyed to the concrete agent.
// OpenClaude also stores this layout but parses linearly to one session per
// file, so it stays outside this set.
func IsClaudeFormatAgent(agent parser.AgentType) bool {
	return ingest.IsClaudeFormatAgent(agent)
}

func IsClaudeFormatTranscriptFile(file parser.DiscoveredFile) bool {
	return IsClaudeFormatTranscript(file.Agent, file.Path)
}

// IsClaudeFormatTranscript additionally requires a session-bearing .jsonl
// path. For ICodeMate this distinguishes CLI transcripts from the agent's
// OpenCode-storage family, which shares the same agent label.
func IsClaudeFormatTranscript(agent parser.AgentType, path string) bool {
	return ingest.IsClaudeFormatTranscript(agent, path)
}

// ClaudeFormatArchiveSessionID maps a raw filename-derived session ID into
// the owning agent's archive namespace using its registry ID prefix
// (empty for Claude, "icodemate:" for ICodeMate).
func ClaudeFormatArchiveSessionID(agent parser.AgentType, rawSessionID string) string {
	def, ok := parser.AgentByType(agent)
	if !ok || def.IDPrefix == "" {
		return rawSessionID
	}
	return def.IDPrefix + strings.TrimPrefix(rawSessionID, def.IDPrefix)
}

// UsesCompositeSidecarFreshness reports whether a source's freshness signals
// (effective mtime, duplicate-selection stat, polling cutoff) must include
// persisted tool-result sidecars. ICodeMate CLI and CodeBuddy 5.x transcripts
// opt in: Claude keeps plain-file freshness because its stored fingerprints
// hash only the transcript, and switching would invalidate every archived
// Claude fingerprint.
func UsesCompositeSidecarFreshness(agent parser.AgentType, path string) bool {
	return (agent == parser.AgentIcodemate && IsClaudeFormatTranscript(agent, path)) ||
		(agent == parser.AgentCodeBuddy && strings.HasSuffix(path, ".jsonl"))
}

func ClaudeSessionIDFromPath(path string) string {
	name := filepath.Base(path)
	sessionID, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return ""
	}
	return sessionID
}

func (fp *Processor) PickPreferredClaudeDiscoveredFile(ctx context.Context,
	sessionID string, candidates []parser.DiscoveredFile,
) parser.DiscoveredFile {
	if len(candidates) == 1 {
		return candidates[0]
	}

	idPrefix := fp.Writer.IDPrefix
	if sessionwrite.IsS3SourcePath(candidates[0].Path) {
		idPrefix = S3SessionIDPrefix(candidates[0].Machine)
	}
	fullID := sessionwrite.ApplyIDPrefixToID(
		idPrefix, ClaudeFormatArchiveSessionID(candidates[0].Agent, sessionID),
	)
	storedPath := fp.Writer.DB.GetSessionFilePath(ctx, fullID)
	if storedPath != "" {
		for _, candidate := range candidates {
			if fp.Writer.EffectiveSourcePath(candidate.Path) != storedPath {
				continue
			}
			// Per the ClaudeFormatTranscriptPreference policy: ICodeMate's
			// committed copy stays preferred even when its composite sidecar
			// metadata moved, while Claude's committed copy must still match
			// the stored stat. Either way a competitor wins only with strict
			// transcript append progress.
			if candidate.Agent == parser.AgentIcodemate ||
				fp.claudeSourceMatchesStored(ctx, fullID, candidate) {
				best := candidate
				for _, competing := range candidates {
					if fp.Writer.EffectiveSourcePath(competing.Path) == storedPath ||
						!claudeCandidateHasAppendProgress(competing, candidate) {
						continue
					}
					if preferClaudeDiscoveredFile(competing, best) {
						best = competing
					}
				}
				return best
			}
		}
	}

	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if preferClaudeDiscoveredFile(candidate, best) {
			best = candidate
		}
	}
	return best
}

func (fp *Processor) claudeSourceMatchesStored(ctx context.Context,
	sessionID string, file parser.DiscoveredFile,
) bool {
	size, mtime, ok := ClaudeFormatFileSourceInfo(file)
	if !ok {
		return false
	}
	storedSize, storedMtime, ok := fp.Writer.DB.GetSessionFileInfo(ctx, sessionID)
	if !ok {
		return false
	}
	if storedSize != size || storedMtime != mtime {
		return false
	}
	if file.SourceFingerprint != "" {
		storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, sessionID)
		if !ok || storedHash != file.SourceFingerprint {
			return false
		}
	}
	return fp.Writer.DB.GetSessionDataVersion(ctx, sessionID) >= db.CurrentDataVersion()
}

func claudeCandidateHasAppendProgress(
	candidate, current parser.DiscoveredFile,
) bool {
	candidateSize, _, candidateOK := ClaudeTranscriptFileSourceInfo(candidate)
	currentSize, _, currentOK := ClaudeTranscriptFileSourceInfo(current)
	if !candidateOK || !currentOK {
		return false
	}
	return candidateSize > currentSize
}

func preferClaudeDiscoveredFile(
	candidate, current parser.DiscoveredFile,
) bool {
	candidateSize, candidateMtime, candidateOK := ClaudeTranscriptFileSourceInfo(candidate)
	currentSize, currentMtime, currentOK := ClaudeTranscriptFileSourceInfo(current)
	switch {
	case candidateOK && !currentOK:
		return true
	case !candidateOK && currentOK:
		return false
	case candidateOK && currentOK:
		candidatePrimary, candidateSecondary := ClaudeFormatTranscriptPreference(
			candidate.Agent, candidateSize, candidateMtime,
		)
		currentPrimary, currentSecondary := ClaudeFormatTranscriptPreference(
			current.Agent, currentSize, currentMtime,
		)
		if candidatePrimary != currentPrimary {
			return candidatePrimary > currentPrimary
		}
		if candidateSecondary != currentSecondary {
			return candidateSecondary > currentSecondary
		}
	}
	return candidate.Path < current.Path
}

// ClaudeFormatTranscriptPreference orders same-session duplicate transcripts
// across configured roots. The policy per agent:
//
// Claude transcripts are append-only, so a larger copy is strictly newer
// work: rank size first, mtime second. The committed stored copy wins only
// while its stat still matches the stored metadata (an unchanged committed
// copy); see PickPreferredClaudeDiscoveredFile.
//
// ICodeMate CLI transcripts are rewritten in place (ForceReplace parses), so
// size is not progress: a legitimately shortened rewrite must beat a larger
// stale copy. The committed stored path stays preferred unless a competing
// copy shows strict transcript append progress (a continued session moved to
// another root); among uncommitted copies, mtime ranks first and size breaks
// ties. Only transcript bytes participate — sidecar composites are reserved
// for freshness, not duplicate ranking, so bulky tool results cannot outrank
// a newer transcript.
func ClaudeFormatTranscriptPreference(
	agent parser.AgentType, size, mtime int64,
) (primary, secondary int64) {
	if agent == parser.AgentIcodemate {
		return mtime, size
	}
	return size, mtime
}

func ClaudeTranscriptFileSourceInfo(
	file parser.DiscoveredFile,
) (size, mtime int64, ok bool) {
	if sessionwrite.IsS3SourcePath(file.Path) {
		if file.TranscriptMtime != 0 {
			return file.TranscriptSize, file.TranscriptMtime, true
		}
		obj, err := StatS3Object(file.Path)
		if err != nil {
			return 0, 0, false
		}
		return obj.Size, obj.LastModified.UnixNano(), true
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return 0, 0, false
	}
	return info.Size(), info.ModTime().UnixNano(), true
}

func ClaudeFormatFileSourceInfo(
	file parser.DiscoveredFile,
) (size, mtime int64, ok bool) {
	if sessionwrite.IsS3SourcePath(file.Path) {
		if file.SourceMtime != 0 {
			return file.SourceSize, file.SourceMtime, true
		}
		obj, err := StatS3SourceObject(parser.DiscoveredFile{
			Agent: parser.AgentClaude,
			Path:  file.Path,
		})
		if err != nil {
			return 0, 0, false
		}
		return obj.Size, obj.LastModified.UnixNano(), true
	}
	if UsesCompositeSidecarFreshness(file.Agent, file.Path) {
		size, mtime, err := claude.ClaudeLayoutCompositeFileInfo(file.Path)
		return size, mtime, err == nil
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return 0, 0, false
	}
	return info.Size(), info.ModTime().UnixNano(), true
}
