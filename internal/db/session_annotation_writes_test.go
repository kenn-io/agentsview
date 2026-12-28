package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSetSessionExternalParentCanceledWhileWaitingForWriter(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	d.Mu.Lock()
	t.Cleanup(d.Mu.Unlock)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := d.SetSessionExternalParent(ctx, "child", "parent")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "parent write did not stop after cancellation")
	}
}

func TestSessionLabelsRejectInvalidInput(t *testing.T) {
	d := coretest.Open(t)
	tooMany := make([]string, db.MaxSessionLabels+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("label-%d", i)
	}
	for name, labels := range map[string][]string{
		"empty":       {"  "},
		"empty key":   {"=value"},
		"control":     {"bad\nlabel"},
		"too long":    {strings.Repeat("a", db.MaxSessionLabelBytes+1)},
		"too many":    tooMany,
		"invalid utf": {"\xff"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := d.SetSessionLabels(t.Context(), "s", labels)
			require.ErrorIs(t, err, db.ErrSessionLabelsInvalid)
			_, err = d.UpdateSessionLabels(t.Context(), "s", labels, nil)
			assert.ErrorIs(t, err, db.ErrSessionLabelsInvalid)
		})
	}
}

func TestPermanentDeletionRemovesOnlyStoredSessionAnnotations(t *testing.T) {
	for _, action := range []string{"single", "batch", "trash", "empty trash", "excluded"} {
		t.Run(action, func(t *testing.T) {
			d := coretest.Open(t)
			ctx := t.Context()
			coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
				s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
			})
			coretest.InsertSession(t, d, "manager", "proj")
			for _, id := range []string{"worker", "pending"} {
				_, err := d.SetSessionLabels(ctx, id, []string{"nightly"})
				require.NoError(t, err)
				_, err = d.SetSessionExternalParent(ctx, id, "manager")
				require.NoError(t, err)
			}
			switch action {
			case "single":
				require.NoError(t, d.DeleteSession(ctx, "pending"))
				require.NoError(t, d.DeleteSession(ctx, "worker"))
			case "batch":
				_, err := d.DeleteSessions(ctx, []string{"worker", "pending"})
				require.NoError(t, err)
			case "trash", "empty trash":
				require.NoError(t, d.SoftDeleteSession(ctx, "worker"))
				if action == "trash" {
					_, err := d.DeleteSessionIfTrashed(ctx, "worker")
					require.NoError(t, err)
				} else {
					_, err := d.EmptyTrash(ctx)
					require.NoError(t, err)
				}
			case "excluded":
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					if err := db.ExcludeSessionIDTxForTest(ctx, tx, "worker", sql.NullString{}); err != nil {
						return err
					}
					_, err := db.PurgeExcludedSessionsTxForTest(ctx, tx, false)
					return err
				}))
			}
			for _, table := range []string{"session_labels", "session_external_parents"} {
				var ids string
				require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT group_concat(session_id) FROM "+table).Scan(&ids))
				assert.Equal(t, "pending", ids)
			}
			var remaining int
			require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT count(*) FROM session_pr_links WHERE session_id = 'worker'").Scan(&remaining))
			assert.Zero(t, remaining)
		})
	}
}

