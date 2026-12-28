package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	avsync "go.kenn.io/agentsview/internal/sync"
)

func TestPrunerKeepsSharedSourceFiles(t *testing.T) {
	for _, mode := range []string{"delete", "dry run", "abort"} {
		t.Run(mode, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			hermes := filepath.Join(t.TempDir(), "state.db")
			augure := filepath.Join(t.TempDir(), "state.db")
			for _, path := range []string{hermes, augure} {
				require.NoError(t, os.WriteFile(path, []byte("app state"), 0o600))
			}
			// Synced state.db#id rows never reached file deletion; only
			// legacy rows with bare state.db paths could lose the database.
			for _, row := range []struct{ id, agent, path string }{
				{"hermes", "hermes", hermes},
				{"augure", "augure-desktop", augure},
				{"member", "hermes", hermes + "#member"},
			} {
				dbtest.SeedSession(t, d, row.id, "test", func(s *db.Session) {
					s.Agent, s.FilePath = row.agent, new(row.path)
				})
			}
			pruner, out := newTestPruner(t, d, "n\n")
			require.NoError(t, pruner.Prune(t.Context(), PruneConfig{
				Filter: db.PruneFilter{Project: "test"},
				Yes:    mode == "delete", DryRun: mode == "dry run",
			}))
			for _, path := range []string{hermes, augure} {
				content, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, "app state", string(content))
			}
			assert.Contains(t, out.String(), "Found 3 sessions (0 B on disk), will leave 2 source files in place")
			if mode == "delete" {
				assert.Contains(t, out.String(), "Deleted 3 sessions, removed 0 files (0 B reclaimed), left 2 source files in place")
			}
			for _, id := range []string{"hermes", "augure", "member"} {
				session, err := d.GetSession(t.Context(), id)
				require.NoError(t, err)
				if mode == "delete" {
					assert.Nil(t, session)
				} else {
					assert.NotNil(t, session)
				}
			}
		})
	}
}

func TestPrunerAgentKeepsTrashedHermesStore(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	hermes := filepath.Join(t.TempDir(), "state.db")
	claude := filepath.Join(t.TempDir(), "session.jsonl")
	for _, row := range []struct{ agent, path, content string }{
		{"hermes", hermes, "app state"},
		{"claude", claude, "source data"},
	} {
		require.NoError(t, os.WriteFile(row.path, []byte(row.content), 0o600))
		dbtest.SeedSession(t, d, row.agent, "test", func(s *db.Session) {
			s.Agent, s.FilePath = row.agent, new(row.path)
		})
	}
	deleted, err := d.SoftDeleteSessions(t.Context(), []string{"hermes"})
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
	session, err := d.GetSessionFull(t.Context(), "hermes")
	require.NoError(t, err)
	require.NotNil(t, session)

	pruner, out := newTestPruner(t, d, "")
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{
		Filter: db.PruneFilter{Agent: "hermes"}, Yes: true,
	}))
	content, err := os.ReadFile(hermes)
	require.NoError(t, err)
	assert.Equal(t, "app state", string(content))
	content, err = os.ReadFile(claude)
	require.NoError(t, err)
	assert.Equal(t, "source data", string(content))
	session, err = d.GetSessionFull(t.Context(), "hermes")
	require.NoError(t, err)
	assert.Nil(t, session)
	session, err = d.GetSessionFull(t.Context(), "claude")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "claude", session.Agent)
	assert.Equal(t, new(claude), session.FilePath)
	assert.Contains(t, out.String(), "Deleted 1 session, removed 0 files (0 B reclaimed), left 1 source file in place")
}

func TestPrunerRemovesClaudeAndKeepsHermes(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	claude := filepath.Join(t.TempDir(), "session.jsonl")
	hermes := filepath.Join(t.TempDir(), "state.db")
	for _, row := range []struct{ agent, path string }{{"claude", claude}, {"hermes", hermes}} {
		require.NoError(t, os.WriteFile(row.path, []byte("source data"), 0o600))
		dbtest.SeedSession(t, d, row.agent, "test", func(s *db.Session) {
			s.Agent, s.FilePath, s.FileSize = row.agent, new(row.path), new(int64(11))
			if row.agent == "hermes" {
				s.FileMtime = new(int64(1))
			}
		})
	}
	pruner, out := newTestPruner(t, d, "")
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{
		Filter: db.PruneFilter{Project: "test"}, Yes: true,
	}))
	assert.NoFileExists(t, claude)
	content, err := os.ReadFile(hermes)
	require.NoError(t, err)
	assert.Equal(t, "source data", string(content))
	for _, id := range []string{"claude", "hermes"} {
		session, err := d.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Nil(t, session)
	}
	assert.Contains(t, out.String(), "Found 2 sessions (11 B on disk), will leave 1 source file in place")
	assert.Contains(t, out.String(), "Deleted 2 sessions, removed 1 file (11 B reclaimed), left 1 source file in place")
}

func TestPrunerRemovesStandaloneTranscripts(t *testing.T) {
	for _, agent := range []string{"hermes", "augure-desktop", "pi"} {
		t.Run(agent, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			root := t.TempDir()
			store := filepath.Join(root, "state.db")
			jsonl := filepath.Join(root, "sessions", "one.jsonl")
			json := filepath.Join(root, "session_two.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(jsonl), 0o700))
			for i, path := range []string{store, jsonl, json} {
				require.NoError(t, os.WriteFile(path, []byte("source data"), 0o600))
				dbtest.SeedSession(t, d, fmt.Sprintf("s%d", i), "test", func(s *db.Session) {
					s.Agent, s.FilePath, s.FileSize = agent, new(path), new(int64(11))
				})
			}
			pruner, out := newTestPruner(t, d, "")
			require.NoError(t, pruner.Prune(t.Context(), PruneConfig{
				Filter: db.PruneFilter{Project: "test"}, Yes: true,
			}))
			assert.NoFileExists(t, jsonl)
			assert.NoFileExists(t, json)
			if agent == "pi" {
				assert.NoFileExists(t, store)
				assert.Contains(t, out.String(), "Found 3 sessions (33 B on disk)")
				assert.Contains(t, out.String(), "Deleted 3 sessions, removed 3 files (33 B reclaimed)")
			} else {
				content, err := os.ReadFile(store)
				require.NoError(t, err)
				assert.Equal(t, "source data", string(content))
				assert.Contains(t, out.String(), "Found 3 sessions (22 B on disk), will leave 1 source file in place")
				assert.Contains(t, out.String(), "Deleted 3 sessions, removed 2 files (22 B reclaimed), left 1 source file in place")
			}
		})
	}
}

