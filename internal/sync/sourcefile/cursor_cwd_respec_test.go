package sourcefile

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestCursorSourceCwdDecisionUsesGenericStates(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	e := newTestProcessor(t, d, testConfig{})
	path := "cursor-project/agent-transcripts/session.jsonl"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "cursor:session", Agent: string(parser.AgentCursor),
		FilePath: &path, Cwd: "/work/a",
	}))

	tests := []struct {
		name       string
		provider   parser.AgentType
		resolution parser.SourceCwdResolution
		force      bool
		stored     bool
	}{
		{
			name:     "resolved mismatch",
			provider: parser.AgentCursor,
			resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdResolved, Path: "/work/b",
			},
			force:  true,
			stored: true,
		},
		{
			name:     "unavailable preserves",
			provider: parser.AgentCursor,
			resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdUnavailable,
			},
			stored: true,
		},
		{
			name:     "remote clears local identity",
			provider: parser.AgentCursor,
			resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdRemote,
			},
			force:  true,
			stored: true,
		},
		{
			name:     "non cursor unspecified",
			provider: parser.AgentClaude,
			resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdUnspecified,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := e.SourceCwdDecision(t.Context(), parser.SourceRef{
				Provider:       tt.provider,
				FingerprintKey: path,
				CwdResolution:  tt.resolution,
			})
			assert.Equal(t, tt.force, decision.ForceParse)
			assert.Equal(t, tt.stored, decision.StoredCwd == "/work/a")
			assert.Equal(t, tt.stored, decision.StoredOK)
		})
	}

	decision := e.SourceCwdDecision(t.Context(), parser.SourceRef{
		Provider:       parser.AgentCursor,
		FingerprintKey: path,
		CwdResolution: parser.SourceCwdResolution{
			State: parser.SourceCwdUnavailable,
		},
	})
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{
			ID: "cursor:session", Agent: parser.AgentCursor,
			Cwd: "", File: parser.FileInfo{Path: path, Mtime: 2},
		},
		SourceCwdResolution: decision.Resolution,
		SourceCwdStored:     decision.StoredCwd,
		SourceCwdStoredOK:   decision.StoredOK,
	}}, sessionwrite.ModeDefault, false)
	assert.Equal(t, 1, written)
	assert.Zero(t, failed)
	stored, err := d.GetSession(t.Context(), "cursor:session")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "/work/a", stored.Cwd)

	parsedPath := "cursor-project/agent-transcripts/parsed.jsonl"
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{
			ID: "cursor:parsed", Agent: parser.AgentCursor, Cwd: "/parsed",
			File: parser.FileInfo{Path: parsedPath, Mtime: 3},
		},
		SourceCwdResolution: parser.SourceCwdResolution{
			State: parser.SourceCwdUnavailable,
		},
	}}, sessionwrite.ModeDefault, false)
	assert.Equal(t, 1, written)
	assert.Zero(t, failed)
	parsed, err := d.GetSession(t.Context(), "cursor:parsed")
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.Equal(t, "/parsed", parsed.Cwd)
}

func TestFilteredCursorCwdReconciliationScopesSourceIdentity(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	workspaceRoot := t.TempDir()
	allowed := filepath.Join(workspaceRoot, "allowed")
	actual := filepath.Join(workspaceRoot, "actual")
	path := "cursor-project/agent-transcripts/scoped.jsonl"
	otherPath := "other-project/agent-transcripts/scoped.jsonl"
	const sessionID = "cursor:scoped"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Agent: string(parser.AgentCursor), Machine: "local",
		Cwd: filepath.Join(workspaceRoot, "old"), FilePath: &path,
	}))
	e := newTestProcessor(t, d, testConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{allowed},
	})

	changed, err := e.ReconcileFilteredSourceCwd(t.Context(),
		[]parser.ParseResult{{Session: parser.ParsedSession{
			ID: sessionID, Agent: parser.AgentCursor, Cwd: actual,
			File: parser.FileInfo{Path: otherPath},
		}}},
		SourceCwdDecision{Resolution: parser.SourceCwdResolution{
			State: parser.SourceCwdResolved, Path: actual,
		}},
	)
	require.NoError(t, err)
	assert.False(t, changed)
	stored, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, filepath.Join(workspaceRoot, "old"), stored.Cwd)

	changed, err = e.ReconcileFilteredSourceCwd(t.Context(),
		[]parser.ParseResult{{Session: parser.ParsedSession{
			ID: sessionID, Agent: parser.AgentCursor, Cwd: actual,
			File: parser.FileInfo{Path: path},
		}}},
		SourceCwdDecision{Resolution: parser.SourceCwdResolution{
			State: parser.SourceCwdResolved, Path: actual,
		}},
	)
	require.NoError(t, err)
	assert.True(t, changed)
	stored, err = d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, actual, stored.Cwd)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), sessionID), db.CurrentDataVersion())
}

