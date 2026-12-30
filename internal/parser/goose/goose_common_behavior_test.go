package goose

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestGooseParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fixture := newGooseTestFixture(t)
	fixture.insertSession(t, "child", "Auth review", "main_session", "")
	fixture.insertMessage(t, "child", "user", `[
		{"type":"text","text":"Inspect the authentication flow.","annotations":[]}
	]`, 1_700_000_000)

	result, err := parseGooseSession(ctx, fixture.dbPath, "child", "testmachine", false)
	require.Error(t, err, "canceled context must abort goose parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestGooseSQLiteReadModes(t *testing.T) {
	parsertest.CheckSQLiteReadModes(t, NewProviderFactory, parser.AgentGoose, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		fixture := newGooseTestFixture(t)
		database, dbPath = fixture.database, fixture.dbPath
		insert = func() {
			fixture.insertSession(t, "wal-session", "WAL session", "user", "")
			fixture.insertMessage(t, "wal-session", "user", `[{"type":"text","text":"WAL session"}]`, 1700000000)
		}
		return database, dbPath, insert
	})
}

func TestGooseHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	parsertest.CheckHostedSkillNames(t, func(ctx context.Context, path string) string {
		call, ok := gooseParseToolCall(ctx, gjson.Parse(
			`{"id":"call-1","toolCall":{"status":"success","value":{"name":"Read","arguments":{"file_path":`+strconv.Quote(path)+`}}}}`,
		))
		require.True(t, ok)
		return call.SkillName
	})
}