func TestPrunerRemovesConversationFilesBesideTheStoredPath(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		agent, stored string
		conversation  []string
		kept          []string
	}{
		{
			agent: "roocode", stored: "tasks/t1/history_item.json",
			conversation: []string{"tasks/t1/ui_messages.json", "tasks/t1/api_conversation_history.json"},
			kept:         []string{"tasks/t2/ui_messages.json"},
		},
		{
			agent: "kilo-legacy", stored: "tasks/t1/task_metadata.json",
			conversation: []string{"tasks/t1/ui_messages.json", "tasks/t1/api_conversation_history.json"},
			kept:         []string{"tasks/t2/ui_messages.json"},
		},
		{
			agent: "codebuddy", stored: "history/ws/s1/index.json",
			conversation: []string{"history/ws/s1/messages/m1.json", "history/ws/s1/messages/m2.json"},
			kept:         []string{"history/ws/index.json", "history/ws/s2/messages/m1.json"},
		},
		{
			agent: "cline", stored: "sessions/s1/s1.json",
			conversation: []string{"sessions/s1/s1.messages.json"},
			// A teammate transcript is a session with its own stored path.
			kept: []string{"sessions/s1/mate__1.messages.json"},
		},
		{
			agent: "cortex", stored: "conversations/s1.json",
			conversation: []string{"conversations/s1.history.jsonl"},
			kept:         []string{"conversations/s2.history.jsonl"},
		},
		{
			agent: "grok", stored: "cwd/s1/summary.json",
			conversation: []string{
				"cwd/s1/chat_history.jsonl", "cwd/s1/updates.jsonl",
				"cwd/s1/prompt_context.json", "cwd/s1/compaction_checkpoints/c1.json",
			},
			kept: []string{"cwd/s2/updates.jsonl"},
		},
		{
			// Grok CLI 2.x
			agent: "grok", stored: "sessions/s1/meta.json",
			conversation: []string{
				"sessions/s1/session.sqlite", "sessions/s1/session.sqlite-wal", "sessions/s1/session.sqlite-shm",
			},
			kept: []string{"sessions/s2/session.sqlite"},
		},
	} {
		t.Run(tt.agent+" "+filepath.Base(tt.stored), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			local := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
			for _, name := range slices.Concat([]string{tt.stored}, tt.conversation, tt.kept) {
				require.NoError(t, os.MkdirAll(filepath.Dir(local(name)), 0o700))
				require.NoError(t, os.WriteFile(local(name), []byte("text"), 0o600))
			}
			d := dbtest.OpenTestDB(t)
			dbtest.SeedSession(t, d, "s1", "test", func(s *db.Session) {
				s.Agent, s.FilePath = tt.agent, new(local(tt.stored))
			})
			cfg := PruneConfig{Filter: db.PruneFilter{IDs: []string{"s1"}}}
			total := len(tt.conversation) + 1

			cfg.DryRun = true
			preview, out := newTestPruner(t, d, "")
			require.NoError(t, preview.Prune(t.Context(), cfg))
			assert.Contains(t, out.String(), fmt.Sprintf("would delete %d original transcript files", total))
			assert.FileExists(t, local(tt.conversation[0]))

			cfg.DryRun, cfg.Yes = false, true
			pruner, out := newTestPruner(t, d, "")
			require.NoError(t, pruner.Prune(t.Context(), cfg))
			assert.Contains(t, out.String(), fmt.Sprintf("removed %d files", total))
			for _, name := range append(tt.conversation, tt.stored) {
				assert.NoFileExists(t, local(name))
			}
			for _, name := range tt.kept {
				assert.FileExists(t, local(name))
			}
		})
	}
}

func TestPrunerKeepsSessionWithANewerCompanion(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		agent, stored, companion string
		keeps                    bool
	}{
		{"codebuddy", "history/ws/s1/index.json", "history/ws/s1/messages/m1.json", true},
		{"cortex", "conversations/s1.json", "conversations/s1.history.jsonl", true},
		{"roocode", "tasks/t1/history_item.json", "tasks/t1/ui_messages.json", true},
		{"grok", "sessions/s1/meta.json", "sessions/s1/session.sqlite-wal", true},
		// Sync does not read these, so its time says nothing about them.
		{"roocode", "tasks/t1/history_item.json", "tasks/t1/api_conversation_history.json", false},
		{"grok", "sessions/s1/meta.json", "sessions/s1/session.sqlite-shm", false},
	} {
		for _, stage := range []string{"before", "prompt"} {
			t.Run(tt.agent+" "+filepath.Base(tt.companion)+" "+stage, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				stored, companion := filepath.Join(root, filepath.FromSlash(tt.stored)), filepath.Join(root, filepath.FromSlash(tt.companion))
				synced := time.Now().Add(-time.Hour)
				for _, path := range []string{stored, companion} {
					dbtest.WriteTestFile(t, path, bytes.Repeat([]byte("x"), 64)) // more than an empty WAL
					require.NoError(t, os.Chtimes(path, synced, synced))
				}
				d := dbtest.OpenTestDB(t)
				dbtest.SeedSession(t, d, "s1", "test", func(s *db.Session) {
					s.Agent, s.FilePath, s.FileMtime = tt.agent, new(stored), new(synced.UnixNano())
				})
				change := func() { require.NoError(t, os.Chtimes(companion, time.Now(), time.Now())) }
				p, out := newTestPruner(t, d, "")
				if stage == "prompt" {
					p.In = pruneConfirmation(change)
				} else {
					change()
					p.In = strings.NewReader("yes\n")
				}
				require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{Project: "test"}}))
				s, err := d.GetSessionFull(t.Context(), "s1")
				require.NoError(t, err)
				assert.Equal(t, tt.keeps, s != nil)
				if tt.keeps {
					assert.FileExists(t, companion)
					assert.Contains(t, out.String(), companion)
				} else {
					assert.NoFileExists(t, companion)
				}
			})
		}
	}
}

