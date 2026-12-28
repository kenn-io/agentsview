// ABOUTME: Session list filters, source-path JSON, flag validation, and resume behavior.
package query

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/service"
)

func TestSessionListIncludeSource(t *testing.T) {
	seed := func(t *testing.T, dataDir string) {
		t.Helper()
		sourcePath := filepath.Join(
			dataDir, ".claude", "projects", "agentsview", "session-source.jsonl",
		)
		oddPath := filepath.Join(dataDir, "odd path", "session [special].jsonl")
		stableActivity := func(s *db.Session) {
			activity := "2024-01-01T00:00:00Z"
			s.StartedAt = &activity
			s.EndedAt = &activity
		}
		daemontest.SeedSessionsWithOpts(t, dataDir,
			clitest.SessionSeed{
				ID: "with-source", Project: "proj",
				Mut: func(s *db.Session) {
					stableActivity(s)
					s.FilePath = &sourcePath
				},
			},
			clitest.SessionSeed{
				ID: "without-source", Project: "proj",
				Mut: stableActivity,
			},
			clitest.SessionSeed{
				ID: "odd-source", Project: "proj",
				Mut: func(s *db.Session) {
					stableActivity(s)
					s.FilePath = &oddPath
				},
			},
		)
	}
	assertSessionList := func(t *testing.T, out string) []map[string]any {
		t.Helper()

		got := clitest.DecodeCLIJSON[clitest.CLISessionList](t, out)
		require.Equal(t, 3, got.Total)
		require.Len(t, got.Sessions, 3)
		ids := make([]string, 0, len(got.Sessions))
		for _, session := range got.Sessions {
			id, ok := session["id"].(string)
			require.True(t, ok)
			ids = append(ids, id)
		}
		assert.ElementsMatch(t,
			[]string{"with-source", "without-source", "odd-source"}, ids)
		return got.Sessions
	}

	t.Run("enabled", func(t *testing.T) {
		dataDir := clitest.NewAgentDataDir(t)
		seed(t, dataDir)

		out, err := clitest.ExecuteCommand(newRootCommand(),
			"session", "list", "--format", "json", "--include-source")
		require.NoError(t, err)
		sessions := assertSessionList(t, out)
		for _, session := range sessions {
			switch session["id"] {
			case "with-source":
				assert.Equal(t, filepath.Join(
					dataDir, ".claude", "projects", "agentsview", "session-source.jsonl",
				), session["file_path"])
			case "odd-source":
				assert.Equal(t, filepath.Join(
					dataDir, "odd path", "session [special].jsonl",
				), session["file_path"])
			case "without-source":
				assert.NotContains(t, session, "file_path")
			}
		}
	})

	t.Run("default", func(t *testing.T) {
		dataDir := clitest.NewAgentDataDir(t)
		seed(t, dataDir)

		out, err := clitest.ExecuteCommand(newRootCommand(),
			"session", "list", "--format", "json")
		require.NoError(t, err)
		for _, session := range assertSessionList(t, out) {
			assert.NotContains(t, session, "file_path")
		}
	})

	t.Run("explicit_false", func(t *testing.T) {
		dataDir := clitest.NewAgentDataDir(t)
		seed(t, dataDir)

		out, err := clitest.ExecuteCommand(newRootCommand(),
			"session", "list", "--format", "json", "--include-source=false")
		require.NoError(t, err)
		for _, session := range assertSessionList(t, out) {
			assert.NotContains(t, session, "file_path")
		}
	})

	t.Run("human", func(t *testing.T) {
		dataDir := clitest.NewAgentDataDir(t)
		seed(t, dataDir)

		without, err := clitest.ExecuteCommand(newRootCommand(), "session", "list")
		require.NoError(t, err)
		with, err := clitest.ExecuteCommand(newRootCommand(),
			"session", "list", "--include-source")
		require.NoError(t, err)
		assert.Equal(t, without, with)
	})
}

func TestSessionListLabelsSkipChildCountsWithExplicitExclusions(t *testing.T) {
	for _, toggle := range []string{"--include-one-shot=false", "--include-automated=false"} {
		dataDir := clitest.NewAgentDataDir(t)
		daemontest.SeedSessionsWithOpts(t, dataDir, clitest.SessionSeed{ID: "parent", Project: "proj"}, clitest.SessionSeed{ID: "worker", Project: "proj", Mut: func(s *db.Session) {
			s.ParentSessionID = new("parent")
			s.RelationshipType = "subagent"
			s.UserMessageCount = 1
			s.IsAutomated = toggle == "--include-automated=false"
			if s.IsAutomated {
				s.UserMessageCount = 3
				s.SessionKind = "roborev"
			}
		}})
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "label", "worker", "nightly")
		require.NoError(t, err)
		args := []string{"session", "list", "--format", "json", "--label", "nightly", toggle}
		cmd := newRootCommand()
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
		list := clitest.DecodeCLIJSON[clitest.CLISessionList](t, stdout.String())
		assert.Empty(t, list.Sessions)
		assert.NotContains(t, stderr.String(), "child")
	}
}

