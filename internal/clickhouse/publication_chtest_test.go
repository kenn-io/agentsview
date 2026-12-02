//go:build chtest

package clickhouse

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
)

func testAppendAfterRefusedRewriteStaysAppend(t *testing.T) {
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	store := newTestStore(t, conn, s.target)
	before, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	published, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	foreign := seedFixtureArchive(t)
	require.NoError(t, foreign.SetArchiveIdentityForTest(ctx, "foreign-archive", strings.Repeat("b", 64)))
	foreignSync := newTestSync(t, foreign, s.target, storage.PusherOptions{})
	session, err := foreign.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	changed, err := foreign.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	changed[0].Content = "refused rewrite"
	_, err = foreign.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *session, Messages: changed, ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	foreignSync.hooks = &pushHooks{
		beforeSessionRows: func(batch []db.Session) error {
			for _, sess := range batch {
				if sess.ID == fixtureBetaID {
					return errors.New("simulated refusal")
				}
			}
			return nil
		},
		beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") },
	}
	result, err := foreignSync.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Errors)
	growSession(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
	result, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsAppended)
	require.Equal(t, 1, result.MessagesPushed)
	got, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, got, len(before)+1)
	require.Equal(t, published, got[:len(published)])
	require.Equal(t, "beta second", got[1].Content)
}

func TestRefusedPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"replacement before snapshot", func(t *testing.T) { testRefusedReplacementKeepsPublishedSession(t, false) }},
		{"replacement after snapshot", func(t *testing.T) { testRefusedReplacementKeepsPublishedSession(t, true) }},
		{"tail removal to two", func(t *testing.T) { testRefusedTailRemovalKeepsPublishedMessages(t, 2) }},
		{"tail removal to one", func(t *testing.T) { testRefusedTailRemovalKeepsPublishedMessages(t, 1) }},
		{"tail removal to zero", func(t *testing.T) { testRefusedTailRemovalKeepsPublishedMessages(t, 0) }},
		{"first publication", testRefusedFirstPublicationStaysAbsent},
		{"two refusals", testRefusedRetryLeavesNoCandidateCopies},
	} {
		t.Run(tc.name, func(t *testing.T) { t.Parallel(); tc.run(t) })
	}
}

func testRefusedReplacementKeepsPublishedSession(t *testing.T, afterSnapshot bool) {
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	handler := server.New(config.Config{Host: "127.0.0.1", InstallationID: "mirror"}, store, nil).Handler()
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:0/api/v1/sessions/"+fixtureAlphaID+"/tool-sequences", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	before := get()
	require.Equal(t, http.StatusOK, before.Code, before.Body.String())
	beforeMessages, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, beforeMessages, 2)
	beforeSearch, err := store.Search(ctx, db.SearchFilter{Query: "alpha first", Limit: 20})
	require.NoError(t, err)
	require.NotEmpty(t, beforeSearch.Results)
	beforeUsage, err := store.GetDailyUsage(ctx, db.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)

	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	changed, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	changed[0].Content = "changed first message"
	changed[0].TokenUsage = []byte(`{"input_tokens":50000,"output_tokens":10000}`)
	changed = append(changed, fixtureMessage(fixtureAlphaID, 2, "assistant", "alpha third", "2026-01-10T00:30:00.000Z"))
	session.MessageCount = 3
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *session, Messages: changed, ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	refuse := func([]db.Session) error { return errors.New("simulated refusal") }
	s.hooks = &pushHooks{beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") }}
	if afterSnapshot {
		s.hooks.afterUsageSnapshots = refuse
	} else {
		s.hooks.beforeSessionRows = refuse
	}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Errors)
	status, err := s.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, status.Messages)
	conn := chtest.Open(t, target.URL, target.Database)
	for _, table := range publicationTables {
		_, err := conn.ExecContext(ctx, "OPTIMIZE TABLE "+table+" FINAL")
		require.NoError(t, err)
	}
	require.NoError(t, store.Close())
	store, err = NewStore(ctx, target)
	require.NoError(t, err)
	handler = server.New(config.Config{Host: "127.0.0.1", InstallationID: "mirror"}, store, nil).Handler()
	after := get()
	require.Equal(t, http.StatusOK, after.Code, after.Body.String())
	require.Equal(t, before.Body.String(), after.Body.String())
	afterMessages, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Equal(t, beforeMessages, afterMessages)
	afterSearch, err := store.Search(ctx, db.SearchFilter{Query: "alpha first", Limit: 20})
	require.NoError(t, err)
	require.Equal(t, beforeSearch, afterSearch)
	afterUsage, err := store.GetDailyUsage(ctx, db.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	require.Equal(t, beforeUsage, afterUsage)

	require.NoError(t, s.Close())
	s = newTestSync(t, local, target, storage.PusherOptions{})
	result, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	afterMessages, err = store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, afterMessages, 3)
	for _, table := range publicationTables {
		id, _ := publicationKey(table)
		require.Equal(t, chtest.Count(t, conn, "published_"+table, id+" = ?", fixtureAlphaID),
			chtest.Count(t, conn, table, id+" = ?", fixtureAlphaID), table)
	}
}

