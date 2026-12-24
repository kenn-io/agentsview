package parser

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/zstdframe"
)

// Fuzz targets for the providers that reuse or resemble the Claude and
// Codex transcript formats, plus the JSONL and JSON families that ship
// beside them.

const (
	coworkFuzzSessionDir     = "org/ws/local_50000000-0000-4000-8000-000000000001"
	coworkFuzzCLISessionID   = "c0000000-0000-4000-8000-000000000001"
	codeBuddyFuzzSessionDir  = "history/ws_hash/conv_1"
	kimiFuzzWorkspaceDir     = "wd_app_057f5c09ee3f"
	codexCloudFuzzMirrorPath = "account-key/thread-a.jsonl.zstd"
)

var fuzzOpenClaude = providerFuzzTarget{
	newFactory: NewOpenClaudeProviderFactory,
	agent:      AgentOpenClaude,
	path:       "-home-user-code-app/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "claude/valid_session.jsonl", want: "Fix the login bug"},
		{file: "claude/tool_call_pending.jsonl", want: "Read auth.ts"},
	},
}

// Cowork finds a transcript only through its local_<uuid>.json
// metadata file, whose cliSessionId names the transcript.
var fuzzCowork = providerFuzzTarget{
	newFactory: NewCoworkProviderFactory,
	agent:      AgentCowork,
	path: coworkFuzzSessionDir + "/.claude/projects/-sessions-demo/" +
		coworkFuzzCLISessionID + ".jsonl",
	companions: map[string]string{
		coworkFuzzSessionDir + ".json": `{"sessionId":"local_50000000-0000-4000-8000-000000000001",` +
			`"cliSessionId":"` + coworkFuzzCLISessionID + `","title":"Demo session",` +
			`"userSelectedFolders":["/home/user/code/app"]}`,
	},
	seeds: []providerFuzzSeed{
		{file: "claude/valid_session.jsonl", want: "Fix the login bug"},
		{file: "claude/tool_call_pending.jsonl", want: "Read auth.ts"},
	},
}

var fuzzTraeX = providerFuzzTarget{
	newFactory: NewTraeXProviderFactory,
	agent:      AgentTraeX,
	path:       claudeFamilyFuzzRollout,
	seeds: []providerFuzzSeed{
		{file: "traex/history_mutation_session.jsonl", want: "Inspect the parser."},
		{file: "traex/rollout_subagent.jsonl", want: "Explore the parser package."},
	},
}

var fuzzAugureCode = providerFuzzTarget{
	newFactory: NewAugureCodeProviderFactory,
	agent:      AgentAugureCode,
	path:       claudeFamilyFuzzRollout,
	seeds: []providerFuzzSeed{
		{file: "augure/rollout_session.jsonl", want: "Summarize the provider facade."},
		{file: "codex/function_calls.jsonl", want: "Run the tests"},
	},
}

var fuzzInterpreter = providerFuzzTarget{
	newFactory: NewOpenInterpreterProviderFactory,
	agent:      AgentInterpreter,
	path:       claudeFamilyFuzzRollout,
	seeds: []providerFuzzSeed{
		{file: "openinterpreter/rollout_session.jsonl", want: "List the notes directory."},
		{file: "codex/standard_session.jsonl", want: "Add rate limiting"},
	},
}

// Codex cloud mirrors are JSON lines inside zstd frames. Compressing
// the input here keeps the fuzzer on the record parser instead of the
// zstd decoder.
var fuzzCodexCloud = providerFuzzTarget{
	newFactory: NewCodexCloudProviderFactory,
	agent:      AgentCodexCloud,
	place: func(t *testing.T, root string, data []byte) {
		t.Helper()
		frame, err := zstdframe.EncodeFrame(data)
		require.NoError(t, err)
		writeProviderFuzzFile(t,
			filepath.Join(root, filepath.FromSlash(codexCloudFuzzMirrorPath)), frame)
	},
	seeds: []providerFuzzSeed{
		{file: "codex-cloud/thread_session.jsonl", want: "Make the integration tests pass"},
	},
}

