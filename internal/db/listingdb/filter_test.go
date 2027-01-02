package listingdb

import (
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionFilterIncludesEmptyForProjectMapping(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "empty", "mapping", func(s *db.Session) { s.MessageCount = 0 })
	coretest.InsertSession(t, d.DB, "populated", "mapping", func(s *db.Session) { s.MessageCount = 2 })
	for _, includeEmpty := range []bool{false, true} {
		page, err := d.ListSessions(t.Context(), db.SessionFilter{
			ProjectLabels: []string{"mapping"}, IncludeEmpty: includeEmpty,
		})
		require.NoError(t, err)
		ids := make([]string, len(page.Sessions))
		for i, session := range page.Sessions {
			ids[i] = session.ID
		}
		want := []string{"populated"}
		if includeEmpty {
			want = append(want, "empty")
		}
		assert.ElementsMatch(t, want, ids)
		assert.Equal(t, len(want), page.Total)
	}
}

func TestSessionFilterDateFields(t *testing.T) {
	d := testDB(t)
	sessionSet(t, d)

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name: "ExactDate",
			filter: db.SessionFilter{
				Date: "2024-06-01",
			},
			want: []string{"s1"},
		},
		{
			name: "DateRange",
			filter: db.SessionFilter{
				DateFrom: "2024-06-01",
				DateTo:   "2024-06-02",
			},
			want: []string{"s1", "s2"},
		},
		{
			name: "DateFrom",
			filter: db.SessionFilter{
				DateFrom: "2024-06-02",
			},
			want: []string{"s2", "s3"},
		},
		{
			name: "DateTo",
			filter: db.SessionFilter{
				DateTo: "2024-06-01",
			},
			want: []string{"s1"},
		},
		{
			name: "MinMessages",
			filter: db.SessionFilter{
				MinMessages: 10,
			},
			want: []string{"s2", "s3"},
		},
		{
			name: "MaxMessages",
			filter: db.SessionFilter{
				MaxMessages: 10,
			},
			want: []string{"s1"},
		},
		{
			name: "CombinedDateAndMessages",
			filter: db.SessionFilter{
				DateFrom:    "2024-06-02",
				MinMessages: 20,
			},
			want: []string{"s3"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}
}

