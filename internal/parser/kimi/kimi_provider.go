package kimi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Kimi stores each session as a wire.jsonl transcript under a per-workspace
// directory, with nested wires in agents/ and subagents/.
// It is a directory-of-files provider: discovery, watching, change
// classification, and fingerprinting come from JSONLSourceSet. The ParseFile
// option makes that source set a full SourceSet so it rides the generic
// factory; RawSessionIDSourceFiles reconstructs the wire.jsonl path from a
// colon-joined raw ID, which the standard filename-stem lookup cannot match.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	caps := kimiProviderCapabilities()
	caps.Content.SessionName = parser.CapabilitySupported
	return sourceset.NewSourceSetFactory(
		def,
		caps,
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newKimiSourceSet(cfg.Roots) },
	)
}

func newKimiSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentKimi, roots,
		sourceset.WithRecursive(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isKimiSourcePath),
		sourceset.WithProjectHint(kimiProjectHintFromPath),
		sourceset.WithSessionIDFromPath(func(root, path string) string {
			if !isKimiSourcePath(root, path) {
				return ""
			}
			return kimiSessionIDFromPath(path)
		}),
		sourceset.WithRawSessionIDSourceFiles(kimiRawSessionIDSourceFiles),
		sourceset.WithParseFile(kimiParseFile),
		// A rename or generated title rewrites state.json, not wire.jsonl.
		sourceset.WithCompanionFiles(kimiTitleCompanionFiles),
		sourceset.WithCompanionTranscript(kimiTitleCompanionTranscript),
		// Kimi persisted a full-file content hash (file_hash) in the legacy
		// per-agent parse. Without this the provider fingerprint hash is empty
		// and a resync clears the stored file_hash to NULL.
		sourceset.WithContentHashing(),
	)
}

func kimiParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseKimiSession(ctx, path, req.Source.ProjectHint, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	if parts := strings.Split(sess.ID, ":"); len(parts) == 5 && parts[2] == "subagents" {
		sess.ParentSessionID = "kimi:" + parts[1] + ":" + parts[3]
		sess.RelationshipType = parser.RelSubagent
	}
	title, err := kimiSessionTitle(path)
	if err != nil {
		return nil, nil, err
	}
	sess.SessionName = title
	if sess.FirstMessage == "" {
		sess.FirstMessage = parser.Truncate(title, 300)
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	// The fingerprint folds in the title files; store the same size and mtime
	// so an unchanged titled session stays fresh on the next sync.
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	// Kimi sessions with only session-level token aggregates emit a
	// session-level usage event (parseKimiSession sets sess.UsageEvents);
	// carry it through so the cost engine can price the session.
	return []parser.ParseResult{{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: sess.UsageEvents,
	}}, nil, nil
}

// kimiRawSessionIDSourceFiles reconstructs wire.jsonl candidate paths from a
// colon-joined raw ID. A two-part ID maps to <root>/<workspace>/<session>/
// wire.jsonl; a three-part ID adds the agents/ subagent layout
// <root>/<workspace>/<session>/agents/<agent>/wire.jsonl.
func kimiRawSessionIDSourceFiles(roots []string, rawID string) []string {
	parts := strings.Split(rawID, ":")
	if !kimiIDComponentsValid(parts...) {
		return nil
	}
	var candidates []string
	for _, root := range roots {
		if root == "" {
			continue
		}
		switch len(parts) {
		case 2:
			candidates = append(
				candidates,
				filepath.Join(root, parts[0], parts[1], "wire.jsonl"),
			)
		case 3:
			candidates = append(candidates, filepath.Join(
				root, parts[0], parts[2], "agents", parts[1], "wire.jsonl",
			))
		}
	}
	return candidates
}

func isKimiSourcePath(root, path string) bool {
	parts, ok := kimiSourceRelParts(root, path)
	if !ok || len(parts) == 0 || parts[len(parts)-1] != "wire.jsonl" {
		return false
	}
	switch len(parts) {
	case 3:
		return kimiIDComponentsValid(parts[0], parts[1])
	case 5:
		return (parts[2] == "agents" || parts[2] == "subagents") &&
			kimiIDComponentsValid(parts[0], parts[1], parts[3])
	default:
		return false
	}
}

func kimiProjectHintFromPath(root, path string) string {
	parts, ok := kimiSourceRelParts(root, path)
	if !ok || len(parts) == 0 {
		return ""
	}
	return DecodeKimiProjectDir(parts[0])
}

func kimiSourceRelParts(root, path string) ([]string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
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

func kimiProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			Thinking:     parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
			Cwd:          parser.CapabilitySupported,
		},
	}
}

// Kimi CLI keeps a session's title in state.json beside its wire.jsonl.
// Sessions not opened since Kimi moved titles there still carry it in
// metadata.json. The .kimi-code agents layout has no known title file.
var kimiTitleFileNames = []string{"state.json", "metadata.json"}

func kimiTitleCompanionFiles(wirePath string) []string {
	dir := filepath.Dir(wirePath)
	if filepath.Base(filepath.Dir(dir)) == "agents" {
		return nil
	}
	files := make([]string, 0, len(kimiTitleFileNames))
	for _, name := range kimiTitleFileNames {
		files = append(files, filepath.Join(dir, name))
	}
	return files
}

func kimiTitleCompanionTranscript(companionPath string) (string, bool) {
	if !slices.Contains(kimiTitleFileNames, filepath.Base(companionPath)) {
		return "", false
	}
	return filepath.Join(filepath.Dir(companionPath), "wire.jsonl"), true
}

// kimiSessionTitle returns the session title Kimi CLI stores beside
// wirePath: state.json custom_title, which holds both /title renames and
// generated titles, else the legacy metadata.json title. "Untitled" is
// Kimi's placeholder, not a title. Missing files mean no title.
func kimiSessionTitle(wirePath string) (string, error) {
	if kimiTitleCompanionFiles(wirePath) == nil {
		return "", nil
	}
	dir := filepath.Dir(wirePath)
	for _, source := range []struct{ file, field string }{
		{"state.json", "custom_title"},
		{"metadata.json", "title"},
	} {
		data, err := os.ReadFile(filepath.Join(dir, source.file))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading Kimi session title: %w", err)
		}
		title := strings.TrimSpace(gjson.GetBytes(data, source.field).Str)
		if title != "" && title != "Untitled" {
			return title, nil
		}
	}
	return "", nil
}
