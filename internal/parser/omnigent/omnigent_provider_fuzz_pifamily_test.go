package omnigent

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzOmnigent = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOmnigent,
	Place:      placeOmnigentFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "omnigent/message_user.json", Want: "do the thing"},
		{File: "omnigent/function_call.json", Want: `{"command": "pwd"}`},
	},
}

// placeOmnigentFuzzInput builds a chat.db with the older supported schema
// and one conversation whose items all carry data as their JSON payload, one
// item per decoded type, so every item decoder sees the input.
func placeOmnigentFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	db := fuzztest.OpenSQLiteFile(t, filepath.Join(root, omnigentDBName))
	defer db.Close()
	execOmnigentDDL(t, db, omnigentSplitGenDDL)
	_, err := db.ExecContext(t.Context(), `INSERT INTO alembic_version VALUES ('fuzz')`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, created_at, updated_at, title, parent_conversation_id,
		 root_conversation_id)
		VALUES ('conv_root', 1783716327, 1783718231, 'fuzz', '', 'conv_root')`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO omnigent_conversation_metadata
		(id, kind, sub_agent_name, workspace, git_branch, session_usage)
		VALUES ('conv_root', 1, '', '/work/proj', 'main', '')`)
	require.NoError(t, err)
	for pos, typeName := range []string{
		omnigentTypeMessage, omnigentTypeFuncCall, omnigentTypeFuncOutput,
		omnigentTypeReasoning, omnigentTypeError,
	} {
		_, err := db.ExecContext(t.Context(), `INSERT INTO conversation_items
			(conversation_id, id, position, type, data, search_text)
			VALUES ('conv_root', ?, ?, ?, ?, 'fuzz')`,
			"item_"+typeName, pos, omnigentItemTypeCode[typeName], string(data))
		require.NoError(t, err)
	}
}

func FuzzProviderOmnigent(f *testing.F) { fuzztest.Run(f, fuzzOmnigent) }
