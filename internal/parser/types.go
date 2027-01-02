package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// AgentType identifies the AI agent that produced a session.
type AgentType string

const (
	AgentClaude         AgentType = "claude"
	AgentOpenClaude     AgentType = "openclaude"
	AgentCowork         AgentType = "cowork"
	AgentCodex          AgentType = "codex"
	AgentTraeX          AgentType = "traex"
	AgentAugureCode     AgentType = "augure-code"
	AgentInterpreter    AgentType = "open-interpreter"
	AgentCopilot        AgentType = "copilot"
	AgentGemini         AgentType = "gemini"
	AgentGeminiApps     AgentType = "gemini-apps"
	AgentGrokWeb        AgentType = "grok-web"
	AgentMiMoCode       AgentType = "mimocode"
	AgentOpenCode       AgentType = "opencode"
	AgentOpenCodeReview AgentType = "opencodereview"
	AgentKilo           AgentType = "kilo"
	AgentKiloLegacy     AgentType = "kilo-legacy"
	AgentOpenHands      AgentType = "openhands"
	AgentCursor         AgentType = "cursor"
	AgentCursorIDE      AgentType = "cursor-ide"
	AgentIflow          AgentType = "iflow"
	AgentJunie          AgentType = "junie"
	AgentAmp            AgentType = "amp"
	AgentZencoder       AgentType = "zencoder"
	AgentVSCodeCopilot  AgentType = "vscode-copilot"
	AgentWindsurf       AgentType = "windsurf"
	AgentTrae           AgentType = "trae"
	AgentVSCopilot      AgentType = "visualstudio-copilot"
	AgentPi             AgentType = "pi"
	AgentTau            AgentType = "tau"
	AgentPiRoam         AgentType = "pi-roam"
	AgentFx             AgentType = "fx"
	AgentPrimeAgent     AgentType = "prime-agent"
	AgentOMP            AgentType = "omp"
	AgentOMO            AgentType = "omo"
	AgentStepCode       AgentType = "stepcode"
	AgentDirectAPI      AgentType = "direct-api"
	AgentQwen           AgentType = "qwen"
	AgentCommandCode    AgentType = "commandcode"
	AgentDeepSeekTUI    AgentType = "deepseek-tui"
	AgentOpenClaw       AgentType = "openclaw"
	AgentQClaw          AgentType = "qclaw"
	AgentKimi           AgentType = "kimi"
	AgentKimiWork       AgentType = "kimi-work"
	AgentClaudeAI       AgentType = "claude-ai"
	AgentChatGPT        AgentType = "chatgpt"
	AgentKiro           AgentType = "kiro"
	AgentKiroIDE        AgentType = "kiro-ide"
	AgentCortex         AgentType = "cortex"
	AgentHermes         AgentType = "hermes"
	AgentAugureDesktop  AgentType = "augure-desktop"
	AgentGrok           AgentType = "grok"
	AgentFactory        AgentType = "factory"
	AgentGoose          AgentType = "goose"
	AgentWorkBuddy      AgentType = "workbuddy"
	AgentCodeBuddy      AgentType = "codebuddy"
	AgentForge          AgentType = "forge"
	AgentDevin          AgentType = "devin"
	AgentPiebald        AgentType = "piebald"
	AgentWarp           AgentType = "warp"
	AgentPositron       AgentType = "positron"
	AgentPositAssistant AgentType = "posit-assistant"
	AgentZCode          AgentType = "zcode"
	AgentAntigravity    AgentType = "antigravity"
	AgentAntigravityCLI AgentType = "antigravity-cli"
	AgentVibe           AgentType = "vibe"
	AgentZed            AgentType = "zed"
	AgentQwenPaw        AgentType = "qwenpaw"
	AgentGptme          AgentType = "gptme"
	AgentQoder          AgentType = "qoder"
	AgentShelley        AgentType = "shelley"
	AgentAider          AgentType = "aider"
	AgentReasonix       AgentType = "reasonix"
	AgentEvener         AgentType = "evener"
	AgentMusePersonal   AgentType = "muse-personal"
	AgentIcodemate      AgentType = "icodemate"
	AgentRooCode        AgentType = "roocode"
	AgentCline          AgentType = "cline"
	AgentPoolside       AgentType = "poolside"
	AgentOmnigent       AgentType = "omnigent"
	AgentCodebuff       AgentType = "codebuff"
	AgentFreebuff       AgentType = "freebuff"
	AgentCrush          AgentType = "crush"
	AgentMuse           AgentType = "muse"
	AgentAlma           AgentType = "alma"
	AgentOctop          AgentType = "octop"
	AgentRovo           AgentType = "rovo"
)

const AgentDeepSeekHarness AgentType = "deepseek-harness"

const AgentCodexCloud AgentType = "codex-cloud"

const AgentFreebuffDesktop AgentType = "freebuff-desktop"

// HasConversationContext reports whether consecutive assistant context-token
// measurements belong to one growing conversation transcript. Direct API
// sessions log independent stateless calls in one stream, so prompt-size drops
// between calls do not indicate context compaction.
func (a AgentType) HasConversationContext() bool {
	return a != AgentDirectAPI
}

// AgentDef describes a supported coding agent's filesystem
// layout, configuration keys, and session ID conventions.
type AgentDef struct {
	Type              AgentType
	DisplayName       string // "Claude Code", "Codex", etc.
	EnvVar            string // env var for dir override
	NativeEnvVar      string // native session-dir env var, used when EnvVar is empty
	DefaultRootEnvVar string // env var that re-roots DefaultDirs before $HOME fallback
	DefaultRootDir    string // home-relative prefix replaced by the root env (empty = first component)
	ConfigKey         string // optional legacy top-level TOML directory key
	// HomesSupported enables [agents.<id>].homes. Each home re-roots
	// DefaultDirs the same way DefaultRootEnvVar does; roots are additive.
	HomesSupported bool
	DefaultDirs    []string // paths relative to $HOME
	IDPrefix       string   // session ID prefix ("" for Claude)
	WatchSubdirs   []string // subdirs to watch (nil = watch root)
	ShallowWatch   bool     // true = watch root only, rely on periodic sync for subdirs
	FileBased      bool     // false for DB-backed agents
	Usage          UsageCapabilities
	// PostAnswerToolWork marks transcript formats that may emit their
	// user-facing answer before later tool calls in the same turn.
	PostAnswerToolWork bool

	// PeriodicReconcile opts the agent into scheduled scoped reconciliation
	// when its declared watcher coverage is deliberately non-authoritative,
	// such as shallow directory watches or bounded database change cursors.
	// Expensive scheduling inputs default to unsupported.
	PeriodicReconcile bool

	// RemoteSyncExcluded keeps every path under the agent's roots out of
	// remote sync artifacts: resolve scripts, manifests, archives, delta
	// roots, and tar commands. Set for stores that co-locate transcripts
	// with secrets or state that cannot be copied safely; each artifact
	// seam checks it so exclusion fails closed.
	RemoteSyncExcluded bool

	// RemoteHostSyncExcluded keeps the agent's roots out of remote host
	// sync only. Raw capture may still ship them to a hub. Set for roots
	// that hold local state files beside transcripts that are safe to
	// capture one file at a time.
	RemoteHostSyncExcluded bool

	// DataDirRoot is the agent's only root, relative to the AgentsView
	// data directory in slash form, for sources AgentsView writes itself. Such an agent
	// has no user-configurable directories.
	DataDirRoot string

	// RootDBFile names the database file a configured root may point at
	// directly. Empty means the agent's roots must be directories.
	RootDBFile string

	// WatchRootsFunc resolves the directories to watch for live
	// updates under a configured root, for agents whose watch
	// targets depend on the on-disk layout rather than a static
	// WatchSubdirs list. When set, it takes precedence over
	// WatchSubdirs. Nil for agents that use WatchSubdirs.
	WatchRootsFunc func(string) []string

	// ShallowWatchRootsFunc resolves directories to watch shallowly
	// (root only) for a configured root, in addition to the agent's
	// normal recursive watch. Used for sibling metadata files that
	// live outside the session tree, such as Codex's
	// session_index.jsonl. Nil for agents with no such files.
	ShallowWatchRootsFunc func(string) []string

	// GitBranch marks agents whose parser reads git branch metadata from the
	// source format. It matches the provider's GitBranch capability, so storage
	// code can ask without depending on every provider.
	GitBranch bool

	// MetadataDirFunc resolves the directory of files that belong to a
	// configured root but live outside it. It runs while configuration loads.
	// Nil for agents without such files.
	MetadataDirFunc func(root string) (string, error)
}

type UsageCapabilities struct {
	NoPerMessageTokenData bool
	AICreditsDenominated  bool
}

