package sessionwatch

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	gosync "sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type baselineStore struct {
	archivedb.Store
	count atomic.Int64
}

type treeStore struct {
	baselineStore
	parentReads atomic.Int32
	unavailable atomic.Bool
}

func (s *treeStore) GetSessionVersion(context.Context, string) (int, int64, bool) {
	s.parentReads.Add(1)
	return 0, 0, true
}

func (s *treeStore) GetSessionTreeMarker(context.Context, string) (db.SessionTreeSnapshot, error) {
	if s.unavailable.Load() {
		return db.SessionTreeSnapshot{}, errors.New("marker unavailable")
	}
	return db.SessionTreeSnapshot{Marker: strconv.FormatInt(s.count.Load(), 10)}, nil
}

func TestTreeEventsReportReadFailureAndRecoveryOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &treeStore{}
		updates := New(store, nil).TreeEvents(t.Context(), "parent")
		synctest.Wait()
		store.unavailable.Store(true)
		time.Sleep(PollInterval)
		synctest.Wait()
		select {
		case <-updates:
		default:
			require.FailNow(t, "read failure was not reported")
		}
		time.Sleep(3 * PollInterval)
		synctest.Wait()
		select {
		case <-updates:
			require.FailNow(t, "repeated read failure triggered another update")
		default:
		}
		store.unavailable.Store(false)
		time.Sleep(PollInterval)
		synctest.Wait()
		select {
		case <-updates:
		default:
			require.FailNow(t, "recovery was not reported")
		}
	})
}

func TestTreeEventsDetectChildChangeWithoutExtraParentReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &treeStore{}
		updates := New(store, nil).TreeEvents(t.Context(), "parent")
		store.count.Store(1)
		time.Sleep(PollInterval)
		synctest.Wait()
		select {
		case _, ok := <-updates:
			require.True(t, ok)
		default:
			require.FailNow(t, "child change was not reported")
		}
		assert.Zero(t, store.parentReads.Load())
	})
}

func (s *baselineStore) GetSessionWatchState(id string) (db.SessionWatchState, error) {
	return db.SessionWatchState{State: db.SessionWatchResolved, PublicID: id}, nil
}

func (s *baselineStore) GetSessionVersion(context.Context, string) (int, int64, bool) {
	return int(s.count.Load()), 1, true
}

func TestEventsBaselineTakenBeforeReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := &baselineStore{}
		store.count.Store(1)
		updates := New(store, nil).Events(ctx, "session-a")
		store.count.Store(2)
		time.Sleep(PollInterval)
		synctest.Wait()
		select {
		case _, ok := <-updates:
			assert.True(t, ok)
		default:
			require.FailNow(t, "reply after watch creation was lost")
		}
	})
}

type changingIdentityStore struct {
	baselineStore
	state atomic.Value
}

func (s *changingIdentityStore) GetSessionWatchState(string) (db.SessionWatchState, error) {
	return s.state.Load().(db.SessionWatchState), nil
}

type unavailableVersionStore struct {
	changingIdentityStore
	unavailable atomic.Bool
}

func (s *unavailableVersionStore) GetSessionVersion(ctx context.Context, id string) (int, int64, bool) {
	if s.unavailable.Load() {
		return 0, 0, false
	}
	return s.baselineStore.GetSessionVersion(ctx, id)
}

func TestEventsRevisionChange(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(fmt.Sprintf("version unavailable=%t", unavailable), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := &unavailableVersionStore{}
				store.count.Store(1)
				store.state.Store(db.SessionWatchState{State: db.SessionWatchResolved, PublicID: "session-a", ContentRevision: "one"})
				updates := New(store, nil).Events(ctx, "session-a")
				store.unavailable.Store(unavailable)
				store.state.Store(db.SessionWatchState{State: db.SessionWatchResolved, PublicID: "session-a", ContentRevision: "two"})
				time.Sleep(PollInterval)
				synctest.Wait()
				_, ok := <-updates
				require.True(t, ok)
				synctest.Wait()
				if !unavailable {
					store.state.Store(db.SessionWatchState{State: "ambiguous"})
					time.Sleep(PollInterval)
					synctest.Wait()
					_, ok = <-updates
					require.True(t, ok)
					_, ok = <-updates
					assert.False(t, ok)
					return
				}
				store.unavailable.Store(false)
				time.Sleep(PollInterval)
				synctest.Wait()
				select {
				case <-updates:
					require.FailNow(t, "unchanged version emitted a second update")
				default:
				}
			})
		})
	}
}

type transientIdentityStore struct {
	baselineStore
	reads atomic.Int32
	state string
}

