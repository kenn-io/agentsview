package remotesync

import (
	"encoding/json/jsontext"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/parser/amp"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/cortex"
	"go.kenn.io/agentsview/internal/parser/gemini"
	"go.kenn.io/agentsview/internal/parser/icodemate"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/openclaw"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/pi"
)

// Patterns are relative to the provider's resolved root. A wildcard matches
// one path component. Adding a provider never grants access to its whole tree.
var sessionPatterns = map[parser.AgentType][]string{
	parser.AgentCopilot: {
		"session-state/*.jsonl", "session-state/*/events.jsonl",
		"session-state/*/workspace.yaml", "session-store.db",
	},
	parser.AgentOpenCodeReview: {"*/*.jsonl"},
	parser.AgentOpenHands:      {"*/base_state.json", "*/TASKS.json", "*/events/*.json"},
	parser.AgentJunie:          {"index.jsonl", "*/events.jsonl"},
	parser.AgentZencoder:       {"*.jsonl"},
	parser.AgentIflow:          {"*/session-*.jsonl"},
	parser.AgentFx: {
		"*/events.jsonl", "*/session.json", "*/usage-v2.json", "*/subagent/owner.json",
		"*/tool-results/*.txt", "v2/*/log.jsonl",
	},
	parser.AgentQwen: {
		"*/chats/*.jsonl", "*/chats/*.meta.json", "*/subagents/*/agent-*.jsonl",
		"*/subagents/*/agent-*.meta.json",
	},
	parser.AgentQwenPaw: {"*/sessions/*.json", "*/sessions/*/*.json"},
	parser.AgentKimi: {
		"*/*/wire.jsonl", "*/*/state.json", "*/*/metadata.json", "*/*/agents/*/wire.jsonl",
		"*/*/subagents/*/wire.jsonl", "*/*/subagents/*/metadata.json",
		"*/*/subagents/*/state.json",
	},
	parser.AgentKimiWork: {"*/conv-*/wire.jsonl", "*/conv-*/agents/*/wire.jsonl"},
	parser.AgentKiro: {
		"data.sqlite3", "*.jsonl", "cli/*.jsonl", "sess_*/messages.jsonl", "sess_*/session.json",
		"*/sess_*/messages.jsonl", "*/sess_*/session.json", "sess_*/sub-executions/*.jsonl",
		"*/sess_*/sub-executions/*.jsonl",
	},
	parser.AgentHermes: {"*.jsonl", "session_*.json"},
	parser.AgentGrok: {
		"*/meta.json", "*/usage.json", "*/session.sqlite", "*/*/summary.json",
		"*/*/signals.json", "*/*/chat_history.jsonl", "*/*/updates.jsonl", "*/*/usage.json",
		"*/*/prompt_context.json", "*/*/compaction_checkpoints/*.json",
		"*/*/subagents/*/meta.json",
	},
	parser.AgentFactory:   {"*/*.jsonl", "*/*.settings.json"},
	parser.AgentWorkBuddy: {"*/*.jsonl", "*/*/subagents/*.jsonl"},
	parser.AgentPositron: {
		"workspaceStorage/*/chatSessions/*.json", "workspaceStorage/*/chatSessions/*.jsonl",
		"workspaceStorage/*/workspace.json",
	},
	parser.AgentGptme: {"*/conversation.jsonl"},
	parser.AgentQoder: {
		"*.jsonl", "*/*.jsonl", "*/*/subagents/agent-*.jsonl",
		"*/*/subagents/agent-*-session.json", "*-session.json", "*/*-session.json",
	},
	parser.AgentShelley: {"shelley.db"},
	parser.AgentVibe: {
		"session_*_*/messages.jsonl", "session_*_*/meta.json",
		"session_*_*/agents/*/messages.jsonl", "session_*_*/agents/*/meta.json",
		"unified/*/CURRENT",
		"unified/*/meta.json", "unified/*/generations/*/manifest.json",
		"unified/*/generations/*/projection-state.json",
		"unified/*/generations/*/runtime-state.json",
	},
	parser.AgentPoolside: {"trajectory-*.ndjson"},
	parser.AgentRovo:     {"*/session_context.json"},
	parser.AgentCodebuff: {"*/chats/*/chat-messages.json", "*/chats/*/run-state.json", "*/chats/*/chat-meta.json"},
}

