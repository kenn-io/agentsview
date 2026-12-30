package rebuilddb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/parser"
)

func TestToolPayloadRetentionLegacyOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	now := time.Now().UTC()
	cases := []struct {
		agent, role string
		system      bool
	}{
		{"roocode", "user", true},
		{string(parser.AgentKiloLegacy), "system", true},
		{"gptme", "assistant", false},
	}
	for _, tc := range cases {
		for _, version := range []int{104, 105} {
			id := tc.agent + strconv.Itoa(version)
			coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.Agent = tc.agent })
			require.NoError(t, d.SetSessionDataVersion(ctx, id, version))
			for i, stamp := range []string{coretest.TsZero, now.Format(time.RFC3339), "", coretest.TsZero, coretest.TsZero} {
				m := db.Message{
					SessionID: id, Ordinal: i, Role: tc.role, IsSystem: tc.system, Content: "body",
					DialogueText: new("body"), ContentLength: 4, Timestamp: stamp,
				}
				if i == 3 {
					m.IsSystem, m.Model = false, "model"
				}
				if i == 4 && tc.system {
					m.Role, m.IsCompactBoundary = "system", true
				}
				if i == 0 && !tc.system {
					m.SourceSubtype = parser.SourceSubtypeToolResult
				}
				coretest.InsertMessages(t, d.DB, m)
			}
		}
	}
	d.ToolPayloadRetentionDays = 30
	n, err := d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 4, n) // Two legacy sessions and both marked gptme sessions.
	for _, tc := range cases {
		for _, version := range []int{104, 105} {
			id := tc.agent + strconv.Itoa(version)
			rows, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, rows, 5)
			for i, row := range rows {
				if i == 0 && (version == 104 || !tc.system) {
					assert.Empty(t, row.Content, id)
					assert.Nil(t, row.DialogueText, id)
					assert.Zero(t, row.ContentLength, id)
				} else {
					assert.Equal(t, "body", row.Content, id)
				}
			}
		}
	}
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestToolPayloadRetentionOffloadedImages(t *testing.T) {
	t.Parallel()
	for _, share := range []string{"none", "prompt", "recent", "undated", "expired import"} {
		t.Run(share, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			dir := t.TempDir()
			d.SetAssetsDir(dir)
			d.SetToolResultImages(config.ToolResultImagesOffload)
			now := time.Now().UTC()
			m := coretest.TestImageMessage("old")
			m.Timestamp = coretest.TsZero
			if share == "expired import" {
				d.ToolPayloadRetentionDays = 30
				receipt, write := coretest.SessionPushFixture("old")
				write.Messages = []db.Message{m}
				created, err := d.ApplySessionPush(ctx, receipt, write)
				require.NoError(t, err)
				require.True(t, created)
				rows, err := d.GetAllMessages(ctx, "old")
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Len(t, rows[0].ToolCalls, 1)
				assert.Empty(t, rows[0].ToolCalls[0].ResultContent)
				files, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Empty(t, files)
				return
			}
			coretest.InsertSession(t, d.DB, "old", "project")
			coretest.InsertMessages(t, d.DB, m)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(dir, files[0].Name())
			coretest.InsertSession(t, d.DB, "other", "project")
			switch share {
			case "prompt":
				coretest.InsertMessages(t, d.DB, db.Message{
					SessionID: "other", Role: "user",
					Content: "![image](asset://" + files[0].Name() + ")", Timestamp: coretest.TsZero,
				})
			case "recent", "undated":
				recent := coretest.TestImageMessage("other")
				if share == "recent" {
					recent.Timestamp = now.Format(time.RFC3339)
				}
				coretest.InsertMessages(t, d.DB, recent)
			}
			unrelated := filepath.Join(dir, strings.Repeat("a", 64)+".png")
			require.NoError(t, os.WriteFile(unrelated, []byte("unrelated"), 0o600))
			d.ToolPayloadRetentionDays = 30
			n, err := d.ExpireToolPayloads(ctx, now)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			assert.FileExists(t, unrelated)
			if share == "none" {
				assert.NoFileExists(t, path)
			} else {
				assert.FileExists(t, path)
			}
		})
	}
}

func TestToolPayloadRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project")
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.AddDate(0, 0, -30)
	old := cutoff.Add(-time.Hour).Format(time.RFC3339)
	call := func(i int, stamp string) db.Message {
		event := db.ToolResultEvent{Content: "output", Status: "success", Timestamp: now.Format(time.RFC3339)}
		db.PrepareToolResultEvent(&event)
		return db.Message{
			SessionID: "session", Ordinal: i, Timestamp: stamp, Role: "assistant", Content: "Checking", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "exec_command", ToolUseID: "reused", Category: "Bash", InputJSON: `{"cmd":"echo example"}`,
				ResultContent: "output", ResultEvents: []db.ToolResultEvent{event},
			}},
		}
	}
	msgs := []db.Message{
		call(0, old), call(1, cutoff.In(time.FixedZone("west", -7*3600)).Format(time.RFC3339)), call(2, ""),
		{SessionID: "session", Ordinal: 3, Role: "tool", Content: "old standalone result", Timestamp: old},
		{SessionID: "session", Ordinal: 4, Role: "user", Content: "keep this prompt", Timestamp: old},
	}
	msgs[0].Content = "Checking\n[Bash]\n$ echo historicalargument"
	msgs[0].ToolCalls[0].InputJSON = `{"command":"echo historicalargument"}`
	msgs[0].ToolCalls[0].ToolName = "Bash"
	coretest.InsertMessages(t, d.DB, msgs...)
	search := searchdb.New(d.DB)
	matches := func() int {
		t.Helper()
		page, err := search.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "historicalargument", Mode: "substring", Sources: []string{"messages", "tool_input"},
			SessionID: "session", IncludeOneShot: true, IncludeAutomated: true, IncludeChildren: true,
		})
		require.NoError(t, err)
		return len(page.Matches)
	}
	require.Positive(t, matches())
	n, err := d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	require.Zero(t, n)
	before, err := d.GetAllMessages(ctx, "session")
	require.NoError(t, err)
	require.NotEmpty(t, before[0].ToolCalls[0].ResultContent)
	beforeRevision, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	d.ToolPayloadRetentionDays = 30
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	check := func() {
		t.Helper()
		got, err := d.GetAllMessages(ctx, "session")
		require.NoError(t, err)
		require.Len(t, got, len(msgs))
		assert.Equal(t, "Checking\n[Bash]", got[0].Content)
		assert.Zero(t, matches())
		require.Len(t, got[0].ToolCalls, 1)
		tc := got[0].ToolCalls[0]
		assert.Equal(t, "Bash", tc.ToolName)
		assert.Empty(t, tc.InputJSON)
		assert.Empty(t, tc.ResultContent)
		assert.Equal(t, len("output"), tc.ResultContentLength)
		require.Len(t, tc.ResultEvents, 1)
		assert.Equal(t, "success", tc.ResultEvents[0].Status)
		assert.Empty(t, tc.ResultEvents[0].Content)
		assert.Equal(t, len("output"), tc.ResultEvents[0].ContentLength)
		for _, i := range []int{1, 2} {
			assert.Equal(t, "output", got[i].ToolCalls[0].ResultContent)
			assert.NotEmpty(t, got[i].ToolCalls[0].InputJSON)
		}
		assert.Empty(t, got[3].Content)
		assert.Equal(t, "keep this prompt", got[4].Content)
	}
	check()
	after, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	assert.NotEqual(t, beforeRevision, after)
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, n)
	repeat, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	assert.Equal(t, after, repeat)
	// The exact boundary above has since passed. Move that call inside the
	// window to exercise reimport without relying on wall-clock precision.
	msgs[1].Timestamp = now.Format(time.RFC3339)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", msgs))
	check()
	_, err = d.WriteSessionIncremental(ctx, "session", nil, db.IncrementalSessionUpdate{ToolCallResultUpdates: []db.ToolCallResultUpdate{{
		ToolUseID: "reused", Position: db.ToolCallPosition{MessageOrdinal: 0}, Events: []db.ToolResultEvent{{Content: "late output", Timestamp: now.Format(time.RFC3339)}},
	}}})
	require.NoError(t, err)
	got, err := d.GetAllMessages(ctx, "session")
	require.NoError(t, err)
	require.Len(t, got[0].ToolCalls[0].ResultEvents, 2)
	assert.Empty(t, got[0].ToolCalls[0].ResultEvents[1].Content)
	assert.Empty(t, got[0].ToolCalls[0].ResultContent)
}