func TestSessionFilterActiveSince(t *testing.T) {
	d := testDB(t)

	// Session that started and ended long ago.
	coretest.InsertSession(t, d.DB, "old", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-01-01T10:00:00Z")
		s.EndedAt = new("2024-01-01T11:00:00Z")
		s.MessageCount = 5
	})

	// Session that started long ago but ended recently.
	coretest.InsertSession(t, d.DB, "recent-end", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-01-01T10:00:00Z")
		s.EndedAt = new("2024-06-03T10:00:00Z")
		s.MessageCount = 5
	})

	// Session that started recently, no ended_at.
	coretest.InsertSession(t, d.DB, "recent-start", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-03T08:00:00Z")
		s.MessageCount = 5
	})

	// Session with no started_at or ended_at, only created_at
	// (created_at defaults to now in schema, but here we set
	// started_at to nil; the fallback is created_at).
	coretest.InsertSession(t, d.DB, "no-times", "proj", func(s *db.Session) {
		s.CreatedAt = "2024-06-04T00:00:00Z"
		s.MessageCount = 5
	})

	// no-times has created_at = 2024-06-04, so it
	// matches any past cutoff.
	tests := []struct {
		name        string
		activeSince string
		want        []string
	}{
		{
			name:        "ExcludesOldEndedAt",
			activeSince: "2024-06-03T00:00:00Z",
			want:        []string{"recent-end", "recent-start", "no-times"}, // old excluded
		},
		{
			name:        "NarrowCutoffOnlyCreatedAtAfterCutoff",
			activeSince: "2024-06-03T12:00:00Z",
			want:        []string{"no-times"}, // only no-times (created_at=2024-06-04) survives
		},
		{
			name:        "IncludesAll",
			activeSince: "2024-01-01T00:00:00Z",
			want:        []string{"old", "recent-end", "recent-start", "no-times"},
		},
		{
			name:        "EmptyMeansNoFilter",
			activeSince: "",
			want:        []string{"old", "recent-end", "recent-start", "no-times"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				ActiveSince: tt.activeSince,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestSessionFilterFlatActiveChildren(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, row := range []struct{ id, parent, ended string }{
		{"active-parent", "", "2024-06-15T00:00:00Z"},
		{"stale-child", "active-parent", "2024-01-01T00:00:00Z"},
		{"stale-parent", "", "2024-01-01T00:00:00Z"},
		{"active-child", "stale-parent", "2024-06-15T00:00:00Z"},
		{"orphan", "missing", "2024-06-15T00:00:00Z"},
	} {
		coretest.InsertSession(t, d.DB, row.id, "project", func(s *db.Session) {
			s.EndedAt = &row.ended
			if row.parent != "" {
				s.ParentSessionID = &row.parent
				s.RelationshipType = "subagent"
			}
		})
	}
	requireSessions(t, d, db.SessionFilter{ActiveSince: "2024-06-01T00:00:00Z", IncludeChildren: true, Flat: true}, []string{"active-parent", "active-child", "orphan"})
}

func TestSessionFilterMinUserMessages(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "one-shot", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "short", "proj", func(s *db.Session) {
		s.MessageCount = 6
		s.UserMessageCount = 3
	})
	coretest.InsertSession(t, d.DB, "long", "proj", func(s *db.Session) {
		s.MessageCount = 20
		s.UserMessageCount = 10
	})

	tests := []struct {
		name            string
		minUserMessages int
		want            []string
	}{
		{"NoFilter", 0, []string{"one-shot", "short", "long"}},
		{"Min1", 1, []string{"one-shot", "short", "long"}},
		{"Min2", 2, []string{"short", "long"}},
		{"Min5", 5, []string{"long"}},
		{"Min10", 10, []string{"long"}},
		{"Min11", 11, []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				MinUserMessages: tt.minUserMessages,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestSessionFilterExcludeProject(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "known", "my_project", func(s *db.Session) {
		s.MessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "unknown1", "unknown", func(s *db.Session) {
		s.MessageCount = 3
	})
	coretest.InsertSession(t, d.DB, "unknown2", "unknown", func(s *db.Session) {
		s.MessageCount = 7
	})

	tests := []struct {
		name           string
		excludeProject string
		want           []string
	}{
		{"NoFilter", "", []string{"known", "unknown1", "unknown2"}},
		{"ExcludeUnknown", "unknown", []string{"known"}},
		{"ExcludeMyProject", "my_project", []string{"unknown1", "unknown2"}},
		{"ExcludeNonexistent", "nope", []string{"known", "unknown1", "unknown2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				ExcludeProject: tt.excludeProject,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestSessionFilterMachineMultiSelect(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "laptop", "proj", func(s *db.Session) {
		s.Machine = "laptop"
		s.MessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "desktop", "proj", func(s *db.Session) {
		s.Machine = "desktop"
		s.MessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "server", "proj", func(s *db.Session) {
		s.Machine = "server"
		s.MessageCount = 5
	})

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name:   "SingleMachine",
			filter: db.SessionFilter{Machine: "laptop"},
			want:   []string{"laptop"},
		},
		{
			name:   "MultipleMachines",
			filter: db.SessionFilter{Machine: "laptop,server"},
			want:   []string{"laptop", "server"},
		},
		{
			name:   "UnknownMachineIgnored",
			filter: db.SessionFilter{Machine: "desktop,unknown"},
			want:   []string{"desktop"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}
}

func TestSessionFilterStartFolders(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, row := range []struct{ id, folder, machine string }{
		{"match", "/home/a", "local"},
		{"second", "/home/b", "local"},
		{"foreign", "/home/a", "remote"},
		{"outside", "/other", "local"},
	} {
		coretest.InsertSession(t, d.DB, row.id, "project", func(s *db.Session) {
			s.StartCwd, s.Machine = row.folder, row.machine
		})
	}
	requireSessions(t, d, db.SessionFilter{StartFolders: []string{"/home/a", "/home/b"}, StartFolderMachines: []string{"local"}}, []string{"match", "second"})
	requireSessions(t, d, db.SessionFilter{StartFolders: []string{"/home/a"}}, nil)
}

func TestListSessionsExcludesRelationshipTypes(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Regular session (no relationship_type).
	coretest.InsertSession(t, d.DB, "normal", "proj", func(s *db.Session) {
		s.MessageCount = 5
	})

	// Subagent session -- should be excluded.
	coretest.InsertSession(t, d.DB, "sub", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.RelationshipType = "subagent"
	})

	// Fork session -- should be excluded.
	coretest.InsertSession(t, d.DB, "fork1", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.ParentSessionID = new("normal")
		s.RelationshipType = "fork"
	})

	coretest.InsertSession(t, d.DB, "continuation", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.ParentSessionID = new("normal")
		s.RelationshipType = "continuation"
	})

	f := db.SessionFilter{}
	requireSessions(t, d, f, []string{"normal", "continuation"})
}

func TestIncludeChildrenBypassesFilters(t *testing.T) {
	d := testDB(t)

	// Parent session: claude agent, dated 2024-06-01, 10 messages.
	coretest.InsertSession(t, d.DB, "parent", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T11:00:00Z")
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	// Subagent child: different agent, different date, 1 message.
	coretest.InsertSession(t, d.DB, "child-sub", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.StartedAt = new("2024-07-15T10:00:00Z")
		s.EndedAt = new("2024-07-15T11:00:00Z")
		s.MessageCount = 1
		s.UserMessageCount = 1
		s.ParentSessionID = new("parent")
		s.RelationshipType = "subagent"
	})

	// Fork child: same agent but fewer messages than filter.
	coretest.InsertSession(t, d.DB, "child-fork", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2024-06-02T10:00:00Z")
		s.EndedAt = new("2024-06-02T11:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("parent")
		s.RelationshipType = "fork"
	})

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name: "AgentFilterBypassesChildren",
			filter: db.SessionFilter{
				IncludeChildren: true,
				Agent:           "claude",
			},
			want: []string{"parent", "child-sub", "child-fork"},
		},
		{
			name: "DateFilterBypassesChildren",
			filter: db.SessionFilter{
				IncludeChildren: true,
				Date:            "2024-06-01",
			},
			want: []string{"parent", "child-sub", "child-fork"},
		},
		{
			name: "MinMessagesFilterBypassesChildren",
			filter: db.SessionFilter{
				IncludeChildren: true,
				MinMessages:     5,
			},
			want: []string{"parent", "child-sub", "child-fork"},
		},
		{
			name: "WithoutIncludeChildrenFiltersNormally",
			filter: db.SessionFilter{
				Agent: "claude",
			},
			// children excluded by default (subagent/fork filtered)
			want: []string{"parent"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}
}

func TestIncludeChildrenScopesToMatchingParent(t *testing.T) {
	d := testDB(t)

	// Parent A: claude agent — matches agent filter.
	coretest.InsertSession(t, d.DB, "parentA", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	// Child of parent A — should be included (parent matches).
	coretest.InsertSession(t, d.DB, "childA", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("parentA")
		s.RelationshipType = "subagent"
	})

	// Parent B: codex agent — does NOT match agent filter.
	coretest.InsertSession(t, d.DB, "parentB", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	// Child of parent B.
	coretest.InsertSession(t, d.DB, "childB", "proj", func(s *db.Session) {
		s.Agent = "gemini"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("parentB")
		s.RelationshipType = "subagent"
	})

	// Parent C: gemini agent.
	coretest.InsertSession(t, d.DB, "parentC", "proj", func(s *db.Session) {
		s.Agent = "gemini"
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	// Child of parent C — gemini child of gemini parent.
	// When filtering agent=claude, neither parent nor child
	// match, so both should be excluded.
	coretest.InsertSession(t, d.DB, "childC", "proj", func(s *db.Session) {
		s.Agent = "gemini"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("parentC")
		s.RelationshipType = "subagent"
	})

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name: "ChildOfMatchingParentIncluded",
			filter: db.SessionFilter{
				IncludeChildren: true,
				Agent:           "claude",
			},
			want: []string{"parentA", "childA"},
		},
		{
			// Subagent/fork rows can only be included via their
			// parent, never as direct matches. childA (codex
			// subagent of claude parentA) is excluded because
			// its parent doesn't match Agent=codex. childB is
			// included because its parent parentB matches.
			name: "SubagentOnlyViaMatchingParent",
			filter: db.SessionFilter{
				IncludeChildren: true,
				Agent:           "codex",
			},
			want: []string{"parentB", "childB"},
		},
		{
			// Neither parentC (gemini) nor childC (gemini)
			// match agent=claude, and neither parent matches
			// either, so both are excluded.
			name: "UnrelatedChildExcluded",
			filter: db.SessionFilter{
				IncludeChildren: true,
				Agent:           "claude",
			},
			want: []string{"parentA", "childA"},
		},
		{
			name: "NoFilterReturnsAll",
			filter: db.SessionFilter{
				IncludeChildren: true,
			},
			want: []string{
				"parentA", "childA", "parentB", "childB",
				"parentC", "childC",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}
}

// TestIncludeChildrenExcludesOrphanSubagents reproduces the
// sidebar bug where subagents whose parent was rotated off disk
// by Claude Code (or whose parent is excluded by is_automated)
// surfaced as fake root groups. With IncludeChildren=true and
// ExcludeAutomated active, a subagent row must ONLY appear when
// its parent is loaded and also passes the filter — never on
// its own.
func TestIncludeChildrenExcludesOrphanSubagents(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Legitimate case: non-automated root with a subagent child.
	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "root-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})

	// Orphan case 1: subagent whose parent doesn't exist in
	// the sessions table (parent JSONL was deleted from disk).
	coretest.InsertSession(t, d.DB, "orphan-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-parent-id")
		s.RelationshipType = "subagent"
	})

	// Orphan case 2: subagent whose parent IS loaded but is
	// automated, so it fails the ExcludeAutomated filter.
	fm := "You are a code reviewer. Review the code."
	coretest.InsertSession(t, d.DB, "auto-root", "proj", func(s *db.Session) {
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "auto-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("auto-root")
		s.RelationshipType = "subagent"
	})

	// Orphan case 3: fork whose parent is missing.
	coretest.InsertSession(t, d.DB, "orphan-fork", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("also-missing")
		s.RelationshipType = "fork"
	})

	f := db.SessionFilter{
		IncludeChildren:  true,
		ExcludeAutomated: true,
	}
	// Expected: root + its subagent survive; all three orphans
	// are excluded. auto-root is filtered out by ExcludeAutomated,
	// which also drops auto-sub (its parent is no longer loaded).
	requireSessions(t, d, f, []string{"root", "root-sub"})
}

// TestIncludeOrphansPromotesToRoot verifies that canonical orphan rows
// surface as synthetic roots when IncludeOrphans is enabled, and remain
// hidden when IncludeOrphans is false.
func TestIncludeOrphansPromotesToRoot(t *testing.T) {
	d := testDB(t)

	// Control: legitimate root with a subagent child.
	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "root-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})

	// Orphan subagent: parent doesn't exist in DB.
	coretest.InsertSession(t, d.DB, "orphan-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-parent")
		s.RelationshipType = "subagent"
	})

	// Orphan fork: parent doesn't exist in DB.
	coretest.InsertSession(t, d.DB, "orphan-fork", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("also-missing")
		s.RelationshipType = "fork"
	})

	coretest.InsertSession(t, d.DB, "orphan-grandchild", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("orphan-sub")
		s.RelationshipType = "fork"
	})

	coretest.InsertSession(t, d.DB, "continuation-orphan", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-continuation-parent")
		s.RelationshipType = "continuation"
	})

	tests := []struct {
		name           string
		includeOrphans bool
		want           []string
	}{
		{
			name:           "WithIncludeOrphans",
			includeOrphans: true,
			want: []string{
				"root", "root-sub", "orphan-sub", "orphan-fork", "orphan-grandchild", "continuation-orphan",
			},
		},
		{
			name:           "WithoutIncludeOrphans",
			includeOrphans: false,
			want:           []string{"root", "root-sub"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				IncludeChildren: true,
				IncludeOrphans:  tt.includeOrphans,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

// TestIncludeOrphansWithExcludeAutomated verifies that when both
// IncludeOrphans and ExcludeAutomated are set, automated orphans
// are still excluded while non-automated orphans are promoted to roots.
func TestIncludeOrphansWithExcludeAutomated(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Non-automated root.
	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	// Non-automated orphan subagent — should be included.
	coretest.InsertSession(t, d.DB, "orphan-sub", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-parent")
		s.RelationshipType = "subagent"
	})

	// Automated orphan fork — should be excluded.
	fm := "You are a code reviewer. Review the code."
	coretest.InsertSession(t, d.DB, "orphan-auto-fork", "proj", func(s *db.Session) {
		s.FirstMessage = &fm
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("also-missing")
		s.RelationshipType = "fork"
	})

	f := db.SessionFilter{
		IncludeChildren:  true,
		IncludeOrphans:   true,
		ExcludeAutomated: true,
	}
	// Expected: root + non-automated orphan-sub, automated orphan-auto-fork excluded.
	requireSessions(t, d, f, []string{"root", "orphan-sub"})
}

// TestIncludeChildrenKeepsNestedDescendants guards against a
// regression where a fork spawned inside a subagent thread
// (root → subagent → fork) was dropped. The direct-match side
// excludes fork rows, and a naive subquery that also excluded
// subagent rows would reject the fork's immediate parent. The
// parent-side subquery must therefore drop the relationship
// guard so depth-2+ descendants stay visible.
func TestIncludeChildrenKeepsNestedDescendants(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Root: non-automated, multi-turn, claude.
	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	// Subagent child of root.
	coretest.InsertSession(t, d.DB, "sub", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 4
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	// Fork spawned inside the subagent thread (depth-2).
	coretest.InsertSession(t, d.DB, "nested-fork", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 3
		s.UserMessageCount = 1
		s.ParentSessionID = new("sub")
		s.RelationshipType = "fork"
	})

	f := db.SessionFilter{
		IncludeChildren:  true,
		ExcludeAutomated: true,
	}
	requireSessions(t, d, f, []string{
		"root", "sub", "nested-fork",
	})
}

// TestIncludeChildrenExcludesFilteredNestedRoots guards against
// the case where a user filter fails at every level of a chain.
// Shape: root(agent=claude) → sub(agent=codex, subagent) →
// nested-fork(agent=codex, fork). Under Agent=codex, root fails
// the filter, sub fails the relationship guard, and nested-fork
// fails the relationship guard. A one-level parent subquery
// would see sub passing the agent filter and include nested-fork
// — which then arrives at the frontend without its parent chain
// and renders as a fake root group. The recursive CTE refuses
// the whole subtree because nothing qualifies as a tree root.
func TestIncludeChildrenExcludesFilteredNestedRoots(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "sub", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 4
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "nested-fork", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 3
		s.UserMessageCount = 1
		s.ParentSessionID = new("sub")
		s.RelationshipType = "fork"
	})

	f := db.SessionFilter{
		IncludeChildren: true,
		Agent:           "codex",
	}
	// No codex session has relationship_type = '' (root), so
	// the CTE has no seed and returns no rows.
	requireSessions(t, d, f, []string{})
}

// TestIncludeChildrenNoFiltersExcludesOrphanChildren verifies
// that the relationship guard applies even when no user
// filters are active. The prior early-return on !hasFilters
// left orphan subagent/fork rows unguarded; toggling
// "include automated" with nothing else selected could
// resurrect them as fake roots.
func TestIncludeChildrenNoFiltersExcludesOrphanChildren(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	coretest.InsertSession(t, d.DB, "child", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "orphan", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("nowhere")
		s.RelationshipType = "subagent"
	})

	f := db.SessionFilter{IncludeChildren: true}
	// No user filters, but the guard still applies: orphan is
	// excluded, legitimate root+child survive.
	requireSessions(t, d, f, []string{"root", "child"})
}