// Registry lists all supported agents. Order is stable and
// used for iteration in config, sync, and watcher setup.
var Registry = []AgentDef{
	{
		Type:              AgentClaude,
		GitBranch:         true,
		DisplayName:       "Claude Code",
		EnvVar:            "CLAUDE_PROJECTS_DIR",
		DefaultRootEnvVar: "CLAUDE_CONFIG_DIR",
		ConfigKey:         "claude_project_dirs",
		HomesSupported:    true,
		DefaultDirs:       []string{".claude/projects"},
		IDPrefix:          "",
		FileBased:         true,
	},
	{
		Type:              AgentOpenClaude,
		GitBranch:         true,
		DisplayName:       "OpenClaude",
		EnvVar:            "OPENCLAUDE_PROJECTS_DIR",
		DefaultRootEnvVar: "OPENCLAUDE_CONFIG_DIR",
		ConfigKey:         "openclaude_project_dirs",
		DefaultDirs:       []string{".openclaude/projects"},
		IDPrefix:          "openclaude:",
		FileBased:         true,
	},
	{
		Type:         AgentCowork,
		GitBranch:    true,
		DisplayName:  "Claude Cowork",
		EnvVar:       "COWORK_DIR",
		ConfigKey:    "cowork_dirs",
		DefaultDirs:  coworkDefaultDirs(),
		IDPrefix:     "cowork:",
		FileBased:    true,
		ShallowWatch: true,
	},
	{
		Type:              AgentCodex,
		MetadataDirFunc:   codexMetadataDir,
		GitBranch:         true,
		DisplayName:       "Codex",
		EnvVar:            "CODEX_SESSIONS_DIR",
		DefaultRootEnvVar: "CODEX_HOME",
		ConfigKey:         "codex_sessions_dirs",
		HomesSupported:    true,
		DefaultDirs: []string{
			".codex/sessions",
			".codex/archived_sessions",
		},
		IDPrefix:              "codex:",
		FileBased:             true,
		ShallowWatchRootsFunc: ResolveCodexShallowWatchRoots,
		PostAnswerToolWork:    true,
	},
	{
		// TRAE CLI 2.0 is a closed-source fork of codex-rs and writes
		// byte-compatible rollout JSONL, so it reuses the Codex parser
		// through a relabel hook. It is a distinct agent rather than a
		// Codex source because resuming needs `traex resume` and the two
		// tools keep separate session archives. Unlike the Trae IDE entry
		// below, nothing here is encrypted, so remote sync is not excluded.
		Type:        AgentTraeX,
		GitBranch:   true,
		DisplayName: "TraeX",
		EnvVar:      "TRAEX_SESSIONS_DIR",
		ConfigKey:   "traex_sessions_dirs",
		DefaultDirs: []string{
			".trae/cli/sessions",
			// `traex archive <id>` moves a rollout out of the dated tree into
			// this flat directory, exactly as `codex archive` does.
			".trae/cli/archived_sessions",
		},
		IDPrefix:           "traex:",
		FileBased:          true,
		PostAnswerToolWork: true,
		// No ShallowWatchRootsFunc: that hook exists for Codex's sibling
		// session_index.jsonl, which TraeX never writes. Watching
		// ~/.trae/cli shallowly would deliver nothing but churn from the
		// SQLite WALs TRAE CLI keeps there.
	},
	{
		// Augure Code (augureai.ca) is a closed-source rebrand of codex-rs,
		// byte-compatible with Codex rollout JSONL, so it reuses the Codex
		// parser through a relabel hook like TraeX. Sessions live under a
		// dated YYYY/MM/DD tree at ~/.augure/sessions. Distinct agent because
		// resuming needs `augure resume` and the rollout UUIDs are a separate
		// namespace from Codex's.
		Type:               AgentAugureCode,
		GitBranch:          true,
		DisplayName:        "Augure Code",
		EnvVar:             "AUGURE_CODE_SESSIONS_DIR",
		ConfigKey:          "augure_code_sessions_dirs",
		DefaultDirs:        []string{".augure/sessions"},
		IDPrefix:           "augure-code:",
		FileBased:          true,
		PostAnswerToolWork: true,
		// No ShallowWatchRootsFunc: that hook exists for Codex's sibling
		// session_index.jsonl, which Augure does not write (verified: none
		// exists under ~/.augure).
	},
	{
		// Open Interpreter's Rust rewrite is an open-source fork of codex-rs
		// that keeps the Codex rollout recorder, so it reuses the Codex parser
		// through a relabel hook like TraeX. INTERPRETER_HOME replaces
		// ~/.openinterpreter the way CODEX_HOME replaces ~/.codex; the fork
		// deliberately ignores CODEX_HOME. Distinct agent because resuming
		// needs `interpreter resume` and the two products keep separate
		// session archives.
		Type:              AgentInterpreter,
		GitBranch:         true,
		DisplayName:       "Open Interpreter",
		EnvVar:            "OPEN_INTERPRETER_SESSIONS_DIR",
		DefaultRootEnvVar: "INTERPRETER_HOME",
		ConfigKey:         "open_interpreter_sessions_dirs",
		DefaultDirs: []string{
			".openinterpreter/sessions",
			".openinterpreter/archived_sessions",
		},
		IDPrefix:           "open-interpreter:",
		FileBased:          true,
		PostAnswerToolWork: true,
		// No ShallowWatchRootsFunc: session titles from the fork's
		// session_index.jsonl are read for Codex only, so watching the home
		// directory would deliver nothing this agent consumes.
	},
	{
		Type:         AgentCopilot,
		DisplayName:  "Copilot",
		EnvVar:       "COPILOT_DIR",
		ConfigKey:    "copilot_dirs",
		DefaultDirs:  []string{".copilot"},
		IDPrefix:     "copilot:",
		WatchSubdirs: []string{"session-state"},
		FileBased:    true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
			AICreditsDenominated:  true,
		},
	},
	{
		Type:         AgentGemini,
		DisplayName:  "Gemini",
		EnvVar:       "GEMINI_DIR",
		ConfigKey:    "gemini_dirs",
		DefaultDirs:  []string{".gemini"},
		IDPrefix:     "gemini:",
		WatchSubdirs: []string{"tmp"},
		FileBased:    true,
	},
	{
		Type:        AgentMiMoCode,
		DisplayName: "MiMoCode",
		EnvVar:      "MIMOCODE_DIR",
		ConfigKey:   "mimocode_dirs",
		DefaultDirs: []string{".local/share/mimocode"},
		IDPrefix:    "mimocode:",
		WatchSubdirs: []string{
			"storage/session_diff",
			"storage/message",
			"storage/part",
		},
		FileBased:      true,
		WatchRootsFunc: ResolveMiMoCodeWatchRoots,
	},
	{
		Type:        AgentOpenCode,
		DisplayName: "OpenCode",
		EnvVar:      "OPENCODE_DIR",
		ConfigKey:   "opencode_dirs",
		DefaultDirs: []string{".local/share/opencode"},
		IDPrefix:    "opencode:",
		WatchSubdirs: []string{
			"storage/session",
			"storage/message",
			"storage/part",
		},
		FileBased:      true,
		WatchRootsFunc: ResolveOpenCodeWatchRoots,
	},
	{
		Type:        AgentOpenCodeReview,
		GitBranch:   true,
		DisplayName: "Open Code Review",
		EnvVar:      "OPENCODEREVIEW_DIR",
		ConfigKey:   "opencodereview_dirs",
		DefaultDirs: []string{".opencodereview/sessions"},
		IDPrefix:    "opencodereview:",
		FileBased:   true,
	},
	{
		Type:        AgentKilo,
		DisplayName: "Kilo",
		EnvVar:      "KILO_DIR",
		ConfigKey:   "kilo_dirs",
		DefaultDirs: []string{".local/share/kilo"},
		IDPrefix:    "kilo:",
		WatchSubdirs: []string{
			"storage/session",
			"storage/message",
			"storage/part",
		},
		FileBased:      true,
		WatchRootsFunc: ResolveKiloWatchRoots,
	},
	{
		// Kilo (legacy) is the legacy RooCode-derived VSCode
		// extension from Kilocode. Sessions live under
		// <vscode-globalStorage>/kilocode.kilo-code/tasks/<uuid>/
		// with task_metadata.json (only `files_in_context`), the
		// Claude-shaped api_conversation_history.json, and the
		// Cline-shaped ui_messages.json. Default paths use the
		// lowercase extension id that VSCode actually writes
		// on disk, not the mixed-case marketplace id.
		//
		// LEGACY-ONLY: covers the pre-OpenCode extension
		// (RooCode-derived). After Kilo rebuilt the extension on an
		// OpenCode core (beta 2026-03-10, GA 2026-04-02), new
		// sessions moved to ~/.local/share/kilo/kilo.db — the same
		// SQLite the Kilo CLI uses — and are tracked by the `kilo`
		// agent. This agent is frozen at the legacy tasks/<uuid>/
		// format for historical sessions.
		Type:        AgentKiloLegacy,
		DisplayName: "Kilo (legacy)",
		EnvVar:      "KILO_LEGACY_DIR",
		ConfigKey:   "kilo_legacy_dirs",
		DefaultDirs: kiloLegacyDefaultDirs(),
		IDPrefix:    "kilo-legacy:",
		FileBased:   true,
		Usage:       UsageCapabilities{NoPerMessageTokenData: true},
	},
	{
		Type:              AgentOpenHands,
		DisplayName:       "OpenHands CLI",
		EnvVar:            "OPENHANDS_CONVERSATIONS_DIR",
		ConfigKey:         "openhands_dirs",
		DefaultDirs:       []string{".openhands/conversations"},
		IDPrefix:          "openhands:",
		FileBased:         true,
		ShallowWatch:      true,
		PeriodicReconcile: true,
	},
	{
		Type:            AgentCursor,
		MetadataDirFunc: cursorMetadataDir,
		DisplayName:     "Cursor",
		EnvVar:          "CURSOR_PROJECTS_DIR",
		ConfigKey:       "cursor_project_dirs",
		DefaultDirs:     []string{".cursor/projects"},
		IDPrefix:        "cursor:",
		FileBased:       true,
	},
	{
		// Cursor IDE (the GUI editor) is a distinct product from Cursor Agent
		// (the CLI, see AgentCursor above): it stores every chat session in
		// one shared VS Code-style global-state SQLite database
		// (state.vscdb), fanned out into one session per composer addressed
		// by a "<db>#<composerID>" virtual path.
		Type:        AgentCursorIDE,
		GitBranch:   true,
		DisplayName: "Cursor IDE",
		EnvVar:      "CURSOR_IDE_DIR",
		ConfigKey:   "cursor_ide_dirs",
		DefaultDirs: cursorIDEDefaultDirs(),
		IDPrefix:    "cursor-ide:",
		FileBased:   true,
		// state.vscdb is VS Code's shared global-state database: besides
		// Cursor's own chat data, its ItemTable co-locates Cursor's live
		// auth tokens (observed keys cursorAuth/accessToken and
		// cursorAuth/refreshToken) plus whatever other installed extensions
		// have stored there, and composerData blobs carry per-composer sync
		// encryption keys. Remote sync stays disabled until there is an
		// allowlisted export schema, matching Omnigent's chat.db precedent.
		RemoteSyncExcluded: true,
		// Watcher events parse only composers whose composerData document
		// changed, so bubble-only edits rely on the scheduled
		// fingerprint-gated container reparse.
		PeriodicReconcile: true,
	},
	{
		Type:        AgentAmp,
		DisplayName: "Amp",
		EnvVar:      "AMP_DIR",
		ConfigKey:   "amp_dirs",
		DefaultDirs: []string{".local/share/amp/threads"},
		IDPrefix:    "amp:",
		FileBased:   true,
	},
	{
		Type:              AgentJunie,
		DisplayName:       "Junie",
		EnvVar:            "JUNIE_DIR",
		DefaultRootEnvVar: "JUNIE_HOME",
		DefaultRootDir:    ".junie",
		ConfigKey:         "junie_dirs",
		HomesSupported:    true,
		DefaultDirs:       []string{".junie/sessions"},
		IDPrefix:          "junie:",
		FileBased:         true,
	},
	{
		Type:        AgentZencoder,
		DisplayName: "Zencoder",
		EnvVar:      "ZENCODER_DIR",
		ConfigKey:   "zencoder_dirs",
		DefaultDirs: []string{".zencoder/sessions"},
		IDPrefix:    "zencoder:",
		FileBased:   true,
	},
	{
		Type:        AgentIflow,
		DisplayName: "iFlow",
		EnvVar:      "IFLOW_DIR",
		ConfigKey:   "iflow_dirs",
		DefaultDirs: []string{".iflow/projects"},
		IDPrefix:    "iflow:",
		FileBased:   true,
	},
	{
		Type:        AgentVSCodeCopilot,
		DisplayName: "VSCode Copilot",
		EnvVar:      "VSCODE_COPILOT_DIR",
		ConfigKey:   "vscode_copilot_dirs",
		DefaultDirs: []string{
			// Windows
			"AppData/Roaming/Code/User",
			"AppData/Roaming/Code - Insiders/User",
			"AppData/Roaming/VSCodium/User",
			// macOS
			"Library/Application Support/Code/User",
			"Library/Application Support/Code - Insiders/User",
			"Library/Application Support/VSCodium/User",
			// Linux
			".config/Code/User",
			".config/Code - Insiders/User",
			".config/VSCodium/User",
		},
		IDPrefix: "vscode-copilot:",
		WatchSubdirs: []string{
			"workspaceStorage",
			"globalStorage",
		},
		FileBased: true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
			AICreditsDenominated:  true,
		},
	},
	{
		Type:        AgentWindsurf,
		DisplayName: "Windsurf",
		EnvVar:      "WINDSURF_DIR",
		ConfigKey:   "windsurf_dirs",
		DefaultDirs: []string{
			// Windows
			"AppData/Roaming/Windsurf/User",
			"AppData/Roaming/Windsurf - Next/User",
			// macOS
			"Library/Application Support/Windsurf/User",
			"Library/Application Support/Windsurf - Next/User",
			// Linux
			".config/Windsurf/User",
			".config/Windsurf - Next/User",
		},
		IDPrefix: "windsurf:",
		WatchSubdirs: []string{
			"workspaceStorage",
		},
		FileBased: true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
			AICreditsDenominated:  true,
		},
	},
	{
		Type:        AgentTrae,
		DisplayName: "Trae",
		EnvVar:      "TRAE_DIR",
		ConfigKey:   "trae_dirs",
		DefaultDirs: []string{
			// Windows
			"AppData/Roaming/Trae/User",
			"AppData/Roaming/Trae CN/User",
			"AppData/Roaming/TRAE SOLO CN/User",
			// macOS
			"Library/Application Support/Trae/User",
			"Library/Application Support/Trae CN/User",
			"Library/Application Support/TRAE SOLO CN/User",
			// Linux
			".config/Trae/User",
			".config/Trae CN/User",
			".config/TRAE SOLO CN/User",
		},
		IDPrefix:     "trae:",
		WatchSubdirs: []string{"workspaceStorage", "globalStorage"},
		FileBased:    true,
		Usage:        UsageCapabilities{NoPerMessageTokenData: true},
		// Trae's modern layout stores sessions as encrypted state that a
		// remote machine cannot read; shipping it would copy opaque
		// encrypted blobs.
		RemoteSyncExcluded: true,
	},
	{
		Type:        AgentVSCopilot,
		DisplayName: "Visual Studio Copilot",
		EnvVar:      "VISUALSTUDIO_COPILOT_DIR",
		ConfigKey:   "visualstudio_copilot_dirs",
		DefaultDirs: []string{
			// Windows
			"AppData/Local/Temp/VSGitHubCopilotLogs/traces",
			// macOS
			"Library/Caches/VSGitHubCopilotLogs/traces",
			// Linux
			".cache/VSGitHubCopilotLogs/traces",
		},
		IDPrefix:  "visualstudio-copilot:",
		FileBased: true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
			AICreditsDenominated:  true,
		},
	},
	{
		Type:              AgentPi,
		DisplayName:       "Pi",
		EnvVar:            "PI_DIR",
		NativeEnvVar:      "PI_CODING_AGENT_SESSION_DIR",
		DefaultRootEnvVar: "PI_CODING_AGENT_DIR",
		DefaultRootDir:    ".pi/agent",
		ConfigKey:         "pi_dirs",
		HomesSupported:    true,
		DefaultDirs:       []string{".pi/agent/sessions"},
		IDPrefix:          "pi:",
		FileBased:         true,
	},
	{
		Type:        AgentFx,
		DisplayName: "fx",
		EnvVar:      "FX_SESSIONS_DIR",
		ConfigKey:   "fx_dirs",
		DefaultDirs: []string{".fx/sessions"},
		IDPrefix:    "fx:",
		FileBased:   true,
		Usage:       UsageCapabilities{NoPerMessageTokenData: true},
	},
	{
		Type:        AgentTau,
		DisplayName: "Tau",
		EnvVar:      "TAU_SESSIONS_DIR",
		ConfigKey:   "tau_dirs",
		DefaultDirs: []string{".tau/sessions"},
		IDPrefix:    "tau:",
		FileBased:   true,
	},
	{
		Type:        AgentPiRoam,
		DisplayName: "Pi Roam",
		EnvVar:      "PI_ROAM_DIR",
		DefaultDirs: []string{
			"Library/Application Support/Pi/pis",
			".local/share/pi/pis",
			"AppData/Local/Pi/pis",
		},
		IDPrefix:  "pi-roam:",
		FileBased: true,
		// Pi Roam keeps each store open while its session runs, and macOS reports
		// no file events for writes to an open file.
		PeriodicReconcile: true,
		// Each Pi's server/store.sqlite holds credentials beside the session
		// stores. Remote sync stays disabled until there is an allowlisted
		// export schema, matching Omnigent's chat.db precedent.
		RemoteSyncExcluded: true,
	},
	{
		Type:        AgentPrimeAgent,
		DisplayName: "Prime Agent",
		EnvVar:      "PRIME_AGENT_SESSION_DIR",
		ConfigKey:   "prime_agent_dirs",
		DefaultDirs: []string{".prime/agent/sessions"},
		IDPrefix:    "prime-agent:",
		FileBased:   true,
	},
	{
		Type:        AgentOMP,
		DisplayName: "OhMyPi",
		EnvVar:      "OMP_DIR",
		ConfigKey:   "omp_dirs",
		DefaultDirs: []string{".omp/agent/sessions"},
		IDPrefix:    "omp:",
		FileBased:   true,
	},
	{
		Type:        AgentOMO,
		DisplayName: "OMO",
		EnvVar:      "OMO_DIR",
		ConfigKey:   "omo_dirs",
		DefaultDirs: []string{".omo/agent/sessions"},
		IDPrefix:    "omo:",
		FileBased:   true,
	},
	{
		// StepCode packages the Pi harness as a product, so its transcripts
		// use Pi's JSONL format and layout verbatim and go through the Pi
		// provider. It keeps its own agent root, so a Pi default root would
		// otherwise never see StepCode sessions.
		Type:              AgentStepCode,
		DisplayName:       "StepCode",
		EnvVar:            "STEPCODE_DIR",
		NativeEnvVar:      "STEP_CODING_AGENT_SESSION_DIR",
		DefaultRootEnvVar: "STEP_CODING_AGENT_DIR",
		DefaultRootDir:    ".stepcode/agent",
		ConfigKey:         "stepcode_dirs",
		DefaultDirs:       []string{".stepcode/agent/sessions"},
		IDPrefix:          "stepcode:",
		FileBased:         true,
	},
	{
		// Direct API sessions come from tools that call model APIs directly.
		// They write a body-free subset of Pi's v3 JSONL, so the Pi provider
		// ingests them for token and cost accounting.
		Type:        AgentDirectAPI,
		DisplayName: "Direct API",
		EnvVar:      "DIRECT_API_DIR",
		ConfigKey:   "direct_api_dirs",
		DefaultDirs: []string{".agentsview/direct-api"},
		IDPrefix:    "direct-api:",
		FileBased:   true,
	},
	{
		Type:        AgentQwen,
		DisplayName: "Qwen Code",
		EnvVar:      "QWEN_PROJECTS_DIR",
		ConfigKey:   "qwen_project_dirs",
		DefaultDirs: []string{".qwen/projects"},
		IDPrefix:    "qwen:",
		// Sessions live under <projectsDir>/<encoded-project>/chats/<id>.jsonl,
		// so the projects root must be watched recursively — pinning the
		// watch to a "chats" subdir of the root catches no events.
		FileBased: true,
	},
	{
		Type:        AgentCommandCode,
		GitBranch:   true,
		DisplayName: "Command Code",
		EnvVar:      "COMMANDCODE_PROJECTS_DIR",
		ConfigKey:   "commandcode_project_dirs",
		DefaultDirs: []string{".commandcode/projects"},
		IDPrefix:    "commandcode:",
		FileBased:   true,
	},
	{
		Type:        AgentDeepSeekTUI,
		DisplayName: "DeepSeek TUI",
		EnvVar:      "DEEPSEEK_TUI_SESSIONS_DIR",
		ConfigKey:   "deepseek_tui_sessions_dirs",
		DefaultDirs: []string{
			".codewhale/sessions",
			".deepseek/sessions",
		},
		IDPrefix:  "deepseek-tui:",
		FileBased: true,
	},
	{
		Type:              AgentDeepSeekHarness,
		DisplayName:       "DeepSeek Harness",
		EnvVar:            "DEEPSEEK_HARNESS_SESSIONS_DIR",
		DefaultRootEnvVar: "DSH_HOME",
		ConfigKey:         "deepseek_harness_sessions_dirs",
		DefaultDirs:       []string{".dsh/sessions"},
		IDPrefix:          "deepseek-harness:",
		FileBased:         true,
	},
	{
		Type:                   AgentCodexCloud,
		DisplayName:            "Codex Cloud",
		IDPrefix:               "codex-cloud:",
		FileBased:              true,
		DataDirRoot:            "sources/codex-cloud",
		RemoteHostSyncExcluded: true,
	},
	{
		Type:        AgentOpenClaw,
		DisplayName: "OpenClaw",
		EnvVar:      "OPENCLAW_DIR",
		ConfigKey:   "openclaw_dirs",
		DefaultDirs: []string{
			".openclaw/agents",
			".kimi_openclaw/agents",
		},
		IDPrefix:  "openclaw:",
		FileBased: true,
	},
	{
		Type:        AgentQClaw,
		DisplayName: "QClaw",
		EnvVar:      "QCLAW_DIR",
		ConfigKey:   "qclaw_dirs",
		DefaultDirs: []string{".qclaw/agents"},
		IDPrefix:    "qclaw:",
		FileBased:   true,
	},
	{
		Type:        AgentKimi,
		DisplayName: "Kimi",
		EnvVar:      "KIMI_DIR",
		ConfigKey:   "kimi_dirs",
		DefaultDirs: []string{
			".kimi/sessions",
			".kimi-code/sessions",
		},
		IDPrefix:  "kimi:",
		FileBased: true,
	},
	{
		// Kimi Work (the kimi-desktop app's "daimon" runtime) stores
		// conversations as kimi-code kernel sessions: wire.jsonl
		// transcripts under <root>/wd_<workspace>_<hash>/<session>/
		// agents/<agent>/wire.jsonl. Only conv-* session directories are
		// user conversations; aux sessions (ctitle-*, sklsum-*, dvlt-*)
		// are filtered out by the provider.
		Type:        AgentKimiWork,
		DisplayName: "Kimi Work",
		EnvVar:      "KIMI_WORK_DIR",
		ConfigKey:   "kimi_work_dirs",
		DefaultDirs: []string{
			// macOS
			"Library/Application Support/kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/sessions",
			// Linux
			".config/kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/sessions",
			".local/share/kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/sessions",
			// Windows
			"AppData/Roaming/kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/sessions",
		},
		IDPrefix:  "kimi-work:",
		FileBased: true,
	},
	{
		Type:        AgentClaudeAI,
		DisplayName: "Claude.ai",
		IDPrefix:    "claude-ai:",
		FileBased:   false,
	},
	{
		Type:        AgentChatGPT,
		DisplayName: "ChatGPT",
		IDPrefix:    "chatgpt:",
		FileBased:   false,
	},
	{
		Type:        AgentGeminiApps,
		DisplayName: "Gemini Apps",
		IDPrefix:    "gemini-apps:",
		FileBased:   false,
	},
	{
		Type:        AgentGrokWeb,
		DisplayName: "Grok Web",
		IDPrefix:    "grok-web:",
		FileBased:   false,
	},
	{
		Type:        AgentKiro,
		DisplayName: "Kiro",
		EnvVar:      "KIRO_SESSIONS_DIR",
		ConfigKey:   "kiro_dirs",
		DefaultDirs: []string{
			".kiro/sessions",
			".local/share/kiro-cli",
		},
		IDPrefix:  "kiro:",
		FileBased: true,
	},
	{
		Type:        AgentKiroIDE,
		DisplayName: "Kiro IDE",
		EnvVar:      "KIRO_IDE_DIR",
		ConfigKey:   "kiro_ide_dirs",
		DefaultDirs: kiroIDEDefaultDirs(),
		IDPrefix:    "kiro-ide:",
		FileBased:   true,
	},
	{
		Type:        AgentCortex,
		DisplayName: "Cortex Code",
		EnvVar:      "CORTEX_DIR",
		ConfigKey:   "cortex_dirs",
		DefaultDirs: []string{
			".snowflake/cortex/conversations",
		},
		IDPrefix:  "cortex:",
		FileBased: true,
	},
	{
		Type:                  AgentHermes,
		MetadataDirFunc:       hermesMetadataDir,
		RootDBFile:            "state.db",
		DisplayName:           "Hermes Agent",
		EnvVar:                "HERMES_SESSIONS_DIR",
		ConfigKey:             "hermes_sessions_dirs",
		DefaultDirs:           []string{".hermes/sessions", "AppData/Local/hermes/sessions"},
		IDPrefix:              "hermes:",
		FileBased:             true,
		WatchRootsFunc:        ResolveHermesWatchRoots,
		ShallowWatchRootsFunc: ResolveHermesShallowWatchRoots,
	},
	{
		// Augure Desktop v3 embeds a fork of Hermes Agent renamed to
		// ~/.augure-desktop. The state.db schema matches Hermes's, so the
		// Hermes state-DB parser is reused through a spec/relabel seam.
		// Distinct agent because session IDs are a separate namespace from
		// ~/.hermes and the products version their state.db independently.
		// The fork marker is the store's own root name (.augure-desktop),
		// not the schema: default discovery is marker-named so a stock
		// Hermes store is never claimed, while explicitly configured roots
		// are trusted as given (TraeX precedent).
		Type:        AgentAugureDesktop,
		RootDBFile:  "state.db",
		DisplayName: "Augure Desktop",
		EnvVar:      "AUGURE_DESKTOP_DIR",
		ConfigKey:   "augure_desktop_dirs",
		DefaultDirs: []string{
			// macOS and Linux (POSIX per hermes_constants.py)
			".augure-desktop",
			// Windows
			"AppData/Local/augure-desktop",
		},
		IDPrefix:  "augure-desktop:",
		FileBased: true,
		// The fork's roots hold the raw state.db (plus WAL/journal files)
		// alongside non-transcript application state; copying or sanitizing
		// the store can retain deleted pages and unrelated state. Remote
		// sync stays disabled until there is a fresh, allowlisted export
		// schema, matching the Omnigent chat.db precedent.
		RemoteSyncExcluded: true,
	},
	{
		Type:              AgentGrok,
		GitBranch:         true,
		DisplayName:       "Grok",
		EnvVar:            "GROK_DIR",
		DefaultRootEnvVar: "GROK_HOME",
		ConfigKey:         "grok_dirs",
		DefaultDirs: []string{
			".grok/agent-host/sessions",
			".grok/sessions",
		},
		IDPrefix:  "grok:",
		FileBased: true,
	},
	{
		Type:        AgentFactory,
		DisplayName: "Factory Droid",
		EnvVar:      "FACTORY_DIR",
		ConfigKey:   "factory_dirs",
		DefaultDirs: []string{".factory/sessions"},
		IDPrefix:    "factory:",
		FileBased:   true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
		},
	},
	{
		Type:              AgentGoose,
		RootDBFile:        GooseDBName,
		DisplayName:       "Goose",
		EnvVar:            "GOOSE_PATH_ROOT",
		ConfigKey:         "goose_dirs",
		DefaultDirs:       gooseDefaultDirs(),
		IDPrefix:          "goose:",
		FileBased:         false,
		PeriodicReconcile: true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
		},
	},
	{
		Type:        AgentWorkBuddy,
		DisplayName: "WorkBuddy",
		EnvVar:      "WORKBUDDY_PROJECTS_DIR",
		ConfigKey:   "workbuddy_project_dirs",
		DefaultDirs: []string{".workbuddy/projects"},
		IDPrefix:    "workbuddy:",
		FileBased:   true,
	},
	{
		Type:        AgentCodeBuddy,
		DisplayName: "CodeBuddy",
		EnvVar:      "CODEBUDDY_DIR",
		ConfigKey:   "codebuddy_dirs",
		DefaultDirs: codebuddyDefaultDirs(),
		IDPrefix:    "codebuddy:",
		FileBased:   true,
	},
	{
		Type:        AgentForge,
		DisplayName: "Forge",
		EnvVar:      "FORGE_DIR",
		ConfigKey:   "forge_dirs",
		DefaultDirs: []string{".forge"},
		IDPrefix:    "forge:",
		FileBased:   false,
	},
	{
		Type:        AgentDevin,
		DisplayName: "Devin",
		EnvVar:      "DEVIN_DIR",
		ConfigKey:   "devin_dirs",
		DefaultDirs: []string{
			"Library/Application Support/devin",
			".local/share/devin",
		},
		IDPrefix:  "devin:",
		FileBased: false,
	},
	{
		Type:        AgentPiebald,
		GitBranch:   true,
		DisplayName: "Piebald",
		EnvVar:      "PIEBALD_DIR",
		ConfigKey:   "piebald_dirs",
		DefaultDirs: []string{
			// Linux
			".local/share/piebald",
			// macOS
			"Library/Application Support/piebald",
			// Windows
			"AppData/Roaming/piebald",
		},
		IDPrefix:  "piebald:",
		FileBased: false,
	},
	{
		Type:        AgentWarp,
		DisplayName: "Warp",
		EnvVar:      "WARP_DIR",
		ConfigKey:   "warp_dirs",
		DefaultDirs: warpDefaultDirs(),
		IDPrefix:    "warp:",
		FileBased:   false,
	},
	{
		Type:        AgentPositron,
		DisplayName: "Positron Assistant",
		EnvVar:      "POSITRON_DIR",
		ConfigKey:   "positron_dirs",
		DefaultDirs: []string{
			"Library/Application Support/Positron/User",
		},
		IDPrefix:     "positron:",
		WatchSubdirs: []string{"workspaceStorage"},
		FileBased:    true,
	},
	{
		// Posit Assistant (posit-dev/assistant) stores one directory per
		// conversation under workspaces/<workspaceId>/<conversationId>/,
		// holding a conversation.json message tree plus an append-only
		// lm-messages.jsonl transcript. Distinct from the Positron IDE's
		// built-in Assistant above, which uses VS Code chatSessions files.
		Type:        AgentPositAssistant,
		GitBranch:   true,
		DisplayName: "Posit Assistant",
		EnvVar:      "POSIT_ASSISTANT_DIR",
		ConfigKey:   "posit_assistant_dirs",
		DefaultDirs: []string{".posit/assistant/workspaces"},
		IDPrefix:    "posit-assistant:",
		FileBased:   true,
	},
	{
		Type:        AgentZCode,
		DisplayName: "ZCode",
		EnvVar:      "ZCODE_DIR",
		ConfigKey:   "zcode_dirs",
		DefaultDirs: []string{
			".zcode/cli/db",
			".zcode/cli",
		},
		IDPrefix:  "zcode:",
		FileBased: false,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
		},
	},
	{
		Type:         AgentZed,
		DisplayName:  "Zed",
		EnvVar:       "ZED_DIR",
		ConfigKey:    "zed_dirs",
		DefaultDirs:  zedDefaultDirs(),
		IDPrefix:     "zed:",
		FileBased:    true,
		WatchSubdirs: []string{"threads"},
	},
	{
		Type:        AgentAntigravity,
		DisplayName: "Antigravity",
		EnvVar:      "ANTIGRAVITY_DIR",
		ConfigKey:   "antigravity_dirs",
		// The IDE variant writes to .gemini/antigravity-ide, its own standard
		// directory, in the same layout. .gemini/antigravity-backup is
		// deliberately not a default: it is a copy, so every conversation it
		// holds would be stored twice.
		DefaultDirs: []string{".gemini/antigravity", ".gemini/antigravity-ide"},
		IDPrefix:    "antigravity:",
		WatchSubdirs: []string{
			"conversations",
			"brain",
			"annotations",
		},
		FileBased: true,
	},
	{
		Type:        AgentAntigravityCLI,
		DisplayName: "Antigravity CLI",
		EnvVar:      "ANTIGRAVITY_CLI_DIR",
		ConfigKey:   "antigravity_cli_dirs",
		DefaultDirs: []string{".gemini/antigravity-cli"},
		IDPrefix:    "antigravity-cli:",
		WatchSubdirs: []string{
			"conversations",
			"implicit",
			"brain",
			"annotations",
		},
		FileBased: true,
	},
	{
		Type:        AgentQwenPaw,
		DisplayName: "QwenPaw",
		EnvVar:      "QWENPAW_DIR",
		ConfigKey:   "qwenpaw_dirs",
		DefaultDirs: []string{".copaw/workspaces", ".qwenpaw/workspaces"},
		IDPrefix:    "qwenpaw:",
		FileBased:   true,
	},
	{
		Type:        AgentGptme,
		DisplayName: "gptme",
		EnvVar:      "GPTME_DIR",
		ConfigKey:   "gptme_dirs",
		DefaultDirs: []string{".local/share/gptme/logs"},
		IDPrefix:    "gptme:",
		FileBased:   true,
	},
	{
		Type:        AgentQoder,
		DisplayName: "Qoder",
		EnvVar:      "QODER_PROJECTS_DIR",
		ConfigKey:   "qoder_project_dirs",
		DefaultDirs: qoderDefaultDirs(),
		IDPrefix:    "qoder:",
		FileBased:   true,
	},
	{
		// Shelley (exe.dev) stores all conversations in a single
		// SQLite DB at ~/.config/shelley/shelley.db. Like Zed, each
		// conversation is addressed by a virtual path (dbPath#id).
		Type:        AgentShelley,
		DisplayName: "Shelley",
		EnvVar:      "SHELLEY_DIR",
		ConfigKey:   "shelley_dirs",
		DefaultDirs: []string{".config/shelley"},
		IDPrefix:    "shelley:",
		FileBased:   true,
	},
	{
		Type:        AgentVibe,
		GitBranch:   true,
		DisplayName: "Mistral Vibe",
		EnvVar:      "VIBE_SESSIONS_DIR",
		ConfigKey:   "vibe_session_dirs",
		DefaultDirs: []string{".vibe/logs/session"},
		IDPrefix:    "vibe:",
		FileBased:   true,
	},
	{
		// Aider has no central session store. It writes one Markdown
		// chat log per repo at <repo>/.aider.chat.history.md. There is
		// no safe canonical root: an always-on $HOME walk is prone to
		// macOS privacy prompts (Documents/Downloads/Music/Photos) during
		// passive background refreshes, and to surprising work. Users must
		// opt in by setting AIDER_DIR or the aider_dirs config key to a
		// code root they want scanned. A configured broad root such as
		// $HOME still gets the bounded, symlink-safe, depth-capped,
		// time-budgeted walk with protected-folder pruning.
		//
		// ShallowWatch is true because users can still opt into broad
		// roots; watch those roots shallowly and rely on the 15-minute
		// periodic sync to pick up new repos' history files. Aider history
		// is append-mostly, so this is an acceptable latency tradeoff.
		Type:              AgentAider,
		DisplayName:       "Aider",
		EnvVar:            "AIDER_DIR",
		ConfigKey:         "aider_dirs",
		IDPrefix:          "aider:",
		FileBased:         true,
		ShallowWatch:      true,
		PeriodicReconcile: true,
	},
	{
		Type:              AgentMusePersonal,
		DisplayName:       "Muse Personal",
		EnvVar:            "MUSE_PERSONAL_AGENTS_DIR",
		DefaultDirs:       []string{"agents"},
		IDPrefix:          "muse-personal:",
		FileBased:         true,
		PeriodicReconcile: true,
		Usage:             UsageCapabilities{NoPerMessageTokenData: true},
	},
	{
		Type:              AgentEvener,
		DisplayName:       "Evener",
		EnvVar:            "EVENER_DIR",
		ConfigKey:         "evener_dirs",
		DefaultDirs:       []string{".local/state/evener"},
		IDPrefix:          "evener:",
		FileBased:         true,
		PeriodicReconcile: true,
	},
	{
		Type:         AgentReasonix,
		DisplayName:  "Reasonix",
		EnvVar:       "REASONIX_DIR",
		ConfigKey:    "reasonix_dirs",
		DefaultDirs:  []string{".reasonix", "AppData/Roaming/reasonix"},
		IDPrefix:     "reasonix:",
		WatchSubdirs: []string{"sessions", "archive", "projects"},
		FileBased:    true,
	},
	{
		Type:           AgentIcodemate,
		GitBranch:      true,
		DisplayName:    "IcodeMate",
		EnvVar:         "ICODEMATE_DIR",
		ConfigKey:      "icodemate_dirs",
		DefaultDirs:    []string{".local/share/icodemate", ".icodemate/cli/projects"},
		IDPrefix:       "icodemate:",
		WatchSubdirs:   []string{"storage/session_diff"},
		FileBased:      true,
		WatchRootsFunc: ResolveIcodemateWatchRoots,
	},
	{
		// RooCode (rooveterinaryinc.roo-cline) is a VSCode extension that
		// stores sessions in VSCode's globalStorage directory under
		// tasks/<taskId>/. Each task directory holds history_item.json
		// (metadata) and ui_messages.json (transcript). VSCode
		// canonicalizes globalStorage directory names to lowercase, so
		// the default paths must use the lowercase extension ID to be
		// discoverable on case-sensitive Linux filesystems. RooCode was
		// shut down on May 15, 2026; ZooCode is the active community fork.
		Type:        AgentRooCode,
		DisplayName: "RooCode",
		EnvVar:      "ROOCODE_DIR",
		ConfigKey:   "roocode_dirs",
		DefaultDirs: []string{
			// macOS
			"Library/Application Support/Code/User/globalStorage/rooveterinaryinc.roo-cline",
			// Linux
			".config/Code/User/globalStorage/rooveterinaryinc.roo-cline",
			// Windows
			"AppData/Roaming/Code/User/globalStorage/rooveterinaryinc.roo-cline",
		},
		IDPrefix:  "roocode:",
		FileBased: true,
	},
	{
		// Cline CLI stores sessions under ~/.cline/data/sessions/<id>/
		// with <id>.json (metadata) and <id>.messages.json (transcript).
		Type:        AgentCline,
		GitBranch:   true,
		DisplayName: "Cline",
		EnvVar:      "CLINE_DIR",
		ConfigKey:   "cline_dirs",
		DefaultDirs: []string{".cline"},
		IDPrefix:    "cline:",
		FileBased:   true,
	},
	{
		Type:        AgentPoolside,
		DisplayName: "Poolside",
		EnvVar:      "POOLSIDE_DIR",
		ConfigKey:   "poolside_dirs",
		DefaultDirs: []string{
			// macOS
			"Library/Application Support/poolside",
			// Linux
			".local/state/poolside",
			// Windows
			"AppData/Roaming/poolside",
		},
		IDPrefix:  "poolside:",
		FileBased: true,
	},
	{
		// Omnigent stores every conversation in one shared SQLite database
		// (chat.db); the provider fans it out into one session per conversation
		// addressed by a "<db>#<id>" virtual path.
		Type:              AgentOmnigent,
		GitBranch:         true,
		DisplayName:       "Omnigent",
		EnvVar:            "OMNIGENT_DIR",
		ConfigKey:         "omnigent_dirs",
		DefaultDirs:       []string{".omnigent"},
		IDPrefix:          "omnigent:",
		FileBased:         true,
		PeriodicReconcile: true,
		// chat.db co-locates transcripts with authentication secrets, and
		// copying or sanitizing the source database can retain deleted
		// pages. Remote sync stays disabled until Omnigent has a fresh,
		// allowlisted export schema.
		RemoteSyncExcluded: true,
	},
	{
		// Codebuff and Freebuff share the same on-disk layout under
		// ~/.config/manicode/projects/<project>/chats/<timestamp>/. Each
		// session directory holds chat-messages.json (primary),
		// run-state.json (model/token metadata), and chat-meta.json.
		// Freebuff sessions do carry their own agent type: the parser
		// sets Agent = AgentFreebuff and emits freebuff:-prefixed IDs
		// when run-state.json agentType contains "free". Freebuff has
		// no separate registry entry or provider factory, though; sync
		// canonicalizes freebuff onto this Codebuff def (AgentByPrefix
		// maps freebuff: IDs here), which avoids double-discovery and
		// skip-cache contention over the shared roots.
		Type:              AgentCodebuff,
		GitBranch:         true,
		DisplayName:       "Codebuff",
		EnvVar:            "CODEBUFF_DIR",
		ConfigKey:         "codebuff_dirs",
		DefaultDirs:       []string{".config/manicode/projects"},
		DefaultRootEnvVar: "FREEBUFF_CONFIG_DIR",
		DefaultRootDir:    ".config/manicode",
		IDPrefix:          "codebuff:",
		FileBased:         true,
		PeriodicReconcile: true,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
		},
	},
	{
		// Freebuff Desktop keeps one WAL-mode SQLite store per project under
		// ~/.config/freebuff-desktop/projects/<project>/desktop-v2.db. The root
		// is the projects directory so auth material in state.json one level up
		// stays outside discovery and raw capture.
		Type:              AgentFreebuffDesktop,
		GitBranch:         true,
		DisplayName:       "Freebuff Desktop",
		EnvVar:            "FREEBUFF_DESKTOP_DIR",
		ConfigKey:         "freebuff_desktop_dirs",
		DefaultDirs:       []string{".config/freebuff-desktop/projects"},
		IDPrefix:          "freebuff-desktop:",
		FileBased:         false,
		PeriodicReconcile: true,
	},
	{
		// Charm Crush keeps one SQLite store per project at
		// <project>/.crush/crush.db and records the project list in
		// ~/.local/share/crush/projects.json; the provider expands that
		// registry into roots at configuration time.
		Type:        AgentCrush,
		RootDBFile:  CrushDBName,
		DisplayName: "Charm Crush",
		EnvVar:      "CRUSH_DIR",
		ConfigKey:   "crush_dirs",
		DefaultDirs: crushDefaultDirs(),
		IDPrefix:    "crush:",
		FileBased:   false,
		Usage: UsageCapabilities{
			NoPerMessageTokenData: true,
		},
		// Session rows live in a WAL-mode SQLite store whose change
		// events are not authoritative; periodic reconcile covers
		// registry and schema churn.
		PeriodicReconcile: true,
	},
	{
		// Muse Code (Meta) keeps its data under
		// ${XDG_DATA_HOME:-~/.local/share}/muse on every platform.
		Type:              AgentMuse,
		GitBranch:         true,
		DisplayName:       "Muse Code",
		EnvVar:            "MUSE_SESSIONS_DIR",
		DefaultRootEnvVar: "XDG_DATA_HOME",
		DefaultRootDir:    ".local/share",
		DefaultDirs:       []string{".local/share/muse/sessions"},
		IDPrefix:          "muse:",
		FileBased:         true,
	},
	{
		// Alma keeps every thread in chat_threads.db, directly inside its data
		// folder. ALMA_DATA_DIR is Alma's own variable for that folder.
		Type:        AgentAlma,
		GitBranch:   true,
		DisplayName: "Alma",
		EnvVar:      "ALMA_DATA_DIR",
		ConfigKey:   "alma_dirs",
		DefaultDirs: []string{
			"Library/Application Support/alma",
			".config/alma",
			"AppData/Roaming/alma",
			".local/share/alma", // the server without a desktop app
		},
		IDPrefix:  "alma:",
		FileBased: false,
		// The database also holds provider API keys, mail passwords, and other
		// secrets, so remote sync must not copy it.
		RemoteSyncExcluded: true,
		// Database events only report new rows, so edits need this pass.
		PeriodicReconcile: true,
	},
	{
		// Octop stores every conversation in one shared SQLite database
		// (octop.db) directly inside OCTOP_HOME.
		Type:              AgentOctop,
		DisplayName:       "Octop",
		EnvVar:            "OCTOP_HOME",
		DefaultDirs:       []string{".octop"},
		IDPrefix:          "octop:",
		FileBased:         true,
		PeriodicReconcile: true,
		// octop.db also holds user accounts and provider credentials, so
		// its raw file must not be copied to another machine.
		RemoteSyncExcluded: true,
	},
	{
		// The second root is the older Rovo Dev CLI's.
		Type:        AgentRovo,
		DisplayName: "Rovo CLI",
		EnvVar:      "ROVO_SESSIONS_DIR",
		ConfigKey:   "rovo_dirs",
		DefaultDirs: []string{".rovo/sessions", ".rovodev/sessions"},
		IDPrefix:    "rovo:",
		FileBased:   true,
	},
}