func (s *transientIdentityStore) GetSessionWatchState(id string) (db.SessionWatchState, error) {
	if s.reads.Add(1) == 1 {
		return db.SessionWatchState{}, errors.New("watch state unavailable")
	}
	return db.SessionWatchState{State: s.state, PublicID: id}, nil
}

func TestEventsRecoversFromInitialWatchStateError(t *testing.T) {
	for _, state := range []string{db.SessionWatchResolved, "ambiguous"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := &transientIdentityStore{state: state}
				updates := New(store, nil).Events(ctx, "session-a")
				synctest.Wait()
				time.Sleep(PollInterval)
				synctest.Wait()
				select {
				case _, ok := <-updates:
					require.True(t, ok, "recovery must emit an update")
				default:
					require.FailNow(t, "recovery did not emit an update")
				}
				synctest.Wait()
				if state != db.SessionWatchResolved {
					_, ok := <-updates
					assert.False(t, ok)
				} else {
					select {
					case _, ok := <-updates:
						require.True(t, ok, "resolved watch must remain open")
						require.FailNow(t, "unexpected second update")
					default:
					}
				}
			})
		})
	}
}

type splitReadStore struct {
	archivedb.Store
	mu             gosync.Mutex
	state          db.SessionWatchState
	count          int
	failUnresolved bool
	onTreeRead     func()
	onVersionRead  func()
}

func (s *splitReadStore) GetSessionWatchState(string) (db.SessionWatchState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}

func (s *splitReadStore) GetSessionVersion(context.Context, string) (int, int64, bool) {
	s.mu.Lock()
	cb := s.onVersionRead
	s.onVersionRead = nil
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count, 1, true
}

func (s *splitReadStore) GetSessionTreeMarker(_ context.Context, id string) (db.SessionTreeSnapshot, error) {
	s.mu.Lock()
	cb := s.onTreeRead
	s.onTreeRead = nil
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
	s.mu.Lock()
	state := s.state
	count := s.count
	failUnresolved := s.failUnresolved
	s.mu.Unlock()
	if failUnresolved && state.State != db.SessionWatchResolved {
		return db.SessionTreeSnapshot{}, &db.SessionIdentityError{State: state.State, Variants: state.Variants}
	}
	return db.NewSessionTreeSnapshot([]db.SessionTreeEntry{{
		ID:      id,
		Count:   count,
		Version: 1,
		State: &db.SessionTreeState{
			State:           state.State,
			PublicID:        state.PublicID,
			Variants:        state.Variants,
			ContentRevision: state.ContentRevision,
		},
	}})
}

func TestWatchSplitReadEmitsOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		tree           bool
		failUnresolved bool
		next           db.SessionWatchState
		nextCnt        int
		wantStop       bool
	}{
		{
			name:    "tree revision change between watch state and tree marker",
			tree:    true,
			next:    db.SessionWatchState{State: db.SessionWatchResolved, PublicID: "session-a", ContentRevision: "two"},
			nextCnt: 1,
		},
		{
			name:     "tree unresolved transition between watch state and tree marker",
			tree:     true,
			next:     db.SessionWatchState{State: "ambiguous", Variants: []string{"session-a~one", "session-a~two"}},
			nextCnt:  1,
			wantStop: true,
		},
		{
			name:           "tree unresolved marker error between watch state and tree marker",
			tree:           true,
			failUnresolved: true,
			next:           db.SessionWatchState{State: "ambiguous", Variants: []string{"session-a~one", "session-a~two"}},
			nextCnt:        1,
			wantStop:       true,
		},
		{
			name:    "non-tree revision and version change between watch state and version read",
			tree:    false,
			next:    db.SessionWatchState{State: db.SessionWatchResolved, PublicID: "session-a", ContentRevision: "two"},
			nextCnt: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := &splitReadStore{
					state:          db.SessionWatchState{State: db.SessionWatchResolved, PublicID: "session-a", ContentRevision: "one"},
					count:          1,
					failUnresolved: tc.failUnresolved,
				}
				var updates <-chan struct{}
				if tc.tree {
					updates = New(store, nil).TreeEvents(ctx, "session-a")
				} else {
					updates = New(store, nil).Events(ctx, "session-a")
				}
				synctest.Wait()

				mutate := func() {
					store.mu.Lock()
					store.state = tc.next
					store.count = tc.nextCnt
					store.mu.Unlock()
				}
				store.mu.Lock()
				if tc.tree {
					store.onTreeRead = mutate
				} else {
					store.onVersionRead = mutate
				}
				store.mu.Unlock()

				time.Sleep(PollInterval)
				synctest.Wait()
				select {
				case _, ok := <-updates:
					require.True(t, ok, "change must emit one update")
				default:
					require.FailNow(t, "change did not emit an update")
				}
				synctest.Wait()

				if tc.wantStop {
					select {
					case _, ok := <-updates:
						assert.False(t, ok, "unresolved watch must close without a duplicate update")
					default:
						require.FailNow(t, "unresolved watch did not close")
					}
					return
				}

				time.Sleep(PollInterval)
				synctest.Wait()
				select {
				case _, ok := <-updates:
					require.True(t, ok, "resolved watch must stay open")
					require.FailNow(t, "split read emitted a duplicate update")
				default:
				}
			})
		})
	}
}

