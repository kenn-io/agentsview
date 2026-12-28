package sync

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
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
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProcessS3ChangedSourceFullParseCause(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			database := openTestDB(t)
			e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}
			contents := map[string]string{}
			var files []parser.DiscoveredFile
			for i, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
				var path, content string
				if agent == parser.AgentClaude {
					path = "s3://bucket/laptop/raw/claude/project/" + id + ".jsonl"
					content = testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").String()
				} else {
					path = "s3://bucket/laptop/raw/codex/2026/06/24/rollout-2026-06-24T00-00-00-" + id + ".jsonl"
					content = testjsonl.NewSessionBuilder().AddCodexMeta("2024-01-01T00:00:00Z", id, "/repo", "codex").AddCodexMessage("2024-01-01T00:00:01Z", "user", "hello").String()
				}
				contents[path] = content
				files = append(files, parser.DiscoveredFile{Agent: agent, Path: path, Project: "project", Machine: "laptop", SourceSize: int64(len(content)), SourceMtime: int64(i+1) * int64(time.Second), SourceFingerprint: "initial"})
			}
			oldFetch, oldStat := fetchS3Object, statS3Object
			t.Cleanup(func() { fetchS3Object, statS3Object = oldFetch, oldStat })
			fetchS3Object = func(path string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(contents[path])), nil }
			statS3Object = func(string) (parser.S3Object, error) { return parser.S3Object{}, missingS3ObjectError() }
			logs := captureCompressedRolloutLog(t)
			for _, file := range files {
				res := e.processFile(t.Context(), file)
				require.NoError(t, res.err)
				require.Len(t, res.results, 1)
				written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: res.results[0].Session, Msgs: res.results[0].Messages, ForceReplace: res.forceReplace}}, sessionwrite.ModeDefault, false)
				res.retentionLease.Release()
				res.releaseStaged()
				require.Equal(t, 1, written)
				require.Zero(t, failed)
			}
			assert.NotContains(t, logs.String(), "full parse "+string(agent)+" ")
			id := "laptop~11111111-1111-4111-8111-111111111111"
			if agent == parser.AgentCodex {
				id = "laptop~codex:11111111-1111-4111-8111-111111111111"
			}
			require.NoError(t, database.BaselineActiveSessionSourceOwnerships(t.Context(), []db.SessionSourceOwnership{{ID: id, Machine: "laptop", Agent: string(agent), FilePath: files[0].Path}}))
			marked, err := database.MarkSessionSourceMissing(t.Context(), "laptop", string(agent), id, files[0].Path)
			require.NoError(t, err)
			require.True(t, marked)
			restored := e.processFile(t.Context(), files[0])
			require.NoError(t, restored.err)
			require.False(t, restored.skip)
			require.Len(t, restored.results, 1)
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": source restored")
			written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: restored.results[0].Session, Msgs: restored.results[0].Messages, ForceReplace: restored.forceReplace}}, sessionwrite.ModeDefault, false)
			restored.retentionLease.Release()
			restored.releaseStaged()
			require.Equal(t, 1, written)
			require.Zero(t, failed)
			files[0].SourceFingerprint = "changed"
			changed := e.processFile(t.Context(), files[0])
			require.NoError(t, changed.err)
			require.False(t, changed.skip)
			changed.retentionLease.Release()
			changed.releaseStaged()
			unchanged := e.processFile(t.Context(), files[1])
			require.NoError(t, unchanged.err)
			assert.True(t, unchanged.skip)
			unchanged.retentionLease.Release()
			unchanged.releaseStaged()
			assert.Equal(t, 2, strings.Count(logs.String(), "full parse "+string(agent)+" "))
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": source changed")
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET project = '' WHERE id = ?", id)
				return err
			}))
			files[0].SourceFingerprint = "initial"
			repair := e.processFile(t.Context(), files[0])
			require.NoError(t, repair.err)
			require.False(t, repair.skip)
			repair.retentionLease.Release()
			repair.releaseStaged()
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": project needs reparse")
		})
	}
}