func TestToolPayloadRetentionStaging(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.ToolPayloadRetentionDays = 30
	coretest.InsertSession(t, d.DB, "staged", "project")
	stage := coretest.NewScratchStagedResults(t)
	stage.AddEvent(t, "call", "staged output")
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged", []db.Message{{
		SessionID: "staged", Role: "assistant", Timestamp: time.Now().AddDate(0, 0, -40).Format(time.RFC3339), HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", InputJSON: "input"}},
	}}, stage, nil, nil))
	got, err := d.GetAllMessages(t.Context(), "staged")
	require.NoError(t, err)
	require.Len(t, got[0].ToolCalls[0].ResultEvents, 1)
	assert.Empty(t, got[0].ToolCalls[0].InputJSON)
	assert.Empty(t, got[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, len("staged output"), got[0].ToolCalls[0].ResultEvents[0].ContentLength)
}

func TestToolPayloadRetentionSuccessiveCutoffs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project")
	const prose = "[Read: /example/file]\nFollowing explanation\n[Bash]"
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "s", Role: "assistant", Timestamp: "2021-01-01T00:00:00Z", Content: prose + "\n$ echo test", HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "Read", Category: "Read", ToolUseID: "read", FilePath: "/example/file", InputJSON: `{"file_path":"/example/file"}`},
			{ToolName: "Bash", Category: "Bash", ToolUseID: "bash", InputJSON: `{"command":"echo test"}`},
		},
	}, db.Message{SessionID: "s", Ordinal: 1, Role: "tool", Timestamp: "2021-02-01T00:00:00Z", Content: "later output"})
	d.ToolPayloadRetentionDays = 30
	for _, month := range []time.Month{time.February, time.March} {
		n, err := d.ExpireToolPayloads(ctx, time.Date(2021, month, 5, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.Equal(t, 1, n)
		messages, err := d.GetAllMessages(ctx, "s")
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, prose, messages[0].Content)
	}
	rebuilt := testDB(t)
	rebuilt.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err := rebuilt.CopyOrphanedDataFrom(ctx, d.Path())
	require.NoError(t, err)
	messages, err := rebuilt.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, prose, messages[0].Content)
}

func TestToolPayloadRetentionPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	// Three eligible sessions span two pages, with recent sessions interleaved.
	const pageSize = 2
	var before [5]int
	for i := range before {
		id := fmt.Sprintf("session-%03d", i)
		coretest.InsertSession(t, d.DB, id, "project")
		stamp := "2021-01-01T00:00:00Z"
		if i%2 == 1 {
			stamp = "2021-07-01T00:00:00Z"
		}
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: id, Role: "tool", Timestamp: stamp, Content: "result"})
		rev, err := d.TranscriptRevision(ctx, id)
		require.NoError(t, err)
		before[i], err = strconv.Atoi(rev)
		require.NoError(t, err)
	}
	d.ToolPayloadRetentionDays = 30
	now := time.Date(2021, 7, 2, 0, 0, 0, 0, time.UTC)
	n, err := d.expireToolPayloads(ctx, now, pageSize)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	n, err = d.expireToolPayloads(ctx, now, pageSize)
	require.NoError(t, err)
	assert.Zero(t, n)
	for i := range before {
		id := fmt.Sprintf("session-%03d", i)
		msgs, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		rev, err := d.TranscriptRevision(ctx, id)
		require.NoError(t, err)
		if i%2 == 1 {
			assert.Equal(t, "result", msgs[0].Content)
			assert.Equal(t, strconv.Itoa(before[i]), rev)
		} else {
			assert.Empty(t, msgs[0].Content)
			assert.Equal(t, strconv.Itoa(before[i]+1), rev)
		}
	}
}

