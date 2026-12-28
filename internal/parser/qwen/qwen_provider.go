package qwen

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Qwen stores each chat as a JSONL transcript under a per-project
// directory. It is a directory-of-files provider: discovery, watching,
// change classification, lookup, and fingerprinting come from
// JSONLSourceSet, and the ParseFile option makes that source set a full
// SourceSet so it rides the generic factory.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		qwenProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet { return newQwenSourceSet(cfg.Roots) },
	)
}

func newQwenSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentQwen, roots,
		sourceset.WithRecursive(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithIncludePath(isQwenSourcePath),
		sourceset.WithProjectHint(qwenProjectHintFromPath),
		sourceset.WithSessionIDFromPath(qwenSessionIDFromPath),
		sourceset.WithStoredPathFallbackRoot(qwenStoredPathRoot),
		sourceset.WithParseFile(qwenParseFile),
		sourceset.WithCompanionFiles(qwenCompanions),
		sourceset.WithCompanionTranscript(qwenCompanionTranscript),
		// Qwen persisted a full-file content hash (file_hash) in the legacy
		// processQwen path. Without this the provider fingerprint hash is empty
		// and a resync clears the stored file_hash to NULL.
		sourceset.WithContentHashing(),
	)
}

// qwenStoredPathRoot recovers the original root after QWEN_PROJECTS_DIR
// changes. Subagent transcripts sit one level deeper than main chats.
func qwenStoredPathRoot(storedPath string) (string, bool) {
	path := filepath.Clean(storedPath)
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return "", false
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	for _, candidate := range []string{root, filepath.Dir(root)} {
		if candidate != "." && isQwenSourcePath(candidate, path) {
			return candidate, true
		}
	}
	return "", false
}

var qwenUnsafeFilenameChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func qwenParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseQwenSession(ctx, path, req.Source.ProjectHint, req.Machine)
	if err != nil || sess == nil {
		return nil, nil, err
	}
	src, _ := req.Source.Opaque.(sourceset.JSONLSource)
	if files := qwenCompanions(path); len(files) > 0 && isQwenChild(src.Root, path) {
		sess.ID = "qwen:" + qwenChildID(path)
		sess.ParentSessionID = "qwen:" + filepath.Base(filepath.Dir(path))
		sess.RelationshipType = parser.RelSubagent
		data, err := os.ReadFile(files[0])
		if err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
		if parent := gjson.GetBytes(data, "parentAgentId").Str; parent != "" {
			sess.ParentSessionID += ":subagent:agent-" + qwenUnsafeFilenameChar.ReplaceAllString(parent, "_")
		}
		model := parser.FirstNonEmptyJSONLString(gjson.GetBytes(data, "model").Str, gjson.GetBytes(data, "persistedCliFlags.model").Str)
		applyQwenModelFallback(msgs, sess.UsageEvents, model)
		if req.Fingerprint.Size > 0 {
			sess.File.Size = req.Fingerprint.Size
		}
		if req.Fingerprint.MTimeNS > 0 {
			sess.File.Mtime = req.Fingerprint.MTimeNS
		}
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{{Session: *sess, Messages: msgs, UsageEvents: sess.UsageEvents}}, nil, nil
}

// applyQwenModelFallback fills models the transcript left empty.
func applyQwenModelFallback(msgs []parser.ParsedMessage, events []parser.ParsedUsageEvent, model string) {
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant && msgs[i].Model == "" {
			msgs[i].Model = model
		}
	}
	for i := range events {
		if events[i].Model == "" {
			events[i].Model = model
		}
	}
}

func isQwenSourcePath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 4 && parts[0] != ".." && parts[1] == "subagents" {
		return parser.IsValidSessionID(parts[2]) && isQwenAgentFile(parts[3])
	}
	return len(parts) == 3 &&
		parts[0] != "" && parts[0] != "." && parts[0] != ".." &&
		parts[1] == "chats" &&
		parts[2] != "" && parts[2] != "." && parts[2] != ".." &&
		strings.HasSuffix(parts[2], ".jsonl")
}

func qwenProjectHintFromPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 && len(parts) != 4 {
		return ""
	}
	return parser.GetProjectName(parts[0])
}

func qwenSessionIDFromPath(root, path string) string {
	if !isQwenSourcePath(root, path) || isQwenChild(root, path) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func qwenChildID(path string) string {
	return filepath.Base(filepath.Dir(path)) + ":subagent:" + strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func isQwenAgentFile(name string) bool {
	stem, ok := strings.CutSuffix(name, ".jsonl")
	return ok && isQwenAgentID(stem)
}

func isQwenAgentID(stem string) bool {
	id, ok := strings.CutPrefix(stem, "agent-")
	return ok && parser.IsValidSessionID(id)
}

func isQwenChild(root, path string) bool {
	dir := filepath.Dir(filepath.Dir(path))
	return (root == "" || filepath.Dir(filepath.Dir(dir)) == filepath.Clean(root)) && filepath.Base(dir) == "subagents" && isQwenAgentFile(filepath.Base(path))
}

func qwenCompanions(path string) []string {
	if !isQwenChild("", path) {
		return nil
	}
	return []string{strings.TrimSuffix(path, ".jsonl") + ".meta.json"}
}

func qwenCompanionTranscript(path string) (string, bool) {
	stem, ok := strings.CutSuffix(path, ".meta.json")
	path = stem + ".jsonl"
	return path, ok && isQwenChild("", path)
}

func qwenProviderCapabilities() parser.Capabilities {
	return sourceset.WithPollMetadataScan(parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	})
}
