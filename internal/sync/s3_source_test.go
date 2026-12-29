package sync

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProcessS3IcodemateReconcilesRemovedForkThenSkipsUnchanged(
	t *testing.T,
) {
	database := openTestDB(t)
	const uri = "s3://bucket/laptop/raw/icodemate/project/fork-session.jsonl"
	mainLines := []string{
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"root","message":{"content":"start"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"root","message":{"content":[{"type":"text","text":"main reply 1"}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":"main prompt 2"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:03Z","uuid":"u3","parentUuid":"u2","message":{"content":"main prompt 3"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:04Z","uuid":"u4","parentUuid":"u3","message":{"content":"main prompt 4"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:05Z","uuid":"u5","parentUuid":"u4","message":{"content":"main prompt 5"}}`,
	}
	forkLine := `{"type":"assistant","timestamp":"2024-01-01T10:00:06Z","uuid":"fork","parentUuid":"root","message":{"content":[{"type":"text","text":"fork reply"}]}}`
	content := strings.Join(append(mainLines, forkLine), "\n") + "\n"
	mtime := time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC).UnixNano()
	fingerprint := "s3:fingerprint:icodemate-forked"

	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	var fetches int
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	file := parser.DiscoveredFile{
		Agent:             parser.AgentIcodemate,
		Path:              uri,
		Project:           "project",
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	first := engine.files.Process(t.Context(), file)
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 2)
	jobs := make(chan FileResult, 1)
	jobs <- FileResult{
		Path: file.Path, agent: file.Agent, machine: file.Machine,
		Result: first,
	}
	close(jobs)
	firstStats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, firstStats.Failed)
	require.Equal(t, 2, firstStats.Synced)
	require.Equal(t, 1, fetches)

	content = mainLines[0] + "\n{"
	mtime += int64(time.Second)
	fingerprint = "s3:fingerprint:icodemate-truncated"
	file.SourceSize = int64(len(content))
	file.SourceMtime = mtime
	file.SourceFingerprint = fingerprint
	truncated := engine.files.Process(t.Context(), file)
	require.NoError(t, truncated.Err)
	jobs = make(chan FileResult, 1)
	jobs <- FileResult{
		Path: file.Path, agent: file.Agent, machine: file.Machine,
		Result: truncated,
	}
	close(jobs)
	truncatedStats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Equal(t, 1, truncatedStats.Failed)
	require.Zero(t, truncatedStats.Synced)
	require.Zero(t, truncatedStats.Tombstoned)
	require.Equal(t, 2, fetches)

	const forkID = "laptop~icodemate:fork-session-fork"
	fork, err := database.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, fork,
		"an incomplete source must preserve its archived branches")

	content = strings.Join(mainLines, "\n") + "\n"
	mtime += int64(time.Second)
	fingerprint = "s3:fingerprint:icodemate-main-only"
	file.SourceSize = int64(len(content))
	file.SourceMtime = mtime
	file.SourceFingerprint = fingerprint
	second := engine.files.Process(t.Context(), file)
	require.NoError(t, second.Err)
	require.Len(t, second.Results, 1)
	jobs = make(chan FileResult, 1)
	jobs <- FileResult{
		Path: file.Path, agent: file.Agent, machine: file.Machine,
		Result: second,
	}
	close(jobs)
	secondStats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, secondStats.Failed)
	require.Equal(t, 1, secondStats.Synced)
	require.Equal(t, 1, secondStats.Tombstoned)
	require.Equal(t, 3, fetches)

	fork, err = database.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	assert.NotNil(t, fork)
	archivedFork, err := database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archivedFork)

	engine.Close()
	freshEngine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(freshEngine.Close)
	third := freshEngine.files.Process(t.Context(), file)
	require.NoError(t, third.Err)
	assert.True(t, third.Skip)
	assert.Equal(t, 3, fetches,
		"a fresh engine must not fetch an unchanged complete source")
}

func TestProcessS3ClaudeForceParseBypassesPrimarylessFreshness(t *testing.T) {
	database := openTestDB(t)
	const uri = "s3://bucket/root/claude/project/force-replay.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"force-replay","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"force-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	mtime := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC).UnixNano()
	fingerprint := "s3:fingerprint:force-replay"
	parentID := "remote-box~force-replay"
	staleID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "project",
		Machine:          "remote-box",
		Agent:            "claude",
		Cwd:              "/workspace/personal/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         sessionwrite.StrPtr(uri),
		FileSize:         sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:        sessionwrite.Int64Ptr(mtime),
		FileHash:         sessionwrite.StrPtr(fingerprint),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))

	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	fetched := false
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	engine := NewDiffEngine(t.Context(), database, EngineConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	t.Cleanup(engine.Close)
	marker := engine.files.ClaudeRowlessFreshnessCacheKey(uri, fingerprint)
	engine.writer.CacheSkip(marker, mtime)
	file := parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              uri,
		Machine:           "remote-box",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	info, err := sourcefile.S3SourceFileInfo(file)
	require.NoError(t, err)

	provider, ok := providers.S3ProviderFor(file.Agent)
	require.True(t, ok)
	res := engine.files.ProcessS3Session(t.Context(), file, info, provider)
	require.NoError(t, res.Err)
	assert.True(t, fetched,
		"parse-diff must fetch and parse a primary-less S3 Claude source")
}

func TestProcessS3ClaudeChangedPrimarylessSourceUsesCurrentRowlessMarker(
	t *testing.T,
) {
	database := openTestDB(t)
	const uri = "s3://bucket/root/claude/project/changed-replay.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"changed-replay","sessionKind":"bg","message":{"content":"current question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"changed-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"current answer"}]}}`,
	}, "\n") + "\n"
	currentMtime := time.Date(2026, 8, 14, 14, 0, 0, 0, time.UTC).UnixNano()
	const currentFingerprint = "s3:fingerprint:changed-replay"
	parentID := "remote-box~changed-replay"
	staleID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	oldSize := int64(17)
	oldMtime := currentMtime - int64(time.Hour)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: staleID, Project: "project", Machine: "remote-box", Agent: "claude",
		Cwd: "/workspace/personal/project", ParentSessionID: &parentID,
		RelationshipType: "fork", FilePath: sessionwrite.StrPtr(uri),
		FileSize: &oldSize, FileMtime: &oldMtime, FileHash: sessionwrite.StrPtr("old-hash"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))

	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	var fetches int
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	t.Cleanup(engine.Close)
	file := parser.DiscoveredFile{
		Agent: parser.AgentClaude, Path: uri, Project: "project",
		Machine: "remote-box", SourceSize: int64(len(content)),
		SourceMtime: currentMtime, SourceFingerprint: currentFingerprint,
	}

	first := engine.files.Process(t.Context(), file)
	require.NoError(t, first.Err)
	require.Equal(t, 1, fetches)
	jobs := make(chan FileResult, 1)
	jobs <- FileResult{
		Path: file.Path, agent: file.Agent, machine: file.Machine,
		Result: first,
	}
	close(jobs)
	stats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, stats.Failed)

	second := engine.files.Process(t.Context(), file)
	require.NoError(t, second.Err)
	assert.True(t, second.Skip,
		"the current rowless marker must skip an unchanged replay-only source")
	assert.Equal(t, 1, fetches,
		"rowless freshness must avoid downloading the unchanged S3 object again")
}

