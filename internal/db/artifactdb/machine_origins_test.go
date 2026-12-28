package artifactdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
)

const (
	testLocalInstallation  = "0123456789abcdef0123456789abcdef"
	testRemoteInstallation = "fedcba9876543210fedcba9876543210"
)

// The change stream names each session's origin, so recording or changing a
// host's origin publishes that host's sessions again. An unchanged record
// publishes nothing.
func TestRemoteMachineOriginRepublishesHostSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	_, err := d.RawWriter().ExecContext(ctx, `
		INSERT INTO sessions(id,project,machine,agent,message_count,started_at) VALUES
		('devbox~a','project','devbox','claude',1,'2026-07-28T10:00:00Z'),
		('other~b','project','other','claude',1,'2026-07-28T10:00:00Z')`)
	require.NoError(t, err)
	revision := func(id string) int64 {
		var rev int64
		err := d.Reader().QueryRowContext(ctx,
			`SELECT COALESCE((SELECT revision FROM conversation_session_changes WHERE session_id=?),0)`, id).Scan(&rev)
		require.NoError(t, err)
		return rev
	}

	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "devbox", testRemoteInstallation))
	first := revision("devbox~a")
	assert.Positive(t, first)
	assert.Zero(t, revision("other~b"))

	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "devbox", testRemoteInstallation))
	assert.Equal(t, first, revision("devbox~a"))

	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "devbox", "00000000000000000000000000000001"))
	assert.Greater(t, revision("devbox~a"), first)
}

// Readers page the change stream by revision. Republishing more sessions
// than one page holds must still deliver each of them exactly once.
func TestRemoteMachineOriginRepublishesAcrossChangeStreamPages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	_, err := conversationdb.New(d.DB).EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	hostSessions := conversationdb.ChangeStreamPageSize + 7
	for i := range hostSessions {
		require.NoError(t, d.UpsertSession(ctx, db.Session{
			ID: fmt.Sprintf("devbox~%04d", i), Project: "project", Machine: "devbox", Agent: "claude",
		}))
	}
	var cache conversationdb.ChangeStreamUsageCache
	cursor := ""
	for {
		batch, err := conversationdb.New(d.DB).ReadChangeStream(ctx, cursor, &cache)
		require.NoError(t, err)
		cursor = batch.To
		if !batch.More {
			break
		}
	}

	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "devbox", testRemoteInstallation))

	delivered := map[string]int{}
	for {
		batch, err := conversationdb.New(d.DB).ReadChangeStream(ctx, cursor, &cache)
		require.NoError(t, err)
		for _, session := range batch.Sessions {
			delivered[session.SessionID]++
			require.NotNil(t, session.MachineID)
			assert.Equal(t, testRemoteInstallation, *session.MachineID)
		}
		cursor = batch.To
		if !batch.More {
			break
		}
	}
	assert.Len(t, delivered, hostSessions)
	for id, count := range delivered {
		assert.Equal(t, 1, count, id)
	}
}