func TestPrunerKeepsSessionWhenItsFilesCannotBeListed(t *testing.T) {
	t.Parallel()
	index := filepath.Join(t.TempDir(), "history", "ws", "s1", "index.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(index), 0o700))
	require.NoError(t, os.WriteFile(index, []byte("{}"), 0o600))
	// A plain file in place of the directory makes the listing fail.
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(index), "messages"), nil, 0o600))
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "s1", "test", func(s *db.Session) {
		s.Agent, s.FilePath = "codebuddy", new(index)
	})

	pruner, _ := newTestPruner(t, d, "")
	require.ErrorContains(t, pruner.Prune(t.Context(), PruneConfig{
		Filter: db.PruneFilter{IDs: []string{"s1"}}, Yes: true,
	}), "listing transcript files")
	assert.FileExists(t, index)
	session, err := d.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestDeleteFilesCountsExistingContainers(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "profile#one", "state.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("app state"), 0o600))
	sessions := []db.Session{
		{Agent: "hermes", FilePath: new(path)},
		{Agent: "hermes", FilePath: new(path + "#one")},
		{Agent: "hermes", FilePath: new(path + "#two")},
		{Agent: "hermes", FilePath: new(filepath.Join(t.TempDir(), "state.db") + "#three")},
	}
	kept := keptSourceFiles(sessions, nil)
	removed, reclaimed := deleteFiles(prunablePaths(t, sessions))
	assert.Equal(t, 0, removed)
	assert.Zero(t, reclaimed)
	assert.Equal(t, 1, kept)
	assert.FileExists(t, path)
}

func TestDeleteFilesDoesNotSplitHashDirectory(t *testing.T) {
	t.Parallel()
	prefix := filepath.Join(t.TempDir(), "profile")
	require.NoError(t, os.WriteFile(prefix, []byte("unrelated file"), 0o600))
	sessions := []db.Session{
		{Agent: "hermes", FilePath: new(filepath.Join(prefix+"#one", "state.db"))},
	}
	kept := keptSourceFiles(sessions, nil)
	removed, reclaimed := deleteFiles(prunablePaths(t, sessions))
	assert.Zero(t, removed)
	assert.Zero(t, reclaimed)
	assert.Zero(t, kept)
	assert.FileExists(t, prefix)
}

func TestPrunerEmptyFilterReturnsError(t *testing.T) {
	d := dbtest.OpenTestDB(t)

	pruner, _ := newTestPruner(t, d, "")
	cfg := PruneConfig{
		Filter: db.PruneFilter{},
	}

	err := pruner.Prune(t.Context(), cfg)
	require.Error(t, err, "expected error for empty filter")
	assert.Contains(t, err.Error(), "at least one filter",
		"error should mention filter requirement")
}

func TestPrunerRejectsInvalidBeforeWithoutDeleting(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T) (*archivedb.DB, string, string) {
		t.Helper()
		d := dbtest.OpenTestDB(t)
		root := t.TempDir()
		oldPath := filepath.Join(root, "old.jsonl")
		recentPath := filepath.Join(root, "recent.jsonl")
		require.NoError(t, os.WriteFile(oldPath, []byte("old transcript"), 0o600))
		require.NoError(t, os.WriteFile(recentPath, []byte("recent transcript"), 0o600))
		dbtest.SeedSession(t, d, "old", "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.FilePath = new(oldPath)
			s.EndedAt = new("2025-01-05T12:00:00Z")
		})
		dbtest.SeedSession(t, d, "recent", "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.FilePath = new(recentPath)
			s.EndedAt = new("2026-12-20T12:00:00Z")
		})
		return d, oldPath, recentPath
	}

	d, oldPath, recentPath := seed(t)

	for _, before := range []string{"30d", "6/1/2025", "nonsense", "2026-02-29"} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dryRun=%t", before, dryRun), func(t *testing.T) {
				t.Parallel()
				pruner, out := newTestPruner(t, d, "")
				err := pruner.Prune(t.Context(), PruneConfig{
					Filter: db.PruneFilter{Before: before},
					DryRun: dryRun,
					Yes:    true,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), before)
				assert.Contains(t, err.Error(), "YYYY-MM-DD")
				assert.Empty(t, out.String())

				for _, row := range []struct{ id, path string }{
					{"old", oldPath},
					{"recent", recentPath},
				} {
					session, getErr := d.GetSession(t.Context(), row.id)
					require.NoError(t, getErr)
					assert.NotNil(t, session, "session %s must remain after invalid --before %q", row.id, before)
					assert.FileExists(t, row.path, "transcript %s must remain after invalid --before %q", row.path, before)
				}
			})
		}
	}

	t.Run("valid_date", func(t *testing.T) {
		t.Parallel()
		d, oldPath, recentPath := seed(t)
		pruner, _ := newTestPruner(t, d, "")
		require.NoError(t, pruner.Prune(t.Context(), PruneConfig{
			Filter: db.PruneFilter{Before: "2025-06-01"},
			Yes:    true,
		}))
		oldSession, err := d.GetSession(t.Context(), "old")
		require.NoError(t, err)
		assert.Nil(t, oldSession)
		assert.NoFileExists(t, oldPath)

		recentSession, err := d.GetSession(t.Context(), "recent")
		require.NoError(t, err)
		assert.NotNil(t, recentSession)
		assert.FileExists(t, recentPath)
	})
}

