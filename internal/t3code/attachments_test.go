package t3code_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/t3code"
	"go.kenn.io/agentsview/internal/t3code/t3test"
)

func TestSessionAttachmentIDs(t *testing.T) {
	shared := strings.Repeat("a", 80)
	path := t3test.Write(t, t.TempDir(),
		t3test.Row{ThreadID: shared + "1", Driver: "claudeAgent", NativeID: native, Attachments: []string{"claude"}},
		t3test.Row{ThreadID: shared + "2", Driver: "claudeAgent", NativeID: "6e7a1c90-aaaa-4bbb-8ccc-ddddeeeeffff", Attachments: []string{"other"}},
		t3test.Row{ThreadID: "codex", Driver: "codex", NativeID: native, Attachments: []string{"codex"}},
		t3test.Row{ThreadID: "agy", Driver: "antigravity", NativeID: native, Attachments: []string{"agy"}},
	)
	for _, tc := range []struct {
		agent    parser.AgentType
		id, want string
	}{
		{parser.AgentClaude, native, "claude"}, {parser.AgentClaude, native + "-91c64df8-0076-4a64-baab-df009db08a11", "claude"}, {parser.AgentCodex, "codex:" + native, "codex"}, {parser.AgentAntigravityCLI, "antigravity-cli:" + native, "agy"},
	} {
		got, err := t3code.SessionAttachmentIDs(t.Context(), path, tc.id, tc.agent)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{tc.want: true}, got)
	}
	got, err := t3code.SessionAttachmentIDs(t.Context(), filepath.Join(t.TempDir(), "missing"), native, parser.AgentClaude)
	require.NoError(t, err)
	assert.Empty(t, got)
}