func TestRemovedLauncherRestoresParserRelationship(t *testing.T) {
	for _, action := range []string{"delete spawner", "delete launcher", "parser exclusion", "clear vanished parent"} {
		for _, relationship := range []string{"", "subagent"} {
			if action == "clear vanished parent" && relationship != "" {
				continue
			}
			t.Run(action+"/"+relationship, func(t *testing.T) {
				d := coretest.Open(t)
				ctx := t.Context()
				coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) { s.RelationshipType = relationship })
				coretest.InsertSession(t, d, "manager", "proj")
				if action != "delete launcher" && action != "clear vanished parent" {
					coretest.InsertMessages(t, d, db.Message{
						SessionID: "manager", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
						ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "worker"}},
					})
					require.NoError(t, d.LinkSubagentSessions())
				}
				link, err := d.SetSessionExternalParent(ctx, "worker", "manager")
				require.NoError(t, err)
				assert.Equal(t, action == "delete launcher" || action == "clear vanished parent", link.Applied)
				_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET sync_marker='2000-01-01T00:00:00.000Z' WHERE id='worker'")
				require.NoError(t, err)
				switch action {
				case "clear vanished parent":
					_, err = d.Writer().ExecContext(ctx, "DELETE FROM sessions WHERE id='manager'")
					require.NoError(t, err)
					link, err = d.ClearSessionExternalParent(ctx, "worker")
					require.NoError(t, err)
					assert.True(t, link.Changed)
				case "parser exclusion":
					n, err := d.DeleteParserExcludedSessions(ctx, []string{"manager"})
					require.NoError(t, err)
					require.Equal(t, 1, n)
					require.NoError(t, d.QueueSubagentParentCleanupRepairs(ctx, []string{"worker"}))
					require.NoError(t, d.RepairQueuedSubagentParents())
				default:
					require.NoError(t, d.DeleteSession(ctx, "manager"))
				}
				worker, err := d.GetSession(ctx, "worker")
				require.NoError(t, err)
				require.NotNil(t, worker)
				assert.Nil(t, worker.ParentSessionID)
				assert.Equal(t, relationship, worker.RelationshipType)
				var marker string
				require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT sync_marker FROM sessions WHERE id='worker'").Scan(&marker))
				assert.Greater(t, marker, "2000-01-01T00:00:00.000Z")
				if action != "clear vanished parent" {
					link, err = d.GetSessionExternalParent(ctx, "worker")
					require.NoError(t, err)
					assert.Equal(t, "manager", link.ParentSessionID)
					assert.False(t, link.Applied)
				}
			})
		}
	}
}

func TestSessionExternalParentYieldsToParserParent(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.InsertSession(t, d, "manager", "proj")
	coretest.InsertSession(t, d, "real-parent", "proj")
	parsedParent := "real-parent"
	coretest.InsertSession(t, d, "child", "proj", func(s *db.Session) {
		s.ParentSessionID = &parsedParent
		s.RelationshipType = "continuation"
	})

	link, err := d.SetSessionExternalParent(ctx, "child", "manager")
	require.NoError(t, err)
	assert.True(t, link.SessionFound)
	assert.False(t, link.Applied)

	child, err := d.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "real-parent", *child.ParentSessionID)
	assert.Equal(t, "continuation", child.RelationshipType)
}

func TestSessionExternalParentClearAbsent(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	parent := "native-parent"
	coretest.InsertSession(t, d, "native", "proj", func(s *db.Session) {
		s.ParentSessionID = &parent
		s.RelationshipType = "continuation"
	})
	for _, id := range []string{"pending", "native"} {
		for range 2 {
			link, err := d.ClearSessionExternalParent(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, id, link.SessionID)
			assert.Equal(t, id == "native", link.SessionFound)
			assert.False(t, link.Changed)
		}
	}
	native, err := d.GetSession(t.Context(), "native")
	require.NoError(t, err)
	assert.Equal(t, &parent, native.ParentSessionID)
	assert.Equal(t, "continuation", native.RelationshipType)
}

func TestSessionExternalParentRejectsInvalidLinks(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.InsertSession(t, d, "a", "proj")
	coretest.InsertSession(t, d, "b", "proj")
	_, err := d.SetSessionExternalParent(ctx, "b", "a")
	require.NoError(t, err)
	_, err = d.SetSessionExternalParent(ctx, "pending-c", "b")
	require.NoError(t, err)

	tests := []struct {
		name, session, parent string
	}{
		{name: "self", session: "a", parent: "a"},
		{name: "cycle through effective parent", session: "a", parent: "b"},
		{name: "cycle through pending link", session: "a", parent: "pending-c"},
		{name: "missing parent", session: "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.SetSessionExternalParent(ctx, tt.session, tt.parent)
			assert.ErrorIs(t, err, db.ErrSessionExternalParentInvalid)
		})
	}
}