func TestProcessFileS3UsesObjectMetadataToSkipBeforeFetch(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/root/codex/rollout-2026-06-24T00-00-00-" +
		uuid + ".jsonl"
	size := int64(2048)
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	sess := db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "agentsview",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(size),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		SessionName: sessionwrite.StrPtr("Stored title"),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	var fetched bool
	fetchS3Object = func(string) (io.ReadCloser, error) {
		fetched = true
		return io.NopCloser(strings.NewReader("")), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  size,
		SourceMtime: mtime,
	})
	require.NoError(t, res.err)
	assert.True(t, res.skip, "unchanged S3 object should skip")
	assert.False(t, fetched, "unchanged S3 object should not be fetched")
}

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

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetches int
	fetchS3Object = func(got string) (io.ReadCloser, error) {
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
	first := engine.processFile(t.Context(), file)
	require.NoError(t, first.err)
	require.Len(t, first.results, 2)
	jobs := make(chan syncJob, 1)
	jobs <- syncJob{
		path: file.Path, agent: file.Agent, machine: file.Machine,
		processResult: first,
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
	truncated := engine.processFile(t.Context(), file)
	require.NoError(t, truncated.err)
	jobs = make(chan syncJob, 1)
	jobs <- syncJob{
		path: file.Path, agent: file.Agent, machine: file.Machine,
		processResult: truncated,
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
	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	require.Len(t, second.results, 1)
	jobs = make(chan syncJob, 1)
	jobs <- syncJob{
		path: file.Path, agent: file.Agent, machine: file.Machine,
		processResult: second,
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
	assertSourceMissingState(t, archivedFork)

	engine.Close()
	freshEngine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(freshEngine.Close)
	third := freshEngine.processFile(t.Context(), file)
	require.NoError(t, third.err)
	assert.True(t, third.skip)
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

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := false
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	engine := NewDiffEngine(t.Context(), database, EngineConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	t.Cleanup(engine.Close)
	marker := engine.claudeRowlessFreshnessCacheKey(uri, fingerprint)
	engine.writer.CacheSkip(marker, mtime)
	file := parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              uri,
		Machine:           "remote-box",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	info, err := s3SourceFileInfo(file)
	require.NoError(t, err)

	provider, ok := providers.S3ProviderFor(file.Agent)
	require.True(t, ok)
	res := engine.processS3Session(t.Context(), file, info, provider)
	require.NoError(t, res.err)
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

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetches int
	fetchS3Object = func(got string) (io.ReadCloser, error) {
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

	first := engine.processFile(t.Context(), file)
	require.NoError(t, first.err)
	require.Equal(t, 1, fetches)
	jobs := make(chan syncJob, 1)
	jobs <- syncJob{
		path: file.Path, agent: file.Agent, machine: file.Machine,
		processResult: first,
	}
	close(jobs)
	stats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, stats.Failed)

	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.True(t, second.skip,
		"the current rowless marker must skip an unchanged replay-only source")
	assert.Equal(t, 1, fetches,
		"rowless freshness must avoid downloading the unchanged S3 object again")
}

func TestProcessFileS3SameMetadataDifferentFingerprintFetches(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/fingerprint.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	sess := db.Session{
		ID:        "laptop~fingerprint",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime: sessionwrite.Int64Ptr(mtime),
		FileHash:  sessionwrite.StrPtr("s3:fingerprint:old"),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetched bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:new",
	})

	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetched)
	require.Len(t, res.results, 1)
	assert.Equal(t, "s3:fingerprint:new", res.results[0].Session.File.Hash)
}

func TestProcessFileS3ChangedFingerprintReplacesStoredMessages(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/fingerprint-rewrite.jsonl"
	first := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Reply").
		String()
	second := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "HELLO").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "REPLY").
		String()
	require.Len(t, second, len(first), "test fixture must keep size stable")
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	var content atomic.Value
	content.Store(first)
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(content.Load().(string))), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(first)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:first",
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         res.results[0].Session,
		Msgs:         res.results[0].Messages,
		ForceReplace: res.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	content.Store(second)
	res = e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(second)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:second",
	})
	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.Len(t, res.results, 1)
	written, _, failed, _ = e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         res.results[0].Session,
		Msgs:         res.results[0].Messages,
		ForceReplace: res.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	msgs, err := database.GetAllMessages(
		t.Context(), "laptop~fingerprint-rewrite",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "HELLO", msgs[0].Content)
	assert.Equal(t, "REPLY", msgs[1].Content)
}