func TestPrunerPrunesChainsInOnePass(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	rows := []struct{ id, parent string }{
		{"parent", ""}, {"child", "parent"}, {"grandchild", "child"},
	}
	for _, row := range rows {
		path := filepath.Join(root, row.id+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte("transcript"), 0o600))
		dbtest.SeedSession(t, d, row.id, "test", func(s *db.Session) {
			s.Agent, s.FilePath, s.EndedAt = "claude", new(path), new("2024-01-01")
			if row.parent != "" {
				s.ParentSessionID = new(row.parent)
			}
		})
	}
	pruner, _ := newTestPruner(t, d, "")
	filter := db.PruneFilter{Before: "2026-11-02"}
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: filter, Yes: true}))
	for _, row := range rows {
		session, err := d.GetSessionFull(t.Context(), row.id)
		require.NoError(t, err)
		assert.Nil(t, session, row.id)
		assert.NoFileExists(t, filepath.Join(root, row.id+".jsonl"))
	}
}

func TestConfirm(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{"yes lowercase", "y\n", true},
		{"yes full", "yes\n", true},
		{"YES uppercase", "YES\n", true},
		{"no", "n\n", false},
		{"empty", "\n", false},
		{"other text", "maybe\n", false},
		{"y with spaces", "  y  \n", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := strings.NewReader(tt.input)
			out := &bytes.Buffer{}
			got := cli.Confirm(in, out, "Delete?")
			assert.Equal(t, tt.want, got)
			assert.Contains(t, out.String(), "[y/N]",
				"prompt missing [y/N]")
		})
	}
}

func TestWriteSummary(t *testing.T) {
	t.Parallel()
	sessions := []db.Session{
		{ID: "s1", Project: "projA", FileSize: new(int64(1024))},
		{ID: "s2", Project: "projA", FileSize: new(int64(2048))},
		{ID: "s3", Project: "projB", DeletedAt: new("2025-01-01T00:00:00Z")},
	}

	var buf bytes.Buffer
	writeSummary(&buf, sessions, nil)
	out := buf.String()

	want := `Found 3 sessions (3.0 KB on disk), 1 in trash

By project:
  projA                                    2
  projB                                    1
`
	assert.Equal(t, want, out, "writeSummary() mismatch")
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		input int64
		want  string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{1073741824, "1.0 GB"},
	}

	for _, tt := range tests {
		name := fmt.Sprintf("%d_bytes", tt.input)
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, cli.FormatBytes(tt.input),
				"formatBytes(%d)", tt.input)
		})
	}
}

func TestPrunerMaxMessagesCountsUserOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)

	// Session with 1 user message + 49 assistant messages.
	// max-messages=1 should match because only user messages
	// are counted.
	dbtest.SeedSession(t, d, "oneshot", "proj", func(s *db.Session) {
		s.MessageCount = 50
	})
	msgs := []db.Message{dbtest.UserMsg("oneshot", 0, "do it")}
	for i := 1; i < 50; i++ {
		msgs = append(msgs,
			dbtest.AsstMsg("oneshot", i, "working..."))
	}
	dbtest.SeedMessages(t, d, msgs...)

	// Session with 5 user messages + 5 assistant messages.
	// max-messages=1 should NOT match.
	dbtest.SeedSession(t, d, "multi", "proj", func(s *db.Session) {
		s.MessageCount = 10
	})
	dbtest.SeedMessages(t, d,
		dbtest.UserMsg("multi", 0, "step 1"),
		dbtest.AsstMsg("multi", 1, "done 1"),
		dbtest.UserMsg("multi", 2, "step 2"),
		dbtest.AsstMsg("multi", 3, "done 2"),
		dbtest.UserMsg("multi", 4, "step 3"),
		dbtest.AsstMsg("multi", 5, "done 3"),
		dbtest.UserMsg("multi", 6, "step 4"),
		dbtest.AsstMsg("multi", 7, "done 4"),
		dbtest.UserMsg("multi", 8, "step 5"),
		dbtest.AsstMsg("multi", 9, "done 5"),
	)

	pruner, buf := newTestPruner(t, d, "")
	cfg := PruneConfig{
		Filter: db.PruneFilter{MaxMessages: new(1)},
		DryRun: true,
	}

	require.NoError(t, pruner.Prune(t.Context(), cfg), "Prune")

	out := buf.String()
	assert.Contains(t, out, "Found 1 session (",
		"expected 1 match (oneshot only)")
}

func TestPruner_PruneScenarios(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		cfg        PruneConfig
		wantOutput []string
		wantKept   bool
	}{
		{
			name:       "dry run",
			cfg:        PruneConfig{Filter: db.PruneFilter{Project: "test"}, DryRun: true},
			wantOutput: []string{"Dry run", "Found 1 session ("},
			wantKept:   true,
		},
		{
			name:       "no matches",
			cfg:        PruneConfig{Filter: db.PruneFilter{Project: "nonexistent"}},
			wantOutput: []string{"No sessions to delete"},
			wantKept:   true,
		},
		{
			name:       "abort",
			input:      "n\n",
			cfg:        PruneConfig{Filter: db.PruneFilter{Project: "test"}},
			wantOutput: []string{"Delete 1 session from the archive and 0 original transcript files from disk?", "Aborted"},
			wantKept:   true,
		},
		{
			name:       "confirm delete",
			input:      "y\n",
			cfg:        PruneConfig{Filter: db.PruneFilter{Project: "test"}},
			wantOutput: []string{"Deleted 1 session,"},
			wantKept:   false,
		},
		{
			name:       "yes flag skips prompt",
			cfg:        PruneConfig{Filter: db.PruneFilter{Project: "test"}, Yes: true},
			wantOutput: []string{"Deleted 1 session,"},
			wantKept:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			dbtest.SeedSession(t, d, "s1", "test", func(s *db.Session) {
				s.EndedAt = new("2024-01-01T00:00:00Z")
				s.MessageCount = 0
			})

			pruner, buf := newTestPruner(t, d, tt.input)
			require.NoError(t, pruner.Prune(t.Context(), tt.cfg), "Prune")

			out := buf.String()
			for _, want := range tt.wantOutput {
				assert.Contains(t, out, want,
					"expected output containing %q", want)
			}
			if tt.cfg.Yes {
				assert.NotContains(t, out, "[y/N]",
					"should not prompt when --yes is set")
			}

			s, _ := d.GetSession(t.Context(), "s1")
			if tt.wantKept {
				assert.NotNil(t, s, "session was deleted unexpectedly")
			} else {
				assert.Nil(t, s, "session still exists")
			}
		})
	}
}

