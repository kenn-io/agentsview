package sessionwrite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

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
	database := dbtest.OpenTestDB(t)
	root := filepath.Join(t.TempDir(), "missing-checkout")
	cwd := filepath.Join(root, "nested")
	path := filepath.Join(t.TempDir(), "session.jsonl")
	recordedAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	storedSessionID := ApplyIDPrefixToID(idPrefix, sessionID)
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
	writer := newTestWriter(t, database, &Writer{
		Machine: storedMachine, IDPrefix: idPrefix,
	})

	outcome := writer.WriteBatchWithOutcome([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID: sessionID, Project: fallbackProject, Machine: configuredLabel,
			Agent: parser.AgentClaude, Cwd: cwd,
			StartedAt: recordedAt, EndedAt: recordedAt,
			File: parser.FileInfo{Path: path, Mtime: recordedAt.UnixNano()},
		},
	}}, ModeDefault, true)

	require.Equal(t, 1, outcome.WrittenSessions)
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
	database := dbtest.OpenTestDB(t)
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
	writer := newTestWriter(t, database, &Writer{Machine: currentMachine})

	outcome := writer.WriteBatchWithOutcome([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID: sessionID, Project: fallbackProject, Machine: currentMachine,
			Agent: parser.AgentClaude, Cwd: cwd,
			StartedAt: recordedAt, EndedAt: recordedAt,
			File: parser.FileInfo{Path: path, Mtime: recordedAt.UnixNano()},
		},
	}}, ModeDefault, true)

	require.Equal(t, 1, outcome.WrittenSessions)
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
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local-machine"})
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	writes := []PendingWrite{
		{Sess: parser.ParsedSession{
			ID: sessionID, Project: "first-copy", Machine: "machine-z",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/a/session.jsonl", Hash: "same-copy"},
		}},
		{Sess: parser.ParsedSession{
			ID: sessionID, Project: "second-copy", Machine: "machine-a",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/b/session.jsonl", Hash: "same-copy"},
		}},
	}

	outcome := writer.WriteBatchWithOutcome(writes, ModeDefault, true)

	require.Equal(t, 2, outcome.WrittenSessions)
	require.Zero(t, outcome.FailedSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "machine-z", stored.Machine,
		"every same-batch copy must use the machine of the first ingestion")
}

func TestWriteBatchUnverifiedCopyKeepsStoredIdentitySnapshot(t *testing.T) {
	t.Parallel()
	const sessionID = "shared-native-id"
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local-machine"})
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	write := func(machine, project, path, hash, content string) PendingWrite {
		return PendingWrite{
			Sess: parser.ParsedSession{
				ID: sessionID, Project: project, Machine: machine,
				Agent: parser.AgentCopilot, Cwd: filepath.Dir(path),
				StartedAt: startedAt, EndedAt: startedAt, MessageCount: 1,
				File: parser.FileInfo{Path: path, Hash: hash},
			},
			Msgs: []parser.ParsedMessage{{
				Ordinal: 0, Role: parser.RoleUser, Content: content,
				Timestamp: startedAt,
			}},
		}
	}
	localPath := filepath.Join(t.TempDir(), "local.jsonl")
	foreignPath := filepath.Join(t.TempDir(), "foreign.jsonl")
	initial := writer.WriteBatchWithOutcome([]PendingWrite{
		write("local-machine", "local-project", localPath, "local-hash", "local content"),
	}, ModeDefault, true)
	require.Equal(t, 1, initial.WrittenSessions)
	require.Zero(t, initial.FailedSessions)

	copyWrite := writer.WriteBatchWithOutcome([]PendingWrite{
		write("foreign-machine", "foreign-project", foreignPath, "foreign-hash", "foreign content"),
	}, ModeBulk, true)

	assert.Equal(t, 1, copyWrite.WrittenSessions)
	assert.Zero(t, copyWrite.FailedSessions)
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
	original := dbtest.OpenTestDB(t)
	replacement := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, replacement, &Writer{Machine: "local-machine"})
	writer.ArchiveStore = original
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	write := func(machine, project, path string) PendingWrite {
		return PendingWrite{Sess: parser.ParsedSession{
			ID: sessionID, Project: project, Machine: machine,
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: path, Hash: "same-copy"},
		}}
	}

	first := writer.WriteBatchWithOutcome([]PendingWrite{
		write("machine-a", "first-copy", "/sources/a/session.jsonl"),
	}, ModeDefault, true)
	require.Equal(t, 1, first.WrittenSessions)
	require.Zero(t, first.FailedSessions)
	second := writer.WriteBatchWithOutcome([]PendingWrite{
		write("machine-b", "second-copy", "/sources/b/session.jsonl"),
	}, ModeDefault, true)
	require.Equal(t, 1, second.WrittenSessions)
	require.Zero(t, second.FailedSessions)

	stored, err := replacement.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "machine-a", stored.Machine,
		"a later rebuild batch must retain the first replacement write's machine")
}

