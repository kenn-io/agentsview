package factory

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Factory Droid stores each session as <uuid>.jsonl inside a per-cwd
// directory (the cwd path with "/" replaced by "-"), plus a
// <uuid>.settings.json sidecar holding session-level token totals. It is a
// directory-of-files provider on DirectoryJSONLSourceSet; the sidecar is an
// optional companion so a settings write re-parses the transcript for usage
// and an unreadable sidecar does not block the transcript. Every parse
// replaces the stored messages: a tool_result appended after a sync folds
// into an earlier tool call, which an append-only write would never update.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		factoryProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newFactorySourceSet(cfg.Roots) },
	)
}

func newFactorySourceSet(roots []string) sourceset.DirectoryJSONLSourceSet {
	return sourceset.NewDirectoryJSONLSourceSet(parser.AgentFactory, roots,
		sourceset.WithContentHashing(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isFactorySourcePath),
		sourceset.WithSessionIDFromPath(factorySessionIDFromPath),
		sourceset.WithCompanionFiles(func(transcript string) []string {
			return []string{factorySettingsPath(transcript)}
		}),
		sourceset.WithOptionalCompanion(func(path string) bool {
			return strings.HasSuffix(path, factorySettingsSuffix)
		}),
		sourceset.WithCompanionTranscript(factoryTranscriptForCompanion),
		sourceset.WithParseFile(factoryParseFile),
		sourceset.WithForceReplace(),
	)
}

func factoryParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	hint := parser.FirstNonEmptyJSONLString(
		req.Source.ProjectHint, sourceset.DirectoryJSONLProjectFromPath(path),
	)
	results, err := parseFactorySession(ctx, path, parser.GetProjectName(hint), req.Machine)
	if err != nil {
		return nil, nil, err
	}
	// The fingerprint aggregates transcript + settings.json companion, so
	// the stored file identity must mirror it or freshness never matches.
	for i := range results {
		if req.Fingerprint.Size > 0 {
			results[i].Session.File.Size = req.Fingerprint.Size
		}
		if req.Fingerprint.MTimeNS > 0 {
			results[i].Session.File.Mtime = req.Fingerprint.MTimeNS
		}
		if req.Fingerprint.Hash != "" {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}
	return results, nil, nil
}

func isFactorySourcePath(_, path string) bool {
	name := filepath.Base(path)
	return strings.HasSuffix(name, ".jsonl") &&
		parser.IsValidSessionID(strings.TrimSuffix(name, ".jsonl"))
}

func factorySessionIDFromPath(root, path string) string {
	if !isFactorySourcePath(root, path) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func factoryTranscriptForCompanion(companion string) (string, bool) {
	name := filepath.Base(companion)
	stem, ok := strings.CutSuffix(name, factorySettingsSuffix)
	if !ok || !parser.IsValidSessionID(stem) {
		return "", false
	}
	return filepath.Join(filepath.Dir(companion), stem+".jsonl"), true
}

func factoryProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.ForceReplaceOnParse = parser.CapabilitySupported
	caps := parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
	// A sidecar rewrite can keep the combined size and land in the same
	// mtime tick, so freshness needs the content hash.
	caps.Sync.FingerprintHashRequiredForFreshness = true
	return caps
}
