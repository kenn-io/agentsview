package codebuddy

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

const codeBuddyFuzzSessionDir = "history/ws_hash/conv_1"

// A CodeBuddy session is an index.json manifest naming one JSON file
// per message. The input is the first message file, the untrusted
// transcript content; the manifest and a reply stay fixed.
var fuzzCodeBuddy = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCodeBuddy,
	Path:       codeBuddyFuzzSessionDir + "/messages/m1.json",
	Companions: map[string]string{
		codeBuddyFuzzSessionDir + "/index.json": `{"messages":[{"id":"m1"},{"id":"m2"}]}`,
		codeBuddyFuzzSessionDir + "/messages/m2.json": `{"role":"assistant",` +
			`"createdAt":"2026-08-03T09:00:09.000Z",` +
			`"message":{"content":[{"type":"text","text":"Done."}]}}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "codebuddy/user_message.json", Want: "Add a health check endpoint"},
		{File: "codebuddy/assistant_tool_call.json", Want: "server/routes.go"},
	},
}

func FuzzProviderCodeBuddy(f *testing.F) { fuzztest.Run(f, fuzzCodeBuddy) }