func TestWriteBatchExistingEmptyMachineRemainsEmpty(t *testing.T) {
	t.Parallel()
	const sessionID = "legacy-empty-machine"
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "legacy", Machine: "",
		Agent: string(parser.AgentCopilot), FilePath: StrPtr("/sources/session.jsonl"),
	}))
	writer := newTestWriter(t, database, &Writer{Machine: "local-machine"})
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	outcome := writer.WriteBatchWithOutcome([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID: sessionID, Project: "refreshed", Machine: "archivebox",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/session.jsonl"},
		},
	}}, ModeDefault, true)

	require.Equal(t, 1, outcome.WrittenSessions)
	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Machine,
		"refreshing a legacy row must retain its stored empty attribution")
}

func TestWriteBatchResyncReplacementEmptyMachineRemainsEmpty(t *testing.T) {
	t.Parallel()
	const sessionID = "replacement-empty-machine"
	original := dbtest.OpenTestDB(t)
	replacement := dbtest.OpenTestDB(t)
	require.NoError(t, replacement.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "legacy", Machine: "",
		Agent: string(parser.AgentCopilot), FilePath: StrPtr("/sources/session.jsonl"),
	}))
	writer := newTestWriter(t, replacement, &Writer{Machine: "local-machine"})
	writer.ArchiveStore = original
	startedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	outcome := writer.WriteBatchWithOutcome([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID: sessionID, Project: "refreshed", Machine: "archivebox",
			Agent: parser.AgentCopilot, StartedAt: startedAt, EndedAt: startedAt,
			File: parser.FileInfo{Path: "/sources/session.jsonl"},
		},
	}}, ModeDefault, true)

	require.Equal(t, 1, outcome.WrittenSessions)
	stored, err := replacement.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Machine,
		"a rebuild must retain an empty attribution already in the replacement")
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
			assert.Equal(t, tc.wantSame, SameReconciliationSourcePath(tc.left, tc.right))
		})
	}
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
				ParentSessionID: StrPtr("parent-1"),
				FilePath:        StrPtr("/tmp/file"),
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
			wantParent:   StrPtr("host~parent-1"),
			wantFilePath: StrPtr("/tmp/file"),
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
				FilePath: StrPtr("/remote/path"),
			},
			msgs:         nil,
			wantSessID:   "box~x",
			wantFilePath: StrPtr("box:/remote/path"),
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
				ParentSessionID: StrPtr(""),
			},
			wantSessID: "h~z",
			wantParent: StrPtr(""),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := &Writer{
				IDPrefix:     tt.prefix,
				PathRewriter: tt.rewriter,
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
			got, _ := ToDBUsageEvents(tt.sessionID, tt.events)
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
	got, _ := ToDBUsageEvents("hermes:summary", []parser.ParsedUsageEvent{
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
	database := dbtest.OpenTestDB(t)
	e := &Writer{DB: database, IDPrefix: "host~"}

	ts := time.Unix(1700000000, 0).UTC()
	pw := PendingWrite{
		Sess: parser.ParsedSession{
			ID:           "antigravity:abc",
			Project:      "proj",
			Machine:      "host",
			Agent:        parser.AgentAntigravity,
			StartedAt:    ts,
			EndedAt:      ts,
			MessageCount: 1,
		},
		Msgs: []parser.ParsedMessage{{
			Role:      parser.RoleUser,
			Content:   "hello",
			Timestamp: ts,
		}},
		UsageEvents: []parser.ParsedUsageEvent{{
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

	written, _, failed, _ := e.WriteBatch(
		[]PendingWrite{pw}, ModeDefault, false,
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
		write func(*Writer, PendingWrite) error
	}{
		{
			name: "ordinary",
			write: func(e *Writer, pw PendingWrite) error {
				written, _, failed, _ := e.WriteBatch(
					[]PendingWrite{pw}, ModeDefault, true,
				)
				if written != 1 || failed != 0 {
					return fmt.Errorf("written=%d failed=%d", written, failed)
				}
				return nil
			},
		},
		{
			name: "bulk",
			write: func(e *Writer, pw PendingWrite) error {
				written, _, failed, _ := e.WriteBatch(
					[]PendingWrite{pw}, ModeBulk, true,
				)
				if written != 1 || failed != 0 {
					return fmt.Errorf("written=%d failed=%d", written, failed)
				}
				return nil
			},
		},
		{name: "single session", write: func(e *Writer, pw PendingWrite) error {
			return e.writeSessionFull(pw)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			writer := newTestWriter(t, database, &Writer{
				Machine: "capture", DisableSignalRecompute: true,
			})
			id := "no-signals-" + strings.ReplaceAll(tc.name, " ", "-")
			pw := PendingWrite{
				Sess: parser.ParsedSession{
					ID: id, Project: "capture", Machine: "capture",
					Agent: parser.AgentClaude, StartedAt: time.Now(),
					MessageCount: 1,
				},
				Msgs: []parser.ParsedMessage{{
					Role: parser.RoleUser, Content: "bounded capture content",
				}},
			}

			require.NoError(t, tc.write(writer, pw))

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

func TestSessionWithoutIdentityStillUsesOrdinaryUpsert(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := newTestWriter(t, database, &Writer{Machine: "laptop"})

	written, _, failed, _ := e.WriteBatch(
		[]PendingWrite{{Sess: parser.ParsedSession{
			ID: "without-project", Machine: "laptop", Agent: parser.AgentCodex,
			StartedAt: time.Now(),
		}}},
		ModeDefault,
		true,
	)
	assert.Equal(t, 0, failed)
	assert.Equal(t, 1, written)

	stored, err := database.GetSession(t.Context(), "without-project")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Project)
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

// TestWriteBatchAntigravityReplacesMessages covers a live Antigravity
// IDE session synced before its gen_metadata rows exist: the next sync
// re-parses the same ordinals with model/token metadata attached, and
// that enrichment must reach the stored message rows rather than being
// dropped by the append-only write path.
func TestWriteBatchAntigravityReplacesMessages(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := &Writer{DB: database}

	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(withMeta bool) PendingWrite {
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
		return PendingWrite{
			Sess: parser.ParsedSession{
				ID:           "antigravity:meta",
				Project:      "proj",
				Machine:      "m",
				Agent:        parser.AgentAntigravity,
				StartedAt:    ts,
				EndedAt:      ts,
				MessageCount: 1,
			},
			Msgs: []parser.ParsedMessage{msg},
		}
	}

	written, _, failed, _ := e.WriteBatch(
		[]PendingWrite{mkWrite(false)}, ModeDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	written, _, failed, _ = e.WriteBatch(
		[]PendingWrite{mkWrite(true)}, ModeDefault, false,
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
// and an append-only write would silently keep stale
// rows. The session must go through the replace path so a rewrite is
// applied as a delete+insert, not an ordinal-greater-than append.
func TestWriteBatchQwenPawReplacesMessages(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	e := &Writer{DB: database}

	ts := time.Unix(1700000000, 0).UTC()
	mkWrite := func(content string) PendingWrite {
		msg := parser.ParsedMessage{
			Ordinal:   0,
			Role:      parser.RoleAssistant,
			Content:   content,
			Timestamp: ts,
		}
		return PendingWrite{
			Sess: parser.ParsedSession{
				ID:           "qwenpaw:default:rewrite",
				Project:      "default",
				Machine:      "m",
				Agent:        parser.AgentQwenPaw,
				StartedAt:    ts,
				EndedAt:      ts,
				MessageCount: 1,
			},
			Msgs: []parser.ParsedMessage{msg},
		}
	}

	written, _, failed, _ := e.WriteBatch(
		[]PendingWrite{mkWrite("old content")}, ModeDefault, false,
	)
	require.Equal(t, 0, failed)
	require.Equal(t, 1, written)

	written, _, failed, _ = e.WriteBatch(
		[]PendingWrite{mkWrite("new content")}, ModeDefault, false,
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

// TestPrepareSessionWriteReclampsMessageDerivedTokenTotals proves the full
// write path does not strand a corrupt per-message token value in the session
// aggregates. A message with an implausible OutputTokens/ContextTokens is
// clamped to maxPlausibleTokens in its row, so the message-derived session
// totals must be re-derived from the clamped rows -- while a legitimately
// large sum over many messages (above the per-message bound) is preserved.
func TestPrepareSessionWriteReclampsMessageDerivedTokenTotals(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "test-machine"})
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

	prepared, dbMsgs, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: sess, Msgs: msgs}, nil,
	)
	require.Equal(t, OK, verdict)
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

	preparedSummary, _, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: summarySess, Msgs: msgs}, nil,
	)
	require.Equal(t, OK, verdict)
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
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "test-machine"})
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

	prepared, _, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: sess, Msgs: msgs, UsageEvents: events}, nil,
	)
	require.Equal(t, OK, verdict)
	assert.Equal(t, 1_000_000+1_500_000+maxPlausibleTokens,
		prepared.TotalOutputTokens,
		"event-derived total re-derived from clamped usage events")
	assert.Equal(t, maxPlausibleTokens, prepared.PeakContextTokens,
		"event-derived peak re-derived from clamped usage events")
}

func TestPrepareSessionWritePreservesSummaryUsageEventTokenTotals(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "test-machine"})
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

	prepared, _, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: sess, Msgs: msgs, UsageEvents: events}, nil,
	)
	require.Equal(t, OK, verdict)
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
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "test-machine"})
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

	prepared, _, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: sess, Msgs: msgs, UsageEvents: events}, nil,
	)
	require.Equal(t, OK, verdict)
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
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "test-machine"})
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

	prepared, _, verdict := e.PrepareSessionWrite(
		PendingWrite{Sess: sess, Msgs: msgs, UsageEvents: events}, nil,
	)
	require.Equal(t, OK, verdict)
	// Negative output floors to 0 (dropped); over-bound output clamps to 2M.
	assert.Equal(t, 1_000_000+maxPlausibleTokens, prepared.TotalOutputTokens,
		"negative event excluded, over-bound event clamped in event total")
	assert.Equal(t, maxPlausibleTokens, prepared.PeakContextTokens,
		"event peak re-derived from clamped positive context")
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
			pw := PendingWrite{
				Sess: parser.ParsedSession{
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
	pw := PendingWrite{Sess: parser.ParsedSession{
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

	s2 := toDBSession(PendingWrite{Sess: parser.ParsedSession{
		ID:      "s2",
		Project: "p",
		Agent:   parser.AgentClaude,
	}})
	assert.Nil(t, s2.SessionName)
	assert.Nil(t, s2.DisplayName)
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
			database := dbtest.OpenTestDB(t)
			// WriteIncremental needs the signal scheduler, so build
			// via NewEngine rather than a bare struct literal.
			e := newTestWriter(t, database, &Writer{})

			plausibleEnd := time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC)
			start := plausibleEnd.Add(-time.Hour)
			pw := PendingWrite{
				Sess: parser.ParsedSession{
					ID:           "inc-ts",
					Project:      "proj",
					Machine:      "host",
					Agent:        parser.AgentClaude,
					StartedAt:    start,
					EndedAt:      plausibleEnd,
					MessageCount: 1,
				},
				Msgs: []parser.ParsedMessage{{
					Role:      parser.RoleUser,
					Content:   "hello",
					Timestamp: start,
				}},
			}
			_, _, failed, _ := e.WriteBatch(
				[]PendingWrite{pw}, ModeDefault, false,
			)
			require.Equal(t, 0, failed, "initial session write must not fail")

			before, err := database.GetSessionFull(t.Context(), "inc-ts")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.NotNil(t, before.EndedAt, "baseline ended_at must be set")
			wantEnd := *before.EndedAt

			err = e.WriteIncremental(t.Context(), &IncrementalUpdate{
				SessionID: "inc-ts",
				Msgs: []parser.ParsedMessage{{
					Role:      parser.RoleAssistant,
					Content:   "world",
					Timestamp: plausibleEnd,
					Ordinal:   1,
				}},
				EndedAt:      tc.endedAt,
				MsgCount:     2,
				UserMsgCount: 1,
				FileSize:     100,
				FileMtime:    plausibleEnd.UnixNano(),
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
	database := dbtest.OpenTestDB(t)
	// WriteIncremental needs the signal scheduler, so build via
	// NewEngine rather than a bare struct literal.
	e := newTestWriter(t, database, &Writer{})

	start := time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC)
	firstEnd := start.Add(time.Hour)
	pw := PendingWrite{
		Sess: parser.ParsedSession{
			ID:           "inc-ts-ok",
			Project:      "proj",
			Machine:      "host",
			Agent:        parser.AgentClaude,
			StartedAt:    start,
			EndedAt:      firstEnd,
			MessageCount: 1,
		},
		Msgs: []parser.ParsedMessage{{
			Role:      parser.RoleUser,
			Content:   "hello",
			Timestamp: start,
		}},
	}
	_, _, failed, _ := e.WriteBatch(
		[]PendingWrite{pw}, ModeDefault, false,
	)
	require.Equal(t, 0, failed, "initial session write must not fail")

	newEnd := start.Add(2 * time.Hour)
	err := e.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "inc-ts-ok",
		Msgs: []parser.ParsedMessage{{
			Role:      parser.RoleAssistant,
			Content:   "world",
			Timestamp: newEnd,
			Ordinal:   1,
		}},
		EndedAt:      newEnd,
		MsgCount:     2,
		UserMsgCount: 1,
		FileSize:     100,
		FileMtime:    newEnd.UnixNano(),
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

func TestChunkHasRealUserPrompt(t *testing.T) {
	t.Run("Codex", func(t *testing.T) {
		row := parser.ParsedMessage{Role: parser.RoleUser, Content: "orphan result", SourceSubtype: parser.SourceSubtypeToolResult}
		assert.False(t, ChunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.SourceSubtype = ""
		row.Content = "<system-reminder>context</system-reminder>"
		assert.True(t, ChunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.CodexImported = true
		assert.False(t, ChunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
		row.Content += " repair"
		assert.True(t, ChunkHasRealUserPrompt(parser.AgentCodex, []parser.ParsedMessage{row}))
	})
	t.Run("Claude", func(t *testing.T) {
		attachment := "![image](asset://" + strings.Repeat("a", 64) + ".png)"
		row := parser.ParsedMessage{Role: parser.RoleUser, Content: attachment}
		assert.False(t, ChunkHasRealUserPrompt(parser.AgentClaude, []parser.ParsedMessage{row}))
		row.Content += "\n\nReview this screenshot"
		assert.True(t, ChunkHasRealUserPrompt(parser.AgentClaude, []parser.ParsedMessage{row}))
	})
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
		e := &Writer{
			Goos:    "darwin",
			HomeDir: home,
			ProjectIdentityCache: map[string]ProjectIdentityCacheEntry{
				"local\x00" + tc.root: {RootPath: tc.root, RepositoryPath: tc.repo, worktreeRootPath: tc.root, worktreeKind: export.WorktreeLinked, ExpiresAt: time.Now().Add(time.Hour)},
			},
		}
		s := db.Session{ID: "grok:test", Project: "test", Machine: "local", Agent: "grok", Cwd: tc.root}
		pw := PendingWrite{Sess: parser.ParsedSession{Cwd: tc.root, SourceRootPath: tc.root, SourceRepositoryPath: tc.repo}}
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

func TestToolPayloadCleanupAfterUsageFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := dbtest.OpenTestDB(t)
			d.SetAssetsDir(t.TempDir())
			d.SetToolResultImages(config.ToolResultImagesOffload)
			w := newTestWriter(t, d, &Writer{Machine: "local"})
			const id = "codex:example"
			at := time.Unix(1700000000, 0).UTC()
			pw := PendingWrite{
				Sess: parser.ParsedSession{ID: id, Agent: parser.AgentCodex, Machine: "local", Project: "example", MessageCount: 1},
				Msgs: []parser.ParsedMessage{{
					Role: parser.RoleAssistant, Timestamp: at, Content: "preview", HasToolUse: true,
					ToolCalls: []parser.ParsedToolCall{{
						ToolName: "Read", ToolUseID: "call",
						ResultEvents: []parser.ParsedToolResultEvent{{
							ToolUseID: "call", Source: "tool", Content: coretest.TestInlineImageContent(),
						}},
					}},
				}},
			}
			require.NoError(t, w.writeSessionFull(pw))
			files, err := os.ReadDir(d.AssetsDir())
			require.NoError(t, err)
			require.Len(t, files, 1)
			d.ToolPayloadRetentionDays = 30
			_, err = d.Writer().Exec(ctx, "CREATE TRIGGER fail_usage BEFORE INSERT ON usage_events BEGIN SELECT RAISE(ABORT,'usage failed'); END")
			require.NoError(t, err)
			pw.UsageEvents = []parser.ParsedUsageEvent{{SessionID: id, Source: "generation", Model: "test", InputTokens: 2, OccurredAt: at.Format(time.RFC3339)}}
			save := func() error {
				if mode == "single" {
					return w.writeSessionFull(pw)
				}
				return w.WriteBatchContext(ctx, []PendingWrite{pw}, ModeDefault, true).Err
			}
			require.ErrorContains(t, save(), "usage failed")

			// The failed transaction leaves the old message referencing its image.
			msgs, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].ToolCalls, 1)
			require.Contains(t, msgs[0].ToolCalls[0].ResultContent, files[0].Name())
			require.FileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))

			_, err = d.Writer().Exec(ctx, "DROP TRIGGER fail_usage")
			require.NoError(t, err)
			require.NoError(t, save())
			msgs, err = d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].ToolCalls, 1)
			require.Empty(t, msgs[0].ToolCalls[0].ResultContent)
			require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
		})
	}
}
