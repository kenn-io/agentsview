package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

var harnessDeliveries = []string{
	`<hook_prompt hook_run_id="stop:abc">Keep working</hook_prompt>`,
	`[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]` + "\nhello",
	`[T3 Code: the agent in T3 thread "abc" on linked environment "work" sent this message, not the user.]` + "\nhello",
	`[T3 Code: scheduled task "daily" sent this prompt, not the user typing in this chat.]` + "\nhello",
	`[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]` + "\nhello",
	`Delegated task node:delegated-task:abc in child thread xyz [completed]: done`,
	`Delegated tasks node:delegated-task:abc need input`,
	`Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:` + "\nupdated",
	`Pull request #1 (https://example.com/pull/1) was merged into main, so T3 Code stopped watching it.`,
	`Pull request #2 (https://example.com/pull/2) was closed without merging, so T3 Code stopped watching it. If it is reopened, call watch_pull_request to watch it again.`,
	`T3 Code stopped watching pull request #3 (https://example.com/pull/3) because it failed to read it from the host 5 times in a row.`,
}

func TestIsHarnessMessage(t *testing.T) {
	t.Parallel()
	for _, text := range harnessDeliveries {
		assert.True(t, isHarnessMessage(text), text)
		assert.False(t, isHarnessMessage("Context handoff (manual_context):\nCoverage: full\n\nUser message:\n"+text), text)
		assert.False(t, isHarnessMessage("Please quote: "+text), text)
		assert.False(t, isHarnessMessage("What does this mean?\n"+text), text)
	}
	for _, text := range []string{
		`<hook_prompt hook_run_id="start:abc">x</hook_prompt>`,
		`[T3 Code: not the user.`,
		`[Note: ask the agent, not the user.]`,
		`[Other: scheduled task "daily" sent this prompt, not the user typing in this chat.]`,
		`Update on pull request #1 (bad), which T3 Code is watching for you:`,
		`$deploy`,
		`Delegated tasks are great`,
	} {
		assert.False(t, isHarnessMessage(text), text)
	}
}

func TestHarnessMessagesKeepUserCount(t *testing.T) {
	t.Parallel()
	texts := []string{
		"A typed prompt",
		harnessDeliveries[0],
		harnessDeliveries[1],
		harnessDeliveries[3],
		harnessDeliveries[5],
		harnessDeliveries[7],
	}
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			var lines []string
			if agent == "codex" {
				lines = append(lines, testjsonl.CodexSubagentSessionMetaJSON(
					"child", "parent", "/tmp/project", "user", "2026-01-01T00:00:00Z",
				))
			}
			for i, text := range texts {
				switch {
				case agent == "claude":
					lines = append(lines, testjsonl.ClaudeUserWithSessionIDJSON(text, "2026-01-01T00:00:00Z", "abc"))
				case i%2 == 1:
					lines = append(lines, testjsonl.CodexAgentMessageJSON(
						"/root", "/root/worker", "delivered", text, "2026-01-01T00:00:00Z",
					))
				default:
					lines = append(lines, testjsonl.CodexMsgJSON("user", text, "2026-01-01T00:00:00Z"))
				}
			}
			content := strings.Join(lines, "\n") + "\n"
			var count int
			var msgs []ParsedMessage
			if agent == "claude" {
				path := testkit.CreateFile(t, "test.jsonl", content)
				sess, parsed := runClaudeParserTest(t, "test.jsonl", content)
				count, msgs = sess.UserMessageCount, parsed
				appended, _, _, err := callParseClaudeSessionFrom(path, 0, 0, "")
				require.NoError(t, err)
				require.Len(t, appended, len(texts))
				for i, msg := range appended {
					assert.Equal(t, texts[i], msg.Content)
					if i == 0 {
						assert.Empty(t, msg.SourceSubtype)
					} else {
						assert.Equal(t, SourceSubtypeHarnessMessage, msg.SourceSubtype, texts[i])
					}
				}
			} else {
				sess, parsed := runCodexParserTest(t, "test.jsonl", content, false)
				require.NotNil(t, sess)
				count, msgs = sess.UserMessageCount, parsed
			}
			assert.Equal(t, len(texts), count)
			require.Len(t, msgs, len(texts))
			for i, msg := range msgs {
				assert.Equal(t, texts[i], msg.Content)
				assert.False(t, msg.IsSystem)
				if i == 0 {
					assert.Empty(t, msg.SourceSubtype)
				} else {
					assert.Equal(t, SourceSubtypeHarnessMessage, msg.SourceSubtype, texts[i])
				}
			}
		})
	}
}

func TestHarnessMessageQueuedCommand(t *testing.T) {
	t.Parallel()
	message := queuedCommandMessage(claudeAttachment{prompt: harnessDeliveries[0]})
	assert.Equal(t, SourceSubtypeHarnessMessage, message.SourceSubtype)
	typed := queuedCommandMessage(claudeAttachment{prompt: "Please quote: " + harnessDeliveries[5]})
	assert.Equal(t, "queued_command", typed.SourceSubtype)
}