// SessionIDCandidates returns the exact ID followed by registered agent prefixes.
func SessionIDCandidates(raw string) []string {
	ids := []string{raw}
	for _, def := range Registry {
		if def.IDPrefix != "" {
			ids = append(ids, def.IDPrefix+raw)
		}
	}
	return ids
}

// AgentByType returns the AgentDef for the given type.
func AgentByType(t AgentType) (AgentDef, bool) {
	for _, def := range Registry {
		if def.Type == t {
			return def, true
		}
	}
	return AgentDef{}, false
}

// CheckScanRootKind rejects an existing local root that is a file, unless it is
// the database file the agent's provider accepts in place of a directory.
func CheckScanRootKind(ctx context.Context, agent AgentType, root string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := pathutil.ExpandHome(root)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return err
	}
	def, _ := AgentByType(agent)
	if def.RootDBFile == "" || filepath.Base(path) != def.RootDBFile {
		return errors.New("not a folder")
	}
	return nil
}

// RemoteSyncExcludedAgent reports whether the agent's raw source tree must
// stay out of every remote sync artifact. Unknown agents are not excluded.
func RemoteSyncExcludedAgent(agent AgentType) bool {
	def, ok := AgentByType(agent)
	return ok && def.RemoteHostSyncBlocked()
}