func TestIncludeChildrenExcludeOneShotAgent(t *testing.T) {
	d := testDB(t)

	// Multi-message claude root.
	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	// One-shot subagent (codex) — should be included via parent
	// despite ExcludeOneShot and different agent.
	coretest.InsertSession(t, d.DB, "sub-codex", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	// One-shot fork (claude) — should be included via parent.
	coretest.InsertSession(t, d.DB, "fork-1msg", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "fork"
	})
	// One-shot standalone (not a child) — should be excluded.
	coretest.InsertSession(t, d.DB, "standalone", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 2
		s.UserMessageCount = 1
	})

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name: "DefaultSidebar_OneShotChildrenKept",
			filter: db.SessionFilter{
				IncludeChildren: true,
				ExcludeOneShot:  true,
			},
			want: []string{"root", "sub-codex", "fork-1msg"},
		},
		{
			name: "AgentFilter_OneShotChildrenKept",
			filter: db.SessionFilter{
				IncludeChildren: true,
				ExcludeOneShot:  true,
				Agent:           "claude",
			},
			want: []string{
				"root", "sub-codex", "fork-1msg",
			},
		},
		{
			name: "WithoutIncludeChildren_OneShotExcluded",
			filter: db.SessionFilter{
				ExcludeOneShot: true,
			},
			want: []string{"root"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}
}

