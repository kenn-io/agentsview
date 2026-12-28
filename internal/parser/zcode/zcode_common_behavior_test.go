package zcode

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

func TestZCodeParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fixture := newZCodeTestFixture(t)
	fixture.insertSession(
		t, "session-ctx", "/workspace/app", "Canceled",
		"2026-07-06T13:00:00Z", "2026-07-06T13:01:00Z", "", "",
	)
	fixture.insertMessage(t, "m1", "session-ctx", "2026-07-06T13:00:01Z", `{"role":"user"}`)
	fixture.insertPart(t, "p1", "m1", "session-ctx",
		`{"type":"text","text":"Please fix this"}`)

	result, err := parseZCodeSession(ctx, fixture.DBPath, "session-ctx", "testmachine", false)
	require.Error(t, err, "canceled context must abort zcode parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestZCodeSQLiteReadModes(t *testing.T) {
	parsertest.CheckSQLiteReadModes(t, NewProviderFactory, parser.AgentZCode, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		fixture := newZCodeTestFixture(t)
		database, dbPath = fixture.database, fixture.DBPath
		insert = func() {
			fixture.insertSession(t, "wal-session", "/work/app", "WAL session",
				1700000000, 1700000001, "", "")
			fixture.insertMessage(t, "m1", "wal-session", 1700000000, `{"role":"user"}`)
			fixture.insertPart(t, "p1", "m1", "wal-session", `{"type":"text","text":"WAL session"}`)
		}
		return database, dbPath, insert
	})
}

func TestZCodeHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	parsertest.CheckHostedSkillNames(t, func(ctx context.Context, path string) string {
		call, ok := zcodeParseToolCall(ctx, gjson.Parse(
			`{"id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}`,
		))
		require.True(t, ok)
		return call.SkillName
	})
}