// Some stores give an arbitrary session ID a .json or .jsonl extension.
// Reserve login and settings names even when they fit such a pattern.
func reservedLoginName(name string) bool {
	stem := strings.ToLower(strings.TrimSuffix(name, path.Ext(name)))
	switch stem {
	case "settings", "apikeys", "api_key", "api_keys", "accesstoken", "refreshtoken", "authcache", "tokencache":
		return true
	}
	for field := range strings.FieldsFuncSeq(stem, func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	}) {
		switch field {
		case "auth", "oauth", "oauth2", "credentials", "credential", "creds", "token", "tokens",
			"login", "config", "secret", "secrets", "apikey", "password", "accounts", "account", "env", "sso":
			return true
		}
	}
	return false
}

// Legacy target sets can list SQLite journals as extra files. Only the
// source-side SQLite reader may consume them, never the archive writer.
func (t TargetSet) exportExtraFiles() []string {
	return slices.DeleteFunc(t.AllExtraFiles(), func(file string) bool {
		name := filepath.Base(file)
		return reservedLoginName(name) || strings.HasSuffix(name, "-wal") ||
			strings.HasSuffix(name, "-journal") || strings.HasSuffix(name, "-shm")
	})
}

// sessionEntry is shared by manifest, full tar and delta authorization.
// rel is already confined to root, with slash separators on every platform.
func sessionEntry(agent parser.AgentType, root, rel string, dir bool) bool {
	if rel == "" || rel == "." {
		return dir || agent == parser.AgentAider && filepath.Base(root) == aider.AiderHistoryFileName() ||
			agent == parser.AgentHermes && filepath.Base(root) == "state.db"
	}
	parts := strings.Split(rel, "/")
	n := len(parts)
	name := parts[n-1]
	if !dir && reservedLoginName(name) {
		return false
	}
	for _, pattern := range sessionPatterns[agent] {
		if matchesSessionPattern(pattern, parts, dir) {
			return true
		}
	}
	switch agent {
	case parser.AgentGemini:
		return gemini.GeminiSessionEntry(parts, dir)
	case parser.AgentAntigravity, parser.AgentAntigravityCLI:
		return antigravitySessionEntry(agent, parts, dir)
	case parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate:
		return openCodeSessionEntry(agent, root, parts, dir)
	case parser.AgentOpenClaw, parser.AgentQClaw:
		return clawSessionEntry(agent, parts, dir)
	case parser.AgentClaude, parser.AgentOpenClaude:
		return claudeSessionEntry(parts, dir)
	case parser.AgentCowork:
		if dir || strings.HasPrefix(name, "local_") && strings.HasSuffix(name, ".json") {
			return true
		}
		for i, part := range parts {
			if part == ".claude" && i+2 < n && parts[i+1] == "projects" {
				return claudeSessionEntry(parts[i+2:], false)
			}
		}
		return false
	case parser.AgentCodeBuddy:
		if filepath.Base(root) == "projects" {
			return claudeSessionEntry(parts, dir)
		}
		if parts[0] == "projects" {
			return n == 1 && dir || n > 1 && claudeSessionEntry(parts[1:], dir)
		}
		if parts[0] != "history" {
			return rel == "codebuddy.db"
		}
		if dir {
			return n < 4 || n == 4 && name == "messages"
		}
		// The workspace index supplies titles, creation times and model hints
		// for the session indexes one level below it.
		return (n == 3 || n == 4) && name == "index.json" ||
			n == 5 && parts[3] == "messages" && strings.HasSuffix(name, ".json")
	case parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter:
		return dir || parser.IsCodexSessionFilename(name) ||
			(name == parser.CodexRunMetadataFilename || name == parser.CodexSessionIndexFilename) &&
				n >= 2 && strings.HasPrefix(parts[n-2], ".codex-run-v1-")
	case parser.AgentVSCopilot:
		return dir || strings.HasSuffix(name, "_VSGitHubCopilot_traces.jsonl") ||
			parser.IsVisualStudioCopilotVS2026SessionPath(filepath.Join(root, rel))
	case parser.AgentAmp:
		return !dir && n == 1 && amp.IsAmpThreadFileName(name)
	case parser.AgentCortex:
		meta := name
		if stem, ok := strings.CutSuffix(name, ".history.jsonl"); ok {
			meta = stem + ".json"
		}
		return !dir && n == 1 && cortex.IsCortexSessionFile(meta) &&
			hasSessionField(filepath.Join(root, meta), "session_id", '"')
	case parser.AgentDeepSeekTUI:
		id, ok := strings.CutSuffix(name, ".json")
		return !dir && n == 1 && ok && id != "latest" && id != "offline_queue" && parser.IsValidSessionID(id) &&
			hasSessionField(filepath.Join(root, name), "messages", '[')
	case parser.AgentDeepSeekHarness:
		if parts[0] != "_no-cwd" && (!strings.HasPrefix(parts[0], "--") || !strings.HasSuffix(parts[0], "--")) {
			return false
		}
		stem, ok := strings.CutSuffix(strings.TrimSuffix(name, ".zstd"), ".jsonl")
		return dir && n < 3 || !dir && n == 3 && ok && (stem == "session" || strings.HasPrefix(stem, "session.v") && parser.IsDigits(stem[9:]))
	case parser.AgentOpenHands:
		return openHandsSessionEntry(parts, dir)
	case parser.AgentPi, parser.AgentStepCode, parser.AgentOMO, parser.AgentDirectAPI, parser.AgentOMP, parser.AgentPrimeAgent:
		if agent == parser.AgentPrimeAgent {
			if dir {
				if filepath.Base(root) == "session-artifacts" {
					return n <= 2
				}
				return parts[0] == "session-artifacts" && n <= 3
			}
			file := filepath.Join(root, rel)
			if !strings.HasSuffix(name, ".jsonl") || !regularRemoteSyncFile(file) || !pi.IsPiSessionFile(file) {
				return false
			}
			if filepath.Base(root) == "session-artifacts" {
				return n == 3
			}
			return n == 1 || (n == 4 && parts[0] == "session-artifacts")
		}
		if agent == parser.AgentOMP && n == 1 && !dir {
			return false
		}
		if agent != parser.AgentOMP && slices.Contains(parts, "subagent-artifacts") {
			return false
		}
		if dir {
			return true
		}
		// OMO delegated task metadata (<stateDir>/tasks/<taskId>.json) supplies
		// parent_session_id and name for children/<taskId>/sessions/<taskId>/*.jsonl.
		if agent == parser.AgentOMO && strings.HasSuffix(name, ".json") &&
			n >= 3 && parts[n-2] == "tasks" && parts[n-3] == "senpi-task" {
			return regularRemoteSyncFile(filepath.Join(root, rel))
		}
		file := filepath.Join(root, rel)
		return strings.HasSuffix(name, ".jsonl") && regularRemoteSyncFile(file) && pi.IsPiSessionFile(file)
	case parser.AgentCommandCode, parser.AgentTau:
		if dir || n != 2 {
			return dir && n == 1
		}
		if agent == parser.AgentTau {
			return name != "index.jsonl" && strings.HasSuffix(name, ".jsonl")
		}
		return strings.HasSuffix(name, ".meta.json") || strings.HasSuffix(name, ".jsonl") &&
			!strings.HasSuffix(name, ".checkpoints.jsonl") && !strings.HasSuffix(name, ".prompts.jsonl")
	case parser.AgentKiroIDE:
		return kiro.IDESessionEntry(parts, dir)
	case parser.AgentKiro:
		if !dir && (n == 1 || n == 2 && parts[0] == "cli") && strings.HasSuffix(name, ".json") {
			return regularRemoteSyncFile(filepath.Join(root, rel+"l"))
		}
	case parser.AgentFx:
		if dir && n == 3 && parts[0] == "v2" && name == "blobs" {
			return true
		}
		if n == 4 && parts[0] == "v2" && parts[2] == "blobs" {
			return !dir && parser.VibeUnifiedSHA256.MatchString(name)
		}
	case parser.AgentPositAssistant:
		if dir || n == 2 && name == "workspace.json" {
			return true
		}
		for i := 2; i < n-1; i += 2 {
			if parts[i] != "subagents" {
				return false
			}
		}
		return n >= 3 && n%2 == 1 && slices.Contains([]string{"conversation.json", "lm-messages.jsonl", "ui-messages.jsonl", "usage-events.jsonl"}, name)
	case parser.AgentReasonix:
		if dir {
			return slices.Contains([]string{"projects", "sessions", "archive"}, parts[0]) && n < 5
		}
		if n >= 4 && parts[0] == "projects" && parts[2] == "sessions" {
			parts = parts[2:]
		}
		if len(parts) == 3 && parts[0] == "sessions" && parts[1] == "subagents" &&
			strings.HasSuffix(name, ".meta.json") {
			return true
		}
		return (len(parts) == 2 || len(parts) == 3) && (parts[0] == "sessions" || parts[0] == "archive") &&
			strings.HasSuffix(strings.TrimSuffix(name, ".meta"), ".jsonl")
	case parser.AgentVibe:
		if dir && n == 3 && parts[0] == "unified" && (name == "chunks" || name == "journal") {
			return true
		}
		if n == 4 && parts[0] == "unified" {
			if parts[2] == "chunks" {
				return !dir && strings.HasSuffix(name, ".json") && parser.VibeUnifiedSHA256.MatchString(strings.TrimSuffix(name, ".json"))
			}
			if parts[2] == "journal" {
				return !dir && len(name) == 22 && strings.HasSuffix(name, ".jsonl") && parser.IsDigits(name[:16])
			}
		}
	case parser.AgentMuse:
		return dir || n >= 5 && name == "session.jsonl" && parser.IsDigits(parts[0]) && parser.IsDigits(parts[1]) && parser.IsDigits(parts[2])
	default:
		return false
	}
	return false
}