func TestPublicationUpgradePreservesExistingMirror(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	before, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	// Recreate the published tables with the version-13 sort keys, retaining
	// their rows, so the schema step runs the same ALTER as an older mirror.
	for _, table := range publicationTables {
		_, key := publicationKey(table)
		key = key[:len(key)-1]
		engine := "ReplacingMergeTree(push_version)"
		if table == "usage_messages" || table == usageSessionSnapshotTable {
			engine = "ReplacingMergeTree(revision)"
		}
		old := table + "_v13"
		_, err := conn.ExecContext(ctx, "CREATE TABLE "+old+" AS "+table+" ENGINE = "+engine+" ORDER BY ("+strings.Join(key, ", ")+")")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "ALTER TABLE "+old+" DROP COLUMN publication")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "INSERT INTO "+old+" SELECT * EXCEPT (publication) FROM "+table)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "EXCHANGE TABLES "+old+" AND "+table)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "DROP TABLE "+old+" SYNC")
		require.NoError(t, err)
	}
	// Leave a column without its new sorting key, as an interrupted upgrade can.
	_, err = conn.ExecContext(ctx, "ALTER TABLE messages ADD COLUMN publication UInt64")
	require.NoError(t, err)
	fields := []string{strings.Replace(usageMessageFields, ", publication", "", 1)}
	for _, column := range usageColumns {
		fields = append(fields, column.expression+" AS "+column.name)
	}
	fields = append(fields, chRecordedCostSQL("token_usage")+" AS "+usageRecordedCostColumn, "toUInt128(push_version) * 2 + 1 AS revision")
	_, err = conn.ExecContext(ctx, "ALTER TABLE usage_messages_mv MODIFY QUERY SELECT "+strings.Join(fields, ", ")+" FROM messages")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "ALTER TABLE usage_messages_mv MODIFY COMMENT 'version 13'")
	require.NoError(t, err)
	require.NoError(t, writeMetadata(ctx, conn, map[string]string{schemaVersionKey: "13"}))
	_, err = conn.ExecContext(ctx, "DROP VIEW published_messages")
	require.NoError(t, err)
	archiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)
	status, err := ReadStatus(ctx, target, fixtureMachine, archiveID, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 13, status.SchemaVersion)
	require.Equal(t, 4, status.Messages)
	var views uint64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = 'published_messages'").Scan(&views))
	require.Zero(t, views)
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	after, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	appendMessage(t, local, fixtureAlphaID, "alpha third", "2026-01-10T00:30:00.000Z")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, chtest.Count(t, conn, "published_usage_messages", "session_id = ?", fixtureAlphaID))
}

func testRefusedFirstPublicationStaysAbsent(t *testing.T) {
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	s.hooks = &pushHooks{
		afterUsageSnapshots:      func([]db.Session) error { return errors.New("simulated refusal") },
		beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") },
	}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Positive(t, result.Errors)
	conn := chtest.Open(t, target.URL, target.Database)
	for _, table := range publicationTables {
		_, err := conn.ExecContext(ctx, "OPTIMIZE TABLE "+table+" FINAL")
		require.NoError(t, err)
		id, _ := publicationKey(table)
		require.Zero(t, chtest.Count(t, conn, "published_"+table, id+" = ?", fixtureAlphaID))
	}
	s.hooks = nil
	result, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.Equal(t, 2, chtest.Count(t, conn, "published_messages", "session_id = ?", fixtureAlphaID))
}

func TestPublicationCleanupResumesWithoutLocalChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	appendMessage(t, local, fixtureAlphaID, "alpha third", "2026-01-10T00:30:00.000Z")
	s.hooks = &pushHooks{beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") }}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	conn := chtest.Open(t, target.URL, target.Database)
	meta, err := readMetadata(ctx, conn, s.archiveKey(publicationCleanupKeyBase))
	require.NoError(t, err)
	require.NotEmpty(t, meta[s.archiveKey(publicationCleanupKeyBase)])

	s.hooks = nil
	result, err = s.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	require.Zero(t, result.SessionsPushed)
	meta, err = readMetadata(ctx, conn, s.archiveKey(publicationCleanupKeyBase))
	require.NoError(t, err)
	require.Empty(t, meta[s.archiveKey(publicationCleanupKeyBase)])
	for _, table := range publicationTables {
		id, _ := publicationKey(table)
		require.Equal(t, chtest.Count(t, conn, "published_"+table, id+" = ?", fixtureAlphaID),
			chtest.Count(t, conn, table, id+" = ?", fixtureAlphaID), table)
	}
}

func TestAppendWritesOnlyChangedMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	const id = "append"
	const ts = "2026-01-12T00:00:00.000Z"
	const originalCount = 10000
	sess := fixtureSession(id, "alpha", "first", ts, originalCount)
	messages := make([]db.Message, originalCount)
	for i := range messages {
		messages[i] = fixtureMessage(id, i, "assistant", "message", ts)
	}
	oldCall := db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "old", ResultContent: "old result", ResultContentLength: len("old result")}
	lastCall := db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "last"}
	messages[0] = fixtureMessage(id, 0, "assistant", "first", ts, oldCall)
	messages[originalCount-1] = fixtureMessage(id, originalCount-1, "assistant", "last", ts, lastCall)
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: sess, Messages: messages, DataVersion: 1}})
	require.NoError(t, err)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	lastCall.ResultContent, lastCall.ResultContentLength = "new result", len("new result")
	tail := make([]db.Message, 6)
	tail[0] = fixtureMessage(id, originalCount-1, "assistant", "last", ts, lastCall)
	for i := 1; i < len(tail); i++ {
		tail[i] = fixtureMessage(id, originalCount+i-1, "assistant", "appended", ts)
	}
	sess.MessageCount = originalCount + 5
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: sess, Messages: tail, DataVersion: 1, CompleteStoredRows: true}})
	require.NoError(t, err)
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 6, result.MessagesPushed)
	conn := chtest.Open(t, target.URL, target.Database)
	var version uint64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT rows_version FROM sessions WHERE id = ?", id).Scan(&version))
	require.Equal(t, 6, chtest.Count(t, conn, "messages", "session_id = ? AND push_version = ?", id, version))
	require.Equal(t, 1, chtest.Count(t, conn, "tool_calls", "session_id = ? AND push_version = ?", id, version))
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	got, err := store.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, got, originalCount+5)
	require.Equal(t, "old result", got[0].ToolCalls[0].ResultContent)
	require.Equal(t, "new result", got[originalCount-1].ToolCalls[0].ResultContent)
}

func testRefusedTailRemovalKeepsPublishedMessages(t *testing.T, remaining int) {
	ctx := t.Context()
	local, target := seedFixture(t)
	appendMessage(t, local, fixtureAlphaID, "alpha third", "2026-01-10T00:30:00.000Z")
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	conn := chtest.Open(t, target.URL, target.Database)
	before, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	session.MessageCount = remaining
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages[:remaining], ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	s.hooks = &pushHooks{
		afterUsageSnapshots:      func([]db.Session) error { return errors.New("simulated refusal") },
		beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") },
	}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Errors)
	for _, table := range publicationTables {
		_, err := conn.ExecContext(ctx, "OPTIMIZE TABLE "+table+" FINAL")
		require.NoError(t, err)
	}
	after, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	s.hooks = nil
	result, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	after, err = store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, after, remaining)
}

func testRefusedRetryLeavesNoCandidateCopies(t *testing.T) {
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	appendMessage(t, local, fixtureAlphaID, "new message", "2026-01-10T00:30:00.000Z")
	s.hooks = &pushHooks{
		afterUsageSnapshots:      func([]db.Session) error { return errors.New("simulated refusal") },
		beforePublicationCleanup: func() error { return errors.New("simulated cleanup failure") },
	}
	for range 2 {
		result, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Positive(t, result.Errors)
	}
	conn := chtest.Open(t, target.URL, target.Database)
	meta, err := readMetadata(ctx, conn, s.archiveKey(publicationCleanupKeyBase))
	require.NoError(t, err)
	require.Len(t, strings.Split(meta[s.archiveKey(publicationCleanupKeyBase)], ","), 2)
	s.hooks = nil
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
}