func TestSyncAllSinceReparsesCursorS3ToolResultsFromVersion101(t *testing.T) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/cursor"
	const uri = root + "/demo-proj/11111111-2222-4333-8444-555555555555.txt"
	const sessionID = "laptop~cursor:11111111-2222-4333-8444-555555555555"
	const content = "assistant:\n[Tool call] Shell\n  command=ls\n[Tool result]\n  file1.go\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	oldFetch, oldStat := sourcefile.FetchS3Object, sourcefile.StatS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object, sourcefile.StatS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, syncfixture.MissingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	// Stub remote discovery and transport; parsing and archive writes are real.
	factory := syncfixture.FixtureFactory{Provider: &syncfixture.FixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		Discovered: []parser.SourceRef{{
			Provider: parser.AgentCursor, Key: uri, DisplayPath: uri,
			FingerprintKey: uri, ProjectHint: "demo-proj",
			Opaque: parser.S3DiscoveredSource{
				URI: uri, Project: "demo-proj",
				Machine: "laptop", Size: int64(len(content)), MtimeNS: mtime.UnixNano(),
			},
		}},
	}}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local", DisableFilesystemProjectDiscovery: true,
		ProviderFactories: []parser.ProviderFactory{factory},
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	// Recreate the old parser's missing output, keeping the S3 fingerprint intact.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "DELETE FROM tool_result_events WHERE session_id = ?", sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), "UPDATE tool_calls SET result_content = '', result_content_length = 0 WHERE session_id = ?", sessionID)
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 101))
	fetches.Store(0)
	cutoff := mtime.Add(time.Hour)
	stats = engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced, "old parser output must refresh despite the object cutoff")
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "file1.go", call.ResultEvents[0].Content)
	assert.Equal(t, "file1.go", call.ResultContent)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), sessionID))
	require.EqualValues(t, 1, fetches.Load())
	stats = engine.SyncAllSince(t.Context(), cutoff, nil)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced)
	assert.EqualValues(t, 1, fetches.Load(), "current unchanged sources must not be fetched again")
}

func TestFilterFilesByMtimeKeepsS3ChangedFingerprint(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/fingerprint.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~fingerprint",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(512),
		FileMtime: sessionwrite.Int64Ptr(mtime),
		FileHash:  sessionwrite.StrPtr("s3:fingerprint:old"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~fingerprint", db.CurrentDataVersion(),
	))

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        512,
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:new",
	}}, time.Unix(0, mtime).Add(time.Nanosecond))

	require.Len(t, got, 1)
	assert.Equal(t, path, got[0].Path)
}

func TestFilterFilesByMtimeKeepsS3ChangedSize(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/size.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~size",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(512),
		FileMtime: sessionwrite.Int64Ptr(mtime),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~size", db.CurrentDataVersion(),
	))

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  1024,
		SourceMtime: mtime,
	}}, time.Unix(0, mtime).Add(time.Nanosecond))

	require.Len(t, got, 1)
	assert.Equal(t, path, got[0].Path)
}

