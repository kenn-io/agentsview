package windsurf

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestWindsurfStreamsLargeArchives(t *testing.T) {
	const sessions = 5
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", parser.WindsurfStateDBName)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	chat := windsurfChatData{Tabs: make([]windsurfChatTab, 0, sessions)}
	for i := range sessions {
		chat.Tabs = append(chat.Tabs, windsurfChatTab{
			TabID:   jsonutil.StrictString(fmt.Sprintf("session-%03d", i)),
			Bubbles: []windsurfChatBubble{{Type: "user", Text: "hello"}},
		})
	}
	payload, err := json.Marshal(chat)
	require.NoError(t, err)
	writeWindsurfStateDB(t, dbPath, string(payload))
	provider, ok := newTestProvider(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckStreamsLargeArchive(t, provider, sessions, 2)
}

func TestWindsurfReconciliationCacheAvoidsPerMemberRescans(t *testing.T) {
	const sessions = 5
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", parser.WindsurfStateDBName)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	chat := windsurfChatData{Tabs: make([]windsurfChatTab, 0, sessions)}
	for i := range sessions {
		chat.Tabs = append(chat.Tabs, windsurfChatTab{
			TabID: jsonutil.StrictString(fmt.Sprintf("session-%03d", i)),
			Bubbles: []windsurfChatBubble{
				{Type: "user", Text: "hello"},
				{Type: "assistant", Text: "world"},
			},
		})
	}
	payload, err := json.Marshal(chat)
	require.NoError(t, err)
	writeWindsurfStateDB(t, dbPath, string(payload))
	provider, ok := newTestProvider(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckSharedContainerScannedOnce(t, provider, sessions)
}

func TestWindsurfReadsHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	root, _ := windsurfProviderFixture(t, strings.Replace(
		windsurfVSCodeSessionJSON("s1", "cut HALF", "answer"), "HALF", `\ud83d`, 1))
	provider, ok := newTestProvider(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}, Machine: "m"})
	require.True(t, ok)
	parsertest.CheckReadsHalfSurrogatePair(t, provider)
}
