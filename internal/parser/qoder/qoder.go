package qoder

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
)

const qoderIDPrefix = "qoder:"

type qoderSessionMeta struct {
	Title           string                `json:"title"`
	ParentSessionID jsonutil.StrictString `json:"parent_session_id"`
	ForkFrom        jsonutil.StrictString `json:"fork_from"`
	WorkingDir      string                `json:"working_dir"`
}

func DiscoverQoderSessions(projectsDir string) []parser.DiscoveredFile {
	if projectsDir == "" {
		return nil
	}
	projects, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil
	}

	var files []parser.DiscoveredFile

	// SharedClientCache layout: files live directly under projectsDir with
	// no per-project subdirectory. Discover those flat files first and treat
	// the root itself as a single virtual project.
	files = append(files, qoderCollectFlatProject(projectsDir, projects)...)

	for _, projectEntry := range projects {
		if !parser.IsDirOrSymlink(projectEntry, projectsDir) {
			continue
		}
		projectDir := filepath.Join(projectsDir, projectEntry.Name())
		project := DecodeQoderProjectDir(projectEntry.Name())
		entries, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() && strings.HasSuffix(name, ".jsonl") {
				stem := strings.TrimSuffix(name, ".jsonl")
				if strings.HasPrefix(stem, "agent-") ||
					!IsValidQoderSessionID(stem) {
					continue
				}
				files = append(files, parser.DiscoveredFile{
					Path:    filepath.Join(projectDir, name),
					Project: project,
					Agent:   parser.AgentQoder,
				})
				continue
			}
			if !parser.IsDirOrSymlink(entry, projectDir) || !IsValidQoderSessionID(name) {
				continue
			}
			subagentsDir := filepath.Join(projectDir, name, "subagents")
			subagents, err := os.ReadDir(subagentsDir)
			if err != nil {
				continue
			}
			for _, sub := range subagents {
				if sub.IsDir() || !strings.HasSuffix(sub.Name(), ".jsonl") {
					continue
				}
				stem := strings.TrimSuffix(sub.Name(), ".jsonl")
				if !strings.HasPrefix(stem, "agent-") ||
					!IsValidQoderSessionID(stem) {
					continue
				}
				files = append(files, parser.DiscoveredFile{
					Path:    filepath.Join(subagentsDir, sub.Name()),
					Project: project,
					Agent:   parser.AgentQoder,
				})
			}
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

// qoderCollectFlatProject treats the root directory itself as a single
// virtual project and discovers session .jsonl files written directly
// under it (the SharedClientCache layout). Files in subdirectories are
// left to the per-project loop in DiscoverQoderSessions. The project
// hint is the basename of the root's parent ("cli") when available,
// otherwise "SharedClientCache".
func qoderCollectFlatProject(
	root string, entries []os.DirEntry,
) []parser.DiscoveredFile {
	var files []parser.DiscoveredFile
	var value bool
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), ".jsonl")
		if strings.HasPrefix(stem, "agent-") ||
			!IsValidQoderSessionID(stem) {
			continue
		}
		files = append(files, parser.DiscoveredFile{
			Path:    filepath.Join(root, entry.Name()),
			Project: qoderFlatProjectHint(root),
			Agent:   parser.AgentQoder,
		})
		value = true
	}
	if !value {
		return nil
	}
	return files
}

// qoderFlatProjectHint picks a stable project label for files discovered
// directly under a SharedClientCache projects root. Prefers the parent
// dir's basename (typically "cli") and falls back to "SharedClientCache"
// when the root has no parent (e.g. user-supplied QODER_PROJECTS_DIR).
func qoderFlatProjectHint(root string) string {
	root = filepath.Clean(root)
	parentDir := filepath.Dir(root)
	if parentDir == root || parentDir == "." {
		return "SharedClientCache"
	}
	return filepath.Base(parentDir)
}