// testWatcher creates a Watcher backed by a fresh SQLite database
// and a minimal sync engine for tests that need checkDBForChanges
// access.
func testWatcher(t *testing.T) *Watcher {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })

	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {dir},
		},
		Machine: "test",
	})
	return New(database, engine)
}

func TestStatMtime_NonexistentFile(t *testing.T) {
	t.Parallel()
	got := StatMtime(
		filepath.Join(t.TempDir(), "no-such-file"),
	)
	assert.Equal(t, int64(0), got)
}

func TestStatMtime_ExistingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(path, []byte("data"), 0o644))
	got := StatMtime(path)
	assert.NotZero(t, got)
}

func runImmediately(_ bool, refresh func() error) (bool, error) {
	return false, refresh()
}

func TestCheckDBForChanges_FileDisappears(t *testing.T) {
	t.Parallel()
	w := testWatcher(t)

	path := filepath.Join(t.TempDir(), "gone.jsonl")
	var lastMtime int64 = 12345
	var mchanged time.Time
	var lastCount int
	var lastDBMtime int64

	changed := w.checkDBForChanges(t.Context(),
		"test-session",
		&lastCount,
		&lastDBMtime,
		&path,
		&lastMtime,
		&mchanged,
		false, nil, runImmediately,
	)
	assert.False(t, changed, "expected no change signal")
	assert.Empty(t, path)
	assert.Equal(t, int64(0), lastMtime)
}

func TestCheckDBForChanges_FileHashChange(t *testing.T) {
	t.Parallel()
	w := testWatcher(t)
	database, ok := w.db.(*archivedb.DB)
	require.True(t, ok, "test watcher should use SQLite DB")

	const sessionID = "hash-change"
	var mtime int64 = 12345
	hash1 := "shelley-fingerprint-1"
	dbtest.SeedSession(t, database, sessionID, "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.FileMtime = &mtime
		s.FileHash = &hash1
	})

	lastCount, lastDBMtime, ok := w.db.GetSessionVersion(t.Context(), sessionID)
	require.True(t, ok, "initial session version")

	hash2 := "shelley-fingerprint-2"
	dbtest.SeedSession(t, database, sessionID, "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.FileMtime = &mtime
		s.FileHash = &hash2
	})

	sourcePath := ""
	var lastFileMtime int64
	var mchanged time.Time
	changed := w.checkDBForChanges(t.Context(),
		sessionID,
		&lastCount,
		&lastDBMtime,
		&sourcePath,
		&lastFileMtime,
		&mchanged,
		false, nil, runImmediately,
	)

	assert.True(t, changed,
		"file_hash-only rewrites must refresh session watchers")
}