// RemoteHostSyncBlocked reports whether remote host sync must leave the
// agent's roots behind.
func (d AgentDef) RemoteHostSyncBlocked() bool {
	return d.RemoteSyncExcluded || d.RemoteHostSyncExcluded
}

// AgentHasPostAnswerToolWork reports whether the agent may continue calling
// tools after emitting its user-facing answer. Unknown agents return false.
func AgentHasPostAnswerToolWork(agent AgentType) bool {
	def, ok := AgentByType(agent)
	return ok && def.PostAnswerToolWork
}

// AgentNameLacksPerMessageTokenData reports whether the named agent
// records no per-message token data. Names match registry types
// exactly and unknown names fail closed; CSV filter parsing trims its
// parts before calling. Freebuff is treated as a Codebuff alias.
func AgentNameLacksPerMessageTokenData(agent string) bool {
	def, ok := AgentByType(AgentType(agent))
	if !ok && AgentType(agent) == AgentFreebuff {
		def, ok = AgentByType(AgentCodebuff)
	}
	return ok && def.Usage.NoPerMessageTokenData
}

// AgentNameUsesAICredits reports whether the named agent's cost is
// denominated in AI credits rather than USD. Freebuff is treated as
// a Codebuff alias.
func AgentNameUsesAICredits(agent string) bool {
	def, ok := AgentByType(AgentType(agent))
	if !ok && AgentType(agent) == AgentFreebuff {
		def, ok = AgentByType(AgentCodebuff)
	}
	return ok && def.Usage.AICreditsDenominated
}