func TestSessionDateFilterIncludesOverlappingSessions(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "before", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-16T02:00:00Z")
		s.EndedAt = new("2024-06-16T03:59:59Z")
		s.MessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "spanning", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-16T03:00:00Z")
		s.EndedAt = new("2024-06-16T10:00:00Z")
		s.MessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "open", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-16T02:00:00Z")
		s.MessageCount = 2
	})
	coretest.SeedMessage(t, d.DB, "open", 1, "user", "2024-06-17T03:59:59Z", "")
	coretest.InsertSession(t, d.DB, "after", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-17T04:00:00Z")
		s.EndedAt = new("2024-06-17T05:00:00Z")
		s.MessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "child", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-17T08:00:00Z")
		s.EndedAt = new("2024-06-17T09:00:00Z")
		s.MessageCount = 1
		s.ParentSessionID = new("spanning")
		s.RelationshipType = "subagent"
	})

	tests := []struct {
		name   string
		filter db.SessionFilter
		want   []string
	}{
		{
			name: "ExactDate",
			filter: db.SessionFilter{
				Date: "2024-06-16", Timezone: "America/New_York",
			},
			want: []string{"spanning", "open"},
		},
		{
			name: "DateRange",
			filter: db.SessionFilter{
				DateFrom: "2024-06-16", DateTo: "2024-06-16",
				Timezone: "America/New_York",
			},
			want: []string{"spanning", "open"},
		},
		{
			name: "DateFrom",
			filter: db.SessionFilter{
				DateFrom: "2024-06-16", Timezone: "America/New_York",
			},
			want: []string{"spanning", "open", "after"},
		},
		{
			name: "DateTo",
			filter: db.SessionFilter{
				DateTo: "2024-06-15", Timezone: "America/New_York",
			},
			want: []string{"before", "spanning", "open"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireSessions(t, d, tt.filter, tt.want)
		})
	}

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Date: "2024-06-16", Timezone: "America/New_York",
	})
	require.NoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{
		"spanning", "open", "child",
	})
}

