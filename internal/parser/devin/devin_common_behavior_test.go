package devin

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestDevinWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"working_directory":"/work/project "}`)))
	assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"workspace_dirs":[{"root_path":"/work/project "}]}`)))
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: "session", WorkingDirectory: path}, `{"steps":[{"step_id":"a","source":"user","message":"hello"}]}`)
	session, _, err := parseDevinSession(t.Context(), dbPath, "session", "local")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, path, session.Cwd)
}

func TestDevinRetainsDialogueProjection(t *testing.T) {
	message, ok := parseDevinStep(t.Context(), "dialogue", gjson.Parse(`{"source":"agent","message":`+parsertest.DialogueBlocks+`}`), 0, "")
	require.True(t, ok)
	stored, ok, err := parseDevinDBMessageNode(t.Context(), "dialogue", devinMessageNodeRow{ChatMessage: `{"role":"assistant","content":` + parsertest.DialogueBlocks + `}`}, 0, "")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, message.DialogueText, stored.DialogueText)

	parsertest.CheckDialogueText(t, message)
}
