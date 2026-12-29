package sync

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// TestSyncClaudeS3SubagentTranscriptsContextPreservesStoredParentNamespace
// covers the S3 half of the on-demand subagent refresh behind `session usage`.
// The stored parent remains sufficient to namespace a newly discovered child
// after its original S3 root is removed from the current configuration.
func TestSyncClaudeS3SubagentTranscriptsContextPreservesStoredParentNamespace(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	parentPath := root + "/-home-proj/parent-uuid.jsonl"
	childPath := root + "/-home-proj/parent-uuid/subagents/agent-worker1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatClaudeS3Session = oldStat
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got != childPath {
			return nil, syncfixture.MissingS3ObjectError()
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		if got != childPath {
			return parser.S3Object{}, syncfixture.MissingS3ObjectError()
		}
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:agent-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "laptop~parent-uuid",
		Project:  "proj",
		Machine:  "laptop",
		Agent:    "claude",
		FilePath: &parentPath,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "central",
		Ephemeral: true,
	})
	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude,
		[]string{childPath}))

	child, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, child, "subagent transcript was not ingested")
	assert.Equal(t, "proj", child.Project,
		"the child inherits the stored parent's project")
	assert.Equal(t, "laptop", child.Machine,
		"the child preserves the stored parent's machine namespace")
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "laptop~parent-uuid", *child.ParentSessionID)
	assert.Equal(t, childPath, sessionwrite.DerefString(child.FilePath))
	rawChild, err := database.GetSessionFull(
		t.Context(), "agent-worker1")
	require.NoError(t, err)
	assert.Nil(t, rawChild, "the child must not collide with a local session")
}

func TestSyncArchivedS3IcodemateParentPreservesChildAgentAndIDNamespace(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/icodemate"
	const parentPath = root + "/project/parent-uuid.jsonl"
	const childPath = root +
		"/project/parent-uuid/subagents/agent-worker1.jsonl"
	const parentID = "laptop~icodemate:parent-uuid"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldPaths := subagentTranscriptPaths
	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		subagentTranscriptPaths = oldPaths
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatClaudeS3Session = oldStat
	})
	subagentTranscriptPaths = func(got string) []string {
		require.Equal(t, parentPath, got)
		return []string{childPath}
	}
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == parentPath {
			return nil, syncfixture.MissingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		if got == parentPath {
			return parser.S3Object{}, syncfixture.MissingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:icodemate-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       parentID,
		Project:  "project",
		Machine:  "laptop",
		Agent:    "icodemate",
		FilePath: sessionwrite.StrPtr(parentPath),
	}))
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: parentID, Machine: "laptop", Agent: "icodemate", FilePath: parentPath,
		}},
	))
	tombstoned, err := database.MarkSessionSourceMissing(
		t.Context(), "laptop", "icodemate", parentID, parentPath,
	)
	require.NoError(t, err)
	require.True(t, tombstoned)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "central", Ephemeral: true})
	t.Cleanup(engine.Close)
	require.Error(t, engine.SyncSessionWithSubagentsContext(t.Context(), parentID))

	child, err := database.GetSessionFull(
		t.Context(), "laptop~icodemate:agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, "icodemate", child.Agent)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, parentID, *child.ParentSessionID)
	claudeChild, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	assert.Nil(t, claudeChild)
}

