package positassistant

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// providerFuzzPositAssistantTree is a conversation.json message tree whose
// active branch reads lm-messages 0 through 5 and whose abandoned branch
// reads 6, so the fuzzed lm-messages.jsonl is walked as Posit Assistant
// walks it.
const providerFuzzPositAssistantTree = `{"schemaVersion":"3",` +
	`"root":{"id":"11111111","title":"Sales data loading","timestamp":1735689600000,` +
	`"metadata":{"kind":"main","modeState":{},"gitBranch":"main"}},` +
	`"messages":[` +
	`{"id":"m1","parentId":"11111111","isActive":true,"lmMessageIds":[0],"timestamp":1735689600000},` +
	`{"id":"m2","parentId":"m1","isActive":true,"lmMessageIds":[1,2,3],"timestamp":1735689610000},` +
	`{"id":"m3","parentId":"m2","isActive":true,"lmMessageIds":[4],"timestamp":1735689630000},` +
	`{"id":"m4","parentId":"m3","isActive":true,"lmMessageIds":[5],"timestamp":1735689640000},` +
	`{"id":"m5","parentId":"m3","isActive":false,"lmMessageIds":[6],"timestamp":1735689650000}` +
	`],"files":[]}`

var fuzzPositAssistant = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPositAssistant,
	Path:       "a1b2c3d4/11111111/lm-messages.jsonl",
	Companions: map[string]string{
		"a1b2c3d4/11111111/conversation.json": providerFuzzPositAssistantTree,
	},
	Seeds: []fuzztest.Seed{
		{
			File: "posit-assistant/workspaces/a1b2c3d4/11111111/lm-messages.jsonl",
			Want: "How do I load the sales data?",
		},
		{
			File: "posit-assistant/workspaces/default/33333333/lm-messages.jsonl",
			Want: "Hi! How can I help?",
		},
	},
}

func FuzzProviderPositAssistant(f *testing.F) { fuzztest.Run(f, fuzzPositAssistant) }