func TestToolPayloadRetentionArchiveMetadata(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project")
	d.ToolPayloadRetentionDays = 30
	call := db.ToolCall{ToolName: "read", ToolUseID: "r", InputJSON: "{}", ResultEvents: []db.ToolResultEvent{{Content: "display only"}, {ContentLength: 5}}}
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s", Role: "assistant", Timestamp: "2021-01-01T00:00:00Z", ToolCalls: []db.ToolCall{call}},
		db.Message{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "1970-01-01T00:00:00Z", ToolCalls: []db.ToolCall{call}})
	// A later sweep must also leave the implausibly dated call alone.
	n, err := d.ExpireToolPayloads(t.Context(), time.Now())
	require.NoError(t, err)
	assert.Zero(t, n)
	msgs, err := d.GetAllMessages(t.Context(), "s")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[0].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "{}", msgs[1].ToolCalls[0].InputJSON)
	events := msgs[0].ToolCalls[0].ResultEvents
	require.Len(t, events, 2)
	for _, e := range events {
		assert.Empty(t, e.Content)
		assert.Nil(t, e.RawContentDigest)
		assert.Nil(t, e.SummaryParticipates)
	}
}

func TestToolPayloadRetentionPRLinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	const id = "pr-links"
	link, ok := parser.NewPRLink("https://github.com/example/project/pull/1", "example/project", 1)
	require.True(t, ok)
	coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.PRLinks = []db.PRLink{link} })
	messages := coretest.CommitMessages(id, `{"command":"git push --porcelain"}`,
		"To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")
	messages[0] = coretest.UserMsg(id, 0, "Review https://github.com/example/project/pull/2")
	messages = append(messages,
		db.Message{
			SessionID: id, Ordinal: 3, Role: "assistant", Timestamp: coretest.TsZero,
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr view 3 -R example/project"}`,
			}},
		},
		db.Message{
			SessionID: id, Ordinal: 4, Role: "assistant", Timestamp: "2024-03-01T00:00:00Z",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr view 4 -R example/project"}`,
			}},
		},
	)
	coretest.InsertMessages(t, d.DB, messages...)
	require.NoError(t, d.ResolveBranchPushes(ctx, func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{
			URL: "https://github.com/example/project/pull/5", Repository: "example/project",
			Number: 5, CreatedAt: "2023-01-01T00:00:00Z",
		}}, nil
	}))
	links := func() []int {
		t.Helper()
		session, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		var numbers []int
		for _, pr := range session.PRLinks {
			numbers = append(numbers, pr.Number)
		}
		return numbers
	}
	require.ElementsMatch(t, []int{1, 2, 3, 4, 5}, links())
	d.ToolPayloadRetentionDays = 30
	n, err := d.ExpireToolPayloads(ctx, time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	// Structured metadata, the prompt and the recent call still support these links.
	assert.ElementsMatch(t, []int{1, 2, 4}, links())
}

func TestToolPayloadRetentionRenderingBoundaries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	const id = "boundaries"
	coretest.InsertSession(t, d.DB, id, "project")
	// The external summary cannot be recreated from the input. The parser
	// knows where it ends, even with embedded newlines and closing brackets.
	const rendering = "[Bash: check ]\nprivate detail]\n$ echo test"
	const before = "Résumé\n"
	const after = "\nFollowing explanation."
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: id, Role: "assistant", HasToolUse: true, Timestamp: coretest.TsZero, Content: before + rendering + after,
		ToolCalls: []db.ToolCall{{ToolName: "terminal", Category: "Bash", Rendering: rendering}},
	})
	d.ToolPayloadRetentionDays = 30
	n, err := d.ExpireToolPayloads(ctx, time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	check := func(store *Rebuild) {
		t.Helper()
		messages, err := store.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		require.Equal(t, before+"[Bash]"+after, messages[0].Content)
	}
	check(d)
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err = dest.CopyOrphanedDataFrom(ctx, d.Path())
	require.NoError(t, err)
	check(dest)
}