// Flat stores that accept any ID followed by .json share a filename shape
// with settings and caches. Look for the parser's session field without
// loading the transcript into memory or opening links and special files.
func hasSessionField(file, field string, kind jsontext.Kind) bool {
	if !regularRemoteSyncFile(file) {
		return false
	}
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	decoder := jsontext.NewDecoder(f)
	if start, err := decoder.ReadToken(); err != nil || start.Kind() != '{' {
		return false
	}
	for decoder.PeekKind() == '"' {
		key, err := decoder.ReadToken()
		if err != nil {
			return false
		}
		if key.String() == field {
			return decoder.PeekKind() == kind
		}
		if decoder.SkipValue() != nil {
			return false
		}
	}
	return false
}

// For directories match only prefixes that could lead to a session file.
func matchesSessionPattern(pattern string, parts []string, dir bool) bool {
	for _, part := range parts {
		component, rest, _ := strings.Cut(pattern, "/")
		if matched, _ := path.Match(component, part); !matched {
			return false
		}
		pattern = rest
	}
	return dir == (pattern != "")
}

func antigravitySessionEntry(agent parser.AgentType, parts []string, dir bool) bool {
	n := len(parts)
	name := parts[n-1]
	if !antigravity.AntigravitySessionEntry(agent, parts[0], dir || n > 1) {
		return false
	}
	if dir {
		return n == 1 || parts[0] == "brain" && (n == 2 || n == 3 && name == ".system_generated" ||
			n == 4 && parts[2] == ".system_generated" && name == "logs")
	}
	switch parts[0] {
	case "conversations", "implicit":
		return n == 2 && (strings.HasSuffix(name, ".pb") || strings.HasSuffix(name, ".trajectory.json") ||
			parts[0] == "conversations" && strings.HasSuffix(name, ".db"))
	case "annotations":
		return n == 2 && strings.HasSuffix(name, ".pbtxt")
	case "brain":
		return n == 3 && (strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".md.metadata.json")) ||
			n == 5 && parts[2] == ".system_generated" && parts[3] == "logs" && name == "transcript.jsonl"
	default:
		return n == 2 && parts[0] == "cache" && name == "last_conversations.json" ||
			n == 1 && (name == "history.jsonl" || name == parser.AntigravitySummariesDBName)
	}
}