// TestSessionListSinceMutuallyExclusiveWithActiveSince verifies the error is
// returned before any service/DB access is attempted (no data dir is set up
// here): --since resolution runs ahead of ResolveService in the command.
func TestSessionListSinceMutuallyExclusiveWithActiveSince(t *testing.T) {
	_, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "list", "--since", "14d",
		"--active-since", "2024-01-01T00:00:00Z")
	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"--since and --active-since are mutually exclusive")
}

func TestSessionListSinceRejectsInvalidFormat(t *testing.T) {
	_, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "list", "--since", "3x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --since")
}

// TestSessionListSinceFiltersByActivity is the end-to-end regression test:
// --since must narrow results the same way --active-since already does,
// by resolving to an RFC3339 boundary and threading it through unchanged.
func TestSessionListSinceFiltersByActivity(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		activitySeed("fresh", 2*time.Hour),
		activitySeed("stale", 20*24*time.Hour),
	)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "list", "--since", "7d", "--format", "json")
	require.NoError(t, err)

	assert.Equal(t, []string{"fresh"}, sessionListIDs(t, out))
}

// TestSessionListSinceAcceptsAbsoluteDate covers the YYYY-MM-DD form of
// --since alongside the relative-duration form already covered above.
func TestSessionListSinceAcceptsAbsoluteDate(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		activitySeed("fresh", 2*time.Hour),
		activitySeed("stale", 20*24*time.Hour),
	)

	yesterday := time.Now().Add(-24 * time.Hour).Format("2006-01-02")
	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "list", "--since", yesterday, "--format", "json")
	require.NoError(t, err)

	assert.Equal(t, []string{"fresh"}, sessionListIDs(t, out))
}

// TestSessionListResumeRespectsExplicitSince is the CRITICAL interaction
// regression test: --resume/--active push a default 15-minute active_since
// window unless an explicit --active-since was given. That guard must also
// recognize an explicit --since, or a session outside the 15-minute default
// but inside the requested --since window would be silently dropped.
func TestSessionListResumeRespectsExplicitSince(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		activitySeed("within-since", 2*time.Hour),
		activitySeed("outside-since", 20*24*time.Hour),
	)

	// 2 hours ago is well outside --resume's default 15-minute window, so
	// this would incorrectly return no sessions if --since were overridden.
	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "list", "--resume", "--since", "1d", "--format", "json")
	require.NoError(t, err)

	assert.Equal(t, []string{"within-since"}, sessionListIDs(t, out))
}

func TestSessionListReportsDefaultExclusionsOnStderr(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemonURL := daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "included", Project: "proj"},
		clitest.SessionSeed{ID: "child", Project: "proj", Mut: func(s *db.Session) {
			s.ParentSessionID = new("included")
			s.RelationshipType = "subagent"
		}},
		clitest.SessionSeed{
			ID:      "one-shot",
			Project: "proj",
			Mut: func(s *db.Session) {
				s.UserMessageCount = 1
			},
		},
		clitest.SessionSeed{
			ID:      "automated",
			Project: "proj",
			Mut: func(s *db.Session) {
				msg := "You are a code reviewer. Review this change."
				s.FirstMessage = &msg
				s.UserMessageCount = 1
			},
		},
	)

	target, err := url.Parse(daemonURL)
	require.NoError(t, err)
	upstream := httputil.NewSingleHostReverseProxy(target)
	calls := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions" {
			calls++
		}
		r.Host = target.Host
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, proxy.URL)

	root := newRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"session", "list", "--format", "json"})

	_, err = root.ExecuteC()
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.NotContains(t, stdout.String(), "exclusion_counts")
	got := clitest.DecodeCLIJSON[clitest.CLISessionList](t, stdout.String())
	require.Equal(t, 1, got.Total)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "included", got.Sessions[0]["id"])
	assert.Equal(t, "Excluded 3 sessions by default: 1 one-shot, 1 automated, 1 child. For one-shot or automated sessions, use --include-one-shot and/or --include-automated. For child sessions, use --include-one-shot --include-automated --include-children.\n", stderr.String())
}

