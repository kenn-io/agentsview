package freebuff

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzFreebuffDesktop = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentFreebuffDesktop,
	Place:      placeFreebuffDesktopFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "freebuff-desktop/parts.json", Want: "List the notes."},
	},
}

func FuzzProviderFreebuffDesktop(f *testing.F) { fuzztest.Run(f, fuzzFreebuffDesktop) }

func placeFreebuffDesktopFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	newFreebuffDesktopTestStore(t, root, "demo").write(t, freebuffDesktopTestThread{
		ID: "demo-thread", CreatedAt: freebuffDesktopTestTS, UpdatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "user", Parts: string(data), TS: freebuffDesktopTestTS,
		}},
	})
}