func TestFilterFilesByMtimeKeepsOnlyS3CodexChangedIndexTitle(t *testing.T) {
	database := openTestDB(t)
	renamedUUID := "11111111-1111-4111-8111-111111111111"
	unchangedUUID := "22222222-2222-4222-8222-222222222222"
	root := "s3://bucket/laptop/raw/codex"
	renamedPath := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		renamedUUID + ".jsonl"
	unchangedPath := root + "/2026/06/24/rollout-2026-06-24T00-01-00-" +
		unchangedUUID + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	index := `{"id":"` + renamedUUID + `","thread_name":"Renamed title","updated_at":"2026-06-24T12:30:00Z"}` + "\n" +
		`{"id":"` + unchangedUUID + `","thread_name":"Unchanged title","updated_at":"2026-06-24T12:30:00Z"}` + "\n"

	for _, seed := range []struct {
		id, path, title, hash string
		size                  int64
	}{
		{
			id:    "laptop~codex:" + renamedUUID,
			path:  renamedPath,
			title: "Original title",
			hash:  "s3:fingerprint:renamed-rollout",
			size:  101,
		},
		{
			id:    "laptop~codex:" + unchangedUUID,
			path:  unchangedPath,
			title: "Unchanged title",
			hash:  "s3:fingerprint:unchanged-rollout",
			size:  202,
		},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID:          seed.id,
			Project:     "repo",
			Machine:     "laptop",
			Agent:       "codex",
			FilePath:    sessionwrite.StrPtr(seed.path),
			FileSize:    sessionwrite.Int64Ptr(seed.size),
			FileMtime:   sessionwrite.Int64Ptr(mtime),
			FileHash:    sessionwrite.StrPtr(seed.hash),
			SessionName: sessionwrite.StrPtr(seed.title),
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			seed.id, db.CurrentDataVersion(),
		))
	}

	oldStat := sourcefile.StatS3Object
	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.FetchS3Object = oldFetch
	})
	var statCalls, fetchCalls int
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{
		{
			Agent:             parser.AgentCodex,
			Path:              renamedPath,
			Machine:           "laptop",
			SourceSize:        101,
			SourceMtime:       mtime,
			SourceFingerprint: "s3:fingerprint:renamed-rollout",
		},
		{
			Agent:             parser.AgentCodex,
			Path:              unchangedPath,
			Machine:           "laptop",
			SourceSize:        202,
			SourceMtime:       mtime,
			SourceFingerprint: "s3:fingerprint:unchanged-rollout",
		},
	}, indexMtime.Add(-time.Minute))

	require.Len(t, got, 1)
	assert.Equal(t, renamedPath, got[0].Path)
	assert.Equal(t, 1, statCalls)
	assert.Equal(t, 1, fetchCalls)
}

func TestFilterFilesByMtimeDoesNotFetchOldS3CodexIndex(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	root := "s3://bucket/laptop/raw/codex"
	path := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	index := `{"id":"` + uuid + `","thread_name":"Renamed title","updated_at":"2026-06-24T12:30:00Z"}` + "\n"

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(101),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldStat := sourcefile.StatS3Object
	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.FetchS3Object = oldFetch
	})
	var statCalls, fetchCalls int
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        101,
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	}}, indexMtime.Add(time.Minute))

	assert.Empty(t, got)
	assert.Equal(t, 1, statCalls)
	assert.Equal(t, 0, fetchCalls)
}

func TestFilterFilesByMtimeKeepsS3CodexIndexFetchError(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	root := "s3://bucket/laptop/raw/codex"
	path := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(101),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldStat := sourcefile.StatS3Object
	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.FetchS3Object = oldFetch
	})
	var fetchCalls int
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         123,
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return nil, errors.New("temporary index read failure")
	}

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        101,
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	}}, indexMtime.Add(-time.Minute))

	require.Len(t, got, 1)
	assert.Equal(t, path, got[0].Path)
	assert.Equal(t, 1, fetchCalls)
}

func TestFilterFilesByMtimeKeepsS3CodexExplicitBlankIndexTitle(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	root := "s3://bucket/laptop/raw/codex"
	path := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(101),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	index := `{"id":"` + uuid + `","thread_name":"","updated_at":"2026-06-24T12:30:00Z"}` + "\n"
	oldStat := sourcefile.StatS3Object
	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.FetchS3Object = oldFetch
	})
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        101,
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	}}, indexMtime.Add(-time.Minute))

	require.Len(t, got, 1)
	assert.Equal(t, path, got[0].Path)
}

