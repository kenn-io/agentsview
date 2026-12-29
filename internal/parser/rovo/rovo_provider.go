package rovo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory reads Rovo CLI sessions.
//
// Rovo CLI stores each session as <root>/<id>/session_context.json; the
// subagents/ and session_end_transcripts/ folders below it are not sessions.
// Every parse replaces the stored messages because Rovo rewrites the whole
// document, including when it prunes the history.
//
// The default roots are ~/.rovo/sessions (Rovo CLI) and ~/.rovodev/sessions
// (the Rovo Dev CLI it replaces). Rovo CLI copies Rovo Dev sessions into its
// own root under the same id, so a session found in an earlier configured
// root hides the same id in later roots.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		rovoProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newRovoSourceSet(cfg.Roots) },
	)
}

func newRovoSourceSet(roots []string) sourceset.DirectoryJSONLSourceSet {
	cleaned := sourceset.CleanJSONLRoots(roots)
	return sourceset.NewDirectoryJSONLSourceSet(parser.AgentRovo, roots,
		sourceset.WithExtensions(".json"),
		sourceset.WithIncludePath(func(root, path string) bool {
			return rovoSessionIDFromPath(root, path) != "" &&
				!rovoSessionInEarlierRoot(cleaned, root, path)
		}),
		sourceset.WithProjectHint(func(root, path string) string { return "" }),
		sourceset.WithSessionIDFromPath(rovoSessionIDFromPath),
		sourceset.WithParseFile(rovoParseFile),
		sourceset.WithForceReplace(),
	)
}

// rovoSessionInEarlierRoot reports whether a root configured before root
// holds the same session id. A copy that cannot be checked counts as present:
// importing the later one could replace newer messages. It stats one file per
// earlier root, so watcher events stay bounded by the changed path.
func rovoSessionInEarlierRoot(roots []string, root, path string) bool {
	id := filepath.Base(filepath.Dir(path))
	for _, earlier := range roots {
		if parser.SamePath(earlier, root) {
			return false
		}
		if _, err := os.Lstat(filepath.Join(earlier, id, rovoSessionFile)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func rovoParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	session, messages, err := parseRovoSession(ctx, path, req.Machine)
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

func rovoProviderCapabilities() parser.Capabilities {
	caps := parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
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
	return sourceset.WithPollMetadataScan(caps)
}