func TestPrunerKeepsStarsAndPins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	for _, id := range []string{"star", "pin", "both", "other", "parent"} {
		dbtest.SeedSession(t, d, id, "test")
	}
	dbtest.SeedSession(t, d, "child", "test", func(s *db.Session) { s.ParentSessionID = new("parent") })
	for _, id := range []string{"star", "both", "child"} {
		_, err := d.StarSession(ctx, id)
		require.NoError(t, err)
	}
	for _, id := range []string{"pin", "both"} {
		dbtest.SeedMessages(t, d, dbtest.UserMsg(id, 0, "keep this"))
		msgs, err := d.GetMessages(ctx, id, 0, 1, true)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		_, err = d.PinMessage(ctx, id, msgs[0].ID, new("decision"))
		require.NoError(t, err)
	}
	p, out := newTestPruner(t, d, "yes\n")
	for _, dryRun := range []bool{true, false} {
		out.Reset()
		require.NoError(t, p.Prune(ctx, PruneConfig{Filter: db.PruneFilter{Project: "test"}, DryRun: dryRun}))
		assert.Contains(t, out.String(), "Keeping 4 sessions with a star or pinned messages, plus any parent sessions and subagents.")
		assert.Contains(t, out.String(), "Found 1 session (")
		other, err := d.GetSession(ctx, "other")
		require.NoError(t, err)
		assert.Equal(t, dryRun, other != nil)
	}
	out.Reset()
	require.NoError(t, p.Prune(ctx, PruneConfig{Filter: db.PruneFilter{Project: "test"}, Yes: true}))
	assert.Contains(t, out.String(), "Keeping 4 sessions with a star or pinned messages, plus any parent sessions and subagents.")
	assert.NotContains(t, out.String(), "none match")
	assert.NotContains(t, out.String(), "sync --full")
	require.NoError(t, p.Prune(ctx, PruneConfig{Filter: db.PruneFilter{IDs: []string{"star", "pin", "both"}}, Yes: true}))
	for _, id := range []string{"star", "pin", "both"} {
		session, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, session)
	}
}

func TestPrunerSaysNothingToDeleteWhenAllKept(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"star", "pin", "changed", "changed during prompt"} {
		for _, dryRun := range []bool{true, false} {
			if dryRun && reason == "changed during prompt" {
				continue
			}
			t.Run(fmt.Sprintf("%s/dryRun=%t", reason, dryRun), func(t *testing.T) {
				t.Parallel()
				d := dbtest.OpenTestDB(t)
				path := filepath.Join(t.TempDir(), "kept.jsonl")
				dbtest.WriteTestFile(t, path, []byte("old"))
				info, err := os.Stat(path)
				require.NoError(t, err)
				dbtest.SeedSession(t, d, "kept", "test", func(s *db.Session) {
					s.FilePath, s.FileMtime = new(path), new(info.ModTime().UnixNano())
				})
				p, out := newTestPruner(t, d, "")
				change := func() {
					later := info.ModTime().Add(time.Minute)
					require.NoError(t, os.Chtimes(path, later, later))
				}
				switch reason {
				case "star":
					_, err = d.StarSession(t.Context(), "kept")
					require.NoError(t, err)
				case "pin":
					dbtest.SeedMessages(t, d, dbtest.UserMsg("kept", 0, "keep this"))
					msgs, err := d.GetMessages(t.Context(), "kept", 0, 1, true)
					require.NoError(t, err)
					require.Len(t, msgs, 1)
					_, err = d.PinMessage(t.Context(), "kept", msgs[0].ID, nil)
					require.NoError(t, err)
				case "changed":
					change()
				case "changed during prompt":
					p.In = pruneConfirmation(change)
				}
				require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{Project: "test"}, DryRun: dryRun}))
				assert.Equal(t, 1, strings.Count(out.String(), "No sessions to delete: every match is being kept.\n"), out.String())
				session, err := d.GetSession(t.Context(), "kept")
				require.NoError(t, err)
				assert.NotNil(t, session)
				assert.FileExists(t, path)
			})
		}
	}
}

func TestPrunerAgentKeepsTrashedStar(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "star", "test")
	_, err := d.StarSession(t.Context(), "star")
	require.NoError(t, err)
	deleted, err := d.SoftDeleteSessions(t.Context(), []string{"star"})
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
	p, out := newTestPruner(t, d, "")
	require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{Agent: "claude"}, Yes: true}))
	assert.Contains(t, out.String(), "Keeping 1 session with a star")
	session, err := d.GetSessionFull(t.Context(), "star")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestPrunerIDs(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dryRun=%t", dryRun), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			dbtest.SeedSession(t, d, "selected", "test")
			dbtest.SeedSession(t, d, "kept", "test")
			pruner, out := newTestPruner(t, d, "")
			require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: []string{"selected"}}, DryRun: dryRun, Yes: true}))
			assert.Contains(t, out.String(), "Session IDs:\nselected")
			selected, err := d.GetSession(t.Context(), "selected")
			require.NoError(t, err)
			assert.Equal(t, dryRun, selected != nil)
			kept, err := d.GetSession(t.Context(), "kept")
			require.NoError(t, err)
			assert.NotNil(t, kept)
		})
	}
}