func TestProcessFileS3ChangedFingerprintBypassesMtimeSkipCache(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/cached.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetched bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{
		writer: sessionwrite.Writer{
			DB:        database,
			SkipCache: map[string]int64{path: mtime},
		},
	}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:new",
	})

	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetched)
	require.Len(t, res.results, 1)
}

func TestProcessFileS3RestoredSessionBypassesSkipCache(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/restored.jsonl"
	first := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Before").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "old reply").
		String()
	second := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "After!").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "new reply").
		String()
	require.Len(t, second, len(first), "test fixture must keep size stable")
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	const fingerprint = "s3:fingerprint:stable"

	var content atomic.Value
	content.Store(first)
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetchCalls atomic.Int64
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetchCalls.Add(1)
		return io.NopCloser(strings.NewReader(content.Load().(string))), nil
	}

	e := &Engine{
		writer: sessionwrite.Writer{
			DB:               database,
			SkipCache:        make(map[string]int64),
			SkipFingerprints: make(map[string]string),
			SkipHashKeys:     make(map[string]string),
		},
		ephemeral: true,
	}
	file := parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(first)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	initial := e.processFile(t.Context(), file)
	require.NoError(t, initial.err)
	require.Len(t, initial.results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         initial.results[0].Session,
		Msgs:         initial.results[0].Messages,
		ForceReplace: initial.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	e.writer.CacheSkip(path, mtime, fingerprint)

	require.NoError(t, database.SoftDeleteSession(t.Context(), "laptop~restored"))
	content.Store(second)
	restored, err := database.RestoreSession(t.Context(), "laptop~restored")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	require.Less(t, database.GetSessionDataVersion(t.Context(), "laptop~restored"),
		db.CurrentDataVersion())
	fetchCalls.Store(0)

	result := e.processFile(t.Context(), file)

	require.NoError(t, result.err)
	assert.False(t, result.skip,
		"restore-invalidated data must bypass an unchanged S3 cache entry")
	assert.EqualValues(t, 1, fetchCalls.Load())
	require.Len(t, result.results, 1)
	require.Len(t, result.results[0].Messages, 2)
	assert.Equal(t, "After!", result.results[0].Messages[0].Content)
	written, _, failed, _ = e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         result.results[0].Session,
		Msgs:         result.results[0].Messages,
		ForceReplace: result.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	stored, err := database.GetAllMessages(t.Context(), "laptop~restored")
	require.NoError(t, err)
	require.Len(t, stored, 2)
	assert.Equal(t, "After!", stored[0].Content)
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(t.Context(), "laptop~restored"))
}