func TestCheckDBForChangesPositAssistantSidecarAppendFallsBackToSync(
	t *testing.T,
) {
	root := t.TempDir()
	const conversationID = "11111111-1111-4111-8111-111111111111"
	conversationDir := filepath.Join(root, "workspace-1", conversationID)
	workspacePath := filepath.Join(root, "workspace-1", "workspace.json")
	conversationPath := filepath.Join(conversationDir, "conversation.json")
	lmMessagesPath := filepath.Join(conversationDir, "lm-messages.jsonl")
	usageEventsPath := filepath.Join(conversationDir, "usage-events.jsonl")

	dbtest.WriteTestFile(t, workspacePath, []byte(`{"path":"/work/example"}`))
	dbtest.WriteTestFile(t, conversationPath, []byte(`{
		"schemaVersion":"3",
		"root":{"id":"`+conversationID+`","timestamp":1735689600000,"metadata":{"kind":"main"}},
		"messages":[{"id":"node-1","parentId":"`+conversationID+`","isActive":true,"lmMessageIds":[0,1],"timestamp":1735689600000}],
		"files":[]
	}`))
	dbtest.WriteTestFile(t, lmMessagesPath, []byte(
		`{"id":0,"message":{"role":"user","content":"Inspect the project."}}`+"\n"+
			`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"Looking."}],"providerOptions":{"providerMetadata":{"positai":{"timestamp":1735689601000,"modelId":"claude-sonnet-4-6","providerId":"anthropic","usage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":0,"cacheWriteTokens":100}}}}}}`+"\n",
	))
	baseTime := time.Date(2026, time.August, 28, 10, 0, 0, 0, time.UTC)
	for _, path := range []string{workspacePath, conversationPath, lmMessagesPath} {
		require.NoError(t, os.Chtimes(path, baseTime, baseTime))
	}

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPositAssistant: {root},
		},
		Machine: "test",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	const sessionID = "posit-assistant:" + conversationID
	lastCount, lastDBVersion, ok := database.GetSessionVersion(t.Context(), sessionID)
	require.True(t, ok)
	sourcePath := engine.FindSourceFile(t.Context(), sessionID)
	require.Equal(t, conversationPath, sourcePath)
	lastFileMtime := engine.SourceMtime(t.Context(), sessionID)
	require.Equal(t, baseTime.UnixNano(), lastFileMtime)

	dbtest.WriteTestFile(t, usageEventsPath, []byte(
		`{"type":"usage","kind":"keepalive","timestamp":1735693200000,"anchorMessageId":"node-1","providerId":"anthropic","modelId":"claude-sonnet-4-6","inputTokens":2,"outputTokens":1,"totalTokens":24642,"cacheReadTokens":24639,"cacheWriteTokens":0}`+"\n",
	))
	sidecarTime := baseTime.Add(time.Minute)
	require.NoError(t, os.Chtimes(usageEventsPath, sidecarTime, sidecarTime))

	watcher := New(database, engine)
	var fileMtimeChangedAt time.Time
	changed := watcher.checkDBForChanges(t.Context(),
		sessionID,
		&lastCount,
		&lastDBVersion,
		&sourcePath,
		&lastFileMtime,
		&fileMtimeChangedAt,
		false, nil, runImmediately,
	)
	assert.False(t, changed, "the fallback delay must elapse before direct sync")
	require.False(t, fileMtimeChangedAt.IsZero(),
		"the sidecar mtime must start the fallback timer")
	assert.Equal(t, sidecarTime.UnixNano(), lastFileMtime)
	started := fileMtimeChangedAt
	before, err := database.GetSessionTreeMarker(t.Context(), sessionID)
	require.NoError(t, err)
	checkTree := func() (bool, bool) {
		current, err := database.GetSessionTreeMarker(t.Context(), sessionID)
		require.NoError(t, err)
		changed, parentChanged := current.Marker != before.Marker, treeParentChanged(before, current)
		before = current
		return changed, parentChanged
	}
	dbtest.SeedSession(t, database, "child", "proj", func(s *db.Session) {
		s.ParentSessionID = new(sessionID)
	})
	changed = watcher.checkDBForChanges(t.Context(), sessionID, &lastCount, &lastDBVersion, &sourcePath, &lastFileMtime, &fileMtimeChangedAt, true, checkTree, runImmediately)
	assert.True(t, changed)
	assert.Equal(t, started, fileMtimeChangedAt, "child changes must not delay source fallback")

	parent, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	parent.MessageCount++
	require.NoError(t, database.UpsertSession(t.Context(), *parent))
	changed = watcher.checkDBForChanges(t.Context(), sessionID, &lastCount, &lastDBVersion, &sourcePath, &lastFileMtime, &fileMtimeChangedAt, true, checkTree, runImmediately)
	assert.True(t, changed)
	assert.True(t, fileMtimeChangedAt.IsZero(), "parent changes must clear source fallback")
	lastCount, lastDBVersion, ok = database.GetSessionVersion(t.Context(), sessionID)
	require.True(t, ok)

	fileMtimeChangedAt = time.Now().Add(-SyncFallbackDelay)
	changed = watcher.checkDBForChanges(t.Context(),
		sessionID,
		&lastCount,
		&lastDBVersion,
		&sourcePath,
		&lastFileMtime,
		&fileMtimeChangedAt,
		false, nil, runImmediately,
	)
	require.True(t, changed, "the elapsed fallback must sync the sidecar")

	usageEvents, err := database.GetUsageEvents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "posit-assistant-keepalive", usageEvents[0].Source)
	assert.Equal(t, 24639, usageEvents[0].CacheReadInputTokens)
}

