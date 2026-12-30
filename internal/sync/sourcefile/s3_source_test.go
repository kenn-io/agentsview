package sourcefile

import (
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
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProcessS3ChangedSourceFullParseCause(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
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
			oldFetch, oldStat := FetchS3Object, StatS3Object
			t.Cleanup(func() { FetchS3Object, StatS3Object = oldFetch, oldStat })
			FetchS3Object = func(path string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(contents[path])), nil }
			StatS3Object = func(string) (parser.S3Object, error) { return parser.S3Object{}, syncfixture.MissingS3ObjectError() }
			logs := syncfixture.CaptureCompressedRolloutLog(t)
			for _, file := range files {
				res := e.Process(t.Context(), file)
				require.NoError(t, res.Err)
				require.Len(t, res.Results, 1)
				written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: res.Results[0].Session, Msgs: res.Results[0].Messages, ForceReplace: res.ForceReplace}}, sessionwrite.ModeDefault, false)
				res.RetentionLease.Release()
				res.ReleaseStaged()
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
			restored := e.Process(t.Context(), files[0])
			require.NoError(t, restored.Err)
			require.False(t, restored.Skip)
			require.Len(t, restored.Results, 1)
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": source restored")
			written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: restored.Results[0].Session, Msgs: restored.Results[0].Messages, ForceReplace: restored.ForceReplace}}, sessionwrite.ModeDefault, false)
			restored.RetentionLease.Release()
			restored.ReleaseStaged()
			require.Equal(t, 1, written)
			require.Zero(t, failed)
			files[0].SourceFingerprint = "changed"
			changed := e.Process(t.Context(), files[0])
			require.NoError(t, changed.Err)
			require.False(t, changed.Skip)
			changed.RetentionLease.Release()
			changed.ReleaseStaged()
			unchanged := e.Process(t.Context(), files[1])
			require.NoError(t, unchanged.Err)
			assert.True(t, unchanged.Skip)
			unchanged.RetentionLease.Release()
			unchanged.ReleaseStaged()
			assert.Equal(t, 2, strings.Count(logs.String(), "full parse "+string(agent)+" "))
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": source changed")
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET project = '' WHERE id = ?", id)
				return err
			}))
			files[0].SourceFingerprint = "initial"
			repair := e.Process(t.Context(), files[0])
			require.NoError(t, repair.Err)
			require.False(t, repair.Skip)
			repair.RetentionLease.Release()
			repair.ReleaseStaged()
			assert.Contains(t, logs.String(), "full parse "+string(agent)+" "+files[0].Path+": project needs reparse")
		})
	}
}

func TestProcessFileS3UsesObjectMetadataToSkipBeforeFetch(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	oldStat := StatS3Object
	t.Cleanup(func() {
		FetchS3Object = oldFetch
		StatS3Object = oldStat
	})
	var fetched bool
	FetchS3Object = func(string) (io.ReadCloser, error) {
		fetched = true
		return io.NopCloser(strings.NewReader("")), nil
	}
	StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  size,
		SourceMtime: mtime,
	})
	require.NoError(t, res.Err)
	assert.True(t, res.Skip, "unchanged S3 object should skip")
	assert.False(t, fetched, "unchanged S3 object should not be fetched")
}

func TestProcessFileS3SameMetadataDifferentFingerprintFetches(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	var fetched bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:new",
	})

	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetched)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "s3:fingerprint:new", res.Results[0].Session.File.Hash)
}