func TestSyncAllSinceReparsesCursorS3ToolResultsFromVersion101(t *testing.T) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/cursor"
	const uri = root + "/demo-proj/11111111-2222-4333-8444-555555555555.txt"
	const sessionID = "laptop~cursor:11111111-2222-4333-8444-555555555555"
	const content = "assistant:\n[Tool call] Shell\n  command=ls\n[Tool result]\n  file1.go\n"
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	oldFetch, oldStat := fetchS3Object, statS3Object
	t.Cleanup(func() { fetchS3Object, statS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, missingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	// Stub remote discovery and transport; parsing and archive writes are real.
	factory := processFixtureFactory{provider: &processFixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		discovered: []parser.SourceRef{{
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

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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

	oldStat := statS3Object
	oldFetch := fetchS3Object
	t.Cleanup(func() {
		statS3Object = oldStat
		fetchS3Object = oldFetch
	})
	var statCalls, fetchCalls int
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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

	oldStat := statS3Object
	oldFetch := fetchS3Object
	t.Cleanup(func() {
		statS3Object = oldStat
		fetchS3Object = oldFetch
	})
	var statCalls, fetchCalls int
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		statCalls++
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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

	oldStat := statS3Object
	oldFetch := fetchS3Object
	t.Cleanup(func() {
		statS3Object = oldStat
		fetchS3Object = oldFetch
	})
	var fetchCalls int
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         123,
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		fetchCalls++
		return nil, errors.New("temporary index read failure")
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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
	oldStat := statS3Object
	oldFetch := fetchS3Object
	t.Cleanup(func() {
		statS3Object = oldStat
		fetchS3Object = oldFetch
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         int64(len(index)),
			LastModified: indexMtime,
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, indexPath, got)
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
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
			oldStat := statS3Object
			oldFetch := fetchS3Object
			t.Cleanup(func() {
				statS3Object = oldStat
				fetchS3Object = oldFetch
			})
			var fetchCalls int
			statS3Object = func(got string) (parser.S3Object, error) {
				require.Equal(t, indexPath, got)
				if tc.index == "" {
					return parser.S3Object{}, missingS3ObjectError()
				}
				return parser.S3Object{
					URI:          indexPath,
					Size:         int64(len(tc.index)),
					LastModified: time.Unix(0, mtime).Add(time.Minute),
				}, nil
			}
			fetchS3Object = func(got string) (io.ReadCloser, error) {
				require.Equal(t, indexPath, got)
				fetchCalls++
				return io.NopCloser(strings.NewReader(tc.index)), nil
			}

			e := &Engine{writer: sessionwrite.Writer{DB: database}}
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

func TestProcessFileS3CodexReparsesStaleProjectBeforeSkip(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			"2024-01-01T00:00:00Z",
			uuid,
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
		).
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "review this").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	sess := db.Session{
		ID:        "laptop~codex:" + uuid,
		Project:   "roborev_ci_28293_3831737461",
		Machine:   "laptop",
		Agent:     "codex",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime: sessionwrite.Int64Ptr(mtime),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetched bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, missingS3ObjectError()
		}
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: mtime,
	})
	t.Cleanup(res.releaseStaged)

	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetched)
	require.Len(t, res.results, 1)
	assert.False(t, parser.NeedsProjectReparse(res.results[0].Session.Project))
}

func TestProcessFileS3CodexIndexFetchErrorDoesNotSkip(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr("s3:fingerprint:rollout"),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldStat := statS3Object
	oldFetch := fetchS3Object
	t.Cleanup(func() {
		statS3Object = oldStat
		fetchS3Object = oldFetch
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         123,
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == path {
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		}
		require.Equal(t, indexPath, got)
		return nil, errors.New("temporary index read failure")
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})

	require.Error(t, res.err)
	assert.False(t, res.skip)
	assert.True(t, res.noCacheSkip)
	assert.False(t, fetchedRollout)
}

func TestProcessFileS3SameMetadataDifferentURIRewritesSourcePath(t *testing.T) {
	database := openTestDB(t)
	oldPath := "s3://bucket/laptop/raw/claude/test-proj/path-change.jsonl"
	newPath := "s3://bucket/laptop/raw/claude-copy/test-proj/path-change.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 30, 0, time.UTC).UnixNano()

	sess := db.Session{
		ID:        "laptop~path-change",
		Project:   "test-proj",
		Machine:   "laptop",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(oldPath),
		FileSize:  sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime: sessionwrite.Int64Ptr(mtime),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetched bool
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, newPath, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Engine{writer: sessionwrite.Writer{DB: database}}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        newPath,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.True(t, fetched)
	require.Len(t, res.results, 1)

	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	updated, err := database.GetSessionFull(
		t.Context(), "laptop~path-change",
	)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, newPath, sessionwrite.DerefString(updated.FilePath))
}

func TestS3FetchErrorDoesNotCacheSkipOrQueueLocalRetry(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/fetch-fails.jsonl"
	mtime := time.Date(2026, 6, 24, 12, 1, 0, 0, time.UTC).UnixNano()

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return nil, errors.New("temporary s3 failure")
	}

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(e.Close)
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  123,
		SourceMtime: mtime,
	})

	require.Error(t, res.err)
	assert.True(t, res.cacheSkip)
	assert.Equal(t, mtime, res.mtime)
	assert.True(t, res.noCacheSkip)

	jobs := make(chan syncJob, 1)
	jobs <- syncJob{path: path, agent: parser.AgentClaude, processResult: res}
	close(jobs)
	stats := e.collectAndBatch(t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault)
	assert.Equal(t, 1, stats.Failed)
	assert.False(t, stats.OnlyFileFailures())
	assert.Equal(t, filewatch.WatchBatch{}, stats.FileRetryBatch())
}