func TestFilterFilesByMtimeSkipsS3CodexAbsentIndexSignals(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	root := "s3://bucket/laptop/raw/codex"
	path := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(101),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	for _, tc := range []struct {
		name  string
		index string
	}{
		{name: "index missing"},
		{
			name:  "session entry missing",
			index: `{"id":"22222222-2222-4222-8222-222222222222","thread_name":"Other"}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldStat := sourcefile.StatS3Object
			oldFetch := sourcefile.FetchS3Object
			t.Cleanup(func() {
				sourcefile.StatS3Object = oldStat
				sourcefile.FetchS3Object = oldFetch
			})
			var fetchCalls int
			sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
				require.Equal(t, indexPath, got)
				if tc.index == "" {
					return parser.S3Object{}, syncfixture.MissingS3ObjectError()
				}
				return parser.S3Object{
					URI:          indexPath,
					Size:         int64(len(tc.index)),
					LastModified: time.Unix(0, mtime).Add(time.Minute),
				}, nil
			}
			sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
				require.Equal(t, indexPath, got)
				fetchCalls++
				return io.NopCloser(strings.NewReader(tc.index)), nil
			}

			e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: database}})
			got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
				Agent:             parser.AgentCodex,
				Path:              path,
				Machine:           "laptop",
				SourceSize:        101,
				SourceMtime:       mtime,
				SourceFingerprint: "s3:fingerprint:rollout",
			}}, time.Unix(0, mtime).Add(time.Nanosecond))

			assert.Empty(t, got,
				"an absent index signal must not reparse an unchanged session")
			if tc.index == "" {
				assert.Equal(t, 0, fetchCalls)
			} else {
				assert.Equal(t, 1, fetchCalls)
			}
		})
	}
}

func TestPickPreferredCodexDiscoveredFileUsesS3MachinePrefix(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	root := "s3://bucket/laptop/raw/codex"
	datedPath := root + "/2026/06/24/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	archivedPath := root + "/archived_sessions/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "laptop~codex:" + uuid,
		Project:  "repo",
		Machine:  "laptop",
		Agent:    "codex",
		FilePath: sessionwrite.StrPtr(archivedPath),
	}))

	chosen := pickPreferredCodexDiscoveredFile(t.Context(), database, []parser.DiscoveredFile{
		{
			Agent:   parser.AgentCodex,
			Path:    datedPath,
			Machine: "laptop",
		},
		{
			Agent:   parser.AgentCodex,
			Path:    archivedPath,
			Machine: "laptop",
		},
	})

	assert.Equal(t, archivedPath, chosen.Path)
}

func TestS3FetchErrorDoesNotCacheSkipOrQueueLocalRetry(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/fetch-fails.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 1, 0, 0, time.UTC).UnixNano()

	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return nil, errors.New("temporary s3 failure")
	}

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(e.Close)
	res := e.files.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  123,
		SourceMtime: mtime,
	})

	require.Error(t, res.Err)
	assert.True(t, res.CacheSkip)
	assert.Equal(t, mtime, res.Mtime)
	assert.True(t, res.NoCacheSkip)

	jobs := make(chan FileResult, 1)
	jobs <- FileResult{Path: path, agent: parser.AgentClaude, Result: res}
	close(jobs)
	stats := e.collectAndBatch(t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault)
	assert.Equal(t, 1, stats.Failed)
	assert.False(t, stats.OnlyFileFailures())
	assert.Equal(t, filewatch.WatchBatch{}, stats.FileRetryBatch())
}

func TestDedupeClaudeS3IncludesSourceMachine(t *testing.T) {
	t.Parallel()
	e := bareEngine(&Engine{writer: &sessionwrite.Writer{DB: openTestDB(t)}})
	files := []parser.DiscoveredFile{
		{
			Agent:   parser.AgentClaude,
			Path:    "s3://bucket/laptop/raw/claude/proj/shared-id.jsonl",
			Machine: "laptop",
		},
		{
			Agent:   parser.AgentClaude,
			Path:    "s3://bucket/server/raw/claude/proj/shared-id.jsonl",
			Machine: "server",
		},
	}

	got := e.dedupeClaudeDiscoveredFiles(t.Context(), files)

	require.Len(t, got, 2)
	assert.ElementsMatch(t, []string{
		"s3://bucket/laptop/raw/claude/proj/shared-id.jsonl",
		"s3://bucket/server/raw/claude/proj/shared-id.jsonl",
	}, []string{got[0].Path, got[1].Path})
}

func TestDedupeCodexS3IncludesSourceMachine(t *testing.T) {
	t.Parallel()
	const uuid = "11111111-1111-4111-8111-111111111111"
	files := []parser.DiscoveredFile{
		{
			Agent: parser.AgentCodex,
			Path: "s3://bucket/laptop/raw/codex/2026/06/24/" +
				"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl",
			Machine: "laptop",
		},
		{
			Agent: parser.AgentCodex,
			Path: "s3://bucket/server/raw/codex/2026/06/24/" +
				"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl",
			Machine: "server",
		},
	}

	got := DedupeDiscoveredFiles(files)

	require.Len(t, got, 2)
	assert.ElementsMatch(t, []string{files[0].Path, files[1].Path}, []string{
		got[0].Path,
		got[1].Path,
	})
}

func TestSyncAllCodexS3DuplicatePreferenceAcrossRoots(t *testing.T) {
	for _, tc := range []struct {
		name       string
		olderRoot  string
		compressed bool
	}{
		{name: "plain before compressed", olderRoot: "s3://bucket/a/laptop/raw/codex", compressed: true},
		{name: "lexical path breaks ties", olderRoot: "s3://bucket/z/laptop/raw/codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const newerRoot = "s3://bucket/m/laptop/raw/codex"
			olderPath := tc.olderRoot + "/2026/09/01/" + compressedRolloutPlain
			newerPath := newerRoot + "/2026/09/01/" + compressedRolloutPlain
			one := syncfixture.CodexUserEntryJSON("2026-09-01T10:00:01Z", "one")
			two := syncfixture.CodexAssistantEntryJSON("2026-09-01T10:00:02Z", "new answer")
			older := compressedRolloutContent(one)
			if tc.compressed {
				olderPath += ".zst"
				older = string(zstdCompressString(t, older))
			}
			objects := map[string]string{
				olderPath: older,
				newerPath: compressedRolloutContent(one, two),
			}
			oldFetch, oldStat := sourcefile.FetchS3Object, sourcefile.StatS3Object
			t.Cleanup(func() { sourcefile.FetchS3Object, sourcefile.StatS3Object = oldFetch, oldStat })
			sourcefile.FetchS3Object = func(uri string) (io.ReadCloser, error) {
				content, ok := objects[uri]
				if !ok {
					return nil, syncfixture.MissingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
				return parser.S3Object{}, syncfixture.MissingS3ObjectError()
			}
			def, ok := parser.AgentByType(parser.AgentCodex)
			require.True(t, ok)
			provider := &syncfixture.FixtureProvider{Def: def, Caps: parser.Capabilities{
				Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
			}}
			// Stub remote listing and transport; selection, parsing and writes are real.
			for i, uri := range []string{olderPath, newerPath} {
				provider.Discovered = append(provider.Discovered, parser.SourceRef{
					Provider: parser.AgentCodex, Key: uri, DisplayPath: uri,
					ConfiguredRoot: []string{tc.olderRoot, newerRoot}[i], FingerprintKey: uri,
					Opaque: parser.S3DiscoveredSource{
						URI: uri, Machine: "laptop", Size: int64(len(objects[uri])),
						MtimeNS: time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC).UnixNano(),
					},
				})
			}
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {tc.olderRoot, newerRoot}},
				Machine:   "local", DisableFilesystemProjectDiscovery: true,
				ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)
			const sessionID = "laptop~" + compressedRolloutSession
			assert.Equal(t, []string{"one", "new answer"}, syncfixture.MessageContents(t, database, sessionID))
			assert.Equal(t, newerPath, database.GetSessionFilePath(t.Context(), sessionID))
		})
	}
}

func TestSyncSingleSessionS3PreservesStoredMachine(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/manual-id.jsonl"
	first := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	second := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello again").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi again.").
		String()
	mtime := time.Date(2026, 6, 24, 13, 0, 0, 0, time.UTC).UnixNano()

	var currentContent atomic.Value
	currentContent.Store(first)
	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(currentContent.Load().(string))), nil
	}
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(currentContent.Load().(string))),
			LastModified: time.Unix(0, mtime),
		}, nil
	}
	sourcefile.StatClaudeS3Session = sourcefile.StatS3Object

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/laptop/raw/claude"},
		},
	})
	res := e.files.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(first)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)
	initial, err := database.GetSessionFull(
		t.Context(), "laptop~manual-id",
	)
	require.NoError(t, err)
	require.NotNil(t, initial)

	currentContent.Store(second)
	require.NoError(t, e.SyncSingleSession("laptop~manual-id"))

	sess, err := database.GetSessionFull(t.Context(), "laptop~manual-id")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "laptop", sess.Machine)
	assert.Equal(t, initial.Project, sess.Project)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
	raw, err := database.GetSessionFull(t.Context(), "manual-id")
	require.NoError(t, err)
	assert.Nil(t, raw)
}

func TestSyncSingleSessionS3WithoutMachineNamespaceUpdatesRawID(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/claude/test-proj/manual-id.jsonl"
	first := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	second := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello again").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi again.").
		String()
	mtime := time.Date(2026, 6, 24, 13, 1, 0, 0, time.UTC).UnixNano()

	var currentContent atomic.Value
	currentContent.Store(first)
	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(currentContent.Load().(string))), nil
	}
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(currentContent.Load().(string))),
			LastModified: time.Unix(0, mtime),
		}, nil
	}
	sourcefile.StatClaudeS3Session = sourcefile.StatS3Object

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/claude"},
		},
	})
	res := e.files.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		SourceSize:  int64(len(first)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)
	initial, err := database.GetSessionFull(t.Context(), "manual-id")
	require.NoError(t, err)
	require.NotNil(t, initial)
	assert.Equal(t, "central", initial.Machine)

	currentContent.Store(second)
	require.NoError(t, e.SyncSingleSession("manual-id"))

	sess, err := database.GetSessionFull(t.Context(), "manual-id")
	require.NoError(t, err)
	require.NotNil(t, sess)
	msgs, err := database.GetAllMessages(t.Context(), "manual-id")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Hello again", msgs[0].Content)
	assert.Equal(t, "central", sess.Machine)
	assert.Equal(t, path, sessionwrite.DerefString(sess.FilePath))
	namespaced, err := database.GetSessionFull(
		t.Context(), "central~manual-id",
	)
	require.NoError(t, err)
	assert.Nil(t, namespaced)
}

func TestSourceMtimeS3RawSessionUsesObjectMetadata(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/claude/test-proj/manual-id.jsonl"
	mtime := time.Date(2026, 6, 24, 13, 2, 0, 0, time.UTC)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "manual-id",
		Project:   "test-proj",
		Machine:   "central",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(128),
		FileMtime: sessionwrite.Int64Ptr(mtime.Add(-time.Minute).UnixNano()),
	}))

	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: mtime,
		}, nil
	}
	sourcefile.StatClaudeS3Session = sourcefile.StatS3Object

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/claude"},
		},
	})

	assert.Equal(t, mtime.UnixNano(), e.SourceMtime(t.Context(), "manual-id"))
}

func TestSourceMtimeS3HostPrefixedClaudeUsesSidecarMetadata(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/manual-id.jsonl"
	transcriptMtime := time.Date(2026, 6, 24, 13, 5, 0, 0, time.UTC)
	sidecarMtime := transcriptMtime.Add(time.Minute)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~manual-id",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(128),
		FileMtime: sessionwrite.Int64Ptr(transcriptMtime.UnixNano()),
	}))

	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         128,
			LastModified: transcriptMtime,
		}, nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: sidecarMtime,
		}, nil
	}

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/laptop/raw/claude"},
		},
	})

	assert.Equal(
		t,
		sidecarMtime.UnixNano(),
		e.SourceMtime(t.Context(), "laptop~manual-id"),
	)
}

func TestSourceMtimeS3IcodemateUsesSidecarMetadata(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/icodemate/test-proj/manual-id.jsonl"
	transcriptMtime := time.Date(2026, 6, 24, 13, 5, 0, 0, time.UTC)
	sidecarMtime := transcriptMtime.Add(time.Minute)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~icodemate:manual-id",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "icodemate",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(128),
		FileMtime: sessionwrite.Int64Ptr(transcriptMtime.UnixNano()),
	}))

	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         128,
			LastModified: transcriptMtime,
		}, nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: sidecarMtime,
		}, nil
	}

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentIcodemate: {"s3://bucket/laptop/raw/icodemate"},
		},
	})

	assert.Equal(t, sidecarMtime.UnixNano(),
		e.SourceMtime(t.Context(), "laptop~icodemate:manual-id"))
}

// TestFilterFilesByMtimeAppliesCutoffToProviderDiscoveredClaudeS3 pins that a
// provider-discovered Claude s3:// object (one carrying a ProviderSource, as
// emitted by discoverProviderSources) is still subject to the incremental-sync
// mtime cutoff. The Claude provider cannot Fingerprint an s3:// URI; without the
// s3:// short-circuit in discoveredFileEffectiveMtime that error makes
// filterFilesByMtime keep every old object, defeating the cutoff.
func TestFilterFilesByMtimeAppliesCutoffToProviderDiscoveredClaudeS3(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/old.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "laptop~old",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(512),
		FileMtime: sessionwrite.Int64Ptr(mtime),
		FileHash:  sessionwrite.StrPtr("s3:fingerprint:stable"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~old", db.CurrentDataVersion(),
	))

	claudeFactory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok, "claude provider factory must be registered")
	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB: database,
		},
	}), &sessionwrite.SourceSet{
		ProviderFactories: map[parser.AgentType]parser.ProviderFactory{
			parser.AgentClaude: claudeFactory,
		},
	})

	source := parser.SourceRef{
		Provider:       parser.AgentClaude,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
	}
	// Cutoff is after the object's mtime and the object is unchanged, so it must
	// be filtered out. A registered factory means discoveredFileEffectiveMtime
	// would (pre-fix) route the s3:// source into provider Fingerprint and error.
	got := e.filterFilesByMtime(t.Context(), []parser.DiscoveredFile{{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        512,
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:stable",
		ProviderSource:    &source,
		ProviderProcess:   true,
	}}, time.Unix(0, mtime).Add(time.Hour))

	assert.Empty(t, got,
		"an unchanged old provider-discovered Claude S3 object must be cut off")
}

// scopeRecordingS3Factory is a Claude provider factory whose discovery emits a
// fixed s3:// source and records the roots each provider was constructed with,
// so a scoped pass's root filtering is observable.
type scopeRecordingS3Factory struct {
	source parser.SourceRef
	roots  [][]string
}

func (f *scopeRecordingS3Factory) Definition() parser.AgentDef {
	return parser.AgentDef{
		Type:        parser.AgentClaude,
		DisplayName: "Claude Code",
		FileBased:   true,
	}
}

func (f *scopeRecordingS3Factory) Capabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported,
		},
	}
}

func (f *scopeRecordingS3Factory) NewProvider(
	cfg parser.ProviderConfig,
) parser.Provider {
	f.roots = append(f.roots, append([]string(nil), cfg.Roots...))
	return scopeRecordingS3Provider{
		Def:    f.Definition(),
		Caps:   f.Capabilities(),
		source: f.source,
	}
}

type scopeRecordingS3Provider struct {
	parser.ProviderBase
	source parser.SourceRef
}

func (p scopeRecordingS3Provider) Discover(
	context.Context,
) ([]parser.SourceRef, error) {
	return []parser.SourceRef{p.source}, nil
}

func (p scopeRecordingS3Provider) FindSource(
	context.Context, parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return parser.SourceRef{}, false, nil
}

func (p scopeRecordingS3Provider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{}, nil
}

func (p scopeRecordingS3Provider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

// TestSyncRootsSinceScopedRemoteRootSyncsNewObject covers the seam the
// daemon's periodic remote-source pass relies on: SyncRootsSince scoped to a
// configured s3:// root discovers and syncs a new remote object, and the
// provider is constructed with only the remote root so the pass never walks
// the provider's local roots.
func TestSyncRootsSinceScopedRemoteRootSyncsNewObject(t *testing.T) {
	database := openTestDB(t)
	localRoot := t.TempDir()
	const remoteRoot = "s3://bucket/remote-box/raw/claude"
	const uri = remoteRoot + "/test-proj/new-session.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello from S3").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC).UnixNano()

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}

	factory := &scopeRecordingS3Factory{source: parser.SourceRef{
		Provider:       parser.AgentClaude,
		Key:            uri,
		DisplayPath:    uri,
		FingerprintKey: uri,
		ProjectHint:    "test-proj",
		Opaque: parser.S3DiscoveredSource{
			URI:         uri,
			Project:     "test-proj",
			Machine:     "remote-box",
			Size:        int64(len(content)),
			MtimeNS:     mtime,
			Fingerprint: "s3:fingerprint:new-session",
		},
	}}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {localRoot, remoteRoot},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	// Reset after the engine-construction probe from buildProviderStatHashers
	// which calls NewProvider with empty roots for the type assertion.
	factory.roots = nil

	stats := engine.SyncRootsSince(
		t.Context(), []string{remoteRoot}, time.Time{}, nil,
	)

	assert.Equal(t, 1, stats.Synced, "the new S3 object must sync")
	assert.Zero(t, stats.Failed)
	require.Equal(t, [][]string{{remoteRoot}}, factory.roots,
		"the scoped pass must construct the provider with only the remote root")
	sess, err := database.GetSessionFull(
		t.Context(), "remote-box~new-session",
	)
	require.NoError(t, err)
	require.NotNil(t, sess, "the synced S3 session must be queryable")
	assert.Equal(t, "remote-box", sess.Machine)
	require.NotNil(t, sess.FilePath)
	assert.Equal(t, uri, *sess.FilePath,
		"the stored source must be the s3:// URI, not a temp path")
}

func TestSyncRootsSinceTombstonesStaleClaudeS3Fork(t *testing.T) {
	database := openTestDB(t)
	const remoteRoot = "s3://bucket/remote-box/raw/claude"
	const uri = remoteRoot + "/test-proj/new-session.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello from S3").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC).UnixNano()
	staleID := "remote-box~new-session-11111111-2222-4333-8444-555555555555"
	parentID := "remote-box~new-session"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "test-proj",
		Machine:          "remote-box",
		Agent:            "claude",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         sessionwrite.StrPtr(uri),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}

	factory := &scopeRecordingS3Factory{source: parser.SourceRef{
		Provider:       parser.AgentClaude,
		Key:            uri,
		DisplayPath:    uri,
		FingerprintKey: uri,
		ProjectHint:    "test-proj",
		Opaque: parser.S3DiscoveredSource{
			URI:         uri,
			Project:     "test-proj",
			Machine:     "remote-box",
			Size:        int64(len(content)),
			MtimeNS:     mtime,
			Fingerprint: "s3:fingerprint:new-session",
		},
	}}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {remoteRoot},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	first := engine.SyncRootsSince(
		t.Context(), []string{remoteRoot}, time.Time{}, nil,
	)
	require.Zero(t, first.Failed)
	stale, err := database.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	require.NotNil(t, stale)
	assert.Nil(t, stale.DeletedAt,
		"the first pass must preserve a fork without deletion authority")

	second := engine.SyncRootsSince(
		t.Context(), []string{remoteRoot}, time.Time{}, nil,
	)
	require.Zero(t, second.Failed)
	stale, err = database.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestSyncRootsSinceSkipsZeroResultClaudeS3SourceWithOnlyRejectedFork(
	t *testing.T,
) {
	database := openTestDB(t)
	const remoteRoot = "s3://bucket/remote-box/raw/claude"
	const uri = remoteRoot + "/test-proj/replay-session.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"replay-session","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"replay-session","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	mtime := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC).UnixNano()
	parentID := "remote-box~replay-session"
	allowedID := parentID + "-11111111-2222-4333-8444-555555555555"
	rejectedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for id, cwd := range map[string]string{
		allowedID:  "/workspace/work/project",
		rejectedID: "/workspace/personal/project",
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID:               id,
			Project:          "test-proj",
			Machine:          "remote-box",
			Agent:            "claude",
			Cwd:              cwd,
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         sessionwrite.StrPtr(uri),
			FileSize:         sessionwrite.Int64Ptr(int64(len(content))),
			FileMtime:        sessionwrite.Int64Ptr(mtime),
			FileHash:         sessionwrite.StrPtr("s3:fingerprint:replay-session"),
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(), id, 0))
	}
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID:       allowedID,
			Machine:  "remote-box",
			Agent:    "claude",
			FilePath: uri,
		}},
	))

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
	})
	fetches := 0
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}

	factory := &scopeRecordingS3Factory{source: parser.SourceRef{
		Provider:       parser.AgentClaude,
		Key:            uri,
		DisplayPath:    uri,
		FingerprintKey: uri,
		ProjectHint:    "test-proj",
		Opaque: parser.S3DiscoveredSource{
			URI:         uri,
			Project:     "test-proj",
			Machine:     "remote-box",
			Size:        int64(len(content)),
			MtimeNS:     mtime,
			Fingerprint: "s3:fingerprint:replay-session",
		},
	}}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {remoteRoot},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
		ProviderFactories:  []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	first := engine.SyncRootsSince(
		t.Context(), []string{remoteRoot}, time.Time{}, nil,
	)
	require.Zero(t, first.Failed)
	require.Equal(t, 1, fetches,
		"an actionable stale fork must force a complete source parse")
	allowed, err := database.GetSessionFull(t.Context(), allowedID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, allowed)

	second := engine.SyncRootsSince(
		t.Context(), []string{remoteRoot}, time.Time{}, nil,
	)
	require.Zero(t, second.Failed)
	assert.Equal(t, 1, second.Skipped)
	assert.Equal(t, 1, fetches,
		"unchanged source freshness must prevent another S3 download")
	stale, err := database.GetSession(t.Context(), rejectedID)
	require.NoError(t, err)
	assert.NotNil(t, stale,
		"the CWD-rejected stale fork must remain active")
}

func TestProcessS3ClaudeSourceMissingPrimaryUsesRowlessMarker(
	t *testing.T,
) {
	database := openTestDB(t)
	const uri = "s3://bucket/root/claude/project/missing-primary.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"missing-primary","sessionKind":"bg","message":{"content":"current question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"missing-primary","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"current answer"}]}}`,
	}, "\n") + "\n"
	currentMtime := time.Date(2026, 8, 14, 14, 0, 0, 0, time.UTC).UnixNano()
	const currentFingerprint = "s3:fingerprint:missing-primary"
	parentID := "remote-box~missing-primary"
	staleID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	oldSize := int64(17)
	oldMtime := currentMtime - int64(time.Hour)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: parentID, Project: "project", Machine: "remote-box",
		Agent: "claude", Cwd: "/workspace/work/project", FilePath: sessionwrite.StrPtr(uri),
		FileSize: &oldSize, FileMtime: &oldMtime, FileHash: sessionwrite.StrPtr("old-hash"),
	}))
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: parentID, Machine: "remote-box", Agent: "claude", FilePath: uri,
		}},
	))
	tombstoned, err := database.MarkSessionSourceMissing(
		t.Context(), "remote-box", "claude", parentID, uri,
	)
	require.NoError(t, err)
	require.True(t, tombstoned, "seed a source-missing canonical primary")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: staleID, Project: "project", Machine: "remote-box", Agent: "claude",
		Cwd: "/workspace/personal/project", ParentSessionID: &parentID,
		RelationshipType: "fork", FilePath: sessionwrite.StrPtr(uri),
		FileSize: &oldSize, FileMtime: &oldMtime, FileHash: sessionwrite.StrPtr("old-hash"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))

	oldFetch := sourcefile.FetchS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object = oldFetch })
	var fetches int
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	t.Cleanup(engine.Close)
	file := parser.DiscoveredFile{
		Agent: parser.AgentClaude, Path: uri, Project: "project",
		Machine: "remote-box", SourceSize: int64(len(content)),
		SourceMtime: currentMtime, SourceFingerprint: currentFingerprint,
	}

	first := engine.files.Process(t.Context(), file)
	require.NoError(t, first.Err)
	require.Equal(t, 1, fetches)
	jobs := make(chan FileResult, 1)
	jobs <- FileResult{
		Path: file.Path, agent: file.Agent, machine: file.Machine,
		Result: first,
	}
	close(jobs)
	stats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, stats.Failed)

	second := engine.files.Process(t.Context(), file)
	require.NoError(t, second.Err)
	assert.True(t, second.Skip,
		"a source-missing primary must not hide the rowless marker")
	assert.Equal(t, 1, fetches,
		"rowless freshness must avoid downloading the unchanged S3 object again")
	primary, err := database.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, primary)
}