func TestProcessFileS3ChangedFingerprintReplacesStoredMessages(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		return io.NopCloser(strings.NewReader(content.Load().(string))), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(first)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:first",
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         res.Results[0].Session,
		Msgs:         res.Results[0].Messages,
		ForceReplace: res.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	content.Store(second)
	res = e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(second)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:second",
	})
	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.Len(t, res.Results, 1)
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         res.Results[0].Session,
		Msgs:         res.Results[0].Messages,
		ForceReplace: res.ForceReplace,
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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/cached.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", "Hello").
		AddClaudeAssistant("2024-01-01T00:00:05Z", "Hi.").
		String()
	mtime := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC).UnixNano()

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	var fetched bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:        database,
			SkipCache: map[string]int64{path: mtime},
		},
	}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentClaude,
		Path:              path,
		Project:           "test-proj",
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:new",
	})

	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetched)
	require.Len(t, res.Results, 1)
}

func TestProcessFileS3RestoredSessionBypassesSkipCache(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	var fetchCalls atomic.Int64
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, path, got)
		fetchCalls.Add(1)
		return io.NopCloser(strings.NewReader(content.Load().(string))), nil
	}

	e := &Processor{
		Writer: &sessionwrite.Writer{
			DB:               database,
			SkipCache:        make(map[string]int64),
			SkipFingerprints: make(map[string]string),
			SkipHashKeys:     make(map[string]string),
		},

		Ephemeral: true,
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
	initial := e.Process(t.Context(), file)
	require.NoError(t, initial.Err)
	require.Len(t, initial.Results, 1)
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         initial.Results[0].Session,
		Msgs:         initial.Results[0].Messages,
		ForceReplace: initial.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	e.Writer.CacheSkip(path, mtime, fingerprint)

	require.NoError(t, database.SoftDeleteSession(t.Context(), "laptop~restored"))
	content.Store(second)
	restored, err := database.RestoreSession(t.Context(), "laptop~restored")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	require.Less(t, database.GetSessionDataVersion(t.Context(), "laptop~restored"),
		db.CurrentDataVersion())
	fetchCalls.Store(0)

	result := e.Process(t.Context(), file)

	require.NoError(t, result.Err)
	assert.False(t, result.Skip,
		"restore-invalidated data must bypass an unchanged S3 cache entry")
	assert.EqualValues(t, 1, fetchCalls.Load())
	require.Len(t, result.Results, 1)
	require.Len(t, result.Results[0].Messages, 2)
	assert.Equal(t, "After!", result.Results[0].Messages[0].Content)
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         result.Results[0].Session,
		Msgs:         result.Results[0].Messages,
		ForceReplace: result.ForceReplace,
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

func TestProcessFileS3CodexReparsesStaleProjectBeforeSkip(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	var fetched bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != path {
			return nil, syncfixture.MissingS3ObjectError()
		}
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentCodex,
		Path:        path,
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: mtime,
	})
	t.Cleanup(res.ReleaseStaged)

	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetched)
	require.Len(t, res.Results, 1)
	assert.False(t, parser.NeedsProjectReparse(res.Results[0].Session.Project))
}

func TestProcessFileS3CodexIndexFetchErrorDoesNotSkip(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldStat := StatS3Object
	oldFetch := FetchS3Object
	t.Cleanup(func() {
		StatS3Object = oldStat
		FetchS3Object = oldFetch
	})
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI:          indexPath,
			Size:         123,
			LastModified: time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC),
			Fingerprint:  "s3:fingerprint:index",
		}, nil
	}
	var fetchedRollout bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == path {
			fetchedRollout = true
			return io.NopCloser(strings.NewReader(content)), nil
		}
		require.Equal(t, indexPath, got)
		return nil, errors.New("temporary index read failure")
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: "s3:fingerprint:rollout",
	})

	require.Error(t, res.Err)
	assert.False(t, res.Skip)
	assert.True(t, res.NoCacheSkip)
	assert.False(t, fetchedRollout)
}

