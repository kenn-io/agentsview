package sessionwrite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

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
	database := dbtest.OpenTestDB(t)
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
	writer := newTestWriter(t, database, &Writer{Machine: machine})
	pending := []PendingWrite{{Sess: parser.ParsedSession{
		ID: sessionID, Project: fallbackProject, Machine: machine,
		Agent: parser.AgentClaude, Cwd: cwd,
	}}}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	afterFailure, err := writer.PreserveUnavailableSourceProjects(
		canceled, pending,
	)
	require.Error(t, err)
	assert.False(t, afterFailure[0].sourceProjectResolved,
		"failed lookup must remain retryable")
	assert.Equal(t, fallbackProject, afterFailure[0].Sess.Project)

	afterRetry, err := writer.PreserveUnavailableSourceProjects(
		t.Context(), afterFailure,
	)
	require.NoError(t, err)
	assert.True(t, afterRetry[0].sourceProjectResolved)
	assert.Equal(t, originalProject, afterRetry[0].Sess.Project,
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
			database := dbtest.OpenTestDB(t)
			root := filepath.Join(t.TempDir(), "checkout")
			cwd := filepath.Join(root, "nested")
			storedSessionID := ApplyIDPrefixToID(tc.idPrefix, sessionID)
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
			writer := newTestWriter(t, database, &Writer{
				Machine: machine, IDPrefix: tc.idPrefix,
			})
			if tc.statErr != nil {
				writer.Stat = func(got string) (os.FileInfo, error) {
					assert.Equal(t, cwd, got)
					return nil, tc.statErr
				}
			}

			result, err := writer.PreserveUnavailableSourceProjects(
				t.Context(), []PendingWrite{{Sess: parser.ParsedSession{
					ID: sessionID, Project: tc.parsedProject,
					Machine: attributedMachine,
					Agent:   parser.AgentClaude, Cwd: cwd,
				}}},
			)
			require.NoError(t, err)
			require.Len(t, result, 1)
			assert.True(t, result[0].sourceProjectResolved)
			assert.Equal(t, want, result[0].Sess.Project)
			assert.Equal(t, sessionID, result[0].Sess.ID,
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
			writer := newTestWriter(t, dbtest.OpenTestDB(t), &Writer{
				Machine: "source-host", IDPrefix: "source-host~",
				DisableProjectDiscovery: disabled,
			})
			probes := 0
			writer.Stat = func(path string) (os.FileInfo, error) {
				assert.Equal(t, cwd, path)
				probes++
				return os.Stat(path)
			}
			result, err := writer.PreserveUnavailableSourceProjects(t.Context(),
				[]PendingWrite{{Sess: parser.ParsedSession{
					ID: "evener:session", Agent: parser.AgentEvener,
					Machine: "source-host", Project: "recorded-project", Cwd: cwd,
				}}},
			)
			require.NoError(t, err)
			require.Len(t, result, 1)
			assert.Equal(t, "recorded-project", result[0].Sess.Project)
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
	database := dbtest.OpenTestDB(t)
	home := t.TempDir()
	cwd := filepath.Join(home, "Downloads", "checkout")
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	writer := newTestWriter(t, database, &Writer{Machine: "test-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home
	writer.Stat = func(got string) (os.FileInfo, error) {
		assert.Fail(t, "stat must not touch a protected location", got)
		return nil, os.ErrNotExist
	}

	result, err := writer.PreserveUnavailableSourceProjects(
		t.Context(), []PendingWrite{{Sess: parser.ParsedSession{
			ID: "protected-source", Project: "protected-project",
			Machine: "test-machine", Agent: parser.AgentClaude, Cwd: cwd,
		}}},
	)

	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.True(t, result[0].sourceProjectResolved,
		"an unprobed session must be treated as resolved, not retried")
	assert.Equal(t, "protected-project", result[0].Sess.Project)
}

// TestPreserveUnavailableSourceProjectsSkipsProtectedSnapshotRoot pins that
// containment against a durable snapshot's root never resolves symlinks
// inside a guarded folder: the session cwd is vetted upstream, but the
// snapshot root is stored data that can predate protected-path gating. A
// refused root falls back to lexical containment, so the reconciliation
// completes without EvalSymlinks ever walking the guarded path.
func TestPreserveUnavailableSourceProjectsSkipsProtectedSnapshotRoot(t *testing.T) {
	database := dbtest.OpenTestDB(t)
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
	writer := newTestWriter(t, database, &Writer{Machine: "test-machine"})
	writer.Goos = "darwin"
	writer.HomeDir = home

	origEval := evalSymlinks
	t.Cleanup(func() { evalSymlinks = origEval })
	evalSymlinks = func(path string) (string, error) {
		if strings.HasPrefix(path, filepath.Join(home, "Documents")) {
			assert.Fail(t, "a protected snapshot root must not be resolved", path)
		}
		return origEval(path)
	}

	result, err := writer.PreserveUnavailableSourceProjects(
		t.Context(), []PendingWrite{{Sess: parser.ParsedSession{
			ID: sessionID, Project: "parser-fallback",
			Machine: "test-machine", Agent: parser.AgentClaude, Cwd: cwd,
		}}},
	)

	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.True(t, result[0].sourceProjectResolved)
	assert.Equal(t, "parser-fallback", result[0].Sess.Project,
		"a refused snapshot root that does not contain the cwd lexically "+
			"must leave the parsed project untouched")
}
