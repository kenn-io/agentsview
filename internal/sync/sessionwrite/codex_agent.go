package sessionwrite

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
)

// IsCodexFormatAgent reports whether an agent stores sessions in the Codex
// rollout-JSONL layout: UUID-bearing filenames, a dated year/month/day tree
// with an optional flat archive, and JSONL-tail incremental appends. It gates
// the format-shaped branches (duplicate resolution, layout preference,
// reconciliation identity, parse-diff mtime) so the Codex forks get the same
// handling. Branches that depend on Codex's session_index.jsonl sidecar or its
// S3 archive layout stay keyed to parser.AgentCodex alone: agentsview reads
// neither for the forks.
func IsCodexFormatAgent(agent parser.AgentType) bool {
	return parser.IsCodexFormatAgent(agent)
}

func (w *Writer) CodexMetadata() codex.CodexMetadata {
	if provider, ok := w.Sources().ProviderStatHashers[parser.AgentCodex].(codex.CodexMetadataProvider); ok {
		return provider.Metadata()
	}
	return codex.CodexMetadata{}
}