func TestSessionFilterExcludeOneShot(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "zero", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 0
	})
	coretest.InsertSession(t, d.DB, "one", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "two", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "ten", "proj", func(s *db.Session) {
		s.MessageCount = 20
		s.UserMessageCount = 10
	})

	tests := []struct {
		name           string
		excludeOneShot bool
		want           []string
	}{
		{
			"IncludeAll",
			false,
			[]string{"zero", "one", "two", "ten"},
		},
		{
			"ExcludeOneShot",
			true,
			[]string{"two", "ten"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				ExcludeOneShot: tt.excludeOneShot,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestSessionFilterExcludeAutomated(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "normal", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code changes shown below.\n\n## Changes"
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "fix", "proj", func(s *db.Session) {
		fm := "# Fix Request\nAn analysis was performed"
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "multi", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	tests := []struct {
		name             string
		excludeAutomated bool
		want             []string
	}{
		{
			"IncludeAll",
			false,
			[]string{"normal", "review", "fix", "multi"},
		},
		{
			"ExcludeAutomated",
			true,
			[]string{"normal", "multi"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				ExcludeAutomated: tt.excludeAutomated,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestExcludeOneShotWithIncludeAutomated(t *testing.T) {
	d := testDB(t)

	// Normal multi-turn session.
	coretest.InsertSession(t, d.DB, "multi", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	// Normal single-turn session.
	coretest.InsertSession(t, d.DB, "oneshot", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	// Automated single-turn session.
	coretest.InsertSession(t, d.DB, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	tests := []struct {
		name             string
		excludeOneShot   bool
		excludeAutomated bool
		want             []string
	}{
		{
			"BothOff",
			false, false,
			[]string{"multi", "oneshot", "review"},
		},
		{
			"ExcludeOneShotOnly",
			true, false,
			// Automated sessions survive one-shot exclusion.
			[]string{"multi", "review"},
		},
		{
			"ExcludeBoth",
			true, true,
			[]string{"multi"},
		},
		{
			"ExcludeAutomatedOnly",
			false, true,
			[]string{"multi", "oneshot"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := db.SessionFilter{
				ExcludeOneShot:   tt.excludeOneShot,
				ExcludeAutomated: tt.excludeAutomated,
			}
			requireSessions(t, d, f, tt.want)
		})
	}
}

func TestSidebarSessionIndexExcludeAutomated(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "normal", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		ExcludeAutomated: true,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"normal"})
	require.Equal(t, 1, index.Total, "total")
}

func TestSidebarSessionIndexIncludeAutomated(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "normal", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		ExcludeAutomated: false,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"normal", "review"})
	require.Equal(t, 2, index.Total, "total")
}

func TestSessionReadProgressRevisionUsesTranscriptContent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "revision", "proj")

	session, err := d.GetSession(t.Context(), "revision")
	require.NoError(t, err)
	require.NotNil(t, session)
	assertJSONTranscriptRevision(t, session, "0")

	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{
		SessionID: "revision", Ordinal: 0, Role: "user",
		Content: "content", ContentLength: len("content"),
	}}))
	updated, err := d.GetSession(t.Context(), "revision")
	require.NoError(t, err)
	require.NotNil(t, updated)
	assertJSONTranscriptRevision(t, updated, "1")

	name := "metadata-only rename"
	require.NoError(t, d.RenameSession(t.Context(), "revision", &name))
	renamed, err := d.GetSession(t.Context(), "revision")
	require.NoError(t, err)
	require.NotNil(t, renamed)
	assertJSONTranscriptRevision(t, renamed, "1")

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, index.Sessions, 1)
	assertJSONTranscriptRevision(t, index.Sessions[0], "1")
}

func assertJSONTranscriptRevision(t *testing.T, value any, want string) {
	t.Helper()

	raw, err := json.Marshal(value)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	assert.Equal(t, want, fields["transcript_revision"])
	assert.NotContains(t, fields, "file_hash")
	assert.NotContains(t, fields, "local_modified_at")
}

func TestSidebarSessionIndexExcludeOneShotWithAutomatedIncluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "multi", "proj", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "oneshot", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "review", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		ExcludeOneShot:   true,
		ExcludeAutomated: false,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"multi", "review"})
}