// TestResolveSinceFlag_ResolvesRelativeWindow is a fast unit test of the
// shared flag-resolution helper: since ParseSince resolves against
// time.Now() with no clock-injection seam in this command, the returned
// RFC3339 boundary is asserted to fall within a tolerance window around
// now minus the requested duration rather than an exact instant.
func TestResolveSinceFlag_ResolvesRelativeWindow(t *testing.T) {
	t.Parallel()
	before := time.Now().Add(-14 * 24 * time.Hour)
	got, err := resolveSinceFlag("14d", "")
	after := time.Now().Add(-14 * 24 * time.Hour)
	require.NoError(t, err)

	parsed, err := time.Parse(time.RFC3339, got)
	require.NoError(t, err)
	assert.False(t, parsed.Before(before.Add(-time.Second)),
		"resolved active_since %v earlier than expected window start %v",
		parsed, before)
	assert.False(t, parsed.After(after.Add(time.Second)),
		"resolved active_since %v later than expected window end %v",
		parsed, after)
}

func TestResolveSinceFlag_PassesThroughActiveSinceWhenSinceUnset(t *testing.T) {
	t.Parallel()
	got, err := resolveSinceFlag("", "2024-01-01T00:00:00Z")
	require.NoError(t, err)
	assert.Equal(t, "2024-01-01T00:00:00Z", got)
}

func TestResolveSinceFlag_RejectsBothSet(t *testing.T) {
	_, err := resolveSinceFlag("14d", "2024-01-01T00:00:00Z")
	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"--since and --active-since are mutually exclusive")
}

func TestSessionListReportsCombinedDefaultExclusions(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "parent", Project: "proj", Mut: func(s *db.Session) { s.UserMessageCount = 1 }},
		clitest.SessionSeed{ID: "child", Project: "proj", Mut: func(s *db.Session) {
			s.ParentSessionID = new("parent")
			s.RelationshipType = "subagent"
			s.UserMessageCount = 1
			s.FirstMessage = new("You are a code reviewer. Review this change.")
		}},
	)
	root := newRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"session", "list", "--json", "--include-children"})
	require.NoError(t, root.Execute())
	assert.Equal(t, "Excluded 2 sessions by default: 1 one-shot, 1 child. Use --include-one-shot --include-automated to include them.\n", stderr.String())
	visible := clitest.DecodeCLIJSON[clitest.CLISessionList](t, stdout.String())
	assert.Empty(t, visible.Sessions)
	out, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json", "--include-one-shot", "--include-automated", "--include-children")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"parent", "child"}, sessionListIDs(t, out))
}

func TestSessionListChildMembershipWithContinuations(t *testing.T) {
	for _, tc := range []struct {
		relationship string
		date         bool
	}{
		{"continuation", false},
		{"subagent", true},
	} {
		t.Run(fmt.Sprintf("%s/date=%v", tc.relationship, tc.date), func(t *testing.T) {
			dataDir := clitest.NewAgentDataDir(t)
			daemontest.SeedSessionsWithOpts(t, dataDir,
				clitest.SessionSeed{ID: "parent", Project: "selected", Mut: func(s *db.Session) {
					s.StartedAt = new("2024-06-15T10:00:00Z")
					s.EndedAt = s.StartedAt
				}},
				clitest.SessionSeed{ID: "other-parent", Project: "other", Mut: func(s *db.Session) {
					s.StartedAt = new("2020-01-01T10:00:00Z")
					s.EndedAt = s.StartedAt
				}},
				clitest.SessionSeed{ID: "child", Project: "selected", Mut: func(s *db.Session) {
					s.ParentSessionID = new("parent")
					s.RelationshipType = tc.relationship
					s.StartedAt = new("2024-06-15T10:00:00Z")
					s.EndedAt = s.StartedAt
					if tc.relationship == "continuation" {
						s.Project = "other"
					}
				}},
			)
			if tc.relationship != "continuation" {
				daemontest.SeedSessionsWithOpts(t, dataDir, clitest.SessionSeed{ID: "continuation", Project: "selected", Mut: func(s *db.Session) {
					s.ParentSessionID = new("other-parent")
					s.RelationshipType = "continuation"
					s.StartedAt = new("2024-06-15T10:00:00Z")
					s.EndedAt = s.StartedAt
				}})
			}
			args := []string{"session", "list", "--json", "--project", "selected", "--include-one-shot", "--include-automated"}
			if tc.date {
				args = []string{"session", "list", "--json", "--date-from", "2024-01-01", "--include-one-shot", "--include-automated"}
			}
			out, err := clitest.ExecuteCommand(newRootCommand(), append(args, "--include-children")...)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"parent", "child"}, sessionListIDs(t, out))
		})
	}
}

func TestSessionListDefaultExclusionNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter service.ListFilter
		counts listingdb.SessionExclusionCounts
		want   string
	}{
		{"child lower bound", service.ListFilter{ExclusionCounts: new(true), IncludeOneShot: true, IncludeAutomated: true}, listingdb.SessionExclusionCounts{Children: 2, ChildrenLowerBound: true}, "Excluded at least 2 child sessions by default. Use --include-children to include them."},
		{"one-shot and child guidance", service.ListFilter{ExclusionCounts: new(true)}, listingdb.SessionExclusionCounts{OneShot: 1, Children: 1}, "Excluded 2 sessions by default: 1 one-shot, 1 child. For one-shot sessions, use --include-one-shot. For child sessions, use --include-one-shot --include-automated --include-children."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sessionListDefaultExclusionNotice(tc.filter, &tc.counts))
		})
	}
}

func TestSessionListOneShotContinuationWithProjectFilter(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "parent", Project: "selected"},
		clitest.SessionSeed{ID: "other-parent", Project: "other"},
		clitest.SessionSeed{ID: "continuation", Project: "selected", Mut: func(s *db.Session) {
			s.ParentSessionID = new("other-parent")
			s.RelationshipType = "continuation"
			s.UserMessageCount = 1
		}},
		clitest.SessionSeed{ID: "child", Project: "selected", Mut: func(s *db.Session) {
			s.ParentSessionID = new("parent")
			s.RelationshipType = "subagent"
		}},
	)
	args := []string{"session", "list", "--json", "--project", "selected"}
	root := newRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	require.NoError(t, root.Execute())
	assert.Equal(t, []string{"parent"}, sessionListIDs(t, stdout.String()))
	stdout.Reset()
	root = newRootCommand()
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append(args, "--include-one-shot"))
	require.NoError(t, root.Execute())
	assert.ElementsMatch(t, []string{"parent", "continuation"}, sessionListIDs(t, stdout.String()))
	tree, err := clitest.ExecuteCommand(newRootCommand(), append(args, "--include-one-shot", "--include-automated", "--include-children")...)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"parent", "child"}, sessionListIDs(t, tree))
}

func TestSessionListCountsWithEmptyAnnotations(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "visible", Project: "proj"},
		clitest.SessionSeed{ID: "one-shot", Project: "proj", Mut: func(s *db.Session) { s.UserMessageCount = 1 }},
		clitest.SessionSeed{ID: "child", Project: "proj", Mut: func(s *db.Session) { s.ParentSessionID = new("visible"); s.RelationshipType = "subagent" }},
	)
	for _, flag := range []string{"--label", "--pr"} {
		value := " "
		t.Run(fmt.Sprintf("%s/%q", flag, value), func(t *testing.T) {
			root := newRootCommand()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs([]string{"session", "list", "--json", flag, value})
			require.NoError(t, root.Execute())
			assert.Equal(t, []string{"visible"}, sessionListIDs(t, stdout.String()))
			want := "Excluded 1 session by default: 1 one-shot. Use --include-one-shot to include them.\n"
			assert.Equal(t, want, stderr.String())
		})
	}
}

func TestSessionListModelFilterAndModelsColumn(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	clitest.SeedSessionArchiveRows(t, dataDir,
		clitest.SessionSeed{ID: "sol-session", Project: "proj"},
		clitest.SessionSeed{ID: "other-session", Project: "proj"},
	)
	d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	for id, model := range map[string]string{"sol-session": "gpt-6.1-sol", "other-session": "claude-opus-5-5"} {
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "q", ContentLength: 1},
			{SessionID: id, Ordinal: 1, Role: "assistant", Content: "a", ContentLength: 1, Model: model},
		}))
	}
	require.NoError(t, d.Close())
	daemontest.RegisterSQLiteDaemonRuntime(t, dataDir)

	cmd := newRootCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"session", "list", "--format", "json", "--model", "gpt-6.1-sol"})
	require.NoError(t, cmd.Execute())
	list := clitest.DecodeCLIJSON[clitest.CLISessionList](t, stdout.String())
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "sol-session", list.Sessions[0]["id"])
	assert.Equal(t, []any{"gpt-6.1-sol"}, list.Sessions[0]["models"])

	out, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--model", "gpt-6.1-sol")
	require.NoError(t, err)
	assert.Contains(t, out, "MODELS")
	assert.Contains(t, out, "gpt-6.1-sol")
}