func TestSessionExternalParentYieldsToSpawnEdge(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.InsertSession(t, d, "manager", "proj")
	coretest.InsertSession(t, d, "child", "proj")
	link, err := d.SetSessionExternalParent(ctx, "child", "manager")
	require.NoError(t, err)
	assert.True(t, link.Applied)
	write := db.SessionBatchWrite{
		Session:         db.Session{ID: "spawner", Project: "proj", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent, MessageCount: 1},
		ReplaceMessages: true,
		Messages: []db.Message{{
			SessionID: "spawner", Ordinal: 0, Role: "assistant",
			Content: "spawn child", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "Agent", Category: "Task", SubagentSessionID: "child",
			}},
		}},
	}
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	child, err := d.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "spawner", *child.ParentSessionID)
	link, err = d.GetSessionExternalParent(ctx, "child")
	require.NoError(t, err)
	assert.False(t, link.Applied)
	require.NoError(t, d.LinkSubagentSessions())

	// A launcher naming the spawner itself must not take ownership of the
	// spawn-derived parent.
	link, err = d.SetSessionExternalParent(ctx, "child", "spawner")
	require.NoError(t, err)
	assert.False(t, link.Applied)
	_, err = d.ClearSessionExternalParent(ctx, "child")
	require.NoError(t, err)
	child, err = d.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "spawner", *child.ParentSessionID,
		"clearing a launcher link must keep the spawn-derived parent")

	link, err = d.SetSessionExternalParent(ctx, "child", "manager")
	require.NoError(t, err)
	assert.False(t, link.Applied)
	// A parser rewrite clears the column; the spawn edge, not the launcher
	// link, decides the parent afterwards.
	coretest.InsertSession(t, d, "child", "proj")
	require.NoError(t, d.LinkSubagentSessions())
	child, err = d.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "spawner", *child.ParentSessionID)

	// Removing the spawn edge restores the saved launcher parent during upload.
	write.Messages[0].HasToolUse = false
	write.Messages[0].ToolCalls = nil
	write.Session.Project = "replacement"
	_, err = d.Writer().ExecContext(ctx, `CREATE TRIGGER fail_parent_recompute
		BEFORE UPDATE OF parent_session_id ON sessions
		WHEN NEW.id = 'child' AND NEW.parent_session_id = 'manager'
		BEGIN SELECT RAISE(ABORT, 'parent recompute failed'); END`)
	require.NoError(t, err)
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.ErrorContains(t, err, "parent recompute failed")
	child, err = d.GetSession(ctx, "child")
	require.NoError(t, err)
	assert.Equal(t, new("spawner"), child.ParentSessionID, "failed upload must roll back parent recomputation")
	spawner, err := d.GetSession(ctx, "spawner")
	require.NoError(t, err)
	assert.Equal(t, "proj", spawner.Project, "failed recomputation must roll back the session upsert")
	var edges int
	require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE session_id = 'spawner'").Scan(&edges))
	assert.Equal(t, 1, edges, "failed recomputation must roll back the uploaded transcript")
	_, err = d.Writer().ExecContext(ctx, "DROP TRIGGER fail_parent_recompute")
	require.NoError(t, err)
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	child, err = d.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "manager", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)
	link, err = d.GetSessionExternalParent(ctx, "child")
	require.NoError(t, err)
	assert.True(t, link.Applied)
}

func TestParsePRFilter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		value   string
		want    db.PRFilter
		invalid bool
	}{
		{"#12", db.PRFilter{Number: 12}, false},
		{"#0", db.PRFilter{}, true},
		{"#", db.PRFilter{}, true},
		{"group/subgroup/repo#12", db.PRFilter{Repository: "group/subgroup/repo", Number: 12}, false},
		{"owner.name/repo", db.PRFilter{Repository: "owner.name/repo"}, false},
		{"my.org/sub/repo#12", db.PRFilter{Repository: "my.org/sub/repo", Number: 12}, false},
		{" GITLAB.COM::group/subgroup/repo#12 ", db.PRFilter{Host: "gitlab.com", Repository: "group/subgroup/repo", Number: 12}, false},
		{"forge::owner/repo", db.PRFilter{Host: "forge", Repository: "owner/repo"}, false},
		{"forge.example:8443::owner/repo", db.PRFilter{Host: "forge.example:8443", Repository: "owner/repo"}, false},
		{"repo-without-owner", db.PRFilter{}, true},
		{"owner/repo#", db.PRFilter{}, true},
		{"owner/repo#zero", db.PRFilter{}, true},
		{"https://github.com/owner/repo", db.PRFilter{}, true},
		{"::owner/repo", db.PRFilter{}, true},
		{"github.com::repo", db.PRFilter{}, true},
	} {
		got, err := db.ParsePRFilter(tt.value)
		if tt.invalid {
			require.Error(t, err, tt.value)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, tt.want, got)
	}
}