// kiro-cli appends to a subagent's own transcript, which is the subagent
// session's source. When the filesystem event for that append is missed, the
// fallback must still notice it and sync.
func TestCheckDBForChangesKiroSubagentAppendFallsBackToSync(t *testing.T) {
	const childID = "kiro:11111111-2222-3333-4444-555555555555"
	root := t.TempDir()
	sessDir := filepath.Join(root, "workspace", "sess_0123456789abcdef")
	childPath := filepath.Join(sessDir, "sub-executions", "11111111-2222-3333-4444-555555555555.jsonl")
	childLine := testjsonl.KiroAssistantJSON("2026-06-01T10:00:02Z", "working")
	dbtest.WriteTestFile(t, filepath.Join(sessDir, "messages.jsonl"), []byte(testjsonl.JoinJSONL(
		testjsonl.KiroUserJSON("2026-06-01T10:00:00Z", "parent prompt"),
	)))
	dbtest.WriteTestFile(t, childPath, []byte(testjsonl.JoinJSONL(childLine)))
	baseTime := time.Date(2026, time.June, 1, 10, 0, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(childPath, baseTime, baseTime))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {root}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	watcher := New(database, engine)
	lastCount, lastDBVersion, ok := database.GetSessionVersion(t.Context(), childID)
	require.True(t, ok)
	sourcePath := engine.FindSourceFile(t.Context(), childID)
	require.Equal(t, childPath, sourcePath)
	lastFileMtime := engine.SourceMtime(t.Context(), childID)
	require.NotZero(t, lastFileMtime)
	check := func(fileMtimeChangedAt *time.Time) bool {
		t.Helper()
		return watcher.checkDBForChanges(t.Context(), childID,
			&lastCount, &lastDBVersion, &sourcePath, &lastFileMtime, fileMtimeChangedAt, false, nil, runImmediately)
	}

	dbtest.WriteTestFile(t, childPath, []byte(testjsonl.JoinJSONL(
		childLine, testjsonl.KiroAssistantJSON("2026-06-01T10:00:04Z", "subtask done"),
	)))
	childTime := baseTime.Add(time.Minute)
	require.NoError(t, os.Chtimes(childPath, childTime, childTime))

	var fileMtimeChangedAt time.Time
	assert.False(t, check(&fileMtimeChangedAt), "the fallback delay must elapse before direct sync")
	require.False(t, fileMtimeChangedAt.IsZero(), "a subagent append must start the fallback timer")

	fileMtimeChangedAt = time.Now().Add(-SyncFallbackDelay)
	require.True(t, check(&fileMtimeChangedAt), "the elapsed fallback must sync the subagent")

	messages, err := database.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	var contents []string
	for _, message := range messages {
		contents = append(contents, message.Content)
	}
	assert.Equal(t, []string{"working", "subtask done"}, contents)
}

func TestEventsSyncOnlyWatchedFileOnce(t *testing.T) {
	t.Cleanup(SetTimingsForTest(time.Hour, time.Hour))
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)
	b := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "initial")
	write := func() {
		for _, id := range []string{"watched", "other"} {
			dbtest.WriteTestFile(t, filepath.Join(root, "project", id+".jsonl"), []byte(b.String()))
		}
	}
	write()
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	b.AddClaudeAssistant("2026-01-01T00:00:01Z", "reply")
	write()
	ctx, cancel := context.WithCancel(t.Context())
	events := New(database, engine).Events(ctx, "watched")
	defer func() {
		cancel()
		for range events {
		}
	}()
	waitForReply := func(count int, content string) {
		t.Helper()
		select {
		case _, ok := <-events:
			require.True(t, ok, "watch closed")
		case <-time.After(5 * time.Second):
			require.Failf(t, "watch timed out", "no update for %q", content)
		}
		msgs, err := database.GetMessages(ctx, "watched", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, count)
		assert.Equal(t, content, msgs[count-1].Content)
	}
	waitForReply(2, "reply")
	path := filepath.Join(root, "project", "watched.jsonl")
	info, err := os.Stat(path)
	require.NoError(t, err)
	b.AddClaudeAssistant("2026-01-01T00:00:02Z", "second reply")
	write()
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	waitForReply(3, "second reply")
	count, _, ok := database.GetSessionVersion(ctx, "other")
	require.True(t, ok)
	assert.Equal(t, 1, count)
}