func TestPrunerIDsRejectIncompleteSelection(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "parent", "test")
	dbtest.SeedSession(t, d, "child", "test", func(s *db.Session) { s.ParentSessionID = new("parent") })
	dbtest.SeedSession(t, d, "ok", "test")
	pruner, _ := newTestPruner(t, d, "")
	err := pruner.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: []string{"parent", "missing", "", "ok"}}, Yes: true})
	require.ErrorContains(t, err, `"parent": not found, or it or a descendant does not match the filters`)
	require.ErrorContains(t, err, `"missing": not found`)
	require.ErrorContains(t, err, `"": not found`)
	parent, err := d.GetSession(t.Context(), "parent")
	require.NoError(t, err)
	require.NotNil(t, parent)
	ok, err := d.GetSession(t.Context(), "ok")
	require.NoError(t, err)
	assert.NotNil(t, ok)
}

func TestPrunerKeepsTranscriptReferencedByUnselectedSession(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "shared.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("transcript"), 0o600))
	dbtest.SeedSession(t, d, "parent", "test", func(s *db.Session) { s.Agent = "claude"; s.FilePath = new(path) })
	dbtest.SeedSession(t, d, "fork", "test", func(s *db.Session) { s.Agent = "claude"; s.FilePath = new(path); s.ParentSessionID = new("parent") })
	pruner, out := newTestPruner(t, d, "")
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: []string{"fork"}}, Yes: true}))
	assert.FileExists(t, path)
	assert.Contains(t, out.String(), "will leave 1 source file in place")
	assert.Contains(t, out.String(), "left 1 source file in place")
}

func TestPrunerKeepsNonUTF8SharedPath(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "shared-\xff.jsonl")
	err := os.WriteFile(path, []byte("transcript"), 0o600)
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EILSEQ) {
		t.Skipf("filesystem rejects invalid UTF-8 filenames: %v", err)
	}
	require.NoError(t, err)
	dbtest.SeedSession(t, d, "selected", "test", func(s *db.Session) { s.Agent = "claude"; s.FilePath = new(path) })
	dbtest.SeedSession(t, d, "kept", "test", func(s *db.Session) { s.Agent = "claude"; s.FilePath = new(path) })
	pruner, out := newTestPruner(t, d, "")
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: []string{"selected"}}, Yes: true}))
	assert.FileExists(t, path)
	assert.Contains(t, out.String(), "left 1 source file in place")
}

func TestPrunerDatabaseEntry(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	require.NoError(t, os.WriteFile(path, []byte("app data"), 0o600))
	dbtest.SeedSession(t, d, "entry", "test", func(s *db.Session) {
		s.Agent = "opencode"
		s.FilePath = new(path + "#entry")
	})
	pruner, out := newTestPruner(t, d, "y\n")
	require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: []string{"entry"}}}))
	assert.Contains(t, out.String(), "and 0 original transcript files from disk?")
	assert.FileExists(t, path)
}

func TestPrunerFilterSharedPaths(t *testing.T) {
	for _, pathCount := range []int{2, 1001} {
		t.Run(fmt.Sprintf("paths=%d", pathCount), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			dir := t.TempDir()
			removed := filepath.Join(dir, "removed.jsonl")
			kept := filepath.Join(dir, "kept.jsonl")
			for _, path := range []string{removed, kept} {
				require.NoError(t, os.WriteFile(path, []byte("transcript"), 0o600))
			}
			for i := range pathCount - 2 {
				path := filepath.Join(dir, fmt.Sprintf("missing-%d.jsonl", i))
				dbtest.SeedSession(t, d, fmt.Sprintf("filler-%d", i), "test", func(s *db.Session) { s.Agent = "codex"; s.FilePath = new(path) })
			}
			for _, id := range []string{"one", "two"} {
				dbtest.SeedSession(t, d, id, "test", func(s *db.Session) { s.Agent = "codex"; s.FilePath = new(removed); s.FileSize = new(int64(10)) })
			}
			dbtest.SeedSession(t, d, "selected", "test", func(s *db.Session) { s.Agent = "codex"; s.FilePath = new(kept); s.FileSize = new(int64(10)) })
			dbtest.SeedSession(t, d, "trashed", "test", func(s *db.Session) { s.Agent = "claude"; s.FilePath = new(kept) })
			require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
			pruner, out := newTestPruner(t, d, "")
			filter := db.PruneFilter{Agent: "codex"}
			require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: filter, DryRun: true}))
			assert.Contains(t, out.String(), "Pruning would delete 1 original transcript file from disk.")
			assert.FileExists(t, removed)
			out.Reset()
			require.NoError(t, pruner.Prune(t.Context(), PruneConfig{Filter: filter, Yes: true}))
			assert.NoFileExists(t, removed)
			assert.FileExists(t, kept)
			assert.Contains(t, out.String(), fmt.Sprintf("Found %d sessions (20 B on disk)", pathCount+1))
			assert.Contains(t, out.String(), "will leave 1 source file in place")
			assert.Contains(t, out.String(), "removed 1 file (")
			assert.Contains(t, out.String(), "left 1 source file in place")
		})
	}
}

func TestDeleteFilesRemovesFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	subdir := filepath.Join(dir, "session1")
	require.NoError(t, os.MkdirAll(subdir, 0o755))

	f := filepath.Join(subdir, "data.jsonl")
	require.NoError(t, os.WriteFile(f, []byte("test data"), 0o644))

	sessions := []db.Session{
		{ID: "s1", FilePath: new(f)},
	}

	removed, reclaimed := deleteFiles(prunablePaths(t, sessions))
	assert.Equal(t, 1, removed)
	assert.Equal(t, int64(9), reclaimed)

	// File should be gone.
	_, err := os.Stat(f)
	assert.True(t, os.IsNotExist(err), "file still exists")

	// Empty parent dir should be removed.
	_, err = os.Stat(subdir)
	assert.True(t, os.IsNotExist(err), "empty parent dir still exists")
}

func TestDeleteFilesMissingFile(t *testing.T) {
	t.Parallel()
	sessions := []db.Session{
		{ID: "s1", FilePath: new("/nonexistent/path/file.jsonl")},
	}

	removed, reclaimed := deleteFiles(prunablePaths(t, sessions))
	assert.Equal(t, 0, removed)
	assert.Equal(t, int64(0), reclaimed)
}

func TestDeleteFilesNilPath(t *testing.T) {
	t.Parallel()
	sessions := []db.Session{
		{ID: "s1", FilePath: nil},
	}

	removed, reclaimed := deleteFiles(prunablePaths(t, sessions))
	assert.Equal(t, 0, removed)
	assert.Equal(t, int64(0), reclaimed)
}

func prunablePaths(t *testing.T, sessions []db.Session) []pruneFile {
	t.Helper()
	paths, err := pruneFilePaths(sessions, nil)
	require.NoError(t, err)
	return paths
}

func newTestPruner(t *testing.T, d *archivedb.DB, input string) (*Pruner, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	p := &Pruner{
		DB:  d,
		Out: &buf,
		In:  strings.NewReader(input),
	}
	return p, &buf
}

func TestPruneHelpWarnsAboutFiles(t *testing.T) {
	for _, args := range [][]string{{"prune", "--help"}, {"session", "prune", "--help"}} {
		out, err := clitest.ExecuteCommand(newRootCommand(), args...)
		require.NoError(t, err)
		assert.Contains(t, out, "deletes the agents' original transcript files from disk")
	}
}

func TestPruneSkipsInaccessibleDatabaseEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if _, err := os.Stat(path); !os.IsPermission(err) {
		t.Skip("directory permissions don't prevent stat")
	}
	assert.Empty(t, prunablePaths(t, []db.Session{{Agent: "opencode", FilePath: new(path + "#one")}, {Agent: "opencode", FilePath: new(path + "#two")}}))
}

func TestPruneWarnsOnInaccessibleTranscript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if _, err := os.Stat(path); !os.IsPermission(err) {
		t.Skip("directory permissions don't prevent stat")
	}

	var warnings bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&warnings)
	assert.Empty(t, prunablePaths(t, []db.Session{{Agent: "claude", FilePath: &path}}))
	assert.Contains(t, warnings.String(), "warning: inspecting "+path)
}

type pruneConfirmation func()

func (f pruneConfirmation) Read(b []byte) (int, error) {
	f()
	return copy(b, "yes\n"), nil
}

func TestPrunerKeepsChangedTranscript(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"before", "prompt", "both", "deletion"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			path := filepath.Join(t.TempDir(), "child.jsonl")
			dbtest.WriteTestFile(t, path, []byte("old"))
			info, err := os.Stat(path)
			require.NoError(t, err)
			dbtest.SeedSession(t, d, "parent", "test")
			dbtest.SeedSession(t, d, "other", "test")
			dbtest.SeedSession(t, d, "child", "test", func(s *db.Session) {
				s.ParentSessionID = new("parent")
				s.Agent, s.FilePath, s.FileMtime = "claude", new(path), new(info.ModTime().UnixNano())
			})
			p, out := newTestPruner(t, d, "yes\n")
			change := func() {
				later := info.ModTime().Add(time.Minute)
				require.NoError(t, os.Chtimes(path, later, later))
			}
			filter := db.PruneFilter{Project: "test"}
			if stage == "deletion" {
				candidates, err := d.FindPruneCandidates(t.Context(), filter)
				require.NoError(t, err)
				files := prunablePaths(t, candidates)
				require.Len(t, files, 1)
				change()
				require.NoError(t, p.deleteCandidates(t.Context(), candidates, files, nil))
				assert.FileExists(t, path)
				assert.Contains(t, out.String(), "Deleted 3 sessions, removed 0 files")
				return
			} else {
				if stage == "both" {
					stale := filepath.Join(t.TempDir(), "stale.jsonl")
					dbtest.WriteTestFile(t, stale, []byte("old"))
					dbtest.SeedSession(t, d, "stale", "test", func(s *db.Session) {
						s.FilePath, s.FileMtime = new(stale), new(int64(1))
					})
				}
				if stage == "prompt" || stage == "both" {
					p.In = pruneConfirmation(change)
				} else {
					change()
				}
				require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: filter}))
			}
			assert.FileExists(t, path)
			assert.Contains(t, out.String(), path)
			if stage == "both" {
				assert.Contains(t, out.String(), "Skipping stale:")
			}
			assert.Equal(t, 1, strings.Count(out.String(), "To prune skipped sessions, restore any in the trash, then run `AGENTSVIEW_NO_DAEMON=1 agentsview source sync --full`."))
			for _, id := range []string{"parent", "child", "other"} {
				s, err := d.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				assert.Equal(t, id == "other", s == nil, id)
			}
		})
	}
}