func TestSyncClaudeS3SubagentTranscriptsEmitsSessionsForForkTombstone(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	const childPath = root +
		"/-home-proj/parent-uuid/subagents/agent-replay.jsonl"
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"agent-replay","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"agent-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	mtime := time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC)

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatClaudeS3Session = oldStat
	})
	childMetaPath := strings.TrimSuffix(childPath, ".jsonl") + ".meta.json"
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == childMetaPath {
			return nil, syncfixture.MissingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: mtime,
			Fingerprint:  "s3-meta:agent-replay",
		}, nil
	}

	parentPath := root + "/-home-proj/parent-uuid.jsonl"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "laptop~parent-uuid",
		Project:  "proj",
		Machine:  "laptop",
		Agent:    "claude",
		FilePath: &parentPath,
	}))
	replayID := "laptop~agent-replay"
	staleID := replayID + "-11111111-2222-4333-8444-555555555555"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "proj",
		Machine:          "laptop",
		Agent:            "claude",
		ParentSessionID:  &replayID,
		RelationshipType: "fork",
		FilePath:         sessionwrite.StrPtr(childPath),
		FileSize:         sessionwrite.Int64Ptr(int64(len(content))),
		FileMtime:        sessionwrite.Int64Ptr(mtime.UnixNano()),
		FileHash:         sessionwrite.StrPtr("s3-meta:agent-replay"),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "laptop", Agent: "claude", FilePath: childPath,
		}},
	))

	emitter := &syncfixture.Emitter{}
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine: "central",
		Emitter: emitter,
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude, []string{childPath},
	))

	assert.Equal(t, []string{"messages", "sessions"}, emitter.Scopes(),
		"S3 fork cleanup must refresh messages and the session index")
	stale, err := database.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestSyncClaudeS3SubagentTranscriptsContextUsesPrefixedChildProject(
	t *testing.T,
) {
	database := openTestDB(t)
	const root = "s3://bucket/laptop/raw/claude"
	childPath := root +
		"/-home-proj/parent-uuid/subagents/agent-worker1.jsonl"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
		AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
		String()

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatClaudeS3Session = oldStat
	})
	childMetaPath := strings.TrimSuffix(childPath, ".jsonl") + ".meta.json"
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		if got == childMetaPath {
			return nil, syncfixture.MissingS3ObjectError()
		}
		require.Equal(t, childPath, got)
		return io.NopCloser(strings.NewReader(content)), nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, childPath, got)
		return parser.S3Object{
			URI:          childPath,
			Size:         int64(len(content)),
			LastModified: time.Date(2026, 5, 20, 10, 2, 0, 0, time.UTC),
			Fingerprint:  "s3-meta:agent-worker1",
		}, nil
	}

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:      "agent-worker1",
		Project: "localproject",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:      "laptop~agent-worker1",
		Project: "remoteproject",
		Machine: "laptop",
		Agent:   "claude",
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine:   "central",
		Ephemeral: true,
	})

	require.NoError(t, engine.SyncS3SubagentTranscriptsContext(
		t.Context(), "laptop~parent-uuid", parser.AgentClaude,
		[]string{childPath}))

	remoteChild, err := database.GetSessionFull(
		t.Context(), "laptop~agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, remoteChild)
	assert.Equal(t, "remoteproject", remoteChild.Project)
	localChild, err := database.GetSessionFull(
		t.Context(), "agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, localChild)
	assert.Equal(t, "localproject", localChild.Project)
}

func TestS3ClaudeTruncatedSnapshotsPreserveStaleDAGFork(t *testing.T) {
	database := openTestDB(t)
	const (
		remoteRoot = "s3://bucket/remote-box/raw/claude"
		uri        = remoteRoot + "/proj/forked.jsonl"
		mainID     = "remote-box~forked"
		forkID     = "remote-box~forked-f1"
	)

	assistantLine := func(uuid, parentUUID, msgID, ts, text string) string {
		return fmt.Sprintf(
			`{"type":"assistant","timestamp":%q,"uuid":%q,"parentUuid":%q,"message":{"id":%q,"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":%q}],"usage":{"input_tokens":100,"output_tokens":10}}}`,
			ts, uuid, parentUUID, msgID, text,
		)
	}
	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "root prompt", "2026-01-01T00:00:00Z", "u1", ""),
		assistantLine("a1", "u1", "m1", "2026-01-01T00:00:01Z", "root reply"),
		testjsonl.ClaudeEntryJSON("user", "main two", "2026-01-01T00:00:02Z", "u2", "a1"),
		assistantLine("a2", "u2", "m2", "2026-01-01T00:00:03Z", "main two reply"),
		testjsonl.ClaudeEntryJSON("user", "main three", "2026-01-01T00:00:04Z", "u3", "a2"),
		assistantLine("a3", "u3", "m3", "2026-01-01T00:00:05Z", "main three reply"),
		testjsonl.ClaudeEntryJSON("user", "main four", "2026-01-01T00:00:06Z", "u4", "a3"),
		assistantLine("a4", "u4", "m4", "2026-01-01T00:00:07Z", "main four reply"),
		testjsonl.ClaudeEntryJSON("user", "main five", "2026-01-01T00:00:08Z", "u5", "a4"),
		assistantLine("a5", "u5", "m5", "2026-01-01T00:00:09Z", "main five reply"),
		testjsonl.ClaudeEntryJSON("user", "fork prompt", "2026-01-01T00:01:00Z", "f1", "a1"),
		assistantLine("fa1", "f1", "mf1", "2026-01-01T00:01:01Z", "fork reply"),
		testjsonl.ClaudeEntryJSON("user", "fork follow up", "2026-01-01T00:01:02Z", "f2", "fa1"),
		assistantLine("fa2", "f2", "mf2", "2026-01-01T00:01:03Z", "fork follow up reply"),
	}

	currentContent := testjsonl.JoinJSONL(lines...)
	currentMtime := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC).UnixNano()
	currentFingerprint := "s3:fingerprint:v1"

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
		require.Equal(t, uri, got)
		return io.NopCloser(strings.NewReader(currentContent)), nil
	}
	sourcefile.StatS3Object = func(string) (parser.S3Object, error) {
		return parser.S3Object{}, syncfixture.MissingS3ObjectError()
	}

	factory := &scopeRecordingS3Factory{}
	setSnapshot := func(content, fp string, sec int) {
		currentContent = content
		currentFingerprint = fp
		currentMtime = time.Date(2026, 1, 1, 0, 2, sec, 0, time.UTC).UnixNano()
		factory.source = parser.SourceRef{
			Provider:       parser.AgentClaude,
			Key:            uri,
			DisplayPath:    uri,
			FingerprintKey: uri,
			ProjectHint:    "proj",
			Opaque: parser.S3DiscoveredSource{
				URI:         uri,
				Project:     "proj",
				Machine:     "remote-box",
				Size:        int64(len(currentContent)),
				MtimeNS:     currentMtime,
				Fingerprint: currentFingerprint,
			},
		}
	}
	setSnapshot(currentContent, currentFingerprint, 0)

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

	// 1. Complete snapshot ingests both main and fork branches.
	stats := engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err := database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)

	// 2. First incomplete snapshot cuts off inside the fork branch, preserving
	// the fork and lowering its data_version below CurrentDataVersion.
	setSnapshot(testjsonl.JoinJSONL(lines[:12]...)+lines[12][:24], "s3:fingerprint:v2", 10)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Less(t, forkSess.DataVersion, db.CurrentDataVersion())
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)

	// Ensure the stale fork has active source-ownership baseline authority so a
	// missing truncated-parse guard would immediately mark it source-missing.
	require.NoError(t, database.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: forkID, Machine: forkSess.Machine, Agent: forkSess.Agent, FilePath: uri,
		}},
	))

	// 3. Shorter incomplete snapshot omits the fork branch completely; the
	// preserved stale fork must stay active instead of being tombstoned.
	setSnapshot(testjsonl.JoinJSONL(lines[0], lines[1])+lines[2][:32], "s3:fingerprint:v3", 20)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assert.Equal(t, 4, forkSess.MessageCount)
	mainSess, err := database.GetSessionFull(t.Context(), mainID)
	require.NoError(t, err)
	require.NotNil(t, mainSess)
	assert.Equal(t, 10, mainSess.MessageCount)

	// 4. Complete snapshot omitting the stale fork tombstones it once baselined,
	// confirming complete S3 snapshots retain stale-fork cleanup.
	setSnapshot(testjsonl.JoinJSONL(lines[0], lines[1]), "s3:fingerprint:v4", 30)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	stats = engine.SyncRootsSince(t.Context(), []string{remoteRoot}, time.Time{}, nil)
	require.Zero(t, stats.Failed)
	forkSess, err = database.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.NotNil(t, forkSess.SourceMissingAt)
}
