// ABOUTME: Tests for sync engine helper functions.
// ABOUTME: Covers pairToolResults and related conversion logic.
package sync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	gosync "sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/sourcedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func openTestDB(tb testing.TB) *archivedb.DB {
	tb.Helper()
	return dbtest.OpenTestDB(tb)
}

func TestIncrementalClaudeLateResultLinkScansDefiniteSecret(t *testing.T) {
	t.Parallel()
	// Assemble the AWS-shaped fixture key at runtime so push protection
	// does not treat the test source itself as a leaked credential.
	secret := "AKIA" + "7QHWN2DKR4FYPLJM"
	root := t.TempDir()
	projectDir := filepath.Join(root, "proj-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "session.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", "2024-01-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2024-01-01T10:00:01Z"),
		`{"type":"assistant","uuid":"a2","parentUuid":"a1",`+
			`"timestamp":"2024-01-01T10:00:02Z",`+
			`"message":{"id":"msg_tool","content":[{"type":"tool_use",`+
			`"id":"toolu_r","name":"Bash","input":{"command":"ls"}}]}}`,
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	ids, err := database.ListSessionIDsByFilePath(t.Context(), path, "claude")
	require.NoError(t, err)
	require.Len(t, ids, 1)
	sessionID := ids[0]

	appended := `{"type":"user","timestamp":"2024-01-01T10:00:05Z",` +
		`"uuid":"u2","parentUuid":"a2","message":{"content":[` +
		`{"type":"tool_result","tool_use_id":"toolu_r",` +
		`"content":"` + secret + `","is_error":false}]}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sess, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, sess.LastWriteIncremental,
		"the late result must take the incremental path")

	stored, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, stored, 3)
	require.Len(t, stored[2].ToolCalls, 1)
	require.Contains(t, stored[2].ToolCalls[0].ResultContent, secret,
		"the late link must update the stored result content")

	findings, err := database.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	found := false
	for _, finding := range findings {
		if finding.LocationKind == "tool_result_event" &&
			strings.Contains(finding.RedactedMatch, "AKIA") {
			found = true
			break
		}
	}
	assert.True(t, found,
		"a definite secret in a late Claude result link must be reported")
}

func requireClassifyPaths(
	t *testing.T, engine *Engine, paths []string,
) []parser.DiscoveredFile {
	t.Helper()
	files, err := engine.classifyPaths(t.Context(), paths)
	require.NoError(t, err)
	return files
}

func requireClassifyProviderChangedPath(
	tb testing.TB, engine *Engine, path string,
) []parser.DiscoveredFile {
	tb.Helper()
	files, err := engine.classifyProviderChangedPath(tb.Context(), path)
	require.NoError(tb, err)
	return files
}

func TestPreserveUnavailableSourceProjectsRetriesSnapshotLookupFailure(
	t *testing.T,
) {
	t.Parallel()
	const (
		sessionID       = "unavailable-source"
		originalProject = "resolved-project"
		fallbackProject = "parser-fallback"
		machine         = "test-machine"
	)
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "missing-checkout")
	cwd := filepath.Join(root, "nested")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: originalProject, Machine: machine,
		Agent: string(parser.AgentClaude), Cwd: cwd,
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: sessionID, Project: originalProject, Machine: machine,
			RootPath: root, GitRemote: "https://example.com/team/project.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC),
		}, originalProject,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: machine})
	t.Cleanup(engine.Close)
	pending := []pendingWrite{{sess: parser.ParsedSession{
		ID: sessionID, Project: fallbackProject, Machine: machine,
		Agent: parser.AgentClaude, Cwd: cwd,
	}}}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	afterFailure, err := engine.preserveUnavailableSourceProjects(
		canceled, pending,
	)
	require.Error(t, err)
	assert.False(t, afterFailure[0].sourceProjectResolved,
		"failed lookup must remain retryable")
	assert.Equal(t, fallbackProject, afterFailure[0].sess.Project)

	afterRetry, err := engine.preserveUnavailableSourceProjects(
		t.Context(), afterFailure,
	)
	require.NoError(t, err)
	assert.True(t, afterRetry[0].sourceProjectResolved)
	assert.Equal(t, originalProject, afterRetry[0].sess.Project,
		"successful retry must recover the durable resolved project")
}

func TestPreserveUnavailableSourceProjectsUsesDurableSnapshot(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		parsedProject string
		makeSource    bool
		statErr       error
		idPrefix      string
		emptyMachine  bool
		localOnly     export.WorktreeRelationship
	}{
		{
			name: "main checkout without remote", localOnly: export.WorktreeMain, parsedProject: "fallback",
		},
		{
			name: "plain folder", localOnly: export.WorktreeNone, parsedProject: "fallback",
		},
		{
			name:          "missing source",
			parsedProject: "parser-fallback",
		},
		{
			name:          "source permission failure",
			parsedProject: "parser-fallback",
			statErr:       os.ErrPermission,
		},
		{
			name:       "empty parser project",
			makeSource: true,
		},
		{
			name:          "remote prefixed session",
			parsedProject: "parser-fallback",
			idPrefix:      "remote~",
		},
		{
			name:          "empty legacy machine",
			parsedProject: "parser-fallback",
			emptyMachine:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const (
				sessionID       = "unavailable-source"
				originalProject = "resolved-project"
				machine         = "test-machine"
			)
			attributedMachine := machine
			if tc.emptyMachine {
				attributedMachine = ""
			}
			snapshotMachine := attributedMachine
			if snapshotMachine == "" {
				snapshotMachine = machine
			}
			database := openTestDB(t)
			root := filepath.Join(t.TempDir(), "checkout")
			cwd := filepath.Join(root, "nested")
			storedSessionID := applyIDPrefixToID(tc.idPrefix, sessionID)
			if tc.makeSource {
				require.NoError(t, os.MkdirAll(cwd, 0o755))
			}
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: storedSessionID, Project: originalProject,
				Machine: attributedMachine,
				Agent:   string(parser.AgentClaude), Cwd: cwd,
			}))
			remote, resolution := "https://example.com/team/project.git", export.ProjectResolutionResolved
			want := originalProject
			if tc.localOnly != "" {
				remote, resolution = "", export.ProjectResolutionUnknown
				if tc.localOnly == export.WorktreeNone {
					want = tc.parsedProject
				}
			}
			require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
				t.Context(), export.ProjectIdentityObservation{
					SessionID: storedSessionID, Project: originalProject,
					Machine: snapshotMachine, RootPath: root,
					GitRemote: remote, WorktreeRelationship: tc.localOnly,
					RemoteResolution: resolution,
					ObservedAt: time.Date(
						2026, 7, 31, 12, 0, 0, 0, time.UTC,
					),
				}, originalProject,
			))
			engine := NewEngine(t.Context(), database, EngineConfig{
				Machine: machine, IDPrefix: tc.idPrefix,
			})
			t.Cleanup(engine.Close)
			if tc.statErr != nil {
				engine.stat = func(got string) (os.FileInfo, error) {
					assert.Equal(t, cwd, got)
					return nil, tc.statErr
				}
			}

			result, err := engine.preserveUnavailableSourceProjects(
				t.Context(), []pendingWrite{{sess: parser.ParsedSession{
					ID: sessionID, Project: tc.parsedProject,
					Machine: attributedMachine,
					Agent:   parser.AgentClaude, Cwd: cwd,
				}}},
			)
			require.NoError(t, err)
			require.Len(t, result, 1)
			assert.True(t, result[0].sourceProjectResolved)
			assert.Equal(t, want, result[0].sess.Project)
			assert.Equal(t, sessionID, result[0].sess.ID,
				"snapshot lookup must not mutate the parser session id")
		})
	}
}

func TestPreserveUnavailableSourceProjectsHonorsDiscoveryPolicy(t *testing.T) {
	t.Parallel()
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%t", disabled), func(t *testing.T) {
			t.Parallel()
			cwd := t.TempDir()
			engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
				Machine: "source-host", IDPrefix: "source-host~",
				DisableFilesystemProjectDiscovery: disabled,
			})
			t.Cleanup(engine.Close)
			probes := 0
			engine.stat = func(path string) (os.FileInfo, error) {
				assert.Equal(t, cwd, path)
				probes++
				return os.Stat(path)
			}
			result, err := engine.preserveUnavailableSourceProjects(t.Context(),
				[]pendingWrite{{sess: parser.ParsedSession{
					ID: "evener:session", Agent: parser.AgentEvener,
					Machine: "source-host", Project: "recorded-project", Cwd: cwd,
				}}},
			)
			require.NoError(t, err)
			require.Len(t, result, 1)
			assert.Equal(t, "recorded-project", result[0].sess.Project)
			if disabled {
				assert.Zero(t, probes)
			} else {
				assert.Equal(t, 1, probes)
			}
		})
	}
}

// TestPreserveUnavailableSourceProjectsSkipsProtectedPath pins that deciding
// whether a session's working directory still exists never stats a path in a
// macOS TCC-protected location. This probe runs for every unresolved local
// session in a sync batch, so on a first sync it would prompt once per
// guarded folder before any git metadata is read.
func TestPreserveUnavailableSourceProjectsSkipsProtectedPath(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home := t.TempDir()
	cwd := filepath.Join(home, "Downloads", "checkout")
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home
	engine.stat = func(got string) (os.FileInfo, error) {
		assert.Fail(t, "stat must not touch a protected location", got)
		return nil, os.ErrNotExist
	}

	result, err := engine.preserveUnavailableSourceProjects(
		t.Context(), []pendingWrite{{sess: parser.ParsedSession{
			ID: "protected-source", Project: "protected-project",
			Machine: "test-machine", Agent: parser.AgentClaude, Cwd: cwd,
		}}},
	)

	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.True(t, result[0].sourceProjectResolved,
		"an unprobed session must be treated as resolved, not retried")
	assert.Equal(t, "protected-project", result[0].sess.Project)
}

// TestPreserveUnavailableSourceProjectsSkipsProtectedSnapshotRoot pins that
// containment against a durable snapshot's root never resolves symlinks
// inside a guarded folder: the session cwd is vetted upstream, but the
// snapshot root is stored data that can predate protected-path gating. A
// refused root falls back to lexical containment, so the reconciliation
// completes without EvalSymlinks ever walking the guarded path.
func TestPreserveUnavailableSourceProjectsSkipsProtectedSnapshotRoot(t *testing.T) {
	database := openTestDB(t)
	home := t.TempDir()
	protectedRoot := filepath.Join(home, "Documents", "proj")
	cwd := filepath.Join(home, "src", "gone")
	const sessionID = "protected-snapshot-source"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "snapshot-project",
		Machine: "test-machine", Agent: string(parser.AgentClaude), Cwd: cwd,
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: sessionID, Project: "snapshot-project",
			Machine: "test-machine", RootPath: protectedRoot,
			GitRemote:        "https://example.com/team/project.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt: time.Date(
				2026, 8, 9, 12, 0, 0, 0, time.UTC,
			),
		}, "snapshot-project",
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	origEval := evalSymlinks
	t.Cleanup(func() { evalSymlinks = origEval })
	evalSymlinks = func(path string) (string, error) {
		if strings.HasPrefix(path, filepath.Join(home, "Documents")) {
			assert.Fail(t, "a protected snapshot root must not be resolved", path)
		}
		return origEval(path)
	}

	result, err := engine.preserveUnavailableSourceProjects(
		t.Context(), []pendingWrite{{sess: parser.ParsedSession{
			ID: sessionID, Project: "parser-fallback",
			Machine: "test-machine", Agent: parser.AgentClaude, Cwd: cwd,
		}}},
	)

	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.True(t, result[0].sourceProjectResolved)
	assert.Equal(t, "parser-fallback", result[0].sess.Project,
		"a refused snapshot root that does not contain the cwd lexically "+
			"must leave the parsed project untouched")
}

func TestWriteBatchRelabelRecoversUnavailableSourceProject(t *testing.T) {
	t.Parallel()
	const (
		sessionID       = "relabel-unavailable-source"
		originalProject = "resolved-project"
		fallbackProject = "parser-fallback"
		storedMachine   = "local-machine"
		configuredLabel = "renamed-machine"
		idPrefix        = "remote~"
	)
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "missing-checkout")
	cwd := filepath.Join(root, "nested")
	path := filepath.Join(t.TempDir(), "session.jsonl")
	recordedAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	storedSessionID := applyIDPrefixToID(idPrefix, sessionID)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: storedSessionID, Project: originalProject, Machine: storedMachine,
		Agent: string(parser.AgentClaude), Cwd: cwd, FilePath: &path,
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: storedSessionID, Project: originalProject, Machine: storedMachine,
			RootPath: root, GitRemote: "https://example.com/team/project.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       recordedAt,
		}, originalProject,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine: storedMachine, IDPrefix: idPrefix,
	})
	t.Cleanup(engine.Close)

	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: sessionID, Project: fallbackProject, Machine: configuredLabel,
			Agent: parser.AgentClaude, Cwd: cwd,
			StartedAt: recordedAt, EndedAt: recordedAt,
			File: parser.FileInfo{Path: path, Mtime: recordedAt.UnixNano()},
		},
	}}, syncWriteDefault, true)

	require.Equal(t, 1, outcome.writtenSessions)
	stored, err := database.GetSessionFull(t.Context(), storedSessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, storedMachine, stored.Machine,
		"a relabel must not rewrite immutable machine attribution")
	assert.Equal(t, originalProject, stored.Project,
		"project recovery must use the stored machine before the checkout lookup")
}

func TestWriteBatchLegacyLocalRecoversUnavailableSourceProject(t *testing.T) {
	t.Parallel()
	const (
		sessionID       = "legacy-local-unavailable-source"
		originalProject = "resolved-project"
		fallbackProject = "parser-fallback"
		currentMachine  = "current-machine"
	)
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "missing-checkout")
	cwd := filepath.Join(root, "nested")
	path := filepath.Join(t.TempDir(), "session.jsonl")
	recordedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: originalProject, Machine: "local",
		Agent: string(parser.AgentClaude), Cwd: cwd, FilePath: &path,
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: sessionID, Project: originalProject, Machine: "local",
			RootPath: root, GitRemote: "https://example.com/team/project.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       recordedAt,
		}, originalProject,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: currentMachine})
	t.Cleanup(engine.Close)

	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: sessionID, Project: fallbackProject, Machine: currentMachine,
			Agent: parser.AgentClaude, Cwd: cwd,
			StartedAt: recordedAt, EndedAt: recordedAt,
			File: parser.FileInfo{Path: path, Mtime: recordedAt.UnixNano()},
		},
	}}, syncWriteDefault, true)

	require.Equal(t, 1, outcome.writtenSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "local", stored.Machine,
		"legacy attribution must remain immutable")
	assert.Equal(t, originalProject, stored.Project,
		"legacy local attribution must still use local project recovery")
}

func TestWriteBatchDuplicateNewSessionIDKeepsFirstMachine(t *testing.T) {
	t.Parallel()
	const sessionID = "copied-session"
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local-machine"})
	t.Cleanup(engine.Close)
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	writes := []pendingWrite{
		{sess: parser.ParsedSession{
			ID: sessionID, Project: "first-copy", Machine: "machine-z",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/a/session.jsonl", Hash: "same-copy"},
		}},
		{sess: parser.ParsedSession{
			ID: sessionID, Project: "second-copy", Machine: "machine-a",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/b/session.jsonl", Hash: "same-copy"},
		}},
	}

	outcome := engine.writeBatchWithOutcome(writes, syncWriteDefault, true)

	require.Equal(t, 2, outcome.writtenSessions)
	require.Zero(t, outcome.failedSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "machine-z", stored.Machine,
		"every same-batch copy must use the machine of the first ingestion")
}

func TestWriteBatchUnverifiedCopyKeepsStoredIdentitySnapshot(t *testing.T) {
	t.Parallel()
	const sessionID = "shared-native-id"
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local-machine"})
	t.Cleanup(engine.Close)
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	write := func(machine, project, path, hash, content string) pendingWrite {
		return pendingWrite{
			sess: parser.ParsedSession{
				ID: sessionID, Project: project, Machine: machine,
				Agent: parser.AgentCopilot, Cwd: filepath.Dir(path),
				StartedAt: startedAt, EndedAt: startedAt, MessageCount: 1,
				File: parser.FileInfo{Path: path, Hash: hash},
			},
			msgs: []parser.ParsedMessage{{
				Ordinal: 0, Role: parser.RoleUser, Content: content,
				Timestamp: startedAt,
			}},
		}
	}
	localPath := filepath.Join(t.TempDir(), "local.jsonl")
	foreignPath := filepath.Join(t.TempDir(), "foreign.jsonl")
	initial := engine.writeBatchWithOutcome([]pendingWrite{
		write("local-machine", "local-project", localPath, "local-hash", "local content"),
	}, syncWriteDefault, true)
	require.Equal(t, 1, initial.writtenSessions)
	require.Zero(t, initial.failedSessions)

	copyWrite := engine.writeBatchWithOutcome([]pendingWrite{
		write("foreign-machine", "foreign-project", foreignPath, "foreign-hash", "foreign content"),
	}, syncWriteBulk, true)

	assert.Equal(t, 1, copyWrite.writtenSessions)
	assert.Zero(t, copyWrite.failedSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "local-machine", stored.Machine)
	assert.Equal(t, "foreign-project", stored.Project)
	require.NotNil(t, stored.FilePath)
	assert.Equal(t, foreignPath, *stored.FilePath)
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "foreign content", messages[0].Content)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "local-project", snapshots[0].Project,
		"an unverified copy must not rewrite local filesystem identity evidence")
}

func TestWriteBatchResyncDuplicateIDKeepsFirstReplacementMachine(t *testing.T) {
	t.Parallel()
	const sessionID = "copied-across-resync-batches"
	original := openTestDB(t)
	replacement := openTestDB(t)
	engine := NewEngine(t.Context(), replacement, EngineConfig{Machine: "local-machine"})
	engine.archiveStore = original
	t.Cleanup(engine.Close)
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	write := func(machine, project, path string) pendingWrite {
		return pendingWrite{sess: parser.ParsedSession{
			ID: sessionID, Project: project, Machine: machine,
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: path, Hash: "same-copy"},
		}}
	}

	first := engine.writeBatchWithOutcome([]pendingWrite{
		write("machine-a", "first-copy", "/sources/a/session.jsonl"),
	}, syncWriteDefault, true)
	require.Equal(t, 1, first.writtenSessions)
	require.Zero(t, first.failedSessions)
	second := engine.writeBatchWithOutcome([]pendingWrite{
		write("machine-b", "second-copy", "/sources/b/session.jsonl"),
	}, syncWriteDefault, true)
	require.Equal(t, 1, second.writtenSessions)
	require.Zero(t, second.failedSessions)

	stored, err := replacement.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "machine-a", stored.Machine,
		"a later rebuild batch must retain the first replacement write's machine")
}

func TestWriteBatchExistingEmptyMachineRemainsEmpty(t *testing.T) {
	t.Parallel()
	const sessionID = "legacy-empty-machine"
	database := openTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "legacy", Machine: "",
		Agent: string(parser.AgentCopilot), FilePath: strPtr("/sources/session.jsonl"),
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local-machine"})
	t.Cleanup(engine.Close)
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: sessionID, Project: "refreshed", Machine: "archivebox",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/session.jsonl"},
		},
	}}, syncWriteDefault, true)

	require.Equal(t, 1, outcome.writtenSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Machine,
		"refreshing a legacy row must retain its stored empty attribution")
}

func TestWriteBatchResyncReplacementEmptyMachineRemainsEmpty(t *testing.T) {
	t.Parallel()
	const sessionID = "replacement-empty-machine"
	original := openTestDB(t)
	replacement := openTestDB(t)
	require.NoError(t, replacement.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "legacy", Machine: "",
		Agent: string(parser.AgentCopilot), FilePath: strPtr("/sources/session.jsonl"),
	}))
	engine := NewEngine(t.Context(), replacement, EngineConfig{Machine: "local-machine"})
	engine.archiveStore = original
	t.Cleanup(engine.Close)
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: sessionID, Project: "refreshed", Machine: "archivebox",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/session.jsonl"},
		},
	}}, syncWriteDefault, true)

	require.Equal(t, 1, outcome.writtenSessions)
	stored, err := replacement.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Machine,
		"a rebuild must retain an empty attribution already in the replacement")
}

func TestClaudeIDFreshnessRejectsSourceMissingState(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	missingPath := filepath.Join(root, "missing.jsonl")
	userDeletedPath := filepath.Join(root, "user-deleted.jsonl")
	size := int64(4096)
	mtime := int64(1234)
	hash := "unchanged"
	for _, session := range []db.Session{
		{
			ID: "missing", Agent: string(parser.AgentClaude), Project: "project",
			Machine:  "local",
			FilePath: &missingPath, FileSize: &size, FileMtime: &mtime,
			FileHash: &hash, DataVersion: db.CurrentDataVersion(),
		},
		{
			ID: "user-deleted", Agent: string(parser.AgentClaude), Project: "project",
			Machine:  "local",
			FilePath: &userDeletedPath, FileSize: &size, FileMtime: &mtime,
			FileHash: &hash, DataVersion: db.CurrentDataVersion(),
		},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), session))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			session.ID, db.CurrentDataVersion(),
		))
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", []db.SessionSourcePath{{
			Agent: string(parser.AgentClaude), FilePath: missingPath,
		}},
	))
	changed, err := database.MarkSessionSourceMissing(
		t.Context(), "local", string(parser.AgentClaude), "missing", missingPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "user-deleted"))
	engine := &Engine{db: database}
	info := fakeSnapshotInfo{fName: "restored.jsonl", fSize: size, fMtime: mtime}
	storedSize, storedMtime, ok := database.GetSessionFileInfo(t.Context(), "user-deleted")
	require.True(t, ok)
	require.Equal(t, size, storedSize)
	require.Equal(t, mtime, storedMtime)
	storedHash, ok := database.GetSessionFileHash(t.Context(), "user-deleted")
	require.True(t, ok)
	require.Equal(t, hash, storedHash)
	require.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), "user-deleted"))

	assert.False(t, engine.shouldSkipFileWithPrefix(t.Context(),
		"", "missing", info, hash,
	), "a byte-identical restored source must be reparsed")
	assert.True(t, engine.shouldSkipFileWithPrefix(t.Context(),
		"", "user-deleted", info, hash,
	), "ordinary user trash keeps the established freshness behavior")
}

func TestClassifyProviderChangedPathWatchRootPlanCached(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var watchRootsCalls atomic.Int32
	var watchPlanCalls atomic.Int32
	capabilities := parser.Capabilities{Source: parser.SourceCapabilities{
		WatchRoots:          parser.CapabilitySupported,
		ClassifyChangedPath: parser.CapabilitySupported,
	}}
	factory := watchRootCountingFactory{
		capabilities:    capabilities,
		watchRootsCalls: &watchRootsCalls,
		watchPlanCalls:  &watchPlanCalls,
	}
	engine := withTestSources(&Engine{
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			watchRootCountingAgent: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			watchRootCountingAgent: {root},
		},
		providerFactories: map[parser.AgentType]parser.ProviderFactory{
			watchRootCountingAgent: factory,
		},
	})

	for i := range 3 {
		path := filepath.Join(root, "archive", fmt.Sprintf("session-%04d.jsonl", i))
		assert.Empty(t, requireClassifyProviderChangedPath(t, engine, path))
	}

	assert.Equal(t, int32(1), watchRootsCalls.Load(),
		"the engine-lifetime cache must resolve provider roots once")
	assert.Zero(t, watchPlanCalls.Load(),
		"supported root planning must not call the archive-aware watch plan")
}

const watchRootCountingAgent parser.AgentType = "watch-root-counting"

type watchRootCountingFactory struct {
	capabilities    parser.Capabilities
	watchRootsCalls *atomic.Int32
	watchPlanCalls  *atomic.Int32
}

func (f watchRootCountingFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: watchRootCountingAgent}
}

func (f watchRootCountingFactory) Capabilities() parser.Capabilities {
	return f.capabilities
}

func (f watchRootCountingFactory) NewProvider(
	cfg parser.ProviderConfig,
) parser.Provider {
	return &watchRootCountingProvider{
		Def:             f.Definition(),
		Caps:            f.capabilities,
		Config:          cfg.Clone(),
		watchRootsCalls: f.watchRootsCalls,
		watchPlanCalls:  f.watchPlanCalls,
	}
}

type watchRootCountingProvider struct {
	parser.ProviderBase
	watchRootsCalls *atomic.Int32
	watchPlanCalls  *atomic.Int32
}

func (p *watchRootCountingProvider) WatchRoots(
	context.Context,
) ([]parser.WatchRoot, error) {
	p.watchRootsCalls.Add(1)
	return []parser.WatchRoot{{Path: p.Config.Roots[0], Recursive: true}}, nil
}

func (p *watchRootCountingProvider) WatchPlan(
	context.Context,
) (parser.WatchPlan, error) {
	p.watchPlanCalls.Add(1)
	return parser.WatchPlan{Roots: []parser.WatchRoot{{
		Path: p.Config.Roots[0], Recursive: true,
	}}}, nil
}

func (p *watchRootCountingProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

type failingDBBackedProvider struct {
	parser.ProviderBase
	err        error
	failOnCall int32
	alwaysFail bool
	calls      atomic.Int32
}

func (p *failingDBBackedProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	if p.calls.Add(1) == p.failOnCall || p.alwaysFail {
		return nil, p.err
	}
	return nil, nil
}

func (p *failingDBBackedProvider) DiscoverEach(
	_ context.Context, _ func(parser.SourceRef) error,
) error {
	if p.calls.Add(1) == p.failOnCall || p.alwaysFail {
		return p.err
	}
	return nil
}

func (p *failingDBBackedProvider) Capabilities() parser.Capabilities {
	caps := p.ProviderBase.Capabilities()
	caps.Source.StreamingDiscovery = parser.CapabilitySupported
	return caps
}

func (p *failingDBBackedProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

type failingDBBackedFactory struct{ provider *failingDBBackedProvider }

func (f failingDBBackedFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func observeSourceBaselineAttempts(t *testing.T, database *archivedb.DB) func() int {
	t.Helper()
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TABLE source_baseline_attempt_observer (attempts INTEGER NOT NULL);
		INSERT INTO source_baseline_attempt_observer VALUES (0);
		CREATE TRIGGER observe_source_baseline_attempt
		BEFORE INSERT ON local_session_source_baselines
		BEGIN
			UPDATE source_baseline_attempt_observer SET attempts = attempts + 1;
		END;
	`)
	require.NoError(t, err)
	return func() int {
		var attempts int
		require.NoError(t, raw.QueryRowContext(t.Context(),
			"SELECT attempts FROM source_baseline_attempt_observer",
		).Scan(&attempts))
		return attempts
	}
}

func TestSyncAllBaselinesSuccessfulSkipDespiteUnrelatedProviderFailure(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	claudeRoot := filepath.Join(t.TempDir(), "claude")
	path := filepath.Join(claudeRoot, "project", "successful-skip.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(
		path,
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "keep me eligible").
			String()),
		0o644,
	))
	claudeFactory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	failing := failingDBBackedProvider{
		Def: parser.AgentDef{
			Type: parser.AgentWarp, DisplayName: "Warp", FileBased: false,
		},
		err: errors.New("unrelated provider unavailable"), failOnCall: 2,
	}
	warpRoot := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentWarp:   {warpRoot},
		},
		Machine: "local",
		ProviderFactories: []parser.ProviderFactory{
			claudeFactory, failingDBBackedFactory{provider: &failing},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
			parser.AgentWarp:   parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	first := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Synced)
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), "DELETE FROM local_session_source_baselines")
	require.NoError(t, err)

	second := engine.SyncAll(t.Context(), nil)

	assert.Positive(t, second.Failed, "the unrelated provider must fail this pass")
	assert.Positive(t, second.Skipped, "the unchanged Claude source must skip successfully")
	ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentClaude),
		[]db.StoredSourcePathHintScope{{Path: claudeRoot}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, ownership, 1,
		"a successful skipped source must acquire baseline eligibility independently")
	assert.Equal(t, path, ownership[0].FilePath)
}

func TestOmitMissingPersistentContainerPathsSkipsOmnigentDatabase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "chat.db")
	factory, ok := providers.FactoryByType(parser.AgentOmnigent)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: dbPath, EventKind: "remove",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	unrelated := filepath.Join(root, "other.jsonl")
	got := omitMissingPersistentContainerPaths(
		[]string{dbPath, dbPath + "-wal", unrelated},
		[]parser.DiscoveredFile{{
			Path: dbPath, Agent: parser.AgentOmnigent,
			ProviderSource: &sources[0],
		}},
	)
	assert.Equal(t, []string{unrelated}, got)
}

func TestReconcileWatchRootsAfterLostEventsBaselinesParsedSourceOnce(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	claudeRoot := filepath.Join(t.TempDir(), "claude")
	path := filepath.Join(claudeRoot, "project", "forced.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(
		path,
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "force parse once").
			String()),
		0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	baselineAttempts := observeSourceBaselineAttempts(t, database)

	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))

	active, err := database.GetSession(t.Context(), "forced")
	require.NoError(t, err)
	require.NotNil(t, active, "overflow recovery must parse the source")
	assert.Equal(t, 1, baselineAttempts(),
		"a successfully parsed source must not be baselined again archive-wide")
}

func TestSyncPathsBaselinesParsedSourceOnce(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	claudeRoot := filepath.Join(t.TempDir(), "claude")
	path := filepath.Join(claudeRoot, "project", "changed.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(
		path,
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "changed path").
			String()),
		0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	baselineAttempts := observeSourceBaselineAttempts(t, database)

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))

	assert.Equal(t, 1, baselineAttempts(),
		"a changed-path parse must baseline its source exactly once")
}

func TestReconcileWatchRootsBaselinesParsedSourceOnce(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	claudeRoot := filepath.Join(t.TempDir(), "claude")
	path := filepath.Join(claudeRoot, "project", "reconciled.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(
		path,
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "reconciled path").
			String()),
		0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	baselineAttempts := observeSourceBaselineAttempts(t, database)

	require.NoError(t, engine.ReconcileWatchRoots(
		t.Context(), []string{claudeRoot}, false,
	))

	assert.Equal(t, 1, baselineAttempts(),
		"a reconciled parse must use only the candidate-page baseline")
}

type directStreamingProvider struct {
	parser.ProviderBase
	discoverCalls    atomic.Int32
	changedPathCalls atomic.Int32
	parseCalls       atomic.Int32
	discoverStarted  chan<- struct{}
	discoverRelease  <-chan struct{}
	parseStarted     chan<- struct{}
	parseRelease     <-chan struct{}
	parseCancel      context.CancelFunc
	parseForce       atomic.Bool
	source           *parser.SourceRef
	parseErr         error
	fingerprintErr   error
	parseOutcome     parser.ParseOutcome
	fingerprint      parser.SourceFingerprint
	allowDiscover    bool
	allowFindSource  bool
}

func (provider *directStreamingProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	provider.discoverCalls.Add(1)
	if provider.allowDiscover && provider.source != nil {
		return []parser.SourceRef{*provider.source}, nil
	}
	return nil, errors.New("collecting discovery must not run")
}

func (provider *directStreamingProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if provider.discoverStarted != nil {
		select {
		case provider.discoverStarted <- struct{}{}:
		default:
		}
	}
	if provider.discoverRelease != nil {
		select {
		case <-provider.discoverRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if provider.source != nil {
		return yield(*provider.source)
	}
	return nil
}

func (provider *directStreamingProvider) FindSource(
	_ context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if !provider.allowFindSource || provider.source == nil {
		return parser.SourceRef{}, false, nil
	}
	if req.StoredFilePath == provider.source.DisplayPath ||
		req.FingerprintKey == provider.source.FingerprintKey {
		return *provider.source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (*directStreamingProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	return parser.WatchPlan{}, nil
}

func (provider *directStreamingProvider) SourcesForChangedPath(
	_ context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	provider.changedPathCalls.Add(1)
	if provider.source != nil && provider.source.DisplayPath == req.Path {
		return []parser.SourceRef{*provider.source}, nil
	}
	return nil, nil
}

func (provider *directStreamingProvider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if provider.fingerprintErr != nil {
		return parser.SourceFingerprint{}, provider.fingerprintErr
	}
	return provider.fingerprint, nil
}

func (provider *directStreamingProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	provider.parseCalls.Add(1)
	if provider.parseStarted != nil {
		select {
		case provider.parseStarted <- struct{}{}:
		default:
		}
	}
	if provider.parseRelease != nil {
		select {
		case <-provider.parseRelease:
		case <-ctx.Done():
			return parser.ParseOutcome{}, ctx.Err()
		}
	}
	provider.parseForce.Store(req.ForceParse)
	if provider.parseCancel != nil {
		provider.parseCancel()
	}
	return provider.parseOutcome, provider.parseErr
}

type directStreamingFactory struct{ provider *directStreamingProvider }

func (factory directStreamingFactory) Definition() parser.AgentDef {
	return factory.provider.Definition()
}

func (factory directStreamingFactory) Capabilities() parser.Capabilities {
	return factory.provider.Capabilities()
}

func TestSyncAllForceParseReparsesFreshStreamingProviderSource(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.db#session-1")
	seedActiveBaselineSource(t, database, parser.AgentWarp, "session-1", path)
	source := parser.SourceRef{
		Provider: parser.AgentWarp, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	started := time.Unix(1704067200, 0)
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: parser.AgentWarp, FileBased: false},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			StreamingDiscovery: parser.CapabilitySupported,
		}},
		source:      &source,
		fingerprint: parser.SourceFingerprint{Key: path, MTimeNS: 1},
		parseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "session-1", Agent: parser.AgentWarp,
					Project: "project", Machine: "local",
					StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: path, Mtime: 1},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAllForceParse(t.Context(), nil)

	assert.Equal(t, int32(1), provider.parseCalls.Load())
	assert.True(t, provider.parseForce.Load())
	assert.Equal(t, 1, stats.Synced)
}

func TestForceFullParseBypassesPersistedProviderFreshness(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.db#session-1")
	seedActiveBaselineSource(t, database, parser.AgentWarp, "session-1", path)
	source := parser.SourceRef{
		Provider: parser.AgentWarp, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	started := time.Unix(1704067200, 0)
	provider := &directStreamingProvider{
		Def:         parser.AgentDef{Type: parser.AgentWarp, FileBased: false},
		fingerprint: parser.SourceFingerprint{Key: path, MTimeNS: 1},
		parseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "session-1", Agent: parser.AgentWarp,
					Project: "project", Machine: "local",
					StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: path, Mtime: 1},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	engine.forceFullParse = true

	result := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: parser.AgentWarp,
		ProviderSource: &source, ProviderProcess: true,
	})

	require.NoError(t, result.err)
	assert.Equal(t, int32(1), provider.parseCalls.Load())
	assert.True(t, provider.parseForce.Load())
	require.Len(t, result.results, 1)
}

func newChangedPathOutcomeEngine(
	t *testing.T,
	agent parser.AgentType,
	outcome func(string) parser.ParseOutcome,
) (*archivedb.DB, *Engine, *directStreamingProvider, string, string) {
	t.Helper()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "source.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	source := parser.SourceRef{
		Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
	}
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
		source: &source, parseOutcome: outcome(path),
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	return database, engine, provider, root, path
}

func seedActiveBaselineSource(
	t *testing.T,
	database *archivedb.DB,
	agent parser.AgentType,
	id string,
	path string,
) {
	t.Helper()
	size := int64(1)
	mtime := int64(1)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: id, Agent: string(agent), Project: "project", Machine: "local",
		FilePath: &path, FileSize: &size, FileMtime: &mtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))
}

func TestChangedPathSyncCancellationDoesNotPersistSkipCache(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "changed-path-cancel"

	database, engine, provider, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome { return parser.ParseOutcome{} },
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, MTimeNS: info.ModTime().UnixNano(),
	}
	engine.cacheSkip(filepath.Join(filepath.Dir(path), "seeded-skip.jsonl"), 42)
	engine.failures.Record(
		providerAgentSkipCacheKey(path, agent),
		db.SourceFailure{MTimeNS: info.ModTime().UnixNano()},
	)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	engine.syncMu.Lock()
	_, _, err = engine.applyChangedPathSyncLocked(ctx, preparedChangedPathSync{
		files: []parser.DiscoveredFile{{
			Path: path, Agent: agent,
			ProviderSource: provider.source, ProviderProcess: true,
		}},
	})
	engine.syncMu.Unlock()
	require.Error(t, err)

	skipped, err := database.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.Empty(t, skipped)
	failures, err := database.LoadSourceFailures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, failures)
}

func TestSyncPathsWriteFailureDoesNotBaselineExistingActiveSource(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "baseline-write-failure"
	const sessionID = "existing-write-failure"
	database, engine, _, root, path := newChangedPathOutcomeEngine(
		t, agent, func(path string) parser.ParseOutcome {
			started := time.Unix(1704067200, 0)
			return parser.ParseOutcome{
				Results: []parser.ParseResultOutcome{{
					Result: parser.ParseResult{Session: parser.ParsedSession{
						ID: sessionID, Agent: agent, Project: "project", Machine: "local",
						StartedAt: started, EndedAt: started,
						File: parser.FileInfo{Path: path},
					}},
					DataVersion: parser.DataVersionCurrent,
				}},
				ResultSetComplete: true,
			}
		},
	)
	seedActiveBaselineSource(t, database, agent, sessionID, path)
	engine.writeBatchOverride = func(
		batch []pendingWrite, _ syncWriteMode, _ bool,
	) (int, int, int, int) {
		return 0, 0, len(batch), 0
	}

	err := engine.SyncPathsContext(t.Context(), []string{path})

	require.ErrorContains(t, err, "changed-path sync incomplete")
	assert.Equal(t, 1, engine.LastSyncStats().Failed,
		"the injected archive write must fail")
	ownership, ownershipErr := database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(agent),
		[]db.StoredSourcePathHintScope{{Path: root}}, db.SessionSourceCursor{},
	)
	require.NoError(t, ownershipErr)
	assert.Empty(t, ownership,
		"a failed write must not make an existing source deletion-eligible")
}

func TestSyncPathsPartialSkipDoesNotBaselineExistingActiveSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome func(string) parser.ParseOutcome
	}{
		{
			name: "source error",
			outcome: func(path string) parser.ParseOutcome {
				return parser.ParseOutcome{
					SourceErrors: []parser.SourceError{{
						SourceKey: path, SessionID: "existing-partial-skip",
						Err: errors.New("member parse failed"),
					}},
					ResultSetComplete: true,
					SkipReason:        parser.SkipNoSession,
				}
			},
		},
		{
			name: "incomplete result set",
			outcome: func(string) parser.ParseOutcome {
				return parser.ParseOutcome{
					ResultSetComplete: false,
					SkipReason:        parser.SkipNoSession,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const agent parser.AgentType = "baseline-partial-skip"
			const sessionID = "existing-partial-skip"
			database, engine, _, root, path := newChangedPathOutcomeEngine(
				t, agent, tc.outcome,
			)
			seedActiveBaselineSource(t, database, agent, sessionID, path)

			err := engine.SyncPathsContext(t.Context(), []string{path})

			require.ErrorContains(t, err, "changed-path sync incomplete")
			assert.Equal(t, 1, engine.LastSyncStats().Failed,
				"the provider's partial skip must keep the pass incomplete")
			ownership, ownershipErr := database.ListActiveSessionSourceOwnershipScopesPage(
				t.Context(), "local", string(agent),
				[]db.StoredSourcePathHintScope{{Path: root}},
				db.SessionSourceCursor{},
			)
			require.NoError(t, ownershipErr)
			assert.Empty(t, ownership,
				"a partial skip must not make an existing source deletion-eligible")
		})
	}
}

func TestSyncPathsPartialResultRemainsRetryableOnSecondPass(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "baseline-partial-result"
	const sessionID = "partial-result"
	database, engine, provider, root, path := newChangedPathOutcomeEngine(
		t, agent, func(path string) parser.ParseOutcome {
			started := time.Unix(1704067200, 0)
			return parser.ParseOutcome{
				Results: []parser.ParseResultOutcome{{
					Result: parser.ParseResult{Session: parser.ParsedSession{
						ID: sessionID, Agent: agent, Project: "project", Machine: "local",
						StartedAt: started, EndedAt: started,
						File: parser.FileInfo{
							Path: path, Size: 3, Mtime: 2, Hash: "partial-fingerprint",
						},
					}},
					DataVersion: parser.DataVersionCurrent,
				}},
				SourceErrors: []parser.SourceError{{
					SourceKey: path, SessionID: sessionID,
					Err: errors.New("injected partial member failure"),
				}},
				ResultSetComplete: true,
			}
		},
	)
	provider.fingerprint = parser.SourceFingerprint{
		Key: path, Size: 3, MTimeNS: 2, Hash: "partial-fingerprint",
	}

	for pass := 1; pass <= 2; pass++ {
		err := engine.SyncPathsContext(t.Context(), []string{path})
		require.ErrorContains(t, err, "changed-path sync incomplete")
		assert.Equal(t, 1, engine.LastSyncStats().Failed,
			"pass %d must report the partial source", pass)
		stored, getErr := database.GetSession(t.Context(), sessionID)
		require.NoError(t, getErr)
		require.NotNil(t, stored, "the valid partial result must remain persisted")
		size, mtime, found := database.GetFileInfoByPath(t.Context(), path)
		require.True(t, found)
		assert.Equal(t, int64(3), size)
		assert.Equal(t, int64(2), mtime)
		assert.Less(t, stored.DataVersion, db.CurrentDataVersion(),
			"the partial source must remain retryable")
		ownership, ownershipErr := database.ListActiveSessionSourceOwnershipScopesPage(
			t.Context(), "local", string(agent),
			[]db.StoredSourcePathHintScope{{Path: root}}, db.SessionSourceCursor{},
		)
		require.NoError(t, ownershipErr)
		assert.Empty(t, ownership,
			"pass %d must not baseline the partial source", pass)
	}
	assert.Equal(t, int32(2), provider.parseCalls.Load(),
		"the unchanged fingerprint must be reparsed after the partial result")
}

func TestCollectAndBatchBaselinesHealthySourceBesideFailedSource(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "baseline-batch-outcomes"
	database := openTestDB(t)
	root := t.TempDir()
	healthyPath := filepath.Join(root, "healthy.jsonl")
	failedPath := filepath.Join(root, "failed.jsonl")
	seedActiveBaselineSource(t, database, agent, "healthy", healthyPath)
	seedActiveBaselineSource(t, database, agent, "failed", failedPath)
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_selected_baseline_write
		BEFORE INSERT ON sessions
		WHEN NEW.project = 'failed-project'
		BEGIN
			SELECT RAISE(FAIL, 'injected source write failure');
		END;
	`)
	require.NoError(t, err)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	results := make(chan syncJob, 2)
	started := time.Unix(1704067200, 0)
	for _, source := range []struct {
		path    string
		project string
	}{
		{path: failedPath, project: "failed-project"},
		{path: healthyPath, project: "healthy-project"},
	} {
		results <- syncJob{
			agent: agent,
			path:  source.path,
			results: []parser.ParseResult{{
				Session: parser.ParsedSession{
					ID: "duplicate", Agent: agent, Project: source.project, Machine: "local",
					StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: source.path},
				},
			}},
		}
	}
	close(results)

	stats := engine.collectAndBatch(
		t.Context(), results, 2, 2, nil, syncWriteBulk,
	)

	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Failed)
	ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(agent),
		[]db.StoredSourcePathHintScope{{Path: root}}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.NotEmpty(t, ownership)
	for _, row := range ownership {
		assert.Equal(t, healthyPath, row.FilePath,
			"the failed source must not baseline beside the successful duplicate ID")
	}
}

type streamingFault struct {
	pass    int32
	action  string
	refresh bool
	fired   atomic.Bool
}

type manyStreamingProvider struct {
	parser.ProviderBase
	sources       []parser.SourceRef
	parseOutcome  *parser.ParseOutcome
	parseOutcomes map[string]parser.ParseOutcome
	discoverCalls atomic.Int32
	streamCalls   atomic.Int32
	faults        map[string]*streamingFault
}

func (provider *manyStreamingProvider) Discover(
	context.Context,
) ([]parser.SourceRef, error) {
	provider.discoverCalls.Add(1)
	return append([]parser.SourceRef(nil), provider.sources...), nil
}

func (provider *manyStreamingProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	pass := provider.streamCalls.Add(1)
	for path, fault := range provider.faults {
		if fault.refresh && fault.pass == pass {
			if err := os.WriteFile(path, []byte("changed during recovery"), 0o600); err != nil {
				return err
			}
		}
	}
	for _, source := range provider.sources {
		if fault := provider.faults[source.DisplayPath]; fault != nil && fault.action == "vanish" && fault.fired.Load() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := yield(source); err != nil {
			return err
		}
	}
	return nil
}

func (provider *manyStreamingProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, source := range provider.sources {
		if source.DisplayPath == path {
			source.ProjectHint = project
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (provider *manyStreamingProvider) SourcesForChangedPath(
	_ context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	for _, source := range provider.sources {
		if source.DisplayPath == req.Path {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (*manyStreamingProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	return parser.WatchPlan{}, nil
}

func (provider *manyStreamingProvider) Parse(
	_ context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if fault := provider.faults[req.Source.DisplayPath]; fault != nil && provider.streamCalls.Load() >= fault.pass {
		switch fault.action {
		case "vanish":
			if fault.fired.CompareAndSwap(false, true) {
				if err := os.Remove(req.Source.DisplayPath); err != nil {
					return parser.ParseOutcome{}, err
				}
				return parser.ParseOutcome{}, &os.PathError{Op: "open", Path: req.Source.DisplayPath, Err: os.ErrNotExist}
			}
		case "fail":
			fault.fired.Store(true)
			return parser.ParseOutcome{}, os.ErrPermission
		case "recover":
			outcome := provider.parseOutcomes[req.Source.DisplayPath]
			outcome.Results[0].DataVersion = parser.DataVersionCurrent
			return outcome, nil
		}
	}
	if outcome, ok := provider.parseOutcomes[req.Source.DisplayPath]; ok {
		return outcome, nil
	}
	if provider.parseOutcome != nil {
		return *provider.parseOutcome, nil
	}
	path := req.Source.DisplayPath
	id := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	started := time.Unix(1704067200, 0)
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{Session: parser.ParsedSession{
				ID: id, Agent: req.Source.Provider, Project: "project", Machine: "local",
				StartedAt: started, EndedAt: started, File: parser.FileInfo{Path: path},
			}},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

const deferredFixtureIndex = 8

type missingParentFixture struct {
	database     *archivedb.DB
	root         string
	sources      []parser.SourceRef
	deferredPath string
	provider     *manyStreamingProvider
	engine       *Engine
}

func missingParentReconciliationFixture(t *testing.T, agent parser.AgentType, sourceCount int) missingParentFixture {
	t.Helper()
	database := openTestDB(t)
	root := t.TempDir()
	sources := make([]parser.SourceRef, sourceCount)
	outcomes := make(map[string]parser.ParseOutcome, sourceCount)
	started := time.Unix(1704067200, 0)
	for i := range sources {
		path := filepath.Join(root, fmt.Sprintf("session-%03d.jsonl", i))
		require.NoError(t, os.WriteFile(path, []byte("session"), 0o600))
		sources[i] = parser.SourceRef{
			Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
		}
		id := fmt.Sprintf("session-%03d", i)
		session := parser.ParsedSession{
			ID: id, Agent: agent, Project: "project", Machine: "local",
			StartedAt: started, EndedAt: started, File: parser.FileInfo{Path: path},
		}
		outcomes[path] = parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result:      parser.ParseResult{Session: session},
				DataVersion: parser.DataVersionCurrent,
			}}, ResultSetComplete: true,
		}
	}
	deferredPath := sources[min(deferredFixtureIndex, len(sources)-1)].Key
	deferred := outcomes[deferredPath]
	deferred.Results[0].Result.Session.ID = "forked-child"
	deferred.Results[0].Result.Session.ParentSessionID = "codex:missing-parent"
	deferred.Results[0].DataVersion = parser.DataVersionNeedsRetry
	outcomes[deferredPath] = deferred
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
		}},
		sources: sources, parseOutcomes: outcomes,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{manyStreamingFactory{provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	return missingParentFixture{database, root, sources, deferredPath, provider, engine}
}

func TestIssue1476MissingParentForkDoesNotStarveLaterPages(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			testIssue1476MissingParentForkDoesNotStarveLaterPages(t, agent)
		})
	}
}

func testIssue1476MissingParentForkDoesNotStarveLaterPages(
	t *testing.T, agent parser.AgentType,
) {
	t.Helper()

	fixture := missingParentReconciliationFixture(t, agent, reconciliationPageSize+1)
	database, root, sources, deferredPath, engine := fixture.database, fixture.root, fixture.sources, fixture.deferredPath, fixture.engine

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)
	var retry interface{ ReconciliationRetryPaths() []string }
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, []string{deferredPath}, retry.ReconciliationRetryPaths())
	healthySamePageID := strings.TrimSuffix(
		filepath.Base(sources[deferredFixtureIndex-1].DisplayPath),
		filepath.Ext(sources[deferredFixtureIndex-1].DisplayPath),
	)
	healthySamePage, getErr := database.GetSession(t.Context(), healthySamePageID)
	require.NoError(t, getErr)
	require.NotNil(t, healthySamePage, "healthy session on the deferred page must be included")
	laterSessionID := strings.TrimSuffix(
		filepath.Base(sources[len(sources)-1].DisplayPath),
		filepath.Ext(sources[len(sources)-1].DisplayPath),
	)
	later, getErr := database.GetSession(t.Context(), laterSessionID)
	require.NoError(t, getErr)
	require.NotNil(t, later, "cursor must advance beyond the deferred page")
	assert.Less(t, database.GetSessionDataVersion(t.Context(), "forked-child"), db.CurrentDataVersion())
	assert.Equal(t, 1,
		engine.LastReconciliationResult().Metrics.MaxNonAuthoritativeScopeRows)
	t.Logf("cursor progress: later page session %q present", later.ID)
	t.Logf("later-provider presence assertion: %s present", laterSessionID)
	t.Logf("deferred state: forked-child data version remains stale")
	t.Logf("rowless proof gate: non-authoritative scope rows=%d",
		engine.LastReconciliationResult().Metrics.MaxNonAuthoritativeScopeRows)
}

func TestReconcileUnsupportedSourceMarkersStayPageBounded(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	const agent parser.AgentType = "unsupported-streaming"
	sourceCount := reconciliationPageSize*2 + 17
	sources := make([]parser.SourceRef, sourceCount)
	for i := range sources {
		path := filepath.Join(root, fmt.Sprintf("container-%03d", i), "state.vscdb")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("unsupported"), 0o600))
		sources[i] = parser.SourceRef{
			Provider: agent,
			Key:      path, DisplayPath: path, FingerprintKey: path,
		}
	}
	unsupported := parser.ParseOutcome{
		SkipReason: parser.SkipUnsupportedSource, ResultSetComplete: true,
	}
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
		}},
		sources: sources, parseOutcome: &unsupported,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			manyStreamingFactory{provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	result := engine.LastReconciliationResult()
	assert.True(t, result.Complete)
	assert.Equal(t, reconciliationPageSize, result.Metrics.MaxSpoolPageRows)
	assert.Equal(t, reconciliationPageSize,
		result.Metrics.MaxNonAuthoritativeScopeRows,
		"unsupported source cardinality must not create pass-wide in-memory state")
}

func (provider *manyStreamingProvider) Fingerprint(
	_ context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if fault := provider.faults[source.DisplayPath]; fault != nil && fault.refresh && provider.streamCalls.Load() > 0 {
		return parser.SourceFingerprint{Hash: "changed"}, nil
	}
	return parser.SourceFingerprint{Hash: "stable"}, nil
}

func TestStartupVanishedSourceDiscoveryFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		transient bool
	}{
		{name: "persistent discovery failure"},
		{name: "transient discovery failure", transient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := missingParentReconciliationFixture(t, parser.AgentCodex, reconciliationPageSize+1)
			database, root, sources, deferredPath, provider := fixture.database, fixture.root, fixture.sources, fixture.deferredPath, fixture.provider
			provider.faults = map[string]*streamingFault{sources[7].Key: {action: "vanish"}}
			if tc.transient {
				provider.faults[deferredPath] = &streamingFault{pass: 2, action: "recover"}
			}
			failedRoot := t.TempDir()
			failing := &failingDBBackedProvider{
				Def: parser.AgentDef{Type: parser.AgentWarp, FileBased: false},
				err: errors.New("discovery unavailable"), failOnCall: 1, alwaysFail: !tc.transient,
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}, parser.AgentWarp: {failedRoot}},
				Machine:   "local", ProviderFactories: []parser.ProviderFactory{manyStreamingFactory{provider}, failingDBBackedFactory{failing}},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative, parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative},
			})
			t.Cleanup(engine.Close)
			err := engine.ReconcileStartupWatchRoots(t.Context(), []string{root, failedRoot}, false)
			if tc.transient {
				require.NoError(t, err)
				assert.True(t, engine.LastReconciliationResult().Complete)
			} else {
				var retry interface{ ReconciliationRetryRoots() []string }
				require.ErrorAs(t, err, &retry)
				assert.Contains(t, retry.ReconciliationRetryRoots(), failedRoot)
			}
			require.True(t, provider.faults[sources[7].Key].fired.Load())
			laterID := strings.TrimSuffix(filepath.Base(sources[len(sources)-1].DisplayPath), ".jsonl")
			later, err := database.GetSession(t.Context(), laterID)
			require.NoError(t, err)
			assert.NotNil(t, later)
		})
	}
}

func TestStartupVanishedSourceRetrySecondVanish(t *testing.T) {
	t.Parallel()
	fixture := missingParentReconciliationFixture(t, parser.AgentCodex, 10)
	database, root, sources, provider, engine := fixture.database, fixture.root, fixture.sources, fixture.provider, fixture.engine
	deferred := provider.parseOutcomes[fixture.deferredPath]
	deferred.Results[0].DataVersion = parser.DataVersionCurrent
	deferred.Results[0].Result.Session.ParentSessionID = ""
	deferred.Results[0].Result.Session.ID = "session-008"
	provider.parseOutcomes[fixture.deferredPath] = deferred
	engine.reconcilePageSize = 2
	// Archive the sources to be deleted, leaving the later ones for the pass
	// under test to import.
	provider.sources = sources[:4]
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	provider.sources = sources
	provider.faults = map[string]*streamingFault{sources[1].Key: {pass: 2, action: "vanish", refresh: true}, sources[3].Key: {pass: 3, action: "vanish", refresh: true}}
	require.NoError(t, engine.ReconcileStartupWatchRoots(t.Context(), []string{root}, false))
	require.True(t, provider.faults[sources[1].Key].fired.Load())
	require.True(t, provider.faults[sources[3].Key].fired.Load())
	assert.True(t, engine.LastReconciliationResult().Complete)
	last, err := database.GetSession(t.Context(), "session-009")
	require.NoError(t, err)
	assert.NotNil(t, last)
	for _, id := range []string{"session-001", "session-003"} {
		kept, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, kept, id)
	}
}

type manyStreamingFactory struct{ provider *manyStreamingProvider }

func (factory manyStreamingFactory) Definition() parser.AgentDef {
	return factory.provider.Definition()
}

func (factory manyStreamingFactory) Capabilities() parser.Capabilities {
	return factory.provider.Capabilities()
}

// perCallScopeProviderBase builds the ProviderBase a factory hands to its
// per-call wrapper: the shared Def and Caps with this call's config. Shared
// test providers must never have Config written by NewProvider — sync workers
// construct providers concurrently, so the write races with the
// value-receiver reads of the embedded base (Definition, Capabilities).
func perCallScopeProviderBase(
	shared parser.ProviderBase, cfg parser.ProviderConfig,
) parser.ProviderBase {
	return parser.ProviderBase{
		Def: shared.Def, Caps: shared.Caps, Config: cfg.Clone(),
	}
}

// manyStreamingScopedProvider overlays per-call reconciliation scope
// resolution on the shared provider; behavior and counters stay shared.
type manyStreamingScopedProvider struct {
	*manyStreamingProvider
	scopes parser.ProviderBase
}

func (p manyStreamingScopedProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	return p.scopes.ResolveReconciliationScopes(ctx, req)
}

func (factory manyStreamingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return manyStreamingScopedProvider{
		manyStreamingProvider: factory.provider,
		scopes:                perCallScopeProviderBase(factory.provider.ProviderBase, cfg),
	}
}

type directStreamingScopedProvider struct {
	*directStreamingProvider
	scopes parser.ProviderBase
}

func (p directStreamingScopedProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	return p.scopes.ResolveReconciliationScopes(ctx, req)
}

func (factory directStreamingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return directStreamingScopedProvider{
		directStreamingProvider: factory.provider,
		scopes:                  perCallScopeProviderBase(factory.provider.ProviderBase, cfg),
	}
}

type baselineDBBackedProvider struct {
	parser.ProviderBase
	sources           []parser.SourceRef
	fingerprintErrKey string
	parseErrKey       string
	outcomes          map[string]parser.ParseOutcome
	fingerprintCalls  map[string]int
	parseCalls        map[string]int
}

func (provider *baselineDBBackedProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, source := range provider.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := yield(source); err != nil {
			return err
		}
	}
	return nil
}

func (provider *baselineDBBackedProvider) Fingerprint(
	_ context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	provider.fingerprintCalls[source.Key]++
	if source.Key == provider.fingerprintErrKey {
		return parser.SourceFingerprint{}, errors.New("injected fingerprint failure")
	}
	return parser.SourceFingerprint{
		Key: source.FingerprintKey, MTimeNS: 2, Hash: "changed",
	}, nil
}

func (provider *baselineDBBackedProvider) Parse(
	_ context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	provider.parseCalls[req.Source.Key]++
	if req.Source.Key == provider.parseErrKey {
		return parser.ParseOutcome{}, errors.New("injected parse failure")
	}
	return provider.outcomes[req.Source.Key], nil
}

type baselineDBBackedFactory struct{ provider *baselineDBBackedProvider }

func (factory baselineDBBackedFactory) Definition() parser.AgentDef {
	return factory.provider.Definition()
}

func (factory baselineDBBackedFactory) Capabilities() parser.Capabilities {
	return factory.provider.Capabilities()
}

func (factory baselineDBBackedFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return factory.provider
}

func TestSyncProviderDBBackedBaselinesOnlyCompleteSuccessfulSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		configure            func(*baselineDBBackedProvider, string)
		failWrite            bool
		wantStaleWrite       bool
		wantProviderFailures int
		wantFailedParseCalls int
	}{
		{
			name:                 "fingerprint failure",
			wantProviderFailures: 1,
			configure: func(provider *baselineDBBackedProvider, failedPath string) {
				provider.fingerprintErrKey = failedPath
			},
		},
		{
			name:                 "parse failure",
			wantProviderFailures: 1,
			wantFailedParseCalls: 2,
			configure: func(provider *baselineDBBackedProvider, failedPath string) {
				provider.parseErrKey = failedPath
			},
		},
		{
			name:                 "source error",
			wantStaleWrite:       true,
			wantProviderFailures: 1,
			wantFailedParseCalls: 2,
			configure: func(provider *baselineDBBackedProvider, failedPath string) {
				outcome := provider.outcomes[failedPath]
				outcome.SourceErrors = []parser.SourceError{{
					SourceKey: failedPath, SessionID: "failed",
					Err: errors.New("injected member failure"),
				}}
				provider.outcomes[failedPath] = outcome
			},
		},
		{
			name:                 "incomplete result set",
			wantStaleWrite:       true,
			wantProviderFailures: 1,
			wantFailedParseCalls: 2,
			configure: func(provider *baselineDBBackedProvider, failedPath string) {
				outcome := provider.outcomes[failedPath]
				outcome.ResultSetComplete = false
				provider.outcomes[failedPath] = outcome
			},
		},
		{
			name:                 "result needs retry",
			wantStaleWrite:       true,
			wantProviderFailures: 1,
			wantFailedParseCalls: 2,
			configure: func(provider *baselineDBBackedProvider, failedPath string) {
				outcome := provider.outcomes[failedPath]
				outcome.Results[0].DataVersion = parser.DataVersionNeedsRetry
				provider.outcomes[failedPath] = outcome
			},
		},
		{name: "write failure", failWrite: true, wantFailedParseCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const agent parser.AgentType = "baseline-db-backed"
			database := openTestDB(t)
			root := t.TempDir()
			healthyPath := filepath.Join(root, "healthy.db")
			failedPath := filepath.Join(root, "failed.db")
			seedActiveBaselineSource(t, database, agent, "healthy", healthyPath)
			seedActiveBaselineSource(t, database, agent, "failed", failedPath)
			started := time.Unix(1704067200, 0)
			outcome := func(id, path string) parser.ParseOutcome {
				return parser.ParseOutcome{
					Results: []parser.ParseResultOutcome{{
						Result: parser.ParseResult{Session: parser.ParsedSession{
							ID: id, Agent: agent, Project: "project", Machine: "local",
							StartedAt: started, EndedAt: started,
							File: parser.FileInfo{Path: path, Mtime: 2},
						}},
						DataVersion: parser.DataVersionCurrent,
					}},
					ResultSetComplete: true,
				}
			}
			provider := &baselineDBBackedProvider{
				Def: parser.AgentDef{Type: agent, FileBased: false},
				Caps: parser.Capabilities{Source: parser.SourceCapabilities{
					StreamingDiscovery: parser.CapabilitySupported,
				}},
				sources: []parser.SourceRef{
					{Provider: agent, Key: healthyPath, DisplayPath: healthyPath, FingerprintKey: healthyPath},
					{Provider: agent, Key: failedPath, DisplayPath: failedPath, FingerprintKey: failedPath},
				},
				outcomes: map[string]parser.ParseOutcome{
					healthyPath: outcome("healthy", healthyPath),
					failedPath:  outcome("failed", failedPath),
				},
				fingerprintCalls: make(map[string]int),
				parseCalls:       make(map[string]int),
			}
			if tc.configure != nil {
				tc.configure(provider, failedPath)
			}
			if tc.failWrite {
				raw, err := sql.Open("sqlite3", database.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, raw.Close()) })
				_, err = raw.ExecContext(t.Context(), `
					CREATE TRIGGER fail_selected_db_backed_write
					BEFORE INSERT ON sessions
					WHEN NEW.id = 'failed'
					BEGIN
						SELECT RAISE(FAIL, 'injected db-backed write failure');
					END;
				`)
				require.NoError(t, err)
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
				ProviderFactories: []parser.ProviderFactory{
					baselineDBBackedFactory{provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					agent: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(engine.Close)
			writeMode := syncWriteDefault
			if tc.failWrite {
				writeMode = syncWriteBulk
			}

			for pass := 1; pass <= 2; pass++ {
				stats := SyncStats{}
				aborted := engine.syncProviderDBBackedAgent(
					t.Context(), agent, string(agent), writeMode, false,
					newRootSyncScope([]string{root}), &stats, func(int, int) {}, nil,
				)

				assert.False(t, aborted)
				assert.Equal(t, 1, stats.Failed, "pass %d must report the failed source", pass)
				assert.Equal(t, tc.wantProviderFailures, stats.providerFailures,
					"pass %d provider failure count", pass)
				ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
					t.Context(), "local", string(agent),
					[]db.StoredSourcePathHintScope{{Path: root}},
					db.SessionSourceCursor{},
				)
				require.NoError(t, err)
				require.Len(t, ownership, 1,
					"pass %d must leave only the healthy source baselined", pass)
				assert.Equal(t, healthyPath, ownership[0].FilePath)
				if tc.wantStaleWrite {
					_, mtime, found := database.GetFileInfoByPath(t.Context(), failedPath)
					require.True(t, found)
					assert.Equal(t, int64(2), mtime,
						"the valid result from the unclean source must be persisted")
					assert.Less(t, database.GetDataVersionByPath(t.Context(), failedPath),
						db.CurrentDataVersion(),
						"the persisted partial result must remain retryable")
				}
			}
			assert.Equal(t, 2, provider.fingerprintCalls[failedPath])
			assert.Equal(t, tc.wantFailedParseCalls, provider.parseCalls[failedPath],
				"the failed source must not become fresh after an unclean pass")
			assert.Equal(t, 1, provider.parseCalls[healthyPath],
				"the clean source should use the fresh shortcut on the second pass")
		})
	}
}

func TestSyncProviderDBBackedBatchesWarmSourceAttributionLookup(t *testing.T) {
	t.Parallel()
	for _, sourceCount := range []int{1, PageSizeForTest} {
		t.Run(fmt.Sprintf("sources-%d", sourceCount), func(t *testing.T) {
			t.Parallel()
			const agent parser.AgentType = "warm-db-backed"
			database := openTestDB(t)
			root := t.TempDir()
			sources := make([]parser.SourceRef, sourceCount)
			for i := range sourceCount {
				path := filepath.Join(root, fmt.Sprintf("session-%03d.db", i))
				sources[i] = parser.SourceRef{
					Provider: agent, Key: path,
					DisplayPath: path, FingerprintKey: path,
				}
				mtime := int64(2)
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: fmt.Sprintf("session-%03d", i), Project: "project",
					Machine: "local", Agent: string(agent),
					FilePath: &path, FileMtime: &mtime,
				}))
				require.NoError(t, database.SetSessionDataVersion(t.Context(),
					fmt.Sprintf("session-%03d", i), db.CurrentDataVersion(),
				))
			}
			provider := &baselineDBBackedProvider{
				Def: parser.AgentDef{Type: agent, FileBased: false},
				Caps: parser.Capabilities{Source: parser.SourceCapabilities{
					StreamingDiscovery: parser.CapabilitySupported,
				}},
				sources:          sources,
				outcomes:         make(map[string]parser.ParseOutcome),
				fingerprintCalls: make(map[string]int),
				parseCalls:       make(map[string]int),
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				SourceMachines: map[parser.AgentType]map[string]string{
					agent: {root: "local"},
				},
				Machine: "local",
				ProviderFactories: []parser.ProviderFactory{
					baselineDBBackedFactory{provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					agent: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(engine.Close)
			lookupCalls := 0
			engine.sourceAttributionLookupOverride = func(
				ctx context.Context, requested []db.SessionSourcePath,
			) ([]sourcedb.SessionSourceAttribution, error) {
				lookupCalls++
				assert.Len(t, requested, sourceCount)
				return database.ListActiveSessionSourceAttributions(ctx, requested)
			}
			stats := SyncStats{}

			aborted := engine.syncProviderDBBackedAgent(
				t.Context(), agent, string(agent), syncWriteBulk, false,
				newRootSyncScope([]string{root}), &stats, func(int, int) {}, nil,
			)

			assert.False(t, aborted)
			assert.Equal(t, 1, lookupCalls,
				"one warm discovery page must use one attribution lookup")
			assert.Empty(t, provider.parseCalls,
				"current warm sources must not be reparsed")
		})
	}
}

func TestSyncProviderDBBackedBaselinesEveryStoredMachineForSharedSource(
	t *testing.T,
) {
	t.Parallel()
	const agent parser.AgentType = "shared-db-backed"
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "shared.db")
	mtime := int64(2)
	for _, seed := range []struct {
		id      string
		machine string
	}{
		{id: "shared-a", machine: "machine-a"},
		{id: "shared-b", machine: "machine-b"},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: seed.id, Project: "project", Machine: seed.machine,
			Agent: string(agent), FilePath: &path, FileMtime: &mtime,
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			seed.id, db.CurrentDataVersion(),
		))
	}
	provider := &baselineDBBackedProvider{
		Def: parser.AgentDef{Type: agent, FileBased: false},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			StreamingDiscovery: parser.CapabilitySupported,
		}},
		sources: []parser.SourceRef{{
			Provider: agent, Key: path,
			DisplayPath: path, FingerprintKey: path,
		}},
		outcomes:         make(map[string]parser.ParseOutcome),
		fingerprintCalls: make(map[string]int),
		parseCalls:       make(map[string]int),
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		SourceMachines: map[parser.AgentType]map[string]string{
			agent: {root: "renamed-machine"},
		},
		Machine: "local",
		ProviderFactories: []parser.ProviderFactory{
			baselineDBBackedFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	stats := SyncStats{}

	aborted := engine.syncProviderDBBackedAgent(
		t.Context(), agent, string(agent), syncWriteBulk, false,
		newRootSyncScope([]string{root}), &stats, func(int, int) {}, nil,
	)

	assert.False(t, aborted)
	for _, machine := range []string{"machine-a", "machine-b"} {
		ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
			t.Context(), machine, string(agent),
			[]db.StoredSourcePathHintScope{{Path: root}},
			db.SessionSourceCursor{},
		)
		require.NoError(t, err)
		require.Len(t, ownership, 1,
			"shared source must keep proof for %s", machine)
		assert.Equal(t, path, ownership[0].FilePath)
	}
	configured, err := database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "renamed-machine", string(agent),
		[]db.StoredSourcePathHintScope{{Path: root}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	assert.Empty(t, configured,
		"configured relabel must not replace stored source attribution")
}

func TestSyncProviderDBBackedAgentFlushesEachSourceBeforeParsingNext(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	sourceCount := reconciliationPageSize + 1
	sources := make([]parser.SourceRef, sourceCount)
	for i := range sources {
		path := filepath.Join(root, fmt.Sprintf("session-%02d.db", i))
		sources[i] = parser.SourceRef{
			Provider: parser.AgentWarp, Key: path,
			DisplayPath: path, FingerprintKey: path,
		}
	}
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{
			Type: parser.AgentWarp, DisplayName: "Warp", FileBased: false,
		},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			StreamingDiscovery: parser.CapabilitySupported,
		}},
		sources: sources,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			manyStreamingFactory{provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	maxPending := 0
	writeCalls := 0
	engine.writeBatchOverride = func(
		batch []pendingWrite, mode syncWriteMode, force bool,
	) (int, int, int, int) {
		writeCalls++
		maxPending = max(maxPending, len(batch))
		return engine.writeBatch(batch, mode, force)
	}
	stats := SyncStats{}
	progressTotal := 0

	aborted := engine.syncProviderDBBackedAgent(
		t.Context(), parser.AgentWarp, "warp", syncWriteBulk, false,
		newRootSyncScope([]string{root}), &stats,
		func(total, _ int) { progressTotal += total }, nil,
	)

	assert.False(t, aborted)
	assert.Equal(t, 1, maxPending,
		"each source must be flushed before the next source is parsed")
	assert.Equal(t, sourceCount, writeCalls)
	assert.Equal(t, sourceCount, stats.TotalSessions)
	assert.Equal(t, sourceCount, stats.Synced)
	assert.Equal(t, sourceCount, progressTotal)
	assert.Zero(t, provider.discoverCalls.Load(),
		"DB-backed background sync must not materialize the provider archive")
	assert.Equal(t, int32(1), provider.streamCalls.Load(),
		"progress accounting must reuse the sync traversal")
	for i := range sourceCount {
		id := fmt.Sprintf("session-%02d", i)
		stored, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.NotNil(t, stored, "session %s must be persisted", id)
	}
	var cursor db.SessionSourceCursor
	baselineCount := 0
	for {
		page, err := database.ListActiveSessionSourceOwnershipScopesPage(
			t.Context(), "local", string(parser.AgentWarp),
			[]db.StoredSourcePathHintScope{{Path: root}}, cursor,
		)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		baselineCount += len(page)
		cursor = page[len(page)-1].Cursor()
	}
	assert.Equal(t, sourceCount, baselineCount,
		"streamed sources must acquire exact ownership proof across page boundaries")
}

func TestSyncAllStreamsDBBackedDiscoveryExactlyOnce(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.db")
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{Type: parser.AgentWarp, DisplayName: "Warp"},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			StreamingDiscovery: parser.CapabilitySupported,
		}},
		sources: []parser.SourceRef{{
			Provider: parser.AgentWarp, Key: path,
			DisplayPath: path, FingerprintKey: path,
		}},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			manyStreamingFactory{provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)

	assert.False(t, stats.Aborted)
	assert.Zero(t, provider.discoverCalls.Load(),
		"full sync must never materialize DB-backed discovery")
	assert.Equal(t, int32(1), provider.streamCalls.Load(),
		"full sync must count and process sources in one traversal")
	stored, err := database.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, stored)
}

type storedHintScopeProvider struct {
	parser.ProviderBase
	container string
}

func (p *storedHintScopeProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	if req.Path != p.container {
		return nil
	}
	return []parser.StoredSourceHintScope{{
		Path: p.container, IncludeVirtualMembers: true,
	}}
}

func (*storedHintScopeProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func TestProviderForceReplaceRewritesResolvedMultiSessionHintScopes(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	container := filepath.Join(t.TempDir(), "archive")
	remoteContainer := "host:" + container
	for _, id := range []string{"remote-a", "remote-b"} {
		path := remoteContainer + "#" + id
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Agent: "scope-provider", Project: "project", Machine: "host",
			FilePath: &path,
		}))
	}
	provider := &storedHintScopeProvider{
		Def:       parser.AgentDef{Type: "scope-provider"},
		container: container,
	}
	engine := &Engine{
		db:           database,
		pathRewriter: func(path string) string { return "host:" + path },
	}

	ids, err := engine.providerSourceSessionIDsForForceReplace(
		t.Context(), provider, parser.SourceRef{
			Provider: "scope-provider", DisplayPath: container,
		},
	)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"remote-a", "remote-b"}, ids)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = engine.providerSourceSessionIDsForForceReplace(
		canceled, provider, parser.SourceRef{
			Provider: "scope-provider", DisplayPath: container,
		},
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestProviderChangedPathEventKindTreatsExistingHashPathAsPhysical(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session#literal.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))

	assert.Equal(t, "write", providerChangedPathEventKind(path))
}

func TestReconcileWatchRootsNeverCallsDiscoverSliceFallback(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: "direct-streaming"},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{"direct-streaming": {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			"direct-streaming": parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	assert.Zero(t, provider.discoverCalls.Load())
}

func TestReconcileWatchRootsRehydratesJSONLSourcesWithLinearTraversal(t *testing.T) {
	t.Parallel()
	const sourceCount = 24
	const agent parser.AgentType = "bounded-jsonl"
	root := t.TempDir()
	for i := range sourceCount {
		path := filepath.Join(root, fmt.Sprintf("session-%02d.jsonl", i))
		require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	}
	var includeCalls atomic.Int32
	factory := sourceset.NewSourceSetFactory(
		parser.AgentDef{Type: agent, IDPrefix: string(agent) + ":", FileBased: true},
		parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return sourceset.NewJSONLSourceSet(agent, cfg.Roots,
				sourceset.WithInclude(func(string, os.FileInfo) bool {
					includeCalls.Add(1)
					return true
				}),
				sourceset.WithParseFile(func(
					_ context.Context, path string, _ parser.ParseRequest,
				) ([]parser.ParseResult, []string, error) {
					started := time.Unix(1704067200, 0)
					return []parser.ParseResult{{Session: parser.ParsedSession{
						ID: string(agent) + ":" +
							strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
						Agent: agent, Project: "project", Machine: "local",
						StartedAt: started, EndedAt: started,
						File: parser.FileInfo{Path: path},
					}}}, nil, nil
				}),
			)
		},
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:         map[parser.AgentType][]string{agent: {root}},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	assert.Equal(t, int32(sourceCount*2), includeCalls.Load(),
		"one discovery and one exact rehydration check are allowed per source")
	for i := range sourceCount {
		id := fmt.Sprintf("%s:session-%02d", agent, i)
		session, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.NotNil(t, session, "reconciliation must persist %s", id)
	}
}

func TestReconcileWatchRootsParseFailureCannotAcknowledgeComplete(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	source := parser.SourceRef{
		Provider: "direct-streaming", Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	parseErr := errors.New("injected parse failure")
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: "direct-streaming", FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
		source: &source, parseErr: parseErr,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{"direct-streaming": {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			"direct-streaming": parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

	require.ErrorContains(t, err, "watch root reconciliation could not read session files")
	require.ErrorContains(t, err, path)
	result := engine.LastReconciliationResult()
	assert.False(t, result.Complete)
	assert.True(t, result.Aborted)
}

func TestReconcileWatchRootsPartialProviderOutcomesCannotAcknowledgeComplete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome parser.ParseOutcome
	}{
		{
			name: "source error",
			outcome: parser.ParseOutcome{
				SourceErrors: []parser.SourceError{{
					SessionID: "partial", Err: errors.New("member parse failed"),
				}},
				ResultSetComplete: true,
			},
		},
		{
			name: "incomplete result set",
			outcome: parser.ParseOutcome{
				ResultSetComplete: false,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			path := filepath.Join(root, "partial.jsonl")
			require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
			source := parser.SourceRef{
				Provider: "partial-streaming", Key: path,
				DisplayPath: path, FingerprintKey: path,
			}
			provider := &directStreamingProvider{
				Def: parser.AgentDef{Type: "partial-streaming", FileBased: true},
				Caps: parser.Capabilities{Source: parser.SourceCapabilities{
					DiscoverSources:    parser.CapabilitySupported,
					StreamingDiscovery: parser.CapabilitySupported,
					WatchSources:       parser.CapabilitySupported,
					FindSource:         parser.CapabilitySupported,
				}},
				source: &source, parseOutcome: tc.outcome,
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{"partial-streaming": {root}},
				Machine:   "local",
				ProviderFactories: []parser.ProviderFactory{
					directStreamingFactory{provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					"partial-streaming": parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(engine.Close)

			err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)
			require.Error(t, err)
			result := engine.LastReconciliationResult()
			assert.False(t, result.Complete)
			assert.True(t, result.Aborted)
		})
	}
}

func TestReconcileWatchRootsCwdFilteredZeroResultRevokesDeletionProof(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "cwd-filtered-zero-result"
	const sessionID = "outside-session"
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "outside.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	source := parser.SourceRef{
		Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
	}
	started := time.Unix(1704067200, 0)
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
		source: &source,
		parseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: sessionID, Agent: agent, Project: "outside", Machine: "local",
					Cwd: "/workspace/personal", StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: path},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	newEngine := func(includeCwdPrefixes []string) *Engine {
		return NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:          map[parser.AgentType][]string{agent: {root}},
			Machine:            "local",
			IncludeCwdPrefixes: includeCwdPrefixes,
			ProviderFactories: []parser.ProviderFactory{
				directStreamingFactory{provider: provider},
			},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				agent: parser.ProviderMigrationProviderAuthoritative,
			},
		})
	}

	engine := newEngine(nil)
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{root}, false,
	))
	engine.Close()
	active, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, active, "initial reconciliation must archive the session")
	ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(agent),
		[]db.StoredSourcePathHintScope{{Path: root}}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, ownership, 1,
		"initial reconciliation must establish deletion proof")

	provider.parseOutcome = parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace:      true,
		SkipReason:        parser.SkipNoSession,
	}
	engine = newEngine([]string{"/workspace/work"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{root}, false,
	))
	ownership, err = database.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(agent),
		[]db.StoredSourcePathHintScope{{Path: root}}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	assert.Empty(t, ownership,
		"a CWD-rejected zero-result source must lose deletion proof")

	require.NoError(t, os.Remove(path))
	provider.source = nil
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{root}, false,
	))
	active, err = database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.NotNil(t, active,
		"removing the filtered source must preserve the archived session")
}

func TestReconcileWatchRootsArchiveWriteFailureCannotAcknowledgeComplete(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "write-failure.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	source := parser.SourceRef{
		Provider: "write-failure-streaming", Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: "write-failure-streaming", FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported, StreamingDiscovery: parser.CapabilitySupported,
			WatchSources: parser.CapabilitySupported, FindSource: parser.CapabilitySupported,
		}},
		source: &source,
		parseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "write-failure:session", Agent: "write-failure-streaming",
					Project: "project", Machine: "local",
					StartedAt: time.Unix(1704067200, 0), EndedAt: time.Unix(1704067201, 0),
					File: parser.FileInfo{Path: path},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{"write-failure-streaming": {root}},
		Machine:   "local", ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			"write-failure-streaming": parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	engine.writeBatchOverride = func(batch []pendingWrite, _ syncWriteMode, _ bool) (int, int, int, int) {
		return 0, 0, len(batch), 0
	}

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

	require.Error(t, err)
	result := engine.LastReconciliationResult()
	assert.False(t, result.Complete)
	assert.True(t, result.Aborted)
}

func TestReconcileWatchRootsOpenCodeGateSkipsUnchangedContainerInConstantState(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	containerPath := filepath.Join(root, "opencode.db")
	container, err := sql.Open("sqlite3", containerPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Close()) })
	_, err = container.ExecContext(t.Context(), "CREATE TABLE session (id TEXT PRIMARY KEY)")
	require.NoError(t, err)
	path := containerPath + "#ses-gated"
	source := parser.SourceRef{
		Provider: parser.AgentOpenCode, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	provider := &directStreamingProvider{
		Def: parser.AgentDef{Type: parser.AgentOpenCode},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
		}},
		source: &source,
		parseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "opencode:ses-gated", Agent: parser.AgentOpenCode,
					Project: "project", Machine: "local",
					StartedAt: time.Unix(1704067200, 0),
					EndedAt:   time.Unix(1704067201, 0),
					File:      parser.FileInfo{Path: path},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			directStreamingFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentOpenCode: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), nil, true))
	assert.Equal(t, int32(1), provider.parseCalls.Load(),
		"authoritative discovery must not force-parse an unchanged trusted container")
}

func (f failingDBBackedFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

type failingDBBackedScopedProvider struct {
	*failingDBBackedProvider
	scopes parser.ProviderBase
}

func (p failingDBBackedScopedProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	return p.scopes.ResolveReconciliationScopes(ctx, req)
}

func (f failingDBBackedFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return failingDBBackedScopedProvider{
		failingDBBackedProvider: f.provider,
		scopes:                  perCallScopeProviderBase(f.provider.ProviderBase, cfg),
	}
}

func TestReconcileWatchRootsFailsWhenDBBackedDiscoveryFails(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	discoveryErr := errors.New("provider database unavailable")
	provider := failingDBBackedProvider{
		Def: parser.AgentDef{
			Type: parser.AgentWarp, DisplayName: "Warp", FileBased: false,
		},
		err: discoveryErr, failOnCall: 1,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: &provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider discoveries failed")
	assert.Equal(t, int32(1), provider.calls.Load())
}

func TestReconcileWatchRootsFailsWhenFileDiscoveryFails(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	provider := failingDBBackedProvider{
		Def: parser.AgentDef{
			Type: parser.AgentCowork, DisplayName: "Cowork", FileBased: true,
		},
		err: errors.New("source listing unavailable"), failOnCall: 1,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: &provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider discoveries failed")
}

func TestReconcileWatchRootsCancellationIsAbortedAndCleansSpool(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := engine.ReconcileWatchRoots(ctx, []string{root}, false)

	require.ErrorIs(t, err, context.Canceled)
	result := engine.LastReconciliationResult()
	assert.True(t, result.Aborted)
	assert.False(t, result.Complete)
	matches, globErr := filepath.Glob(filepath.Join(filepath.Dir(database.Path()), ".agentsview-reconcile-*.db*"))
	require.NoError(t, globErr)
	assert.Empty(t, matches)
}

func TestReconcileWatchRootsCancellationAfterSpoolCreationCleansSpool(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithCancel(t.Context())
	var scratchPath string
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := newReconciliationSpool(ctx, path)
		if err != nil {
			return nil, err
		}
		scratchPath = spool.path
		cancel()
		return spool, nil
	}

	err := engine.ReconcileWatchRoots(ctx, []string{root}, false)

	require.ErrorIs(t, err, context.Canceled)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_, statErr := os.Stat(scratchPath + suffix)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	}
}

func TestReconcileWatchRootsCancellationDuringLaterSpoolPage(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	const agent parser.AgentType = "paged-cancel"
	sources := make([]parser.SourceRef, 300)
	for i := range sources {
		path := filepath.Join(root, fmt.Sprintf("session-%03d.fixture", i))
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
		sources[i] = parser.SourceRef{
			Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
		}
	}
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
		}},
		sources: sources,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{manyStreamingFactory{provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	engine.cacheSkip(filepath.Join(root, "seeded-skip.jsonl"), 42)
	ctx, cancel := context.WithCancel(t.Context())
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := newReconciliationSpool(ctx, path)
		if err != nil {
			return nil, err
		}
		return &cancelOnLaterPageSpool{reconciliationSpoolStore: spool, cancel: cancel}, nil
	}

	err := engine.ReconcileWatchRoots(ctx, []string{root}, false)

	require.ErrorIs(t, err, context.Canceled)
	result := engine.LastReconciliationResult()
	assert.True(t, result.Aborted)
	assert.Equal(t, reconciliationPageSize, result.Metrics.MaxSpoolPageRows)
	skipped, loadErr := database.LoadSkippedFiles(t.Context())
	require.NoError(t, loadErr)
	assert.Empty(t, skipped,
		"a canceled direct pass must not persist the archive-sized skip cache")
}

func TestReconcileWatchRootsPartialSecondPageArchiveWriteFailure(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	const agent parser.AgentType = "paged-write-failure"
	sources := make([]parser.SourceRef, PageSizeForTest+4)
	for i := range sources {
		path := filepath.Join(root, fmt.Sprintf("session-%03d.fixture", i))
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
		sources[i] = parser.SourceRef{
			Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
		}
	}
	provider := &manyStreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
		}},
		sources: sources,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{manyStreamingFactory{provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	writeCalls := 0
	engine.writeBatchOverride = func(
		batch []pendingWrite, mode syncWriteMode, force bool,
	) (int, int, int, int) {
		writeCalls++
		// Each page fits one write batch, so this is the second page.
		if writeCalls == 2 {
			return 0, 0, len(batch), 0
		}
		return engine.writeBatch(batch, mode, force)
	}

	err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

	require.Error(t, err)
	assert.Equal(t, 2, writeCalls, "failure must occur in the second spool page")
	result := engine.LastReconciliationResult()
	assert.True(t, result.Aborted)
	assert.False(t, result.Complete)
	firstPage, getErr := database.GetSession(t.Context(), "session-000")
	require.NoError(t, getErr)
	require.NotNil(t, firstPage, "completed first-page writes must be durable")
	failedPage, getErr := database.GetSession(t.Context(), fmt.Sprintf("session-%03d", PageSizeForTest))
	require.NoError(t, getErr)
	assert.Nil(t, failedPage, "failed second-page batch must not be acknowledged")
}

func TestCanonicalReconciliationSourceIdentityWindowsCollisions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		left     string
		right    string
		wantSame bool
	}{
		{
			name:  "drive casing and separators",
			left:  `C:\Users\Demo\Sessions\one.jsonl`,
			right: `c:/users/demo/sessions/one.jsonl`, wantSame: true,
		},
		{
			name:  "different volumes",
			left:  `C:\Users\Demo\Sessions\one.jsonl`,
			right: `D:\Users\Demo\Sessions\one.jsonl`, wantSame: false,
		},
		{
			name:  "virtual container identity",
			left:  `C:\Users\Demo\state.vscdb#session-one`,
			right: `c:/users/demo/state.vscdb#session-one`, wantSame: true,
		},
		{
			name:  "virtual member remains distinct",
			left:  `C:\Users\Demo\state.vscdb#session-one`,
			right: `c:/users/demo/state.vscdb#session-two`, wantSame: false,
		},
		{
			name:  "posix casing remains distinct",
			left:  `/Users/Demo/session.jsonl`,
			right: `/users/demo/session.jsonl`, wantSame: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.wantSame, sameReconciliationSourcePath(tc.left, tc.right))
		})
	}
}

type cancelOnLaterPageSpool struct {
	reconciliationSpoolStore
	cancel context.CancelFunc
}

func (spool *cancelOnLaterPageSpool) Page(
	ctx context.Context, cursor reconciliationCursor, limit int,
) ([]reconciliationCandidate, error) {
	if cursor.Identity != "" {
		spool.cancel()
	}
	return spool.reconciliationSpoolStore.Page(ctx, cursor, limit)
}

type removeCursorOnPageSpool struct {
	reconciliationSpoolStore
	path    string
	removed *atomic.Bool
}

func (spool *removeCursorOnPageSpool) Page(ctx context.Context, cursor reconciliationCursor, limit int) ([]reconciliationCandidate, error) {
	page, err := spool.reconciliationSpoolStore.Page(ctx, cursor, limit)
	if err == nil && len(page) > 0 && spool.removed.CompareAndSwap(false, true) {
		err = os.Remove(spool.path)
	}
	return page, err
}

func TestStartupReconcilesCursorDeletedAfterDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const sessionID = "cccccccc-dddd-4eee-8fff-000000000000"
	path := filepath.Join(root, "project-a", "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"role":"user","message":{"content":"hello"}}`+"\n"), 0o644))
	factory, ok := providers.FactoryByType(parser.AgentCursor)
	require.True(t, ok)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{factory},
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.True(t, stats.ProcessingComplete())
	var removed atomic.Bool
	baseFactory := engine.reconciliationSpoolFactory
	engine.reconciliationSpoolFactory = func(ctx context.Context, spoolPath string) (reconciliationSpoolStore, error) {
		spool, err := baseFactory(ctx, spoolPath)
		if err != nil {
			return nil, err
		}
		return &removeCursorOnPageSpool{reconciliationSpoolStore: spool, path: path, removed: &removed}, nil
	}
	require.NoError(t, engine.ReconcileStartupWatchRoots(t.Context(), []string{root}, false))
	require.True(t, removed.Load())
	session, err := database.GetSessionFull(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assertSourceMissingState(t, session)
}

func TestReconcileWatchRootsRemoteOnlyIncrementalScopeIsBoundedNoOp(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	localRoot := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {localRoot, "s3://bucket/machine/claude"},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	engine.reconciliationSpoolFactory = func(context.Context, string) (reconciliationSpoolStore, error) {
		require.FailNow(t, "remote-only incremental reconciliation enumerated local sources")
		return nil, nil
	}

	err := engine.ReconcileWatchRoots(
		t.Context(), []string{"s3://bucket/machine/claude"}, false,
	)

	require.NoError(t, err)
	result := engine.LastReconciliationResult()
	assert.True(t, result.Complete)
	assert.False(t, result.Aborted)
	assert.Equal(t, 1, result.Metrics.ExcludedRemoteRoots)
}

func TestReconcileWatchRootsAuthoritativeIOErrorsDoNotFalseTombstone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		agent parser.AgentType
		setup func(*testing.T, string) string
	}{
		{
			name: "cursor transcript resolution", agent: parser.AgentCursor,
			setup: func(t *testing.T, root string) string {
				t.Helper()

				project := filepath.Join(root, "Users-demo")
				require.NoError(t, os.MkdirAll(project, 0o755))
				require.NoError(t, os.Symlink(
					filepath.Join(root, "missing-transcripts"),
					filepath.Join(project, "agent-transcripts"),
				))
				return filepath.Join(project, "agent-transcripts", "session.jsonl")
			},
		},
		{
			name: "cowork metadata read", agent: parser.AgentCowork,
			setup: func(t *testing.T, root string) string {
				t.Helper()

				dir := filepath.Join(root, "org", "workspace")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(dir, "local_50000000-0000-4000-8000-000000000099.json"),
					[]byte("{"), 0o600,
				))
				return filepath.Join(dir, "local_50000000-0000-4000-8000-000000000099", "session.jsonl")
			},
		},
		{
			name: "cursor candidate stat", agent: parser.AgentCursor,
			setup: func(t *testing.T, root string) string {
				t.Helper()

				transcripts := filepath.Join(root, "Users-demo", "agent-transcripts")
				nested := filepath.Join(transcripts, "session")
				require.NoError(t, os.MkdirAll(nested, 0o755))
				candidate := filepath.Join(nested, "session.jsonl")
				require.NoError(t, os.Symlink(filepath.Join(root, "missing-cursor"), candidate))
				return candidate
			},
		},
		{
			name: "cowork candidate stat", agent: parser.AgentCowork,
			setup: func(t *testing.T, root string) string {
				t.Helper()

				const sessionDir = "local_50000000-0000-4000-8000-000000000097"
				const cli = "c0000000-0000-4000-8000-000000000097"
				workspace := filepath.Join(root, "org", "workspace")
				project := filepath.Join(
					workspace, sessionDir, ".claude", "projects", "-sessions-demo",
				)
				require.NoError(t, os.MkdirAll(project, 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(workspace, sessionDir+".json"),
					[]byte(`{"cliSessionId":"`+cli+`"}`), 0o600,
				))
				require.NoError(t, os.WriteFile(
					filepath.Join(project, cli+".jsonl"), []byte("{}\n"), 0o600,
				))
				subagents := filepath.Join(project, cli, "subagents")
				require.NoError(t, os.MkdirAll(subagents, 0o755))
				candidate := filepath.Join(subagents, "agent-broken.jsonl")
				require.NoError(t, os.Symlink(filepath.Join(root, "missing-cowork"), candidate))
				return candidate
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			storedPath := tc.setup(t, root)
			id := "preserved-" + string(tc.agent)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: id, Agent: string(tc.agent), Project: "project", Machine: "local",
				FilePath: &storedPath,
			}))
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)

			err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

			require.Error(t, err)
			result := engine.LastReconciliationResult()
			assert.False(t, result.Complete)
			assert.True(t, result.Aborted)
			stored, getErr := database.GetSession(t.Context(), id)
			require.NoError(t, getErr)
			require.NotNil(t, stored, "authoritative I/O failure must not tombstone")
		})
	}
}

func TestReconcileWatchRootsSpoolErrorsAbortAndCleanScratchFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failWrite bool
	}{
		{name: "write", failWrite: true},
		{name: "query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "project"), 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "project", "session.jsonl"), []byte("{}\n"), 0o644,
			))
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			injected := errors.New("injected spool " + tc.name + " failure")
			var scratchPath string
			engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
				spool, err := newReconciliationSpool(ctx, path)
				if err != nil {
					return nil, err
				}
				scratchPath = spool.path
				return &failingReconciliationSpool{
					reconciliationSpoolStore: spool,
					err:                      injected,
					failWrite:                tc.failWrite,
				}, nil
			}

			err := engine.ReconcileWatchRoots(t.Context(), []string{root}, false)

			require.ErrorIs(t, err, injected)
			result := engine.LastReconciliationResult()
			assert.True(t, result.Aborted)
			assert.False(t, result.Complete)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_, statErr := os.Stat(scratchPath + suffix)
				assert.ErrorIs(t, statErr, os.ErrNotExist)
			}
		})
	}
}

type failingReconciliationSpool struct {
	reconciliationSpoolStore
	err       error
	failWrite bool
}

type cleanupErrorReconciliationSpool struct {
	reconciliationSpoolStore
	err error
}

func (spool *cleanupErrorReconciliationSpool) CloseAndRemove(ctx context.Context) error {
	cleanupErr := spool.reconciliationSpoolStore.CloseAndRemove(ctx)
	return errors.Join(spool.err, cleanupErr)
}

func TestReconciliationReplacementIndexReportsDiscoveryAndCleanupErrors(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	discoveryErr := errors.New("replacement discovery failed")
	cleanupErr := errors.New("replacement cleanup failed")
	provider := &failingDBBackedProvider{
		Def:    parser.AgentDef{Type: parser.AgentClaude, FileBased: true},
		Config: parser.ProviderConfig{Roots: []string{root}},
		err:    discoveryErr, failOnCall: 1,
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := newReconciliationSpool(ctx, path)
		if err != nil {
			return nil, err
		}
		return &cleanupErrorReconciliationSpool{
			reconciliationSpoolStore: spool,
			err:                      cleanupErr,
		}, nil
	}

	index, err := engine.buildReconciliationReplacementIndex(
		t.Context(), provider, []string{root},
	)

	assert.Nil(t, index)
	require.ErrorIs(t, err, discoveryErr)
	assert.ErrorIs(t, err, cleanupErr)
}

func (spool *failingReconciliationSpool) Add(
	ctx context.Context, candidate reconciliationCandidate,
) error {
	if spool.failWrite {
		return spool.err
	}
	return spool.reconciliationSpoolStore.Add(ctx, candidate)
}

func (spool *failingReconciliationSpool) Page(
	context.Context, reconciliationCursor, int,
) ([]reconciliationCandidate, error) {
	if !spool.failWrite {
		return nil, spool.err
	}
	return nil, errors.New("unexpected page after write failure")
}

// tombstoneMissingWatchSourcesUnderSyncLock mirrors the production
// changed-path pass, which holds syncMu while calling the locked tombstone
// variant with no reconciliation spool (see the missing-path branch of
// SyncPathsContext in engine.go).
func tombstoneMissingWatchSourcesUnderSyncLock(
	ctx context.Context, engine *Engine, roots []string,
) (int, error) {
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	return engine.tombstoneMissingWatchSourcesLocked(ctx, roots, nil)
}

func TestTombstoneMissingWatchSourcesScopesSharedPathByAgent(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	shared := filepath.Join(root, "shared.jsonl")
	for _, session := range []db.Session{
		{ID: "claude-shared", Agent: "claude", Project: "project", Machine: "local", FilePath: &shared},
		{ID: "codex-shared", Agent: "codex", Project: "project", Machine: "local", FilePath: &shared},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), session))
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", []db.SessionSourcePath{
			{Agent: "claude", FilePath: shared},
			{Agent: "codex", FilePath: shared},
		},
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
			parser.AgentCodex:  {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
		t.Context(), engine, []string{root},
	)
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	for _, id := range []string{"claude-shared", "codex-shared"} {
		active, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.NotNil(t, active)
	}
}

// The spool-less tombstone path (watcher missing-path passes) must keep the
// same replacement semantics through the lazily built disk-backed index: a
// missing tracked copy with a surviving same-UUID duplicate is preserved,
// and a copy with no survivor is tombstoned.
func TestTombstoneMissingWatchSourcesCodexReplacementFallback(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir, archivedDir},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	duplicated := "f7a8b9ca-7890-1234-ef01-456789012300"
	solo := "f7a8b9ca-7890-1234-ef01-456789012301"
	contentFor := func(uuid string) string {
		return testjsonl.NewSessionBuilder().
			AddCodexMeta(
				"2026-05-04T14:00:00Z", uuid, "/home/user/code/api",
				"codex_cli_rs",
			).
			AddCodexMessage("2026-05-04T14:00:01Z", "user", "Copy "+uuid).
			String()
	}
	duplicatedArchived := filepath.Join(
		archivedDir, "rollout-2026-05-04T14-31-58-"+duplicated+".jsonl",
	)
	soloArchived := filepath.Join(
		archivedDir, "rollout-2026-05-04T14-31-58-"+solo+".jsonl",
	)
	require.NoError(t, os.WriteFile(
		duplicatedArchived, []byte(contentFor(duplicated)), 0o644,
	))
	require.NoError(t, os.WriteFile(
		soloArchived, []byte(contentFor(solo)), 0o644,
	))
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	liveDir := filepath.Join(codexDir, "2026", "05", "04")
	require.NoError(t, os.MkdirAll(liveDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(
			liveDir, "rollout-2026-05-04T02-10-04-"+duplicated+".jsonl",
		),
		[]byte(contentFor(duplicated)), 0o644,
	))
	require.NoError(t, os.Remove(duplicatedArchived))
	require.NoError(t, os.Remove(soloArchived))

	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
		t.Context(), engine, []string{codexDir, archivedDir},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)

	preserved, err := database.GetSession(t.Context(), "codex:"+duplicated)
	require.NoError(t, err)
	assert.NotNil(t, preserved,
		"a surviving same-UUID duplicate is a replacement, not a deletion")
	gone, err := database.GetSession(t.Context(), "codex:"+solo)
	require.NoError(t, err)
	assert.NotNil(t, gone,
		"a missing copy with no survivor must be marked source-missing")
}

func TestTombstoneMissingWatchSourcesPaginatesLargeArchive(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	total := sourcedb.WatchReconcileSourcePageSize*2 + 1
	sources := make([]db.SessionSourcePath, 0, total)
	for i := range total {
		path := filepath.Join(root, fmt.Sprintf("source-%04d.jsonl", i))
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: fmt.Sprintf("session-%04d", i), Agent: "claude",
			Project: "project", Machine: "local", FilePath: &path,
		}))
		sources = append(sources, db.SessionSourcePath{
			Agent: "claude", FilePath: path,
		})
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", sources,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
		t.Context(), engine, []string{root},
	)
	require.NoError(t, err)
	assert.Equal(t, total, deleted,
		"reconciliation must advance across every fixed-size ownership page")
}

func TestTombstoneMissingWatchSourcesDoesNotRediscoverEachOwnership(t *testing.T) {
	t.Parallel()
	for _, total := range []int{1, sourcedb.WatchReconcileSourcePageSize} {
		t.Run(fmt.Sprintf("sessions-%d", total), func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			sources := make([]db.SessionSourcePath, 0, total)
			for i := range total {
				path := filepath.Join(root, fmt.Sprintf("missing-%04d.jsonl", i))
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: fmt.Sprintf("cowork:missing-%04d", i), Agent: string(parser.AgentCowork),
					Project: "project", Machine: "local", FilePath: &path,
				}))
				sources = append(sources, db.SessionSourcePath{
					Agent: string(parser.AgentCowork), FilePath: path,
				})
			}
			require.NoError(t, database.BaselineActiveSessionSourcePaths(
				t.Context(), "local", sources,
			))
			provider := &lookupSourceProvider{
				Def: parser.AgentDef{
					Type: parser.AgentCowork, IDPrefix: "cowork:", FileBased: true,
				},
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCowork: {root},
				},
				Machine: "local",
				ProviderFactories: []parser.ProviderFactory{
					lookupSourceFactory{provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(engine.Close)

			deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
				t.Context(), engine, []string{root},
			)

			require.NoError(t, err)
			assert.Equal(t, total, deleted)
			assert.Empty(t, provider.findRequests,
				"authoritative reconciliation must not rescan the archive per missing row")
		})
	}
}

func TestTombstoneMissingWatchSourcesDoesNotInferUnvalidatedVirtualPaths(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	container := filepath.Join(root, "sessions.db")
	wantPaths := make(map[string]struct{}, sourcedb.WatchReconcileSourcePageSize)
	sources := make([]db.SessionSourcePath, 0, sourcedb.WatchReconcileSourcePageSize)
	for i := range sourcedb.WatchReconcileSourcePageSize {
		virtualPath := parser.VirtualSourcePath(
			container, fmt.Sprintf("session-%03d", i),
		)
		wantPaths[virtualPath] = struct{}{}
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: fmt.Sprintf("session-%03d", i), Agent: "claude",
			Project: "project", Machine: "local", FilePath: &virtualPath,
		}))
		sources = append(sources, db.SessionSourcePath{
			Agent: "claude", FilePath: virtualPath,
		})
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", sources,
	))
	var statCalls atomic.Int32
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	engine.lstat = func(path string) (os.FileInfo, error) {
		statCalls.Add(1)
		_, expected := wantPaths[path]
		assert.True(t, expected, "only the exact stored path may be checked")
		delete(wantPaths, path)
		return nil, os.ErrNotExist
	}

	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
		t.Context(), engine, []string{root},
	)
	require.NoError(t, err)
	assert.Equal(t, sourcedb.WatchReconcileSourcePageSize, deleted)
	assert.Equal(t, int32(sourcedb.WatchReconcileSourcePageSize), statCalls.Load())
	assert.Empty(t, wantPaths,
		"provider-neutral reconciliation must not reinterpret '#' as virtual syntax")
}

func TestReconcileWatchRootsRefreshesRecreatedSourceMissingSession(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	path := fx.writeClaudeSession(t, "project", "session.jsonl", "first")

	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	active, err := fx.db.GetSession(t.Context(), "session")
	require.NoError(t, err)
	require.NotNil(t, active)

	require.NoError(t, os.Remove(path))
	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	active, err = fx.db.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, active, "missing source remains browsable after reconciliation")

	fx.writeClaudeSession(t, "project", "session.jsonl", "recreated")
	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	active, err = fx.db.GetSession(t.Context(), "session")
	require.NoError(t, err)
	require.NotNil(t, active, "session remains visible after source recreation")
	require.NotNil(t, active.FirstMessage)
	assert.Equal(t, "recreated", *active.FirstMessage)
	messages, err := fx.db.GetAllMessages(t.Context(), "session")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "recreated", messages[0].Content,
		"source return must replace messages retained while the source was missing")
}

func TestReconcileWatchRootsRefreshesByteIdenticalSourceWithWarmSkipCache(
	t *testing.T,
) {
	t.Parallel()
	fx := newEngineFixture(t)
	t.Cleanup(func() { fx.engine.Close() })
	path := fx.writeClaudeSession(t, "project", "session.jsonl", "unchanged")
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	originalInfo, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	storedHash, ok := fx.db.GetFileHashByPath(t.Context(), path)
	require.True(t, ok)
	cacheKey := providerProcessCacheKeyWithHash(
		path,
		parser.SourceFingerprint{Hash: storedHash},
		parser.ProviderSyncSemantics{FingerprintHashInCacheKey: true},
	)
	fx.engine.cacheSkip(cacheKey, originalInfo.ModTime().UnixNano())
	assert.Equal(t, 1, fx.engine.persistSkipCache(t.Context()),
		"the restart regression requires a persisted hash-qualified skip")

	require.NoError(t, os.Remove(path))
	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	active, err := fx.db.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, active, "missing source remains browsable after reconciliation")

	fx.engine.Close()
	fx.engineWithEmitter(t.Context(), nil)

	require.NoError(t, os.WriteFile(path, content, 0o644))
	require.NoError(t, os.Chtimes(path, originalInfo.ModTime(), originalInfo.ModTime()))
	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))

	active, err = fx.db.GetSession(t.Context(), "session")
	require.NoError(t, err)
	require.NotNil(t, active,
		"source-missing state must not retain a cache entry that hides restoration")
	require.NotNil(t, active.FirstMessage)
	assert.Equal(t, "unchanged", *active.FirstMessage)
}

func TestReconcileWatchRootsPreservesHistoricalRowsUntilExactSourceObserved(
	t *testing.T,
) {
	t.Parallel()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	historicalPath := filepath.Join(
		fx.claudeDir, "historical", "already-pruned.jsonl",
	)
	require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{
		ID:       "historical",
		Project:  "archive",
		Machine:  "local",
		Agent:    string(parser.AgentClaude),
		FilePath: &historicalPath,
	}))
	observedPath := fx.writeClaudeSession(
		t, "project", "observed.jsonl", "currently present",
	)

	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	historical, err := fx.db.GetSession(t.Context(), "historical")
	require.NoError(t, err)
	require.NotNil(t, historical,
		"the first local observation must preserve pre-existing archive rows")
	observed, err := fx.db.GetSession(t.Context(), "observed")
	require.NoError(t, err)
	require.NotNil(t, observed)

	require.NoError(t, os.Remove(observedPath))
	require.NoError(t, fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	))
	historical, err = fx.db.GetSession(t.Context(), "historical")
	require.NoError(t, err)
	require.NotNil(t, historical,
		"a never-observed historical row must remain in the persistent archive")
	observed, err = fx.db.GetSession(t.Context(), "observed")
	require.NoError(t, err)
	assert.NotNil(t, observed,
		"a source observed by the prior pass can be marked source-missing")
}

func TestReconciliationSourceBaselineUsesStoredPathRewrite(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	localPath := filepath.Join(t.TempDir(), "session.jsonl")
	storedPath := "host:" + localPath
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "session", Project: "project", Machine: "host",
		Agent: "claude", FilePath: &storedPath,
	}))
	engine := &Engine{
		db: database, machine: "host",
		pathRewriter: func(path string) string { return "host:" + path },
	}

	require.NoError(t, engine.baselineReconciliationCandidates(
		t.Context(), []reconciliationCandidate{{
			Provider: parser.AgentClaude, Identity: "session", Path: localPath,
			Machine: "host",
		}}, []machineSessionSource{{
			Machine: "host",
			Source:  db.SessionSourcePath{Agent: "claude", FilePath: storedPath},
		}},
		nil, nil,
	))
	changed, err := database.MarkSessionSourceMissing(
		t.Context(), "host", "claude", "session", storedPath,
	)
	require.NoError(t, err)
	assert.True(t, changed,
		"the local candidate must baseline the path form stored by remote sync")
}

func TestTombstoneMissingWatchSourcesPreservesOneWayRewrittenOwnership(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	localPath := filepath.Join(root, "source", "session.jsonl")
	storedPath := filepath.Join(root, "canonical", "session.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "remote~session", Project: "project", Machine: "remote",
		Agent: string(parser.AgentClaude), FilePath: &storedPath,
	}))
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "remote", []db.SessionSourcePath{{
			Agent: string(parser.AgentClaude), FilePath: storedPath,
		}},
	))
	engine := withTestSources(&Engine{
		db: database, machine: "remote",
		pathRewriter: func(path string) string {
			require.Equal(t, localPath, path)
			return storedPath
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})

	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(
		t.Context(), engine, []string{root},
	)
	require.NoError(t, err)
	assert.Zero(t, deleted,
		"one-way path rewriting cannot authoritatively prove remote source loss")
	stored, err := database.GetSession(t.Context(), "remote~session")
	require.NoError(t, err)
	assert.NotNil(t, stored)
}

func TestSyncPathsBaselinesPresentSourceBeforeLaterDelete(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	path := fx.writeClaudeSession(t, "project", "incremental.jsonl", "present")

	fx.engine.SyncPathsContext(t.Context(), []string{path})
	active, err := fx.db.GetSession(t.Context(), "incremental")
	require.NoError(t, err)
	require.NotNil(t, active)

	require.NoError(t, os.Remove(path))
	fx.engine.SyncPathsContext(t.Context(), []string{path})
	active, err = fx.db.GetSession(t.Context(), "incremental")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a later watcher delete may mark the exact observed path source-missing")
}

func TestStartupMaintenanceWaitsForForegroundSyncAndSerializesLaterSyncs(
	t *testing.T,
) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	maintenanceStarted := make(chan struct{})
	releaseMaintenance := make(chan struct{})
	maintenanceDone := make(chan error, 1)
	go func() {
		maintenanceDone <- engine.RunStartupMaintenance(ctx, func() error {
			close(maintenanceStarted)
			<-releaseMaintenance
			return nil
		})
	}()
	assert.Never(t, func() bool {
		return closed(maintenanceStarted)
	}, 100*time.Millisecond, 10*time.Millisecond,
		"deferred maintenance must wait for the foreground sync")

	foregroundStarted := make(chan struct{})
	releaseForeground := make(chan struct{})
	foregroundDone := make(chan error, 1)
	go func() {
		_, err := engine.SyncThenRun(ctx, false, nil, func(bool) error {
			close(foregroundStarted)
			<-releaseForeground
			return nil
		})
		foregroundDone <- err
	}()
	require.Eventually(t, func() bool {
		return closed(foregroundStarted)
	}, time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool {
		return closed(maintenanceStarted)
	}, 100*time.Millisecond, 10*time.Millisecond,
		"maintenance must remain deferred while the foreground sync runs")

	close(releaseForeground)
	require.NoError(t, <-foregroundDone)
	require.Eventually(t, func() bool {
		return closed(maintenanceStarted)
	}, time.Second, 10*time.Millisecond,
		"foreground completion must release startup maintenance")

	laterSyncStarted := make(chan struct{})
	releaseLaterSync := make(chan struct{})
	laterSyncDone := make(chan error, 1)
	go func() {
		_, err := engine.SyncThenRun(ctx, false, nil, func(bool) error {
			close(laterSyncStarted)
			<-releaseLaterSync
			return nil
		})
		laterSyncDone <- err
	}()
	assert.Never(t, func() bool {
		return closed(laterSyncStarted)
	}, 100*time.Millisecond, 10*time.Millisecond,
		"startup maintenance must hold the sync lock")

	close(releaseMaintenance)
	require.NoError(t, <-maintenanceDone)
	require.Eventually(t, func() bool {
		return closed(laterSyncStarted)
	}, time.Second, 10*time.Millisecond)
	close(releaseLaterSync)
	require.NoError(t, <-laterSyncDone)
}

func TestDeferredStartupPassDoesNotAcknowledgeReconciliation(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)

	engine.RecordStartupReconciled(SyncStats{Deferred: 1}, nil)

	assert.False(t, engine.StartupReconciled())
}

func TestStartupSyncFallbackRunsWhenForegroundSyncNeverArrives(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			Machine:                 "local",
			DeferStartupMaintenance: true,
		})
		t.Cleanup(engine.Close)

		maintenanceStarted := make(chan struct{})
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- engine.RunStartupMaintenance(
				t.Context(),
				func() error {
					close(maintenanceStarted)
					return nil
				},
			)
		}()

		stats, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
		require.NoError(t, err)
		assert.True(t, ran)
		assert.False(t, stats.Aborted)
		assert.False(t, engine.LastSyncStartedAt(t.Context()).IsZero(),
			"fallback must perform the skipped startup sync")
		synctest.Wait()
		select {
		case <-maintenanceStarted:
		default:
			require.FailNow(t, "fallback completion must release startup maintenance")
		}
		require.NoError(t, <-maintenanceDone)
	})
}

func TestStartupReconciledCallbackRunsOnceAfterSyncLockRelease(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	callbackDone := make(chan struct{})
	var calls atomic.Int32
	var engine *Engine
	engine = NewEngine(t.Context(), database, EngineConfig{
		Machine: "local",
		OnStartupReconciled: func(stats SyncStats, err error) {
			require.NoError(t, err)
			assert.False(t, stats.Aborted)
			require.NoError(t, engine.RunExclusive(func() error { return nil }),
				"callback must run after syncMu is released")
			calls.Add(1)
			close(callbackDone)
		},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.False(t, stats.Aborted)
	requireReceiveWithin(t, callbackDone, time.Second)
	engine.SyncAll(t.Context(), nil)
	assert.Equal(t, int32(1), calls.Load())
}

func TestStartupReconciledCallbackReportsIncompleteDiscoveryOnce(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	provider := failingDBBackedProvider{
		Def: parser.AgentDef{
			Type: parser.AgentCowork, DisplayName: "Cowork", FileBased: true,
		},
		err: errors.New("source listing unavailable"), failOnCall: 1,
	}
	type callbackResult struct {
		stats SyncStats
		err   error
	}
	reconciled := make(chan callbackResult, 1)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: &provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
		OnStartupReconciled: func(stats SyncStats, err error) {
			reconciled <- callbackResult{stats: stats, err: err}
		},
	})
	t.Cleanup(engine.Close)

	failed := engine.SyncAll(t.Context(), nil)
	assert.Positive(t, failed.Failed)
	assert.False(t, failed.ProcessingComplete())
	var first callbackResult
	select {
	case first = <-reconciled:
	default:
		require.FailNow(t, "failed startup attempt did not report reconciliation")
	}
	require.Error(t, first.err)
	assert.False(t, first.stats.AuthoritativeDiscoveryComplete())

	succeeded := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, succeeded.Failed)
	select {
	case duplicate := <-reconciled:
		require.Fail(t, "startup attempt callback ran more than once", "%+v", duplicate)
	default:
	}
}

func TestStartupSyncFallbackUsesSuccessSignalNotMaintenanceRelease(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	provider := failingDBBackedProvider{
		Def: parser.AgentDef{
			Type: parser.AgentCowork, DisplayName: "Cowork", FileBased: true,
		},
		err: errors.New("source listing unavailable"), failOnCall: 1,
	}
	reconciled := make(chan struct{}, 1)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:               map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:                 "local",
		DeferStartupMaintenance: true,
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: &provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
		OnStartupReconciled: func(SyncStats, error) {
			reconciled <- struct{}{}
		},
	})
	t.Cleanup(engine.Close)

	failed, err := engine.SyncThenRun(
		t.Context(), false, nil, func(bool) error { return nil },
	)
	require.NoError(t, err)
	assert.False(t, failed.AuthoritativeDiscoveryComplete())

	_, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	assert.True(t, ran,
		"maintenance release from an incomplete foreground attempt must not skip fallback")
	select {
	case <-reconciled:
	default:
		require.FailNow(t, "successful fallback did not reconcile startup")
	}
}

func TestSyncThenRunSuppressesWorkWhenProcessingIsIncomplete(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	cause := errors.New("source listing unavailable")
	provider := &failingDBBackedProvider{
		err: cause, failOnCall: 1,
	}
	provider.ProviderBase = parser.ProviderBase{
		Def: parser.AgentDef{Type: parser.AgentCowork, FileBased: true},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	workCalled := false
	stats, err := engine.SyncThenRun(
		t.Context(), false, nil, func(bool) error {
			workCalled = true
			return nil
		},
	)

	require.NoError(t, err)
	assert.False(t, stats.ProcessingComplete())
	assert.Positive(t, stats.providerFailures)
	assert.False(t, workCalled,
		"incomplete sync results must not run downstream acknowledgement work")
}

func TestStartupReconciledCallbackOwnersRetainFailureForLaterSuccess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		fail    func(context.Context, *Engine)
		succeed func(context.Context, *Engine)
	}{
		{
			name: "foreground SyncThenRun",
			fail: func(ctx context.Context, engine *Engine) {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				_, err := engine.SyncThenRun(cancelled, false, nil,
					func(bool) error { return nil })
				require.ErrorIs(t, err, context.Canceled)
			},
			succeed: func(ctx context.Context, engine *Engine) {
				_, err := engine.SyncThenRun(ctx, false, nil,
					func(bool) error { return nil })
				require.NoError(t, err)
			},
		},
		{
			name: "startup fallback",
			fail: func(ctx context.Context, engine *Engine) {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				_, ran, err := engine.RunStartupSyncFallback(cancelled, nil)
				assert.True(t, ran)
				require.ErrorIs(t, err, context.Canceled)
			},
			succeed: func(ctx context.Context, engine *Engine) {
				_, err := engine.SyncThenRun(ctx, false, nil,
					func(bool) error { return nil })
				require.NoError(t, err)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			reconciled := make(chan struct{}, 1)
			engine := NewEngine(t.Context(), database, EngineConfig{
				Machine:                 "local",
				DeferStartupMaintenance: true,
				OnStartupReconciled: func(SyncStats, error) {
					reconciled <- struct{}{}
				},
			})
			t.Cleanup(engine.Close)

			tt.fail(t.Context(), engine)
			select {
			case <-reconciled:
				require.Fail(t, "failed owner opened startup gate")
			default:
			}
			tt.succeed(t.Context(), engine)
			select {
			case <-reconciled:
			default:
				require.FailNow(t, "successful owner did not report startup reconciliation")
			}
		})
	}
}

func TestStartupReconciledCallbackReportsAbortedResyncAttempt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		database := openTestDB(t)
		missingPath := filepath.Join(t.TempDir(), "missing.jsonl")
		dbtest.SeedSession(t, database, "existing", "proj", func(s *db.Session) {
			s.FilePath = &missingPath
		})
		reconciled := make(chan error, 1)
		engine := NewEngine(t.Context(), database, EngineConfig{
			OnStartupReconciled: func(stats SyncStats, err error) {
				assert.True(t, stats.Aborted)
				reconciled <- err
			},
		})
		t.Cleanup(engine.Close)

		resync := engine.ResyncAll(t.Context(), nil)
		assert.True(t, resync.Aborted)
		synctest.Wait()
		select {
		case err := <-reconciled:
			require.Error(t, err)
		default:
			require.FailNow(t, "aborted resync did not report startup reconciliation")
		}
		fallback := engine.SyncAll(t.Context(), nil)
		assert.False(t, fallback.Aborted)
	})
}

func TestStartupSyncFallbackSkipsAfterForegroundSyncCompletes(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)

	_, err := engine.SyncThenRun(
		t.Context(), false, nil, func(bool) error { return nil },
	)
	require.NoError(t, err)
	startedAt := engine.LastSyncStartedAt(t.Context())
	require.False(t, startedAt.IsZero())

	_, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	assert.False(t, ran,
		"fallback must not duplicate a completed foreground sync")
	assert.Equal(t, startedAt, engine.LastSyncStartedAt(t.Context()))
}

func TestStartupSyncFallbackRecoversCanceledForegroundSync(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)

	requestCtx, cancelRequest := context.WithCancel(t.Context())
	cancelRequest()
	_, err := engine.SyncThenRun(
		requestCtx, false, nil, func(bool) error { return nil },
	)
	require.ErrorIs(t, err, context.Canceled)

	_, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	assert.True(t, ran,
		"a failed foreground request must leave startup recovery eligible")
}

func TestStartupSyncFallbackReleasesMaintenanceAfterCanceledAttempt(
	t *testing.T,
) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			Machine:                 "local",
			DeferStartupMaintenance: true,
		})
		t.Cleanup(engine.Close)

		maintenanceStarted := make(chan struct{})
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- engine.RunStartupMaintenance(
				t.Context(),
				func() error {
					close(maintenanceStarted)
					return nil
				},
			)
		}()

		fallbackCtx, cancelFallback := context.WithCancel(t.Context())
		cancelFallback()
		_, ran, err := engine.RunStartupSyncFallback(fallbackCtx, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.True(t, ran)

		synctest.Wait()
		select {
		case <-maintenanceStarted:
		default:
			require.FailNow(t, "an attempted fallback must release startup maintenance")
		}
		require.NoError(t, <-maintenanceDone)
	})
}

func TestStartupSyncFallbackRechecksAfterInFlightForegroundSync(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)

	foregroundStarted := make(chan struct{})
	releaseForeground := make(chan struct{})
	foregroundDone := make(chan error, 1)
	go func() {
		_, err := engine.SyncThenRun(
			t.Context(), false, nil,
			func(bool) error {
				close(foregroundStarted)
				<-releaseForeground
				return nil
			},
		)
		foregroundDone <- err
	}()
	select {
	case <-foregroundStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "foreground sync did not start")
	}

	type fallbackResult struct {
		ran bool
		err error
	}
	fallbackDone := make(chan fallbackResult, 1)
	fallbackFinished := make(chan struct{})
	go func() {
		_, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
		fallbackDone <- fallbackResult{ran: ran, err: err}
		close(fallbackFinished)
	}()
	// Never can leave a poll running after it returns; keep the result for the assertion below.
	assert.Never(t, func() bool {
		select {
		case <-fallbackFinished:
			return true
		default:
			return false
		}
	}, 100*time.Millisecond, 10*time.Millisecond,
		"fallback must wait for the in-flight foreground sync")

	close(releaseForeground)
	require.NoError(t, <-foregroundDone)
	select {
	case result := <-fallbackDone:
		require.NoError(t, result.err)
		assert.False(t, result.ran,
			"fallback must recheck completion after acquiring the sync lock")
	case <-time.After(time.Second):
		require.FailNow(t, "fallback did not finish")
	}
}

// fakeFileInfo implements os.FileInfo for test use.
type fakeFileInfo struct {
	size  int64
	mtime int64 // UnixNano
}

func (f fakeFileInfo) Name() string      { return "test" }
func (f fakeFileInfo) Size() int64       { return f.size }
func (f fakeFileInfo) Mode() os.FileMode { return 0 }
func (f fakeFileInfo) ModTime() time.Time {
	return time.Unix(0, f.mtime)
}
func (f fakeFileInfo) IsDir() bool { return false }
func (f fakeFileInfo) Sys() any    { return nil }

func TestKiroReconciliationRootPreferenceUsesConfiguredOrder(t *testing.T) {
	t.Parallel()
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	firstPath := filepath.Join(first, "sess.jsonl")
	secondPath := filepath.Join(second, "sess.jsonl")

	assert.Equal(t, int64(2), configuredRootPreference(
		firstPath, []string{first, second},
	))
	assert.Equal(t, int64(1), configuredRootPreference(
		secondPath, []string{first, second},
	))
	assert.Equal(t, int64(1), configuredRootPreference(
		firstPath, []string{second, first},
	))
	assert.Equal(t, int64(2), configuredRootPreference(
		secondPath, []string{second, first},
	))
}

func TestKiroReconciliationRootPreferenceUsesSourceAttribution(t *testing.T) {
	t.Parallel()
	ancestor := filepath.Join(t.TempDir(), "ancestor")
	descendant := filepath.Join(ancestor, "descendant")
	path := filepath.Join(descendant, "session.jsonl")
	source := parser.SourceRef{ConfiguredRoot: descendant}

	assert.Equal(t, int64(1), configuredRootPreferenceForSource(
		source, path, []string{ancestor, descendant},
	), "the provider root must outrank an overlapping ancestor")
	assert.Equal(t, int64(2), configuredRootPreferenceForSource(
		parser.SourceRef{}, path, []string{ancestor, descendant},
	), "unknown attribution must retain the path fallback")
}

func TestFilterEmptyMessages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		msgs []db.Message
		want []db.Message
	}{
		{
			name: "removes empty-content user message after pairing",
			msgs: []db.Message{
				{
					Role:    "assistant",
					Content: "Let me read the file.",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Read"},
					},
				},
				{
					Role:    "user",
					Content: "",
					ToolResults: []db.ToolResult{
						{ToolUseID: "t1", ContentLength: 500},
					},
				},
			},
			want: []db.Message{
				{
					Role:    "assistant",
					Content: "Let me read the file.",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Read", ResultContentLength: 500},
					},
				},
			},
		},
		{
			name: "keeps user message with real content",
			msgs: []db.Message{
				{
					Role:    "assistant",
					Content: "Here is the result.",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Bash"},
					},
				},
				{
					Role:    "user",
					Content: "",
					ToolResults: []db.ToolResult{
						{ToolUseID: "t1", ContentLength: 100},
					},
				},
				{
					Role:    "user",
					Content: "Thanks, now do something else.",
				},
			},
			want: []db.Message{
				{
					Role:    "assistant",
					Content: "Here is the result.",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Bash", ResultContentLength: 100},
					},
				},
				{
					Role:    "user",
					Content: "Thanks, now do something else.",
				},
			},
		},
		{
			name: "whitespace-only content treated as empty",
			msgs: []db.Message{
				{
					Role:    "assistant",
					Content: "Reading...",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Read"},
					},
				},
				{
					Role:    "user",
					Content: "   \n\t  ",
					ToolResults: []db.ToolResult{
						{ToolUseID: "t1", ContentLength: 300},
					},
				},
			},
			want: []db.Message{
				{
					Role:    "assistant",
					Content: "Reading...",
					ToolCalls: []db.ToolCall{
						{ToolUseID: "t1", ToolName: "Read", ResultContentLength: 300},
					},
				},
			},
		},
		{
			name: "preserves empty assistant message",
			msgs: []db.Message{
				{
					Role:    "assistant",
					Content: "",
				},
			},
			want: []db.Message{
				{
					Role:    "assistant",
					Content: "",
				},
			},
		},
		{
			name: "only removes user messages with tool results",
			msgs: []db.Message{
				{
					Role:    "assistant",
					Content: "",
				},
				{
					Role:    "user",
					Content: "",
				},
			},
			want: []db.Message{
				{
					Role:    "assistant",
					Content: "",
				},
				{
					Role:    "user",
					Content: "",
				},
			},
		},
		{
			name: "no messages returns empty",
			msgs: nil,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := pairAndFilter(tt.msgs, nil)
			diff := cmp.Diff(tt.want, got, cmpopts.IgnoreUnexported(db.ToolCall{}), cmp.AllowUnexported(db.Message{}))
			assert.Empty(t, diff, "pairAndFilter() mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestPostFilterCounts(t *testing.T) {
	t.Parallel()
	type counts struct {
		Total int
		User  int
	}
	tests := []struct {
		name string
		msgs []db.Message
		want counts
	}{
		{
			name: "mixed roles",
			msgs: []db.Message{
				{Role: "user", Content: "hello"},
				{Role: "assistant", Content: "hi"},
				{Role: "user", Content: "thanks"},
			},
			want: counts{Total: 3, User: 2},
		},
		{
			name: "no user messages",
			msgs: []db.Message{
				{Role: "assistant", Content: "hi"},
			},
			want: counts{Total: 1, User: 0},
		},
		{
			name: "empty slice",
			msgs: nil,
			want: counts{Total: 0, User: 0},
		},
		{
			name: "all user messages",
			msgs: []db.Message{
				{Role: "user", Content: "a"},
				{Role: "user", Content: "b"},
			},
			want: counts{Total: 2, User: 2},
		},
		{
			name: "system messages excluded from user count",
			msgs: []db.Message{
				{Role: "user", Content: "hello", IsSystem: false},
				{Role: "user", Content: "system notice", IsSystem: true},
				{Role: "assistant", Content: "hi"},
				{Role: "user", Content: "[Turn finished: endTurn]", IsSystem: true},
			},
			want: counts{Total: 4, User: 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			total, user := postFilterCounts(tt.msgs)
			got := counts{Total: total, User: user}
			diff := cmp.Diff(tt.want, got)
			assert.Empty(t, diff, "postFilterCounts() mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestPairToolResults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		msgs []db.Message
		want []db.Message
	}{
		{
			name: "basic pairing across messages",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read"},
					{ToolUseID: "t2", ToolName: "Grep"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 100},
					{ToolUseID: "t2", ContentLength: 200},
				}},
			},
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read", ResultContentLength: 100},
					{ToolUseID: "t2", ToolName: "Grep", ResultContentLength: 200},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 100},
					{ToolUseID: "t2", ContentLength: 200},
				}},
			},
		},
		{
			name: "unmatched tool_result ignored",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 50},
					{ToolUseID: "t_unknown", ContentLength: 999},
				}},
			},
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read", ResultContentLength: 50},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 50},
					{ToolUseID: "t_unknown", ContentLength: 999},
				}},
			},
		},
		{
			name: "unmatched tool_call keeps zero",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read"},
					{ToolUseID: "t2", ToolName: "Bash"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 42},
				}},
			},
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read", ResultContentLength: 42},
					{ToolUseID: "t2", ToolName: "Bash", ResultContentLength: 0},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 42},
				}},
			},
		},
		{
			name: "empty messages",
			msgs: nil,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pairToolResults(tt.msgs, nil)
			diff := cmp.Diff(tt.want, tt.msgs, cmpopts.IgnoreUnexported(db.ToolCall{}), cmp.AllowUnexported(db.Message{}))
			assert.Empty(t, diff, "pairToolResults() mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestPairToolResultsContent(t *testing.T) {
	t.Parallel()
	ampToolResultText := "line 1\nline \"2\" output"
	ampToolResultRaw := "\"line 1\\nline \\\"2\\\" output\""

	tests := []struct {
		name    string
		msgs    []db.Message
		blocked map[string]bool
		want    []db.Message
	}{
		{
			name: "content stored for non-blocked category",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Bash", Category: "Bash"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 42, ContentRaw: `"output text"`},
				}},
			},
			blocked: map[string]bool{"Read": true, "Glob": true},
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{
						ToolUseID: "t1", ToolName: "Bash", Category: "Bash",
						// A stored result is measured; the parser's 42 is
						// kept only when the text is withheld.
						ResultContentLength: len("output text"),
						ResultContent:       "output text",
					},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 42, ContentRaw: `"output text"`},
				}},
			},
		},
		{
			name: "content blocked for Read category",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read", Category: "Read"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 5000, ContentRaw: `"file data"`},
				}},
			},
			blocked: map[string]bool{"Read": true, "Glob": true},
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{
						ToolUseID: "t1", ToolName: "Read", Category: "Read",
						ResultContentLength: 5000, ResultContent: "",
					},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 5000, ContentRaw: `"file data"`},
				}},
			},
		},
		{
			name: "nil blocked map stores all content",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Read", Category: "Read"},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 100, ContentRaw: `"file content"`},
				}},
			},
			blocked: nil,
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{
						ToolUseID: "t1", ToolName: "Read", Category: "Read",
						ResultContentLength: len("file content"),
						ResultContent:       "file content",
					},
				}},
				{ToolResults: []db.ToolResult{
					{ToolUseID: "t1", ContentLength: 100, ContentRaw: `"file content"`},
				}},
			},
		},
		{
			// Mirrors ContentRaw produced by parser.extractAmpToolResults
			// (JSON-marshaled plain-text output).
			name: "amp: marshaled tool result text decodes into ResultContent",
			msgs: []db.Message{
				{ToolCalls: []db.ToolCall{
					{ToolUseID: "t1", ToolName: "Bash", Category: "Bash"},
				}},
				{ToolResults: []db.ToolResult{
					{
						ToolUseID:     "t1",
						ContentLength: len(ampToolResultText),
						ContentRaw:    ampToolResultRaw,
					},
				}},
			},
			blocked: nil,
			want: []db.Message{
				{ToolCalls: []db.ToolCall{
					{
						ToolUseID: "t1", ToolName: "Bash", Category: "Bash",
						ResultContentLength: len(ampToolResultText),
						ResultContent:       ampToolResultText,
					},
				}},
				{ToolResults: []db.ToolResult{
					{
						ToolUseID:     "t1",
						ContentLength: len(ampToolResultText),
						ContentRaw:    ampToolResultRaw,
					},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pairToolResults(tt.msgs, tt.blocked)
			diff := cmp.Diff(tt.want, tt.msgs, cmpopts.IgnoreUnexported(db.ToolCall{}), cmp.AllowUnexported(db.Message{}))
			assert.Empty(t, diff, "pairToolResults() mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestPairToolResultEventSummaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		msgs    []db.Message
		blocked map[string]bool
		want    []db.Message
	}{
		{
			name: "single event becomes summary",
			msgs: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_wait",
					ToolName:  "wait",
					Category:  "Other",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:     "call_wait",
						AgentID:       "agent-1",
						Source:        "wait_output",
						Status:        "completed",
						Content:       "Finished successfully",
						ContentLength: len("Finished successfully"),
					}},
				}},
			}},
			want: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "call_wait",
					ToolName:            "wait",
					Category:            "Other",
					ResultContentLength: len("Finished successfully"),
					ResultContent:       "Finished successfully",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:     "call_wait",
						AgentID:       "agent-1",
						Source:        "wait_output",
						Status:        "completed",
						Content:       "Finished successfully",
						ContentLength: len("Finished successfully"),
					}},
				}},
			}},
		},
		{
			name: "multi-agent latest summary keeps one line per agent",
			msgs: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_wait",
					ToolName:  "wait",
					Category:  "Other",
					ResultEvents: []db.ToolResultEvent{
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-a",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "First finished",
							ContentLength: len("First finished"),
						},
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-b",
							Source:        "subagent_notification",
							Status:        "completed",
							Content:       "Second finished",
							ContentLength: len("Second finished"),
						},
					},
				}},
			}},
			want: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "call_wait",
					ToolName:            "wait",
					Category:            "Other",
					ResultContentLength: len("agent-a:\nFirst finished\n\nagent-b:\nSecond finished"),
					ResultContent:       "agent-a:\nFirst finished\n\nagent-b:\nSecond finished",
					ResultEvents: []db.ToolResultEvent{
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-a",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "First finished",
							ContentLength: len("First finished"),
						},
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-b",
							Source:        "subagent_notification",
							Status:        "completed",
							Content:       "Second finished",
							ContentLength: len("Second finished"),
						},
					},
				}},
			}},
		},
		{
			name: "blocked category keeps length but drops summary content",
			msgs: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_read",
					ToolName:  "Read",
					Category:  "Read",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:     "call_read",
						Source:        "wait_output",
						Status:        "completed",
						Content:       "secret file body",
						ContentLength: len("secret file body"),
					}},
				}},
			}},
			blocked: map[string]bool{"Read": true},
			want: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "call_read",
					ToolName:            "Read",
					Category:            "Read",
					ResultContentLength: len("secret file body"),
					ResultContent:       "",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:     "call_read",
						Source:        "wait_output",
						Status:        "completed",
						Content:       "",
						ContentLength: len("secret file body"),
					}},
				}},
			}},
		},
		{
			name: "mixed anonymous and multi-agent content keeps both",
			msgs: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_wait",
					ToolName:  "wait",
					Category:  "Other",
					ResultEvents: []db.ToolResultEvent{
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-a",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "First finished",
							ContentLength: len("First finished"),
						},
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-b",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "Second finished",
							ContentLength: len("Second finished"),
						},
						{
							ToolUseID:     "call_wait",
							Source:        "subagent_notification",
							Status:        "completed",
							Content:       "Detached note",
							ContentLength: len("Detached note"),
						},
					},
				}},
			}},
			want: []db.Message{{
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "call_wait",
					ToolName:            "wait",
					Category:            "Other",
					ResultContentLength: len("agent-a:\nFirst finished\n\nagent-b:\nSecond finished\n\nDetached note"),
					ResultContent:       "agent-a:\nFirst finished\n\nagent-b:\nSecond finished\n\nDetached note",
					ResultEvents: []db.ToolResultEvent{
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-a",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "First finished",
							ContentLength: len("First finished"),
						},
						{
							ToolUseID:     "call_wait",
							AgentID:       "agent-b",
							Source:        "wait_output",
							Status:        "completed",
							Content:       "Second finished",
							ContentLength: len("Second finished"),
						},
						{
							ToolUseID:     "call_wait",
							Source:        "subagent_notification",
							Status:        "completed",
							Content:       "Detached note",
							ContentLength: len("Detached note"),
						},
					},
				}},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pairToolResultEventSummaries(tt.msgs, tt.blocked)
			diff := cmp.Diff(tt.want, tt.msgs, cmpopts.IgnoreUnexported(db.ToolCall{}), cmp.AllowUnexported(db.Message{}))
			require.Empty(t, diff, "pairToolResultEventSummaries() mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestApplyRemoteRewrites(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		prefix       string
		rewriter     func(string) string
		sess         db.Session
		msgs         []db.Message
		wantSessID   string
		wantParent   *string
		wantFilePath *string
		wantMsgSess  string // expected SessionID on messages
		wantSubs     []string
		wantEvSubs   []string
	}{
		{
			name:   "no prefix is no-op",
			prefix: "",
			sess: db.Session{
				ID: "abc",
			},
			msgs: []db.Message{
				{SessionID: "abc"},
			},
			wantSessID:  "abc",
			wantMsgSess: "abc",
		},
		{
			name:   "all fields prefixed",
			prefix: "host~",
			sess: db.Session{
				ID:              "abc",
				ParentSessionID: strPtr("parent-1"),
				FilePath:        strPtr("/tmp/file"),
			},
			msgs: []db.Message{
				{
					SessionID: "abc",
					ToolCalls: []db.ToolCall{
						{
							SessionID:         "abc",
							SubagentSessionID: "sub-1",
							ResultEvents: []db.ToolResultEvent{
								{SubagentSessionID: "ev-1"},
								{SubagentSessionID: ""},
							},
						},
						{SessionID: "abc"},
					},
				},
			},
			wantSessID:   "host~abc",
			wantParent:   strPtr("host~parent-1"),
			wantFilePath: strPtr("/tmp/file"),
			wantMsgSess:  "host~abc",
			wantSubs:     []string{"host~sub-1", ""},
			wantEvSubs:   []string{"host~ev-1", ""},
		},
		{
			name:   "path rewriter applied",
			prefix: "box~",
			rewriter: func(p string) string {
				return "box:" + p
			},
			sess: db.Session{
				ID:       "x",
				FilePath: strPtr("/remote/path"),
			},
			msgs:         nil,
			wantSessID:   "box~x",
			wantFilePath: strPtr("box:/remote/path"),
		},
		{
			name:   "nil parent stays nil",
			prefix: "h~",
			sess: db.Session{
				ID: "z",
			},
			wantSessID: "h~z",
			wantParent: nil,
		},
		{
			name:   "empty parent stays empty",
			prefix: "h~",
			sess: db.Session{
				ID:              "z",
				ParentSessionID: strPtr(""),
			},
			wantSessID: "h~z",
			wantParent: strPtr(""),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := &Engine{
				idPrefix:     tt.prefix,
				pathRewriter: tt.rewriter,
			}
			e.applyRemoteRewrites(&tt.sess, tt.msgs)

			assert.Equal(t, tt.wantSessID, tt.sess.ID)
			diff := cmp.Diff(tt.wantParent, tt.sess.ParentSessionID)
			assert.Empty(t, diff, "ParentSessionID %s", diff)
			if tt.wantFilePath != nil {
				diff := cmp.Diff(tt.wantFilePath, tt.sess.FilePath)
				assert.Empty(t, diff, "FilePath %s", diff)
			}
			for _, m := range tt.msgs {
				assert.Equal(t, tt.wantMsgSess, m.SessionID)
			}
			var gotSubs, gotEvSubs []string
			for _, m := range tt.msgs {
				for _, tc := range m.ToolCalls {
					gotSubs = append(
						gotSubs, tc.SubagentSessionID,
					)
					for _, ev := range tc.ResultEvents {
						gotEvSubs = append(
							gotEvSubs,
							ev.SubagentSessionID,
						)
					}
				}
			}
			diff = cmp.Diff(tt.wantSubs, gotSubs)
			assert.Empty(t, diff, "SubagentSessionIDs %s", diff)
			diff = cmp.Diff(tt.wantEvSubs, gotEvSubs)
			assert.Empty(t, diff, "ResultEvent SubagentSessionIDs %s", diff)
		})
	}
}

func TestToDBUsageEventsStampsFinalSessionID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		sessionID string
		events    []parser.ParsedUsageEvent
		wantIDs   []string
	}{
		{
			name:      "empty event session id gets final id",
			sessionID: "antigravity:abc",
			events: []parser.ParsedUsageEvent{
				{Source: "generation", Model: "gemini"},
			},
			wantIDs: []string{"antigravity:abc"},
		},
		{
			name:      "parser-stamped id matching final id is kept",
			sessionID: "antigravity:abc",
			events: []parser.ParsedUsageEvent{
				{
					SessionID: "antigravity:abc",
					Source:    "generation",
					Model:     "gemini",
				},
			},
			wantIDs: []string{"antigravity:abc"},
		},
		{
			name:      "remote prefix overrides parser-stamped id",
			sessionID: "host~antigravity:abc",
			events: []parser.ParsedUsageEvent{
				{
					SessionID: "antigravity:abc",
					Source:    "generation",
					Model:     "gemini",
				},
				{
					SessionID: "antigravity:abc",
					Source:    "generation",
					Model:     "claude",
				},
			},
			wantIDs: []string{
				"host~antigravity:abc",
				"host~antigravity:abc",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, _ := toDBUsageEvents(tt.sessionID, tt.events)
			require.Len(t, got, len(tt.wantIDs))
			for i, ev := range got {
				assert.Equal(t, tt.wantIDs[i], ev.SessionID)
			}
		})
	}
}

func TestToDBUsageEventsPreservesSessionSummaryTokenUpperBounds(t *testing.T) {
	t.Parallel()
	rawInput := maxPlausibleTokens + 250_000
	rawOutput := maxPlausibleTokens + 500_000
	got, _ := toDBUsageEvents("hermes:summary", []parser.ParsedUsageEvent{
		{
			Source:                   "session",
			Model:                    "gpt-5.4",
			InputTokens:              rawInput,
			OutputTokens:             rawOutput,
			CacheCreationInputTokens: rawInput + 1,
			CacheReadInputTokens:     rawInput + 2,
			ReasoningTokens:          rawOutput + 3,
		},
		{
			Source:                   "session",
			Model:                    "gpt-5.4",
			InputTokens:              -1,
			OutputTokens:             -2,
			CacheCreationInputTokens: -3,
			CacheReadInputTokens:     -4,
			ReasoningTokens:          -5,
		},
	})

	require.Len(t, got, 2)
	assert.Equal(t, rawInput, got[0].InputTokens)
	assert.Equal(t, rawOutput, got[0].OutputTokens)
	assert.Equal(t, rawInput+1, got[0].CacheCreationInputTokens)
	assert.Equal(t, rawInput+2, got[0].CacheReadInputTokens)
	assert.Equal(t, rawOutput+3, got[0].ReasoningTokens)
	assert.Equal(t, 0, got[1].InputTokens)
	assert.Equal(t, 0, got[1].OutputTokens)
	assert.Equal(t, 0, got[1].CacheCreationInputTokens)
	assert.Equal(t, 0, got[1].CacheReadInputTokens)
	assert.Equal(t, 0, got[1].ReasoningTokens)
}

func TestWriteBatchRemoteIDPrefixUsageEvents(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := &Engine{db: database, idPrefix: "host~"}

	ts := time.Unix(1700000000, 0).UTC()
	pw := pendingWrite{
		sess: parser.ParsedSession{
			ID:           "antigravity:abc",
			Project:      "proj",
			Machine:      "host",
			Agent:        parser.AgentAntigravity,
			StartedAt:    ts,
			EndedAt:      ts,
			MessageCount: 1,
		},
		msgs: []parser.ParsedMessage{{
			Role:      parser.RoleUser,
			Content:   "hello",
			Timestamp: ts,
		}},
		usageEvents: []parser.ParsedUsageEvent{{
			// Parsers stamp the unprefixed session ID; the
			// write path must replace it with the final
			// remote-prefixed ID.
			SessionID:    "antigravity:abc",
			Source:       "generation",
			Model:        "gemini",
			InputTokens:  100,
			OutputTokens: 50,
			OccurredAt:   ts.Format(time.RFC3339Nano),
		}},
	}

	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{pw}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed, "no session writes may fail")
	require.Equal(t, 1, written)

	events, err := database.GetUsageEvents(
		t.Context(), "host~antigravity:abc",
	)
	require.NoError(t, err, "GetUsageEvents")
	require.Len(t, events, 1)
	assert.Equal(t, "host~antigravity:abc", events[0].SessionID)
	assert.Equal(t, "gemini", events[0].Model)
	assert.Equal(t, 100, events[0].InputTokens)
	assert.Equal(t, 50, events[0].OutputTokens)
}

func TestDisabledSignalRecomputationSkipsEveryFullWritePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		write func(*Engine, pendingWrite) error
	}{
		{
			name: "ordinary",
			write: func(e *Engine, pw pendingWrite) error {
				written, _, failed, _ := e.writeBatch(
					[]pendingWrite{pw}, syncWriteDefault, true,
				)
				if written != 1 || failed != 0 {
					return fmt.Errorf("written=%d failed=%d", written, failed)
				}
				return nil
			},
		},
		{
			name: "bulk",
			write: func(e *Engine, pw pendingWrite) error {
				written, _, failed, _ := e.writeBatch(
					[]pendingWrite{pw}, syncWriteBulk, true,
				)
				if written != 1 || failed != 0 {
					return fmt.Errorf("written=%d failed=%d", written, failed)
				}
				return nil
			},
		},
		{name: "single session", write: (*Engine).writeSessionFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				Machine: "capture", DisableSignalRecomputation: true,
			})
			t.Cleanup(engine.Close)
			id := "no-signals-" + strings.ReplaceAll(tc.name, " ", "-")
			pw := pendingWrite{
				sess: parser.ParsedSession{
					ID: id, Project: "capture", Machine: "capture",
					Agent: parser.AgentClaude, StartedAt: time.Now(),
					MessageCount: 1,
				},
				msgs: []parser.ParsedMessage{{
					Role: parser.RoleUser, Content: "bounded capture content",
				}},
			}

			require.NoError(t, tc.write(engine, pw))

			session, err := database.GetSession(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Zero(t, session.QualitySignalVersion)
			assert.Empty(t, session.SecretsRulesVersion)
			messages, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Len(t, messages, 1)
		})
	}
}

func TestWriteBatchBulkDemotesFailedDeclaredMember(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		idPrefix string
	}{
		{name: "local"},
		{name: "remote prefixed", idPrefix: "m2_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			storedID := tc.idPrefix + "omnigent:failed"
			controlID := tc.idPrefix + "semantic:control"
			// Seed the session at the current data version, then fail its
			// update: the demotion must mark the stored row stale, not
			// leave it current.
			for id, agent := range map[string]parser.AgentType{
				storedID:  parser.AgentOmnigent,
				controlID: semanticTestAgent,
			} {
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: id, Agent: string(agent),
					Project: "project-a", Machine: "local",
				}))
				require.NoError(t, database.SetSessionDataVersion(t.Context(),
					id, db.CurrentDataVersion(),
				))
			}
			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			defer raw.Close()
			_, err = raw.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_declared_member_bulk_session
				BEFORE INSERT ON sessions
				WHEN NEW.id IN ('%s', '%s')
				BEGIN
					SELECT RAISE(FAIL, 'injected bulk failure');
				END`, storedID, controlID))
			require.NoError(t, err)

			e := &Engine{db: database, idPrefix: tc.idPrefix}
			container := filepath.Join(t.TempDir(), "chat.db")
			makeWrite := func(
				agent parser.AgentType, id string,
			) pendingWrite {
				return pendingWrite{
					sess: parser.ParsedSession{
						ID:        id,
						Project:   "project-a",
						Machine:   "local",
						Agent:     agent,
						StartedAt: time.Unix(1_700_000_000, 0),
						File: parser.FileInfo{
							Path: parser.VirtualSourcePath(container, id),
						},
					},
				}
			}
			// Only the omnigent members carry the demote-on-failed-write
			// policy; the non-omnigent control keeps its stored freshness.
			outcome := e.writeBatchBulkWithOutcome([]pendingWrite{
				makeWrite(parser.AgentOmnigent, "omnigent:ok"),
				makeWrite(parser.AgentOmnigent, "omnigent:failed"),
				makeWrite(semanticTestAgent, "semantic:control"),
			}, true)
			assert.Equal(t, 1, outcome.writtenSessions)
			assert.Equal(t, 2, outcome.failedSessions)
			assert.Less(t, database.GetSessionDataVersion(t.Context(), storedID),
				db.CurrentDataVersion(),
				"a failed member write must demote stored freshness so the "+
					"next container parse rewrites it")
			assert.Equal(t, db.CurrentDataVersion(),
				database.GetSessionDataVersion(t.Context(), controlID),
				"a failed member write without the declared policy must "+
					"keep its stored freshness")
		})
	}
}

func TestProjectIdentityWriteBatchKeepsLocalGitCheckout(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = git@github.com:Org/Repo.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "HEAD"),
		[]byte("ref: refs/heads/feature/export\n"), 0o644,
	))
	cwd := root

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	observed, ok := e.projectIdentityObservation(db.Session{ID: "identity-local", Project: "repo", Machine: "laptop", Agent: "gemini", Cwd: cwd})
	require.True(t, ok)
	expectedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	assert.Equal(t, "origin", observed.GitRemoteName)
	assert.Equal(t, "git@github.com:Org/Repo.git", observed.GitRemote)
	assert.Equal(t, export.WorktreeMain, observed.WorktreeRelationship)
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: parser.ParsedSession{
			ID:        "identity-local",
			Project:   "repo",
			Machine:   "laptop",
			Agent:     parser.AgentClaude,
			Cwd:       cwd,
			StartCwd:  cwd,
			StartedAt: time.Now(),
		},
	}}, syncWriteDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"repo"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, expectedRoot, observations[0].RootPath)
	assert.Equal(t, expectedRoot, observations[0].RepositoryPath)
	assert.Equal(t, expectedRoot, observations[0].WorktreeRootPath)
	assert.Equal(t, export.CheckoutBranch, observations[0].CheckoutState)
	assert.Equal(t, "feature/export", observations[0].GitBranch)

	linked := filepath.Join(t.TempDir(), "feature")
	linkedGit := filepath.Join(root, ".git", "worktrees", "feature")
	require.NoError(t, os.MkdirAll(linkedGit, 0o755))
	require.NoError(t, os.MkdirAll(linked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+linkedGit+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linkedGit, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linkedGit, "HEAD"), []byte("ref: refs/heads/feature/linked\n"), 0o644))
	linkedObs, ok := e.projectIdentityObservation(db.Session{ID: "linked", Project: "repo", Machine: "laptop", Agent: "gemini", Cwd: linked})
	require.True(t, ok)
	expectedLinked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	assert.Equal(t, export.WorktreeLinked, linkedObs.WorktreeRelationship)
	assert.Equal(t, "git@github.com:Org/Repo.git", linkedObs.GitRemote)
	written, _, failed, _ = e.writeBatch([]pendingWrite{{sess: parser.ParsedSession{
		ID: "linked", Project: "linked-repo", Machine: "laptop", Agent: parser.AgentGemini,
		Cwd: linked, StartCwd: linked, StartedAt: time.Now(),
	}}}, syncWriteDefault, true)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	linkedObservations, err := database.ListProjectIdentityObservations(t.Context(), []string{"linked-repo"})
	require.NoError(t, err)
	require.Len(t, linkedObservations, 1)
	assert.Equal(t, expectedRoot, linkedObservations[0].RepositoryPath)
	assert.Equal(t, expectedLinked, linkedObservations[0].WorktreeRootPath)
	assert.Equal(t, export.CheckoutBranch, linkedObservations[0].CheckoutState)
	assert.Equal(t, "feature/linked", linkedObservations[0].GitBranch)

	localSess, err := database.GetSession(t.Context(), "identity-local")
	require.NoError(t, err)
	require.NotNil(t, localSess)
	assert.Empty(t, localSess.GitBranch)

	linkedSess, err := database.GetSession(t.Context(), "linked")
	require.NoError(t, err)
	require.NotNil(t, linkedSess)
	assert.Equal(t, "feature/linked", linkedSess.GitBranch)
}

func TestProjectIdentityBulkWriteMappingPreservesParserProjectSnapshot(
	t *testing.T,
) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "feature-login")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: parser.ParsedSession{
			ID:        "mapped-bulk-identity",
			Project:   "feature_login",
			Machine:   "laptop",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	}}, syncWriteBulk, true)
	require.Equal(t, 0, failed, "no session writes may fail")
	require.Equal(t, 1, written)

	session, err := database.GetSession(
		t.Context(), "mapped-bulk-identity",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-bulk-identity", snapshots[0].SessionID)
	assert.Equal(t, "feature_login", snapshots[0].Project)
	assert.Equal(t, cwd, snapshots[0].RootPath)
}

func TestProjectIdentityFullSessionWriteMappingPreservesParserProjectSnapshot(
	t *testing.T,
) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "feature-login")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	err = e.writeSessionFull(pendingWrite{
		sess: parser.ParsedSession{
			ID:        "mapped-full-identity",
			Project:   "feature_login",
			Machine:   "laptop",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	})
	require.NoError(t, err, "writeSessionFull")

	session, err := database.GetSession(
		t.Context(), "mapped-full-identity",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-full-identity", snapshots[0].SessionID)
	assert.Equal(t, "feature_login", snapshots[0].Project)
	assert.Equal(t, cwd, snapshots[0].RootPath)
}

func TestProjectIdentityMappedWriteWithEmptyParserProjectOmitsSnapshot(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name string
		mode syncWriteMode
	}{
		{name: "ordinary", mode: syncWriteDefault},
		{name: "bulk", mode: syncWriteBulk},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			cwd := filepath.Join(root, "unclassified")
			_, err := database.CreateWorktreeProjectMapping(
				t.Context(),
				db.WorktreeProjectMapping{
					Machine:    "laptop",
					PathPrefix: root,
					Project:    "canonical-app",
					Enabled:    true,
				},
			)
			require.NoError(t, err, "CreateWorktreeProjectMapping")

			e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
			written, _, failed, _ := e.writeBatch([]pendingWrite{{
				sess: parser.ParsedSession{
					ID:        "mapped-empty-" + tt.name,
					Machine:   "laptop",
					Agent:     parser.AgentCodex,
					Cwd:       cwd,
					StartedAt: time.Now(),
				},
			}}, tt.mode, true)
			require.Equal(t, 0, failed, "no session writes may fail")
			require.Equal(t, 1, written)

			session, err := database.GetSession(
				t.Context(), "mapped-empty-"+tt.name,
			)
			require.NoError(t, err, "GetSession")
			require.NotNil(t, session)
			assert.Equal(t, "canonical_app", session.Project)

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{"canonical_app"},
			)
			require.NoError(t, err, "ListProjectIdentityObservations")
			require.Len(t, observations, 1)
			assert.Equal(t, "canonical_app", observations[0].Project)
			assert.Equal(t, cwd, observations[0].RootPath)

			snapshots, err := database.ListSessionProjectIdentitySnapshots(
				t.Context(),
			)
			require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
			assert.Empty(t, snapshots,
				"empty parser project must not become target-labelled evidence")
		})
	}
}

func TestProjectIdentityEmptySourceReparsePreservesExistingSnapshot(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name          string
		writePath     string
		sourceProject string
	}{
		{name: "ordinary", writePath: "ordinary", sourceProject: "feature_login"},
		{name: "full_session", writePath: "full", sourceProject: "feature_login"},
		{name: "bulk", writePath: "bulk", sourceProject: "feature_login"},
		{
			name:          "bulk_source_equals_target",
			writePath:     "bulk",
			sourceProject: "canonical_app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			root := t.TempDir()
			cwd := filepath.Join(root, "feature-login")
			_, err := database.CreateWorktreeProjectMapping(
				t.Context(),
				db.WorktreeProjectMapping{
					Machine:    "laptop",
					PathPrefix: root,
					Project:    "canonical-app",
					Enabled:    true,
				},
			)
			require.NoError(t, err, "CreateWorktreeProjectMapping")

			e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
			write := func(project string) {
				t.Helper()
				pw := pendingWrite{sess: parser.ParsedSession{
					ID:        "mapped-reparse-" + tt.name,
					Project:   project,
					Machine:   "laptop",
					Agent:     parser.AgentCodex,
					Cwd:       cwd,
					StartedAt: time.Now(),
				}}
				switch tt.writePath {
				case "ordinary":
					written, _, failed, _ := e.writeBatch(
						[]pendingWrite{pw}, syncWriteDefault, true,
					)
					require.Equal(t, 0, failed, "ordinary write failures")
					require.Equal(t, 1, written, "ordinary writes")
				case "full":
					require.NoError(t, e.writeSessionFull(pw), "writeSessionFull")
				case "bulk":
					written, _, failed, _ := e.writeBatch(
						[]pendingWrite{pw}, syncWriteBulk, true,
					)
					require.Equal(t, 0, failed, "bulk write failures")
					require.Equal(t, 1, written, "bulk writes")
				default:
					require.Fail(t, "unknown write path", tt.writePath)
				}
			}

			write(tt.sourceProject)
			write("")

			session, err := database.GetSession(
				t.Context(), "mapped-reparse-"+tt.name,
			)
			require.NoError(t, err, "GetSession")
			require.NotNil(t, session)
			assert.Equal(t, "canonical_app", session.Project)

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{"canonical_app"},
			)
			require.NoError(t, err, "ListProjectIdentityObservations")
			require.Len(t, observations, 1)
			assert.Equal(t, "canonical_app", observations[0].Project)
			assert.Equal(t, cwd, observations[0].RootPath)

			snapshots, err := database.ListSessionProjectIdentitySnapshots(
				t.Context(),
			)
			require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
			require.Len(t, snapshots, 1)
			assert.Equal(t, "mapped-reparse-"+tt.name, snapshots[0].SessionID)
			assert.Equal(t, tt.sourceProject, snapshots[0].Project)
			assert.Equal(t, cwd, snapshots[0].RootPath)
		})
	}
}

func TestProjectIdentityExplicitEmptyDeleteReinsertClearsNewFallback(
	t *testing.T,
) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	cwd := filepath.Join(root, "unclassified")
	_, err := database.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	pw := pendingWrite{sess: parser.ParsedSession{
		ID:        "mapped-empty-reinsert",
		Machine:   "laptop",
		Agent:     parser.AgentCodex,
		Cwd:       cwd,
		StartedAt: time.Now(),
	}}
	write := func() {
		t.Helper()
		written, _, failed, _ := e.writeBatch(
			[]pendingWrite{pw}, syncWriteDefault, true,
		)
		require.Equal(t, 0, failed, "ordinary write failures")
		require.Equal(t, 1, written, "ordinary writes")
	}

	write()
	deleted, err := database.DeleteParserExcludedSessions(t.Context(),
		[]string{"mapped-empty-reinsert"},
	)
	require.NoError(t, err, "DeleteParserExcludedSessions")
	require.Equal(t, 1, deleted)
	write()

	session, err := database.GetSession(
		t.Context(), "mapped-empty-reinsert",
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, session)
	assert.Equal(t, "canonical_app", session.Project)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, cwd, observations[0].RootPath)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	assert.Empty(t, snapshots,
		"reinsertion must remove the newly triggered mapped fallback")
}

func TestSessionWithoutIdentityStillUsesOrdinaryUpsert(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	t.Cleanup(e.Close)

	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{{sess: parser.ParsedSession{
			ID: "without-project", Machine: "laptop", Agent: parser.AgentCodex,
			StartedAt: time.Now(),
		}}},
		syncWriteDefault,
		true,
	)
	assert.Equal(t, 0, failed)
	assert.Equal(t, 1, written)

	stored, err := database.GetSession(t.Context(), "without-project")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Project)
}

func TestProjectIdentityObservationWriteDeduplicatesSameEngine(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	ctx := t.Context()
	session := db.Session{
		ID:        "identity-dedup",
		Project:   "dedup",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       root,
		StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}

	require.NoError(t, e.writeProjectIdentityObservation(ctx, session))
	observations, err := database.ListProjectIdentityObservations(ctx, []string{"dedup"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	firstObservedAt := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	observations[0].ObservedAt = firstObservedAt
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx, observations[0]))
	require.NoError(t, e.writeProjectIdentityObservation(ctx, session))
	observations, err = database.ListProjectIdentityObservations(ctx, []string{"dedup"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, firstObservedAt, observations[0].ObservedAt)
}

func TestProjectIdentityObservationKeepsTrailingSpaceInFolderName(t *testing.T) {
	t.Parallel()
	spaced := filepath.Join(t.TempDir(), "repo ")
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Mkdir(spaced, 0o755))
		var err error
		spaced, err = filepath.EvalSymlinks(spaced)
		require.NoError(t, err)
	}
	// Windows normalizes trailing spaces on disk, so exercise source spelling
	// without probing the filesystem there.
	e := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "laptop", DisableFilesystemProjectDiscovery: runtime.GOOS == "windows"})
	t.Cleanup(e.Close)
	obs, ok := e.projectIdentityObservation(db.Session{ID: "spaced", Project: "spaced", Machine: "laptop", Agent: "codex", Cwd: spaced})
	require.True(t, ok)
	assert.Equal(t, spaced, obs.RootPath)
}

func TestProjectIdentityObservationCachesLocalGitDiscovery(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	configPath := filepath.Join(root, ".git", "config")
	require.NoError(t, os.WriteFile(
		configPath,
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/cache.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.writeProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-cache-a",
		Project:   "cache-a",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, e.writeProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-cache-b",
		Project:   "cache-b",
		Machine:   "laptop",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))

	observations, err := database.ListProjectIdentityObservations(ctx, []string{"cache-b"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/cache.git", observations[0].GitRemote)
	assert.Equal(t, "github.com/acme/cache", observations[0].NormalizedRemote)
}

func TestProjectIdentitySnapshotsPreferParsedBranchesForSharedWorkingDirectory(
	t *testing.T,
) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/app.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "HEAD"),
		[]byte("ref: refs/heads/current-checkout\n"), 0o644,
	))
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	now := time.Now()

	written, _, failed, _ := e.writeBatch([]pendingWrite{
		{sess: parser.ParsedSession{
			ID: "branch-a", Project: "app", Machine: "laptop",
			Agent: parser.AgentCodex, Cwd: root, GitBranch: "historical-a",
			StartedAt: now,
		}},
		{sess: parser.ParsedSession{
			ID: "branch-b", Project: "app", Machine: "laptop",
			Agent: parser.AgentCodex, Cwd: root, GitBranch: "historical-b",
			StartedAt: now.Add(time.Second),
		}},
	}, syncWriteDefault, true)
	require.Equal(t, 2, written)
	require.Equal(t, 0, failed)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	assert.Equal(t, "branch-a", snapshots[0].SessionID)
	assert.Equal(t, "historical-a", snapshots[0].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snapshots[0].CheckoutState)
	assert.Equal(t, "branch-b", snapshots[1].SessionID)
	assert.Equal(t, "historical-b", snapshots[1].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snapshots[1].CheckoutState)
}

func TestProjectIdentitySnapshotsDoNotCacheCheckoutHead(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/app.git\n"),
		0o644,
	))
	headPath := filepath.Join(root, ".git", "HEAD")
	require.NoError(t, os.WriteFile(
		headPath, []byte("ref: refs/heads/branch-a\n"), 0o644,
	))
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.writeProjectIdentityObservation(ctx, db.Session{
		ID: "head-a", Project: "app-a", Machine: "laptop",
		Agent: "codex", Cwd: root,
	}))
	require.NoError(t, os.WriteFile(
		headPath, []byte("ref: refs/heads/branch-b\n"), 0o644,
	))
	require.NoError(t, e.writeProjectIdentityObservation(ctx, db.Session{
		ID: "head-b", Project: "app-b", Machine: "laptop",
		Agent: "codex", Cwd: root,
	}))

	observations, err := database.ListProjectIdentityObservations(
		ctx, []string{"app-a", "app-b"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 2)
	branches := map[string]string{}
	for _, observation := range observations {
		branches[observation.Project] = observation.GitBranch
	}
	assert.Equal(t, "branch-a", branches["app-a"])
	assert.Equal(t, "branch-b", branches["app-b"])
}

func TestProjectIdentityBackfillFailureRecovers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, trigger string }{
		{"queue", `CREATE TRIGGER block_backfill BEFORE INSERT ON background_migrations WHEN NEW.state = 'pending' BEGIN SELECT RAISE(FAIL, 'backfill blocked'); END`},
		{"start", `CREATE TRIGGER block_backfill BEFORE UPDATE ON background_migrations WHEN NEW.state = 'running' BEGIN SELECT RAISE(FAIL, 'backfill blocked'); END`},
		{"completion", `CREATE TRIGGER block_backfill BEFORE UPDATE ON background_migrations WHEN NEW.state = 'completed' BEGIN SELECT RAISE(FAIL, 'backfill blocked'); END`},
		{"source", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "sessions.db")
			database := dbtest.OpenTestDBAt(t, path)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "legacy", Project: "project", Machine: "local", Agent: "codex"}))
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			defer raw.Close()
			_, err = raw.ExecContext(t.Context(), `DELETE FROM session_project_identity_snapshots`)
			require.NoError(t, err)
			if tc.trigger != "" {
				_, err = raw.ExecContext(t.Context(), tc.trigger)
				require.NoError(t, err)
			}
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			defer engine.Close()
			if tc.name == "source" {
				engine.sourceSyncErr = errors.New("backfill blocked")
			}
			require.ErrorContains(t, engine.BackfillProjectIdentitySnapshots(t.Context()), "backfill blocked")
			status, err := database.ProjectIdentityBackfillStatus(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "failed", status.State)
			assert.Contains(t, status.LastError, "backfill blocked")
			if tc.trigger != "" {
				_, err = raw.ExecContext(t.Context(), `DROP TRIGGER block_backfill`)
				require.NoError(t, err)
			}
			engine.sourceSyncErr = nil
			require.NoError(t, engine.BackfillProjectIdentitySnapshots(t.Context()))
			status, err = database.ProjectIdentityBackfillStatus(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "completed", status.State)
		})
	}
}

func TestProjectIdentityBackfillPreservesEvidenceAcrossSchemaUpgrade(
	t *testing.T,
) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/kenn-io/agentsview.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".git", "HEAD"),
		[]byte("ref: refs/heads/current-checkout\n"), 0o644,
	))

	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "legacy-evidence", Project: "agentsview", Machine: "laptop",
		Agent: "codex", Cwd: repo, GitBranch: "historical-branch",
		MessageCount: 2,
	}))
	require.NoError(t, database.Close())

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		DROP TABLE session_project_identity_snapshots;
		DROP TABLE background_migrations;
	`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.NoError(t, db.UpgradeExportSchemaInPlace(t.Context(), dbPath,
		&db.SchemaUpgradeRequiredError{
			Table: "session_project_identity_snapshots", Column: "session_id",
		}))

	database, err = archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	require.NoError(t, engine.BackfillProjectIdentitySnapshots(
		t.Context()))

	snapshots, err := database.ListSessionProjectIdentitySnapshots(
		t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	canonicalRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	assert.Equal(t, "legacy-evidence", snapshots[0].SessionID)
	assert.Equal(t, "github.com/kenn-io/agentsview",
		snapshots[0].NormalizedRemote)
	assert.Equal(t, canonicalRepo, snapshots[0].WorktreeRootPath)
	assert.Equal(t, "historical-branch", snapshots[0].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snapshots[0].CheckoutState)

	status, err := database.ProjectIdentityBackfillStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "completed", status.State)
	assert.Equal(t, 1, status.TotalItems)
	assert.Equal(t, 1, status.CompletedItems)
}

func TestCountNormalizedRemoteCandidatesDeduplicatesAliases(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 2, countNormalizedRemoteCandidates(map[string]string{
		"origin":   "git@example.com:acme/app.git",
		"mirror":   "https://example.com/acme/app.git",
		"upstream": "https://example.com/acme/upstream.git",
		"local":    "/tmp/app.git",
	}))
}

// TestProjectIdentityObservationSkipsDiscoveryForRemoteMachine pins that
// local git discovery never probes the filesystem for a session recorded on
// another machine: the cwd names a path on that machine, so resolving it
// locally is wrong (and on macOS, stat'ing a remote /home/... cwd wakes the
// automounter — see cachedProjectIdentity). The cwd here is a real local git
// repo, so if discovery ran anyway the observation would carry its remote.
func TestProjectIdentityObservationSkipsDiscoveryForRemoteMachine(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/remote.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	ctx := t.Context()

	require.NoError(t, e.writeProjectIdentityObservation(ctx, db.Session{
		ID:        "identity-remote-machine",
		Project:   "remote-proj",
		Machine:   "remote-linux",
		Agent:     "codex",
		Cwd:       cwd,
		StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}))

	observations, err := database.ListProjectIdentityObservations(
		ctx, []string{"remote-proj"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"foreign-machine cwd must not be probed for a local git identity")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a locally resolved git root")
}

// protectedPathIdentityRepo builds a git repo with an origin remote under
// <home>/Documents and returns the fake home plus the session cwd inside it.
func protectedPathIdentityRepo(t *testing.T) (home, cwd string) {
	t.Helper()

	home = t.TempDir()
	root := filepath.Join(home, "Documents", "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	cwd = filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	return home, cwd
}

// TestProjectIdentityObservationSkipsProtectedPathByDefault pins that a cwd
// inside a macOS TCC-protected location is never probed on disk. Probing it
// makes macOS raise a consent prompt for Documents during the first sync,
// which is what issue #1364 reported. The cwd here is a real git repo, so a
// discovered remote would prove the filesystem was read.
func TestProjectIdentityObservationSkipsProtectedPathByDefault(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home, cwd := protectedPathIdentityRepo(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-skip", Project: "protected-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"protected-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected-location cwd must not be probed for a git identity")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a resolved git root")
}

// TestProjectIdentityObservationSkipsSymlinkedProtectedCwd pins that a cwd
// reaching a protected location only through a symlink is refused too: a
// lexical-only gate would pass it, and the discovery's own EvalSymlinks and
// git reads would then enter the protected folder.
func TestProjectIdentityObservationSkipsSymlinkedProtectedCwd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := openTestDB(t)
	home, _ := protectedPathIdentityRepo(t)
	require.NoError(t, os.Symlink(
		filepath.Join(home, "Documents"), filepath.Join(home, "code"),
	))
	cwd := filepath.Join(home, "code", "proj", "subdir")
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-symlink", Project: "symlinked-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"symlinked-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a cwd symlinked into a protected location must not be probed")
	assert.Equal(t, cwd, observations[0].RootPath,
		"root path must stay the raw cwd, not a resolved protected root")
}

// TestMayProbeLocalPathRefusesAutomountDespiteOptIn pins that
// scan_protected_paths lifts only the protected-folder restriction: an
// automounter-namespace path — named directly or reached through a symlink —
// stays refused, because consenting to macOS consent prompts is not
// consenting to waking automountd on every identity-cache miss.
func TestMayProbeLocalPathRefusesAutomountDespiteOptIn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	home := t.TempDir()
	require.NoError(t, os.Symlink("/home", filepath.Join(home, "tohome")))
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		Machine: "current-machine", ScanProtectedPaths: true,
	})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	assert.False(t, engine.mayProbeLocalPath("/home/user/repo"),
		"a literal automount path must stay refused under the opt-in")
	assert.False(t, engine.mayProbeLocalPath(
		filepath.Join(home, "tohome", "user", "repo"),
	), "a symlink into the automount namespace must stay refused too")
	assert.True(t, engine.mayProbeLocalPath(
		filepath.Join(home, "Documents", "proj"),
	), "the opt-in must still lift the protected-folder restriction")

	require.NoError(t, os.MkdirAll(filepath.Join(home, "Documents"), 0o755))
	require.NoError(t, os.Symlink(
		"/home/user", filepath.Join(home, "Documents", "hidden"),
	))
	assert.False(t, engine.mayProbeLocalPath(
		filepath.Join(home, "Documents", "hidden", "repo"),
	), "an automount target hidden behind a protected prefix stays refused")
}

// TestProjectIdentityObservationSkipsProtectedGitdirTarget pins that a linked
// worktree in an unguarded directory whose .git file targets a gitdir inside
// a protected folder yields no git detail: reading commondir, config, or
// HEAD from that target would raise the consent prompt the cwd gate
// prevented. The worktree relationship stays unknown because classifying it
// requires the refused commondir read.
func TestProjectIdentityObservationSkipsProtectedGitdirTarget(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home := t.TempDir()
	mainGitDir := filepath.Join(home, "Documents", "main", ".git")
	worktreeGitDir := filepath.Join(mainGitDir, "worktrees", "wt")
	require.NoError(t, os.MkdirAll(worktreeGitDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktreeGitDir, "commondir"), []byte("../..\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainGitDir, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+worktreeGitDir+"\n"), 0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-gitdir", Project: "gitdir-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"gitdir-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected gitdir target must not be read for remotes")
	assert.Equal(t, export.WorktreeUnknown,
		observations[0].WorktreeRelationship,
		"classifying the worktree requires the refused commondir read")
}

// TestProjectIdentityObservationSkipsSymlinkedGitDir pins that a .git entry
// which is itself a symlink into a protected folder is refused before being
// read: the type probe would follow the link, and the HEAD and config reads
// under the returned git directory would traverse into the protected
// location. The link target is a real git directory with a branch and a
// remote, so a missing vet is caught by either leaking into the observation.
func TestProjectIdentityObservationSkipsSymlinkedGitDir(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := openTestDB(t)
	home := t.TempDir()
	realGit := filepath.Join(home, "Documents", "main", ".git")
	require.NoError(t, os.MkdirAll(realGit, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(realGit, "HEAD"),
		[]byte("ref: refs/heads/docs-branch\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(realGit, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	repo := filepath.Join(home, "src", "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.Symlink(realGit, filepath.Join(repo, ".git")))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-symlinked-gitdir", Project: "gitlink-project",
			Machine: "current-machine", Agent: "codex", Cwd: repo,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"gitlink-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"config must not be read through a protected .git symlink")
	assert.Empty(t, observations[0].GitBranch,
		"HEAD must not be read through a protected .git symlink")
}

// TestProjectIdentityObservationSkipsProtectedCommonDir pins the second hop
// of the same leak: a gitfile target outside protected folders whose
// commondir points into one. The gitdir itself may be read, but the common
// directory's config must not be.
func TestProjectIdentityObservationSkipsProtectedCommonDir(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home := t.TempDir()
	protectedGit := filepath.Join(home, "Documents", "main", ".git")
	require.NoError(t, os.MkdirAll(protectedGit, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(protectedGit, "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/docs.git\n"),
		0o644,
	))
	gitDir := filepath.Join(home, "gitstore", "wt-git")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(gitDir, "commondir"), []byte(protectedGit+"\n"), 0o644,
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-commondir", Project: "commondir-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"commondir-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Empty(t, observations[0].GitRemote,
		"a protected common directory must not be read for remotes")
}

// TestProjectIdentityObservationSkipsSymlinkedMetadataFiles pins that the
// exact metadata-file paths are vetted before reading: HEAD, config, and
// commondir sit inside vetted directories, but as symlinks they can lead
// into a protected folder, and reading through one would raise the consent
// prompt every directory-level vet already prevented. Each protected target
// holds real git data, so a missing vet is caught by that data leaking into
// the observation.
func TestProjectIdentityObservationSkipsSymlinkedMetadataFiles(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	tests := []struct {
		name  string
		build func(t *testing.T, home, gitDir string)
		check func(t *testing.T, obs export.ProjectIdentityObservation)
	}{
		{
			name: "HEAD symlink",
			build: func(t *testing.T, home, gitDir string) {
				t.Helper()

				target := filepath.Join(home, "Documents", "head-target")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
				require.NoError(t, os.WriteFile(
					target, []byte("ref: refs/heads/leak-branch\n"), 0o644,
				))
				require.NoError(t, os.Symlink(
					target, filepath.Join(gitDir, "HEAD"),
				))
			},
			check: func(t *testing.T, obs export.ProjectIdentityObservation) {
				t.Helper()
				assert.Empty(t, obs.GitBranch,
					"HEAD must not be read through a protected symlink")
			},
		},
		{
			name: "config symlink",
			build: func(t *testing.T, home, gitDir string) {
				t.Helper()

				target := filepath.Join(home, "Documents", "config-target")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
				require.NoError(t, os.WriteFile(
					target,
					[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/leak.git\n"),
					0o644,
				))
				require.NoError(t, os.Symlink(
					target, filepath.Join(gitDir, "config"),
				))
			},
			check: func(t *testing.T, obs export.ProjectIdentityObservation) {
				t.Helper()
				assert.Empty(t, obs.GitRemote,
					"config must not be read through a protected symlink")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			home := t.TempDir()
			repo := filepath.Join(home, "src", "repo")
			gitDir := filepath.Join(repo, ".git")
			require.NoError(t, os.MkdirAll(gitDir, 0o755))
			tt.build(t, home, gitDir)
			engine := NewEngine(t.Context(), database, EngineConfig{
				Machine: "current-machine",
			})
			t.Cleanup(engine.Close)
			engine.goos = "darwin"
			engine.homeDir = home

			project := "meta-" + strings.ReplaceAll(tt.name, " ", "-")
			require.NoError(t, engine.writeProjectIdentityObservation(
				t.Context(), db.Session{
					ID: "identity-" + project, Project: project,
					Machine: "current-machine", Agent: "codex", Cwd: repo,
					StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
				},
			))

			observations, err := database.ListProjectIdentityObservations(
				t.Context(), []string{project},
			)
			require.NoError(t, err)
			require.Len(t, observations, 1)
			tt.check(t, observations[0])
		})
	}
}

// TestProjectIdentityObservationSkipsSymlinkedCommondirFile pins the same
// vet for the commondir file inside a linked worktree's gitdir: reading it
// through a protected symlink would both touch the protected folder and
// misclassify the worktree as linked.
func TestProjectIdentityObservationSkipsSymlinkedCommondirFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the probe classifier walks POSIX paths and symlinks")
	}
	database := openTestDB(t)
	home := t.TempDir()
	gitStore := filepath.Join(home, "gitstore", "wt-git")
	require.NoError(t, os.MkdirAll(gitStore, 0o755))
	target := filepath.Join(home, "Documents", "commondir-target")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte("../..\n"), 0o644))
	require.NoError(t, os.Symlink(
		target, filepath.Join(gitStore, "commondir"),
	))
	worktree := filepath.Join(home, "src", "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+gitStore+"\n"), 0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-commondir-link", Project: "commondir-link-project",
			Machine: "current-machine", Agent: "codex", Cwd: worktree,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"commondir-link-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, export.WorktreeMain, observations[0].WorktreeRelationship,
		"an unread commondir must leave the gitdir classified as main")
}

// TestProjectIdentityObservationScansProtectedPathWhenOptedIn pins that
// scan_protected_paths restores full git identity for users who keep code in
// Documents and accept the macOS prompt.
func TestProjectIdentityObservationScansProtectedPathWhenOptedIn(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home, cwd := protectedPathIdentityRepo(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine: "current-machine", ScanProtectedPaths: true,
	})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-protected-optin", Project: "protected-optin-project",
			Machine: "current-machine", Agent: "codex", Cwd: cwd,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"protected-optin-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/docs.git",
		observations[0].GitRemote,
		"opting in must restore git discovery inside protected locations")
}

// TestProjectIdentityObservationScansUnprotectedPath pins that the protected
// -path gate does not disturb the ordinary case: a cwd outside the guarded
// locations still gets full git identity with the default configuration.
func TestProjectIdentityObservationScansUnprotectedPath(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	home := t.TempDir()
	root := filepath.Join(home, "src", "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/src.git\n"),
		0o644,
	))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)
	engine.goos = "darwin"
	engine.homeDir = home

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-unprotected", Project: "unprotected-project",
			Machine: "current-machine", Agent: "codex", Cwd: root,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"unprotected-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/src.git",
		observations[0].GitRemote,
		"paths outside protected locations must still be discovered")
}

func TestProjectIdentityObservationDiscoversForLegacyLocalMachine(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/remote.git\n"),
		0o644,
	))
	cwd := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "current-machine"})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.writeProjectIdentityObservation(
		t.Context(), db.Session{
			ID: "identity-legacy-local", Project: "legacy-local-project",
			Machine: "local", Agent: "codex", Cwd: cwd,
			StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
		},
	))

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"legacy-local-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/remote.git",
		observations[0].GitRemote,
		"legacy local attribution must still discover local git identity")
	assert.Equal(t, "local", observations[0].Machine,
		"discovery must not rewrite persisted attribution")
}

func TestProjectIdentitySafeLocalAbsolutePathHandlesWindowsDriveRootsByOS(t *testing.T) {
	t.Parallel()
	wantWindowsDriveLocal := runtime.GOOS == "windows"
	assert.Equal(t, wantWindowsDriveLocal, safeLocalAbsolutePath(`C:\repo`))
	assert.Equal(t, wantWindowsDriveLocal, safeLocalAbsolutePath("C:/repo"))
	assert.False(t, safeLocalAbsolutePath("host:/srv/repo"))
}

func TestProjectIdentityWriteBatchRejectsNonNativeWindowsDriveGitRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-Windows guard does not apply on Windows")
	}
	database := openTestDB(t)
	base := t.TempDir()
	t.Chdir(base)
	root := "C:/repo"
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/windows.git\n"),
		0o644,
	))
	cwd := root + "/subdir"
	require.NoError(t, os.MkdirAll(cwd, 0o755))

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "windows-host"})
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: parser.ParsedSession{
			ID:        "identity-windows",
			Project:   "windows",
			Machine:   "windows-host",
			Agent:     parser.AgentCodex,
			Cwd:       cwd,
			StartedAt: time.Now(),
		},
	}}, syncWriteDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"windows"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "C:/repo/subdir", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemoteName)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].NormalizedRemote)
	assert.Equal(t, "root_path", observations[0].KeySource)
	assert.NotEmpty(t, observations[0].Key)
}

func TestProjectIdentityRemoteWriteSkipsLiveDiscovery(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := NewEngine(t.Context(), database, EngineConfig{
		Machine:  "remote-host",
		IDPrefix: "remote-host~",
		PathRewriter: func(path string) string {
			return "remote-host:" + path
		},
	})
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: parser.ParsedSession{
			ID:        "identity-remote",
			Project:   "remote-project",
			Machine:   "remote-host",
			Agent:     parser.AgentCodex,
			Cwd:       "remote-host:/srv/app",
			StartedAt: time.Now(),
		},
	}}, syncWriteDefault, true)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"remote-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "remote-host:/srv/app", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].NormalizedRemote)
	assert.Empty(t, observations[0].Key)
}

func TestProjectIdentityIncrementalAppendPersistsObservation(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/inc.git\n"),
		0o644,
	))

	e := NewEngine(t.Context(), database, EngineConfig{Machine: "laptop"})
	start := time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:           "inc-identity",
		Project:      "inc",
		Machine:      "laptop",
		Agent:        "codex",
		Cwd:          root,
		StartedAt:    strPtr(start.Format(time.RFC3339Nano)),
		MessageCount: 1,
	}))

	err := e.writeIncremental(t.Context(), &incrementalUpdate{
		sessionID: "inc-identity",
		project:   "inc",
		machine:   "laptop",
		cwd:       root,
		msgs: []parser.ParsedMessage{{
			Role:      parser.RoleAssistant,
			Content:   "delta",
			Timestamp: start.Add(time.Minute),
			Ordinal:   1,
		}},
		msgCount:     2,
		userMsgCount: 1,
		fileSize:     100,
		fileMtime:    start.Add(time.Minute).UnixNano(),
	})
	require.NoError(t, err)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"inc"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/inc.git", observations[0].GitRemote)
	assert.Equal(t, "github.com/acme/inc", observations[0].NormalizedRemote)
}

func TestProjectIdentityIncrementalAppendUsesPersistedMappedProject(t *testing.T) {
	t.Parallel()
	const (
		sessionID     = "mapped-incremental"
		sourceProject = "source_project"
		targetProject = "target_project"
		machine       = "remote-example-host"
		root          = "/srv/custom-worktrees/sample-branch"
	)
	for _, tc := range []struct {
		name           string
		removeSnapshot bool
	}{
		{name: "absent snapshot", removeSnapshot: true},
		{name: "weak empty-key snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "incremental-identity.db")
			database, err := archivedb.Wrap(db.Open(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			recordedAt := time.Date(2026, 7, 16, 10, 0, 0, 0, time.UTC)
			require.NoError(t, database.UpsertSession(ctx, db.Session{
				ID: sessionID, Project: sourceProject, Machine: machine,
				Agent: "claude", Cwd: root, MessageCount: 1,
			}))
			if tc.removeSnapshot {
				raw, openErr := sql.Open("sqlite3", path)
				require.NoError(t, openErr)
				_, deleteErr := raw.ExecContext(ctx,
					`DELETE FROM session_project_identity_snapshots WHERE session_id = ?`,
					sessionID,
				)
				require.NoError(t, deleteErr)
				require.NoError(t, raw.Close())
			}
			_, err = database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
				Machine: machine, PathPrefix: "/srv/custom-worktrees",
				Layout: db.WorktreeMappingLayoutExplicit, Project: targetProject,
				Enabled: true,
			})
			require.NoError(t, err)

			e := NewEngine(ctx, database, EngineConfig{Machine: machine})
			t.Cleanup(e.Close)
			require.NoError(t, e.writeIncremental(ctx, &incrementalUpdate{
				sessionID: sessionID, project: sourceProject,
				sourceProject: sourceProject, machine: machine, cwd: root,
				msgs: []parser.ParsedMessage{{
					Role: parser.RoleAssistant, Content: "delta", Ordinal: 1,
				}},
				msgCount: 2, userMsgCount: 1,
				fileSize: 100, fileMtime: recordedAt.Add(time.Minute).UnixNano(),
			}))

			persisted, err := database.GetSession(ctx, sessionID)
			require.NoError(t, err)
			require.NotNil(t, persisted)
			assert.Equal(t, targetProject, persisted.Project)
			targetObservations, err := database.ListProjectIdentityObservations(
				ctx, []string{targetProject},
			)
			require.NoError(t, err)
			require.Len(t, targetObservations, 1)
			assert.Equal(t, root, targetObservations[0].RootPath)
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			assert.Equal(t, sourceProject, snapshots[0].Project,
				"new or upgraded snapshot must retain parser-time project evidence")
			assert.NotEmpty(t, snapshots[0].Key,
				"incremental evidence must create or upgrade the weak snapshot")
		})
	}
}

func TestProjectIdentityIncrementalStatePreservesExplicitSourceProject(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		sourceProject string
	}{
		{name: "non-empty source", sourceProject: "parser_source"},
		{name: "explicit empty source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := openTestDB(t)
			root := t.TempDir()
			path := filepath.Join(root, "session.jsonl")
			initial := []byte("initial-record\n")
			require.NoError(t, os.WriteFile(path, initial, 0o600))
			initialHash, err := ComputeFileHash(path)
			require.NoError(t, err)
			initialInfo, err := os.Stat(path)
			require.NoError(t, err)
			_, err = database.CreateWorktreeProjectMapping(
				ctx,
				db.WorktreeProjectMapping{
					Machine: "laptop", PathPrefix: root,
					Layout:  db.WorktreeMappingLayoutExplicit,
					Project: "mapped_target", Enabled: true,
				},
			)
			require.NoError(t, err)

			e := NewEngine(ctx, database, EngineConfig{Machine: "laptop"})
			t.Cleanup(e.Close)
			written, _, failed, _ := e.writeBatch(
				[]pendingWrite{{
					sess: parser.ParsedSession{
						ID: "incremental-source", Project: tc.sourceProject,
						Machine: "laptop", Agent: parser.AgentClaude,
						Cwd: root, StartedAt: initialInfo.ModTime(),
						FirstMessage: "initial", MessageCount: 1,
						File: parser.FileInfo{
							Path: path, Size: int64(len(initial)),
							Mtime: initialInfo.ModTime().UnixNano(), Hash: initialHash,
						},
					},
					msgs: []parser.ParsedMessage{{
						Role: parser.RoleUser, Content: "initial", Ordinal: 0,
					}},
				}},
				syncWriteDefault,
				true,
			)
			require.Equal(t, 0, failed)
			require.Equal(t, 1, written)
			incrementalInfo, found := database.GetSessionForIncremental(ctx,
				path, string(parser.AgentClaude),
			)
			require.True(t, found)
			assert.Equal(t, int64(len(initial)), incrementalInfo.FileSize)
			assert.Equal(t, 1, incrementalInfo.MsgCount)
			assert.Equal(t, db.CurrentDataVersion(),
				database.GetSessionDataVersion(ctx, "incremental-source"))

			appended := []byte("appended-record\n")
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.Write(appended)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			appendedInfo, err := os.Stat(path)
			require.NoError(t, err)

			result, ok := e.tryIncrementalJSONL(
				t.Context(),
				parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
				appendedInfo,
				appendedInfo.Size(),
				parser.AgentClaude,
				func(
					_ string,
					inc *db.IncrementalInfo,
				) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *parser.ParsedSessionTotal, *string, []byte, error) {
					return []parser.ParsedMessage{{
						Role: parser.RoleAssistant, Content: "appended",
						Ordinal: inc.NextOrdinal,
					}}, nil, nil, nil, appendedInfo.ModTime(), int64(len(appended)), nil, nil, nil, nil
				},
				nil, "", nil, "", false, false, nil,
			)
			require.True(t, ok)
			require.NotNil(t, result.incremental)
			require.NoError(t, e.writeIncremental(ctx, result.incremental))

			persisted, err := database.GetSession(ctx, "incremental-source")
			require.NoError(t, err)
			require.NotNil(t, persisted)
			assert.Equal(t, "mapped_target", persisted.Project)
			observations, err := database.ListProjectIdentityObservations(
				ctx, []string{"mapped_target"},
			)
			require.NoError(t, err)
			require.Len(t, observations, 1)
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			if tc.sourceProject == "" {
				assert.Empty(t, snapshots,
					"incremental append must not fabricate mapped source evidence")
			} else {
				require.Len(t, snapshots, 1)
				assert.Equal(t, tc.sourceProject, snapshots[0].Project)
			}
		})
	}
}

func TestProjectIdentityLegacyMappedSnapshotReparsesBeforeIncrementalAppend(
	t *testing.T,
) {
	t.Parallel()
	const (
		legacyDataVersion = 67
		sessionID         = "legacy-mapped-snapshot"
		sourceProject     = "parser-source"
		targetProject     = "mapped-target"
		machine           = "laptop"
	)
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	initial := []byte("initial-record\n")
	require.NoError(t, os.WriteFile(path, initial, 0o600))
	initialInfo, err := os.Stat(path)
	require.NoError(t, err)
	_, err = database.CreateWorktreeProjectMapping(
		ctx,
		db.WorktreeProjectMapping{
			Machine: machine, PathPrefix: root,
			Layout:  db.WorktreeMappingLayoutExplicit,
			Project: targetProject, Enabled: true,
		},
	)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: sessionID, Project: targetProject, Machine: machine,
		Agent: "claude", Cwd: root, FirstMessage: strPtr("initial"),
		MessageCount: 1, UserMessageCount: 1,
		FilePath: strPtr(path), FileSize: int64Ptr(initialInfo.Size()),
		FileMtime: int64Ptr(initialInfo.ModTime().UnixNano()),
	}))
	require.NoError(t, database.UpsertProjectIdentityObservationWithSnapshotProject(
		ctx,
		export.ProjectIdentityObservation{
			SessionID: sessionID, Project: targetProject,
			Machine: machine, RootPath: root,
		},
		targetProject,
	))
	require.Greater(t, db.CurrentDataVersion(), legacyDataVersion,
		"legacy target-labelled snapshots need a data-version upgrade")
	require.NoError(t, database.SetSessionDataVersion(ctx,
		sessionID, legacyDataVersion,
	))

	appended := []byte("appended-record\n")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	appendedInfo, err := os.Stat(path)
	require.NoError(t, err)

	e := NewEngine(ctx, database, EngineConfig{Machine: machine})
	t.Cleanup(e.Close)
	parseCalled := false
	_, ok := e.tryIncrementalJSONL(
		t.Context(),
		parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path},
		appendedInfo,
		appendedInfo.Size(),
		parser.AgentClaude,
		func(
			_ string,
			_ *db.IncrementalInfo,
		) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *parser.ParsedSessionTotal, *string, []byte, error) {
			parseCalled = true
			return nil, nil, nil, nil, time.Time{}, 0, nil, nil, nil, nil
		},
		nil, "", nil, "", false, false, nil,
	)
	assert.False(t, ok,
		"legacy snapshots must fall through to a source-aware full parse")
	assert.False(t, parseCalled,
		"stale source evidence must be rejected before incremental parsing")

	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{{
			sess: parser.ParsedSession{
				ID: sessionID, Project: sourceProject,
				Machine: machine, Agent: parser.AgentClaude,
				Cwd: root, FirstMessage: "initial", MessageCount: 2,
				UserMessageCount: 1,
				File: parser.FileInfo{
					Path: path, Size: appendedInfo.Size(),
					Mtime: appendedInfo.ModTime().UnixNano(),
				},
			},
			msgs: []parser.ParsedMessage{
				{Role: parser.RoleUser, Content: "initial", Ordinal: 0},
				{Role: parser.RoleAssistant, Content: "appended", Ordinal: 1},
			},
		}},
		syncWriteDefault,
		true,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, sourceProject, snapshots[0].Project,
		"the required full parse must replace fabricated mapped evidence")
}

func TestProjectIdentityIncrementalRemoteAppendSkipsLiveDiscovery(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := NewEngine(t.Context(), database, EngineConfig{
		Machine:  "remote-host",
		IDPrefix: "remote-host~",
		PathRewriter: func(path string) string {
			return "remote-host:" + path
		},
	})
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:           "remote-host~inc-remote-identity",
		Project:      "remote-inc",
		Machine:      "remote-host",
		Agent:        "codex",
		Cwd:          "remote-host:/srv/app",
		MessageCount: 1,
	}))

	err := e.writeIncremental(t.Context(), &incrementalUpdate{
		sessionID: "remote-host~inc-remote-identity",
		project:   "remote-inc",
		machine:   "remote-host",
		cwd:       "remote-host:/srv/app",
		msgs: []parser.ParsedMessage{{
			Role:    parser.RoleAssistant,
			Content: "delta",
			Ordinal: 1,
		}},
		msgCount:     2,
		userMsgCount: 1,
		fileSize:     100,
		fileMtime:    time.Now().UnixNano(),
	})
	require.NoError(t, err)

	observations, err := database.ListProjectIdentityObservations(
		t.Context(), []string{"remote-inc"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "remote-host:/srv/app", observations[0].RootPath)
	assert.Empty(t, observations[0].GitRemote)
	assert.Empty(t, observations[0].Key)
}

// TestWriteBatchAntigravityReplacesMessages covers a live Antigravity
// IDE session synced before its gen_metadata rows exist: the next sync
// re-parses the same ordinals with model/token metadata attached, and
// that enrichment must reach the stored message rows rather than being
// dropped by the append-only write path.
func TestWriteBatchAntigravityReplacesMessages(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := &Engine{db: database}

	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(withMeta bool) pendingWrite {
		msg := parser.ParsedMessage{
			Role:      parser.RoleAssistant,
			Content:   "assistant reply",
			Timestamp: ts,
		}
		if withMeta {
			msg.Model = "Test Gemini 3.5"
			msg.ContextTokens = 2400
			msg.OutputTokens = 210
			msg.HasContextTokens = true
			msg.HasOutputTokens = true
		}
		return pendingWrite{
			sess: parser.ParsedSession{
				ID:           "antigravity:meta",
				Project:      "proj",
				Machine:      "m",
				Agent:        parser.AgentAntigravity,
				StartedAt:    ts,
				EndedAt:      ts,
				MessageCount: 1,
			},
			msgs: []parser.ParsedMessage{msg},
		}
	}

	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{mkWrite(false)}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	written, _, failed, _ = e.writeBatch(
		[]pendingWrite{mkWrite(true)}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	msgs, err := database.GetMessages(
		t.Context(), "antigravity:meta", 0, 10, true,
	)
	require.NoError(t, err, "GetMessages")
	require.Len(t, msgs, 1)
	assert.Equal(t, "Test Gemini 3.5", msgs[0].Model,
		"re-parsed model metadata must reach existing message rows")
}

// TestWriteBatchQwenPawReplacesMessages covers a QwenPaw session file
// being rewritten wholesale on every save. QwenPaw's
// _atomic_write_json rewrites the entire sessions/<name>.json on each
// save, and the parser assigns Ordinal by position in
// agent.memory.content. If that array is ever compacted, summarized,
// or reordered — common in agent-memory frameworks — ordinals shift,
// and the append-only writeMessages path would silently keep stale
// rows. The session must go through the replace path so a rewrite is
// applied as a delete+insert, not an ordinal-greater-than append.
func TestWriteBatchQwenPawReplacesMessages(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := &Engine{db: database}

	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(content string) pendingWrite {
		msg := parser.ParsedMessage{
			Ordinal:   0,
			Role:      parser.RoleAssistant,
			Content:   content,
			Timestamp: ts,
		}
		return pendingWrite{
			sess: parser.ParsedSession{
				ID:           "qwenpaw:default:rewrite",
				Project:      "default",
				Machine:      "m",
				Agent:        parser.AgentQwenPaw,
				StartedAt:    ts,
				EndedAt:      ts,
				MessageCount: 1,
			},
			msgs: []parser.ParsedMessage{msg},
		}
	}

	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{mkWrite("old content")}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	written, _, failed, _ = e.writeBatch(
		[]pendingWrite{mkWrite("new content")}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	msgs, err := database.GetMessages(
		t.Context(), "qwenpaw:default:rewrite", 0, 10, true,
	)
	require.NoError(t, err, "GetMessages")
	require.Len(t, msgs, 1, "rewrite must replace, not append")
	assert.Equal(t, "new content", msgs[0].Content,
		"rewritten content must reach existing message rows")
}

func TestWriteBatchFailedReplacementKeepsSourceMissingSessionRetryable(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	e := &Engine{db: database}
	path := filepath.Join(t.TempDir(), "session.json")
	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(content, hash string, mtime int64) pendingWrite {
		return pendingWrite{
			sess: parser.ParsedSession{
				ID: "qwenpaw:retry-revival", Project: "default", Machine: "local",
				Agent: parser.AgentQwenPaw, StartedAt: ts, EndedAt: ts,
				MessageCount: 1,
				File: parser.FileInfo{
					Path: path, Size: int64(len(content)), Mtime: mtime, Hash: hash,
				},
			},
			msgs: []parser.ParsedMessage{{
				Ordinal: 0, Role: parser.RoleUser, Content: content, Timestamp: ts,
			}},
		}
	}

	initial := mkWrite("old content", "old-hash", 1)
	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{initial}, syncWriteDefault, false,
	)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	require.NoError(t, database.BaselineActiveSessionSourcePaths(
		t.Context(), "local", []db.SessionSourcePath{{
			Agent: string(parser.AgentQwenPaw), FilePath: path,
		}},
	))
	changed, err := database.MarkSessionSourceMissing(
		t.Context(), "local", string(parser.AgentQwenPaw),
		"qwenpaw:retry-revival", path,
	)
	require.NoError(t, err)
	require.True(t, changed)

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_retry_revival_message
		BEFORE INSERT ON messages
		WHEN NEW.session_id = 'qwenpaw:retry-revival'
		BEGIN
			SELECT RAISE(FAIL, 'injected replacement failure');
		END;
	`)
	require.NoError(t, err)

	retry := mkWrite("new content", "new-hash", 2)
	written, _, failed, _ = e.writeBatch(
		[]pendingWrite{retry}, syncWriteDefault, false,
	)
	assert.Zero(t, written)
	assert.Equal(t, 1, failed)
	active, err := database.GetSession(t.Context(), "qwenpaw:retry-revival")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a failed content replacement must not clear source-missing state")
	info := fakeSnapshotInfo{
		fName: filepath.Base(path), fSize: int64(len("new content")), fMtime: 2,
	}
	assert.False(t, e.shouldSkipFileWithPrefix(t.Context(),
		"", "qwenpaw:retry-revival", info, "new-hash",
	), "the failed replacement must remain eligible for an unchanged retry")

	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_retry_revival_message")
	require.NoError(t, err)
	written, _, failed, _ = e.writeBatch(
		[]pendingWrite{retry}, syncWriteDefault, false,
	)
	require.Equal(t, 1, written)
	require.Zero(t, failed)
	active, err = database.GetSession(t.Context(), "qwenpaw:retry-revival")
	require.NoError(t, err)
	require.NotNil(t, active)
	messages, err := database.GetMessages(
		t.Context(), "qwenpaw:retry-revival", 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "new content", messages[0].Content)
}

// TestSyncSingleSession_QwenPawPreservesWorkspaceFromDB covers the
// case where a QwenPaw session's stored DB file_path points outside
// any currently configured QWENPAW_DIR (e.g. the root was removed or
// the session was synced from a custom path). FindSourceFile still
// returns the stored path, and the provider must resolve the workspace
// from that path's implicit <root>/<workspace>/sessions/ layout rather
// than emitting a brand-new qwenpaw::<stem> session that orphans the
// requested qwenpaw:<workspace>:<stem> row.
func TestSyncSingleSession_QwenPawPreservesWorkspaceFromDB(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)

	// File at an arbitrary path NOT under any configured QWENPAW_DIR.
	root := t.TempDir()
	sessDir := filepath.Join(root, "my_ws", "sessions")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	path := filepath.Join(sessDir, "default_1.json")
	require.NoError(t, os.WriteFile(path, []byte(
		`{"agent":{"memory":{"content":[[`+
			`{"id":"u1","name":"user","role":"user","content":[{"type":"text","text":"hi"}],"metadata":{},"timestamp":"2026-04-19 22:37:34.000"},[]`+
			`]]}}}`), 0o644))

	// Engine configured with QWENPAW_DIR pointing somewhere else
	// entirely, so the configured-root loop cannot match.
	otherDir := t.TempDir()
	e := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentQwenPaw: {otherDir},
		},
		Machine: "local",
	})

	// Seed the DB with the canonical session row. file_path is the
	// stored source of truth that FindSourceFile prefers.
	const sessionID = "qwenpaw:my_ws:default_1"
	fp := path
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       sessionID,
		Project:  "my_ws",
		Machine:  "local",
		Agent:    "qwenpaw",
		FilePath: &fp,
	}))

	require.NoError(t, e.SyncSingleSession(sessionID))

	got, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, got, "original session must still exist")
	assert.Equal(t, "my_ws", got.Project,
		"workspace must be preserved when the file is outside configured roots")

	// No empty-workspace orphan should have been written.
	orphan, err := database.GetSession(
		t.Context(), "qwenpaw::default_1",
	)
	require.NoError(t, err)
	assert.Nil(t, orphan,
		"no empty-workspace orphan session should be created")
}

// TestProcessAntigravityWALOnlyUpdateNotSkipped covers a live IDE
// session whose gen_metadata commits land in the SQLite WAL: the main
// .db file's size/mtime are unchanged, so the skip check must consult
// the sidecar set or the session never reparses.
func TestProcessAntigravityWALOnlyUpdateNotSkipped(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	ctx := t.Context()

	root := t.TempDir()
	e := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravity: {root},
		},
		Machine: "local",
	})

	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(
		convDir, "abcdabcd-1111-2222-3333-444455556666.db",
	)
	sqlDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx,
		`CREATE TABLE steps (idx integer, step_type integer, `+
			`step_payload blob, PRIMARY KEY (idx))`,
	)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// The Antigravity provider is provider-authoritative, so processFile
	// routes through processProviderFile. The provider resolves the source,
	// fingerprints (folding the WAL/SHM and sidecar set into the freshness
	// identity), and parses.
	file := parser.DiscoveredFile{
		Agent: parser.AgentAntigravity,
		Path:  dbPath,
	}

	res := e.processFile(ctx, file)
	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.Len(t, res.results, 1)

	pw := pendingWrite{
		sess:         res.results[0].Session,
		msgs:         res.results[0].Messages,
		usageEvents:  res.results[0].UsageEvents,
		forceReplace: res.forceReplace,
	}
	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{pw}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	// Record the skip-cache entry the collectAndBatch flow would write so the
	// next unchanged processFile sees a cached, current fingerprint.
	if res.cacheSkip && res.mtime != 0 && !res.noCacheSkip {
		e.cacheSkip(res.skipCacheKey(file.Path), res.mtime)
	}

	res = e.processFile(ctx, file)
	require.True(t, res.skip, "unchanged session should skip")

	// WAL-only update: the main .db is untouched.
	walPath := dbPath + "-wal"
	require.NoError(t, os.WriteFile(walPath, []byte(strings.Repeat("w", 4096)), 0o644))
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	walTime := info.ModTime().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))

	res = e.processFile(ctx, file)
	assert.False(t, res.skip, "WAL-only update must trigger a reparse")
}

func TestProcessAntigravityBrainOnlyUpdateNotSkipped(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	ctx := t.Context()

	root := t.TempDir()
	e := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravity: {root},
		},
		Machine: "local",
	})

	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	id := "abcdabcd-1111-2222-3333-444455557777"
	dbPath := filepath.Join(convDir, id+".db")
	sqlDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx,
		`CREATE TABLE steps (idx integer, step_type integer, `+
			`step_payload blob, PRIMARY KEY (idx))`,
	)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// Provider-authoritative: the provider Fingerprint folds the brain
	// artifacts into the freshness identity, so a brain-only change busts the
	// skip cache and triggers a reparse.
	file := parser.DiscoveredFile{
		Agent: parser.AgentAntigravity,
		Path:  dbPath,
	}

	res := e.processFile(ctx, file)
	require.NoError(t, res.err)
	require.False(t, res.skip)
	require.Len(t, res.results, 1)

	pw := pendingWrite{
		sess:         res.results[0].Session,
		msgs:         res.results[0].Messages,
		usageEvents:  res.results[0].UsageEvents,
		forceReplace: res.forceReplace,
	}
	written, _, failed, _ := e.writeBatch(
		[]pendingWrite{pw}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)
	if res.cacheSkip && res.mtime != 0 && !res.noCacheSkip {
		e.cacheSkip(res.skipCacheKey(file.Path), res.mtime)
	}

	res = e.processFile(ctx, file)
	require.True(t, res.skip, "unchanged session should skip")

	// Brain-only update: the conversation DB files are untouched.
	brainDir := filepath.Join(root, "brain", id)
	require.NoError(t, os.MkdirAll(brainDir, 0o755))
	brainPath := filepath.Join(brainDir, "task.md")
	require.NoError(t, os.WriteFile(
		brainPath, []byte("brain artifact body"), 0o644,
	))
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	brainTime := info.ModTime().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(brainPath, brainTime, brainTime))

	res = e.processFile(ctx, file)
	require.False(t, res.skip,
		"brain-only update must trigger a reparse")
	require.Len(t, res.results, 1)
	var found bool
	for _, m := range res.results[0].Messages {
		if strings.Contains(m.Content, "brain artifact body") {
			found = true
		}
	}
	assert.True(t, found,
		"reparse must pick up the brain artifact message")
}

func TestShouldSkipFileWithIDPrefix(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)

	// Store a session with prefixed ID and file metadata.
	sess := db.Session{
		ID:       "host~abc-123",
		Project:  "test",
		Machine:  "host",
		Agent:    "claude",
		FilePath: strPtr("host:/remote/session.jsonl"),
		FileSize: int64Ptr(1024),
		FileMtime: int64Ptr(
			int64(1700000000000000000),
		),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	// data_version is no longer persisted by UpsertSession;
	// stamp it explicitly so the skip check sees a current
	// row.
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	// Engine with IDPrefix should find the session.
	e := &Engine{
		db:       database,
		idPrefix: "host~",
	}
	got := e.shouldSkipFile(t.Context(),
		"abc-123",
		fakeFileInfo{size: 1024, mtime: 1700000000000000000},
	)
	assert.True(t, got, "shouldSkipFile should return true")

	// Engine WITHOUT IDPrefix should NOT find it.
	e2 := &Engine{db: database}
	got2 := e2.shouldSkipFile(t.Context(),
		"abc-123",
		fakeFileInfo{size: 1024, mtime: 1700000000000000000},
	)
	assert.False(t, got2, "shouldSkipFile without prefix should return false")
}

func TestShouldSkipCodexReparsesStaleProject(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := filepath.Join(t.TempDir(), "rollout-2026-06-21T18-59-38-abc.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "roborev_ci_28293_3831737461",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  strPtr("host:" + path),
		FileSize:  int64Ptr(info.Size()),
		FileMtime: int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := &Engine{
		db:       database,
		idPrefix: "host~",
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}

	assert.False(t, e.shouldSkipCodexFingerprint(t.Context(),
		parser.AgentCodex, path, parser.SourceFingerprint{
			Size:    info.Size(),
			MTimeNS: info.ModTime().UnixNano(),
		}, parser.ProviderSyncSemantics{}),
		"stale generated roborev CI projects must be reparsed")
}

func TestProcessFileSkipCacheReparsesStaleCodexProject(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "roborev_ci_28293_3831737461",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  strPtr("host:" + path),
		FileSize:  int64Ptr(info.Size()),
		FileMtime: int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := withTestSources(&Engine{
		db:        database,
		idPrefix:  "host~",
		skipCache: map[string]int64{path: info.ModTime().UnixNano()},
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})

	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:   parser.AgentCodex,
		Path:    path,
		Machine: "host",
	})
	t.Cleanup(res.releaseStaged)
	require.NoError(t, res.err)
	require.False(t, res.skip,
		"remote skip cache must not hide stale generated roborev CI projects")
	require.Len(t, res.results, 1)
	assert.Equal(t, "agentsview", res.results[0].Session.Project)
}

func TestProcessFileSkipCacheReparsesStaleCodexDataVersion(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/user/code/agentsview",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "agentsview",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  strPtr("host:" + path),
		FileSize:  int64Ptr(info.Size()),
		FileMtime: int64Ptr(info.ModTime().UnixNano()),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion()-1,
	))

	e := withTestSources(&Engine{
		db:        database,
		idPrefix:  "host~",
		skipCache: map[string]int64{path: info.ModTime().UnixNano()},
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})

	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	defer res.releaseStaged()
	defer res.retentionLease.Release()
	require.NoError(t, res.err)
	require.False(t, res.skip,
		"skip cache must not hide stale parser data versions")
	require.Len(t, res.results, 1)
}

func TestSyncPathsCodexCachedFingerprintStillRefreshesChangedTitle(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	dayDir := filepath.Join(codexDir, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o755))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229ed"
	path := filepath.Join(
		dayDir, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/agentsview", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "preserve this message", "2024-01-01T10:00:01Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Original title"}`+"\n",
	), 0o600))
	transcriptTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	indexTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	engine.SyncAll(t.Context(), nil)

	before, err := database.GetSessionFull(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	require.NotNil(t, before.FileMtime)
	assert.Equal(t, "Original title", *before.SessionName)
	engine.cacheSkip(path, *before.FileMtime)
	require.Equal(t, *before.FileMtime, engine.SnapshotSkipCache()[path],
		"pre-existing skip-cache entry precondition")

	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Renamed title"}`+"\n",
	), 0o600))
	storedMtime := time.Unix(0, *before.FileMtime)
	require.NoError(t, os.Chtimes(indexPath, storedMtime, storedMtime))
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, *before.FileMtime, indexInfo.ModTime().UnixNano())

	engine.SyncPaths([]string{path})

	after, err := database.GetSessionFull(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "Renamed title", *after.SessionName)
	assert.False(t, after.LastWriteIncremental)
	msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "preserve this message", msgs[0].Content)
}

func cacheCodexProviderFingerprint(
	t *testing.T, engine *Engine, path string,
) (string, int64) {
	t.Helper()

	factory, ok := engine.sources().providerFactories[parser.AgentCodex]
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots:        engine.sources().agentDirs[parser.AgentCodex],
		Machine:      engine.machine,
		PathRewriter: engine.pathRewriter,
	})
	file := parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path}
	source, found, err := engine.providerSourceForDiscoveredFile(
		t.Context(), provider, file,
	)
	require.NoError(t, err)
	require.True(t, found)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	key := providerProcessCacheKey(
		file,
		source,
		fingerprint,
		provider.Capabilities().Sync,
	)
	require.NotEmpty(t, key)
	return key, fingerprint.MTimeNS
}

func TestSyncPathsCodexCachedFailureWithoutStoredSessionStaysSkipped(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	dayDir := filepath.Join(codexDir, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o755))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229ee"
	path := filepath.Join(
		dayDir, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "this source must stay suppressed", "2024-01-01T10:00:01Z",
		),
	)), 0o600))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	cacheKey, mtime := cacheCodexProviderFingerprint(t, engine, path)
	engine.cacheSkip(cacheKey, mtime)

	engine.SyncPaths([]string{path})

	sess, err := database.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	assert.Nil(t, sess,
		"a cached failure without stored state must not be reparsed")
	assert.Equal(t, mtime, engine.SnapshotSkipCache()[cacheKey],
		"cached failure remains applicable after the skipped pass")
}

func TestSyncPathsCodexCachedTitleRefreshUsesRewrittenDBPath(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	dayDir := filepath.Join(codexDir, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o755))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229ef"
	filename := "rollout-2024-01-01T10-00-00-" + uuid + ".jsonl"
	path := filepath.Join(dayDir, filename)
	logicalPath := "remote:/sessions/" + filename
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "preserve rewritten session", "2024-01-01T10:00:01Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Original title"}`+"\n",
	), 0o600))
	transcriptTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	indexTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine:  "remote",
		IDPrefix: "remote~",
		PathRewriter: func(candidate string) string {
			if filepath.Clean(candidate) == filepath.Clean(path) {
				return logicalPath
			}
			return "remote:" + candidate
		},
	})
	engine.SyncAll(t.Context(), nil)

	const sessionID = "remote~codex:" + uuid
	before, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.FilePath)
	require.NotNil(t, before.FileMtime)
	require.NotNil(t, before.SessionName)
	assert.Equal(t, logicalPath, *before.FilePath)
	assert.Equal(t, "Original title", *before.SessionName)
	cacheKey, mtime := cacheCodexProviderFingerprint(t, engine, path)
	engine.cacheSkip(cacheKey, mtime)
	require.Equal(t, mtime, engine.SnapshotSkipCache()[cacheKey])

	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Renamed title"}`+"\n",
	), 0o600))
	storedMtime := time.Unix(0, *before.FileMtime)
	require.NoError(t, os.Chtimes(indexPath, storedMtime, storedMtime))
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, *before.FileMtime, indexInfo.ModTime().UnixNano())

	engine.SyncPaths([]string{path})

	after, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	require.NotNil(t, after.FilePath)
	assert.Equal(t, "Renamed title", *after.SessionName)
	assert.Equal(t, logicalPath, *after.FilePath)
	assert.False(t, after.LastWriteIncremental)
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "preserve rewritten session", msgs[0].Content)
}

func TestProcessFileCodexDBFreshSkipIsNotCached(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/user/code/agentsview",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")
	fileHash, err := ComputeFileHash(path)
	require.NoError(t, err, "hash codex fixture")

	sess := db.Session{
		ID:        "host~codex:abc",
		Project:   "agentsview",
		Machine:   "host",
		Agent:     "codex",
		FilePath:  strPtr("host:" + path),
		FileSize:  int64Ptr(info.Size()),
		FileMtime: int64Ptr(info.ModTime().UnixNano()),
		FileHash:  &fileHash,
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := withTestSources(&Engine{
		db:        database,
		idPrefix:  "host~",
		skipCache: map[string]int64{},
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})

	// Missing optimization state must not force an unchanged remote source
	// through a full parse. Preserve the database freshness skip without
	// caching it, since remote sources must be content-verified again.
	stats := e.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Zero(t, stats.Synced)
	_, cpOK, cpErr := database.GetParserCheckpoint(t.Context(), "host~codex:abc")
	require.NoError(t, cpErr)
	require.False(t, cpOK, "an unchanged source must not rebuild its checkpoint")

	stats = e.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Zero(t, stats.Synced,
		"the second sync must skip the fresh session")
	assert.Empty(t, e.SnapshotSkipCache(),
		"the fresh skip must not be cached")
}

func TestClassifyCodexIndexPathSkipsMissingTranscript(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e7"
	missingPath := filepath.Join(
		codexDir,
		"2026", "06", "11",
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
	)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:          "codex:" + uuid,
		Project:     "agentsview",
		Machine:     "local",
		Agent:       string(parser.AgentCodex),
		SessionName: strPtr("Old title"),
		FilePath:    &missingPath,
	}))
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"New title",`+
			`"updated_at":"2026-06-11T17:34:20Z"}`+"\n",
	), 0o644))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})

	files := engine.classifyCodexIndexPath(t.Context(), indexPath)

	assert.Empty(t, files)
}

func TestProcessCodexAppendedStaleProjectDoesFullReparse(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat initial codex fixture")

	sess := db.Session{
		ID:               "host~codex:abc",
		Project:          "roborev_ci_28293_3831737461",
		Machine:          "host",
		Agent:            "codex",
		FirstMessage:     strPtr("review this"),
		MessageCount:     1,
		UserMessageCount: 1,
		FilePath:         strPtr("host:" + path),
		FileSize:         int64Ptr(info.Size()),
		FileMtime:        int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      1,
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "host~codex:abc",
			Ordinal:   0,
			Role:      "user",
			Content:   "review this",
		},
	}))

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open codex fixture for append")
	_, err = f.WriteString(testjsonl.CodexMsgJSON(
		"assistant", "done", "2024-01-01T10:00:02Z",
	) + "\n")
	require.NoError(t, err, "append codex fixture")
	require.NoError(t, f.Close(), "close codex fixture")

	e := withTestSources(&Engine{
		db:       database,
		idPrefix: "host~",
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})

	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	t.Cleanup(res.releaseStaged)
	require.NoError(t, res.err)
	require.Nil(t, res.incremental,
		"stale project metadata must force full parse even when file appended")
	require.Len(t, res.results, 1)
	assert.Equal(t, "agentsview", res.results[0].Session.Project)
}

func TestProcessCodexAppendedStaleProjectCarriesForceReplace(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-06-21T18-59-38-abc.jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"abc",
			"/home/roborev/.roborev/ci-worktrees/agentsview/roborev-ci-28293-3831737461",
			"user",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "run command", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command",
			"call_cmd",
			map[string]any{"cmd": "go test"},
			"2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err, "stat initial codex fixture")

	sess := db.Session{
		ID:               "host~codex:abc",
		Project:          "roborev_ci_28293_3831737461",
		Machine:          "host",
		Agent:            "codex",
		FirstMessage:     strPtr("run command"),
		MessageCount:     2,
		UserMessageCount: 1,
		FilePath:         strPtr("host:" + path),
		FileSize:         int64Ptr(info.Size()),
		FileMtime:        int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      2,
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "host~codex:abc",
			Ordinal:   0,
			Role:      "user",
			Content:   "run command",
		},
		{
			SessionID: "host~codex:abc",
			Ordinal:   1,
			Role:      "assistant",
			ToolCalls: []db.ToolCall{
				{
					ToolUseID: "call_cmd",
					ToolName:  "exec_command",
					InputJSON: `{"cmd":"go test"}`,
				},
			},
		},
	}))

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open codex fixture for append")
	_, err = f.WriteString(testjsonl.CodexFunctionCallOutputJSON(
		"call_cmd", `{"status":"ok"}`, "2024-01-01T10:00:03Z",
	) + "\n")
	require.NoError(t, err, "append codex fixture")
	require.NoError(t, f.Close(), "close codex fixture")

	e := withTestSources(&Engine{
		db:       database,
		idPrefix: "host~",
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
		pathRewriter: func(path string) string {
			return "host:" + path
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})

	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent: parser.AgentCodex,
		Path:  path,
	})
	t.Cleanup(res.releaseStaged)
	require.NoError(t, res.err)
	require.Nil(t, res.incremental,
		"stale project metadata must force full parse even when file appended")
	require.Len(t, res.results, 1)
	assert.Equal(t, "agentsview", res.results[0].Session.Project)
	assert.True(t, res.forceReplace,
		"fallback-triggering appended data must replace existing messages")
}

type incrementalRequestRecorder struct {
	parser.ProviderBase
	request parser.IncrementalRequest
}

func TestStampProviderFileIdentityPreservesProviderSnapshotIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("old snapshot\n"), 0o600))
	oldInfo, err := os.Stat(path)
	require.NoError(t, err)
	oldInode, oldDevice := getFileIdentity(path, oldInfo)

	replacementPath := path + ".replacement"
	require.NoError(t, os.WriteFile(replacementPath, []byte("new pathname\n"), 0o600))
	if runtime.GOOS == "windows" {
		require.NoError(t, os.Remove(path))
	}
	require.NoError(t, os.Rename(replacementPath, path))
	replacementInfo, err := os.Stat(path)
	require.NoError(t, err)
	replacementInode, replacementDevice := getFileIdentity(path, replacementInfo)

	// If the filesystem cannot provide identity, use a provider-owned token so
	// this still proves that an authoritative nonzero result is not erased
	// merely because a later path stat cannot supply an identity.
	authoritativeInode, authoritativeDevice := oldInode, oldDevice
	if authoritativeInode == 0 && authoritativeDevice == 0 {
		authoritativeInode, authoritativeDevice = 101, 202
	}

	provider := &incrementalRequestRecorder{
		Def: parser.AgentDef{Type: parser.AgentCodex},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			IncrementalAppend: parser.CapabilitySupported,
		}},
	}
	results := []parser.ParseResult{
		{Session: parser.ParsedSession{File: parser.FileInfo{
			Path: path, Inode: authoritativeInode, Device: authoritativeDevice,
		}}},
		{Session: parser.ParsedSession{File: parser.FileInfo{Path: path}}},
	}

	(&Engine{}).stampProviderFileIdentity(
		provider,
		parser.SourceRef{Provider: parser.AgentCodex, DisplayPath: path},
		results,
	)

	assert.Equal(t, authoritativeInode, results[0].Session.File.Inode)
	assert.Equal(t, authoritativeDevice, results[0].Session.File.Device)
	assert.Equal(t, replacementInode, results[1].Session.File.Inode)
	assert.Equal(t, replacementDevice, results[1].Session.File.Device)
}

func TestProviderProcessCacheKeyCodexIncludesContentHash(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	file := parser.DiscoveredFile{Path: path, Agent: parser.AgentCodex}
	source := parser.SourceRef{
		Provider:       parser.AgentCodex,
		FingerprintKey: path,
	}

	first := providerProcessCacheKey(file, source, parser.SourceFingerprint{
		Key: path, Hash: "first-content-hash",
	}, parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	})
	second := providerProcessCacheKey(file, source, parser.SourceFingerprint{
		Key: path, Hash: "second-content-hash",
	}, parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	})

	assert.Equal(t, path+"?agent=codex?source_hash=first-content-hash", first)
	assert.Equal(t, path+"?agent=codex?source_hash=second-content-hash", second)
	assert.NotEqual(t, first, second,
		"same-stat content rewrites must not reuse a rowless skip entry")

	traex := providerProcessCacheKey(
		parser.DiscoveredFile{Path: path, Agent: parser.AgentTraeX},
		parser.SourceRef{Provider: parser.AgentTraeX, FingerprintKey: path},
		parser.SourceFingerprint{Key: path, Hash: "first-content-hash"},
		parser.ProviderSyncSemantics{FingerprintHashInCacheKey: true},
	)
	assert.NotEqual(t, first, traex,
		"agents sharing one source path must not share skip state")
}

func TestProviderProcessCacheKeyOmnigentContainerIncludesDataVersion(t *testing.T) {
	t.Parallel()
	container := filepath.Join(t.TempDir(), "chat.db")
	fingerprint := parser.SourceFingerprint{
		Key: container, Hash: "container-content-hash",
	}
	providerSemantics := parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey: true,
	}

	containerKey := providerProcessCacheKey(
		parser.DiscoveredFile{Path: container, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: container,
			DisplayPath: container, FingerprintKey: container,
		},
		fingerprint, providerSemantics,
	)
	memberPath := parser.VirtualSourcePath(container, "conv")
	memberKey := providerProcessCacheKey(
		parser.DiscoveredFile{Path: memberPath, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: memberPath,
			DisplayPath: memberPath, FingerprintKey: memberPath,
		},
		parser.SourceFingerprint{Key: memberPath, Hash: "member-hash"},
		providerSemantics,
	)

	legacy := container + "?agent=omnigent?source_hash=container-content-hash"
	assert.Equal(t,
		legacy+"&data_version="+strconv.Itoa(db.AgentCacheDataVersion(parser.AgentOmnigent)),
		containerKey,
		"whole-container cache identity must include the cache data version",
	)
	assert.Equal(t,
		memberPath+"?agent=omnigent?source_hash=member-hash", memberKey,
		"virtual member cache identity must not carry a data-version suffix")
}

func (p *incrementalRequestRecorder) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, errors.New("unexpected full parse")
}

func (p *incrementalRequestRecorder) ParseIncremental(
	_ context.Context,
	req parser.IncrementalRequest,
) (parser.IncrementalOutcome, parser.IncrementalStatus, error) {
	p.request = req
	return parser.IncrementalOutcome{
		SessionID:     req.SessionID,
		ConsumedBytes: 3,
	}, parser.IncrementalApplied, nil
}

func TestTryProviderIncrementalAppendPassesPersistedSessionID(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := filepath.Join(
		root, "rollout-2024-01-01T00-00-00-abc.jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte("{}\n{}\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)

	const persistedID = "remote~codex:abc"
	_, hash, err := codexResumeHash(path, 0, 3, nil)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               persistedID,
		Project:          "project",
		Machine:          "remote",
		Agent:            string(parser.AgentCodex),
		FirstMessage:     strPtr("hello"),
		MessageCount:     1,
		UserMessageCount: 1,
		FilePath:         strPtr(path),
		FileSize:         int64Ptr(3),
		FileHash:         &hash,
		FileMtime:        int64Ptr(info.ModTime().UnixNano()),
		NextOrdinal:      1,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		persistedID, db.CurrentDataVersion(),
	))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: persistedID,
		Ordinal:   0,
		Role:      "user",
		Content:   "hello",
	}}))

	provider := &incrementalRequestRecorder{
		Def: parser.AgentDef{
			Type:     parser.AgentCodex,
			IDPrefix: "codex:",
		},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			IncrementalAppend: parser.CapabilitySupported,
		}},
	}
	e := &Engine{
		db:       database,
		idPrefix: "remote~",
	}
	source := parser.SourceRef{
		Provider:       parser.AgentCodex,
		DisplayPath:    path,
		FingerprintKey: path,
	}
	result, applied := e.tryProviderIncrementalAppend(
		t.Context(),
		provider,
		source,
		parser.DiscoveredFile{Agent: parser.AgentCodex, Path: path},
		parser.SourceFingerprint{
			Key:     path,
			Size:    info.Size(),
			MTimeNS: info.ModTime().UnixNano(),
		},
		nil, "", nil, nil,
	)

	require.True(t, applied)
	require.NotNil(t, result.incremental)
	assert.Equal(t, persistedID, provider.request.SessionID,
		"provider continuation identity must come from the persisted row")
	assert.Equal(t, persistedID, result.incremental.sessionID)
}

func TestCollectAndBatchPrefixesParserExcludedIDs(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	ctx := t.Context()

	raw := db.Session{
		ID:      "probe",
		Project: "local",
		Machine: "local",
		Agent:   "claude",
	}
	prefixed := db.Session{
		ID:      "host~probe",
		Project: "remote",
		Machine: "host",
		Agent:   "claude",
	}
	require.NoError(t, database.UpsertSession(ctx, raw))
	require.NoError(t, database.UpsertSession(ctx, prefixed))

	results := make(chan syncJob, 1)
	results <- syncJob{
		excludedSessionIDs: []string{"probe"},
		path:               "/remote/probe.jsonl",
	}
	close(results)

	e := &Engine{db: database, idPrefix: "host~"}
	stats := e.collectAndBatch(
		ctx, results, 1, 1, nil, syncWriteDefault,
	)

	assert.Equal(t, []string{"host~probe"}, stats.parserExcludedIDs)
	gotRaw, err := database.GetSession(ctx, "probe")
	require.NoError(t, err, "raw local session lookup")
	assert.NotNil(t, gotRaw, "raw local session must not be deleted")
	gotPrefixed, err := database.GetSession(ctx, "host~probe")
	require.NoError(t, err, "prefixed remote session lookup")
	assert.Nil(t, gotPrefixed, "prefixed remote session should be deleted")
}

func TestCollectAndBatchClearsDanglingParentAfterParserExclusion(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	parentID := "excluded-spawner"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: parentID, Project: "project", Machine: "local", Agent: "claude",
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "child", Project: "project", Machine: "local", Agent: "claude",
		ParentSessionID: &parentID, RelationshipType: "subagent",
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: parentID, Ordinal: 0, Role: "assistant",
		Content: "spawn child", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName: "Task", Category: "Task", SubagentSessionID: "child",
		}},
	}}))

	results := make(chan syncJob, 1)
	results <- syncJob{
		excludedSessionIDs: []string{parentID},
		path:               "/archive/excluded-spawner.jsonl",
	}
	close(results)

	engine := &Engine{db: database}
	stats := engine.collectAndBatch(
		t.Context(), results, 1, 1, nil, syncWriteDefault,
	)

	assert.Zero(t, stats.Failed)
	spawner, err := database.GetSession(t.Context(), parentID)
	require.NoError(t, err)
	assert.Nil(t, spawner, "parser exclusion must delete the spawner")
	child, err := database.GetSession(t.Context(), "child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Nil(t, child.ParentSessionID,
		"bulk exclusion must clear a child parent that no longer exists")
}

func TestCollectAndBatchCompletesPostWriteLinksAfterCancellation(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	for _, session := range []db.Session{
		{ID: "link-parent", Project: "project", Machine: "local", Agent: "zencoder"},
		{ID: "repair-parent", Project: "project", Machine: "local", Agent: "zencoder"},
		{ID: "repair-child", Project: "project", Machine: "local", Agent: "zencoder"},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), session))
	}
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "link-parent", Ordinal: 0, Role: "assistant",
			Content: "spawn link child", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "link-call", ToolName: "Task", Category: "Task",
				SubagentSessionID: "link-child",
			}},
		},
		{
			SessionID: "repair-parent", Ordinal: 0, Role: "assistant",
			Content: "spawn repair child", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "repair-call", ToolName: "Task", Category: "Task",
				SubagentSessionID: "repair-child",
			}},
		},
	}))
	require.NoError(t, database.QueueSubagentParentRepairs(t.Context(), []string{"repair-child"}))

	sourcePath := filepath.Join(t.TempDir(), "link-child.jsonl")
	results := make(chan syncJob, 1)
	results <- syncJob{
		results: []parser.ParseResult{{
			Session: parser.ParsedSession{
				ID: "link-child", Project: "project", Machine: "local",
				Agent: parser.AgentZencoder,
				File:  parser.FileInfo{Path: sourcePath, Size: 1, Mtime: 1},
			},
		}},
		agent: parser.AgentZencoder, path: sourcePath, machine: "local",
	}
	close(results)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stats := engine.collectAndBatchWithOptions(
		ctx, results, 1, 1, nil, syncWriteDefault,
		collectAndBatchOptions{observeResult: func(syncJob) { cancel() }},
	)

	assert.Equal(t, 1, stats.Synced)
	linked, err := database.GetSession(t.Context(), "link-child")
	require.NoError(t, err)
	require.NotNil(t, linked)
	require.NotNil(t, linked.ParentSessionID)
	assert.Equal(t, "link-parent", *linked.ParentSessionID)
	repaired, err := database.GetSession(t.Context(), "repair-child")
	require.NoError(t, err)
	require.NotNil(t, repaired)
	require.NotNil(t, repaired.ParentSessionID)
	assert.Equal(t, "repair-parent", *repaired.ParentSessionID)
	var queued int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT count(*) FROM subagent_parent_repair_queue",
	).Scan(&queued))
	assert.Zero(t, queued)
}

func TestShouldSkipByPathWithRewriter(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)

	// Store a session with rewritten file path.
	sess := db.Session{
		ID:       "host~codex:abc",
		Project:  "test",
		Machine:  "host",
		Agent:    "codex",
		FilePath: strPtr("host:/remote/codex/abc.jsonl"),
		FileSize: int64Ptr(2048),
		FileMtime: int64Ptr(
			int64(1700000000000000000),
		),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	rewriter := func(p string) string {
		return "host:" + p
	}

	// Engine with PathRewriter should find the session.
	e := &Engine{
		db:           database,
		pathRewriter: rewriter,
	}
	got := e.shouldSkipByPath(t.Context(),
		"/remote/codex/abc.jsonl",
		fakeFileInfo{size: 2048, mtime: 1700000000000000000},
	)
	assert.True(t, got, "shouldSkipByPath should return true")

	// Without rewriter, lookup misses.
	e2 := &Engine{db: database}
	got2 := e2.shouldSkipByPath(t.Context(),
		"/remote/codex/abc.jsonl",
		fakeFileInfo{size: 2048, mtime: 1700000000000000000},
	)
	assert.False(t, got2, "shouldSkipByPath without rewriter should return false")
}

// writeAiderHistory writes a two-content-run plus one header-only-run
// history file under a fresh repo dir and returns its path. The header-only
// trailing run produces no session, so a fan-out parse yields two sessions.
func writeAiderHistory(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "myrepo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	path := filepath.Join(repo, aider.AiderHistoryFileName())
	content := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### first prompt  \nanswer one\n" +
		"# aider chat started at 2026-06-09 15:30:00\n" +
		"#### second prompt  \nanswer two\n" +
		"# aider chat started at 2026-06-09 16:45:00\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func newAiderProviderTestEngine(
	database *archivedb.DB,
	path string,
	forceParse bool,
) *Engine {
	root := filepath.Dir(filepath.Dir(path))
	return withTestSources(&Engine{
		db:         database,
		machine:    "local",
		forceParse: forceParse,
		skipCache:  make(map[string]int64),
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentAider: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentAider: {root},
		},
		providerFactories: providerFactoryMap(providers.Factories()),
	})
}

func persistAiderProviderResults(
	t *testing.T,
	database *archivedb.DB,
	results []parser.ParseResult,
	mutate func(index int, session *db.Session, dataVersion *int),
) {
	t.Helper()
	for i, r := range results {
		dataVersion := db.CurrentDataVersion()
		row := db.Session{
			ID:        r.Session.ID,
			Project:   r.Session.Project,
			Machine:   "local",
			Agent:     string(parser.AgentAider),
			FilePath:  strPtr(r.Session.File.Path),
			FileSize:  int64Ptr(r.Session.File.Size),
			FileMtime: int64Ptr(r.Session.File.Mtime),
			FileHash:  strPtr(r.Session.File.Hash),
		}
		if mutate != nil {
			mutate(i, &row, &dataVersion)
		}
		require.NoError(t, database.UpsertSession(t.Context(), row))
		require.NoError(t, database.SetSessionDataVersion(t.Context(), row.ID, dataVersion))
	}
}

// TestProcessFileAiderProviderFanOut verifies the migrated Aider provider, run
// through processFile, fans one history file out into one session per
// content-bearing run under stable "<history>#<idx>" virtual paths and
// force-replaces on parse. An unchanged re-sync drops every already-current run
// (the per-run skip that the legacy aiderFileUnchanged provided, now handled by
// dropUnchangedSharedSQLiteResults), while a forced parse re-emits them all.
func TestProcessFileAiderProviderFanOut(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := writeAiderHistory(t)
	file := parser.DiscoveredFile{Agent: parser.AgentAider, Path: path}

	res := newAiderProviderTestEngine(database, path, false).
		processFile(t.Context(), file)
	require.NoError(t, res.err)
	require.True(t, res.forceReplace,
		"aider fan-out must force-replace stored runs")
	require.Len(t, res.results, 2,
		"two content-bearing runs must each produce a session")
	for _, r := range res.results {
		historyPath, _, ok := parser.ParseAiderVirtualPath(r.Session.File.Path)
		require.True(t, ok, "each run is stored under a virtual run path")
		assert.Equal(t, path, historyPath)
		assert.Equal(t, parser.AgentAider, r.Session.Agent)
	}

	// Persist the parsed runs as current so the unchanged re-sync can drop them.
	persistAiderProviderResults(t, database, res.results, nil)

	again := newAiderProviderTestEngine(database, path, false).
		processFile(t.Context(), file)
	require.NoError(t, again.err)
	assert.Empty(t, again.results,
		"an unchanged aider history must drop every already-current run")

	forced := newAiderProviderTestEngine(database, path, true).
		processFile(t.Context(), file)
	require.NoError(t, forced.err)
	assert.Len(t, forced.results, 2,
		"a forced parse must re-emit every content-bearing run")
}

func TestProcessFileAiderProviderSameMtimeContentChangeIgnoresSkipCache(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	path := writeAiderHistory(t)
	file := parser.DiscoveredFile{Agent: parser.AgentAider, Path: path}

	initial := newAiderProviderTestEngine(database, path, false).
		processFile(t.Context(), file)
	require.NoError(t, initial.err)
	require.Len(t, initial.results, 2)
	persistAiderProviderResults(t, database, initial.results, nil)

	mtime := time.Unix(0, initial.mtime)
	updated := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### first prompt  \nanswer one changed\n" +
		"# aider chat started at 2026-06-09 15:30:00\n" +
		"#### second prompt  \nanswer two changed\n"
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644))
	require.NoError(t, os.Chtimes(path, mtime, mtime))

	engine := newAiderProviderTestEngine(database, path, false)
	engine.cacheSkip(path, initial.mtime)
	after := engine.processFile(t.Context(), file)
	require.NoError(t, after.err)
	assert.False(t, after.skip,
		"a stale mtime-only skip cache entry must not bypass Aider hashing")
	assert.Len(t, after.results, 2,
		"same-mtime content changes must re-emit every Aider run")
}

func TestProcessFileAiderProviderSkipCacheDoesNotHidePartialOrStaleRows(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		mutate    func(index int, session *db.Session, dataVersion *int)
		storeRows func([]parser.ParseResult) []parser.ParseResult
	}{
		{
			name: "missing run row",
			storeRows: func(results []parser.ParseResult) []parser.ParseResult {
				require.Len(t, results, 2)
				return results[:1]
			},
		},
		{
			name: "stale data version",
			mutate: func(_ int, _ *db.Session, dataVersion *int) {
				*dataVersion = db.CurrentDataVersion() - 1
			},
		},
		{
			name: "stale hash",
			mutate: func(_ int, session *db.Session, _ *int) {
				session.FileHash = strPtr("stale-hash")
			},
		},
		{
			name: "stale mtime",
			mutate: func(_ int, session *db.Session, _ *int) {
				session.FileMtime = int64Ptr(1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			path := writeAiderHistory(t)
			file := parser.DiscoveredFile{Agent: parser.AgentAider, Path: path}
			initial := newAiderProviderTestEngine(database, path, false).
				processFile(t.Context(), file)
			require.NoError(t, initial.err)
			require.Len(t, initial.results, 2)

			rows := initial.results
			if tt.storeRows != nil {
				rows = tt.storeRows(rows)
			}
			persistAiderProviderResults(t, database, rows, tt.mutate)

			engine := newAiderProviderTestEngine(database, path, false)
			engine.cacheSkip(path, initial.mtime)
			after := engine.processFile(t.Context(), file)
			require.NoError(t, after.err)
			assert.False(t, after.skip,
				"a generic skip cache entry must not hide %s", tt.name)
			assert.NotEmpty(t, after.results)
		})
	}
}

func TestFindSourceFileProviderAuthoritativePrefersProviderOverStoredPath(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	stalePath := filepath.Join(root, "stale.jsonl")
	currentPath := filepath.Join(root, "current.jsonl")
	require.NoError(t, os.WriteFile(stalePath, []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(currentPath, []byte("{}\n"), 0o644))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:       "cowork:lookup",
		Project:  "project",
		Machine:  "local",
		Agent:    string(parser.AgentCowork),
		FilePath: strPtr(stalePath),
	}))

	provider := &lookupSourceProvider{
		Def: parser.AgentDef{
			Type:        parser.AgentCowork,
			DisplayName: "Cowork",
			IDPrefix:    "cowork:",
			FileBased:   true,
		},
		Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{
				FindSource: parser.CapabilitySupported,
			},
		},
		source: parser.SourceRef{
			Provider:       parser.AgentCowork,
			Key:            currentPath,
			DisplayPath:    currentPath,
			FingerprintKey: currentPath,
		},
	}
	engine := withTestSources(&Engine{
		db: database,
		providerMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentCowork: {root},
		},
		providerFactories: providerFactoryMap([]parser.ProviderFactory{
			lookupSourceFactory{provider: provider},
		}),
	})

	got := engine.FindSourceFile(t.Context(), "cowork:lookup")

	assert.Equal(t, currentPath, got)
	require.Len(t, provider.findRequests, 1)
	assert.Equal(t, "lookup", provider.findRequests[0].RawSessionID)
	assert.Equal(t, "cowork:lookup", provider.findRequests[0].FullSessionID)
	assert.Equal(t, stalePath, provider.findRequests[0].StoredFilePath)
	assert.Equal(t, stalePath, provider.findRequests[0].FingerprintKey)
	assert.True(t, provider.findRequests[0].RequireFreshSource)
}

// TestStripVirtualSourceSuffixAider verifies that an aider
// <history>#<runIdx> virtual path strips back to its physical history file,
// so parse-diff missing-run and parse-error reporting keys on the on-disk
// file rather than the run-scoped virtual path.
func TestStripVirtualSourceSuffixAider(t *testing.T) {
	t.Parallel()
	historyPath := "/home/user/myrepo/" + aider.AiderHistoryFileName()
	virtual := aider.AiderVirtualPath(historyPath, 3)
	assert.Equal(t, historyPath, stripVirtualSourceSuffix(virtual),
		"the run-index suffix must strip to the physical history path")
}

type lookupSourceFactory struct {
	provider *lookupSourceProvider
}

func (f lookupSourceFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f lookupSourceFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

type lookupSourceScopedProvider struct {
	*lookupSourceProvider
	scopes parser.ProviderBase
}

func (p lookupSourceScopedProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	return p.scopes.ResolveReconciliationScopes(ctx, req)
}

func (f lookupSourceFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return lookupSourceScopedProvider{
		lookupSourceProvider: f.provider,
		scopes:               perCallScopeProviderBase(f.provider.ProviderBase, cfg),
	}
}

type lookupSourceProvider struct {
	parser.ProviderBase
	source       parser.SourceRef
	findRequests []parser.FindSourceRequest
}

func (p *lookupSourceProvider) FindSource(
	_ context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	p.findRequests = append(p.findRequests, req)
	return p.source, true, nil
}

func (p *lookupSourceProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func TestOpenCodeLegacyArchiveLooksIncomplete(t *testing.T) {
	stored := []db.Message{
		{
			Ordinal:          1,
			Role:             "assistant",
			ContentLength:    100,
			HasOutputTokens:  true,
			OutputTokens:     200,
			HasContextTokens: true,
			ContextTokens:    400,
			ToolCalls:        []db.ToolCall{{ToolName: "Read"}},
			HasThinking:      true,
		},
	}

	t.Run("extra parsed messages still preserve incomplete prefix", func(t *testing.T) {
		parsed := []db.Message{
			{
				Ordinal:          1,
				Role:             "assistant",
				ContentLength:    50,
				HasOutputTokens:  false,
				HasContextTokens: false,
				ToolCalls:        nil,
				HasThinking:      false,
			},
			{
				Ordinal:       2,
				Role:          "assistant",
				ContentLength: 25,
			},
		}

		require.True(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"want incomplete archive detection")
	})

	t.Run("extra parsed messages with complete prefix do not preserve", func(t *testing.T) {
		parsed := []db.Message{
			{
				Ordinal:          1,
				Role:             "assistant",
				ContentLength:    100,
				HasOutputTokens:  true,
				OutputTokens:     200,
				HasContextTokens: true,
				ContextTokens:    400,
				ToolCalls:        []db.ToolCall{{ToolName: "Read"}},
				HasThinking:      true,
			},
			{
				Ordinal:       2,
				Role:          "assistant",
				ContentLength: 25,
			},
		}

		require.False(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"got incomplete archive detection, want false")
	})

	t.Run("stripped control bytes cannot pad parsed content", func(t *testing.T) {
		stored := []db.Message{
			{
				Ordinal:       1,
				Role:          "assistant",
				Content:       "complete archived content",
				ContentLength: len("complete archived content"),
			},
		}
		parsed := []db.Message{
			{
				Ordinal:       1,
				Role:          "assistant",
				Content:       "short" + strings.Repeat("\x00", 20),
				ContentLength: len("complete archived content"),
			},
		}

		require.True(t, openCodeLegacyArchiveLooksIncomplete(parsed, stored),
			"want sanitized parsed content to preserve complete archive")
	})
}

func TestOpenCodeUsageOnlyArchiveLooksIncomplete(t *testing.T) {
	t.Parallel()
	t.Run("sparse stored ordinals detect a missing usage row", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{
			{Ordinal: 1, Role: "assistant", Model: "model-a"},
			{
				Ordinal: 3, Role: "assistant", Model: "model-a",
				TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
			},
		}
		parsed := []db.Message{
			{Ordinal: 0, Role: "user"},
			{Ordinal: 1, Role: "assistant", Model: "model-a"},
		}

		require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"a different row count cannot hide a missing stored ordinal")
	})

	t.Run("stored usage counters cannot regress", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{{
			Ordinal: 3, Role: "assistant", Model: "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}
		parsed := []db.Message{{
			Ordinal: 3, Role: "assistant", Model: "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":20}`),
		}}

		require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"a partial token payload cannot replace complete stored usage")
	})

	t.Run("stable source identity survives ordinal shifts", func(t *testing.T) {
		t.Parallel()
		stored := []db.Message{{
			Ordinal: 1, Role: "assistant", SourceUUID: "message-a",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}
		parsed := []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-a",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}}

		require.False(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
			"the same complete source row may move when an earlier row disappears")
	})
}

func TestVisualStudioCopilotArchiveDecisionMergesNewRowsWithArchiveOnlyRows(t *testing.T) {
	t.Parallel()
	stored := []db.Message{
		{
			Ordinal:       0,
			Role:          "assistant",
			Content:       "Run command: dotnet build",
			ContentLength: len("Run command: dotnet build"),
			Timestamp:     "2026-06-12T19:46:40Z",
		},
		{
			Ordinal:       1,
			Role:          "user",
			Content:       "Archived prompt.",
			ContentLength: len("Archived prompt."),
			Timestamp:     "2026-06-12T19:47:00Z",
		},
	}
	parsed := []db.Message{
		{
			Ordinal:       0,
			Role:          "assistant",
			Content:       "Run command: dotnet build",
			ContentLength: len("Run command: dotnet build"),
			Timestamp:     "2026-06-12T19:46:40Z",
		},
		{
			Ordinal:       1,
			Role:          "user",
			Content:       "New follow-up.",
			ContentLength: len("New follow-up."),
			Timestamp:     "2026-06-12T19:47:20Z",
		},
	}

	decision := visualStudioCopilotArchiveDecision(parsed, stored)

	require.False(t, decision.preserve)
	require.Len(t, decision.merged, 3)
	assert.Equal(t, "Run command: dotnet build", decision.merged[0].Content)
	assert.Equal(t, "Archived prompt.", decision.merged[1].Content)
	assert.Equal(t, "New follow-up.", decision.merged[2].Content)
	for i, msg := range decision.merged {
		assert.Equal(t, i, msg.Ordinal)
	}
}

// TestPrepareSessionWriteReclampsMessageDerivedTokenTotals proves the full
// write path does not strand a corrupt per-message token value in the session
// aggregates. A message with an implausible OutputTokens/ContextTokens is
// clamped to maxPlausibleTokens in its row, so the message-derived session
// totals must be re-derived from the clamped rows -- while a legitimately
// large sum over many messages (above the per-message bound) is preserved.
func TestPrepareSessionWriteReclampsMessageDerivedTokenTotals(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{Machine: "test-machine"})
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	msgs := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleAssistant, Content: "a",
			ContentLength: 1, Timestamp: ts,
			OutputTokens: 1_000_000, HasOutputTokens: true,
			ContextTokens: 1_500_000, HasContextTokens: true,
		},
		{
			Ordinal: 1, Role: parser.RoleAssistant, Content: "b",
			ContentLength: 1, Timestamp: ts.Add(time.Second),
			OutputTokens: 1_500_000, HasOutputTokens: true,
			ContextTokens: 1_000_000, HasContextTokens: true,
		},
		{
			Ordinal: 2, Role: parser.RoleAssistant, Content: "c",
			ContentLength: 1, Timestamp: ts.Add(2 * time.Second),
			// Corrupt: both counts are far above maxPlausibleTokens and
			// will be clamped to it in the stored row.
			OutputTokens: 999_999_999, HasOutputTokens: true,
			ContextTokens: 999_999_999, HasContextTokens: true,
		},
	}

	newSess := func() parser.ParsedSession {
		return parser.ParsedSession{
			ID: "tok-session", Project: "proj", Machine: "test-machine",
			Agent: parser.AgentClaude, StartedAt: ts,
			EndedAt: ts.Add(time.Minute), MessageCount: len(msgs),
			File: parser.FileInfo{
				Path: "/tmp/tok.jsonl", Size: 10, Mtime: ts.UnixNano(),
			},
		}
	}

	// Message-derived totals (the parser accumulated them via
	// AccumulateMessageTokenUsage): sum of output and peak context, raw.
	sess := newSess()
	sess.TotalOutputTokens = 1_000_000 + 1_500_000 + 999_999_999
	sess.HasTotalOutputTokens = true
	sess.PeakContextTokens = 999_999_999
	sess.HasPeakContextTokens = true

	prepared, dbMsgs, verdict := e.prepareSessionWrite(
		pendingWrite{sess: sess, msgs: msgs}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	require.Len(t, dbMsgs, 3)

	// The corrupt message row is clamped to the per-message bound.
	assert.Equal(t, maxPlausibleTokens, dbMsgs[2].OutputTokens,
		"corrupt message OutputTokens clamped")
	assert.Equal(t, maxPlausibleTokens, dbMsgs[2].ContextTokens,
		"corrupt message ContextTokens clamped")
	// The session total is re-derived from the clamped rows: a legitimately
	// large sum (above maxPlausibleTokens) survives, the corrupt value does
	// not pollute it.
	assert.Equal(t, 1_000_000+1_500_000+maxPlausibleTokens,
		prepared.TotalOutputTokens,
		"message-derived total re-derived from clamped rows")
	assert.Equal(t, maxPlausibleTokens, prepared.PeakContextTokens,
		"message-derived peak re-derived from clamped rows")

	// Summary-derived totals (agents like Warp/Vibe set the session totals
	// directly, not from per-message rows) must survive the per-message
	// clamp untouched: they do not match the message-derived values.
	const summaryTotal = 4_242_424
	const summaryPeak = 3_333_333
	summarySess := newSess()
	summarySess.TotalOutputTokens = summaryTotal
	summarySess.HasTotalOutputTokens = true
	summarySess.PeakContextTokens = summaryPeak
	summarySess.HasPeakContextTokens = true

	preparedSummary, _, verdict := e.prepareSessionWrite(
		pendingWrite{sess: summarySess, msgs: msgs}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	assert.Equal(t, summaryTotal, preparedSummary.TotalOutputTokens,
		"summary-derived total left untouched by per-message clamp")
	assert.Equal(t, summaryPeak, preparedSummary.PeakContextTokens,
		"summary-derived peak left untouched by per-message clamp")
}

// TestPrepareSessionWriteReclampsEventDerivedTokenTotals covers the
// usage-event-derived case (VS Code Copilot accumulates session totals from
// per-turn usage events, not per-message rows). A corrupt usage event is
// clamped in its usage_events row, so the event-derived session aggregates
// must be re-derived from the clamped events rather than left at the raw
// inflated value.
func TestPrepareSessionWriteReclampsEventDerivedTokenTotals(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{Machine: "test-machine"})
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Per-message rows carry no tokens; the tokens live in usage events.
	msgs := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleUser, Content: "q",
			ContentLength: 1, Timestamp: ts,
		},
		{
			Ordinal: 1, Role: parser.RoleAssistant, Content: "a",
			ContentLength: 1, Timestamp: ts.Add(time.Second),
		},
	}
	events := []parser.ParsedUsageEvent{
		{OutputTokens: 1_000_000, InputTokens: 1_500_000},
		{OutputTokens: 1_500_000, InputTokens: 1_000_000},
		// Corrupt event: both counts are clamped in the usage_events row.
		{OutputTokens: 999_999_999, InputTokens: 999_999_999},
	}
	sess := parser.ParsedSession{
		ID: "evt-session", Project: "proj", Machine: "test-machine",
		Agent: parser.AgentVSCodeCopilot, StartedAt: ts,
		EndedAt: ts.Add(time.Minute), MessageCount: len(msgs),
		File: parser.FileInfo{
			Path: "/tmp/evt.json", Size: 10, Mtime: ts.UnixNano(),
		},
		// Event-derived aggregates, raw (as the parser accumulates them):
		// sum of event output tokens, peak of event input tokens.
		TotalOutputTokens:    1_000_000 + 1_500_000 + 999_999_999,
		HasTotalOutputTokens: true,
		PeakContextTokens:    999_999_999,
		HasPeakContextTokens: true,
	}

	prepared, _, verdict := e.prepareSessionWrite(
		pendingWrite{sess: sess, msgs: msgs, usageEvents: events}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	assert.Equal(t, 1_000_000+1_500_000+maxPlausibleTokens,
		prepared.TotalOutputTokens,
		"event-derived total re-derived from clamped usage events")
	assert.Equal(t, maxPlausibleTokens, prepared.PeakContextTokens,
		"event-derived peak re-derived from clamped usage events")
}

func TestPrepareSessionWritePreservesSummaryUsageEventTokenTotals(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{Machine: "test-machine"})
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	rawTotal := maxPlausibleTokens + 500_000
	rawPeak := maxPlausibleTokens + 250_000
	msgs := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleUser, Content: "q",
			ContentLength: 1, Timestamp: ts,
		},
		{
			Ordinal: 1, Role: parser.RoleAssistant, Content: "a",
			ContentLength: 1, Timestamp: ts.Add(time.Second),
		},
	}
	events := []parser.ParsedUsageEvent{{
		Source:       "session",
		Model:        "claude-sonnet-4",
		InputTokens:  rawPeak,
		OutputTokens: rawTotal,
	}}
	sess := parser.ParsedSession{
		ID: "summary-event-session", Project: "proj", Machine: "test-machine",
		Agent: parser.AgentHermes, StartedAt: ts,
		EndedAt: ts.Add(time.Minute), MessageCount: len(msgs),
		File: parser.FileInfo{
			Path: "/tmp/summary.json", Size: 10, Mtime: ts.UnixNano(),
		},
		TotalOutputTokens:    rawTotal,
		HasTotalOutputTokens: true,
		PeakContextTokens:    rawPeak,
		HasPeakContextTokens: true,
	}

	prepared, _, verdict := e.prepareSessionWrite(
		pendingWrite{sess: sess, msgs: msgs, usageEvents: events}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	assert.Equal(t, rawTotal, prepared.TotalOutputTokens,
		"session-summary usage event must not make the session aggregate event-derived")
	assert.Equal(t, rawPeak, prepared.PeakContextTokens,
		"summary-derived peak context must survive the per-row event clamp")
}

// TestPrepareSessionWriteReclampsEventDerivedCacheContext covers an
// event-derived peak context that, like the parser-side rollup, sums input and
// cache tokens. A corrupt cache value is clamped per-component in its
// usage_events row, so the event-derived peak must be re-derived from the
// clamped components rather than left at the raw inflated value.
func TestPrepareSessionWriteReclampsEventDerivedCacheContext(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{Machine: "test-machine"})
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	msgs := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleUser, Content: "q",
			ContentLength: 1, Timestamp: ts,
		},
		{
			Ordinal: 1, Role: parser.RoleAssistant, Content: "a",
			ContentLength: 1, Timestamp: ts.Add(time.Second),
		},
	}
	// Per-event context = input + cache-creation + cache-read.
	events := []parser.ParsedUsageEvent{
		{OutputTokens: 100_000, InputTokens: 1_000_000, CacheReadInputTokens: 500_000},
		{OutputTokens: 100_000, InputTokens: 800_000, CacheCreationInputTokens: 200_000},
		// Corrupt event: each component is clamped to maxPlausibleTokens.
		{
			OutputTokens: 999_999_999, InputTokens: 999_999_999,
			CacheReadInputTokens: 999_999_999,
		},
	}
	rawTotal := 100_000 + 100_000 + 999_999_999
	rawPeak := 999_999_999 + 999_999_999 // the corrupt event's input+cache
	sess := parser.ParsedSession{
		ID: "evt-cache-session", Project: "proj", Machine: "test-machine",
		Agent: parser.AgentVSCodeCopilot, StartedAt: ts,
		EndedAt: ts.Add(time.Minute), MessageCount: len(msgs),
		File: parser.FileInfo{
			Path: "/tmp/evtcache.json", Size: 10, Mtime: ts.UnixNano(),
		},
		TotalOutputTokens:    rawTotal,
		HasTotalOutputTokens: true,
		PeakContextTokens:    rawPeak,
		HasPeakContextTokens: true,
	}

	prepared, _, verdict := e.prepareSessionWrite(
		pendingWrite{sess: sess, msgs: msgs, usageEvents: events}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	assert.Equal(t, 100_000+100_000+maxPlausibleTokens,
		prepared.TotalOutputTokens,
		"event-derived total re-derived from clamped output tokens")
	// Peak = the corrupt event's input + cache-read, each clamped to the
	// per-row bound: 2M + 2M. The sum is not clamped to the per-row bound.
	assert.Equal(t, maxPlausibleTokens+maxPlausibleTokens,
		prepared.PeakContextTokens,
		"event-derived peak re-derived from clamped input+cache components")
}

// TestPrepareSessionWriteReclampsEventDerivedMixedSignTokens covers the
// parser rollup semantics shared with parser.UsageEventTokenAggregate: only
// positive output is summed and only positive context contributes to the peak.
// A mix of a negative (corrupt) event and an over-bound event must still be
// recognized as event-derived and re-derived from the clamped rows.
func TestPrepareSessionWriteReclampsEventDerivedMixedSignTokens(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{Machine: "test-machine"})
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	msgs := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleUser, Content: "q",
			ContentLength: 1, Timestamp: ts,
		},
		{
			Ordinal: 1, Role: parser.RoleAssistant, Content: "a",
			ContentLength: 1, Timestamp: ts.Add(time.Second),
		},
	}
	events := []parser.ParsedUsageEvent{
		{OutputTokens: 1_000_000, InputTokens: 1_500_000},
		// Corrupt negative event: excluded from the positive-only rollup.
		{OutputTokens: -5, InputTokens: -10},
		// Over-bound event: clamped to the per-row cap.
		{OutputTokens: 999_999_999, InputTokens: 999_999_999},
	}
	// Raw rollup (positive-only): output 1M + 999,999,999; peak context
	// max(1.5M, 999,999,999).
	rawTotal := 1_000_000 + 999_999_999
	rawPeak := 999_999_999
	sess := parser.ParsedSession{
		ID: "evt-mixed-session", Project: "proj", Machine: "test-machine",
		Agent: parser.AgentVSCodeCopilot, StartedAt: ts,
		EndedAt: ts.Add(time.Minute), MessageCount: len(msgs),
		File: parser.FileInfo{
			Path: "/tmp/evtmixed.json", Size: 10, Mtime: ts.UnixNano(),
		},
		TotalOutputTokens:    rawTotal,
		HasTotalOutputTokens: true,
		PeakContextTokens:    rawPeak,
		HasPeakContextTokens: true,
	}

	prepared, _, verdict := e.prepareSessionWrite(
		pendingWrite{sess: sess, msgs: msgs, usageEvents: events}, nil,
	)
	require.Equal(t, sessionWriteOK, verdict)
	// Negative output floors to 0 (dropped); over-bound output clamps to 2M.
	assert.Equal(t, 1_000_000+maxPlausibleTokens, prepared.TotalOutputTokens,
		"negative event excluded, over-bound event clamped in event total")
	assert.Equal(t, maxPlausibleTokens, prepared.PeakContextTokens,
		"event peak re-derived from clamped positive context")
}

// TestVisualStudioCopilotArchiveCompareUsesSanitizedParsed guards against a
// truncated reparse padded with control bytes bypassing archive preservation.
// Stored rows are sanitized and length-adjusted on write, so the reconcile must
// measure the parsed side the same way rather than against its raw length.
func TestVisualStudioCopilotArchiveCompareUsesSanitizedParsed(t *testing.T) {
	t.Parallel()
	stored := db.Message{
		Role:          "assistant",
		Content:       "complete answer",
		ContentLength: len("complete answer"),
	}
	// Genuinely truncated content ("trunc"), padded with BEL control bytes so
	// the RAW length (25) exceeds the stored length (15); sanitized it is 5.
	raw := "trunc" + strings.Repeat("\x07", 20)
	require.Greater(t, len(raw), stored.ContentLength,
		"raw length must look long enough to expose the bug")
	truncated := db.Message{Role: "assistant", Content: raw, ContentLength: len(raw)}

	assert.True(t, visualStudioCopilotMessageLooksIncomplete(truncated, stored),
		"truncated reparse padded with control bytes must be incomplete")

	// A reparse that differs only by stripped control bytes is neither
	// incomplete nor an archive update: "complete\x07 answer" sanitizes to the
	// stored "complete answer".
	withControl := db.Message{
		Role:          "assistant",
		Content:       "complete\x07 answer",
		ContentLength: len("complete\x07 answer"),
	}
	assert.False(t, visualStudioCopilotMessageLooksIncomplete(withControl, stored),
		"stripped-control reparse of equal text is not incomplete")
	assert.False(t, visualStudioCopilotMessageHasArchiveUpdate(withControl, stored),
		"stripped-control reparse of equal text is not an archive update")
}

func TestVisualStudioCopilotArchiveDecisionMatchesTimestampShiftedToolCall(t *testing.T) {
	t.Parallel()
	stored := []db.Message{
		{
			Ordinal:       0,
			Role:          "assistant",
			Content:       "Run command: dotnet build",
			ContentLength: len("Run command: dotnet build"),
			Timestamp:     "2026-06-12T19:46:40Z",
			ToolCalls: []db.ToolCall{{
				ToolName:  "run_command_in_terminal",
				ToolUseID: "call_build",
			}},
		},
		{
			Ordinal:       1,
			Role:          "user",
			Content:       "Archived prompt.",
			ContentLength: len("Archived prompt."),
			Timestamp:     "2026-06-12T19:47:00Z",
		},
	}
	parsed := []db.Message{{
		Ordinal:       0,
		Role:          "assistant",
		Content:       "Run command: dotnet build",
		ContentLength: len("Run command: dotnet build"),
		Timestamp:     "2026-06-12T19:47:40Z",
		ToolCalls: []db.ToolCall{{
			ToolName:  "run_command_in_terminal",
			ToolUseID: "call_build",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID:     "call_build",
				Source:        "visualstudio-copilot",
				Status:        "completed",
				Content:       "Build succeeded.",
				ContentLength: len("Build succeeded."),
			}},
		}},
	}}

	decision := visualStudioCopilotArchiveDecision(parsed, stored)

	require.False(t, decision.preserve)
	require.Len(t, decision.merged, 2)
	assert.Equal(t, "Run command: dotnet build", decision.merged[0].Content)
	assert.Equal(t, "2026-06-12T19:46:40Z", decision.merged[0].Timestamp,
		"fallback merge should preserve the archived transcript anchor")
	require.Len(t, decision.merged[0].ToolCalls, 1)
	require.Len(t, decision.merged[0].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "Build succeeded.",
		decision.merged[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "Archived prompt.", decision.merged[1].Content)
}

func TestVisualStudioCopilotArchiveDecisionMergesOnlyTimestampShiftedToolCall(t *testing.T) {
	t.Parallel()
	stored := []db.Message{{
		Ordinal:       0,
		Role:          "assistant",
		Content:       "Run command: dotnet build",
		ContentLength: len("Run command: dotnet build"),
		Timestamp:     "2026-06-12T19:46:40Z",
		ToolCalls: []db.ToolCall{{
			ToolName:  "run_command_in_terminal",
			ToolUseID: "call_build",
		}},
	}}
	parsed := []db.Message{{
		Ordinal:       0,
		Role:          "assistant",
		Content:       "Run command: dotnet build",
		ContentLength: len("Run command: dotnet build"),
		Timestamp:     "2026-06-12T19:47:40Z",
		ToolCalls: []db.ToolCall{{
			ToolName:  "run_command_in_terminal",
			ToolUseID: "call_build",
		}},
	}}

	decision := visualStudioCopilotArchiveDecision(parsed, stored)

	require.False(t, decision.preserve)
	require.Len(t, decision.merged, 1)
	assert.Equal(t, "2026-06-12T19:46:40Z", decision.merged[0].Timestamp)
}

func TestVisualStudioCopilotArchiveDecisionMatchesTimestampShiftedUserPrompt(t *testing.T) {
	t.Parallel()
	stored := []db.Message{
		{
			Ordinal:       0,
			Role:          "user",
			Content:       "Archived prompt.",
			ContentLength: len("Archived prompt."),
			Timestamp:     "2026-06-12T19:46:40Z",
		},
		{
			Ordinal:       1,
			Role:          "assistant",
			Content:       "Archived answer.",
			ContentLength: len("Archived answer."),
			Timestamp:     "2026-06-12T19:47:00Z",
		},
	}
	parsed := []db.Message{{
		Ordinal:       0,
		Role:          "user",
		Content:       "Archived prompt.",
		ContentLength: len("Archived prompt."),
		Timestamp:     "2026-06-12T19:47:40Z",
	}}

	decision := visualStudioCopilotArchiveDecision(parsed, stored)

	require.False(t, decision.preserve)
	require.Len(t, decision.merged, 2)
	assert.Equal(t, "Archived prompt.", decision.merged[0].Content)
	assert.Equal(t, "2026-06-12T19:46:40Z", decision.merged[0].Timestamp)
	assert.Equal(t, "Archived answer.", decision.merged[1].Content)
}

// fakeEmitter records scopes passed to Emit. Thread-safe so it
// can be called from engine goroutines under test.
type fakeEmitter struct {
	mu     gosync.Mutex
	scopes []string
}

func (f *fakeEmitter) Emit(scope string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopes = append(f.scopes, scope)
}

func (f *fakeEmitter) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.scopes))
	copy(out, f.scopes)
	return out
}

// engineFixture bundles a *archivedb.DB, a Claude directory, and an
// *Engine for emitter tests. The engine is rebuilt by
// engineWithEmitter so tests can swap emitters in.
type engineFixture struct {
	db        *archivedb.DB
	claudeDir string
	engine    *Engine
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	fx := &engineFixture{
		db:        openTestDB(t),
		claudeDir: t.TempDir(),
	}
	fx.engineWithEmitter(t.Context(), nil)
	return fx
}

// engineWithEmitter builds a new *Engine wired to the fixture's
// db and claude dir, using em as the Emitter (nil for no
// emitter).
func (fx *engineFixture) engineWithEmitter(ctx context.Context, em Emitter) {
	fx.engine = NewEngine(ctx, fx.db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
		Machine: "local",
		Emitter: em,
	})
}

// writeClaudeSession writes a minimal single-user-message
// Claude JSONL file under <claudeDir>/<proj>/<filename> and
// returns the full path. The session ID derived by the parser
// is the filename with .jsonl stripped.
func (fx *engineFixture) writeClaudeSession(
	t *testing.T, proj, filename, firstMessage string,
) string {
	t.Helper()
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", firstMessage).
		String()
	path := filepath.Join(fx.claudeDir, proj, filename)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// appendClaudeMessage appends a single user message to the
// existing JSONL file so that SyncSingleSession has new data
// to ingest.
func (fx *engineFixture) appendClaudeMessage(
	t *testing.T, path, message string,
) {
	t.Helper()
	line := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:05Z", message).
		String()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "OpenFile")
	defer f.Close()
	_, err = f.WriteString(line)
	require.NoError(t, err, "WriteString")
}

// sessionIDFor returns the session ID the engine uses for the
// given Claude JSONL file. For Claude sessions the ID is the
// filename stem (no .jsonl suffix).
func (fx *engineFixture) sessionIDFor(
	t *testing.T, path string,
) string {
	t.Helper()
	return filepath.Base(path[:len(path)-len(".jsonl")])
}

func TestEngine_SyncAllEmitsWhenSessionsChange(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)

	fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")
	stats := fx.engine.SyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced, "expected Synced > 0")
	got := em.got()
	require.Len(t, got, 1, "expected 1 emission, got %v", got)
	assert.Equal(t, "sessions", got[0], "SyncAll scope")
}

func TestEngine_SyncAllDoesNotEmitOnEmptyRun(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)

	// No session files — sync finds nothing.
	stats := fx.engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Synced)
	assert.Empty(t, em.got(), "expected no emissions")
}

func TestEngine_ReconcileWatchRootsClearsCurrentProgress(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")

	err := fx.engine.ReconcileWatchRoots(
		t.Context(), []string{fx.claudeDir}, false,
	)

	require.NoError(t, err)
	_, active := fx.engine.CurrentProgress()
	assert.False(t, active,
		"completed reconciliation must not leave the daemon reporting an active sync")
}

func requireStalledCurrentProgress(t *testing.T, engine *Engine) Progress {
	t.Helper()
	synctest.Sleep(time.Millisecond)
	progress, active := engine.CurrentProgress()
	require.True(t, active, "active progress did not age into the stalled state")
	require.True(t, progress.Stalled,
		"active progress did not age into the stalled state")
	return progress
}

func TestEngine_ReconcileWatchRootsReportsProgressBeforeDiscoveryReturns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "blocked-discovery"
		root := t.TempDir()
		started := make(chan struct{}, 1)
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		provider := &directStreamingProvider{
			Def: parser.AgentDef{Type: agent, FileBased: true},
			Caps: parser.Capabilities{Source: parser.SourceCapabilities{
				DiscoverSources:    parser.CapabilitySupported,
				StreamingDiscovery: parser.CapabilitySupported,
				WatchSources:       parser.CapabilitySupported,
			}},
			discoverStarted: started,
			discoverRelease: release,
		}
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
			AgentDirs:          map[parser.AgentType][]string{agent: {root}},
			Machine:            "local",
			ProgressStallAfter: time.Nanosecond,
			ProviderFactories: []parser.ProviderFactory{
				directStreamingFactory{provider: provider},
			},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				agent: parser.ProviderMigrationProviderAuthoritative,
			},
		})
		t.Cleanup(engine.Close)
		done := make(chan error, 1)
		go func() {
			done <- engine.ReconcileWatchRoots(t.Context(), []string{root}, false)
		}()
		synctest.Wait()
		select {
		case <-started:
		default:
			require.FailNow(t, "reconciliation did not enter discovery")
		}

		progress := requireStalledCurrentProgress(t, engine)
		assert.Equal(t, PhaseDiscovering, progress.Phase)

		release <- struct{}{}
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "reconciliation did not finish after discovery resumed")
		}
	})
}

func TestEngine_SyncPathsReportsProgressBeforeChangedPathStatReturns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newEngineFixture(t)
		path := fx.writeClaudeSession(t, "proj", "blocked-stat.jsonl", "hello")
		fx.engine.progressStallAfter = time.Nanosecond
		started := make(chan struct{}, 1)
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		realLstat := fx.engine.lstat
		var calls atomic.Int32
		fx.engine.lstat = func(got string) (os.FileInfo, error) {
			if calls.Add(1) == 1 {
				assert.Equal(t, path, got)
				started <- struct{}{}
				<-release
			}
			return realLstat(got)
		}
		done := make(chan error, 1)
		go func() {
			done <- fx.engine.SyncPathsContext(t.Context(), []string{path})
		}()
		synctest.Wait()
		select {
		case <-started:
		default:
			require.FailNow(t, "changed-path sync did not enter source stat")
		}

		progress := requireStalledCurrentProgress(t, fx.engine)
		assert.Equal(t, PhaseDiscovering, progress.Phase)

		release <- struct{}{}
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "changed-path sync did not finish after stat resumed")
		}
		_, active := fx.engine.CurrentProgress()
		assert.False(t, active)
	})
}

func TestEngine_CoordinatedSyncClearsProgressBeforePostSyncWork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(*Engine, func() error) error
	}{
		{
			name: "sync then run",
			run: func(engine *Engine, work func() error) error {
				_, err := engine.SyncThenRun(
					t.Context(), false, nil, func(bool) error { return work() },
				)
				return err
			},
		},
		{
			name: "sync then run with rebuild",
			run: func(engine *Engine, work func() error) error {
				_, err := engine.SyncThenRunWithRebuild(
					t.Context(), false, nil,
					func() (RebuildOptions, RebuildCleanup, error) {
						return RebuildOptions{}, nil, nil
					},
					nil,
					func(bool, bool) error { return work() },
				)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newEngineFixture(t)
			fx.writeClaudeSession(t, "proj", "post-sync.jsonl", "hello")
			workCalled := false

			err := tt.run(fx.engine, func() error {
				workCalled = true
				_, active := fx.engine.CurrentProgress()
				assert.False(t, active,
					"post-sync work must not inherit completed sync progress")
				return nil
			})

			require.NoError(t, err)
			assert.True(t, workCalled)
		})
	}
}

func TestEngine_TryRunExclusiveRejectsBusySyncWithoutRunningWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		entered := make(chan struct{})
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		done := make(chan error, 1)
		go func() {
			done <- engine.RunExclusive(func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		synctest.Wait()
		select {
		case <-entered:
		default:
			require.FailNow(t, "first exclusive sync did not acquire the lock")
		}

		workRan := false
		err := engine.TryRunExclusive(func() error {
			workRan = true
			return nil
		})

		require.ErrorIs(t, err, ErrSyncInProgress)
		assert.False(t, workRan)
		release <- struct{}{}
		require.NoError(t, <-done)
	})
}

func TestEngine_ZeroSyncedSuccessfulResyncEmits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(*testing.T, *Engine) (SyncStats, error)
	}{
		{
			name: "direct resync",
			run: func(_ *testing.T, engine *Engine) (SyncStats, error) {
				return engine.ResyncAll(t.Context(), nil), nil
			},
		},
		{
			name: "direct resync with options",
			run: func(_ *testing.T, engine *Engine) (SyncStats, error) {
				return engine.ResyncAllWithOptions(
					t.Context(), nil, RebuildOptions{},
				)
			},
		},
		{
			name: "coordinated full sync",
			run: func(t *testing.T, engine *Engine) (SyncStats, error) {
				t.Helper()

				return engine.SyncThenRun(
					t.Context(), true, nil,
					func(forceFull bool) error {
						assert.True(t, forceFull)
						return nil
					},
				)
			},
		},
		{
			name: "coordinated full rebuild",
			run: func(t *testing.T, engine *Engine) (SyncStats, error) {
				t.Helper()

				return engine.SyncThenRunWithRebuild(
					t.Context(), true, nil,
					func() (RebuildOptions, RebuildCleanup, error) {
						return RebuildOptions{}, nil, nil
					},
					nil,
					func(forceFull, rebuilt bool) error {
						assert.True(t, forceFull)
						assert.True(t, rebuilt)
						return nil
					},
				)
			},
		},
		{
			name: "worker completion tail",
			run: func(_ *testing.T, engine *Engine) (SyncStats, error) {
				stats := SyncStats{ArchiveRebuilt: true}
				engine.FinishStartupReconciled(stats)
				return stats, nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newEngineFixture(t)
			em := &fakeEmitter{}
			fx.engineWithEmitter(t.Context(), em)

			stats, err := tt.run(t, fx.engine)

			require.NoError(t, err)
			require.False(t, stats.Aborted)
			assert.Zero(t, stats.Synced)
			assert.Equal(t, []string{"sync"}, em.got(),
				"a completed database swap must publish corpus changes")
		})
	}
}

type recordingRebuildCommitter struct {
	events    *[]string
	commitErr error
}

func (c *recordingRebuildCommitter) Commit() error {
	*c.events = append(*c.events, "commit")
	return c.commitErr
}

func (c *recordingRebuildCommitter) Close() error {
	*c.events = append(*c.events, "close")
	return nil
}

func TestRebuildCommitRunsAfterSwapBeforePostRebuildWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	var events []string
	cleanup := &recordingRebuildCommitter{events: &events}

	stats, err := fx.engine.SyncThenRunWithRebuild(
		t.Context(), true, nil,
		func() (RebuildOptions, RebuildCleanup, error) {
			return RebuildOptions{}, cleanup, nil
		},
		func(SyncStats, error) { events = append(events, "done") },
		func(bool, bool) error {
			events = append(events, "work")
			return nil
		},
	)
	require.NoError(t, err)
	assert.False(t, stats.Aborted)
	assert.Equal(t, []string{"commit", "done", "work", "close"}, events)
}

func TestRebuildCommitFailurePreventsPostRebuildWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	var events []string
	sentinel := errors.New("commit sentinel")
	cleanup := &recordingRebuildCommitter{events: &events, commitErr: sentinel}

	_, err := fx.engine.SyncThenRunWithRebuild(
		t.Context(), true, nil,
		func() (RebuildOptions, RebuildCleanup, error) {
			return RebuildOptions{}, cleanup, nil
		},
		func(SyncStats, error) { events = append(events, "done") },
		func(bool, bool) error {
			events = append(events, "work")
			return nil
		},
	)
	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, []string{"commit", "done", "close"}, events)
}

func TestEngine_SyncPathsEmitsWhenSessionsChange(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)

	path := fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")
	fx.engine.SyncPaths([]string{path})

	got := em.got()
	require.Len(t, got, 1, "expected 1 emission, got %v", got)
	assert.Equal(t, "sessions", got[0], "SyncPaths scope")
}

// emitterFunc adapts a plain function to the Emitter interface so
// tests can inline probing behavior without declaring a new type.
type emitterFunc func(scope string)

func (f emitterFunc) Emit(scope string) { f(scope) }

// TestEngine_SyncPathsEmitsAfterSyncMuReleased asserts that SyncPaths
// releases syncMu BEFORE invoking Emitter.Emit. The probe uses
// sync.Mutex.TryLock() synchronously: if the emit caller still holds
// the lock, TryLock returns false immediately; if the lock is already
// released, TryLock returns true. No goroutines, no wall-clock
// timeouts — deterministic under load.
func TestEngine_SyncPathsEmitsAfterSyncMuReleased(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)

	var acquired atomic.Bool
	em := emitterFunc(func(scope string) {
		if fx.engine.syncMu.TryLock() {
			fx.engine.syncMu.Unlock()
			acquired.Store(true)
		}
	})
	fx.engineWithEmitter(t.Context(), em)

	path := fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")
	fx.engine.SyncPaths([]string{path})

	assert.True(t, acquired.Load(),
		"syncMu was still held when SyncPaths emitted — defer-order regression")
}

func TestEngine_SyncAllForceParseRestoresModeBeforeQueuedSync(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	firstEmitting := make(chan struct{})
	releaseFirstEmitter := make(chan struct{})
	var emitOnce gosync.Once
	fx.engineWithEmitter(t.Context(), emitterFunc(func(string) {
		emitOnce.Do(func() {
			close(firstEmitting)
			<-releaseFirstEmitter
		})
	}))
	fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")

	firstDone := make(chan SyncStats, 1)
	go func() {
		firstDone <- fx.engine.SyncAllForceParse(t.Context(), nil)
	}()
	<-firstEmitting

	secondProgress := make(chan struct{})
	releaseSecondSync := make(chan struct{})
	var progressOnce gosync.Once
	secondDone := make(chan SyncStats, 1)
	go func() {
		secondDone <- fx.engine.SyncAll(t.Context(), func(Progress) {
			progressOnce.Do(func() {
				close(secondProgress)
				<-releaseSecondSync
			})
		})
	}()
	<-secondProgress

	close(releaseFirstEmitter)
	firstStats := <-firstDone
	close(releaseSecondSync)
	<-secondDone

	require.Equal(t, 1, firstStats.Synced)
	assert.False(t, fx.engine.forceFullParse,
		"an overlapping ordinary sync must not restore temporary full-parse mode")
}

func TestEngine_SyncPathsDoesNotEmitOnNoMatches(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)

	// Path doesn't match any known session pattern — classifyPaths
	// returns zero files and SyncPaths returns early.
	fx.engine.SyncPaths([]string{"/nonexistent/bogus.txt"})

	assert.Empty(t, em.got(), "expected no emissions")
}

func TestEngine_ClassifyOnePathClaudeStatPermissionErrorStillClassifies(
	t *testing.T,
) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("permission semantics differ on Windows")
	}

	db := openTestDB(t)
	claudeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		Machine: "local",
	})

	projectDir := filepath.Join(claudeDir, "proj")
	path := filepath.Join(projectDir, "session.jsonl")
	require.NoError(t, os.MkdirAll(projectDir, 0o755), "MkdirAll(%q)", projectDir)
	require.NoError(t, os.WriteFile(path, []byte("[]"), 0o644), "WriteFile(%q)", path)
	require.NoError(t, os.Chmod(projectDir, 0o000), "Chmod(%q)", projectDir)
	defer func() {
		_ = os.Chmod(projectDir, 0o755)
	}()

	// Claude is provider-authoritative, so classification flows through
	// the provider's changed-path handling rather than the legacy
	// classifyOnePath Claude block. A transient stat-permission error
	// must still classify the path by shape so the change is not dropped.
	files := requireClassifyPaths(t, engine, []string{path})
	require.Len(t, files, 1, "expected path to classify despite stat permission error")
	assert.Equal(t, path, files[0].Path)
	assert.Equal(t, parser.AgentClaude, files[0].Agent)
}

func TestEngine_ClassifyPathsDedupesOpenCodeChildPaths(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		opencodeDir, "storage", "session", "global",
		"ses_123.json",
	)
	messagePath := filepath.Join(
		opencodeDir, "storage", "message", "ses_123",
		"msg_1.json",
	)
	partPath := filepath.Join(
		opencodeDir, "storage", "part", "msg_1",
		"part_1.json",
	)
	for path, content := range map[string]string{
		sessionPath: `{"id":"ses_123","directory":"/tmp/proj","time":{"created":1,"updated":2}}`,
		messagePath: `{"id":"msg_1","sessionID":"ses_123","role":"user","time":{"created":1}}`,
		partPath:    `{"id":"part_1","sessionID":"ses_123","messageID":"msg_1","type":"text","text":"hi","time":{"created":1}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "MkdirAll(%q)", path)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "WriteFile(%q)", path)
	}

	files := requireClassifyPaths(t, engine, []string{
		messagePath,
		partPath,
	})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
}

func TestEngine_ClassifyPathsOpenCodeRemovedMessageDir(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		opencodeDir, "storage", "session", "global",
		"ses_123.json",
	)
	messagePath := filepath.Join(
		opencodeDir, "storage", "message", "ses_123",
		"msg_1.json",
	)
	for path, content := range map[string]string{
		sessionPath: `{"id":"ses_123","directory":"/tmp/proj","time":{"created":1,"updated":2}}`,
		messagePath: `{"id":"msg_1","sessionID":"ses_123","role":"user","time":{"created":1}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "MkdirAll(%q)", path)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "WriteFile(%q)", path)
	}

	messageDir := filepath.Dir(messagePath)
	require.NoError(t, os.RemoveAll(messageDir), "RemoveAll(%q)", messageDir)

	files := requireClassifyPaths(t, engine, []string{messageDir})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
}

// TestEngine_ClassifyPathsOpenCodeSQLiteWALFile covers a WAL-file change on
// a pure-SQLite OpenCode root. OpenCode is provider-authoritative, so the
// provider facade classifies the change into the per-session SQLite virtual
// paths it would re-parse rather than the raw opencode.db path.
func TestEngine_ClassifyPathsOpenCodeSQLiteWALFile(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	dbPath := filepath.Join(opencodeDir, "opencode.db")
	seedOpenCodeSQLiteWALSession(t, dbPath, "ses_wal")
	walPath := filepath.Join(opencodeDir, "opencode.db-wal")
	walInfo, err := os.Stat(walPath)
	require.NoError(t, err, "Stat(%q)", walPath)
	require.Greater(t, walInfo.Size(), int64(32), "WAL must contain transaction frames")

	files := requireClassifyPaths(t, engine, []string{walPath})
	require.Len(t, files, 1)
	assert.Equal(t, opencode.OpenCodeSQLiteVirtualPath(dbPath, "ses_wal"),
		files[0].Path,
	)
	assert.Equal(t, parser.AgentOpenCode, files[0].Agent)
}

// seedOpenCodeSQLiteWALSession creates a minimal OpenCode-shaped SQLite
// database and keeps its writer open with the session commit held in the WAL.
// This exercises the same uncheckpointed state produced by a live OpenCode
// process rather than using a synthetic sidecar that SQLite cannot read.
func seedOpenCodeSQLiteWALSession(t *testing.T, dbPath, sessionID string) {
	t.Helper()

	d, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open opencode db")
	t.Cleanup(func() { d.Close() })
	_, err = d.ExecContext(t.Context(), `
		CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT NOT NULL);
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL,
			parent_id TEXT,
			title TEXT,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			data TEXT NOT NULL,
			time_created INTEGER NOT NULL
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			data TEXT NOT NULL,
			time_created INTEGER NOT NULL
		);
	`)
	require.NoError(t, err, "create opencode schema")
	var journalMode string
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA journal_mode=WAL").Scan(&journalMode))
	require.Equal(t, "wal", journalMode)
	_, err = d.ExecContext(t.Context(), "PRAGMA wal_autocheckpoint=0")
	require.NoError(t, err, "disable WAL autocheckpoint")
	_, err = d.ExecContext(t.Context(),
		"INSERT INTO project (id, worktree) VALUES ('prj_1', '/home/user/code/app')",
	)
	require.NoError(t, err, "insert project")
	_, err = d.ExecContext(t.Context(),
		`INSERT INTO session (id, project_id, time_created, time_updated)
		 VALUES (?, 'prj_1', 1, 2)`,
		sessionID,
	)
	require.NoError(t, err, "insert session")
}

func TestEngine_ClassifyPathsOpenCodeRemovedMessageFile(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		opencodeDir, "storage", "session", "global",
		"ses_123.json",
	)
	messagePath := filepath.Join(
		opencodeDir, "storage", "message", "ses_123",
		"msg_1.json",
	)
	for path, content := range map[string]string{
		sessionPath: `{"id":"ses_123","directory":"/tmp/proj","time":{"created":1,"updated":2}}`,
		messagePath: `{"id":"msg_1","sessionID":"ses_123","role":"user","time":{"created":1}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "MkdirAll(%q)", path)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "WriteFile(%q)", path)
	}

	require.NoError(t, os.Remove(messagePath), "Remove(%q)", messagePath)

	files := requireClassifyPaths(t, engine, []string{messagePath})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
}

// TestEngine_ClassifyPathsOpenCodeFamilyRemovedSessionFile covers a removed
// storage session file for the provider-authoritative OpenCode-format agents.
// A delete event yields no reparse classification: there is no source to
// re-read, and the deletion is reconciled by the presence sweep rather than
// changed-path classification.
func TestEngine_ClassifyPathsOpenCodeFamilyRemovedSessionFile(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		agent         parser.AgentType
		sessionSubdir string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, sessionSubdir: "session"},
		{name: "kilo", agent: parser.AgentKilo, sessionSubdir: "session"},
		{name: "mimocode", agent: parser.AgentMiMoCode, sessionSubdir: "session_diff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t)
			root := t.TempDir()
			engine := NewEngine(t.Context(), db, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					tc.agent: {root},
				},
				Machine: "local",
			})

			sessionPath := filepath.Join(
				root, "storage", tc.sessionSubdir, "global",
				"ses_removed.json",
			)
			require.NoError(t,
				os.MkdirAll(filepath.Dir(sessionPath), 0o755),
				"MkdirAll(%q)", sessionPath,
			)
			require.NoError(t,
				os.WriteFile(
					sessionPath,
					[]byte(`{"id":"ses_removed","directory":"/tmp/proj","time":{"created":1,"updated":2}}`),
					0o644,
				),
				"WriteFile(%q)", sessionPath,
			)
			require.NoError(t, os.Remove(sessionPath), "Remove(%q)", sessionPath)

			files := requireClassifyPaths(t, engine, []string{sessionPath})
			assert.Empty(t, files)
		})
	}
}

func TestEngine_ClassifyPathsProviderRemoveKeepsDeletedSQLiteSources(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name  string
		agent parser.AgentType
		path  func(string) string
	}{
		{
			name:  "zed",
			agent: parser.AgentZed,
			path: func(root string) string {
				return filepath.Join(root, "threads", "threads.db")
			},
		},
		{
			name:  "shelley",
			agent: parser.AgentShelley,
			path: func(root string) string {
				return filepath.Join(root, shelleyDBFile)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t)
			root := t.TempDir()
			engine := NewEngine(t.Context(), db, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					tt.agent: {root},
				},
				Machine: "local",
			})
			dbPath := tt.path(root)
			require.NoFileExists(t, dbPath)

			files := requireClassifyPaths(t, engine, []string{dbPath})
			require.Len(t, files, 1)
			assert.Equal(t, dbPath, files[0].Path)
			assert.Equal(t, tt.agent, files[0].Agent)
			assert.True(t, files[0].ForceParse)
		})
	}
}

func TestEngine_ProcessFileProviderDeletedSQLiteSourcesDoNotFail(
	t *testing.T,
) {
	t.Parallel()
	tests := []struct {
		name  string
		agent parser.AgentType
		path  func(string) string
	}{
		{
			name:  "zed",
			agent: parser.AgentZed,
			path: func(root string) string {
				return filepath.Join(root, "threads", "threads.db")
			},
		},
		{
			name:  "shelley",
			agent: parser.AgentShelley,
			path: func(root string) string {
				return filepath.Join(root, shelleyDBFile)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t)
			root := t.TempDir()
			engine := NewEngine(t.Context(), db, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					tt.agent: {root},
				},
				Machine: "local",
			})
			dbPath := tt.path(root)
			require.NoFileExists(t, dbPath)

			res := engine.processFile(t.Context(), parser.DiscoveredFile{
				Path:       dbPath,
				Agent:      tt.agent,
				ForceParse: true,
			})
			require.NoError(t, res.err)
			assert.Empty(t, res.results)
			assert.True(t, res.forceReplace)
		})
	}
}

func TestEngine_ClassifyPathsOpenCodeRemovedPartDir(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		opencodeDir, "storage", "session", "global",
		"ses_123.json",
	)
	messagePath := filepath.Join(
		opencodeDir, "storage", "message", "ses_123",
		"msg_1.json",
	)
	partPath := filepath.Join(
		opencodeDir, "storage", "part", "msg_1",
		"part_1.json",
	)
	for path, content := range map[string]string{
		sessionPath: `{"id":"ses_123","directory":"/tmp/proj","time":{"created":1,"updated":2}}`,
		messagePath: `{"id":"msg_1","sessionID":"ses_123","role":"user","time":{"created":1}}`,
		partPath:    `{"id":"part_1","messageID":"msg_1","type":"text","text":"hi","time":{"created":1}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "MkdirAll(%q)", path)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "WriteFile(%q)", path)
	}

	partDir := filepath.Dir(partPath)
	require.NoError(t, os.RemoveAll(partDir), "RemoveAll(%q)", partDir)

	files := requireClassifyPaths(t, engine, []string{partDir})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
}

func TestEngine_ClassifyPathsOpenCodeRemovedPartFile(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	opencodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		opencodeDir, "storage", "session", "global",
		"ses_123.json",
	)
	messagePath := filepath.Join(
		opencodeDir, "storage", "message", "ses_123",
		"msg_1.json",
	)
	partPath := filepath.Join(
		opencodeDir, "storage", "part", "msg_1",
		"part_1.json",
	)
	for path, content := range map[string]string{
		sessionPath: `{"id":"ses_123","directory":"/tmp/proj","time":{"created":1,"updated":2}}`,
		messagePath: `{"id":"msg_1","sessionID":"ses_123","role":"user","time":{"created":1}}`,
		partPath:    `{"id":"part_1","messageID":"msg_1","type":"text","text":"hi","time":{"created":1}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "MkdirAll(%q)", path)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "WriteFile(%q)", path)
	}

	require.NoError(t, os.Remove(partPath), "Remove(%q)", partPath)

	files := requireClassifyPaths(t, engine, []string{partPath})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
}

// TestEngine_ClassifyPathsQwenSession verifies fsnotify events for
// Qwen session files (which live two levels deep under the projects
// root, at <projectsDir>/<encoded-project>/chats/<session>.jsonl) are
// classified as AgentQwen — the original WatchSubdirs="chats" wiring
// pointed the watcher at the wrong path, leaving live sync broken
// even after the classifier branch is reachable.
func TestEngine_ClassifyPathsQwenPawRejectsColon(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		// ":" is invalid in Windows filenames, so colon-bearing
		// workspace/subdir/stem paths cannot be created there.
		t.Skip("':' is invalid in Windows filenames")
	}
	db := openTestDB(t)
	qwenpawDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentQwenPaw: {qwenpawDir},
		},
		Machine: "local",
	})

	write := func(parts ...string) string {
		p := filepath.Join(append([]string{qwenpawDir}, parts...)...)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("{}"), 0o644))
		return p
	}

	rootPath := write("default", "sessions", "ok.json")
	subPath := write("default", "sessions", "console", "ok.json")
	// ":" in the workspace, subdir, or stem makes the joined ID
	// ambiguous, so these must not classify.
	colonWorkspace := write("ws:bad", "sessions", "ok.json")
	colonSubdir := write("default", "sessions", "sub:bad", "ok.json")
	colonStem := write("default", "sessions", "foo:bar.json")

	files := requireClassifyPaths(t, engine, []string{rootPath, subPath})
	require.Len(t, files, 2)
	for _, f := range files {
		assert.Equal(t, parser.AgentQwenPaw, f.Agent)
		assert.Equal(t, "default", f.Project)
	}

	got := requireClassifyPaths(t, engine, []string{
		colonWorkspace, colonSubdir, colonStem,
	})
	assert.Empty(t, got,
		"colon-containing ID parts must not classify: %v", got)
}

func TestEngine_ClassifyPathsQwenSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	qwenDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentQwen: {qwenDir},
		},
		Machine: "local",
	})

	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	encodedProject := "-Users-alice-code-sample-project"
	chatsDir := filepath.Join(qwenDir, encodedProject, "chats")
	require.NoError(t, os.MkdirAll(chatsDir, 0o755), "MkdirAll(%q)", chatsDir)
	sessionPath := filepath.Join(chatsDir, sessionID+".jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte("{}\n"), 0o644), "WriteFile(%q)", sessionPath)

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentQwen, files[0].Agent)
	assert.Equal(t, "sample_project", files[0].Project)

	// Non-Qwen siblings (a stray file directly under projectsDir, a
	// file under <project>/<not-chats>/, a non-jsonl in chats/, and a
	// path outside the canonical <encoded-project>/chats/ shape) must
	// not classify as Qwen.
	bogus := []string{
		filepath.Join(qwenDir, "stray.jsonl"),
		filepath.Join(qwenDir, "proj", "notes", "a.jsonl"),
		filepath.Join(chatsDir, "notes.txt"),
		filepath.Join(qwenDir, "chats", sessionID+".jsonl"),
	}
	for _, p := range bogus {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755), "MkdirAll(%q)", p)
		require.NoError(t, os.WriteFile(p, []byte("{}"), 0o644), "WriteFile(%q)", p)
	}
	got := requireClassifyPaths(t, engine, bogus)
	assert.Empty(t, got, "expected no Qwen classifications for %v, got %v", bogus, got)
}

func TestEngine_ClassifyPathsDeepSeekTUISession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	deepSeekDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDeepSeekTUI: {deepSeekDir},
		},
		Machine: "local",
	})

	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	sessionPath := filepath.Join(deepSeekDir, sessionID+".json")
	dbtest.WriteTestFile(t, sessionPath, []byte("{}"))

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentDeepSeekTUI, files[0].Agent)
	assert.True(t, files[0].ProviderProcess)
	require.NotNil(t, files[0].ProviderSource)
	assert.Equal(t, sessionPath, files[0].ProviderSource.DisplayPath)

	bogus := []string{
		filepath.Join(deepSeekDir, "stray.jsonl"),
		filepath.Join(deepSeekDir, "latest.json"),
		filepath.Join(deepSeekDir, "offline_queue.json"),
		filepath.Join(deepSeekDir, "nested", sessionID+".json"),
		filepath.Join(deepSeekDir, "..bad.json"),
	}
	for _, p := range bogus {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755), "MkdirAll(%q)", p)
		dbtest.WriteTestFile(t, p, []byte("{}"))
	}
	got := requireClassifyPaths(t, engine, bogus)
	assert.Empty(t, got, "expected no DeepSeek TUI classifications for %v, got %v", bogus, got)
}

func TestEngine_ClassifyPathsCommandCodeSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	commandCodeDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCommandCode: {commandCodeDir},
		},
		Machine: "local",
	})

	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	projectDir := filepath.Join(commandCodeDir, "users-alice-code-sample-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755), "MkdirAll(%q)", projectDir)
	sessionPath := filepath.Join(projectDir, sessionID+".jsonl")
	dbtest.WriteTestFile(t, sessionPath, []byte("{}\n"))

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentCommandCode, files[0].Agent)
	// Command Code is provider-authoritative: classification attaches a
	// provider source and recomputes the project during parse, so the
	// classification carries no informational project hint.
	assert.Empty(t, files[0].Project)
	require.NotNil(t, files[0].ProviderSource)

	bogus := []string{
		filepath.Join(commandCodeDir, "stray.jsonl"),
		filepath.Join(projectDir, "notes.txt"),
		filepath.Join(projectDir, sessionID+".checkpoints.jsonl"),
		filepath.Join(projectDir, sessionID+".prompts.jsonl"),
		filepath.Join(projectDir, "nested", sessionID+".jsonl"),
	}
	for _, p := range bogus {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755), "MkdirAll(%q)", p)
		dbtest.WriteTestFile(t, p, []byte("{}"))
	}
	got := requireClassifyPaths(t, engine, bogus)
	assert.Empty(t, got, "expected no Command Code classifications for %v, got %v", bogus, got)

	metaPath := filepath.Join(projectDir, sessionID+".meta.json")
	dbtest.WriteTestFile(t, metaPath, []byte("{}"))
	files = requireClassifyPaths(t, engine, []string{metaPath})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentCommandCode, files[0].Agent)
}

func TestEngine_ClassifyPathsQClawSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	qclawDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentQClaw: {qclawDir},
		},
		Machine: "local",
	})

	agentID := "main"
	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	sessionsDir := filepath.Join(qclawDir, agentID, "sessions")
	sessionPath := filepath.Join(sessionsDir, sessionID+".jsonl")
	dbtest.WriteTestFile(t, sessionPath, []byte("{}\n"))

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentQClaw, files[0].Agent)

	bogus := []string{
		filepath.Join(qclawDir, "stray.jsonl"),
		filepath.Join(qclawDir, agentID, "notes", sessionID+".jsonl"),
		filepath.Join(sessionsDir, "notes.txt"),
		filepath.Join(qclawDir, "not a session id", "sessions", sessionID+".jsonl"),
	}
	for _, p := range bogus {
		dbtest.WriteTestFile(t, p, []byte("{}"))
	}
	got := requireClassifyPaths(t, engine, bogus)
	assert.Empty(t, got, "expected no QClaw classifications for %v, got %v", bogus, got)
}

func TestEngine_ClassifyPathsQClawArchivedSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	qclawDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentQClaw: {qclawDir},
		},
		Machine: "local",
	})

	agentID := "main"
	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	sessionsDir := filepath.Join(qclawDir, agentID, "sessions")

	active := filepath.Join(sessionsDir, sessionID+".jsonl")
	archived := filepath.Join(
		sessionsDir,
		sessionID+".jsonl.deleted.2026-02-19T08-59-24.951Z",
	)
	dbtest.WriteTestFile(t, active, []byte("{}\n"))
	dbtest.WriteTestFile(t, archived, []byte("{}\n"))

	got := requireClassifyPaths(t, engine, []string{archived})
	require.Empty(t, got, "expected archived file shadowed by active to be ignored, got %v", got)

	require.NoError(t, os.Remove(active), "Remove(%q)", active)
	files := requireClassifyPaths(t, engine, []string{archived})
	require.Len(t, files, 1, "len(files) = %d, want 1 (%v)", len(files), files)
	assert.Equal(t, archived, files[0].Path)
	assert.Equal(t, parser.AgentQClaw, files[0].Agent)
}

func TestEngine_ClassifyOnePathReasonixProjectBareMeta(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		reasonixDir, "projects", "proj", "sessions", "session-123.jsonl",
	)
	metaPath := sessionPath + ".meta"
	dbtest.WriteTestFile(t, sessionPath, []byte(`{"role":"user","content":"hi"}`))
	dbtest.WriteTestFile(t, metaPath, []byte(`{"model":"claude"}`))

	files := requireClassifyPaths(t, engine, []string{metaPath})
	require.Len(t, files, 1, "expected Reasonix sidecar to classify")
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, "proj", files[0].Project)
	assert.Equal(t, parser.AgentReasonix, files[0].Agent)
}

func TestEngine_ClassifyOnePathReasonixDeletedMeta(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		reasonixDir, "projects", "proj", "sessions", "session-123.jsonl",
	)
	metaPath := sessionPath + ".meta"
	dbtest.WriteTestFile(t, sessionPath, []byte(`{"role":"user","content":"hi"}`))

	files := requireClassifyPaths(t, engine, []string{metaPath})
	require.Len(t, files, 1, "expected deleted Reasonix sidecar to classify")
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, "proj", files[0].Project)
	assert.Equal(t, parser.AgentReasonix, files[0].Agent)
}

func TestEngine_ClassifyOnePathReasonixDeletedTranscriptIgnored(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		reasonixDir, "projects", "proj", "sessions", "session-123.jsonl",
	)

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	assert.Empty(t, files, "expected deleted Reasonix transcript to be ignored")
}

func TestEngine_SyncPathsReasonixMetadataOnlySessionFieldUpdate(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "session-123.jsonl")
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialRoot := filepath.Join("workspace", "my-app")
	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": initialRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.DisplayName)
	require.NotNil(t, got.SessionName)
	assert.Equal(t, "Initial title", *got.DisplayName)
	assert.Equal(t, "Initial title", *got.SessionName)
	assert.Equal(t, initialRoot, got.Cwd)
	assert.Equal(t, "my_app", got.Project)

	updatedRoot := filepath.Join("workspace", "renamed-app")
	updatedMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Updated title",
		"workspace_root": updatedRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, updatedMeta, 0o644))
	future := time.Date(2026, time.June, 19, 2, 55, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(metaPath, future, future))

	engine.SyncPaths([]string{metaPath})

	got, err = db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.DisplayName)
	require.NotNil(t, got.SessionName)
	assert.Equal(t, "Updated title", *got.DisplayName)
	assert.Equal(t, "Updated title", *got.SessionName)
	assert.Equal(t, updatedRoot, got.Cwd)
	assert.Equal(t, "renamed_app", got.Project)
}

func TestEngine_SyncPathsReasonixDeletedMetadataClearsSessionFields(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "session-123.jsonl")
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialRoot := filepath.Join("workspace", "my-app")
	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": initialRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	require.NoError(t, os.Remove(metaPath))
	engine.SyncPaths([]string{metaPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, got.DisplayName)
	assert.Nil(t, got.SessionName)
	assert.Empty(t, got.Cwd)
	assert.Empty(t, got.Project)
}

func TestEngine_SyncSingleSessionReasonixDeletedMetadataClearsProject(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "session-123.jsonl")
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialRoot := filepath.Join("workspace", "my-app")
	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": initialRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "my_app", got.Project)

	require.NoError(t, os.Remove(metaPath))
	require.NoError(t, db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = NULL WHERE id = ?",
			"reasonix:session-123",
		)
		return err
	}))

	require.NoError(t, engine.SyncSingleSession("reasonix:session-123"))

	got, err = db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Empty(t, got.Project)
}

func TestEngine_SyncPathsReasonixMalformedMetadataPreservesSessionFields(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "session-123.jsonl")
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialRoot := filepath.Join("workspace", "my-app")
	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": initialRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	require.NoError(t, os.WriteFile(metaPath, []byte(`{"topic_title":`), 0o644))
	future := time.Date(2026, time.June, 19, 4, 15, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(metaPath, future, future))

	engine.SyncPaths([]string{metaPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.DisplayName)
	require.NotNil(t, got.SessionName)
	assert.Equal(t, "Initial title", *got.DisplayName)
	assert.Equal(t, "Initial title", *got.SessionName)
	assert.Equal(t, initialRoot, got.Cwd)
	assert.Equal(t, "my_app", got.Project)
}

func TestEngine_SyncPathsReasonixMalformedMetadataRecoveryUpdatesSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "session-123.jsonl")
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialRoot := filepath.Join("workspace", "my-app")
	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": initialRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	transcriptInfo, err := os.Stat(sessionPath)
	require.NoError(t, err)
	badMtime := transcriptInfo.ModTime().Add(time.Minute)
	require.NoError(t, os.WriteFile(metaPath, []byte(`{"topic_title":`), 0o644))
	require.NoError(t, os.Chtimes(metaPath, badMtime, badMtime))
	engine.SyncPaths([]string{metaPath})

	updatedRoot := filepath.Join("workspace", "renamed-app")
	updatedMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Recovered title",
		"workspace_root": updatedRoot,
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, updatedMeta, 0o644))
	recoveredMtime := badMtime.Add(time.Minute)
	require.NoError(t, os.Chtimes(metaPath, recoveredMtime, recoveredMtime))

	engine.SyncPaths([]string{metaPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.DisplayName)
	require.NotNil(t, got.SessionName)
	assert.Equal(t, "Recovered title", *got.DisplayName)
	assert.Equal(t, "Recovered title", *got.SessionName)
	assert.Equal(t, updatedRoot, got.Cwd)
	assert.Equal(t, "renamed_app", got.Project)
}

func TestEngine_SyncPathsReasonixProjectLayoutMetadataProjectUpdate(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		reasonixDir, "projects", "layout-name", "sessions", "session-123", "session-123.jsonl",
	)
	metaPath := sessionPath + ".meta"
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	initialMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Initial title",
		"workspace_root": filepath.Join("workspace", "my-app"),
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, initialMeta, 0o644))

	engine.SyncPaths([]string{sessionPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "my_app", got.Project)

	updatedMeta, err := json.Marshal(map[string]string{
		"created_at":     "2026-06-12T10:42:35.2672024Z",
		"updated_at":     "2026-06-12T10:58:03.6456434Z",
		"topic_title":    "Updated title",
		"workspace_root": filepath.Join("workspace", "renamed-app"),
		"model":          "claude-opus-4",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, updatedMeta, 0o644))
	future := time.Date(2026, time.June, 19, 3, 30, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(metaPath, future, future))

	engine.SyncPaths([]string{metaPath})

	got, err = db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "renamed_app", got.Project)
}

func TestEngine_SyncSingleSessionReasonixProjectLayoutPreservesProject(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		reasonixDir, "projects", "layout-name", "sessions",
		"session-123", "session-123.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"hi\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"hello\"}\n",
	), 0o644))

	engine.SyncPaths([]string{sessionPath})

	got, err := db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "layout-name", got.Project)

	require.NoError(t, db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = NULL WHERE id = ?",
			"reasonix:session-123",
		)
		return err
	}))

	require.NoError(t, engine.SyncSingleSession("reasonix:session-123"))

	got, err = db.GetSessionFull(t.Context(), "reasonix:session-123")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "layout-name", got.Project)
}

func TestEngine_SyncPathsReasonixPersistsToolResultContent(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	reasonixDir := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentReasonix: {reasonixDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(reasonixDir, "sessions", "tool-result.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(
		"{\"role\":\"user\",\"content\":\"Read the file\"}\n"+
			"{\"role\":\"assistant\",\"content\":\"I'll read it\","+
			"\"tool_calls\":[{\"id\":\"call_1\",\"name\":\"read_file\","+
			"\"arguments\":\"{\\\"path\\\":\\\"config.json\\\"}\"}]}\n"+
			"{\"role\":\"tool\",\"content\":\"file contents here\","+
			"\"tool_call_id\":\"call_1\"}\n",
	), 0o644))

	engine.SyncPaths([]string{sessionPath})

	msgs, err := database.GetAllMessages(t.Context(), "reasonix:tool-result")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "file contents here", msgs[1].ToolCalls[0].ResultContent)
	assert.Equal(t, len("file contents here"), msgs[1].ToolCalls[0].ResultContentLength)
}

func TestSyncAllReparsesCursorLegacyToolResultsFromVersion101(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		Machine:                           "local",
		DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)
	const sessionID = "cursor:11111111-2222-4333-8444-555555555555"
	path := filepath.Join(root, "project-a", "agent-transcripts",
		"11111111-2222-4333-8444-555555555555.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		"assistant:\n[Tool call] Shell\n  command=ls\n"+
			"[Tool result]\n  file1.go\n",
	), 0o644))
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	before, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Len(t, before[0].ToolCalls, 1)

	// Reproduce the archived output of the parser at data version 101,
	// preserving the source fingerprint and leaving the file unchanged.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "DELETE FROM tool_result_events WHERE session_id = ?", sessionID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE tool_calls
			SET result_content = '', result_content_length = 0
			WHERE session_id = ?`, sessionID)
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), sessionID, 101))

	stats = engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "file1.go", call.ResultEvents[0].Content)
	assert.Equal(t, "file1.go", call.ResultContent)
}

func TestEngine_SyncSingleSessionEmitsOnSuccess(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)

	path := fx.writeClaudeSession(t, "proj", "s1.jsonl", "hello")
	sessionID := fx.sessionIDFor(t, path)
	// A session the archive never held also tells open session lists to reload.
	require.NoError(t, fx.engine.SyncSingleSession(sessionID), "first SyncSingleSession")
	assert.Equal(t, []string{"messages", "sessions"}, em.got(), "new session scopes")

	// Clear emissions from the first sync, then append + SyncSingleSession.
	em.mu.Lock()
	em.scopes = em.scopes[:0]
	em.mu.Unlock()

	fx.appendClaudeMessage(t, path, "world")
	require.NoError(t, fx.engine.SyncSingleSession(sessionID), "SyncSingleSession")
	got := em.got()
	require.Len(t, got, 1, "expected 1 emission, got %v", got)
	assert.Equal(t, "messages", got[0], "SyncSingleSession scope")
}

func TestToDBSessionTerminationStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   parser.TerminationStatus
		want *string
	}{
		{name: "empty maps to nil", in: "", want: nil},
		{name: "clean maps to pointer", in: parser.TerminationClean, want: new("clean")},
		{name: "tool_call_pending maps to pointer", in: parser.TerminationToolCallPending, want: new("tool_call_pending")},
		{name: "truncated maps to pointer", in: parser.TerminationTruncated, want: new("truncated")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pw := pendingWrite{
				sess: parser.ParsedSession{
					ID:                "s1",
					Project:           "p",
					Machine:           "m",
					Agent:             parser.AgentClaude,
					StartedAt:         time.Now(),
					EndedAt:           time.Now(),
					MessageCount:      1,
					UserMessageCount:  1,
					TerminationStatus: tc.in,
				},
			}
			got := toDBSession(pw)

			if tc.want == nil {
				assert.Nil(t, got.TerminationStatus)
			} else {
				require.NotNil(t, got.TerminationStatus)
				assert.Equal(t, *tc.want, *got.TerminationStatus)
			}
		})
	}
}

func TestToDBSessionCarriesSessionName(t *testing.T) {
	t.Parallel()
	pw := pendingWrite{sess: parser.ParsedSession{
		ID:          "s1",
		Project:     "p",
		Agent:       parser.AgentClaude,
		SessionName: "agent-name",
	}}
	s := toDBSession(pw)
	require.NotNil(t, s.SessionName)
	assert.Equal(t, "agent-name", *s.SessionName)
	// converter must not touch display_name — only RenameSession may write it.
	assert.Nil(t, s.DisplayName)

	s2 := toDBSession(pendingWrite{sess: parser.ParsedSession{
		ID:      "s2",
		Project: "p",
		Agent:   parser.AgentClaude,
	}})
	assert.Nil(t, s2.SessionName)
	assert.Nil(t, s2.DisplayName)
}

// TestDiscoveredFileMtimeVisualStudioCopilotResolvesVirtualPath verifies that
// the mtime helper resolves a <traceFile>#<conversationID> virtual path to its
// physical trace before stat. Without resolution os.Stat fails on the virtual
// path, so SyncAllSince's mtime filter cannot drop unchanged Visual Studio
// conversations and re-syncs every one of them on each poll.
func TestDiscoveredFileMtimeVisualStudioCopilotResolvesVirtualPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(
		dir, "20260612T194439_257709a3_VSGitHubCopilot_traces.jsonl",
	)
	require.NoError(t, os.WriteFile(tracePath, []byte("{}\n"), 0o644))
	info, err := os.Stat(tracePath)
	require.NoError(t, err)

	virtual := parser.VisualStudioCopilotVirtualPath(
		tracePath, "4a8f63f6-7626-4416-a874-fc7bd2c3f005",
	)
	mtime, err := discoveredFileMtime(t.Context(), parser.DiscoveredFile{
		Path:  virtual,
		Agent: parser.AgentVSCopilot,
	})
	require.NoError(t, err,
		"virtual path must resolve to the physical trace for stat")
	assert.Equal(t, info.ModTime().UnixNano(), mtime)
}

// TestWriteIncrementalBlanksImplausibleEndedAt verifies that the
// incremental sync path runs the appended ended_at through the same
// timestamp plausibility check the full path applies in sanitizeSession.
// An out-of-window ended_at must not persist via incremental sync while a
// full sync of the same file would blank it (an incremental-vs-full
// parity divergence).
func TestWriteIncrementalBlanksImplausibleEndedAt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		endedAt time.Time
	}{
		{name: "far past", endedAt: time.Date(1850, 1, 1, 0, 0, 0, 0, time.UTC)},
		{name: "far future", endedAt: time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			// writeIncremental needs the signal scheduler, so build
			// via NewEngine rather than a bare struct literal.
			e := NewEngine(t.Context(), database, EngineConfig{})

			plausibleEnd := time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC)
			start := plausibleEnd.Add(-time.Hour)
			pw := pendingWrite{
				sess: parser.ParsedSession{
					ID:           "inc-ts",
					Project:      "proj",
					Machine:      "host",
					Agent:        parser.AgentClaude,
					StartedAt:    start,
					EndedAt:      plausibleEnd,
					MessageCount: 1,
				},
				msgs: []parser.ParsedMessage{{
					Role:      parser.RoleUser,
					Content:   "hello",
					Timestamp: start,
				}},
			}
			_, _, failed, _ := e.writeBatch(
				[]pendingWrite{pw}, syncWriteDefault, false,
			)
			require.Equal(t, 0, failed, "initial session write must not fail")

			before, err := database.GetSessionFull(t.Context(), "inc-ts")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.NotNil(t, before.EndedAt, "baseline ended_at must be set")
			wantEnd := *before.EndedAt

			err = e.writeIncremental(t.Context(), &incrementalUpdate{
				sessionID: "inc-ts",
				msgs: []parser.ParsedMessage{{
					Role:      parser.RoleAssistant,
					Content:   "world",
					Timestamp: plausibleEnd,
					Ordinal:   1,
				}},
				endedAt:      tc.endedAt,
				msgCount:     2,
				userMsgCount: 1,
				fileSize:     100,
				fileMtime:    plausibleEnd.UnixNano(),
			})
			require.NoError(t, err, "writeIncremental")

			after, err := database.GetSessionFull(t.Context(), "inc-ts")
			require.NoError(t, err)
			require.NotNil(t, after)
			require.NotNil(t, after.EndedAt,
				"implausible ended_at must be blanked, leaving the prior value via COALESCE")
			// The implausible appended timestamp must not have been
			// stored. Because it is blanked to nil, COALESCE keeps the
			// prior plausible value.
			assert.Equal(t, wantEnd, *after.EndedAt,
				"implausible ended_at must not overwrite the plausible value")
			assert.NotContains(t, *after.EndedAt, "1850",
				"far-past ended_at must not persist")
			assert.NotContains(t, *after.EndedAt, "2999",
				"far-future ended_at must not persist")
		})
	}
}

// TestWriteIncrementalKeepsPlausibleEndedAt is the positive control for
// TestWriteIncrementalBlanksImplausibleEndedAt: a plausible appended
// ended_at must still update the column.
func TestWriteIncrementalKeepsPlausibleEndedAt(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	// writeIncremental needs the signal scheduler, so build via
	// NewEngine rather than a bare struct literal.
	e := NewEngine(t.Context(), database, EngineConfig{})

	start := time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC)
	firstEnd := start.Add(time.Hour)
	pw := pendingWrite{
		sess: parser.ParsedSession{
			ID:           "inc-ts-ok",
			Project:      "proj",
			Machine:      "host",
			Agent:        parser.AgentClaude,
			StartedAt:    start,
			EndedAt:      firstEnd,
			MessageCount: 1,
		},
		msgs: []parser.ParsedMessage{{
			Role:      parser.RoleUser,
			Content:   "hello",
			Timestamp: start,
		}},
	}
	_, _, failed, _ := e.writeBatch(
		[]pendingWrite{pw}, syncWriteDefault, false,
	)
	require.Equal(t, 0, failed, "initial session write must not fail")

	newEnd := start.Add(2 * time.Hour)
	err := e.writeIncremental(t.Context(), &incrementalUpdate{
		sessionID: "inc-ts-ok",
		msgs: []parser.ParsedMessage{{
			Role:      parser.RoleAssistant,
			Content:   "world",
			Timestamp: newEnd,
			Ordinal:   1,
		}},
		endedAt:      newEnd,
		msgCount:     2,
		userMsgCount: 1,
		fileSize:     100,
		fileMtime:    newEnd.UnixNano(),
	})
	require.NoError(t, err, "writeIncremental")

	after, err := database.GetSessionFull(t.Context(), "inc-ts-ok")
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.EndedAt)
	gotEnd, ok := parseStoredTimestamp(*after.EndedAt)
	require.True(t, ok, "stored ended_at must parse")
	assert.True(t, gotEnd.Equal(newEnd),
		"plausible appended ended_at must update the column: got %q want %s",
		*after.EndedAt, newEnd.Format(time.RFC3339Nano))
}

func TestConvertToolCallsFilePathAndCallIndex(t *testing.T) {
	t.Parallel()
	parsed := []parser.ParsedToolCall{
		{
			ToolName: "Edit", Category: "Edit", ToolUseID: "a",
			InputJSON: `{"file_path":"/x.go"}`,
		}, // resolved from JSON
		{
			ToolName: "Write", Category: "Write", ToolUseID: "b",
			InputJSON: "raw diff not json", FilePath: "/native.go",
		}, // native wins
		{
			ToolName: "Bash", Category: "Bash", ToolUseID: "c",
			InputJSON: `{"command":"ls"}`,
		}, // no path
	}
	got := convertToolCalls("sess-1", parsed)
	require.Len(t, got, 3)
	assert.Equal(t, "/x.go", got[0].FilePath)
	assert.Equal(t, 0, got[0].CallIndex)
	assert.Equal(t, "/native.go", got[1].FilePath)
	assert.Equal(t, 1, got[1].CallIndex)
	assert.Empty(t, got[2].FilePath)
	assert.Equal(t, 2, got[2].CallIndex)
}

// codexRenameFixture is a seeded Codex session whose stored file_mtime is the
// folded index-mtime watermark, used to exercise title-rename detection in
// codexIndexSessionNameChanged.
type codexRenameFixture struct {
	e              *Engine
	path           string
	info           os.FileInfo
	effectiveMtime int64
	root           string
	uuid           string
}

// writeCodexIndexForTest writes the session_index.jsonl mapping uuid -> title
// at indexMtime, the file codexIndexSessionNameChanged's title check reads.
func writeCodexIndexForTest(
	t *testing.T, root, uuid, title string, indexMtime time.Time,
) string {
	t.Helper()
	idxPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	line := `{"id":"` + uuid + `","thread_name":"` + title + `"}` + "\n"
	require.NoError(t, os.WriteFile(idxPath, []byte(line), 0o600))
	require.NoError(t, os.Chtimes(idxPath, indexMtime, indexMtime))
	return idxPath
}

// seedCodexRenameCase stores a Codex session whose file_mtime watermark is the
// folded index mtime (the index is newer than the transcript). That is the
// exact shape where a later title-only rename whose index mtime lands at or
// below the watermark is invisible to an mtime comparison.
func seedCodexRenameCase(t *testing.T, database *archivedb.DB) codexRenameFixture {
	t.Helper()

	root := t.TempDir()
	const uuid = "11111111-2222-3333-4444-555555555555"
	sessDir := filepath.Join(root, "sessions", "2026", "06", "21")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	path := filepath.Join(sessDir, "rollout-2026-06-21T18-59-38-"+uuid+".jsonl")

	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "user", "2026-06-21T18:59:38Z",
		),
		testjsonl.CodexMsgJSON("user", "review this", "2026-06-21T18:59:39Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	transcriptMtime := time.Unix(1_700_000_000, 0)
	require.NoError(t, os.Chtimes(path, transcriptMtime, transcriptMtime))
	origIndexMtime := transcriptMtime.Add(time.Hour)
	writeCodexIndexForTest(t, root, uuid, "Original Title", origIndexMtime)

	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex fixture")
	effectiveMtime := codex.CodexEffectiveMtime(path, info.ModTime().UnixNano())
	require.Equal(t, origIndexMtime.UnixNano(), effectiveMtime,
		"folded watermark should be the index mtime")

	sess := db.Session{
		ID:          "host~codex:" + uuid,
		Project:     "api",
		Machine:     "host",
		Agent:       "codex",
		SessionName: strPtr("Original Title"),
		FilePath:    strPtr("host:" + path),
		FileSize:    int64Ptr(info.Size()),
		FileMtime:   int64Ptr(effectiveMtime),
	}
	require.NoError(t, database.UpsertSession(t.Context(), sess))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		sess.ID, db.CurrentDataVersion(),
	))

	e := &Engine{
		db:       database,
		idPrefix: "host~",
		pathRewriter: func(p string) string {
			return "host:" + p
		},
	}
	return codexRenameFixture{
		e: e, path: path, info: info,
		effectiveMtime: effectiveMtime, root: root, uuid: uuid,
	}
}

// TestCodexIndexSessionNameChangedDetectsTitleRenameBelowStoredMtime pins the
// masking fix: a title-only rename whose folded index mtime is at or below the
// stored watermark is invisible to an mtime gate, so the skip decision instead
// consults codexIndexSessionNameChanged, which compares the live index title to
// the stored session_name directly. It must report a change for a renamed title
// while staying quiet for an unchanged one.
func TestCodexIndexSessionNameChangedDetectsTitleRenameBelowStoredMtime(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	f := seedCodexRenameCase(t, database)

	// Control: nothing changed -> no rename reported, so the caller may skip.
	assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
		"unchanged title must not report a change")

	// Title-only rename whose index mtime lands at or below the stored
	// watermark. The transcript bytes are untouched, so the mtime gate would
	// skip; the mtime-independent title check must catch the rename.
	writeCodexIndexForTest(t, f.root, f.uuid, "Renamed Title",
		time.Unix(0, f.effectiveMtime))
	renamedEff := codex.CodexEffectiveMtime(f.path, f.info.ModTime().UnixNano())
	require.LessOrEqual(t, renamedEff, f.effectiveMtime,
		"renamed index mtime must be at or below the stored watermark")
	require.Equal(t, "Renamed Title",
		codex.LookupCodexThreadName(f.path, f.uuid),
		"live index must report the renamed title")

	assert.True(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
		"title-only rename at or below stored watermark must report a change")
}

// TestCodexIndexSessionNameChangedIgnoresAbsentIndexEntry pins the reparse-loop
// fix: a stored title with no session_index.jsonl entry to compare against is
// not a rename signal. Modern Codex releases no longer write
// session_index.jsonl at all, so treating the absent index as "renamed to
// empty" made every titled session force a full re-parse on every sync,
// forever — the full parse preserves the stored title, so the check could
// never converge.
func TestCodexIndexSessionNameChangedIgnoresAbsentIndexEntry(t *testing.T) {
	t.Parallel()
	t.Run("index file removed", func(t *testing.T) {
		t.Parallel()
		database := openTestDB(t)
		f := seedCodexRenameCase(t, database)
		idxPath := filepath.Join(f.root, parser.CodexSessionIndexFilename)
		require.NoError(t, os.Remove(idxPath))

		assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
			"a missing index must not report a stored title as renamed")
	})

	t.Run("index has no entry for this session", func(t *testing.T) {
		t.Parallel()
		database := openTestDB(t)
		f := seedCodexRenameCase(t, database)
		writeCodexIndexForTest(t, f.root,
			"99999999-8888-7777-6666-555555555555", "Other Session",
			time.Unix(0, f.effectiveMtime))

		assert.False(t, f.e.codexIndexSessionNameChanged(t.Context(), f.path),
			"an index without this session's entry must not report a rename")
	})
}

func TestCodexStoredNameDiffersPreservesMissingSemantics(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "codex:null-name", Project: "p", Machine: "host", Agent: "codex",
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "codex:stored-name", Project: "p", Machine: "host", Agent: "codex",
		SessionName: strPtr("Stored Title"),
	}))
	e := &Engine{db: database}

	tests := []struct {
		name           string
		sessionID      string
		indexTitle     string
		missingDiffers bool
		want           bool
	}{
		{
			name: "direct refresh treats missing as changed", sessionID: "missing",
			missingDiffers: true, want: true,
		},
		{
			name: "index-only lookup ignores missing", sessionID: "missing",
			indexTitle: "New Title", want: false,
		},
		{
			name: "null name equals blank index title", sessionID: "codex:null-name",
			indexTitle: "  ", want: false,
		},
		{
			name: "stored name trims whitespace", sessionID: "codex:stored-name",
			indexTitle: " Stored Title ", want: false,
		},
		{
			name: "stored rename differs", sessionID: "codex:stored-name",
			indexTitle: "Renamed Title", want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, e.codexStoredNameDiffersBySessionID(
				t.Context(), tt.sessionID, tt.indexTitle, tt.missingDiffers,
			))
		})
	}
}

func TestEngine_ClassifyPathsProviderRemoveSkipsMissingGeminiSource(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	geminiDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {geminiDir},
		},
		Machine: "local",
	})

	sessionPath := filepath.Join(
		geminiDir, "tmp", "alias", "chats", "session-001.json",
	)
	dbtest.WriteTestFile(t, sessionPath, []byte("{}"))
	require.NoError(t, os.Remove(sessionPath), "Remove(%q)", sessionPath)

	files := requireClassifyPaths(t, engine, []string{sessionPath})
	assert.Empty(t, files)
}

func TestEngine_ClassifyPathsProviderSidecarKeepsExistingGeminiSources(
	t *testing.T,
) {
	t.Parallel()
	db := openTestDB(t)
	geminiDir := t.TempDir()
	engine := NewEngine(t.Context(), db, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {geminiDir},
		},
		Machine: "local",
	})

	projectsPath := filepath.Join(geminiDir, "projects.json")
	dbtest.WriteTestFile(
		t,
		projectsPath,
		[]byte(`{"projects":{"/Users/alice/code/sample":"alias"}}`),
	)
	sessionPath := filepath.Join(
		geminiDir, "tmp", "alias", "chats", "session-001.json",
	)
	dbtest.WriteTestFile(t, sessionPath, []byte("{}"))

	files := requireClassifyPaths(t, engine, []string{projectsPath})
	require.Len(t, files, 1)
	assert.Equal(t, sessionPath, files[0].Path)
	assert.Equal(t, parser.AgentGemini, files[0].Agent)
	assert.False(t, files[0].ForceParse,
		"metadata fan-out relies on hash-aware freshness, not forced parses")
}

func TestProviderChangedPathForceParseGeminiMetadata(t *testing.T) {
	sessionPath := filepath.Join("root", "tmp", "alias", "chats", "session-1.json")
	tests := []struct {
		name      string
		eventPath string
		eventKind string
		want      bool
	}{
		{
			name:      "projects.json write fan-out is not forced",
			eventPath: filepath.Join("root", "projects.json"),
			eventKind: "write",
			want:      false,
		},
		{
			name:      "trustedFolders.json write fan-out is not forced",
			eventPath: filepath.Join("root", "trustedFolders.json"),
			eventKind: "write",
			want:      false,
		},
		{
			name:      "projects.json remove keeps the force",
			eventPath: filepath.Join("root", "projects.json"),
			eventKind: "remove",
			want:      true,
		},
		{
			name:      "session event for another session stays forced",
			eventPath: filepath.Join("root", "tmp", "alias", "chats", "session-2.json"),
			eventKind: "write",
			want:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := providerChangedPathForceParse(
				parser.AgentGemini, sessionPath, tt.eventPath, tt.eventKind,
				parser.ProviderMigrationProviderAuthoritative,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestProviderChangedPathForceParseHermesStateEvent(t *testing.T) {
	t.Parallel()
	home := filepath.Join("root", "profile#one")
	stateDB := filepath.Join(home, "state.db")
	tests := []struct {
		name       string
		sourcePath string
		eventPath  string
		eventKind  string
		want       bool
	}{
		{
			name:       "orphan transcript under a directory named with # is not forced",
			sourcePath: filepath.Join(home, "sessions", "orphan.jsonl"),
			eventPath:  stateDB,
			eventKind:  "write",
			want:       false,
		},
		{
			// A transcript event resolves to the session's state.db member
			// when the database owns that session.
			name:       "transcript event resolving to its state.db member stays forced",
			sourcePath: stateDB + "#member",
			eventPath:  filepath.Join(home, "sessions", "member.jsonl"),
			eventKind:  "write",
			want:       true,
		},
		{
			name:       "orphan transcript remove keeps the force",
			sourcePath: filepath.Join(home, "sessions", "orphan.jsonl"),
			eventPath:  stateDB,
			eventKind:  "remove",
			want:       true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := providerChangedPathForceParse(
				parser.AgentHermes, tt.sourcePath, tt.eventPath, tt.eventKind,
				parser.ProviderMigrationProviderAuthoritative,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOpenCodeUsageOnlyArchiveRejectsOrdinalReuse(t *testing.T) {
	t.Parallel()
	// A source that lost a message and gained a later one can present a new
	// row at the vanished ordinal with larger token counts. Identity comes
	// from the storage message ID, so the replacement does not match.
	stored := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_lost",
		Model:      "model-a",
		TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
	}}
	parsed := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_new",
		Model:      "model-a",
		TokenUsage: []byte(`{"input_tokens":500,"output_tokens":400}`),
	}}

	require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
		"a different message at the same ordinal cannot replace stored usage")
}

func TestOpenCodeUsageOnlyArchiveRejectsReplacedSubagentLink(t *testing.T) {
	t.Parallel()
	stored := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_a", Model: "model-a",
		ToolCalls: []db.ToolCall{{
			ToolName: "subagent", Category: "Task",
			ToolUseID: "call-1", SubagentSessionID: "child-1",
		}},
	}}
	parsed := []db.Message{{
		Ordinal: 3, Role: "assistant", SourceUUID: "msg_a", Model: "model-a",
		ToolCalls: []db.ToolCall{{
			ToolName: "subagent", Category: "Task",
			ToolUseID: "call-2", SubagentSessionID: "child-2",
		}},
	}}

	require.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored),
		"a same-count replacement cannot drop a retained delegation link")
}

func TestOpenCodeUsageOnlyPreservesModelWithoutTokens(t *testing.T) {
	t.Parallel()
	stored := []db.Message{{Role: "assistant", Ordinal: 0, SourceUUID: "message-a", Model: "model-a"}}
	parsed := []db.Message{{Role: "assistant", Ordinal: 0, SourceUUID: "message-a"}}
	assert.True(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored))
	parsed[0].Model = "model-b"
	assert.False(t, openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored), "a complete model correction remains allowed")
}

func TestReconcileWatchRootsAfterConstructorCancellation(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	cancel()
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	assert.True(t, engine.LastReconciliationResult().Complete)
}

func TestProviderStoredFreshnessDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                         string
		agent                        parser.AgentType
		mtime                        int64
		required, changedHash, stale bool
		project                      string
		want                         bool
		wantReads                    int32
	}{
		{name: "optional hash with matching stats", agent: parser.AgentVibe, mtime: 100, want: true},
		{name: "stat mismatch rejects before hash", agent: parser.AgentOpenCode, mtime: 200, required: true},
		{name: "required matching hash", agent: parser.AgentOpenCode, mtime: 100, required: true, want: true, wantReads: 1},
		{name: "required changed hash", agent: parser.AgentOpenCode, mtime: 100, required: true, changedHash: true, wantReads: 1},
		{name: "hash overrides shared stat", agent: parser.AgentHermes, mtime: 200, want: true, wantReads: 1},
		{name: "stale data version", agent: parser.AgentVibe, mtime: 100, stale: true},
		{name: "project needs reparse", agent: parser.AgentVibe, mtime: 100, project: "_home_user_app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			archive := openTestDB(t)
			const path = "/data/source"
			stored := sourcedb.VirtualContainerMemberFreshness{Agent: string(tc.agent), Project: "app", MTimeNS: 100, Hash: "digest", DataVersion: db.CurrentDataVersion()}
			if tc.project != "" {
				stored.Project = tc.project
			}
			if tc.stale {
				stored.DataVersion = 0
			}
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `INSERT INTO sessions
					(id, project, agent, file_path, file_size, file_mtime, file_hash, data_version)
					VALUES ('session', ?, ?, ?, 0, ?, ?, ?)`, stored.Project, stored.Agent, path, stored.MTimeNS, stored.Hash, stored.DataVersion)
				return err
			}))
			reads := countSessionFileHashReads(t, archive)
			fp := parser.SourceFingerprint{MTimeNS: tc.mtime, Hash: "digest"}
			if tc.changedHash {
				fp.Hash = "changed"
			}
			e := &Engine{db: archive}
			unchanged := e.providerSourceUnchangedInDB(t.Context(), parser.SourceRef{Provider: tc.agent, DisplayPath: path}, fp,
				parser.ProviderSyncSemantics{FingerprintHashRequiredForFreshness: tc.required}, nil)
			assert.Equal(t, tc.want, unchanged)
			assert.Equal(t, tc.wantReads > 0, reads.Load() > 0,
				"whether the freshness check reads the stored hash")
		})
	}
}

// countSessionFileHashReads counts statement compilations that read
// sessions.file_hash. Serving readers cache prepared statements, so repeated
// executions of the same SQL count once: use it to tell whether a path reads
// the hash at all, not how many times it runs a query.
func countSessionFileHashReads(t *testing.T, archive *archivedb.DB) *atomic.Int32 {
	t.Helper()
	reads := &atomic.Int32{}
	reader := archive.Reader()
	conn, err := reader.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(interface {
			RegisterAuthorizer(func(int, string, string, string) int)
		}).RegisterAuthorizer(func(op int, table, column, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "sessions" && column == "file_hash" {
				reads.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	return reads
}

func TestDBBackedProcessingFailureCountsWithoutLosingDiscovery(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "baseline-db-backed"
	root := t.TempDir()
	path := filepath.Join(root, "failed.db")
	provider := &baselineDBBackedProvider{
		Def:         parser.AgentDef{Type: agent},
		Caps:        parser.Capabilities{Source: parser.SourceCapabilities{StreamingDiscovery: parser.CapabilitySupported}},
		sources:     []parser.SourceRef{{Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path}},
		parseErrKey: path, fingerprintCalls: make(map[string]int), parseCalls: make(map[string]int),
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
		ProviderFactories: []parser.ProviderFactory{baselineDBBackedFactory{provider: provider}},
	})
	t.Cleanup(engine.Close)
	stats := SyncStats{}
	aborted := engine.syncProviderDBBackedAgent(t.Context(), agent, string(agent), syncWriteDefault, false, newRootSyncScope([]string{root}), &stats, func(int, int) {}, nil)
	require.False(t, aborted)
	require.Equal(t, 1, stats.Failed)
	require.Equal(t, 1, stats.providerFailures)
	require.True(t, stats.AuthoritativeDiscoveryComplete())
	stats.providerFailures++
	require.False(t, stats.AuthoritativeDiscoveryComplete())
}

func TestChunkHasRealUserPrompt(t *testing.T) {
	t.Run("Codex", func(t *testing.T) {
		row := parser.ParsedMessage{Role: parser.RoleUser, Content: "orphan result", SourceSubtype: parser.SourceSubtypeToolResult}
		assert.False(t, chunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.SourceSubtype = ""
		row.Content = "<system-reminder>context</system-reminder>"
		assert.True(t, chunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.CodexImported = true
		assert.False(t, chunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.Content += " repair"
		assert.True(t, chunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
	})
	t.Run("Claude", func(t *testing.T) {
		attachment := "![image](asset://" + strings.Repeat("a", 64) + ".png)"
		row := parser.ParsedMessage{Role: parser.RoleUser, Content: attachment}
		assert.False(t, chunkHasRealUserPrompt(parser.AgentClaude, []parser.ParsedMessage{row}))
		row.Content += "\n\nReview this screenshot"
		assert.True(t, chunkHasRealUserPrompt(parser.AgentClaude, []parser.ParsedMessage{row}))
	})
}

func TestInlineStartupQueuesFailedFileRetry(t *testing.T) {
	t.Parallel()
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			t.Parallel()
			fixture := missingParentReconciliationFixture(t, parser.AgentCodex, 10)
			if !deferred {
				outcome := fixture.provider.parseOutcomes[fixture.deferredPath]
				outcome.Results[0].DataVersion = parser.DataVersionCurrent
				fixture.provider.parseOutcomes[fixture.deferredPath] = outcome
			}
			failedPath := fixture.sources[7].Key
			fixture.provider.faults = map[string]*streamingFault{failedPath: {action: "fail"}}
			var batches []WatchBatch
			fixture.engine.onRebuildDeferred = func(batch WatchBatch) bool {
				batches = append(batches, batch)
				return true
			}

			stats, ran, err := fixture.engine.RunStartupSyncFallback(t.Context(), nil)
			require.NoError(t, err)
			require.True(t, ran)
			require.True(t, stats.OnlyFileFailures())
			require.Len(t, batches, 1)
			assert.Contains(t, batches[0].Paths, failedPath)
			if deferred {
				assert.Contains(t, batches[0].Paths, fixture.deferredPath)
			}
			assert.True(t, fixture.engine.startupReconciledStats.fileRetryScheduled)
		})
	}
}

func TestStartupFallbackRecovery(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"none", "missing source mark", "recovery page", "recovered deferred", "second vanish"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			fixture := missingParentReconciliationFixture(t, parser.AgentCodex, 10)
			database, root, sources, deferredPath, provider, engine := fixture.database, fixture.root, fixture.sources, fixture.deferredPath, fixture.provider, fixture.engine
			outcome := provider.parseOutcomes[deferredPath]
			var retry WatchBatch
			if fault == "none" {
				engine.onRebuildDeferred = func(batch WatchBatch) bool { retry = batch; return true }
			} else if fault != "recovered deferred" {
				outcome.Results[0].DataVersion = parser.DataVersionCurrent
			}
			provider.parseOutcomes[deferredPath] = outcome
			if fault == "missing source mark" {
				engine.SyncAll(t.Context(), nil)
				engine.Close()
				engine = NewEngine(t.Context(), database, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local",
					ProviderFactories:      []parser.ProviderFactory{manyStreamingFactory{provider}},
					ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative},
				})
				t.Cleanup(engine.Close)
				require.NoError(t, os.WriteFile(sources[7].Key, []byte("changed source"), 0o600))
				require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_missing_source BEFORE UPDATE OF source_missing_at ON sessions WHEN NEW.source_missing_at IS NOT NULL BEGIN SELECT RAISE(FAIL, 'missing source mark failed'); END`)
					return err
				}))
			}
			provider.faults = map[string]*streamingFault{sources[7].Key: {action: "vanish"}}
			if fault == "recovered deferred" || fault == "second vanish" {
				require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
					return err
				}))
			}
			switch fault {
			case "recovered deferred":
				provider.faults[deferredPath] = &streamingFault{pass: 1, action: "recover"}
			case "second vanish":
				engine.onRebuildDeferred = func(batch WatchBatch) bool { retry = batch; return true }
				provider.faults[sources[8].Key] = &streamingFault{pass: 1, action: "vanish", refresh: true}
			case "recovery page":
				_, err := os.Stat(sources[9].Key)
				require.NoError(t, err)
				provider.faults[sources[9].Key] = &streamingFault{pass: 1, action: "fail", refresh: true}
			}
			stats, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
			require.True(t, ran)
			if fault != "recovered deferred" {
				for _, injected := range provider.faults {
					assert.True(t, injected.fired.Load())
				}
			}
			switch fault {
			case "recovered deferred":
				require.NoError(t, err)
				assert.Zero(t, stats.Deferred)
				assert.Empty(t, stats.deferredRetryPaths)
				child, childErr := database.GetSession(t.Context(), "forked-child")
				require.NoError(t, childErr)
				require.NotNil(t, child)
				assert.Equal(t, db.CurrentDataVersion(), child.DataVersion)
				pending, pendingErr := database.ScopedUpgradePending(t.Context())
				require.NoError(t, pendingErr)
				assert.False(t, pending)
			case "none":
				require.NoError(t, err)
				assert.Contains(t, retry.Paths, deferredPath)
				assert.True(t, engine.StartupReconciled())
			case "second vanish":
				require.NoError(t, err)
				assert.True(t, engine.StartupReconciled(), "stats=%+v", stats)
				pending, pendingErr := database.ScopedUpgradePending(t.Context())
				require.NoError(t, pendingErr)
				assert.False(t, pending)
				assert.False(t, retry.FullSync)
			default:
				assert.False(t, engine.StartupReconciled(), "stats=%+v err=%v", stats, err)
				switch fault {
				case "missing source mark":
					assert.Equal(t, 1, stats.providerFailures)
					assert.Equal(t, 10, stats.TotalSessions, "recovery must stop when the missing-source write fails")
				case "recovery page":
					assert.True(t, stats.Aborted)
					assert.Equal(t, 1, stats.Failed)
				}
			}
		})
	}
}

func TestClearRecoveredDeferredKeepsOtherSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	recovered := filepath.Join(root, "recovered.jsonl")
	other := filepath.Join(root, "other.jsonl")
	stats := SyncStats{}
	stats.recordDeferred(recovered)
	stats.recordDeferred(recovered)
	stats.recordDeferred(other)
	all := []parser.DiscoveredFile{{Agent: parser.AgentCodex, Path: recovered}, {Agent: parser.AgentClaude, Path: other}}
	clearRecoveredDeferred(&stats, parser.AgentCodex, []string{root}, all)
	assert.Equal(t, 1, stats.Deferred)
	assert.Equal(t, []string{other}, stats.DeferredRetryBatch().Paths)
}

func TestGrokWorktreeResolverSkipsProtectedPaths(t *testing.T) {
	home := t.TempDir()
	original := evalSymlinks
	t.Cleanup(func() { evalSymlinks = original })
	for _, tc := range []struct {
		root, repo string
		linked     bool
	}{
		{filepath.Join(home, "work"), filepath.Join(home, "repo"), true},
		{filepath.Join(home, "work"), filepath.Join(home, "Documents", "repo"), false},
		{filepath.Join(home, "Documents", "work"), filepath.Join(home, "repo"), false},
	} {
		var probed []string
		evalSymlinks = func(path string) (string, error) {
			probed = append(probed, path)
			return path, nil
		}
		e := &Engine{goos: "darwin", homeDir: home, projectIdentityCache: map[string]projectIdentityCacheEntry{
			"local\x00" + tc.root: {rootPath: tc.root, repositoryPath: tc.repo, worktreeRootPath: tc.root, worktreeKind: export.WorktreeLinked, expiresAt: time.Now().Add(time.Hour)},
		}}
		s := db.Session{ID: "grok:test", Project: "test", Machine: "local", Agent: "grok", Cwd: tc.root}
		pw := pendingWrite{sess: parser.ParsedSession{Cwd: tc.root, SourceRootPath: tc.root, SourceRepositoryPath: tc.repo}}
		obs, ok := e.projectIdentityObservationForFullParse(t.Context(), pw, s)
		require.True(t, ok)
		if tc.linked {
			assert.Equal(t, export.WorktreeLinked, obs.WorktreeRelationship)
			assert.ElementsMatch(t, []string{tc.root, tc.repo}, probed)
		} else {
			assert.Equal(t, export.WorktreeUnknown, obs.WorktreeRelationship)
			assert.Empty(t, probed)
		}
	}
}

func TestInlineStartupQueueRejectionKeepsPending(t *testing.T) {
	for _, tc := range []struct {
		name    string
		watcher bool
		accept  bool
		pending bool
	}{
		{name: "rejected", watcher: true, pending: true},
		{name: "accepted", watcher: true, accept: true},
		{name: "no watcher"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := missingParentReconciliationFixture(t, parser.AgentCodex, 10)
			outcome := fixture.provider.parseOutcomes[fixture.deferredPath]
			outcome.Results[0].DataVersion = parser.DataVersionCurrent
			fixture.provider.parseOutcomes[fixture.deferredPath] = outcome
			fixture.provider.faults = map[string]*streamingFault{fixture.sources[7].Key: {action: "fail"}}
			if tc.watcher {
				fixture.engine.onRebuildDeferred = func(WatchBatch) bool { return tc.accept }
			}
			require.NoError(t, fixture.database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
				return err
			}))
			stats, ran, err := fixture.engine.RunStartupSyncFallback(t.Context(), nil)
			require.NoError(t, err)
			require.True(t, ran)
			require.True(t, stats.OnlyFileFailures())
			assert.Equal(t, !tc.pending, fixture.engine.StartupReconciled())
			pending, err := fixture.database.ScopedUpgradePending(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.pending, pending)
		})
	}
}

func TestInlineStartupDeferredScopedUpgrade(t *testing.T) {
	for _, accept := range []bool{true, false} {
		t.Run(fmt.Sprintf("accept=%t", accept), func(t *testing.T) {
			fixture := missingParentReconciliationFixture(t, parser.AgentCodex, 10)
			var batches []WatchBatch
			fixture.engine.onRebuildDeferred = func(batch WatchBatch) bool {
				batches = append(batches, batch)
				return accept
			}
			require.NoError(t, fixture.database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
				return err
			}))
			stats, ran, err := fixture.engine.RunStartupSyncFallback(t.Context(), nil)
			require.NoError(t, err)
			require.True(t, ran)
			require.Positive(t, stats.Deferred)
			require.Zero(t, stats.Failed)
			pending, err := fixture.database.ScopedUpgradePending(t.Context())
			require.NoError(t, err)
			assert.Equal(t, !accept, pending)
			if accept {
				require.Len(t, batches, 1)
				assert.Contains(t, batches[0].Paths, fixture.deferredPath)
			} else {
				require.NotEmpty(t, batches)
			}
		})
	}
}

func TestEngine_SyncPathsReasonixEventLog(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentReasonix: {root}},
		Machine:   "local",
	})
	dir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	checkpoint := filepath.Join(dir, "chat.jsonl")
	events := filepath.Join(dir, "chat.events.jsonl")
	require.NoError(t, os.WriteFile(checkpoint, []byte(`{"role":"user","content":"original"}`), 0o644))
	engine.SyncPaths([]string{checkpoint})
	for _, content := range []string{"first", "other"} {
		log := `{"schema_version":1,"type":"replace","messages":[{"role":"user","content":"original"}]}
{"schema_version":1,"type":"append","message_index":1,"messages":[{"role":"assistant","content":"` + content + `"}]}`
		require.NoError(t, os.WriteFile(events, []byte(log), 0o644))
		engine.SyncPaths([]string{events})
		msgs, err := database.GetAllMessages(t.Context(), "reasonix:chat")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, content, msgs[1].Content)
	}
}

func TestClaudeLocalCommandOutcome(t *testing.T) {
	const stamp = "2024-01-01T00:00:00Z"
	const exit = "<command-name>/exit</command-name><command-message>exit</command-message><command-args></command-args>"
	for _, name := range []string{"exit", "append"} {
		t.Run(name, func(t *testing.T) {
			fx := newEngineFixture(t)
			t.Cleanup(fx.engine.Close)
			b := testjsonl.NewSessionBuilder().AddClaudeUser(stamp, "Explain this").AddClaudeAssistant(stamp, "Done.")
			path := filepath.Join(fx.claudeDir, "project", "commands.jsonl")
			if name == "append" {
				dbtest.WriteTestFile(t, path, []byte(b.String()))
				require.Equal(t, 1, fx.engine.SyncAll(t.Context(), nil).Synced)
			}
			b.AddClaudeUser(stamp, exit)
			dbtest.WriteTestFile(t, path, []byte(b.String()))
			if name == "append" {
				require.NoError(t, fx.engine.SyncSingleSession("commands"))
			} else {
				require.Equal(t, 1, fx.engine.SyncAll(t.Context(), nil).Synced)
			}
			s, err := fx.db.GetSessionFull(t.Context(), "commands")
			require.NoError(t, err)
			require.NotNil(t, s)
			assert.Equal(t, "assistant", s.EndedWithRole)
			assert.Equal(t, "completed", s.Outcome)
			require.NotNil(t, s.HealthScore)
			assert.Equal(t, 100, *s.HealthScore)
		})
	}
}

func qwenPawHistoryFixture(t *testing.T, blocked ...string) (*archivedb.DB, func(string) []db.Message) {
	t.Helper()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	dir := filepath.Join(root, "default", "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	e := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentQwenPaw: {root}}, Machine: "local",
		BlockedResultCategories: blocked,
	})
	const id = "qwenpaw:default:chat"
	save := func(data string) []db.Message {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "chat.json"), []byte(data), 0o600))
		e.SyncAll(ctx, nil)
		msgs, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		return msgs
	}
	t.Cleanup(e.Close)

	return database, save
}

func TestQwenPawConvertedHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, save := qwenPawHistoryFixture(t)
	const id = "qwenpaw:default:chat"
	msgs := save(`{"agent":{"memory":{"content":[
		[{"role":"user","timestamp":"2026-05-04 10:00:00","content":[{"type":"text","text":"continue"}]},[]],
		[{"role":"assistant","timestamp":"2026-05-04 10:00:01","content":[{"type":"tool_use","id":"a","name":"read_file"}]},[]],
		[{"role":"user","timestamp":"2026-05-04 10:00:01","content":[{"type":"file","filename":"a.pdf","source":{"type":"url","url":"/a.pdf"}},{"type":"text","text":"continue"}]},[]],
		[{"role":"assistant","timestamp":"2026-05-04 10:00:01","content":[{"type":"tool_use","id":"b","name":"read_file"}]},[]],
		[{"role":"user","timestamp":"2026-05-04 10:00:02","content":[{"type":"text","text":"done"},{"type":"tool_result","id":"b","output":"full output"}]},[]],
		[{"role":"assistant","timestamp":"2026-05-04 10:00:03","content":[{"type":"text","text":"first"}]},[]],
		[{"role":"assistant","timestamp":"2026-05-04 10:00:03","content":[{"type":"text","text":"sec\u0000ond"}]},[]]
	]}}}`)
	require.Len(t, msgs, 7)
	_, err := database.PinMessage(ctx, id, msgs[2].ID, nil)
	require.NoError(t, err)
	_, err = database.PinMessage(ctx, id, msgs[3].ID, nil)
	require.NoError(t, err)
	const window = `{"agent":{"state":{"context":[
		{"id":"prompt","role":"user","created_at":"2026-05-04T10:00:01","content":[{"type":"text","text":"File 'a.pdf' is available at: /a.pdf"},{"type":"text","text":"continue"}]},
		{"id":"call","role":"assistant","created_at":"2026-05-04T10:00:01","content":[{"type":"tool_call","id":"b","name":"read_file","input":"{}"}]},
		{"id":"result","name":"user","role":"assistant","created_at":"2026-05-04T10:00:02","content":[{"type":"text","text":"done"},{"type":"tool_result","id":"b","output":"full output"}]},
		{"id":"next","role":"assistant","content":[{"type":"tool_call","id":"c","name":"read_file"}]},
		{"id":"reply","role":"assistant","created_at":"2026-05-04T10:00:03","content":[{"type":"text","text":"sec\u0000ond"}]}
	]}}}`
	for _, data := range []string{window, strings.Replace(window, "full output", "[scroll folded] old tool result content cleared", 1), `{"agent":{"state":{"context":[]}}}`} {
		msgs = save(data)
		require.Len(t, msgs, 8)
		assert.Equal(t, "call", msgs[3].SourceUUID)
		assert.Equal(t, "prompt", msgs[2].SourceUUID)
	}
	msgs = save(`{"agent":{"state":{"context":[{"id":"again","role":"user","created_at":"2026-05-04T10:00:04","content":[{"type":"text","text":"continue"}]}]}}}`)
	require.Len(t, msgs, 9)
	for i, content := range []string{"continue", "", "File 'a.pdf' is available at: /a.pdf\ncontinue", "", "done", "first", "", "second", "continue"} {
		assert.Equal(t, i, msgs[i].Ordinal)
		assert.Equal(t, content, msgs[i].Content)
	}
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[3].ToolCalls, 1)
	assert.Equal(t, "a", msgs[1].ToolCalls[0].ToolUseID)
	assert.Equal(t, "b", msgs[3].ToolCalls[0].ToolUseID)
	assert.Equal(t, "full output", msgs[3].ToolCalls[0].ResultContent)
	assert.Equal(t, "next", msgs[6].SourceUUID)
	assert.Equal(t, "reply", msgs[7].SourceUUID)
	pins, err := database.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	assert.ElementsMatch(t, []int64{msgs[2].ID, msgs[3].ID}, []int64{pins[0].MessageID, pins[1].MessageID})
}

func TestQwenPawConvertedHistoryUsageOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	dir := filepath.Join(root, "default", "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	e := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentQwenPaw: {root}},
		Machine:   "local", ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(e.Close)
	const id = "qwenpaw:default:chat"
	for _, data := range []string{
		`{"agent":{"memory":{"content":[
			[{"role":"user","timestamp":"2026-05-04 10:00:00","content":[{"type":"text","text":"read"}]},[]],
			[{"role":"assistant","timestamp":"2026-05-04 10:00:01","content":[{"type":"tool_use","id":"a","name":"read_file"}]},[]]
		]}}}`,
		`{"agent":{"state":{"context":[
			{"id":"prompt","role":"user","created_at":"2026-05-04T10:00:00","content":[{"type":"text","text":"read"}]},
			{"id":"call","role":"assistant","created_at":"2026-05-04T10:00:01","content":[{"type":"tool_call","id":"a","name":"read_file","input":"{}"}]}
		]}}}`,
		`{"agent":{"state":{"context":[]}}}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "chat.json"), []byte(data), 0o600))
		e.SyncAll(ctx, nil)
		session, err := database.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, 2, session.MessageCount)
		assert.Equal(t, 1, session.UserMessageCount)
		msgs, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chat.json"), []byte(`{"agent":{"state":{"context":[
		{"id":"again","role":"user","created_at":"2026-05-04T10:00:02","content":[{"type":"text","text":"again"}]},
		{"id":"auto","role":"user","metadata":{"qwenpaw_tag":"auto_continue"},"created_at":"2026-05-04T10:00:03","content":[]}
	]}}}`), 0o600))
	e.SyncAll(ctx, nil)
	session, err := database.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 4, session.MessageCount)
	assert.Equal(t, 2, session.UserMessageCount)
}

func TestQwenPawConvertedHistoryPrefersExactMatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, save := qwenPawHistoryFixture(t)
	const id = "qwenpaw:default:chat"
	msgs := save(`{"agent":{"memory":{"content":[
		[{"role":"user","timestamp":"2026-05-04 10:00:00","content":[{"type":"text","text":"yes"}]},[]],
		[{"role":"user","timestamp":"2026-05-04 10:00:00","content":[{"type":"text","text":"yes\nplease"}]},[]]
	]}}}`)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, id, msgs[1].ID, nil)
	require.NoError(t, err)
	msgs = save(`{"agent":{"state":{"context":[
		{"id":"prompt","role":"user","created_at":"2026-05-04T10:00:00","content":[{"type":"text","text":"yes\nplease"}]}
	]}}}`)
	require.Len(t, msgs, 2)
	assert.Equal(t, "yes", msgs[0].Content)
	assert.Equal(t, "prompt", msgs[1].SourceUUID)
	pins, err := database.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, msgs[1].ID, pins[0].MessageID)
}

func TestQwenPawDistinctIDsAfterClear(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{"with ID": "old", "without ID": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, save := qwenPawHistoryFixture(t)
			require.Len(t, save(`{"agent":{"memory":{"content":[
				[{"id":"`+id+`","role":"user","timestamp":"2026-05-04 10:00:00","content":[{"type":"text","text":"hello"}]},[]]
			]}}}`), 1)
			save(`{"agent":{"state":{"context":[]}}}`)
			msgs := save(`{"agent":{"state":{"context":[
				{"id":"new","role":"user","created_at":"2026-05-04T10:00:00","content":[{"type":"text","text":"hello\nnew"}]}
			]}}}`)
			require.Len(t, msgs, 2)
			assert.Equal(t, id, msgs[0].SourceUUID)
			assert.Equal(t, "new", msgs[1].SourceUUID)
		})
	}
}

func TestQwenPawConvertedHistoryKeepsThinkingWithoutID(t *testing.T) {
	t.Parallel()
	_, save := qwenPawHistoryFixture(t)
	require.Len(t, save(`{"agent":{"memory":{"content":[
		[{"role":"assistant","timestamp":"2026-05-04 10:00:00","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"done"}]},[]]
	]}}}`), 1)
	msgs := save(`{"agent":{"state":{"context":[
		{"id":"reply","role":"assistant","created_at":"2026-05-04T10:00:00","content":[{"type":"text","text":"done"}]}
	]}}}`)
	require.Len(t, msgs, 1)
	assert.Equal(t, "reply", msgs[0].SourceUUID)
	assert.Equal(t, "plan", msgs[0].ThinkingText)
	assert.True(t, msgs[0].HasThinking)
}

func TestQwenPawBlockedToolOutputCompletesLater(t *testing.T) {
	t.Parallel()
	_, save := qwenPawHistoryFixture(t, "Read")
	const call = `{"id":"call","role":"assistant","content":[{"type":"tool_call","id":"b","name":"read_file"}]}`
	require.Len(t, save(`{"agent":{"state":{"context":[`+call+`]}}}`), 1)
	msgs := save(`{"agent":{"state":{"context":[` + call + `,
		{"id":"result","role":"assistant","content":[{"type":"tool_result","id":"b","output":"full output"}]}
	]}}}`)
	require.NotEmpty(t, msgs)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Empty(t, msgs[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len("full output"), msgs[0].ToolCalls[0].ResultContentLength)

	msgs = save(`{"agent":{"state":{"context":[` + call + `,
		{"id":"result","role":"assistant","content":[{"type":"tool_result","id":"b","output":"[scroll folded] old tool result content cleared"}]}
	]}}}`)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Empty(t, msgs[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len("full output"), msgs[0].ToolCalls[0].ResultContentLength)
}

func TestQwenPawToolOutputGrows(t *testing.T) {
	t.Parallel()
	_, save := qwenPawHistoryFixture(t)
	const window = `{"agent":{"state":{"context":[
		{"id":"call","role":"assistant","content":[{"type":"tool_call","id":"b","name":"read_file"}]},
		{"id":"result","role":"assistant","content":[{"type":"tool_result","id":"b","output":"first"}]}
	]}}}`
	for _, output := range []string{"[scroll folded] old tool result content cleared", "first", "first line and more"} {
		msgs := save(strings.Replace(window, "first", output, 1))
		require.NotEmpty(t, msgs)
		require.Len(t, msgs[0].ToolCalls, 1)
		assert.Equal(t, output, msgs[0].ToolCalls[0].ResultContent)
	}
}

func TestQwenPawResyncRestoresHiddenToolContent(t *testing.T) {
	t.Parallel()
	transcripts := EngineConfig{ArchiveContent: config.ArchiveContentTranscripts}
	for name, tc := range map[string]struct {
		first EngineConfig
		// compacted is the output the source holds at the resync.
		compacted string
	}{
		"unblocked tool":                    {first: EngineConfig{BlockedResultCategories: []string{"Read"}}},
		"transcripts to full":               {first: transcripts},
		"transcripts to full after folding": {first: transcripts, compacted: "[scroll folded]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "sessions.db")
			root := t.TempDir()
			write := func(output string) {
				dbtest.WriteTestFile(t, filepath.Join(root, "default", "sessions", "chat.json"), []byte(`{"agent":{"state":{"context":[
					{"id":"call","role":"assistant","content":[{"type":"tool_call","id":"b","name":"read_file","input":"{\"path\":\"a\"}"}]},
					{"id":"result","role":"assistant","content":[{"type":"tool_result","id":"b","output":"`+output+`"}]}
				]}}}`))
			}
			write("full output")
			sync := func(cfg EngineConfig, run func(*Engine)) db.ToolCall {
				t.Helper()
				cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentQwenPaw: {root}}
				cfg.Machine = "local"
				// A new handle per run, as after a restart with changed settings.
				database, err := archivedb.Wrap(db.Open(ctx, path))
				require.NoError(t, err)
				defer database.Close()
				e := NewEngine(ctx, database, cfg)
				defer e.Close()
				run(e)
				msgs, err := database.GetAllMessages(ctx, "qwenpaw:default:chat")
				require.NoError(t, err)
				require.NotEmpty(t, msgs)
				require.Len(t, msgs[0].ToolCalls, 1)
				return msgs[0].ToolCalls[0]
			}
			hidden := sync(tc.first, func(e *Engine) { e.SyncAll(ctx, nil) })
			require.Empty(t, hidden.ResultContent)
			require.Equal(t, len("full output"), hidden.ResultContentLength)

			want := "full output"
			if tc.compacted != "" {
				write(tc.compacted)
				// Transcript-only storage kept the length but not the output.
				want = ""
			}
			call := sync(EngineConfig{}, func(e *Engine) {
				require.False(t, e.ResyncAll(ctx, nil).Aborted)
			})
			assert.Equal(t, want, call.ResultContent)
			assert.Equal(t, len("full output"), call.ResultContentLength)
			assert.JSONEq(t, `{"path":"a"}`, call.InputJSON)
		})
	}
}

func TestQwenPawResyncPreparesSavedHistoriesAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	chats := []string{"one", "two", "three"}
	write := func(context string) {
		for _, chat := range chats {
			dbtest.WriteTestFile(t, filepath.Join(root, "default", "sessions", chat+".json"),
				[]byte(`{"agent":{"state":{"context":[`+context+`]}}}`))
		}
	}
	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	e := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentQwenPaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(e.Close)

	older := `{"id":"old","role":"user","content":[{"type":"text","text":"older"}]},`
	newer := `{"id":"new","role":"user","content":[{"type":"text","text":"newer"}]}`
	write(older + newer)
	e.SyncAll(ctx, nil)
	write(newer)
	require.False(t, e.ResyncAll(ctx, nil).Aborted)

	for _, chat := range chats {
		msgs, err := database.GetAllMessages(ctx, "qwenpaw:default:"+chat)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
	}
	// A session prepared alone is written before the next one loads its history.
	assert.EqualValues(t, len(chats), e.phaseStats.Batches.Load())
}