func openCodeSessionEntry(agent parser.AgentType, root string, parts []string, dir bool) bool {
	n := len(parts)
	name := parts[n-1]
	if agent == parser.AgentIcodemate && icodemate.IcodemateCLIRoot(root) {
		return claudeSessionEntry(parts, dir)
	}
	if parts[0] != "storage" {
		return n == 1 && !dir && opencode.OpenCodeFormatDatabaseEntry(agent, name)
	}
	if n == 1 {
		return dir
	}
	sessionDir := "session"
	if agent == parser.AgentMiMoCode || agent == parser.AgentIcodemate {
		sessionDir = "session_diff"
	}
	switch parts[1] {
	case "project":
		return dir && n == 2 || !dir && n == 3 && strings.HasSuffix(name, ".json")
	case sessionDir, "message", "part":
		return dir && n < 4 || !dir && n == 4 && strings.HasSuffix(name, ".json")
	default:
		return false
	}
}

func openHandsSessionEntry(parts []string, dir bool) bool {
	n := len(parts)
	if n == 0 {
		return false
	}
	// Walk any number of <conv>/subagents/<child> hops.
	i := 0
	for i < n {
		if !parser.IsValidSessionID(parts[i]) {
			return false
		}
		if i+1 == n {
			return dir
		}
		switch parts[i+1] {
		case "subagents":
			if i+2 == n {
				return dir
			}
			i += 2
		case "base_state.json", "TASKS.json":
			return !dir && i+2 == n
		case "events":
			if i+2 == n {
				return dir
			}
			return !dir && i+3 == n && strings.HasSuffix(parts[i+2], ".json")
		default:
			return false
		}
	}
	return false
}