// AgentFilterLacksPerMessageTokenData reports whether a (possibly
// comma-separated) agent filter selects only agents without
// per-message token data, with at least one entry.
func AgentFilterLacksPerMessageTokenData(agentFilter string) bool {
	return agentFilterMatches(agentFilter, AgentNameLacksPerMessageTokenData)
}

func agentFilterMatches(agentFilter string, match func(string) bool) bool {
	matched := false
	for part := range strings.SplitSeq(agentFilter, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !match(part) {
			return false
		}
		matched = true
	}
	return matched
}

// AgentIsCopilot reports whether t is one of the GitHub Copilot
// family agents. Copilot-specific user-facing wording keys on this
// identity; the usage capabilities above intentionally do not imply
// it, so a future agent can adopt NoPerMessageTokenData or
// AICreditsDenominated without inheriting Copilot messaging.
func AgentIsCopilot(t AgentType) bool {
	switch t {
	case AgentCopilot, AgentVSCodeCopilot, AgentVSCopilot:
		return true
	default:
		return false
	}
}

// AgentNameIsCopilot reports whether the agent name identifies a
// Copilot-family agent. Names match exactly, like the capability
// helpers above.
func AgentNameIsCopilot(agent string) bool {
	return AgentIsCopilot(AgentType(agent))
}

// AgentFilterIsCopilot reports whether a (possibly comma-separated)
// agent filter selects only Copilot-family agents, with at least one
// entry.
func AgentFilterIsCopilot(agentFilter string) bool {
	return agentFilterMatches(agentFilter, AgentNameIsCopilot)
}

// StripHostPrefix splits a remote session ID into its host
// and raw ID parts. Remote IDs use the form "host~rawID"
// where the "~" separator avoids conflict with both agent
// prefixes (":") and URL path segments ("/"). For local
// session IDs (no "~" present), host is empty and rawID is
// the original ID.
func StripHostPrefix(id string) (host, rawID string) {
	if before, after, ok := strings.Cut(id, "~"); ok {
		return before, after
	}
	return "", id
}

// ProviderStoredAgents returns the session agent labels a provider may store.
// Codebuff relabels free-tier sessions as Freebuff while discovery, caches, and
// the provider_freshness table stay keyed on Codebuff, so both labels belong to
// the Codebuff provider. Every other provider stores its own label.
func ProviderStoredAgents(agent AgentType) []AgentType {
	if agent == AgentCodebuff {
		return []AgentType{AgentCodebuff, AgentFreebuff}
	}
	return []AgentType{agent}
}

// AgentByPrefix returns the AgentDef whose IDPrefix matches
// the session ID. For Claude (empty prefix), the match
// succeeds only when no other prefix matches and the ID
// does not contain a colon. Host prefixes ("host~...") are
// stripped before matching.
func AgentByPrefix(sessionID string) (AgentDef, bool) {
	_, rawID := StripHostPrefix(sessionID)
	// Freebuff shares the Codebuff provider but emits sessions with the
	// "freebuff:" prefix. Return a copy with the freebuff prefix so
	// callers that strip the prefix (FindSourceFile, ProviderNormalizeRawSessionID)
	// work correctly.
	if strings.HasPrefix(rawID, string(AgentFreebuff)+":") {
		if def, ok := AgentByType(AgentCodebuff); ok {
			def.IDPrefix = string(AgentFreebuff) + ":"
			return def, true
		}
	}
	for _, def := range Registry {
		if def.IDPrefix != "" &&
			strings.HasPrefix(rawID, def.IDPrefix) {
			return def, true
		}
	}
	// No prefixed agent matched. Fall back to Claude only
	// if the raw ID has no colon (unprefixed).
	if !strings.Contains(rawID, ":") {
		if def, ok := AgentByType(AgentClaude); ok {
			return def, true
		}
	}
	return AgentDef{}, false
}

// RelationshipType describes how a session relates to its parent.
type RelationshipType string

const (
	RelNone         RelationshipType = ""
	RelContinuation RelationshipType = "continuation"
	RelSubagent     RelationshipType = "subagent"
	RelFork         RelationshipType = "fork"
)

// altSessionMarker joins a session id to the source-path hash of a second
// file that resolved to the same id. "~" is reserved for host prefixes.
const altSessionMarker = "_alt-"

// AltSessionID returns the id under which the source file at path is stored
// when another file already owns id.
func AltSessionID(id, path string) string {
	sum := sha256.Sum256([]byte(path))
	return id + altSessionMarker + hex.EncodeToString(sum[:8])
}

// BaseSessionID strips an AltSessionID suffix, returning the id the agent
// itself recorded. Only agents whose provider declares SharedSessionIDs have
// derived ids; their native ids never end in the suffix.
func BaseSessionID(id string) string {
	i := strings.LastIndex(id, altSessionMarker)
	if i < 0 || len(id)-i != len(altSessionMarker)+16 {
		return id
	}
	if _, err := hex.DecodeString(id[i+len(altSessionMarker):]); err != nil {
		return id
	}
	return id[:i]
}

// RoleType identifies the role of a message sender.
type RoleType string

const (
	RoleUser      RoleType = "user"
	RoleAssistant RoleType = "assistant"
	// RoleSystem and RoleTool are emitted by several parsers (for
	// system-injected notices and standalone tool-result records) and
	// persist to the messages table, so they are part of the known
	// role enum even though the user/assistant pair carries the common
	// case.
	RoleSystem RoleType = "system"
	RoleTool   RoleType = "tool"
)

// SourceTypeInherited marks transcript rows copied from a fork's parent.
const SourceTypeInherited = "inherited"

