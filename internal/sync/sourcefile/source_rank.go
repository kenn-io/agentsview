package sourcefile

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func ReconciliationSourceIdentity(agent parser.AgentType, source parser.SourceRef) string {
	path := ProviderDiscoveredPath(source)
	if IsClaudeFormatTranscript(agent, path) {
		return ClaudeSessionIDFromPath(path)
	}
	if IsOpenCodeFormatAgent(agent) {
		if statPath := ValidatedProviderSourceStatPath(path); statPath != path {
			_, sessionID, _ := parser.ParseVirtualSourcePath(path)
			return sessionID
		}
		if strings.EqualFold(filepath.Ext(path), ".json") {
			return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
	}
	for _, candidate := range []string{source.Key, source.FingerprintKey, source.DisplayPath} {
		if candidate != "" {
			return sessionwrite.CanonicalReconciliationSourceIdentity(candidate)
		}
	}
	return ""
}

func reconciliationMemberIdentity(
	agent parser.AgentType, source parser.SourceRef,
) string {
	if source.ReconciliationIdentity != "" {
		return source.ReconciliationIdentity
	}
	return ReconciliationSourceIdentity(agent, source)
}

func reconciliationSourceRankLower(
	candidate, stored parser.ReconciliationSourceRank,
) bool {
	if candidate.Class != stored.Class {
		return candidate.Class < stored.Class
	}
	if candidate.Recency != stored.Recency {
		return candidate.Recency < stored.Recency
	}
	if candidate.TieBreak != stored.TieBreak {
		return candidate.TieBreak < stored.TieBreak
	}
	return candidate.Path > stored.Path
}

func (fp *Processor) StoredSourceRanksHigher(
	ctx context.Context,
	provider parser.Provider,
	storedPath string,
	candidate parser.SourceRef,
) (bool, error) {
	resolver, resolves := provider.(parser.ReconciliationSourceResolver)
	ranker, ranks := provider.(parser.ReconciliationSourceRanker)
	if !resolves || !ranks || storedPath == "" {
		return false, nil
	}
	if fp.Writer.PathRewriter != nil {
		if fp.StoredPathResolver == nil {
			return false, nil
		}
		resolvedPath, ok := fp.StoredPathResolver(storedPath)
		if !ok || resolvedPath == "" {
			return false, nil
		}
		storedPath = resolvedPath
	}
	stored, found, err := resolver.SourceForReconciliation(
		ctx, storedPath, candidate.ProjectHint,
	)
	if err != nil || !found {
		return false, err
	}
	return reconciliationSourceRankLower(
		ranker.ReconciliationSourceRank(candidate),
		ranker.ReconciliationSourceRank(stored),
	), nil
}

func (fp *Processor) providerSourceLowerRanked(
	ctx context.Context,
	provider parser.Provider,
	agent parser.AgentType,
	candidate parser.SourceRef,
) (bool, error) {
	if _, ok := provider.(parser.ReconciliationSourceRanker); !ok {
		return false, nil
	}
	identity := reconciliationMemberIdentity(agent, candidate)
	if identity == "" {
		return false, nil
	}
	fullSessionID := sessionwrite.ApplyIDPrefixToID(
		provider.Definition().IDPrefix, identity,
	)
	fullSessionID = sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, fullSessionID)
	storedPath := fp.Writer.DB.GetSessionFilePath(ctx, fullSessionID)
	return fp.StoredSourceRanksHigher(ctx, provider, storedPath, candidate)
}
