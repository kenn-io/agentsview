package db_test

import (
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/require"
)

func TestSearchKeptHistoryToken(t *testing.T) {
	cases := []struct {
		name, setup, query string
		wantChange         bool
	}{
		{"listed column", "", `UPDATE sessions SET project='new' WHERE id='session'`, true},
		{"unlisted column", "", `UPDATE sessions SET health_score=42 WHERE id='session'`, false},
		{"image", `INSERT INTO image_text_occurrences(session_id,image_index,image_hash) VALUES('session',0,'hash')`, `INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text) VALUES('hash','processor','provider','model','revision','text')`, true},
		{"session insert", "", `INSERT INTO sessions(id,project,agent,machine) VALUES('other','project','agent','machine')`, true},
		{"session delete", "", `DELETE FROM sessions WHERE id='session'`, true},
		{"old writer", "", `UPDATE sessions SET session_name='needlename' WHERE id='session'`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := coretest.Open(t)
			ctx := t.Context()
			coretest.InsertSession(t, d, "session", "project")
			if tc.name == "old writer" {
				const name = "trg_sessions_usage_change_update"
				creates := db.UsageChangeJournalTriggerSQL
				start := strings.Index(creates, "CREATE TRIGGER "+name+" ")
				require.GreaterOrEqual(t, start, 0)
				end := strings.Index(creates[start:], "END;\n")
				require.GreaterOrEqual(t, end, 0)
				older := strings.ReplaceAll(creates[start:start+end+len("END;\n")], db.SearchTokenSQLForTest, "")
				_, err := d.Writer().ExecContext(ctx, "DROP TRIGGER IF EXISTS "+name+";\n"+older)
				require.NoError(t, err)
			}
			if tc.setup != "" {
				_, err := d.Writer().ExecContext(ctx, tc.setup)
				require.NoError(t, err)
			}
			var before, after string
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&before))
			_, err := d.Writer().ExecContext(ctx, tc.query)
			require.NoError(t, err)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&after))
			if tc.wantChange {
				require.NotEqual(t, before, after)
			} else {
				require.Equal(t, before, after)
			}
		})
	}
}