func claudeSessionEntry(parts []string, dir bool) bool {
	n := len(parts)
	name := parts[n-1]
	if n <= 2 {
		return dir || strings.HasSuffix(name, ".jsonl")
	}
	tail := parts[2:]
	if tail[0] != "tool-results" && tail[0] != "subagents" {
		return false
	}
	// A session or a nested agent can own a tree of saved tool outputs.
	if i := slices.Index(tail, "tool-results"); i >= 0 {
		if i > 0 && !strings.HasPrefix(tail[i-1], "agent-") {
			return false
		}
		return (dir || strings.HasSuffix(name, ".txt")) && !slices.ContainsFunc(tail[i+1:], reservedLoginName)
	}
	return dir || strings.HasPrefix(name, "agent-") &&
		(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".meta.json"))
}

// clawSessionEntry reports whether an entry below the agents folder of OpenClaw or
// QClaw holds sessions: a transcript in <agent>/sessions/ or, for OpenClaw, the
// session database in <agent>/agent/.
func clawSessionEntry(agent parser.AgentType, parts []string, dir bool) bool {
	if len(parts) > 3 || !parser.IsValidSessionID(parts[0]) {
		return false
	}
	if len(parts) < 3 {
		return dir && (len(parts) == 1 || parts[1] == "sessions" || parts[1] == "agent" && agent == parser.AgentOpenClaw)
	}
	if dir {
		return false
	}
	name := parts[2]
	switch {
	case parts[1] == "sessions" && agent == parser.AgentQClaw:
		return openclaw.IsQClawSessionFile(name) && parser.IsValidSessionID(openclaw.QClawSessionID(name))
	case parts[1] == "sessions":
		return openclaw.IsOpenClawSessionFile(name) && parser.IsValidSessionID(openclaw.OpenClawSessionID(name))
	default:
		return parts[1] == "agent" && agent == parser.AgentOpenClaw && name == openclaw.OpenClawSQLiteDBName
	}
}