func TestDedupeClaudeS3IncludesSourceMachine(t *testing.T) {
	t.Parallel()
	e := &Engine{writer: sessionwrite.Writer{DB: openTestDB(t)}}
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

	got := dedupeDiscoveredFiles(files)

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
			one := codexUserEntryJSON("2026-09-01T10:00:01Z", "one")
			two := codexAssistantEntryJSON("2026-09-01T10:00:02Z", "new answer")
			older := compressedRolloutContent(one)
			if tc.compressed {
				olderPath += ".zst"
				older = string(zstdCompressString(t, older))
			}
			objects := map[string]string{
				olderPath: older,
				newerPath: compressedRolloutContent(one, two),
			}
			oldFetch, oldStat := fetchS3Object, statS3Object
			t.Cleanup(func() { fetchS3Object, statS3Object = oldFetch, oldStat })
			fetchS3Object = func(uri string) (io.ReadCloser, error) {
				content, ok := objects[uri]
				if !ok {
					return nil, missingS3ObjectError()
				}
				return io.NopCloser(strings.NewReader(content)), nil
			}
			statS3Object = func(string) (parser.S3Object, error) {
				return parser.S3Object{}, missingS3ObjectError()
			}
			def, ok := parser.AgentByType(parser.AgentCodex)
			require.True(t, ok)
			provider := &processFixtureProvider{Def: def, Caps: parser.Capabilities{
				Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
			}}
			// Stub remote listing and transport; selection, parsing and writes are real.
			for i, uri := range []string{olderPath, newerPath} {
				provider.discovered = append(provider.discovered, parser.SourceRef{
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
				ProviderFactories: []parser.ProviderFactory{processFixtureFactory{provider: provider}},
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)
			const sessionID = "laptop~" + compressedRolloutSession
			assert.Equal(t, []string{"one", "new answer"}, compressedRolloutTexts(t, database, sessionID))
			assert.Equal(t, newerPath, database.GetSessionFilePath(t.Context(), sessionID))
		})
	}
}

func TestSyncS3MachineFromRootUsesRawAgentLayout(t *testing.T) {
	t.Parallel()
	assert.Equal(t,
		"laptop",
		s3MachineFromRoot("s3://bucket/archive/raw/laptop/raw/claude"),
	)
	assert.Equal(t,
		"laptop",
		s3MachineFromRoot("s3://bucket/archive/raw/laptop/raw/cursor"),
	)
	assert.Empty(t, s3MachineFromRoot("s3://bucket/archive/raw/laptop/raw/qwen"))
}

func TestS3DiscoveredSessionIDUsesProvider(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		file parser.DiscoveredFile
		want string
	}{
		{
			name: "claude",
			file: parser.DiscoveredFile{
				Agent:   parser.AgentClaude,
				Path:    "s3://bucket/laptop/raw/claude/proj/sess.jsonl",
				Machine: "laptop",
			},
			want: "laptop~sess",
		},
		{
			name: "codex",
			file: parser.DiscoveredFile{
				Agent: parser.AgentCodex,
				Path: "s3://bucket/laptop/raw/codex/2026/06/24/" +
					"rollout-2026-06-24T00-00-00-11111111-1111-4111-8111-111111111111.jsonl",
				Machine: "laptop",
			},
			want: "laptop~codex:11111111-1111-4111-8111-111111111111",
		},
		{
			name: "cursor",
			file: parser.DiscoveredFile{
				Agent:   parser.AgentCursor,
				Path:    "s3://bucket/laptop/raw/cursor/proj/abc.jsonl",
				Machine: "laptop",
			},
			want: "laptop~cursor:abc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, s3DiscoveredSessionID(tt.file))
		})
	}
}