var fuzzCommandCode = providerFuzzTarget{
	newFactory: NewCommandCodeProviderFactory,
	agent:      AgentCommandCode,
	path:       "home-user-code-app/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "commandcode/v2_session.jsonl", want: "Inspect the server logs for startup errors"},
		{file: "commandcode/v3_session.jsonl", want: "Find why the build is slow"},
	},
}

var fuzzQwen = providerFuzzTarget{
	newFactory: NewQwenProviderFactory,
	agent:      AgentQwen,
	path:       "-home-user-code-app/chats/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "qwen/session.jsonl", want: "Find the failing test in the parser"},
	},
}

var fuzzIflow = providerFuzzTarget{
	newFactory: NewIflowProviderFactory,
	agent:      AgentIflow,
	path:       "app/session-" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "iflow/session-small.jsonl", want: "Show the version in the about page"},
		{file: "iflow/session-5de701fc-7454-4858-a249-95cac4fd3b51.jsonl", want: "DOCKER_API_VERSION"},
	},
}

var fuzzQoder = providerFuzzTarget{
	newFactory: NewQoderProviderFactory,
	agent:      AgentQoder,
	path:       "-home-user-code-app/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "qoder/session.jsonl", want: "Rename the config loader"},
		{file: "claude/valid_session.jsonl", want: "Fix the login bug"},
	},
}

var fuzzWorkBuddy = providerFuzzTarget{
	newFactory: NewWorkBuddyProviderFactory,
	agent:      AgentWorkBuddy,
	path:       "app/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "workbuddy/session.jsonl", want: "Check which directory uses the most disk"},
	},
}

// The settings.json sidecar stays fixed so the aggregate usage path runs
// against every fuzzed transcript.
var fuzzFactory = providerFuzzTarget{
	newFactory: NewFactoryProviderFactory,
	agent:      AgentFactory,
	path:       "-home-user-code-app/" + claudeFamilyFuzzUUID + ".jsonl",
	companions: map[string]string{
		"-home-user-code-app/" + claudeFamilyFuzzUUID + factorySettingsSuffix: `{"model":"claude-fable-5","providerLock":"anthropic","tokenUsage":{"inputTokens":10,"outputTokens":5}}`,
	},
	seeds: []providerFuzzSeed{
		{
			file: "factory/-home-dev-workspace-demo-app/0f9c1c2e-6f7d-4b3a-9c2e-1a2b3c4d5e6f.jsonl",
			want: "Add exponential backoff to fetchWithRetry",
		},
	},
}

// A CodeBuddy session is an index.json manifest naming one JSON file
// per message. The input is the first message file, the untrusted
// transcript content; the manifest and a reply stay fixed.
var fuzzCodeBuddy = providerFuzzTarget{
	newFactory: NewCodeBuddyProviderFactory,
	agent:      AgentCodeBuddy,
	path:       codeBuddyFuzzSessionDir + "/messages/m1.json",
	companions: map[string]string{
		codeBuddyFuzzSessionDir + "/index.json": `{"messages":[{"id":"m1"},{"id":"m2"}]}`,
		codeBuddyFuzzSessionDir + "/messages/m2.json": `{"role":"assistant",` +
			`"createdAt":"2026-08-03T09:00:09.000Z",` +
			`"message":{"content":[{"type":"text","text":"Done."}]}}`,
	},
	seeds: []providerFuzzSeed{
		{file: "codebuddy/user_message.json", want: "Add a health check endpoint"},
		{file: "codebuddy/assistant_tool_call.json", want: "server/routes.go"},
	},
}

