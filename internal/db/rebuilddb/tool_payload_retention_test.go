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
	"go.kenn.io/agentsview/internal/db/frictiondb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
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
		{"codex", "user", false},
		{"traex", "user", false},
		{"augure-code", "user", false},
		{"openhands", "user", false},
		{"aider", "assistant", false},
	}
	for _, tc := range cases {
		coretest.InsertSession(t, d.DB, tc.agent, "project", func(s *db.Session) { s.Agent = tc.agent })
		require.NoError(t, d.SetSessionDataVersion(ctx, tc.agent, 104))
		for i, stamp := range []string{coretest.TsZero, coretest.TsZero, now.Format(time.RFC3339), ""} {
			m := db.Message{
				SessionID: tc.agent, Ordinal: i, Role: tc.role, IsSystem: tc.system,
				Content: "body", DialogueText: new("body"), ContentLength: 4, Timestamp: stamp,
			}
			if i != 0 {
				m.SourceSubtype = parser.SourceSubtypeToolResult
			}
			coretest.InsertMessages(t, d.DB, m)
		}
	}
	d.ToolPayloadRetentionDays = 30
	n, err := d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, len(cases), n)
	for _, tc := range cases {
		rows, err := d.GetAllMessages(ctx, tc.agent)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		for i, row := range rows {
			if i == 1 {
				assert.Empty(t, row.Content, tc.agent)
				assert.Nil(t, row.DialogueText, tc.agent)
				assert.Zero(t, row.ContentLength, tc.agent)
			} else {
				assert.Equal(t, "body", row.Content, tc.agent)
				assert.Equal(t, new("body"), row.DialogueText, tc.agent)
			}
		}
	}
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestToolPayloadRetentionOffloadedImages(t *testing.T) {
	t.Parallel()
	for _, share := range []string{"none", "prompt", "input", "recent", "undated", "expired import", "trash copy"} {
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
			case "input":
				coretest.InsertMessages(t, d.DB, db.Message{
					SessionID: "other", Role: "assistant", Timestamp: now.Format(time.RFC3339),
					ToolCalls: []db.ToolCall{{ToolName: "Read", InputJSON: `{"url":"asset://` + files[0].Name() + `"}`}},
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
			if share == "trash copy" {
				session, err := d.GetSessionFull(ctx, "old")
				require.NoError(t, err)
				require.NotNil(t, session)
				id, err := d.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
					Session: *session, Messages: []db.Message{{SessionID: "old", Role: "assistant", Content: "new reply"}},
				})
				require.NoError(t, err)
				require.NotEmpty(t, id)
				copyRows, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, copyRows, 1)
				require.Equal(t, "answer", copyRows[0].Content)
				require.NoFileExists(t, path)
				require.FileExists(t, unrelated)
				return
			}
			n, err := d.ExpireToolPayloads(ctx, now)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			assert.FileExists(t, unrelated)
			if share == "none" {
				assert.NoFileExists(t, path)
			} else {
				assert.FileExists(t, path)
			}
			if share == "input" {
				n, err = d.ExpireToolPayloads(ctx, now.Add(31*24*time.Hour))
				require.NoError(t, err)
				require.Equal(t, 1, n)
				assert.NoFileExists(t, path)
				assert.FileExists(t, unrelated)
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
			Pattern: "historicalargument", Mode: "substring", Sources: []string{"tool_input"},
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
		assert.Equal(t, msgs[0].Content, got[0].Content)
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
		assert.Equal(t, prose+"\n$ echo test", messages[0].Content)
	}
	rebuilt := testDB(t)
	rebuilt.ToolPayloadRetentionDays = 30
	_, err := rebuilt.CopyOrphanedDataFrom(ctx, d.Path())
	require.NoError(t, err)
	messages, err := rebuilt.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, prose+"\n$ echo test", messages[0].Content)
}

func TestToolPayloadRetentionFriction(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"sweep", "replace"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			log := frictiondb.New(d.DB)
			now := time.Now().UTC()
			coretest.InsertSession(t, d.DB, "s", "project")
			findings := coretest.FrictionFixture("s")[:2]
			findings[0].MessageOrdinal = new(0)
			findings = append(findings, db.FrictionFinding{
				SessionID: "s", Kind: "error", Detector: "error", MessageOrdinal: new(4), CallIndex: new(0),
				Title: "recent failure", Text: "recent failure", Seq: 2,
			})
			msgs := []db.Message{
				{SessionID: "s", Role: "user", Timestamp: coretest.TsZero, Content: findings[0].Text},
				{
					SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: coretest.TsZero,
					ToolCalls: []db.ToolCall{{ToolName: "Bash", ResultContent: findings[1].Text}},
				},
				{
					SessionID: "s", Ordinal: 4, Role: "assistant", Timestamp: now.Format(time.RFC3339),
					ToolCalls: []db.ToolCall{{ToolName: "Bash", ResultContent: findings[2].Text}},
				},
			}
			coretest.InsertMessages(t, d.DB, msgs...)
			hash := db.FrictionHash(findings, friction.RulesVersion)
			require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s", findings, friction.RulesVersion, hash))
			digest := frictiondb.FrictionDigest{Date: "2026-01-01", BuiltAt: now, Markdown: []byte("saved review")}
			require.NoError(t, log.SaveFrictionDigest(ctx, digest, nil, nil))

			d.ToolPayloadRetentionDays = 30
			if mode == "sweep" {
				n, err := d.ExpireToolPayloads(ctx, now)
				require.NoError(t, err)
				require.Equal(t, 1, n)
			} else {
				require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			}
			got, err := log.SessionFrictionFindings(ctx, "s")
			require.NoError(t, err)
			require.Len(t, got, 2)
			assert.Equal(t, findings[0].Text, got[0].Text)
			assert.Equal(t, findings[2].Title, got[1].Title)
			session, err := d.GetSessionFull(ctx, "s")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, len(got), session.FrictionCount)
			assert.NotEqual(t, hash, session.FrictionHash)
			assert.Empty(t, session.FrictionRulesVersion)
			saved, err := log.GetFrictionDigest(ctx, digest.Date)
			require.NoError(t, err)
			require.NotNil(t, saved)
			assert.Equal(t, digest.Markdown, saved.Markdown)
		})
	}
}