func TestProcessFileS3SameMetadataDifferentURIRewritesSourcePath(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	var fetched bool
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, newPath, got)
		fetched = true
		return io.NopCloser(strings.NewReader(content)), nil
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        newPath,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: mtime,
	})
	require.NoError(t, res.Err)
	require.False(t, res.Skip)
	require.True(t, fetched)
	require.Len(t, res.Results, 1)

	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: res.Results[0].Session,
		Msgs: res.Results[0].Messages,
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
			assert.Equal(t, tt.want, S3DiscoveredSessionID(tt.file))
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
	e := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB: dbtest.OpenTestDB(t),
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
	e.HydrateS3DiscoveredFile(t.Context(), "laptop~cursor:abc", &file)
	assert.Equal(t, "laptop", file.Machine)
	assert.Equal(t, "demo-proj", file.Project)
}

func TestPickPreferredClaudeDiscoveredFileUsesS3Metadata(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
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
	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}

	got := e.PickPreferredClaudeDiscoveredFile(t.Context(),
		"session", []parser.DiscoveredFile{oldFile, newFile},
	)

	assert.Equal(t, newFile.Path, got.Path)
}

func TestClaudeSourceMatchesStoredUsesS3Metadata(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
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

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}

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
	database := dbtest.OpenTestDB(t)
	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "laptop"}}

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
	assert.Empty(t, res.Results, "a /usage probe yields no live sessions")
	require.Len(t, res.ExcludedSessionIDs, 1,
		"the excluded probe ID must survive an empty Results slice")
}

// A cached S3 skip for an unchanged Codex rollout must still notice a title
// change in session_index.jsonl, and must not hide an index read failure.
func TestProcessFileS3CodexCachedSkipChecksIndexTitle(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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

	oldStat, oldFetch := StatS3Object, FetchS3Object
	t.Cleanup(func() { StatS3Object, FetchS3Object = oldStat, oldFetch })
	index := `{"id":"` + uuid + `","thread_name":"Old title","updated_at":"2026-06-24T12:30:00Z"}` + "\n"
	indexMtime := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)
	var indexErr error
	StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, indexPath, got)
		return parser.S3Object{
			URI: indexPath, Size: int64(len(index)), LastModified: indexMtime,
			Fingerprint: "s3:fingerprint:index:" + index,
		}, nil
	}
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == path {
			return io.NopCloser(strings.NewReader(content)), nil
		}
		require.Equal(t, indexPath, got)
		if indexErr != nil {
			return nil, indexErr
		}
		return io.NopCloser(strings.NewReader(index)), nil
	}

	e := newTestProcessor(t, database, testConfig{Machine: "local"})
	file := parser.DiscoveredFile{
		Agent:             parser.AgentCodex,
		Path:              path,
		Machine:           "laptop",
		SourceSize:        int64(len(content)),
		SourceMtime:       mtime,
		SourceFingerprint: fingerprint,
	}
	e.Writer.CacheSkip(path, mtime, fingerprint)

	res := e.Process(t.Context(), file)
	require.NoError(t, res.Err)
	assert.True(t, res.CachedSkip, "an unchanged title keeps the cached skip")
	res.ReleaseStaged()

	index = `{"id":"` + uuid + `","thread_name":"New title","updated_at":"2026-06-24T13:00:00Z"}` + "\n"
	indexMtime = indexMtime.Add(time.Hour)
	e.ResetS3CodexIndexCache() // each sync pass starts with a fresh index snapshot
	res = e.Process(t.Context(), file)
	t.Cleanup(res.ReleaseStaged)
	require.NoError(t, res.Err)
	assert.False(t, res.CachedSkip, "a changed index title must bypass the cached skip")
	require.Len(t, res.Results, 1)
	assert.Equal(t, "New title", res.Results[0].Session.SessionName)

	e.Writer.CacheSkip(path, mtime, fingerprint)
	indexErr = errors.New("temporary index read failure")
	indexMtime = indexMtime.Add(time.Hour)
	e.ResetS3CodexIndexCache() // each sync pass starts with a fresh index snapshot
	res = e.Process(t.Context(), file)
	require.Error(t, res.Err)
	assert.False(t, res.Skip)
	assert.True(t, res.NoCacheSkip)
}