func TestToolPayloadRetentionLegacySummary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "old", "project")
	coretest.InsertSession(t, d.DB, "codex", "project", func(s *db.Session) { s.Agent = "codex" })
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "codex", Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
		Content: "[Tool: inspect]\nprivate summary", DialogueText: new(""),
		ToolCalls: []db.ToolCall{{ToolName: "inspect", Category: "Other"}},
	}, db.Message{
		SessionID: "codex", Ordinal: 1, Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
		Content:   "[Read: /example]\n" + `{"path":"/example","private_argument":"detail"}`,
		ToolCalls: []db.ToolCall{{ToolName: "read_file", Category: "Read", FilePath: "/example"}},
	})
	const prose = "\nKeep this."
	cases := []struct{ name, category, path, text, want string }{
		{"Bash", "Bash", "", "Before\n[Bash: private summary]", "Before\n[Bash]"},
		{"Glob", "Glob", "/example", "[Glob:  in /example]", "[Glob:  in /example]" + prose},
		{"delete_file", "Edit", "/example", "[Delete: /example]", "[Delete: /example]" + prose},
		{"apply_patch", "Edit", "/example", "[Patch: /example]", "[Patch: /example]" + prose},
		{"undo_edit", "Edit", "/example", "[Undo: /example]", "[Undo: /example]" + prose},
		{"move_file", "Edit", "/example", "[Move: /example]", "[Move: /example]" + prose},
		{"web_search", "Search", "", "[Tool: web_search]", "[Tool: web_search]" + prose},
		{"AskUserQuestion", "Tool", "", "[Question: AskUserQuestion]\n  private question\n    - option: private detail", "[Question]"},
		{"AskUserQuestion", "Tool", "", "[Question: AskUserQuestion]", "[Question: AskUserQuestion]" + prose},
	}
	for i, tc := range cases {
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: "old", Role: "assistant", Ordinal: i, Timestamp: coretest.TsZero, HasToolUse: true,
			Content: tc.text + prose, ToolCalls: []db.ToolCall{{ToolName: tc.name, Category: tc.category, FilePath: tc.path}},
		})
	}
	check := func(store *Rebuild) {
		t.Helper()
		got, err := store.GetAllMessages(t.Context(), "old")
		require.NoError(t, err)
		require.Len(t, got, len(cases))
		for i, tc := range cases {
			assert.Equal(t, tc.want, got[i].Content, tc.name)
		}
		got, err = store.GetAllMessages(t.Context(), "codex")
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "[Tool]", got[0].Content)
		assert.Equal(t, "[Read]", got[1].Content)
		assert.Equal(t, "/example", got[1].ToolCalls[0].FilePath)
	}
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err := dest.CopyOrphanedDataFrom(t.Context(), d.Path())
	require.NoError(t, err)
	check(dest)
	d.ToolPayloadRetentionDays = 30
	n, err := d.ExpireToolPayloads(t.Context(), time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	check(d)
}

func TestToolPayloadRetentionImportedProse(t *testing.T) {
	t.Parallel()
	const prose = "The marker [Bash: description] denotes a command.\n[Bash: description] is an example."
	const generic = "Before.\n[Tool: mcp__example__lookup]\nAfter."
	for _, tc := range []struct {
		agent, tool, category, input, content, dialogue, thinking, want string
	}{
		{"claude", "mcp__example__lookup", "Tool", `{"query":"private"}`, generic, "Before.\nAfter.", "", generic},
		{"rovo", "mcp__example__lookup", "Tool", `{"query":"private"}`, generic, "Before.\nAfter.", "", generic},
		{"claude", "Bash", "Bash", `{"command":"echo test"}`, prose + "\n[Bash]\n$ echo test", prose, "", prose + "\n[Bash]"},
		{"claude", "Bash", "Bash", "", "[Bash]\n[Bash]\n$ private-command", "[Bash]", "", "[Bash]\n[Bash]"},
		{"claude", "Bash", "Bash", "", "[Bash]\n$ example\nExplanation\n[Bash]\n$ private", "[Bash]\n$ example\nExplanation", "", "[Bash]\n$ example\nExplanation\n[Bash]"},
		{"claude", "Bash", "Bash", "", "Before\n[Bash]\n$ private\nAfter\n[Bash]\n$ example", "Before\nAfter\n[Bash]\n$ example", "", "Before\n[Bash]\nAfter\n[Bash]\n$ example"},
		{"claude", "Bash", "Bash", `{"command":"private"}`, "[Bash]\n$ example\nExplanation\n[Bash]\n$ private", "[Bash]\n$ example\nExplanation", "", "[Bash]\n$ example\nExplanation\n[Bash]"},
		{"claude", "AskUserQuestion", "Tool", "", "[Question: AskUserQuestion]\n  example\nExplanation\n[Question: AskUserQuestion]\n  private", "[Question: AskUserQuestion]\n  example\nExplanation", "", "[Question: AskUserQuestion]\n  example\nExplanation\n[Question]"},
		{"claude", "AskUserQuestion", "Tool", "", "[Question: AskUserQuestion]\n[Question: AskUserQuestion]\n  private question\n    - option", "[Question: AskUserQuestion]", "", "[Question: AskUserQuestion]\n[Question]"},
		{"piebald", "Bash", "Bash", `{"command":"echo test"}`, "Answer.", "Answer.", "Reasoning.", "Answer."},
	} {
		t.Run(tc.agent+"/"+tc.tool, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			d.ToolPayloadRetentionDays = 30
			receipt, write := coretest.SessionPushFixture("import")
			write.Session.Agent, write.Session.UserMessageCount = tc.agent, 0
			write.Messages[0] = db.Message{
				SessionID: "import", Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
				Content: tc.content, DialogueText: &tc.dialogue, ThinkingText: tc.thinking,
				ContentLength: len(tc.content) + len(tc.thinking),
				ToolCalls:     []db.ToolCall{{ToolName: tc.tool, Category: tc.category, InputJSON: tc.input}},
			}
			created, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			require.True(t, created)
			msgs, err := d.GetAllMessages(t.Context(), "import")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.Equal(t, tc.want, msgs[0].Content)
			assert.Equal(t, &tc.dialogue, msgs[0].DialogueText)
			assert.Equal(t, len(tc.want)+len(tc.thinking), msgs[0].ContentLength)
			require.Len(t, msgs[0].ToolCalls, 1)
			assert.Empty(t, msgs[0].ToolCalls[0].InputJSON)
		})
	}
}