func TestToolPayloadRetentionKeepsStatusOnlyErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	coretest.InsertSession(t, d.DB, "s", "project")
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "s", Role: "assistant", Timestamp: time.Now().UTC().Format(time.RFC3339),
		ToolCalls: []db.ToolCall{{ToolName: "Read", ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: "failed"}}}},
	})
	msgs, err := d.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	u, err := ingest.ComputeSessionFriction(db.Session{ID: "s"}, msgs, nil, ingest.FrictionOptions{RedactedToolRenderings: true})
	require.NoError(t, err)
	require.Len(t, u.Findings, 1)
	require.Empty(t, u.Findings[0].Text)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s", u.Findings, u.RulesVersion, u.Hash))

	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Ordinal: 1, Role: "user", Content: "next"})
	got, err := frictiondb.New(d.DB).SessionFrictionFindings(ctx, "s")
	require.NoError(t, err)
	assert.Equal(t, u.Findings, got)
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

func TestToolPayloadRetentionPreservesConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	d.ToolPayloadRetentionDays = 30
	const example = "[Bash]\n$ echo start\necho example"
	const text = "Before.\n[Bash]\n$ echo start\necho private\n" + example + "\nAfter."
	const dialogue = "Before.\n" + example + "\nAfter."
	receipt, write := coretest.SessionPushFixture("import")
	write.Session.Agent, write.Session.UserMessageCount = "claude", 0
	write.Messages[0] = db.Message{
		SessionID: "import", Role: "assistant", Timestamp: coretest.TsZero, HasToolUse: true,
		Content: text, DialogueText: new(dialogue), ThinkingText: "Reasoning.",
		ContentLength: len(text) + len("Reasoning."),
		ToolCalls:     []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"echo start\necho private"}`, ResultContent: "output"}},
	}
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	require.True(t, created)
	msgs, err := d.GetAllMessages(ctx, "import")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, text, msgs[0].Content)
	assert.Equal(t, new(dialogue), msgs[0].DialogueText)
	assert.Equal(t, "Reasoning.", msgs[0].ThinkingText)
	assert.Equal(t, len(text)+len("Reasoning."), msgs[0].ContentLength)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Empty(t, msgs[0].ToolCalls[0].InputJSON)
	assert.Empty(t, msgs[0].ToolCalls[0].ResultContent)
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
				assert.Equal(t, content, msgs[0].Content)
				assert.Equal(t, len(msgs[0].Content), msgs[0].ContentLength)
				assert.Equal(t, new(content), msgs[0].DialogueText)
				assert.Equal(t, write.Messages[1].Content, msgs[1].Content)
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

func TestToolPayloadRetentionArtifactUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesOffload)
	d.SetAssetsDir(t.TempDir())
	const origin = "peer-a1b2c3"
	const id = origin + "~image"
	store := artifactdb.New(d.DB)
	update := func(hash string) {
		t.Helper()
		image := coretest.TestImageMessage(id)
		image.Timestamp = coretest.TsZero
		image.ToolCalls[0].InputJSON = `{"path":"old-argument"}`
		result, err := store.ApplyArtifactImportedSession(ctx, artifactdb.ArtifactImportedSession{
			Origin: origin, GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat(hash, 64),
		}, db.SessionBatchWrite{
			Session:  db.Session{ID: id, Machine: origin, Agent: "codex", Project: "example"},
			Messages: []db.Message{image}, ReplaceMessages: true,
		})
		require.NoError(t, err)
		require.True(t, result.Written)
	}
	update("a")
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	revision, err := d.TranscriptRevision(ctx, id)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSessionSignalState(ctx, db.SessionSignalState{
		SessionID: id, TranscriptRevision: revision, SignalVersion: db.CurrentQualitySignalVersion,
		State: []byte("old-argument"),
	}))
	_, err = d.Writer().Exec(ctx, `CREATE TRIGGER require_in_place BEFORE DELETE ON messages
		BEGIN SELECT RAISE(ABORT, 'expected in-place replacement'); END`)
	require.NoError(t, err)
	d.SetBlockedResultFilter(nil, ingest.ComputeSignalsAndSecrets)
	d.ToolPayloadRetentionDays = 30
	update("b")
	_, found, err := d.GetSessionSignalState(ctx, id)
	require.NoError(t, err)
	assert.False(t, found)
	require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
	_, err = d.ExpireToolPayloads(ctx, time.Now())
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
}
