//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// compactions lists the tables the database's OPTIMIZE statements finished on.
func compactions(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	ctx := t.Context()
	_, err := conn.ExecContext(ctx, "SYSTEM FLUSH LOGS query_log")
	require.NoError(t, err)
	rows, err := conn.QueryContext(ctx, `SELECT extract(query, '^OPTIMIZE TABLE (\w+) FINAL') FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND startsWith(query, 'OPTIMIZE TABLE ')
		ORDER BY event_time_microseconds`)
	require.NoError(t, err)
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(t, rows.Err())
	return tables
}

func TestPushCompactsAfterLargeRewrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	conn := chtest.Open(t, target.URL, target.Database)

	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	for i := range 12 {
		editAndAppendMessage(t, local, fixtureAlphaID, fmt.Sprintf("alpha reply %d", i),
			fmt.Sprintf("2026-01-10T00:%02d:00.000Z", 10+i))
	}
	before := len(compactions(t, conn))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)

	// The push rewrote alpha's 14 messages out of 16 live ones.
	compacted := compactions(t, conn)[before:]
	assert.Contains(t, compacted, "messages")
	assert.Contains(t, compacted, "sessions")
	var stored uint64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count() FROM messages SETTINGS final = 0").Scan(&stored))
	assert.Equal(t, uint64(16), stored, "compaction leaves one stored row per live message")

	// Rewriting the child session's 2 messages out of 17 stays below the share.
	editAndAppendMessage(t, local, fixtureChildID, "child reply", "2026-01-10T00:30:00.000Z")
	before = len(compactions(t, conn))
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, result.MessagesPushed)
	assert.Empty(t, compactions(t, conn)[before:])
}

func TestPushSucceedsWithoutOptimizeGrant(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	admin := chtest.Open(t, target.URL, target.Database)
	user := target.Database + "_pusher"
	_, err := admin.ExecContext(ctx, "CREATE USER "+user+" IDENTIFIED WITH no_password")
	require.NoError(t, err)
	t.Cleanup(func() {
		// The prepared usage view names the pusher as its definer, so the
		// user can be dropped only after the database.
		ctx := context.WithoutCancel(t.Context())
		_, err := admin.ExecContext(ctx, "DROP DATABASE "+target.Database+" SYNC")
		require.NoError(t, err)
		_, err = admin.ExecContext(ctx, "DROP USER "+user)
		require.NoError(t, err)
	})
	for _, stmt := range []string{
		"GRANT ALL ON " + target.Database + ".* TO " + user,
		"GRANT SELECT ON system.* TO " + user,
		"REVOKE OPTIMIZE ON " + target.Database + ".* FROM " + user,
	} {
		_, err = admin.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	parsed, err := url.Parse(target.URL)
	require.NoError(t, err)
	parsed.User = url.User(user)
	pusher := target
	pusher.URL = parsed.String()
	s := newTestSync(t, local, pusher, storage.PusherOptions{})

	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err, "a push whose compaction is denied still succeeds")
	assert.Equal(t, 4, result.MessagesPushed)
	assert.Equal(t, 4, chtest.Count(t, admin, "messages", ""))
	assert.Empty(t, compactions(t, admin))

	status, err := ReadStatus(ctx, pusher, fixtureMachine, s.archiveID, nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, status.LastPushAt, "the push advanced its cursor")
}