func TestFilteredCursorCwdReconciliationKeepsSteadyStateRowsStale(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	workspaceRoot := t.TempDir()
	allowed := filepath.Join(workspaceRoot, "allowed")
	actual := filepath.Join(workspaceRoot, "actual")
	path := "cursor-project/agent-transcripts/steady.jsonl"
	const sessionID = "cursor:steady-stale"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Agent: string(parser.AgentCursor), Machine: "local",
		Cwd: filepath.Join(workspaceRoot, "old"), FilePath: &path,
	}))
	e := newTestProcessor(t, d, testConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{allowed},
	})
	vetoed := []parser.ParseResult{{Session: parser.ParsedSession{
		ID: sessionID, Agent: parser.AgentCursor, Cwd: actual,
		File: parser.FileInfo{Path: path},
	}}}
	decision := SourceCwdDecision{Resolution: parser.SourceCwdResolution{
		State: parser.SourceCwdResolved, Path: actual,
	}}

	changed, err := e.ReconcileFilteredSourceCwd(t.Context(), vetoed, decision)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), sessionID), db.CurrentDataVersion())

	changed, err = e.ReconcileFilteredSourceCwd(t.Context(), vetoed, decision)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), sessionID), db.CurrentDataVersion(),
		"staleness must survive the veto so a later admitted parse refreshes the row")
	stored, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, actual, stored.Cwd)
}

func TestStaleSourceReparseAdmittedPredictsCwdFilterVeto(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	workspaceRoot := t.TempDir()
	allowed := filepath.Join(workspaceRoot, "allowed")
	vetoedPath := filepath.Join(workspaceRoot, "vetoed")
	e := newTestProcessor(t, d, testConfig{
		Machine:            "local",
		IncludeCwdPrefixes: []string{allowed},
	})
	open := newTestProcessor(t, d, testConfig{Machine: "local"})

	tests := []struct {
		name          string
		processor     *Processor
		participating bool
		decision      SourceCwdDecision
		admitted      bool
	}{
		{
			name:      "no filter admits everything",
			processor: open, participating: true,
			decision: SourceCwdDecision{Resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdResolved, Path: vetoedPath,
			}},
			admitted: true,
		},
		{
			name:      "non-participating source keeps the bypass",
			processor: e, participating: false,
			admitted: true,
		},
		{
			name:      "resolved outside the allow-list is suppressed",
			processor: e, participating: true,
			decision: SourceCwdDecision{Resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdResolved, Path: vetoedPath,
			}},
			admitted: false,
		},
		{
			name:      "resolved inside the allow-list re-arms the bypass",
			processor: e, participating: true,
			decision: SourceCwdDecision{Resolution: parser.SourceCwdResolution{
				State: parser.SourceCwdResolved,
				Path:  filepath.Join(allowed, "app"),
			}},
			admitted: true,
		},
		{
			name:      "unavailable falls back to the vetoed stored cwd",
			processor: e, participating: true,
			decision: SourceCwdDecision{
				Resolution: parser.SourceCwdResolution{
					State: parser.SourceCwdUnavailable,
				},
				StoredCwd: vetoedPath, StoredOK: true,
			},
			admitted: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.admitted, tt.processor.StaleSourceReparseAdmitted(
				tt.participating, tt.decision,
			))
		})
	}
}