func TestWatchSourceMoved(t *testing.T) {
	w := testWatcher(t)
	path := filepath.Join(t.TempDir(), "moved.jsonl")
	dbtest.WriteTestFile(t, path, []byte("{}\n"))
	dbtest.SeedSession(t, w.db.(*archivedb.DB), "moved", "proj", func(s *db.Session) {
		s.FilePath = &path
	})
	count, version, ok := w.db.GetSessionVersion(t.Context(), "moved")
	require.True(t, ok)
	old := filepath.Join(t.TempDir(), "moved.jsonl")
	mtime := int64(1)
	var pending time.Time
	w.checkDBForChanges(t.Context(), "moved", &count, &version, &old, &mtime, &pending, false, nil, runImmediately)
	assert.Equal(t, path, old)
}

func TestWatchSourcePersistentError(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "watched.jsonl")
	dbtest.WriteTestFile(t, path, []byte("{}\n"))
	dbtest.SeedSession(t, database, "watched", "proj", func(s *db.Session) {
		s.FilePath = &path
	})
	require.NoError(t, database.EnableArchiveOnly(t.Context()))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Machine: "test"})
	t.Cleanup(engine.Close)
	w := New(database, engine)
	require.Equal(t, path, engine.FindSourceFile(t.Context(), "watched"))
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for range w.Events(ctx, "watched") {
		assert.Fail(t, "unexpected update")
	}
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("watch sync error:")), logs.String())
}

func TestCheckDBForChangesOpenCode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const id = "opencode:ses_watch"
	const start = 1700000000000
	path, seed, writer := opencodefixture.NewDB(t)
	_, err := writer.ExecContext(ctx, "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	seed.AddProject("proj", "/work/project")
	seed.AddSession("ses_watch", "proj", "", "Watch", start, start)
	seed.AddMessage("m1", "ses_watch", start, start, `{"role":"user"}`)
	seed.AddPart("p1", "m1", "ses_watch", start, start, `{"type":"text","text":"Hello"}`)

	var emitted atomic.Bool
	archive := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, archive, sync.EngineConfig{
		Emitter:   sync.NotifyTeeEmitter{Notify: func() { emitted.Store(true) }},
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {filepath.Dir(path)}},
		Machine:   "local", Ephemeral: true, DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	require.NoError(t, writer.Close())
	w := New(archive, engine)
	count, version, ok := archive.GetSessionVersion(ctx, id)
	require.True(t, ok)
	require.Equal(t, 1, count)
	source := engine.FindSourceFile(ctx, id)
	mtime := engine.SourceMtime(ctx, id)
	require.NotZero(t, mtime)
	var pending time.Time
	poll := func() bool {
		return w.checkDBForChanges(ctx, id, &count, &version, &source, &mtime, &pending, false, nil, runImmediately)
	}
	require.False(t, poll())
	old := time.Unix(start/1000, 0)
	require.NoError(t, os.Chtimes(path+"-shm", old, old))
	require.False(t, poll())
	info, err := os.Stat(path + "-shm")
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "idle poll rewrote shared memory")
	require.True(t, pending.IsZero())

	writer, err = sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	seed.DB = writer

	// If the archive watcher got there first, report its update only once.
	seed.AddMessage("m2", "ses_watch", start+1000, start+1000, `{"role":"assistant"}`)
	seed.AddPart("p2", "m2", "ses_watch", start+1000, start+1000, `{"type":"text","text":"Reply"}`)
	emitted.Store(false)
	require.NoError(t, engine.SyncSingleSessionContext(ctx, id))
	require.True(t, emitted.Swap(false))
	require.True(t, poll())
	require.Equal(t, 2, count)
	imported := version
	assert.False(t, poll())
	require.False(t, pending.IsZero())
	pending = pending.Add(-time.Second)
	assert.False(t, poll())
	assert.Equal(t, imported, version)
	assert.False(t, emitted.Load())
	require.True(t, pending.IsZero())

	// A poll can fall between two commits with the same timestamp.
	const at = start + 2000
	seed.AddMessage("m3", "ses_watch", at, at, `{"role":"assistant"}`)
	assert.False(t, poll())
	seed.AddPart("p3", "m3", "ses_watch", at, at, `{"type":"text","text":"Split reply"}`)
	require.False(t, pending.IsZero())
	pending = pending.Add(-time.Second)

	// While replies keep arriving, let the archive watcher batch them.
	const next = at + 1000
	seed.AddMessage("m4", "ses_watch", next, next, `{"role":"assistant"}`)
	seed.AddPart("p4", "m4", "ses_watch", next, next, `{"type":"text","text":"Next reply"}`)
	emitted.Store(false)
	require.False(t, poll())
	require.False(t, emitted.Load())
	require.Equal(t, 2, count)

	// A new message starts when the original fallback is due. Its text
	// still needs a follow-up even though the timestamp won't advance.
	pending = pending.Add(-SyncFallbackDelay)
	const last = next + 1000
	seed.AddMessage("m5", "ses_watch", last, last, `{"role":"assistant"}`)
	require.True(t, poll())
	require.Equal(t, 4, count)
	seed.AddPart("p5", "m5", "ses_watch", last, last, `{"type":"text","text":"Last reply"}`)
	require.False(t, pending.IsZero())
	pending = pending.Add(-time.Second)
	assert.True(t, poll())
	msgs, err := archive.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	assert.Equal(t, "Split reply", msgs[2].Content)
	assert.Equal(t, "Next reply", msgs[3].Content)
	assert.Equal(t, "Last reply", msgs[4].Content)
	require.True(t, pending.IsZero())
	require.False(t, poll())

	// After a pause, the archive watcher sees the empty reply first.
	// Show its first text while the rest of the reply is still streaming.
	const resumed = last + 10000
	seed.AddMessage("m6", "ses_watch", resumed, resumed, `{"role":"assistant"}`)
	seed.AddPart("p6", "m6", "ses_watch", resumed, resumed, `{"type":"text","text":""}`)
	require.NoError(t, engine.SyncSingleSessionContext(ctx, id))
	require.True(t, poll())
	writeChunk := func(at int64, content string) {
		t.Helper()
		_, err := writer.ExecContext(ctx, "UPDATE part SET time_updated=?, data=? WHERE id='p6'", at, content)
		require.NoError(t, err)
	}
	writeChunk(resumed+500, `{"type":"text","text":"First chunk"}`)
	require.True(t, poll())
	msgs, err = archive.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 6)
	assert.Equal(t, "First chunk", msgs[5].Content)
	writeChunk(resumed+1500, `{"type":"text","text":"First chunk and more"}`)
	pending = pending.Add(-PollInterval)
	require.False(t, poll())
}