func TestAppliedLauncherParentRestoresParserClassification(t *testing.T) {
	for _, classification := range []struct {
		kind, relationship, want string
		// exportEmpty marks a promoted headless run, which exports no
		// relationship so the importer promotes it again.
		exportEmpty     bool
		legacy, spawned bool
	}{
		{relationship: "subagent", want: "subagent"},
		{kind: "non-interactive", want: "subagent", exportEmpty: true},
		{},
		{spawned: true},
		{relationship: "subagent", want: "subagent", spawned: true},
		{legacy: true, spawned: true},
		{relationship: "subagent", want: "subagent", legacy: true},
	} {
		for _, action := range []string{"clear", "replace with pending", "cycle", "pending only"} {
			if (classification.legacy || classification.spawned) && action != "clear" {
				continue
			}
			if (action == "replace with pending" || action == "pending only") && classification.relationship == "" {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s/%s/legacy=%t/spawned=%t", action, classification.kind, classification.relationship, classification.legacy, classification.spawned), func(t *testing.T) {
				d := coretest.Open(t)
				ctx := t.Context()
				coretest.InsertSession(t, d, "manager", "proj")
				parserSession := func(s *db.Session) {
					if classification.spawned || classification.legacy {
						s.Agent = "grok"
					}
					s.SessionKind = classification.kind
					s.RelationshipType = classification.relationship
				}
				coretest.InsertSession(t, d, "worker", "proj", parserSession)
				write := db.SessionBatchWrite{
					Session:         db.Session{ID: "spawner", Project: "proj", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent, MessageCount: 1},
					ReplaceMessages: true,
					Messages: []db.Message{{
						SessionID: "spawner", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
						ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "worker"}},
					}},
				}
				if classification.spawned {
					_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
					require.NoError(t, err)
				}
				if classification.legacy {
					_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET parser_relationship_type=NULL WHERE id='worker'")
					require.NoError(t, err)
				}
				parent := "manager"
				if action == "pending only" {
					parent = "missing-a"
				}
				link, err := d.SetSessionExternalParent(ctx, "worker", parent)
				require.NoError(t, err)
				assert.Equal(t, !classification.spawned && action != "pending only", link.Applied)
				if classification.spawned {
					write.Messages[0].HasToolUse = false
					write.Messages[0].ToolCalls = nil
					_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
					require.NoError(t, err)
				} else if !classification.legacy && action != "pending only" {
					coretest.InsertSession(t, d, "worker", "proj", parserSession)
				}
				exported, err := d.GetArtifactExportSession(ctx, "worker")
				require.NoError(t, err)
				assert.Nil(t, exported.ParentSessionID)
				wantExport := classification.want
				if classification.exportEmpty {
					wantExport = ""
				}
				assert.Equal(t, wantExport, exported.RelationshipType)
				switch action {
				case "clear":
					_, err = d.ClearSessionExternalParent(ctx, "worker")
				case "replace with pending", "pending only":
					link, err = d.SetSessionExternalParent(ctx, "worker", "missing-b")
					assert.False(t, link.Applied)
					if action == "pending only" {
						assert.False(t, link.Changed)
					}
				case "cycle":
					coretest.InsertSession(t, d, "manager", "proj", func(s *db.Session) { s.ParentSessionID = new("worker"); s.RelationshipType = "continuation" })
				}
				require.NoError(t, err)
				worker, err := d.GetSession(ctx, "worker")
				require.NoError(t, err)
				assert.Nil(t, worker.ParentSessionID)
				assert.Equal(t, classification.want, worker.RelationshipType)
			})
		}
	}
}