func (m *ParsedMessage) MarkInherited() {
	m.SourceType = SourceTypeInherited
	m.TokenUsage = nil
	m.ContextTokens, m.OutputTokens = 0, 0
	m.HasContextTokens, m.HasOutputTokens = false, false
}

// SourceSubtypeWithdrawn keeps rewound messages in the archive for usage and pins.
const SourceSubtypeWithdrawn = "withdrawn"

func (m *ParsedMessage) Withdraw() {
	m.IsSystem, m.SourceSubtype = true, SourceSubtypeWithdrawn
	m.IsCompactBoundary = false
}

// AttachedText keeps expanded text searchable without copying prompt usage.
func AttachedText(prompt ParsedMessage, text string) ParsedMessage {
	row := ParsedMessage{Ordinal: prompt.Ordinal + 1, Role: RoleTool, IsSidechain: prompt.IsSidechain, Timestamp: prompt.Timestamp, Content: text, ContentLength: len(text), SourceSubtype: SourceSubtypeToolResult}
	if prompt.SourceUUID != "" {
		row.SourceUUID = prompt.SourceUUID + ":attached"
	}
	return row
}

// SourceSubtypeLocalCommand marks Claude Code local slash commands and
// Claude Code and Codex shell input.
const SourceSubtypeLocalCommand = "local_command"

// SourceSubtypeToolResult marks a user- or system-role row whose text is tool
// output rather than something a person or model wrote. Providers that have
// no separate tool role set it on fallback rows so storage policies that drop
// tool output can recognize them.
const SourceSubtypeToolResult = "tool_result"

// SourceSubtypeCodexPatchEvent marks a completed patch event, not a model response.
const SourceSubtypeCodexPatchEvent = "codex_patch_event"

// SourceSubtypeCodexCommandFailure marks a failed command without a model call of its own.
const SourceSubtypeCodexCommandFailure = "codex_command_failure"

// IsCodexDerivedToolEvent reports whether a row describes work inside a model call.
func IsCodexDerivedToolEvent(subtype string) bool {
	return subtype == SourceSubtypeCodexPatchEvent || subtype == SourceSubtypeCodexCommandFailure
}

// SourceSubtypeInterrupted marks interrupted-request system rows.
const SourceSubtypeInterrupted = "interrupted"

// SourceSubtypeAcceptedPlan marks a person's prompt that built-in automation
// patterns must not match: the one Claude Code writes when a person accepts a
// plan with the context cleared, and an Antigravity request sent through
// T3 Code. It stays on the stored message so the session keeps its
// provider-owned session kind.
const SourceSubtypeAcceptedPlan = "accepted_plan"

// Transcript fidelity values for ParsedSession.TranscriptFidelity. Empty
// is treated as full (no degradation signalled).
const (
	TranscriptFidelityFull    = "full"
	TranscriptFidelitySummary = "summary"
)

// SessionKindNonInteractive marks a provider session whose durable metadata
// identifies a non-interactive invocation.
const SessionKindNonInteractive = "non-interactive"

// SessionKindRoborev marks a Codex session whose session_meta thread_source
// is the roborev feature tag (`codex exec --thread-source roborev`).
const SessionKindRoborev = "roborev"

// SessionKindMuseBackground marks a Muse Personal scheduled job or upkeep
// pass that Muse started itself, rather than a conversation with the person.
const SessionKindMuseBackground = "muse-background"

// FileInfo holds file system metadata for a session source file.
type FileInfo struct {
	Path   string
	Size   int64
	Mtime  int64
	Inode  int64
	Device int64
	Hash   string
	// ChangeTime is the change time captured from the same descriptor the
	// parser read its snapshot from. Zero means the platform could not
	// provide one; checkpoint consumers then rebuild conservatively.
	ChangeTime int64
}

// CodexForkInfo records the replay evidence from one complete source parse.
type CodexForkInfo struct {
	ParentID    string
	Resolved    bool
	ParentTurns map[string]struct{}
	// TurnContexts contains every source turn ID, including empty IDs and
	// contexts suppressed as replay, in source order.
	TurnContexts []string
	// InheritedUsage identifies the count dropped as copied from the parent.
	InheritedUsage *ParsedMessage
}

// CodexMessageOrigin identifies a record within its source rollout.
// Line counts valid JSON records, before replay filtering.
type CodexMessageOrigin struct {
	Line   int
	TurnID string
	InTurn bool
	// TurnContext is the 1-based index in CodexForkInfo.TurnContexts.
	// Zero identifies a record before the first turn context.
	TurnContext int
}

// ParsedSession holds session metadata extracted from a JSONL file.
type ParsedSession struct {
	RecordedProject bool           `json:"-"`
	CodexFork       *CodexForkInfo `json:"-"`
	ID              string
	Project         string
	Machine         string
	Agent           AgentType
	AgentLabel      string
	Entrypoint      string
	// SessionKind is a provider-owned top-level session classification marker
	// (for example, Claude Code "bg" or Grok "non-interactive"); empty for
	// interactive sessions and for agents that do not emit one.
	SessionKind      string
	ParentSessionID  string
	RelationshipType RelationshipType
	Cwd              string
	// StartCwd is the first recorded working folder; empty means unknown.
	StartCwd string
	// SourceRootPath is the git root the source recorded as exact bytes; empty
	// means the source recorded none or only a lossy spelling.
	SourceRootPath string
	// SourceRepositoryPath is the main checkout of SourceRootPath as recorded by the source.
	SourceRepositoryPath string
	GitBranch            string
	// GitRemote is the sanitized repository URL recorded by the provider.
	// It remains evidence when the original checkout is no longer available.
	GitRemote       string
	SourceSessionID string
	SourceVersion   string
	// ForkedFromSessionID is the session this one was forked from, set when
	// ParentSessionID names the agent that launched it instead.
	ForkedFromSessionID string
	GroupKey            string            `json:"group_key,omitempty"`
	KeepStoredGroupKey  bool              `json:"keep_stored_group_key,omitempty"`
	GrokMissingUsage    *GrokMissingUsage `json:"grok_missing_usage,omitempty"`
	// GrokUndeductedPrompts are the usage keys of prompts that still include a
	// subagent whose log is gone. See keepGrokDeductions in sessionwrite.
	GrokUndeductedPrompts []string `json:"grok_undeducted_prompts,omitempty"`
	GrokLegacyTurns       int      `json:"grok_legacy_turns,omitzero"`
	// TranscriptFidelity classifies how complete a stored transcript is
	// relative to the agent's full session data: "full" when the
	// high-resolution source was used, "summary" for a degraded/fallback
	// decode. Empty means full (parser did not classify). Currently set
	// only by the Antigravity CLI parser.
	TranscriptFidelity string
	// GenMetadataWithoutUsage reports whether this Antigravity session's steps
	// table carried gen_metadata rows but none decoded into a usage event --
	// an early warning that a newer agy build changed the gen_metadata wire
	// format the token-block heuristic depends on. Set by both Antigravity
	// parsers; false for every other agent.
	GenMetadataWithoutUsage bool
	MalformedLines          int
	IsTruncated             bool
	FirstMessage            string
	SessionName             string
	// SessionNamePresent distinguishes an explicitly present provider title
	// (including a blank title) from no title signal. Codex, Antigravity,
	// and Qoder keep titles outside the transcript, so a missing or
	// unreadable title source keeps the stored title while an explicit
	// blank clears it. Qoder's app database leaves a blank title unset, so
	// it keeps the stored title too.
	SessionNamePresent bool
	// PRLinks lists the pull or merge requests the source associated with
	// this session, deduplicated by URL in first-appearance order.
	PRLinks          []PRLink
	StartedAt        time.Time
	EndedAt          time.Time
	MessageCount     int
	UserMessageCount int
	File             FileInfo
	// LaunchedRuns lists the stored IDs of the codex exec and claude -p runs
	// whose starting shell call in this transcript shows the run's own ID.
	LaunchedRuns []string

	// TerminationStatus describes how the session appears to have
	// ended. Empty string = unknown (parser did not classify, or
	// agent format does not yet support classification).
	TerminationStatus TerminationStatus

	// ClaudeLinearParse reports whether the Claude full parser fell
	// back to linear processing for this session's file (multi-root or
	// unresolvable-parent uuid DAG). Linearity is monotonic across
	// appends, so the incremental parser skips fork detection for
	// linear-bound sessions. Only set by the Claude parser; nil for
	// all other agents.
	ClaudeLinearParse *bool
	// ClaudeSubagentSources records the files that contributed to this full
	// parse. Sync keeps this local provenance with the archived messages.
	ClaudeSubagentSources []string
	// ClaudeRenameSeen preserves explicit title precedence when combining
	// transcripts, including a /rename command that cleared the title.
	ClaudeRenameSeen bool `json:"-"`
	// ClaudeMetaTitleOnly reports that SessionName came from a sibling
	// .meta.json sidecar rather than a transcript title record, so transcript
	// ai-title records keep precedence across subagent continuations.
	ClaudeMetaTitleOnly bool `json:"-"`

	// HasOpenClawStrippedNavigation reports that at least one SQLite
	// transcript_events row decoded from metadata-only navigation_json with
	// empty message or tool-result body content, so sync preserves previously
	// archived transcript content instead of overwriting it with placeholders.
	HasOpenClawStrippedNavigation bool `json:"has_openclaw_stripped_navigation,omitempty"`

	// OpenCodeRevertAt records the earliest timestamp of legacy v1 rows trimmed
	// by an OpenCode 2 committed revert, along with their message IDs and counts
	// so cutover reconciliation does not resurrect reverted turns or misattribute
	// reverted CLI turns to rescued API turns.
	OpenCodeRevertAt         time.Time           `json:"-"`
	OpenCodeRevertedMessages int                 `json:"-"`
	OpenCodeRevertedUsers    int                 `json:"-"`
	OpenCodeRevertedIDs      map[string]struct{} `json:"-"`
	// OpenCodeHasV2Projection reports that the source SQLite database contains
	// OpenCode 2's session_message projection table, distinguishing plain v1
	// databases from 1.18.25/2.0 databases during loose_psylocke migration.
	OpenCodeHasV2Projection bool `json:"-"`
	// OpenCodeHasSessionV2Table reports that the source SQLite database already
	// has OpenCode 2's session_v2 table (created by loose_psylocke before
	// copying individual session rows from session into session_v2).
	OpenCodeHasSessionV2Table bool `json:"-"`
	// OpenCodeHasLegacyTables reports that the source SQLite database still
	// contains the retained legacy v1 message and part tables, distinguishing
	// OpenCode's API-preserving migration (tables intact, zero legacy rows)
	// from destructive legacy table drops.
	OpenCodeHasLegacyTables bool `json:"-"`
	// OpenCodeHasLegacyRows and OpenCodeMaxLegacyAt report when a session_v2
	// row still has retained legacy v1 message rows on disk (even when some
	// legacy row is malformed) and the latest legacy message creation time.
	OpenCodeHasLegacyRows bool      `json:"-"`
	OpenCodeMaxLegacyAt   time.Time `json:"-"`
	// OpenCodeLegacySessionUpdatedAt records the legacy session.time_updated
	// timestamp when reading a session_v2 session whose legacy session table
	// is still present. OpenCode's v2 migration never modifies the legacy
	// session row, so an advance past the archived session timestamp indicates
	// pre-migration edits (such as CLI undos or API reverts) before migration.
	OpenCodeLegacySessionUpdatedAt time.Time `json:"-"`
	// OpenCodeHasLegacySessionMeta, OpenCodeLegacySessionTitle, and
	// OpenCodeLegacySessionDirectory record the normalized title and directory
	// from the retained legacy v1 session row (which OpenCode's v2 migration
	// never modifies), so post-migration renames in session_v2 are never
	// confused with pre-migration metadata changes.
	OpenCodeHasLegacySessionMeta   bool   `json:"-"`
	OpenCodeLegacySessionTitle     string `json:"-"`
	OpenCodeLegacySessionDirectory string `json:"-"`
	// OpenCodeLegacyMessageIDs records non-reverted message IDs still present
	// in the retained legacy message table for a session_v2 session, so
	// matching-ID part-degradation protection can preserve messages whose
	// step-finish or content parts were lost without resurrecting deleted rows.
	OpenCodeLegacyMessageIDs map[string]struct{} `json:"-"`
	// OpenCodeLegacyPartTimesMs records the creation timestamp (in unix ms,
	// floored by the owning message's creation time) of every retained legacy
	// part row on disk (before in-memory v2 revert trimming). Pre-295 archives
	// compare the surviving pre-archive part count against opencode-child:v1's
	// recorded part count to distinguish pre-migration CLI deletions from
	// mixed-session CLI appends before loose_psylocke.
	OpenCodeLegacyPartTimesMs []int64 `json:"-"`
	// OpenCodeLegacyAsstSummaries records the part shape of surviving legacy
	// assistant rows so pre-295 part-count checks can tell whether pre-cutoff
	// legacy assistant turns carried content or step-start parts independently
	// of v2 projection rows or post-cutoff replacements.
	OpenCodeLegacyAsstSummaries []OpenCodeLegacyAsstSummary `json:"-"`
	// OpenCodeLegacyZeroPartUserTimesMs records the creation timestamp (in unix
	// ms) of surviving legacy user message rows that currently have zero rows in
	// the legacy part table, so pre-295 missing-part checks do not mistake a
	// stripped surviving user text part for an undone turn.
	OpenCodeLegacyZeroPartUserTimesMs []int64 `json:"-"`
	// OpenCodeMigrationNoticeIDs records SourceUUIDs of system/synthetic rows
	// newly injected by OpenCode's v1-to-v2 migration (such as the tool-change
	// notice) that had no counterpart in the pre-migration v1 transcript.
	OpenCodeMigrationNoticeIDs map[string]struct{} `json:"-"`
	// OpenCodeSubtaskPromptIDs records SourceUUIDs of legacy v1 user rows
	// (and any attached rows) whose content came exclusively from subtask
	// parts. Pre-295 archives skipped subtask parts, so those rows were absent
	// from pre-295 MessageCount / UserMessageCount totals.
	OpenCodeSubtaskPromptIDs     map[string]struct{} `json:"-"`
	OpenCodeRevertedSubtaskMsgs  int                 `json:"-"`
	OpenCodeRevertedSubtaskUsers int                 `json:"-"`
	// OpenCodeProjectedIDs records message IDs loaded from session_message on a
	// pre-session_v2 mixed CLI/API session so usage-only archives preserve the
	// exact timestamps of zero-token /api/session prompts across migration.
	OpenCodeProjectedIDs map[string]struct{} `json:"-"`

	TotalOutputTokens    int
	PeakContextTokens    int
	HasTotalOutputTokens bool
	HasPeakContextTokens bool

	// UsageEvents carries parser-emitted aggregate usage rows for
	// agents whose session-level accounting is computed inline
	// (e.g. VSCode Copilot). The sync engine forwards these into
	// the usage_events table for catalog-based cost pricing.
	UsageEvents []ParsedUsageEvent

	// CaptureCoverage reports how much of a live-captured session's token
	// usage was seen. Only Codex cloud sessions with token records set it.
	CaptureCoverage *ParsedCaptureCoverage

	// PlanUsage is the session's latest plan usage report and outcome.
	// Only Codex cloud sessions set it. It is empty, meaning plan usage is
	// not checked yet, for a session with neither plan usage records nor
	// token records.
	PlanUsage *ParsedPlanUsage

	// SessionTotal is a usage total the agent recorded for the whole
	// session, such as Claude Code's cost-state. It overlaps the session's
	// usage rows, so it is stored apart from them and never summed with
	// them; see ParsedSessionTotal.
	SessionTotal *ParsedSessionTotal

	// CountsAuthoritative marks parsers that own MessageCount and
	// UserMessageCount even when they intentionally emit no transcript rows.
	CountsAuthoritative bool

	// AggregateTokenPresenceKnown marks session aggregate token
	// coverage as parser-owned and authoritative.
	AggregateTokenPresenceKnown bool `json:"-"`

	// ProjectSynthesizedByHermes marks Session.Project as synthesized by
	// the Hermes state-DB metadata ("hermes" / "hermes-<source>") rather
	// than a caller-supplied project hint, so fork relabels can rebrand
	// the producer name without touching explicit hints.
	ProjectSynthesizedByHermes bool `json:"-"`
}