type pausedTreeStore struct {
	archivedb.Store
	reads  atomic.Int32
	poll   chan struct{}
	resume chan struct{}
}

func (s *pausedTreeStore) GetSessionTreeMarker(ctx context.Context, id string) (db.SessionTreeSnapshot, error) {
	if s.reads.Add(1) == 2 {
		close(s.poll)
		select {
		case <-s.resume:
		case <-ctx.Done():
		}
	}
	return s.Store.GetSessionTreeMarker(ctx, id)
}

type queuedWatch struct {
	archive *archivedb.DB
	id      string
	engine  *sync.Engine
	events  <-chan struct{}
	cancel  context.CancelFunc
	release func()
}

func watchQueuedReply(t *testing.T, agent parser.AgentType) queuedWatch {
	t.Helper()
	t.Cleanup(SetTimingsForTest(25*time.Millisecond, time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var root, id string
	var appendReply func()
	if agent == parser.AgentOpenCode {
		const start = 1700000000000
		path, seed, writer := opencodefixture.NewDB(t)
		root, id = filepath.Dir(path), "opencode:ses_watch"
		_, err := writer.ExecContext(ctx, "PRAGMA journal_mode=WAL")
		require.NoError(t, err)
		seed.AddProject("proj", "/work/project")
		seed.AddSession("ses_watch", "proj", "", "Watch", start, start)
		seed.AddMessage("m1", "ses_watch", start, start, `{"role":"user"}`)
		seed.AddPart("p1", "m1", "ses_watch", start, start, `{"type":"text","text":"Hello"}`)
		appendReply = func() {
			const at = start + 2000
			seed.AddMessage("m2", "ses_watch", at, at, `{"role":"assistant"}`)
			seed.AddPart("p2", "m2", "ses_watch", at, at, `{"type":"text","text":"reply"}`)
		}
	} else {
		root, id = t.TempDir(), "watched"
		path := filepath.Join(root, "project", id+".jsonl")
		b := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "initial")
		dbtest.WriteTestFile(t, path, []byte(b.String()))
		appendReply = func() {
			b.AddClaudeAssistant("2026-01-01T00:00:01Z", "reply")
			dbtest.WriteTestFile(t, path, []byte(b.String()))
		}
	}
	archive := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local", Ephemeral: true, DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	unlock, err := engine.HoldExclusiveCtx(ctx)
	require.NoError(t, err)
	release := gosync.OnceFunc(unlock)
	if agent == parser.AgentClaude {
		appendReply()
	}
	store := &pausedTreeStore{Store: archive, poll: make(chan struct{}), resume: make(chan struct{})}
	var events <-chan struct{}
	if agent == parser.AgentOpenCode {
		events = New(store, engine).TreeEvents(ctx, id)
	} else {
		events = New(archive, engine).Events(ctx, id)
	}
	t.Cleanup(func() {
		cancel()
		release()
		for range events {
		}
	})
	if agent == parser.AgentOpenCode {
		// Make the first poll see both a saved child and a source change.
		select {
		case <-store.poll:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "watch did not poll the tree")
		}
		appendReply()
		dbtest.SeedSession(t, archive, "opencode:ses_child", "proj", func(s *db.Session) {
			s.Agent = string(parser.AgentOpenCode)
			s.ParentSessionID = new(id)
		})
		close(store.resume)
	}
	require.Eventually(t, engine.LiveSyncWaiting, 5*time.Second, time.Millisecond)
	return queuedWatch{archive, id, engine, events, cancel, release}
}