func TestSafeS3TempRelPathUsesProvider(t *testing.T) {
	t.Parallel()
	cursorProvider, ok := providers.S3ProviderFor(parser.AgentCursor)
	require.True(t, ok)
	got, err := safeS3TempRelPath(parser.DiscoveredFile{
		Agent: parser.AgentCursor,
		Path:  "s3://bucket/laptop/raw/cursor/demo-proj/abc.jsonl",
	}, cursorProvider)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("demo-proj", "abc.jsonl"), got)

	claudeProvider, ok := providers.S3ProviderFor(parser.AgentClaude)
	require.True(t, ok)
	got, err = safeS3TempRelPath(parser.DiscoveredFile{
		Agent: parser.AgentClaude,
		Path:  "s3://bucket/laptop/raw/claude/demo-proj/sess.jsonl",
	}, claudeProvider)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("demo-proj", "sess.jsonl"), got)
}

func TestIsS3AgentRootSegmentUsesCapability(t *testing.T) {
	t.Parallel()
	assert.True(t, isS3AgentRootSegment("claude"))
	assert.True(t, isS3AgentRootSegment("codex"))
	assert.True(t, isS3AgentRootSegment("cursor"))
	assert.False(t, isS3AgentRootSegment("qwen"))
	assert.False(t, isS3AgentRootSegment("traex"))
}

func TestHydrateS3DiscoveredFileDerivesCursorProject(t *testing.T) {
	t.Parallel()
	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB: openTestDB(t),
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {"s3://bucket/laptop/raw/cursor"},
		},
	})
	file := parser.DiscoveredFile{
		Agent:       parser.AgentCursor,
		Path:        "s3://bucket/laptop/raw/cursor/demo-proj/abc.jsonl",
		SourceMtime: 1,
	}
	e.hydrateS3DiscoveredFile(t.Context(), "laptop~cursor:abc", &file)
	assert.Equal(t, "laptop", file.Machine)
	assert.Equal(t, "demo-proj", file.Project)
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
	oldFetch := fetchS3Object
	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(currentContent.Load().(string))), nil
	}
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(currentContent.Load().(string))),
			LastModified: time.Unix(0, mtime),
		}, nil
	}
	statClaudeS3Session = statS3Object

	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/laptop/raw/claude"},
		},
	})
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(first)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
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
	oldFetch := fetchS3Object
	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(currentContent.Load().(string))), nil
	}
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(currentContent.Load().(string))),
			LastModified: time.Unix(0, mtime),
		}, nil
	}
	statClaudeS3Session = statS3Object

	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/claude"},
		},
	})
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		SourceSize:  int64(len(first)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.results[0].Session,
		Msgs: res.results[0].Messages,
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

	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: mtime,
		}, nil
	}
	statClaudeS3Session = statS3Object

	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}, &sessionwrite.SourceSet{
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

	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         128,
			LastModified: transcriptMtime,
		}, nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: sidecarMtime,
		}, nil
	}

	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}, &sessionwrite.SourceSet{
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

	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         128,
			LastModified: transcriptMtime,
		}, nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         256,
			LastModified: sidecarMtime,
		}, nil
	}

	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentIcodemate: {"s3://bucket/laptop/raw/icodemate"},
		},
	})

	assert.Equal(t, sidecarMtime.UnixNano(),
		e.SourceMtime(t.Context(), "laptop~icodemate:manual-id"))
}

func TestPickPreferredClaudeDiscoveredFileUsesS3Metadata(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	oldFile := parser.DiscoveredFile{
		Agent:           parser.AgentClaude,
		Path:            "s3://bucket/a/test-proj/session.jsonl",
		Project:         "test-proj",
		SourceSize:      1000,
		SourceMtime:     time.Date(2026, 6, 24, 13, 5, 0, 0, time.UTC).UnixNano(),
		TranscriptSize:  100,
		TranscriptMtime: time.Date(2026, 6, 24, 13, 3, 0, 0, time.UTC).UnixNano(),
	}
	newFile := parser.DiscoveredFile{
		Agent:           parser.AgentClaude,
		Path:            "s3://bucket/z/test-proj/session.jsonl",
		Project:         "test-proj",
		SourceSize:      200,
		SourceMtime:     time.Date(2026, 6, 24, 13, 4, 0, 0, time.UTC).UnixNano(),
		TranscriptSize:  200,
		TranscriptMtime: time.Date(2026, 6, 24, 13, 4, 0, 0, time.UTC).UnixNano(),
	}
	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}

	got := e.pickPreferredClaudeDiscoveredFile(t.Context(),
		"session", []parser.DiscoveredFile{oldFile, newFile},
	)

	assert.Equal(t, newFile.Path, got.Path)
}