// OpenCodeLegacyAsstSummary records the legacy part shape of one surviving
// OpenCode v1 assistant message row.
type OpenCodeLegacyAsstSummary struct {
	MessageID        string
	TimeCreatedMs    int64
	HasStepStart     bool
	HasContent       bool
	ContentPartCount int
	HasCost          bool
}

// ParsedToolCall holds a single tool invocation extracted from
// a message.
type ParsedToolCall struct {
	ToolUseID         string // tool_use block id from session data
	ToolName          string // raw name from session data
	Category          string // normalized: Read, Edit, Write, Bash, etc.
	InputJSON         string // raw JSON of the input object
	FilePath          string // resolved edit/write target path, when known natively
	SkillInvocation          // explicit skill call or inferred load, e.g. reading SKILL.md
	SubagentSessionID string // linked subagent session file (e.g. "agent-{task_id}")
	ResultEvents      []ParsedToolResultEvent
	// Rendering is the exact text, if any, the parser inlined into the
	// message content for this call. Storage policies that drop tool inputs
	// replace it verbatim, so it must match the content byte for byte.
	Rendering string
}

// ParsedToolCallPosition identifies one emitted tool-call occurrence by its
// stable normalized message ordinal and call index.
type ParsedToolCallPosition struct {
	MessageOrdinal int
	CallIndex      int
}

// ParsedToolCallUpdate carries result events for a tool call that was parsed
// before the current append-only chunk. TargetKnown is required for safe
// incremental application when a provider reuses call IDs.
type ParsedToolCallUpdate struct {
	ToolUseID      string
	MessageOrdinal int
	CallIndex      int
	TargetKnown    bool
	ResultEvents   []ParsedToolResultEvent
}

// ParsedMessageTokenUsageUpdate carries token metadata for an assistant
// message that was committed before the current append-only chunk. Codex
// emits a token_count record immediately after a late tool result, so the
// target assistant message may not be present in the incremental message
// slice even though its ordinal is known from the stored transcript.
type ParsedMessageTokenUsageUpdate struct {
	Ordinal          int
	TokenUsage       jsontext.Value
	ContextTokens    int
	OutputTokens     int
	HasContextTokens bool
	HasOutputTokens  bool
}

// ParsedToolResult holds metadata about a tool result block in a
// user message (the response to a prior tool_use).
type ParsedToolResult struct {
	ToolUseID     string
	Source        string
	Status        string
	ContentLength int
	ContentRaw    string // raw JSON of the content field; read it with DecodedContent
	// ContentText is the decoded content of a result the parser read as text,
	// such as a Claude tool output saved to a side file. It takes the place of
	// ContentRaw, which is then empty, so the text is never escaped into JSON
	// and decoded back out. An empty result always uses ContentRaw.
	ContentText string
	// PersistedOutputUnresolved is set, transiently and parse-time only, when
	// this block genuinely referenced a Claude or iCodeMate
	// persistedOutputPath side file that failed to resolve. It is never
	// derived from ContentRaw's shape, only from that resolution attempt.
	PersistedOutputUnresolved bool
}

// DecodedContent returns the result's display payload.
func (r ParsedToolResult) DecodedContent() string {
	return DecodedToolResultContent(r.ContentText, r.ContentRaw)
}

// DecodedToolResultContent returns text when a parser supplied the decoded
// content of a tool result, and otherwise decodes the raw JSON content.
func DecodedToolResultContent(text, raw string) string {
	if text != "" {
		return text
	}
	return DecodeContent(raw)
}

// ParsedToolResultEvent is a canonical chronological update attached
// to a tool call. Used for Codex subagent terminal status updates.
type ParsedToolResultEvent struct {
	// RawContentDigest is optional import metadata captured before sanitization.
	// Sync workers compute it before queuing large bodies for archive writes.
	RawContentDigest  []byte `json:"-"`
	ToolUseID         string
	AgentID           string
	SubagentSessionID string
	Source            string
	Status            string
	Content           string
	Timestamp         time.Time
}

// ParsedMessage holds a single extracted message.
//
// Usage contract: a native record that carries token usage always yields a
// message with that usage or a ParsedUsageEvent, never nothing. A record with
// no text, tool call, or tool result to show still keeps its usage as a hidden
// usage-only row: an assistant message with no content and IsSystem set, so
// the transcript hides it while usage and cost count its tokens. Build that row
// with UsageOnlyMessage.
type ParsedMessage struct {
	Images []MessageImage `json:"-"`

	CodexOrigin   CodexMessageOrigin `json:"-"`
	CodexImported bool               `json:"-"`
	Ordinal       int
	Role          RoleType
	Content       string
	// PriorContent is the text an earlier version of this parser stored for
	// the message, set only when it differs from Content. A re-import may
	// then update an archived row in place instead of refusing it as changed
	// history. It is never stored.
	PriorContent  string `json:"-"`
	DialogueText  *string
	ThinkingText  string // concatenated text of all thinking blocks; "" if none
	Timestamp     time.Time
	HasThinking   bool
	HasToolUse    bool
	IsSystem      bool
	ContentLength int
	DirectSkills  []SkillInvocation
	ToolCalls     []ParsedToolCall
	ToolResults   []ParsedToolResult

	Model           string
	ReasoningEffort string
	// ProviderID carries the billing identity for this response, including Codex
	// service tiers, Posit Assistant's "positai" service, or BYO "anthropic".
	ProviderID       string
	TokenUsage       jsontext.Value
	ContextTokens    int
	OutputTokens     int
	HasContextTokens bool
	HasOutputTokens  bool

	// ClaudeMessageID and ClaudeRequestID hold the provider's
	// per-response identifiers. Used for cross-file / cross-session
	// deduplication when summing token usage, matching ccusage's
	// `${messageId}:${requestId}` hash. Only populated by the
	// Claude parser; empty for all other agents.
	ClaudeMessageID string
	ClaudeRequestID string

	SourceType    string
	SourceSubtype string
	// PromptSource is the Claude Code per-entry prompt-origin marker
	// on user turns (e.g. "typed", "queued", "system", "sdk"); empty
	// on older transcripts that predate the field and for agents that
	// do not emit it.
	PromptSource string
	// ClaudeSDKOrigin records this line's SDK origin; merged queued prompts default to false.
	ClaudeSDKOrigin   bool `json:"-"`
	SourceUUID        string
	SourceParentUUID  string
	IsSidechain       bool
	IsCompactBoundary bool

	// ClaudeChannelOrigin limits preview unwrapping to channel entries.
	ClaudeChannelOrigin    bool `json:"-"`
	AntigravityTypedPrompt bool `json:"-"`

	// StopReason is the reason the assistant stopped generating
	// (Claude: "end_turn", "tool_use", "max_tokens", "stop_sequence";
	// other agents may use their own vocabulary or leave it empty).
	// Only populated for assistant messages where the parser sees
	// the field. Empty when unknown.
	StopReason string

	// TokenPresenceKnown marks per-message token coverage as
	// parser-owned and authoritative.
	TokenPresenceKnown bool `json:"-"`
}

// ParsedCaptureCoverage summarizes live token capture for one session:
// when the newest token record was observed and how many finished turns
// no token record covers.
type ParsedCaptureCoverage struct {
	LastCaptureAt   *time.Time
	UncapturedTurns int
}

// Subagent scopes of a ParsedSessionTotal: whether its figures include
// the usage of the session's subagent sessions.
const (
	SubagentScopeUnknown  = ""
	SubagentScopeIncluded = "included"
	SubagentScopeExcluded = "excluded"
)

// ParsedSessionTotal is a total the agent recorded for a whole session.
// It is a reconciliation value, not usage: it covers calls that also have
// their own usage rows, and with SubagentScope included it also covers the
// subagent sessions' rows. AgentsView stores it apart from usage rows and
// only shows it next to its own totals. A parser must set SubagentScope
// from producer evidence; leave it unknown otherwise.
type ParsedSessionTotal struct {
	Source        string
	SubagentScope string
	// Cost is the agent's own estimate for the session, nil when absent.
	Cost *money.Money
	// Incomplete reports that the agent could not price every model, so
	// Cost leaves some usage out.
	Incomplete bool
	Models     []ParsedSessionTotalModel
}

// ParsedSessionTotalModel is one model's share of a ParsedSessionTotal.
// OutputTokens includes ReasoningTokens; input counters are disjoint.
type ParsedSessionTotalModel struct {
	Model                    string
	InputTokens              int64
	OutputTokens             int64
	ReasoningTokens          int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	WebSearchRequests        int64
	Cost                     *money.Money
}