func TestPublicationCleanupDoesNotDeleteOtherArchiveInFlight(t *testing.T) {
	t.Parallel()
	for _, afterSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%t", afterSnapshot), func(t *testing.T) {
			t.Parallel()
			testPublicationCleanupDoesNotDeleteOtherArchiveInFlight(t, afterSnapshot)
		})
	}
}

func testPublicationCleanupDoesNotDeleteOtherArchiveInFlight(t *testing.T, afterSnapshot bool) {
	ctx := t.Context()
	first := seedFixtureArchive(t)
	second := seedFixtureArchive(t)
	require.NoError(t, first.SetArchiveIdentityForTest(ctx, "archive-a", strings.Repeat("a", 64)))
	require.NoError(t, second.SetArchiveIdentityForTest(ctx, "archive-b", strings.Repeat("b", 64)))
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	writer := newTestSync(t, first, target, storage.PusherOptions{})
	cleaner := newTestSync(t, second, target, storage.PusherOptions{})
	_, err := cleaner.Push(ctx, false, nil)
	require.NoError(t, err)

	appendMessage(t, first, fixtureAlphaID, "in-flight message", "2026-01-10T00:30:00.000Z")
	const newID = "first-only"
	newSession := fixtureSession(newID, "alpha", "first", "2026-01-10T00:00:00.000Z", 1)
	_, err = first.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: newSession, Messages: []db.Message{fixtureMessage(newID, 0, "user", "first message", "2026-01-10T00:00:00.000Z")}, ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	appendMessage(t, second, fixtureAlphaID, "refused message", "2026-01-10T00:40:00.000Z")
	cleaner.hooks = &pushHooks{afterUsageSnapshots: func([]db.Session) error { return errors.New("simulated refusal") }}

	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	wait := func([]db.Session) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	writer.hooks = &pushHooks{}
	if afterSnapshot {
		writer.hooks.afterUsageSnapshots = wait
	} else {
		writer.hooks.beforeSessionRows = wait
	}
	go func() {
		_, err := writer.Push(ctx, false, nil)
		finished <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result, err := cleaner.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	require.Positive(t, result.Errors)
	unblock()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	messages, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	require.Equal(t, "in-flight message", messages[2].Content)
	firstOnly, err := store.GetAllMessages(ctx, newID)
	require.NoError(t, err)
	require.Len(t, firstOnly, 1)
}
func TestAppendKeepsLegacyMessageGenerations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, syncer, conn := changedOnlyFixture(t)
	growSession(t, local, fixtureBetaID, "second", "2026-01-11T00:10:00.000Z")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO sessions SELECT * REPLACE (CAST([], 'Array(UInt64)') AS kept_versions, CAST([], 'Array(Int64)') AS kept_ordinals) FROM sessions WHERE id = ?`, fixtureBetaID)
	require.NoError(t, err)
	growSession(t, local, fixtureBetaID, "third", "2026-01-11T00:20:00.000Z")
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsAppended)
	store := newTestStore(t, conn, syncer.target)
	messages, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
}

func TestConcurrentRewriteDuringAppendStaysUnpublished(t *testing.T) {
	ctx := t.Context()
	local, target := seedFixture(t)
	writer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := writer.Push(ctx, false, nil)
	require.NoError(t, err)
	foreign := seedFixtureArchive(t)
	require.NoError(t, foreign.SetArchiveIdentityForTest(ctx, "foreign-archive", strings.Repeat("b", 64)))
	foreignWriter := newTestSync(t, foreign, target, storage.PusherOptions{})
	sess, err := foreign.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	msgs, err := foreign.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	msgs[0].Content = "foreign unpublished rewrite"
	_, err = foreign.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *sess, Messages: msgs, ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	sess, err = foreign.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	payload, err := foreignWriter.loadPayload(ctx, *sess)
	require.NoError(t, err)
	growSession(t, local, fixtureBetaID, "published second", "2026-01-11T00:10:00.000Z")
	injected := false
	writer.hooks = &pushHooks{beforeSessionRows: func(_ []db.Session) error {
		if injected {
			return nil
		}
		injected = true
		var v uint64
		if err := writer.conn.QueryRowContext(ctx, "SELECT max(push_version) FROM messages WHERE session_id = ?", fixtureBetaID).Scan(&v); err != nil {
			return err
		}
		return foreignWriter.insertDependents(ctx, []contentWrite{{payload: payload}}, v-1)
	}}
	result, err := writer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, injected)
	require.Zero(t, result.Errors)
	require.Equal(t, 1, result.SessionsAppended)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	actual, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, actual, 2, "the unpublished concurrent rewrite must stay invisible")
}