func TestSidebarSessionIndexIncludesChildrenForMatchingRoot(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "sub", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "fork", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("sub")
		s.RelationshipType = "fork"
	})
	coretest.InsertSession(t, d.DB, "other", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Agent: "claude",
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "sub", "fork"})
}

func TestSidebarSessionIndexTotalCountsCanonicalRoots(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "root", "alpha", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "sub", "child-source", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "fork", "child-source", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("sub")
		s.RelationshipType = "fork"
	})
	coretest.InsertSession(t, d.DB, "orphan", "alpha", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-parent")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "unrelated", "beta", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 2
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Project: "alpha",
	})
	require.NoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{
		"root", "sub", "fork", "orphan",
	})
	assert.Equal(t, 2, index.Total,
		"only the matching root and promoted orphan are canonical roots")
}

func TestSidebarSessionIndexPagedExcludesAutomatedDescendants(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	rootID := "root"
	coretest.InsertSession(t, d.DB, rootID, "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-03T00:00:00Z")
		s.MessageCount = 10
		s.UserMessageCount = 5
	})
	coretest.InsertSession(t, d.DB, "human-child", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-02T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = &rootID
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "automated-child", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.EndedAt = new("2024-01-01T00:00:00Z")
		s.MessageCount = 3
		s.UserMessageCount = 1
		s.ParentSessionID = &rootID
		s.RelationshipType = "subagent"
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		ExcludeAutomated: true,
		Limit:            1,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "human-child"})

	index, err = d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		ExcludeAutomated: false,
		Limit:            1,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "human-child", "automated-child"})
}