// No run-state.json companion: its agentType is what turns a session
// into Freebuff, which would fail the agent invariant by design.
var fuzzCodebuff = providerFuzzTarget{
	newFactory: NewCodebuffProviderFactory,
	agent:      AgentCodebuff,
	path:       "app/chats/2026-07-15T20-01-32.065Z/chat-messages.json",
	seeds: []providerFuzzSeed{
		{file: "codebuff/chat-messages.json", want: "Add input validation to the signup form"},
	},
}

// IcodeMate has two storage families. This target drives the terminal
// CLI's Claude-format projects root; the VS Code extension's OpenCode
// storage shares the OpenCode format parser.
var fuzzIcodemate = providerFuzzTarget{
	newFactory: NewIcodemateProviderFactory,
	agent:      AgentIcodemate,
	path:       "app/" + claudeFamilyFuzzUUID + ".jsonl",
	seeds: []providerFuzzSeed{
		{file: "claude/valid_session.jsonl", want: "Fix the login bug"},
		{file: "claude/tool_call_pending.jsonl", want: "Read auth.ts"},
	},
}

var fuzzKimi = providerFuzzTarget{
	newFactory: NewKimiProviderFactory,
	agent:      AgentKimi,
	path:       kimiFuzzWorkspaceDir + "/session_" + claudeFamilyFuzzUUID + "/agents/main/wire.jsonl",
	seeds: []providerFuzzSeed{
		{file: "kimi/wire_session.jsonl", want: "List the Go files in this module"},
		{file: "kimi-work/wire_session.jsonl", want: "Summarize the meeting notes file"},
	},
}

// Kimi Work only reads conv-* session directories.
var fuzzKimiWork = providerFuzzTarget{
	newFactory: NewKimiWorkProviderFactory,
	agent:      AgentKimiWork,
	path:       kimiFuzzWorkspaceDir + "/conv-" + claudeFamilyFuzzUUID + "/agents/main/wire.jsonl",
	seeds: []providerFuzzSeed{
		{file: "kimi-work/wire_session.jsonl", want: "Summarize the meeting notes file"},
		{file: "kimi/wire_session.jsonl", want: "List the Go files in this module"},
	},
}

func FuzzProviderOpenClaude(f *testing.F) { fuzzProvider(f, fuzzOpenClaude) }

func FuzzProviderCowork(f *testing.F) { fuzzProvider(f, fuzzCowork) }

func FuzzProviderTraeX(f *testing.F) { fuzzProvider(f, fuzzTraeX) }

func FuzzProviderAugureCode(f *testing.F) { fuzzProvider(f, fuzzAugureCode) }

func FuzzProviderOpenInterpreter(f *testing.F) { fuzzProvider(f, fuzzInterpreter) }

func FuzzProviderCodexCloud(f *testing.F) { fuzzProvider(f, fuzzCodexCloud) }

func FuzzProviderCommandCode(f *testing.F) { fuzzProvider(f, fuzzCommandCode) }

func FuzzProviderQwen(f *testing.F) { fuzzProvider(f, fuzzQwen) }

func FuzzProviderIFlow(f *testing.F) { fuzzProvider(f, fuzzIflow) }

func FuzzProviderQoder(f *testing.F) { fuzzProvider(f, fuzzQoder) }

func FuzzProviderWorkBuddy(f *testing.F) { fuzzProvider(f, fuzzWorkBuddy) }

func FuzzProviderFactory(f *testing.F) { fuzzProvider(f, fuzzFactory) }

func FuzzProviderCodeBuddy(f *testing.F) { fuzzProvider(f, fuzzCodeBuddy) }

func FuzzProviderCodebuff(f *testing.F) { fuzzProvider(f, fuzzCodebuff) }

func FuzzProviderIcodeMate(f *testing.F) { fuzzProvider(f, fuzzIcodemate) }

func FuzzProviderKimi(f *testing.F) { fuzzProvider(f, fuzzKimi) }

func FuzzProviderKimiWork(f *testing.F) { fuzzProvider(f, fuzzKimiWork) }