// ParsedPlanUsage is a session's plan usage: OpenAI's latest report of
// the thread's share of the plan's limits and its credits, and the newest
// outcome record written after that report. The report fields are empty
// when no row exists or a newer "counted under" outcome cleared them.
// Credits stay decimal strings as OpenAI sent them.
type ParsedPlanUsage struct {
	DataAsOf        *time.Time
	DataStatus      string
	UsageSource     string
	WeeklyPercent   *float64
	FiveHourPercent *float64
	Credits         *string
	Groups          []ParsedPlanUsageGroup
	Final           bool
	OutcomeKind     string
	OutcomeAt       *time.Time
	// CountedUnder is the usage root's session ID when this thread is a
	// descendant whose usage counts toward the root.
	CountedUnder string
}

// ParsedPlanUsageGroup is a plan usage row's figures for one model,
// reasoning effort, and speed.
type ParsedPlanUsageGroup struct {
	Model             string
	ReasoningEffort   string
	Speed             string
	ProductExperience string
	WeeklyPercent     *float64
	FiveHourPercent   *float64
	Credits           *string
}

// ParsedUsageEvent records session-level usage emitted by parsers
// when an agent exposes aggregate accounting instead of per-message
// token_usage rows.
//
// Every event is additive: usage reads sum it with the session's message
// rows and its other events. A total that already covers those rows must
// not be emitted as an event.
//
// Cost carries a cost the harness wrote itself; CostStatus says how much to
// trust it. usagefacts.CostStatusRecorded marks a harness estimate kept as
// evidence: it prices the row only when the catalog has no rate for Model,
// and a recorded $0 never does. Any other status makes Cost the row's price.
// A recorded cost for one message belongs on that message instead, through
// ParsedMessage.SetRecordedCost. An event with a Cost and no Model is stored
// under usagefacts.UnknownModel.
type ParsedUsageEvent struct {
	SessionID                string
	MessageOrdinal           *int
	Source                   string
	Model                    string
	ProviderID               string
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	ReasoningTokens          int
	Cost                     *money.Money
	CostStatus               string
	CostSource               string
	OccurredAt               string
	DedupKey                 string
}

// UsageOnlyMessage returns msg as the hidden usage-only row the
// ParsedMessage usage contract describes. Call it for a record that has
// nothing to show in the transcript. It reports false when msg carries no
// positive token count, so a record without usage is still dropped. The row
// keeps msg's identity, timestamp, model, and token fields and drops any
// thinking text, which a hidden row cannot show.
func UsageOnlyMessage(msg ParsedMessage) (ParsedMessage, bool) {
	if len(msg.TokenUsage) == 0 ||
		(msg.ContextTokens <= 0 && msg.OutputTokens <= 0) {
		return ParsedMessage{}, false
	}
	msg.Role = RoleAssistant
	msg.IsSystem = true
	msg.Content = ""
	msg.DialogueText = nil
	msg.ContentLength = 0
	msg.ThinkingText = ""
	msg.HasThinking = false
	msg.HasToolUse = false
	msg.ToolCalls = nil
	msg.ToolResults = nil
	return msg, true
}

// UncachedInput splits an inclusive prompt count for providers that report cache usage separately.
func UncachedInput(total, reads, writes int) int {
	if total < reads+writes {
		return total
	}
	return total - reads - writes
}

// AccumulateMessageTokenUsage rolls up explicit per-message token
// metadata into session totals without inferring presence from raw
// numeric values alone.
func AccumulateMessageTokenUsage(
	sess *ParsedSession,
	messages []ParsedMessage,
) {
	_ = AccumulateMessageTokenUsageContext(
		context.Background(), sess, messages,
	)
}

func AccumulateMessageTokenUsageContext(
	ctx context.Context,
	sess *ParsedSession,
	messages []ParsedMessage,
) error {
	sess.AggregateTokenPresenceKnown = true
	var snapshots usagefacts.ClaudeOutput
	for i, m := range messages {
		if err := ContextErrEvery(ctx, i); err != nil {
			return err
		}
		if m.HasOutputTokens {
			sess.HasTotalOutputTokens = true
			output := m.OutputTokens
			if m.ClaudeMessageID != "" {
				if snapshots == nil {
					snapshots = make(usagefacts.ClaudeOutput)
				}
				output = snapshots.Add(sess.ID, m.ClaudeMessageID, m.ClaudeRequestID,
					int(usagefacts.ClampPlausibleTokens(int64(output))))
			}
			sess.TotalOutputTokens += output
		}
		if m.HasContextTokens {
			sess.HasPeakContextTokens = true
			if m.ContextTokens > sess.PeakContextTokens {
				sess.PeakContextTokens = m.ContextTokens
			}
		}
	}
	return ctx.Err()
}

// ApplyUsageEventTokenTotals recomputes session token totals from the
// usage-event set whenever events exist. Callers must only use it when
// events are a superset of per-message token metadata — true for the
// Antigravity gen_metadata and Junie model-usage parsers. Deriving totals
// from events covers token-bearing steps without normalized messages
// (sidecar wins, undecodable rows) without double counting. Message-derived
// totals are kept where the events are silent.
//
// Peak context counts the full context window per event: fresh input
// plus cache-creation and cache-read tokens. That keeps event-derived
// session totals consistent with per-message ContextTokens attribution
// (input + cacheRead) from parsers whose events carry cache fields, such as
// Antigravity and Junie.
func ApplyUsageEventTokenTotals(
	sess *ParsedSession,
	events []ParsedUsageEvent,
) {
	totalOutput, hasOutput, peakContext, hasContext := UsageEventTokenAggregate(events)
	if hasOutput {
		sess.HasTotalOutputTokens = true
		sess.TotalOutputTokens = totalOutput
	}
	if hasContext {
		sess.HasPeakContextTokens = true
		sess.PeakContextTokens = peakContext
	}
}

// UsageEventTokenAggregate is the canonical event-derived token rollup:
// the sum of POSITIVE per-event output tokens and the peak per-event full
// context (input + cache-creation + cache-read) where that context is
// positive, each with a presence flag. It is the single source of truth
// shared by ApplyUsageEventTokenTotals (parser side) and the sync layer's
// post-sanitize aggregate reconciliation, so the two never drift: a value
// that did not contribute to the stored aggregate (zero or negative) is
// excluded on both sides, before and after clamping.
func UsageEventTokenAggregate(
	events []ParsedUsageEvent,
) (totalOut int, hasOut bool, peakCtx int, hasCtx bool) {
	totalOut, hasOut, peakCtx, hasCtx, _ = UsageEventTokenAggregateContext(
		context.Background(), events,
	)
	return
}

// UsageEventTokenAggregateContext is the bounded form of the canonical
// event-derived token rollup.
func UsageEventTokenAggregateContext(
	ctx context.Context, events []ParsedUsageEvent,
) (totalOut int, hasOut bool, peakCtx int, hasCtx bool, err error) {
	for _, ev := range events {
		if err = ctx.Err(); err != nil {
			return
		}
		if ev.OutputTokens > 0 {
			hasOut = true
			totalOut += ev.OutputTokens
		}
		context := ev.InputTokens +
			ev.CacheCreationInputTokens +
			ev.CacheReadInputTokens
		if context > 0 {
			hasCtx = true
			if context > peakCtx {
				peakCtx = context
			}
		}
	}
	err = ctx.Err()
	return
}

// InferTokenPresence determines whether context/output tokens were
// present in a provider payload. It starts from explicit boolean
// flags (and non-zero numeric values), then inspects tokenUsage JSON
// keys when available. This is the single source of truth for token
// presence inference across all storage backends.
func InferTokenPresence(
	tokenUsage []byte,
	contextTokens, outputTokens int,
	hasContext, hasOutput bool,
) (bool, bool) {
	hasContext = hasContext || contextTokens != 0
	hasOutput = hasOutput || outputTokens != 0

	if len(tokenUsage) == 0 {
		return hasContext, hasOutput
	}

	var payload map[string]jsontext.Value
	if err := json.Unmarshal(tokenUsage, &payload); err != nil {
		return hasContext, hasOutput
	}

	for key := range payload {
		switch key {
		case "input_tokens", "cache_creation_input_tokens",
			"cache_read_input_tokens", "input",
			"cached", "context_tokens":
			hasContext = true
		case "output_tokens", "output":
			hasOutput = true
		}
	}
	return hasContext, hasOutput
}

// TokenPresence reports whether context/output token fields were
// present in the provider payload. Falls back to raw token_usage
// key inspection when parser-specific flags were not populated.
func (m *ParsedMessage) TokenPresence() (bool, bool) {
	if m.TokenPresenceKnown {
		return m.HasContextTokens, m.HasOutputTokens
	}
	return InferTokenPresence(
		m.TokenUsage, m.ContextTokens, m.OutputTokens,
		m.HasContextTokens, m.HasOutputTokens,
	)
}

// AggregateTokenPresence reports whether aggregate session token
// metrics were present. This preserves explicit flags and falls
// back to non-zero aggregates for providers like Kimi that only
// expose truthful session-level totals in current Task 1 paths.
func (s *ParsedSession) AggregateTokenPresence() (bool, bool) {
	if s.AggregateTokenPresenceKnown {
		return s.HasTotalOutputTokens, s.HasPeakContextTokens
	}

	return s.HasTotalOutputTokens || s.TotalOutputTokens > 0,
		s.HasPeakContextTokens || s.PeakContextTokens > 0
}

// TokenCoverage reports the truthful aggregate/session coverage
// after combining session-level aggregate presence with per-message
// token presence.
func (s *ParsedSession) TokenCoverage(
	msgs []ParsedMessage,
) (bool, bool) {
	hasTotal, hasPeak, _ := s.TokenCoverageContext(
		context.Background(), msgs,
	)
	return hasTotal, hasPeak
}

// TokenCoverageContext reports aggregate coverage while allowing bounded
// transcript preparation to stop between messages.
func (s *ParsedSession) TokenCoverageContext(
	ctx context.Context, msgs []ParsedMessage,
) (bool, bool, error) {
	hasTotal, hasPeak := s.AggregateTokenPresence()
	for _, m := range msgs {
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		msgHasCtx, msgHasOut := m.TokenPresence()
		hasTotal = hasTotal || msgHasOut
		hasPeak = hasPeak || msgHasCtx
	}
	return hasTotal, hasPeak, ctx.Err()
}

// ParseResult pairs a parsed session with its messages.
type ParseResult struct {
	Session     ParsedSession
	Messages    []ParsedMessage
	UsageEvents []ParsedUsageEvent
	// ChatGPTOmittedReplies retain original ordinals so re-import can align
	// with empty replies that earlier parsers stored.
	ChatGPTOmittedReplies []ParsedMessage `json:"-"`
	// ChatGPTUnvoiced holds what imports saved before voice transcripts
	// were read; nil when the chat has none.
	ChatGPTUnvoiced *ParseResult `json:"-"`
	// Checkpoint is opaque provider continuation state (a parser
	// checkpoint) that the sync engine persists after this result's
	// session rows commit, so later appends can resume without rescanning
	// the transcript prefix. Empty for providers without checkpoints.
	Checkpoint []byte
	// CheckpointHashState is the resumable SHA-256 state covering the
	// parsed snapshot [0, Session.File.Size), captured on the same read
	// pass as the parse. CheckpointAnchorDigest is the digest of the
	// snapshot's trailing anchor window. Both are empty for providers
	// without single-pass hashing; the engine persists them with the
	// checkpoint so it never re-reads the source after a full parse.
	CheckpointHashState    []byte
	CheckpointAnchorDigest string
	// ReplacesStored marks a single-file parse whose messages replace the
	// stored transcript instead of appending to it (ParseOutcome.ForceReplace).
	ReplacesStored bool `json:"-"`
}

// PromoteParentlessWorker classifies workers without an existing parent or relationship.
func PromoteParentlessWorker(parent string, rel RelationshipType, worker bool) RelationshipType {
	if parent == "" && rel == RelNone && worker {
		return RelSubagent
	}
	return rel
}

// InferRelationshipTypes sets RelationshipType on results that have
// a ParentSessionID but no explicit type. Sessions with an "agent-"
// prefix are subagents; others are continuations.
func InferRelationshipTypes(results []ParseResult) {
	for i := range results {
		if results[i].Session.ParentSessionID == "" {
			continue
		}
		if results[i].Session.RelationshipType != RelNone {
			continue
		}
		if strings.HasPrefix(results[i].Session.ID, "agent-") {
			results[i].Session.RelationshipType = RelSubagent
		} else {
			results[i].Session.RelationshipType = RelContinuation
		}
	}
}

func CompactBoundary(summary string, timestamp time.Time) ParsedMessage {
	return ParsedMessage{
		Role:              RoleAssistant,
		Content:           summary,
		ContentLength:     len(summary),
		Timestamp:         timestamp,
		IsSystem:          true,
		SourceType:        "system",
		SourceSubtype:     "compact_boundary",
		IsCompactBoundary: true,
	}
}