// An oversized Cursor object is a skip on the first S3 pass, not an
// uncounted empty result. The skip cache keeps its object fingerprint, so
// later passes do not fetch it again until the object changes.
func TestSyncAllCursorS3OversizedTranscriptIsSkipped(t *testing.T) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/cursor"
	const uri = root + "/demo-proj/11111111-2222-4333-8444-666666666666.jsonl"
	content := `{"role":"user","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("x", 11<<20) + `"}]}}` + "\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	oldFetch, oldStat := sourcefile.FetchS3Object, sourcefile.StatS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object, sourcefile.StatS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, syncfixture.MissingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	factory := syncfixture.FixtureFactory{Provider: &syncfixture.FixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		Discovered: []parser.SourceRef{{
			Provider: parser.AgentCursor, Key: uri, DisplayPath: uri,
			FingerprintKey: uri, ProjectHint: "demo-proj",
			Opaque: parser.S3DiscoveredSource{
				URI: uri, Project: "demo-proj",
				Machine: "laptop", Size: int64(len(content)), MtimeNS: mtime.UnixNano(),
				Fingerprint: "etag-1",
			},
		}},
	}}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local", DisableFilesystemProjectDiscovery: true,
		ProviderFactories: []parser.ProviderFactory{factory},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced)
	assert.Equal(t, 1, stats.Skipped)
	assert.EqualValues(t, 1, fetches.Load())

	for range 2 {
		stats = engine.SyncAll(t.Context(), nil)
		assert.Zero(t, stats.Failed)
		assert.Equal(t, 1, stats.Skipped)
	}
	assert.EqualValues(t, 1, fetches.Load(), "an unchanged oversized object must not be fetched again")

	discovered := factory.Provider.Discovered[0].Opaque.(parser.S3DiscoveredSource)
	discovered.Fingerprint = "etag-2"
	factory.Provider.Discovered[0].Opaque = discovered
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Skipped)
	assert.EqualValues(t, 2, fetches.Load(), "a changed object must be fetched again")
}