func TestEventsReportSavesWhileSyncWaits(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentOpenCode} {
		t.Run(string(agent), func(t *testing.T) {
			watch := watchQueuedReply(t, agent)
			if agent == parser.AgentOpenCode {
				select {
				case _, ok := <-watch.events:
					require.True(t, ok)
				case <-time.After(5 * time.Second):
					require.FailNow(t, "no update for child saved before fallback")
				}
			}
			_, err := watch.archive.UpdateSessionLabels(t.Context(), watch.id, []string{"updated"}, nil)
			require.NoError(t, err)
			select {
			case _, ok := <-watch.events:
				require.True(t, ok)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "no update for saved metadata while sync waited")
			}
			if agent == parser.AgentClaude {
				// Closing the page must drop its pending sync before the lock frees.
				watch.cancel()
				select {
				case _, ok := <-watch.events:
					require.False(t, ok)
				case <-time.After(5 * time.Second):
					require.FailNow(t, "watch did not close while sync waited")
				}
				require.False(t, watch.engine.LiveSyncWaiting())

				// Reopen the same conversation with the reply still on disk.
				watch.events = New(watch.archive, watch.engine).Events(t.Context(), watch.id)
				t.Cleanup(func() {
					for range watch.events {
					}
				})
				require.Eventually(t, watch.engine.LiveSyncWaiting, 5*time.Second, time.Millisecond)
			}
			watch.release()
			timeout := time.After(5 * time.Second)
			for {
				select {
				case _, ok := <-watch.events:
					require.True(t, ok)
					msgs, err := watch.archive.GetMessages(t.Context(), watch.id, 0, 10, true)
					require.NoError(t, err)
					if len(msgs) == 2 {
						assert.Equal(t, "reply", msgs[1].Content)
						return
					}
				case <-timeout:
					require.FailNow(t, "no update for queued reply after release")
				}
			}
		})
	}
}

func TestTreeEventsSavedParentClearsPendingFallback(t *testing.T) {
	t.Cleanup(SetTimingsForTest(25*time.Millisecond, time.Hour))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	archive := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)
	const id = "watched"
	path := filepath.Join(root, "project", id+".jsonl")
	b := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "initial")
	write := func() {
		dbtest.WriteTestFile(t, path, []byte(b.String()))
		require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))
	}
	write()
	store := &pausedTreeStore{Store: archive, poll: make(chan struct{}), resume: make(chan struct{})}
	events := New(store, engine).TreeEvents(ctx, id)
	t.Cleanup(func() {
		cancel()
		for range events {
		}
	})
	select {
	case <-store.poll:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not poll the tree")
	}
	// The background sync saves the file before the direct check runs.
	b.AddClaudeAssistant("2026-01-01T00:00:01Z", "reply")
	write()
	unlock, err := engine.HoldExclusiveCtx(ctx)
	require.NoError(t, err)
	release := gosync.OnceFunc(unlock)
	defer release()
	close(store.resume)
	waitUpdate := func() {
		t.Helper()
		select {
		case _, ok := <-events:
			require.True(t, ok)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "missing parent update")
		}
	}
	waitUpdate()
	require.Eventually(t, engine.LiveSyncWaiting, 5*time.Second, time.Millisecond)
	_, err = archive.UpdateSessionLabels(ctx, id, []string{"updated"}, nil)
	require.NoError(t, err)
	waitUpdate()
	// The queued direct sync has nothing left to save. A pending fallback
	// would queue a second refresh as soon as its delay expires.
	release()
	unlock, err = engine.HoldExclusiveCtx(ctx)
	require.NoError(t, err)
	defer unlock()
	t.Cleanup(SetTimingsForTest(25*time.Millisecond, 0))
	before := store.reads.Load()
	require.Eventually(t, func() bool { return store.reads.Load() >= before+4 }, 5*time.Second, time.Millisecond)
	assert.False(t, engine.LiveSyncWaiting())
}