func TestSidebarSessionIndexPagedPromotesNestedOrphans(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-20T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "orphan-sub", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-19T00:00:00Z")
		s.MessageCount = 3
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-parent")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, d.DB, "orphan-fork", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-18T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("orphan-sub")
		s.RelationshipType = "fork"
	})
	coretest.InsertSession(t, d.DB, "continuation-orphan", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-17T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("missing-continuation-parent")
		s.RelationshipType = "continuation"
	})

	index, err := d.GetSidebarSessionIndex(ctx, db.SessionFilter{Limit: 2})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	require.Equal(t, 3, index.Total, "total paged root groups")
	require.NotEmpty(t, index.NextCursor, "paged sidebar should expose a next cursor when more root groups remain")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "orphan-sub", "orphan-fork"})
}

func TestSidebarSessionIndexPagedKeepsContinuationUnderLiveParent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-20T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "continuation-child", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-19T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = new("root")
		s.RelationshipType = "continuation"
	})

	index, err := d.GetSidebarSessionIndex(ctx, db.SessionFilter{Limit: 1})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	require.Equal(t, 1, index.Total, "live continuation should stay nested")
	require.Empty(t, index.NextCursor, "only one root group exists")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "continuation-child"})
}

func TestSidebarIndexDisplayNameResolvesViaCoalesce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Session has an agent-provided name but no user rename.
	coretest.InsertSession(t, d.DB, "s1", "p", func(s *db.Session) {
		name := "Agent Name"
		s.SessionName = &name
	})

	index, err := d.GetSidebarSessionIndex(ctx, db.SessionFilter{})
	coretest.RequireNoError(t, err, "sidebar index")
	require.Len(t, index.Sessions, 1)
	// display_name is resolved via COALESCE(display_name, session_name).
	require.NotNil(t, index.Sessions[0].DisplayName, "display_name must be present via COALESCE")
	assert.Equal(t, "Agent Name", *index.Sessions[0].DisplayName, "COALESCE returns session_name")

	// User renames override session_name.
	coretest.RequireNoError(t, d.RenameSession(ctx, "s1", coretest.Ptr("My Name")), "rename")
	index, err = d.GetSidebarSessionIndex(ctx, db.SessionFilter{})
	coretest.RequireNoError(t, err, "sidebar index after rename")
	require.Len(t, index.Sessions, 1)
	require.NotNil(t, index.Sessions[0].DisplayName, "display_name must be present after rename")
	assert.Equal(t, "My Name", *index.Sessions[0].DisplayName, "display_name wins over session_name")
}

func TestSidebarSessionIndexComputesIsTeammate(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	teammateFirstMessage := "<teammate-message from=\"reviewer\">hi"
	coretest.InsertSession(t, d.DB, "teammate", "proj", func(s *db.Session) {
		s.FirstMessage = &teammateFirstMessage
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "normal", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")

	rows := sidebarIndexByID(index.Sessions)
	require.True(t, rows["teammate"].IsTeammate,
		"teammate IsTeammate = false, want true")
	require.False(t, rows["normal"].IsTeammate,
		"normal IsTeammate = true, want false")
}

func requireSidebarIndexIDs(
	t *testing.T, sessions []SidebarSessionIndexRow, wantIDs []string,
) {
	t.Helper()
	gotIDs := make([]string, len(sessions))
	for i, s := range sessions {
		gotIDs[i] = s.ID
	}
	wantSorted := make([]string, len(wantIDs))
	copy(wantSorted, wantIDs)
	slices.Sort(wantSorted)

	gotSorted := make([]string, len(gotIDs))
	copy(gotSorted, gotIDs)
	slices.Sort(gotSorted)

	diff := cmp.Diff(wantSorted, gotSorted)
	assert.Empty(t, diff, "sidebar index sessions mismatch (-want +got)")
}

func sidebarIndexByID(
	sessions []SidebarSessionIndexRow,
) map[string]SidebarSessionIndexRow {
	rows := make(map[string]SidebarSessionIndexRow, len(sessions))
	for _, s := range sessions {
		rows[s.ID] = s
	}
	return rows
}

func TestListSessionsParentlessChildrenRespectFilters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"worker", "dangling", "deleted", "other"} {
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
			s.RelationshipType = "subagent"
			s.MessageCount, s.UserMessageCount = 2, 1
			if id == "dangling" {
				s.ParentSessionID = new("missing")
			}
			if id == "other" {
				s.Project = "other"
			}
		})
	}
	coretest.InsertSession(t, d.DB, "nested", "proj", func(s *db.Session) {
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("worker")
		s.MessageCount, s.UserMessageCount = 2, 1
	})
	require.NoError(t, d.SoftDeleteSession(t.Context(), "deleted"))
	f := db.SessionFilter{IncludeChildren: true, Project: "proj"}
	requireSessions(t, d, f, []string{"worker", "nested"})
	f.IncludeOrphans = true
	requireSessions(t, d, f, []string{"worker", "nested", "dangling"})
	f.IncludeChildren, f.IncludeOrphans = false, false
	requireSessions(t, d, f, nil)
}