func FindQoderSourceFile(projectsDir, rawID string) string {
	if projectsDir == "" {
		return ""
	}
	rawID = strings.TrimPrefix(rawID, qoderIDPrefix)
	sessionID, subagentID, hasSubagent := strings.Cut(rawID, ":subagent:")
	if !IsValidQoderSessionID(sessionID) {
		return ""
	}
	if hasSubagent &&
		(!strings.HasPrefix(subagentID, "agent-") || !IsValidQoderSessionID(subagentID)) {
		return ""
	}

	projects, err := os.ReadDir(projectsDir)
	if err != nil {
		return ""
	}
	// SharedClientCache flat layout: files live directly under projectsDir.
	// Check the root itself before descending into per-project subdirs.
	if !hasSubagent {
		candidate := filepath.Join(projectsDir, sessionID+".jsonl")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	for _, projectEntry := range projects {
		if !parser.IsDirOrSymlink(projectEntry, projectsDir) {
			continue
		}
		projectDir := filepath.Join(projectsDir, projectEntry.Name())
		candidate := filepath.Join(projectDir, sessionID+".jsonl")
		if hasSubagent {
			candidate = filepath.Join(projectDir, sessionID, "subagents", subagentID+".jsonl")
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func ParseQoderSession(path, project, machine string) ([]parser.ParseResult, error) {
	results, _, err := ParseQoderSessionWithExclusions(
		context.Background(), path, project, machine,
	)
	return results, err
}

func ParseQoderSessionWithExclusions(
	ctx context.Context, path, project, machine string,
) ([]parser.ParseResult, []string, error) {
	results, excluded, err := claude.ClaudeParseWithExclusions(
		ctx, path, project, machine,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("qoder parse %s: %w", path, err)
	}

	meta, err := readQoderSessionMeta(path)
	if err != nil {
		return nil, nil, err
	}
	parentID, subagentID, isSubagent := qoderPathIDs(path, project)
	fileStem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	for i := range results {
		retagQoderResult(&results[i], fileStem, parentID, subagentID, isSubagent)
		if err := countQoderCacheOnce(&results[i]); err != nil {
			return nil, nil, fmt.Errorf("qoder usage %s: %w", path, err)
		}
		if !isSubagent {
			applyQoderMeta(&results[i].Session, meta)
		}
		results[i].Session.SessionNamePresent = true
	}
	if !isSubagent {
		// After the sidecar pass, so a rename in the application database
		// outranks the title captured when the sidecar was exported.
		applyQoderTitles(ctx, results, path, fileStem)
	}
	for i := range excluded {
		excluded[i] = qoderExcludedID(
			excluded[i], fileStem, parentID, subagentID, isSubagent,
		)
	}
	parser.InferRelationshipTypes(results)
	return results, excluded, nil
}

// countQoderCacheOnce takes the cached tokens out of input_tokens. Qoder counts
// the whole prompt there, unlike Claude Code. Only Qoder's own records have
// context_usage_ratio; imported Claude Code records keep Claude's meaning.
func countQoderCacheOnce(result *parser.ParseResult) error {
	changed := false
	for i := range result.Messages {
		m := &result.Messages[i]
		usage := gjson.ParseBytes(m.TokenUsage)
		reads := int(usage.Get("cache_read_input_tokens").Int())
		writes := int(usage.Get("cache_creation_input_tokens").Int())
		prompt := int(usage.Get("input_tokens").Int())
		if !usage.Get("context_usage_ratio").Exists() || reads+writes == 0 || prompt < reads+writes {
			continue
		}
		fields := make(map[string]jsontext.Value)
		if err := jsonutil.Unmarshal(m.TokenUsage, &fields); err != nil {
			return err
		}
		fields["input_tokens"] = jsontext.Value(strconv.Itoa(prompt - reads - writes))
		raw, err := jsonutil.Marshal(fields, json.Deterministic(true))
		if err != nil {
			return err
		}
		m.TokenUsage, m.ContextTokens = raw, prompt
		changed = true
	}
	if !changed {
		return nil
	}
	result.Session.PeakContextTokens = 0
	for _, m := range result.Messages {
		if m.HasContextTokens {
			result.Session.PeakContextTokens = max(result.Session.PeakContextTokens, m.ContextTokens)
		}
	}
	return nil
}

func DecodeQoderProjectDir(encoded string) string {
	if !strings.HasPrefix(encoded, "-") {
		return parser.NormalizeName(encoded)
	}
	parts := strings.Split(encoded, "-")
	for i := range len(parts) - 1 {
		if isQoderProjectParentDir(parts[i]) {
			project := strings.Join(parts[i+1:], "-")
			if project != "" {
				return parser.NormalizeName(project)
			}
		}
	}
	for _, v := range slices.Backward(parts) {
		if v != "" {
			return parser.NormalizeName(v)
		}
	}
	return parser.NormalizeName(encoded)
}

func isQoderProjectParentDir(part string) bool {
	switch strings.ToLower(part) {
	case "code", "coding", "dev", "development", "projects", "repos", "src", "work", "workspace":
		return true
	default:
		return false
	}
}

func retagQoderResult(
	result *parser.ParseResult,
	fileStem, parentID, subagentID string,
	isSubagent bool,
) {
	rawID := strings.TrimPrefix(result.Session.ID, qoderIDPrefix)
	if isSubagent {
		suffix := strings.TrimPrefix(rawID, fileStem)
		result.Session.ID = qoderSubagentID(parentID, subagentID+suffix)
		result.Session.ParentSessionID = qoderPrefixID(parentID)
		result.Session.RelationshipType = parser.RelSubagent
	} else {
		result.Session.ID = qoderPrefixID(rawID)
		result.Session.ParentSessionID = qoderPrefixMaybe(result.Session.ParentSessionID)
	}
	result.Session.Agent = parser.AgentQoder
	result.Session.AgentLabel = ""
	result.Session.Entrypoint = ""
	result.Session.SessionKind = ""
	toolCallParentID := result.Session.ID
	if !isSubagent {
		toolCallParentID = qoderPrefixID(fileStem)
	}
	retagQoderToolCalls(result.Messages, toolCallParentID)
}

func retagQoderToolCalls(messages []parser.ParsedMessage, sessionID string) {
	for i := range messages {
		for j := range messages[i].ToolCalls {
			subagentID := messages[i].ToolCalls[j].SubagentSessionID
			if strings.HasPrefix(subagentID, "agent-") {
				messages[i].ToolCalls[j].SubagentSessionID = sessionID + ":subagent:" + subagentID
			}
		}
	}
}

func applyQoderMeta(sess *parser.ParsedSession, meta qoderSessionMeta) {
	if meta.Title != "" {
		sess.SessionName = meta.Title
	}
	if sess.Cwd == "" && meta.WorkingDir != "" {
		sess.Cwd = meta.WorkingDir
	}
	if meta.ForkFrom != "" && !hasParserDiscoveredForkParent(sess) {
		sess.ParentSessionID = qoderPrefixID(string(meta.ForkFrom))
		sess.RelationshipType = parser.RelFork
	} else if sess.ParentSessionID == "" && meta.ParentSessionID != "" {
		sess.ParentSessionID = qoderPrefixID(string(meta.ParentSessionID))
	}
}

func hasParserDiscoveredForkParent(sess *parser.ParsedSession) bool {
	return sess.RelationshipType == parser.RelFork && sess.ParentSessionID != ""
}

func readQoderSessionMeta(path string) (qoderSessionMeta, error) {
	metaPath := strings.TrimSuffix(path, ".jsonl") + "-session.json"
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return qoderSessionMeta{}, nil //nolint:nilerr // optional sidecar metadata
	}
	var meta qoderSessionMeta
	if err := jsonutil.Unmarshal(data, &meta); err != nil {
		if errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return qoderSessionMeta{}, fmt.Errorf("qoder session metadata %s: %w", metaPath, err)
		}
		return qoderSessionMeta{}, nil
	}
	return meta, nil
}

func qoderPathIDs(path, _ string) (parentID, subagentID string, isSubagent bool) {
	if filepath.Base(filepath.Dir(path)) != "subagents" {
		return "", "", false
	}
	parent := filepath.Base(filepath.Dir(filepath.Dir(path)))
	if !IsValidQoderSessionID(parent) {
		return "", "", false
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if !strings.HasPrefix(stem, "agent-") || !IsValidQoderSessionID(stem) {
		return "", "", false
	}
	return parent, stem, true
}

func qoderPrefixID(id string) string {
	id = strings.TrimPrefix(id, qoderIDPrefix)
	return qoderIDPrefix + id
}

func qoderPrefixMaybe(id string) string {
	if id == "" {
		return ""
	}
	return qoderPrefixID(id)
}

func qoderSubagentID(parentID, subagentID string) string {
	return qoderPrefixID(parentID) + ":subagent:" + subagentID
}

func qoderExcludedID(
	id, fileStem, parentID, subagentID string,
	isSubagent bool,
) string {
	rawID := strings.TrimPrefix(id, qoderIDPrefix)
	if isSubagent {
		suffix := strings.TrimPrefix(rawID, fileStem)
		return qoderSubagentID(parentID, subagentID+suffix)
	}
	return qoderPrefixID(rawID)
}

// IsValidQoderSessionID reports whether id is a valid Qoder session
// identifier. Qoder session IDs use the same alphanumeric/dash/underscore
// charset as other agents, but the SharedClientCache layout (see
// qoder_paths.go) appends dotted suffixes such as
// "task-<uuid>.session.execution", so periods are also accepted here.
func IsValidQoderSessionID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if !parser.IsAlphanum(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}