func TestPrunerIDsRejectChangedSession(t *testing.T) {
	t.Parallel()
	for _, duringPrompt := range []bool{false, true} {
		t.Run(fmt.Sprintf("duringPrompt=%t", duringPrompt), func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			dir := t.TempDir()
			ids := []string{"unchanged", "changed"}
			for _, id := range ids {
				path := filepath.Join(dir, id)
				dbtest.WriteTestFile(t, path, []byte("old"))
				info, err := os.Stat(path)
				require.NoError(t, err)
				dbtest.SeedSession(t, d, id, "test", func(s *db.Session) {
					s.FilePath, s.FileMtime = new(path), new(info.ModTime().UnixNano())
				})
			}
			change := func() {
				wal := filepath.Join(dir, "changed-wal")
				dbtest.WriteTestFile(t, wal, make([]byte, 32+24+4096))
				later := time.Now().Add(time.Minute)
				require.NoError(t, os.Chtimes(wal, later, later))
			}
			p, _ := newTestPruner(t, d, "yes\n")
			if duringPrompt {
				p.In = pruneConfirmation(change)
			} else {
				change()
			}
			err := p.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{IDs: ids}})
			require.ErrorContains(t, err, `"changed"`)
			for _, id := range ids {
				assert.FileExists(t, filepath.Join(dir, id))
				s, err := d.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				assert.NotNil(t, s)
			}
		})
	}
}

func TestPrunerUnchangedSyncedTranscripts(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentVSCodeCopilot, parser.AgentClaude} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			root := t.TempDir()
			const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
			var path string
			// Only the three fixture types listed above are exercised.
			//exhaustive:ignore
			switch agent {
			case parser.AgentCodex:
				root = filepath.Join(root, "sessions")
				name := "rollout-2025-01-01T00-00-00-" + id + ".jsonl"
				data, err := os.ReadFile(filepath.Join("../../internal/parser/testdata/data-version-corpus/codex/2025/01/01", name))
				require.NoError(t, err)
				path = filepath.Join(root, "2025/01/01", name)
				dbtest.WriteTestFile(t, path, data)
			case parser.AgentVSCodeCopilot:
				dir := filepath.Join(root, "workspaceStorage", "abc123")
				path = filepath.Join(dir, "chatSessions", id+".json")
				dbtest.WriteTestFile(t, path, []byte(`{"version":3,"sessionId":"`+id+`","creationDate":1786000235709,"requests":[{"requestId":"r1","timestamp":1786000291425,"message":{"text":"hi"},"response":[{"value":"hello"}]}]}`))
				dbtest.WriteTestFile(t, filepath.Join(dir, "workspace.json"), []byte(`{"folder":"file:///work/project"}`))
			case parser.AgentClaude:
				path = filepath.Join(root, "project", id+".jsonl")
				dbtest.WriteTestFile(t, path, []byte(`{"type":"user","uuid":"u1","timestamp":"2025-01-01T00:00:00Z","message":{"role":"user","content":"hello"}}
{"type":`))
			}
			engine := avsync.NewEngine(t.Context(), d, avsync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{agent: {root}}})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			if agent == parser.AgentClaude {
				wal := path + "-wal"
				dbtest.WriteTestFile(t, wal, nil)
				later := time.Now().Add(time.Minute)
				require.NoError(t, os.Chtimes(wal, later, later))
			}
			if agent == parser.AgentCodex {
				index := filepath.Join(filepath.Dir(root), "session_index.jsonl")
				dbtest.WriteTestFile(t, index, []byte(`{"id":"`+id+`","thread_name":"New title"}`+"\n"))
				later := time.Now().Add(time.Minute)
				require.NoError(t, os.Chtimes(index, later, later))
			}
			filter := db.PruneFilter{Agent: string(agent)}
			rows, err := d.FindPruneCandidates(t.Context(), filter)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].FileMtime)
			p, _ := newTestPruner(t, d, "")
			require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: filter, Yes: true}))
			assert.NoFileExists(t, path)
			s, err := d.GetSessionFull(t.Context(), rows[0].ID)
			require.NoError(t, err)
			assert.Nil(t, s)
		})
	}
}

func TestPrunerTouchedTranscriptAfterSync(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			root := t.TempDir()
			path := filepath.Join(root, "sessions", "one.jsonl")
			dbtest.WriteTestFile(t, path, []byte(`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}
{"role":"user","content":"hello","timestamp":"2026-05-14T10:01:00Z"}
`))
			engine := avsync.NewEngine(t.Context(), d, avsync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{agent: {root}}})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			later := time.Now().Add(time.Minute)
			require.NoError(t, os.Chtimes(path, later, later))
			p, out := newTestPruner(t, d, "")
			cfg := PruneConfig{Filter: db.PruneFilter{Agent: string(agent)}, Yes: true}
			require.NoError(t, p.Prune(t.Context(), cfg))
			require.FileExists(t, path)
			require.Contains(t, out.String(), "AGENTSVIEW_NO_DAEMON=1 agentsview source sync --full")
			require.Equal(t, 1, engine.ResyncAll(t.Context(), nil).Synced)
			require.NoError(t, p.Prune(t.Context(), cfg))
			assert.NoFileExists(t, path)
		})
	}
}

func TestPrunerKeepsUncheckedTranscript(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"", "-wal"} {
		t.Run("transcript"+suffix, func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			if suffix != "" {
				dbtest.WriteTestFile(t, path, []byte("old"))
			}
			if err := os.Symlink(path+suffix, path+suffix); err != nil {
				t.Skipf("cannot create symlink loop: %v", err)
			}
			_, statErr := os.Stat(path + suffix)
			require.Error(t, statErr)
			require.False(t, os.IsNotExist(statErr))
			dbtest.SeedSession(t, d, "chat", "test", func(s *db.Session) {
				s.Agent, s.FilePath, s.FileMtime = "claude", new(path), new(time.Now().Add(time.Minute).UnixNano())
			})
			p, out := newTestPruner(t, d, "")
			require.NoError(t, p.Prune(t.Context(), PruneConfig{Filter: db.PruneFilter{Project: "test"}, Yes: true}))
			session, err := d.GetSession(t.Context(), "chat")
			require.NoError(t, err)
			assert.NotNil(t, session)
			assert.Contains(t, out.String(), "changed since the last sync or could not be checked")
			assert.Contains(t, out.String(), statErr.Error())
		})
	}
}