// A usage-only archive stores fewer message rows than its sessions' message
// counts. A resumed full push counts the rows the interrupted run stored, so
// it compacts only when an uninterrupted push of the same rows would.
func TestResumedUsageOnlyPushCountsStoredRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	local.SetArchiveContent(config.ArchiveContentUsage)
	const heavyID = "usage-heavy"
	ts := "2026-02-01T00:00:00.000Z"
	msgs := []db.Message{fixtureMessage(heavyID, 0, "assistant", "reply", ts)}
	for i := 1; i <= 40; i++ {
		// Tool-result carriers are dropped even when user boundaries are retained.
		msg := fixtureMessage(heavyID, i, "user", fmt.Sprintf("prompt %d", i), ts)
		msg.TokenUsage, msg.Model = nil, ""
		msg.SourceSubtype = "tool_result"
		msgs = append(msgs, msg)
	}
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session:         fixtureSession(heavyID, "alpha", "prompt", ts, len(msgs)),
		Messages:        msgs,
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	stored, err := local.GetAllMessages(ctx, heavyID)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "assistant", stored[0].Role)
	session, err := local.GetSession(ctx, heavyID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 41, session.MessageCount)

	// The interrupted run stores only the newest session, the heavy one.
	killSecondSessionBatch(t, newTestSync(t, local, target, storage.PusherOptions{}), false)
	conn := chtest.Open(t, target.URL, target.Database)
	// Counting stored rows keeps the resumed push below a quarter of the
	// mirror; counting the 41 source rows would trigger compaction.
	_, err = conn.ExecContext(ctx, `INSERT INTO sessions SELECT * REPLACE (
		'other-session' AS id, 'other-archive' AS source_archive_id,
		CAST(100, 'Nullable(Int64)') AS stored_message_count)
		FROM (SELECT * FROM sessions FINAL WHERE id = '`+heavyID+`')`)
	require.NoError(t, err)
	require.Equal(t, 1, chtest.Count(t, conn, "sessions", "source_archive_id = 'other-archive'"))

	res, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.SkippedResumed)
	assert.NotContains(t, compactions(t, conn), "messages")
}

// A full push that rewrites only changed sessions resumes by comparing each
// session with the mirror, so it keeps the sessions its interrupted attempt
// wrote. It still counts their message rows toward compaction.
func TestResumedChangedOnlyFullPushCountsEarlierWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	_, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	// Alpha, the newest session, grows to 14 messages; beta to 2.
	for i := range 12 {
		editAndAppendMessage(t, local, fixtureAlphaID, fmt.Sprintf("alpha reply %d", i),
			fmt.Sprintf("2026-03-01T00:%02d:00.000Z", i))
	}
	editAndAppendMessage(t, local, fixtureBetaID, "beta reply", "2026-02-01T00:00:00.000Z")

	// The interrupted attempt writes alpha and stops before beta.
	interrupted := newTestSync(t, local, target, storage.PusherOptions{})
	interrupted.sessionBatchSize = 1
	killCtx, kill := context.WithCancel(ctx)
	defer kill()
	batches := 0
	interrupted.hooks = &pushHooks{beforeSessionRows: func([]db.Session) error {
		batches++
		if batches == 2 {
			kill()
			return killCtx.Err()
		}
		return nil
	}}
	_, err = interrupted.PushWithOptions(killCtx, storage.PushOptions{Full: true}, nil)
	require.ErrorIs(t, err, context.Canceled)
	conn := chtest.Open(t, target.URL, target.Database)
	before := len(compactions(t, conn))

	res, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	require.Contains(t, res.FullReason, "resuming an unfinished full push")
	// The resumed push writes beta's 2 messages, under a quarter of the 17
	// live ones; with alpha's 14 the run rewrote nearly all of them.
	require.Equal(t, 2, res.MessagesPushed)
	assert.Contains(t, compactions(t, conn)[before:], "messages")
}

// A push that ends with session errors leaves its full push run to resume.
// Only the clean push that finishes the run compacts, once, for what both
// pushes wrote.
func TestPushWithSessionErrorsLeavesCompactionToCleanPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	failing := newTestSync(t, local, target, storage.PusherOptions{})
	failing.hooks = &pushHooks{beforeSessionRows: func(batch []db.Session) error {
		for _, sess := range batch {
			if sess.ID == fixtureBetaID {
				return errors.New("injected session failure")
			}
		}
		return nil
	}}
	res, err := failing.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.Errors)
	require.Positive(t, res.MessagesPushed)
	conn := chtest.Open(t, target.URL, target.Database)
	assert.Empty(t, compactions(t, conn), "a push with session errors does not compact")

	res, err = newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, res.Errors)
	assert.Contains(t, compactions(t, conn), "messages")
}