func TestClaudeSourceMatchesStoredUsesS3Metadata(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := "s3://bucket/claude/test-proj/session.jsonl"
	mtime := time.Date(2026, 6, 24, 13, 5, 0, 0, time.UTC).UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "session",
		Project:   "test-proj",
		Machine:   "central",
		Agent:     "claude",
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(512),
		FileMtime: sessionwrite.Int64Ptr(mtime),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"session", db.CurrentDataVersion(),
	))

	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "central"}}

	assert.True(t, e.claudeSourceMatchesStored(t.Context(), "session", parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		SourceSize:  512,
		SourceMtime: mtime,
	}))
}

// TestParseMaterializedS3SourcePreservesExclusionsWithoutResults pins that the
// S3 provider parse path keeps ExcludedSessionIDs even when no live session is
// produced. A Claude /usage probe parses to zero kept sessions but one excluded
// ID; the caller needs that ID to drop a previously-archived row on resync, so
// an empty Results slice must not short-circuit the exclusion through.
func TestParseMaterializedS3SourcePreservesExclusionsWithoutResults(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := &Engine{writer: sessionwrite.Writer{DB: database, Machine: "laptop"}}

	dir := t.TempDir()
	usageCmd := "<command-name>/usage</command-name>\n" +
		"            <command-message>usage</command-message>\n" +
		"            <command-args></command-args>"
	content := testjsonl.ClaudeUserJSON(usageCmd, "2026-06-24T00:00:00Z")
	sessionID := "11111111-2222-3333-4444-555555555555"
	tempPath := filepath.Join(dir, sessionID+".jsonl")
	require.NoError(t, os.WriteFile(tempPath, []byte(content), 0o600))

	file := parser.DiscoveredFile{
		Agent:   parser.AgentClaude,
		Path:    "s3://bucket/laptop/raw/claude/proj/" + sessionID + ".jsonl",
		Project: "proj",
		Machine: "laptop",
	}
	res, err := e.parseMaterializedS3Source(
		t.Context(), file, dir, tempPath, int64(len(content)),
	)
	require.NoError(t, err)
	assert.Empty(t, res.results, "a /usage probe yields no live sessions")
	require.Len(t, res.excludedSessionIDs, 1,
		"the excluded probe ID must survive an empty Results slice")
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
	e := withTestSources(&Engine{
		writer: sessionwrite.Writer{
			DB: database,
		},
	}, &sessionwrite.SourceSet{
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

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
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

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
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
	assertSourceMissingState(t, stale)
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

	oldFetch := fetchS3Object
	oldStat := statS3Object
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
	})
	fetches := 0
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		fetches++
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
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
	assertSourceMissingState(t, allowed)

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

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	var fetches int
	fetchS3Object = func(got string) (io.ReadCloser, error) {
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

	first := engine.processFile(t.Context(), file)
	require.NoError(t, first.err)
	require.Equal(t, 1, fetches)
	jobs := make(chan syncJob, 1)
	jobs <- syncJob{
		path: file.Path, agent: file.Agent, machine: file.Machine,
		processResult: first,
	}
	close(jobs)
	stats := engine.collectAndBatch(
		t.Context(), jobs, 1, 1, nil, sessionwrite.ModeDefault,
	)
	require.Zero(t, stats.Failed)

	second := engine.processFile(t.Context(), file)
	require.NoError(t, second.err)
	assert.True(t, second.skip,
		"a source-missing primary must not hide the rowless marker")
	assert.Equal(t, 1, fetches,
		"rowless freshness must avoid downloading the unchanged S3 object again")
	primary, err := database.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	assertSourceMissingState(t, primary)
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
	oldFetch, oldStat := fetchS3Object, statS3Object
	t.Cleanup(func() { fetchS3Object, statS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, missingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	factory := processFixtureFactory{provider: &processFixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		discovered: []parser.SourceRef{{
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

	discovered := factory.provider.discovered[0].Opaque.(parser.S3DiscoveredSource)
	discovered.Fingerprint = "etag-2"
	factory.provider.discovered[0].Opaque = discovered
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Skipped)
	assert.EqualValues(t, 2, fetches.Load(), "a changed object must be fetched again")
}

// A cached S3 skip for an unchanged Codex rollout must still notice a title
// change in session_index.jsonl, and must not hide an index read failure.
func TestProcessFileS3CodexCachedSkipChecksIndexTitle(t *testing.T) {
	database := openTestDB(t)
	const uuid = "11111111-1111-4111-8111-111111111111"
	path := "s3://bucket/laptop/raw/codex/2026/06/24/" +
		"rollout-2026-06-24T00-00-00-" + uuid + ".jsonl"
	indexPath := "s3://bucket/laptop/raw/session_index.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta("2024-01-01T00:00:00Z", uuid, "/repo", "codex").
		AddCodexMessage("2024-01-01T00:00:01Z", "user", "Hello").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()
	const fingerprint = "s3:fingerprint:rollout"

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "laptop~codex:" + uuid,
		Project:     "repo",
		Machine:     "laptop",
		Agent:       "codex",
		FilePath:    sessionwrite.StrPtr(path),
		FileSize:    sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:   sessionwrite.Int64Ptr(mtime),
		FileHash:    sessionwrite.StrPtr(fingerprint),
		SessionName: sessionwrite.StrPtr("Old title"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"laptop~codex:"+uuid, db.CurrentDataVersion(),
	))

	oldStat, oldFetch := statS3Object, fetchS3Object
	t.Cleanup(func() { statS3Object, fetchS3Object = oldStat, oldFetch })
	index := `{"id":"` + uuid + `","thread_name":"Old title","updated_at":"2026-06-24T12:30:00Z"}` + "\n"
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	var indexErr error
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI: indexPath, Size: int64(len(index)), LastModified: indexMtime,
			Fingerprint: "s3:fingerprint:index:" + index,
		}, nil
	}
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == path {
			return io.NopCloser(strings.NewReader(content)), nil
		}
		require.Equal(t, indexPath, got)
		if indexErr != nil {
			return nil, indexErr
		}
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(e.Close)
	file := parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	e.writer.CacheSkip(path, mtime, fingerprint)

	res := e.processFile(t.Context(), file)
	require.NoError(t, res.err)
	assert.True(t, res.cachedSkip, "an unchanged title keeps the cached skip")
	res.releaseStaged()

	index = `{"id":"` + uuid + `","thread_name":"New title","updated_at":"2026-06-24T13:00:00Z"}` + "\n"
	indexMtime = indexMtime.Add(time.Hour)
	e.resetS3CodexIndexCache() // each sync pass starts with a fresh index snapshot
	res = e.processFile(t.Context(), file)
	t.Cleanup(res.releaseStaged)
	require.NoError(t, res.err)
	assert.False(t, res.cachedSkip, "a changed index title must bypass the cached skip")
	require.Len(t, res.results, 1)
	assert.Equal(t, "New title", res.results[0].Session.SessionName)

	e.writer.CacheSkip(path, mtime, fingerprint)
	indexErr = errors.New("temporary index read failure")
	indexMtime = indexMtime.Add(time.Hour)
	e.resetS3CodexIndexCache() // each sync pass starts with a fresh index snapshot
	res = e.processFile(t.Context(), file)
	require.Error(t, res.err)
	assert.False(t, res.skip)
	assert.True(t, res.noCacheSkip)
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
	oldFetch, oldStat := fetchS3Object, statS3Object
	t.Cleanup(func() { fetchS3Object, statS3Object = oldFetch, oldStat })
	var fetches atomic.Int32
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != uri {
			return nil, missingS3ObjectError()
		}
		fetches.Add(1)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	statS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, missingS3ObjectError()
	}
	def, ok := parser.AgentByType(parser.AgentCursor)
	require.True(t, ok)
	factory := processFixtureFactory{provider: &processFixtureProvider{
		Def: def, Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{DiscoverSources: parser.CapabilitySupported},
		},
		discovered: []parser.SourceRef{{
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