func TestSidebarShowsLaunchedAutomatedRun(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "launcher", "proj", func(s *db.Session) { s.MessageCount = 4; s.UserMessageCount = 2 })
	coretest.InsertSession(t, d.DB, "run", "proj", func(s *db.Session) {
		s.FirstMessage = new("You are a code reviewer. Review the code.")
		s.Entrypoint = "sdk-cli"
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "native", "proj", func(s *db.Session) {
		s.FirstMessage = new("You are a code reviewer. Review the code.")
		s.ParentSessionID = new("launcher")
		s.RelationshipType = "subagent"
		s.Entrypoint = "sdk-cli"
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "spawned", "proj", func(s *db.Session) {
		s.FirstMessage = new("You are a code reviewer. Review the code.")
		s.Entrypoint = "sdk-cli"
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "icodemate", "proj", func(s *db.Session) {
		s.Agent = "icodemate"
		s.FilePath = new("/archive/session.json")
		s.IsAutomated = true
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{
		SessionID: "launcher", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "Agent", Category: "Task", SubagentSessionID: "spawned"},
			{ToolName: "Agent", Category: "Task", SubagentSessionID: "icodemate"},
		},
	}}))
	_, err := d.LinkSubagentSessionsForSessions(t.Context(), []string{"launcher"})
	require.NoError(t, err)
	_, err = d.SetSessionExternalParent(t.Context(), "icodemate", "launcher")
	require.NoError(t, err)
	_, err = d.SetSessionExternalParent(t.Context(), "run", "launcher")
	require.NoError(t, err)
	for _, limit := range []int{0, 1} {
		index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{ExcludeAutomated: true, Limit: limit})
		require.NoError(t, err)
		requireSidebarIndexIDs(t, index.Sessions, []string{"launcher", "run", "icodemate"})
		index, err = d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{ExcludeAutomated: true, AutomatedFilterSet: true, Limit: limit})
		require.NoError(t, err)
		requireSidebarIndexIDs(t, index.Sessions, []string{"launcher"})
	}
}

func TestSessionFilterActiveSinceInstants(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "ongoing", "p", func(s *db.Session) { s.StartedAt = coretest.Ptr("2026-01-01T11:00:00Z") })
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "ongoing", Role: "user", Content: "hello", Timestamp: "2026-01-01T12:30:00Z"})
	coretest.InsertSession(t, d.DB, "ended", "p", func(s *db.Session) { s.EndedAt = coretest.Ptr("2026-01-01T12:15:00Z") })
	for _, since := range []string{"2026-01-01T14:30:00+02:00", "2026-01-01T12:30:00.000Z"} {
		assert.Equal(t, []string{"ongoing"}, listSortedIDs(t, d, db.SessionFilter{ActiveSince: since}))
	}
	const cutoff = "2026-01-01T13:00:00.1234Z"
	coretest.InsertSession(t, d.DB, "equal", "p", func(s *db.Session) { s.EndedAt = coretest.Ptr(cutoff) })
	coretest.InsertSession(t, d.DB, "before", "p", func(s *db.Session) { s.EndedAt = coretest.Ptr("2026-01-01T13:00:00.1231Z") })
	assert.Equal(t, []string{"equal"}, listSortedIDs(t, d, db.SessionFilter{ActiveSince: cutoff}))
}

func TestTreeIncludeEmptySkipsEmptyStarters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "empty", "proj", func(s *db.Session) { s.MessageCount = 0 })
	coretest.InsertSession(t, d.DB, "continued", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.ParentSessionID = new("empty")
		s.RelationshipType = "continuation"
	})
	page, err := d.ListSessions(t.Context(), db.SessionFilter{IncludeChildren: true, IncludeEmpty: true, IncludeOrphans: true})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.Equal(t, "continued", page.Sessions[0].ID)
}

func TestSidebarSessionIndexStarredIncludesStarredDescendantRoot(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "unstarred-newer", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-20T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	rootID := "root"
	coretest.InsertSession(t, d.DB, rootID, "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-01T00:00:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "starred-child", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-01-10T00:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.ParentSessionID = &rootID
		s.RelationshipType = "subagent"
	})
	ok, err := annotationdb.New(d.DB).StarSession(t.Context(), "starred-child")
	require.NoError(t, err, "StarSession")
	require.True(t, ok, "starred-child should exist")

	index, err := d.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Starred: true,
		Limit:   1,
	})
	coretest.RequireNoError(t, err, "GetSidebarSessionIndex")
	require.Empty(t, index.NextCursor)
	require.Equal(t, 1, index.Total, "total starred root groups")
	requireSidebarIndexIDs(t, index.Sessions, []string{"root", "starred-child"})
}