func TestToolPayloadRetentionImports(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"codex", "openhands"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			d.ToolPayloadRetentionDays = 30
			const origin = "peer-a1b2c3"
			const id = origin + "~example"
			receipt, write := coretest.SessionPushFixture(id)
			write.Session.Agent, write.Session.Machine, write.Session.UserMessageCount = agent, origin, 0
			write.Session.MessageCount = 3
			content := "Before.\n[Bash: private summary]\n$ echo private"
			tool := "exec_command"
			if agent == "openhands" {
				tool = "terminal"
			}
			write.Messages = []db.Message{{
				SessionID: id, Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
				Content: content, DialogueText: &content, ContentLength: len(content),
				ToolCalls: []db.ToolCall{{
					ToolName: tool, Category: "Bash", ToolUseID: "call",
					InputJSON: `{"command":"echo private"}`, ResultContent: "private result",
				}},
			}, {
				SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
				Content:   "Before.\n[Bash]\n$ echo test\nAfter.",
				ToolCalls: []db.ToolCall{{ToolName: tool, Category: "Bash", ToolUseID: "known", InputJSON: `{"command":"echo test"}`}},
			}, {
				SessionID: id, Ordinal: 2, Role: "assistant", Timestamp: time.Now().UTC().Format(time.RFC3339), HasToolUse: true,
				Content: content, ToolCalls: []db.ToolCall{{ToolName: tool, Category: "Bash", ToolUseID: "recent", InputJSON: `{"command":"echo private"}`}},
			}}
			if agent == "codex" {
				created, err := d.ApplySessionPush(ctx, receipt, write)
				require.NoError(t, err)
				require.True(t, created)
			} else {
				result, err := artifactdb.New(d.DB).ApplyArtifactImportedSession(ctx, artifactdb.ArtifactImportedSession{
					Origin: origin, GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat("a", 64),
				}, write)
				require.NoError(t, err)
				require.True(t, result.Written)
			}
			check := func() {
				t.Helper()
				msgs, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, msgs, 3)
				assert.Equal(t, "Before.\n[Bash]", msgs[0].Content)
				assert.Equal(t, len(msgs[0].Content), msgs[0].ContentLength)
				assert.Equal(t, new("Before.\n[Bash]"), msgs[0].DialogueText)
				assert.Equal(t, "Before.\n[Bash]\nAfter.", msgs[1].Content)
				assert.Equal(t, content, msgs[2].Content)
				require.Len(t, msgs[0].ToolCalls, 1)
				call := msgs[0].ToolCalls[0]
				assert.Equal(t, "call", call.ToolUseID)
				assert.Empty(t, call.InputJSON)
				assert.Empty(t, call.ResultContent)
				assert.Equal(t, len("private result"), call.ResultContentLength)
			}
			check()
			n, err := d.ExpireToolPayloads(ctx, time.Now())
			require.NoError(t, err)
			assert.Zero(t, n)
			check()
		})
	}
}