// Raising cursor_max_transcript_mb fetches and imports an S3 Cursor object
// that an earlier pass skip-cached as oversized, with or without an object
// fingerprint and across a restart. These tests change the process-wide cap,
// so they must not run in parallel.
func TestSyncAllCursorS3RaisedCapImportsSkippedObject(t *testing.T) {
	for _, tt := range []struct {
		name        string
		fingerprint string
		restart     bool
	}{
		{name: "etag", fingerprint: "etag-1"},
		{name: "etag after restart", fingerprint: "etag-1", restart: true},
		{name: "no fingerprint", fingerprint: ""},
		{name: "no fingerprint after restart", fingerprint: "", restart: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testCursorS3RaisedCapImportsSkippedObject(t, tt.fingerprint, tt.restart)
		})
	}
}

func testCursorS3RaisedCapImportsSkippedObject(t *testing.T, fingerprint string, restart bool) {
	t.Helper()
	t.Cleanup(func() { parser.SetCursorMaxTranscriptMB(0) })
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/cursor"
	const uri = root + "/demo-proj/11111111-2222-4333-8444-777777777777.jsonl"
	content := `{"role":"user","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("x", 11<<20) + `"}]}}` + "\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	oldFetch, oldStat := sourcefile.FetchS3Object, sourcefile.StatS3Object
	t.Cleanup(func() { sourcefile.FetchS3Object, sourcefile.StatS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, syncfixture.MissingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	factory := syncfixture.FixtureFactory{Provider: &syncfixture.FixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		Discovered: []parser.SourceRef{{
			Provider: parser.AgentCursor, Key: uri, DisplayPath: uri,
			FingerprintKey: uri, ProjectHint: "demo-proj",
			Opaque: parser.S3DiscoveredSource{
				URI: uri, Project: "demo-proj",
				Machine: "laptop", Size: int64(len(content)), MtimeNS: mtime.UnixNano(),
				Fingerprint: fingerprint,
			},
		}},
	}}
	newEngine := func() *Engine {
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
			Machine:   "local", DisableFilesystemProjectDiscovery: true,
			ProviderFactories: []parser.ProviderFactory{factory},
		})
		t.Cleanup(engine.Close)
		return engine
	}
	engine := newEngine()

	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Skipped)
	require.EqualValues(t, 1, fetches.Load())
	stats = engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Skipped)
	require.EqualValues(t, 1, fetches.Load(), "an unchanged oversized object stays cached")

	if restart {
		engine = newEngine()
	}
	parser.SetCursorMaxTranscriptMB(12)
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)
	assert.EqualValues(t, 2, fetches.Load())
	sess, err := database.GetSession(t.Context(), "laptop~cursor:11111111-2222-4333-8444-777777777777")
	require.NoError(t, err)
	require.NotNil(t, sess)
}
