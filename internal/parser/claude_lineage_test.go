package parser

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixture lines mirror the verified on-disk shape of a Claude Code
// background handoff (issue #1370): the fork transcript replays the
// original's chain entries byte-identically except for a rewritten
// sessionId and an injected sessionKind:"bg", then appends its own
// turns. The original interactive transcript carries no sessionKind.

func lineageUserLine(uuid, parentUUID, ts, sessionID, kind, content string) string {
	parent := "null"
	if parentUUID != "" {
		parent = fmt.Sprintf("%q", parentUUID)
	}
	kindField := ""
	if kind != "" {
		kindField = fmt.Sprintf(`"sessionKind":%q,`, kind)
	}
	return fmt.Sprintf(
		`{"type":"user","uuid":%q,"parentUuid":%s,"timestamp":%q,"sessionId":%q,%s"message":{"content":%q}}`,
		uuid, parent, ts, sessionID, kindField, content,
	)
}

func lineageAssistantLine(uuid, parentUUID, ts, sessionID, kind, msgID, text string, outputTokens int) string {
	kindField := ""
	if kind != "" {
		kindField = fmt.Sprintf(`"sessionKind":%q,`, kind)
	}
	return fmt.Sprintf(
		`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":%q,"sessionId":%q,%s"message":{"id":%q,"content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":%d}}}`,
		uuid, parentUUID, ts, sessionID, kindField, msgID, text, outputTokens,
	)
}

// lineageQueuedCommandLine mirrors the real queued_command attachment
// shape: these records carry no uuid. Verified against controlled
// fork-resume reproductions that Claude Code never replays uuid-less
// records into a fork transcript — only uuid-bearing chain entries are
// re-persisted — so a queued_command in a fork file is always the
// fork's own.
func lineageQueuedCommandLine(ts, sessionID, prompt string) string {
	return fmt.Sprintf(
		`{"type":"attachment","timestamp":%q,"sessionId":%q,"attachment":{"type":"queued_command","commandMode":"prompt","prompt":%q}}`,
		ts, sessionID, prompt,
	)
}

// writeLineageFixture writes original + fork transcripts into one
// directory and returns their paths.
func writeLineageFixture(t *testing.T, origName, origContent, forkName, forkContent string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	origPath := filepath.Join(dir, origName)
	forkPath := filepath.Join(dir, forkName)
	require.NoError(t, os.WriteFile(origPath, []byte(origContent), 0o644))
	require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o644))
	return origPath, forkPath
}

// writeLineageFile writes one transcript with no sibling beside it.
func writeLineageFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func lineageOriginalContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
}

func lineageForkContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_02", "continued answer", 7),
	}, "\n") + "\n"
}

func TestClaudeBackgroundForkTrimsReplayAndLinksParent(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)

	sess := results[0].Session
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "continued question", msgs[0].Content)
	assert.Equal(t, RoleUser, msgs[0].Role)
	assert.Equal(t, "continued answer", msgs[1].Content)
	assert.Equal(t, RoleAssistant, msgs[1].Role)

	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	assert.Equal(t, "fork-2222", sess.ID)
	assert.Equal(t, "continued question", sess.FirstMessage)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)

	// Session bounds and usage come only from retained records.
	wantStart := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 1, 1, 11, 0, 5, 0, time.UTC)
	assert.True(t, sess.StartedAt.Equal(wantStart), "StartedAt = %v", sess.StartedAt)
	assert.True(t, sess.EndedAt.Equal(wantEnd), "EndedAt = %v", sess.EndedAt)
	assert.Equal(t, 7, sess.TotalOutputTokens)
}

func TestClaudeBackgroundForkPrefersInteractiveOriginalOverTiedBackgroundSibling(t *testing.T) {
	t.Parallel()
	origPath, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)
	sibling := strings.ReplaceAll(lineageForkContent(), "fork-2222", "sibling-3333")
	sibling = strings.ReplaceAll(sibling, `"u2"`, `"u3"`)
	sibling = strings.ReplaceAll(sibling, `"a2"`, `"a3"`)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(origPath), "sibling-3333.jsonl"), []byte(sibling), 0o600))

	results, _, err := claudeParseFile(t.Context(), forkPath, "demo", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)
}

func TestClaudeOriginalUnaffectedBySiblingFork(t *testing.T) {
	t.Parallel()
	origPath, _ := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		origPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)

	sess := results[0].Session
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "first question", results[0].Messages[0].Content)
	assert.Empty(t, sess.ParentSessionID)
	assert.Equal(t, RelNone, sess.RelationshipType)
	assert.Equal(t, 2, sess.MessageCount)
}

func TestClaudeBackgroundForkPureReplayExcluded(t *testing.T) {
	t.Parallel()
	// The fork is a byte-level replay with no post-handoff turns: it
	// duplicates the original entirely and must be excluded rather
	// than stored as a second copy of the conversation.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	assert.Empty(t, results)
	assert.Equal(t, []string{"fork-2222"}, excluded)
}

func TestClaudeBackgroundForkChainTrimsAgainstNearestBgAncestor(t *testing.T) {
	t.Parallel()
	// Chained backgrounding: A (interactive) -> B (bg fork of A with
	// its own turns) -> C (bg fork of B with its own turns). C must
	// trim B's full replay and link to B, not partially trim against
	// A and keep B's turns duplicated. B still trims against A.
	aContent := lineageOriginalContent()
	bContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "bbbb-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "bbbb-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "bbbb-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "bbbb-2222", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	cContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageUserLine("u5", "a2", "2026-01-01T12:00:00Z", "cccc-3333", "bg", "third question"),
		lineageAssistantLine("a5", "u5", "2026-01-01T12:00:05Z", "cccc-3333", "bg", "msg_03", "third answer", 3),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	bPath := filepath.Join(dir, "bbbb-2222.jsonl")
	require.NoError(t, os.WriteFile(bPath, []byte(bContent), 0o644))
	cPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(cPath, []byte(cContent), 0o644))

	cResults, _, err := claudeParseFile(t.Context(),
		cPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, cResults, 1)
	require.Len(t, cResults[0].Messages, 2)
	assert.Equal(t, "third question", cResults[0].Messages[0].Content)
	assert.Equal(t, "bbbb-2222", cResults[0].Session.ParentSessionID)

	bResults, _, err := claudeParseFile(t.Context(),
		bPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, bResults, 1)
	require.Len(t, bResults[0].Messages, 2)
	assert.Equal(t, "second question", bResults[0].Messages[0].Content)
	assert.Equal(t, "orig-1111", bResults[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkQueuedOnlyChainTrimsAgainstEqualBgSibling(t *testing.T) {
	t.Parallel()
	// C replays B fully and holds only a uuid-less queued prompt, so
	// its uuid content equals B's exactly. Direction between equal
	// bg twins is elected deterministically by stem — the larger stem
	// trims against the smaller — so C must link to B and keep just
	// its queued prompt, not partially trim against A and duplicate
	// B's turns.
	aContent := lineageOriginalContent()
	bContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "bbbb-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "bbbb-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "bbbb-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "bbbb-2222", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	cContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageQueuedCommandLine("2026-01-01T12:00:00Z", "cccc-3333", "queued in c"),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bbbb-2222.jsonl"), []byte(bContent), 0o644))
	cPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(cPath, []byte(cContent), 0o644))

	results, excluded, err := claudeParseFile(t.Context(),
		cPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "queued in c", results[0].Messages[0].Content)
	assert.Equal(t, "bbbb-2222", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualBgTwinsElectKeeperByStem(t *testing.T) {
	t.Parallel()
	// Reverse stem order: the queued-only fork has the smaller stem,
	// so it never trims against its equal twin. The larger-stem twin
	// trims fully against the smaller and is excluded (it has no
	// content of its own), while the smaller falls back to the
	// interactive original. Every message is stored exactly once.
	aContent := lineageOriginalContent()
	smallContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageQueuedCommandLine("2026-01-01T12:00:00Z", "cccc-3333", "queued in c"),
	}, "\n") + "\n"
	largeContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "dddd-4444", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "dddd-4444", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "dddd-4444", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "dddd-4444", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	smallPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(smallPath, []byte(smallContent), 0o644))
	largePath := filepath.Join(dir, "dddd-4444.jsonl")
	require.NoError(t, os.WriteFile(largePath, []byte(largeContent), 0o644))

	largeResults, largeExcluded, err := claudeParseFile(t.Context(),
		largePath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	assert.Empty(t, largeResults)
	assert.Equal(t, []string{"dddd-4444"}, largeExcluded)

	smallResults, smallExcluded, err := claudeParseFile(t.Context(),
		smallPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, smallResults, 1)
	assert.Empty(t, smallExcluded)
	var contents []string
	for _, m := range smallResults[0].Messages {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "second question")
	assert.Contains(t, contents, "queued in c")
	assert.NotContains(t, contents, "first question")
	assert.Equal(t, "orig-1111", smallResults[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualBgCopiesElectKeeperByStem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stems := []string{"aaaa-1111", "bbbb-2222", "cccc-3333"}
	for _, stem := range stems {
		content := strings.ReplaceAll(lineageForkContent(), "fork-2222", stem)
		require.NoError(t, os.WriteFile(filepath.Join(dir, stem+".jsonl"), []byte(content), 0o600))
	}
	for _, stem := range stems {
		t.Run(stem, func(t *testing.T) {
			t.Parallel()

			results, excluded, err := claudeParseFile(t.Context(),
				filepath.Join(dir, stem+".jsonl"), "demo", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			if stem != "aaaa-1111" {
				assert.Empty(t, results)
				assert.Equal(t, []string{stem}, excluded)
				return
			}
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			assert.Empty(t, results[0].Session.ParentSessionID)
			var contents []string
			for _, message := range results[0].Messages {
				contents = append(contents, message.Content)
			}
			assert.Equal(t, []string{
				"first question", "first answer", "continued question", "continued answer",
			}, contents)
		})
	}
}

func TestClaudeBackgroundForkBoundaryRetryFailsOpen(t *testing.T) {
	t.Parallel()
	// Two retained entries parented at the replay leaf (a retry right
	// after the handoff) cannot be re-rooted without collapsing the
	// retry branches into a linear merge. The trim fails open so the
	// intact DAG keeps retry semantics: only the latest branch shows.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageAssistantLine("x1", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "msg_02", "abandoned retry", 2),
		lineageAssistantLine("x2", "a1", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "final answer", 6),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	assert.Empty(t, results[0].Session.ParentSessionID)
	var contents []string
	for _, m := range results[0].Messages {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "first question")
	assert.Contains(t, contents, "final answer")
	assert.NotContains(t, contents, "abandoned retry")
}

func TestClaudeBackgroundForkKeepsQueuedCommandWithoutNewChainEntry(t *testing.T) {
	t.Parallel()
	// A prompt queued at handoff lands as a fork-own uuid-less
	// queued_command before any new chain entry exists. Even though
	// every uuid-bearing line is replayed, the fork holds a real user
	// message and must be kept and linked, not excluded.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageQueuedCommandLine("2026-01-01T11:00:00Z", "fork-2222", "queued at handoff"),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "queued at handoff", results[0].Messages[0].Content)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	assert.Equal(t, 1, results[0].Session.MessageCount)
}

func TestClaudeBackgroundForkFailOpen(t *testing.T) {
	t.Parallel()
	// Every ambiguous case must parse untrimmed and unlinked: the
	// worst allowed outcome is the status quo duplicate, never a
	// wrongly-oriented trim.
	tests := []struct {
		name        string
		origName    string
		origContent string
		forkContent string
	}{
		{
			name:        "fork not bg marked",
			origName:    "orig-1111.jsonl",
			origContent: lineageOriginalContent(),
			forkContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "", "continued question"),
			}, "\n") + "\n",
		},
		{
			name:     "sibling has different root",
			origName: "orig-1111.jsonl",
			origContent: strings.Join([]string{
				lineageUserLine("z9", "", "2026-01-01T09:00:00Z", "orig-1111", "", "unrelated"),
			}, "\n") + "\n",
			forkContent: lineageForkContent(),
		},
		{
			// A bg transcript fully covered by a bg sibling is either
			// that sibling's ancestor or its idle copy — direction is
			// unknowable, so it must not trim.
			name:     "fork is subset of bg sibling",
			origName: "long-3333.jsonl",
			origContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "long-3333", "bg", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "long-3333", "bg", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "long-3333", "bg", "continued question"),
				lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "long-3333", "bg", "msg_02", "continued answer", 7),
			}, "\n") + "\n",
			forkContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
			}, "\n") + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, forkPath := writeLineageFixture(t,
				tt.origName, tt.origContent,
				"fork-2222.jsonl", tt.forkContent,
			)
			results, excluded, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			sess := results[0].Session
			assert.Empty(t, sess.ParentSessionID)
			assert.Equal(t, RelNone, sess.RelationshipType)
			// Untrimmed: the replayed head is retained.
			assert.Equal(t, "first question",
				firstMessageContent(results[0].Messages))
		})
	}
}

func TestClaudeBackgroundForkNoSiblingFailsOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(lineageForkContent()), 0o644))

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	assert.Empty(t, results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 4)
}

// firstNonEmpty returns the first message content, requiring at least
// one message.
func firstMessageContent(msgs []ParsedMessage) string {
	for _, m := range msgs {
		if m.Content != "" {
			return m.Content
		}
	}
	return ""
}

func TestClaudeBackgroundForkKeepsPostBoundaryCoincidentalMatch(t *testing.T) {
	t.Parallel()
	// Only the contiguous leading replay region is trimmed. An entry
	// after the boundary whose uuid also appears in the ancestor must
	// be retained.
	origContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
		lineageAssistantLine("x1", "a1", "2026-01-01T10:00:06Z", "orig-1111", "", "msg_0x", "stray original tail", 3),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u3", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "own turn"),
		lineageAssistantLine("x1", "u3", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "post boundary reuse", 5),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", origContent,
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "own turn", msgs[0].Content)
	assert.Equal(t, "post boundary reuse", msgs[1].Content)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkPicksLongestReplayCandidate(t *testing.T) {
	t.Parallel()
	// Two interactive transcripts share the same root (a manual
	// interactive fork). The bg fork replays the longer one; its
	// parent must be the candidate whose replay run is longest.
	shortContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	longContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "long-3333", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "long-3333", "", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T10:30:00Z", "long-3333", "", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T10:30:05Z", "long-3333", "", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T10:30:00Z", "fork-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T10:30:05Z", "fork-2222", "bg", "msg_02", "second answer", 4),
		lineageUserLine("u5", "a2", "2026-01-01T11:00:00Z", "fork-2222", "bg", "fork only turn"),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(shortContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "long-3333.jsonl"), []byte(longContent), 0o644))
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "fork only turn", results[0].Messages[0].Content)
	assert.Equal(t, "long-3333", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualReplayCandidatesFailOpen(t *testing.T) {
	t.Parallel()
	// Two siblings cover the same leading replay run but diverge
	// afterward. Neither can be positively identified as the fork's parent,
	// so preserve the fork intact without emitting an arbitrary relationship.
	leftContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "left-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "left-1111", "", "msg_01", "first answer", 20),
		lineageUserLine("left-u2", "a1", "2026-01-01T10:30:00Z", "left-1111", "", "left branch"),
	}, "\n") + "\n"
	rightContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "right-2222", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "right-2222", "", "msg_01", "first answer", 20),
		lineageUserLine("right-u2", "a1", "2026-01-01T10:30:00Z", "right-2222", "", "right branch"),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("fork-u2", "a1", "2026-01-01T11:00:00Z", "fork-3333", "bg", "fork question"),
	}, "\n") + "\n"

	for _, kind := range []string{"interactive", "bg"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			left, right := leftContent, rightContent
			if kind == "bg" {
				left = strings.ReplaceAll(left, `"sessionId":`, `"sessionKind":"bg","sessionId":`)
				right = strings.ReplaceAll(right, `"sessionId":`, `"sessionKind":"bg","sessionId":`)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "left-1111.jsonl"), []byte(left), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "right-2222.jsonl"), []byte(right), 0o600))
			// A later copy of the first candidate must not clear the ambiguity.
			twin := strings.ReplaceAll(left, "left-1111", "twin-4444")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "twin-4444.jsonl"), []byte(twin), 0o600))
			forkPath := filepath.Join(dir, "fork-3333.jsonl")
			require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o600))

			results, excluded, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			assert.Empty(t, results[0].Session.ParentSessionID)
			assert.Equal(t, RelNone, results[0].Session.RelationshipType)
			assert.Equal(t, 3, results[0].Session.MessageCount)
		})
	}
}

func TestClaudeBackgroundForkKeepsOwnUUIDLessRecords(t *testing.T) {
	t.Parallel()
	// Claude Code never replays uuid-less records into a fork
	// transcript, so every uuid-less line in a fork is the fork's own:
	// spawn-time queue-operations interleaved before the replayed
	// chain, and queued_command attachments typed into the fork later.
	// Trimming must leave all of them alone — a position-based trim
	// that discarded everything through the replay boundary would eat
	// the fork's own head records.
	origContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageQueuedCommandLine("2026-01-01T10:00:02Z", "orig-1111", "queued in original"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		// Fork-own spawn-time records precede the replayed chain.
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-01-01T11:00:00Z","sessionId":"fork-2222","content":"{\"tool_use_id\":\"tu-1\",\"task_id\":\"task-1\"}"}`,
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:01Z", "fork-2222", "bg", "continued question"),
		lineageQueuedCommandLine("2026-01-01T11:00:02Z", "fork-2222", "queued in fork"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_02", "continued answer", 7),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", origContent,
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	var prompts []string
	for _, m := range results[0].Messages {
		prompts = append(prompts, m.Content)
	}
	assert.Contains(t, prompts, "queued in fork")
	assert.Contains(t, prompts, "continued question")
	assert.NotContains(t, prompts, "first question")
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	// The fork-own enqueue record written before the replayed chain
	// survives the trim: its spawn timestamp is the session start.
	wantStart := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	assert.True(t, results[0].Session.StartedAt.Equal(wantStart),
		"StartedAt = %v", results[0].Session.StartedAt)

	// The original still splices its own queued command.
	origResults, _, err := claudeParseFile(t.Context(),
		filepath.Join(filepath.Dir(forkPath), "orig-1111.jsonl"),
		"my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, origResults, 1)
	var origPrompts []string
	for _, m := range origResults[0].Messages {
		origPrompts = append(origPrompts, m.Content)
	}
	assert.Contains(t, origPrompts, "queued in original")
}

func TestClaudeUploadParseIgnoresSiblingLineage(t *testing.T) {
	t.Parallel()
	// Uploaded transcripts are parsed under a user-chosen project and
	// must never trim against whatever directory they landed in.
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, err := parseClaudeSession(forkPath, "my_app", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 4)
}

func TestClaudeProviderParseTrimsBackgroundFork(t *testing.T) {
	t.Parallel()
	// End-to-end through the local provider: project-level sources
	// resolve sibling lineage.
	root := t.TempDir()
	projDir := filepath.Join(root, "-home-user-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "orig-1111.jsonl"),
		[]byte(lineageOriginalContent()), 0o644))
	forkPath := filepath.Join(projDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(lineageForkContent()), 0o644))

	provider, ok := NewProvider(AgentClaude, ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	})
	require.True(t, ok)

	sources := newClaudeSourceSet([]string{root})
	source, ok := sources.sourceRef(root, forkPath)
	require.True(t, ok)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func TestClaudeBackgroundForkIncrementalAppendContinuesFromTrim(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 2)

	info, err := os.Stat(forkPath)
	require.NoError(t, err)
	offset := info.Size()

	appended := lineageUserLine("u9", "a2", "2026-01-01T12:00:00Z", "fork-2222", "bg", "appended turn") + "\n"
	f, err := os.OpenFile(forkPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Stored identity mirrors what the engine persists from the full
	// parse; without it the identity-fill fallback escalates every
	// bg-marked append to a full parse.
	msgs, _, _, _, err := claudeParseSessionFrom(t.Context(), forkPath, offset, claudeIncrementalScan{
		startOrdinal:  2,
		lastEntryUUID: "a2",
		stored:        claudeStoredIdentity{sessionKind: "bg"},
	})
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "appended turn", msgs[0].Content)
	// Ordinals continue from the trimmed message count, not the raw
	// replayed line count.
	assert.Equal(t, 2, msgs[0].Ordinal)
}

func TestClaudeLineageSniffCacheInvalidatedBySameSizeRewrite(t *testing.T) {
	t.Parallel()
	// The sniff memo keys entries by size and mtime. A same-length
	// in-place rewrite with the original mtime restored must not be
	// served from the stale entry: the re-parse has to observe the
	// new head (bg stamp and root uuid) or fork siblings are omitted
	// or misresolved. Each row proves one observable direction
	// through a full parse.
	origContent := lineageOriginalContent()
	forkContent := lineageForkContent()
	origAltRoot := strings.ReplaceAll(origContent, `"u1"`, `"z9"`)
	forkNotBG := strings.ReplaceAll(
		forkContent, `"sessionKind":"bg"`, `"sessionKind":"fg"`)

	tests := []struct {
		name       string
		warmOrig   string
		warmFork   string
		warmParent string
		rewrite    struct{ target, content string }
		wantParent string
		wantFirst  string
		wantMsgs   int
	}{
		{
			name:       "fork head rewritten without bg stamp",
			warmOrig:   origContent,
			warmFork:   forkContent,
			warmParent: "orig-1111",
			rewrite:    struct{ target, content string }{"fork", forkNotBG},
			// The fork is no longer bg-marked: no trim, no link.
			wantParent: "",
			wantFirst:  "first question",
			wantMsgs:   4,
		},
		{
			name:       "sibling head rewritten to the fork root",
			warmOrig:   origAltRoot,
			warmFork:   forkContent,
			warmParent: "",
			rewrite:    struct{ target, content string }{"orig", origContent},
			// The rewritten sibling now qualifies: the fork trims
			// against it instead of keeping the duplicated replay.
			wantParent: "orig-1111",
			wantFirst:  "continued question",
			wantMsgs:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			origPath, forkPath := writeLineageFixture(t,
				"orig-1111.jsonl", tt.warmOrig,
				"fork-2222.jsonl", tt.warmFork,
			)

			// Warm the memo and prove the warm-phase lineage state,
			// so a stale hit has a wrong decision to serve.
			warm, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, warm, 1)
			assert.Equal(t, tt.warmParent, warm[0].Session.ParentSessionID)

			target := origPath
			if tt.rewrite.target == "fork" {
				target = forkPath
			}
			info, err := os.Stat(target)
			require.NoError(t, err)
			beforeChangeTime, changeTimeOK := codexIndexChangeTime(target, info)
			require.Len(t, tt.rewrite.content, int(info.Size()))
			require.NoError(t, os.WriteFile(target, []byte(tt.rewrite.content), 0o644))
			require.NoError(t, os.Chtimes(target, info.ModTime(), info.ModTime()))
			if changeTimeOK {
				// Rapid rewrites can share a filesystem timestamp tick.
				// Establish the changed ctime that invalidates the memo
				// while keeping size and mtime unchanged.
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					require.NoError(c, os.Chtimes(target, info.ModTime(), info.ModTime()))
					current, err := os.Stat(target)
					require.NoError(c, err)
					changeTime, ok := codexIndexChangeTime(target, current)
					require.True(c, ok)
					assert.NotEqual(c, beforeChangeTime, changeTime)
				}, 2*time.Second, time.Millisecond)
			}
			restored, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, info.ModTime().UnixNano(), restored.ModTime().UnixNano())

			// The fork's lineage resolution is the observable: it is
			// what consumes the rewritten head's sniff.
			results, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.wantParent, results[0].Session.ParentSessionID)
			require.Len(t, results[0].Messages, tt.wantMsgs)
			assert.Equal(t, tt.wantFirst, firstMessageContent(results[0].Messages))
		})
	}
}

// Model a prior observation whose filesystem metadata collides with a newer
// same-size head. The full parser must validate bytes before using that memo.
func TestClaudeLineageSniffCacheRejectsStaleHeadWithMatchingMetadata(t *testing.T) {
	t.Parallel()
	original := lineageOriginalContent()
	origPath, forkPath := writeLineageFixture(t, "orig-1111.jsonl", original, "fork-2222.jsonl", lineageForkContent())
	warm, _, err := claudeParseFile(t.Context(), forkPath, "my_app", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, warm, 1)
	require.Equal(t, "orig-1111", warm[0].Session.ParentSessionID)
	// This is the memo a previous z9 head can leave when stat metadata has
	// coarse resolution. Retain all actual observed cache metadata.
	prior := strings.ReplaceAll(original, `"u1"`, `"z9"`)
	require.Len(t, prior, len(original))
	claudeSniffMu.Lock()
	cached, ok := claudeSniffCache[origPath]
	cached.headSHA = sha256.Sum256([]byte(prior))
	cached.sniff.rootUUID = "z9"
	claudeSniffCache[origPath] = cached
	claudeSniffMu.Unlock()
	require.True(t, ok, "full parse must warm the original's head")
	results, _, err := claudeParseFile(t.Context(), forkPath, "my_app", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", firstMessageContent(results[0].Messages))
}

func BenchmarkClaudeLineageSniffCacheHit(b *testing.B) {
	path := filepath.Join(b.TempDir(), "session.jsonl")
	content := lineageOriginalContent() + strings.Repeat(" ", 64<<10)
	require.NoError(b, os.WriteFile(path, []byte(content), 0o600))
	warm, err := claudeSniffHead(b.Context(), path)
	require.NoError(b, err)
	require.True(b, warm.ok)
	b.ResetTimer()
	for b.Loop() {
		sniff, err := claudeSniffHead(b.Context(), path)
		if err != nil || !sniff.ok {
			require.FailNow(b, fmt.Sprint("sniff cache lost the transcript root", err))
		}
	}
}

func TestClaudeLineageSniffGivesUpAfterBoundedPreamble(t *testing.T) {
	t.Parallel()
	// A fork whose bg root sits past the sniff bound fails open: the
	// resolver must not scan unbounded preamble looking for a chain
	// root.
	var preamble []string
	for i := range 400 {
		preamble = append(preamble,
			fmt.Sprintf(`{"type":"summary","summary":"noise %d","leafUuid":"leaf-%d"}`, i, i))
	}
	forkLines := append([]string(nil), preamble...)
	forkLines = append(forkLines,
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
	)
	forkContent := strings.Join(forkLines, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Equal(t, "first question", firstMessageContent(results[0].Messages))
}

// lineageDerivedFromLine mirrors the derived-from record Claude Code
// writes ahead of a forked transcript's replayed chain. Each link is a
// "via:id" pair; earlier links are inherited from the original.
func lineageDerivedFromLine(sessionID string, links ...string) string {
	var sessions []string
	for _, link := range links {
		via, id, _ := strings.Cut(link, ":")
		sessions = append(sessions, fmt.Sprintf(
			`{"type":"claude_code_session","id":%q,"via":%q}`, id, via))
	}
	return fmt.Sprintf(
		`{"type":"derived-from","v":1,"sessionId":%q,"sessions":[%s]}`,
		sessionID, strings.Join(sessions, ","),
	)
}

// compactedOriginalContent is an original whose conversation was
// compacted: the chain restarts at a new root c1 that carries no
// parentUuid, after the pre-compaction turns.
func compactedOriginalContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
		lineageUserLine("c1", "", "2026-01-01T10:30:00Z", "orig-1111", "", "compacted summary"),
		lineageAssistantLine("a2", "c1", "2026-01-01T10:30:05Z", "orig-1111", "", "msg_02", "post-compaction answer", 5),
		lineageUserLine("u9", "a2", "2026-01-01T12:00:00Z", "orig-1111", "", "original kept going"),
	}, "\n") + "\n"
}

// compactedForkContent backgrounds the compacted original after a2:
// the fork replays the post-compaction chain, whose root c1 is not the
// original's root, so sibling election finds no ancestor.
func compactedForkContent(derivedFrom ...string) string {
	lines := append([]string(nil), derivedFrom...)
	lines = append(lines,
		lineageUserLine("c1", "", "2026-01-01T10:30:00Z", "fork-2222", "bg", "compacted summary"),
		lineageAssistantLine("a2", "c1", "2026-01-01T10:30:05Z", "fork-2222", "bg", "msg_02", "post-compaction answer", 5),
		lineageUserLine("u3", "a2", "2026-01-01T11:00:00Z", "fork-2222", "bg", "fork question"),
		lineageAssistantLine("a3", "u3", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "fork answer", 7),
	)
	return strings.Join(lines, "\n") + "\n"
}

func TestClaudeRecordedForkAfterCompactionTrimsAndLinksParent(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", compactedOriginalContent(),
		"fork-2222.jsonl", compactedForkContent(
			lineageDerivedFromLine("fork-2222", "fork:orig-1111"),
		),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	sess := results[0].Session
	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "fork question", msgs[0].Content)
	assert.Equal(t, "fork answer", msgs[1].Content)
}

func TestClaudeRecordedForkWithoutBackgroundStampLinksNearestParent(t *testing.T) {
	t.Parallel()
	// A non-bg fork carries no stamp for sibling election to anchor on,
	// and inherits its original's own fork link ahead of the new one.
	fork := strings.ReplaceAll(lineageForkContent(), `"sessionKind":"bg",`, "")
	fork = lineageDerivedFromLine("fork-2222",
		"subprocess:launcher-0000", "fork:grand-0000", "fork:orig-1111",
		"subprocess:launcher-0000",
	) + "\n" + fork
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", fork,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)
}

func TestClaudeRecordedForkWithoutParentTranscriptLinksUntrimmed(t *testing.T) {
	t.Parallel()
	// Without the parent transcript the replayed turns exist nowhere
	// else in the archive, so they stay; the recorded link still holds.
	dir := t.TempDir()
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	fork := lineageDerivedFromLine("fork-2222", "fork:orig-1111") + "\n" + lineageForkContent()
	require.NoError(t, os.WriteFile(forkPath, []byte(fork), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	assert.Len(t, results[0].Messages, 4)
}

func TestClaudeDerivedFromWithoutForkLinkKeepsSiblingBehavior(t *testing.T) {
	t.Parallel()
	newer := strings.Replace(
		lineageDerivedFromLine("fork-2222", "fork:other-9999"), `"v":1`, `"v":2`, 1)
	for name, record := range map[string]string{
		"subprocess":    lineageDerivedFromLine("fork-2222", "subprocess:other-9999"),
		"compact":       lineageDerivedFromLine("fork-2222", "compact:fork-2222"),
		"resume":        lineageDerivedFromLine("fork-2222", "resume:fork-2222"),
		"newer version": newer,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, forkPath := writeLineageFixture(t,
				"orig-1111.jsonl", compactedOriginalContent(),
				"fork-2222.jsonl", compactedForkContent(record),
			)
			require.NoError(t, os.WriteFile(
				filepath.Join(filepath.Dir(forkPath), "other-9999.jsonl"),
				[]byte(compactedOriginalContent()), 0o644))

			results, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, results[0].Session.ParentSessionID)
			assert.Len(t, results[0].Messages, 4)
		})
	}
}

func TestClaudeRecordedForkFindsParentInAnotherProjectDir(t *testing.T) {
	t.Parallel()
	// A fork started from a worktree lands in that worktree's project
	// directory, apart from the original's.
	root := t.TempDir()
	origDir := filepath.Join(root, "-home-user-proj")
	forkDir := filepath.Join(root, "-home-user-proj-worktree")
	require.NoError(t, os.MkdirAll(origDir, 0o755))
	require.NoError(t, os.MkdirAll(forkDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(origDir, "orig-1111.jsonl"),
		[]byte(compactedOriginalContent()), 0o644))
	forkPath := filepath.Join(forkDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(compactedForkContent(
		lineageDerivedFromLine("fork-2222", "fork:orig-1111"),
	)), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "fork question", results[0].Messages[0].Content)
}

func TestClaudeDerivedFromClearAfterForkIsUnrelated(t *testing.T) {
	t.Parallel()
	// /clear in a forked session starts unrelated work that inherits
	// the fork's provenance; it must not join the original's chain.
	cleared := strings.Join([]string{
		lineageDerivedFromLine("clear-3333",
			"fork:orig-1111", "subprocess:launcher-0000", "clear:fork-2222"),
		lineageUserLine("n1", "", "2026-01-01T12:00:00Z", "clear-3333", "", "new topic"),
		lineageAssistantLine("n2", "n1", "2026-01-01T12:00:05Z", "clear-3333", "", "msg_n", "new answer", 3),
	}, "\n") + "\n"
	_, clearedPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"clear-3333.jsonl", cleared,
	)

	results, _, err := claudeParseFile(t.Context(),
		clearedPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Len(t, results[0].Messages, 2)
}

func TestClaudeBackgroundForkIgnoresRecordedDescendant(t *testing.T) {
	t.Parallel()
	// An older background fork carries no record; newer forks of it,
	// and forks of those, record their parents and hold all of its
	// entries. Electing a descendant would drop the background fork's
	// turns from both.
	origPath, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)
	child := strings.ReplaceAll(lineageForkContent(), "fork-2222", "child-3333")
	child = strings.ReplaceAll(child, `"sessionKind":"bg",`, "")
	child = lineageDerivedFromLine("child-3333", "fork:fork-2222") + "\n" + child +
		lineageUserLine("u3", "a2", "2026-01-01T12:00:00Z", "child-3333", "", "child question") + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(origPath), "child-3333.jsonl"), []byte(child), 0o644))
	grandchild := strings.ReplaceAll(child, "child-3333", "grand-4444")
	grandchild = strings.Replace(grandchild,
		lineageDerivedFromLine("grand-4444", "fork:fork-2222"),
		lineageDerivedFromLine("grand-4444", "fork:fork-2222", "fork:child-3333"), 1)
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(origPath), "grand-4444.jsonl"), []byte(grandchild), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)

	siblings, err := claudeLineageCaptureSiblings(t.Context(), forkPath)
	require.NoError(t, err)
	assert.Equal(t, []string{origPath}, siblings)
}

func TestClaudeLaunchedChildListsLauncher(t *testing.T) {
	t.Parallel()
	record := `{"type":"derived-from","v":%d,"sessions":[{"id":"launcher","via":"subprocess","started":"%s"}]}` + "\n"
	forkRecord := `{"type":"derived-from","v":1,"sessions":[{"id":"parent","via":"fork"},{"id":"launcher","via":"subprocess","started":"child"}]}` + "\n"
	project := claudeParseOptions{siblingLineage: true}
	upload := claudeParseOptions{recordedLineage: true}
	copied := lineageUserLine("c0", "", "2026-01-01T09:00:00Z", "child", "", "copied prompt")
	for _, tt := range []struct {
		name, prefix, launcher, parent, forkedFrom string
		opts                                       claudeParseOptions
	}{
		{"leading record", fmt.Sprintf(record, 1, "child"), "launcher", "", "", project},
		{"another session's record", fmt.Sprintf(record, 1, "other"), "", "", "", project},
		{"unsupported version", fmt.Sprintf(record, 2, "child"), "", "", "", project},
		{"launcher overrides the marked parent", fmt.Sprintf(record, 1, "child") +
			markedForkLine(copied, "parent") + "\n", "launcher", "c0", "parent", project},
		{"uploaded launched fork", forkRecord + copied + "\n", "launcher", "c0", "parent", upload},
		{"fork of a fork names the nearer source", forkRecord +
			markedForkLine(copied, "older") + "\n", "launcher", "c0", "parent", project},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := writeLineageFile(t, "child.jsonl", tt.prefix+lineageUserLine("u1", tt.parent, "2026-01-01T10:00:00Z", "child", "", "hello")+"\n")
			results, _, err := claudeParseFile(t.Context(), path, "project", "local", tt.opts)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.launcher, results[0].Session.ParentSessionID)
			assert.Equal(t, tt.launcher != "", results[0].Session.RelationshipType == RelSubagent)
			assert.Equal(t, tt.forkedFrom, results[0].Session.ForkedFromSessionID)
		})
	}
}

func originUserLine(uuid, parentUUID, ts, origin, content string) string {
	line := lineageUserLine(uuid, parentUUID, ts, "c", "", content)
	return strings.Replace(line, `"message"`, fmt.Sprintf(`"origin":{"kind":%q},"message"`, origin), 1)
}

// markedForkLine adds the forkedFrom marker Claude Code writes on rows a fork
// copies from its parent.
func markedForkLine(line, parent string) string {
	return claudeSessionIDField.ReplaceAllString(line, `${0},"forkedFrom":{"sessionId":"`+parent+`"}`)
}

var claudeSessionIDField = regexp.MustCompile(`"sessionId":"[^"]*"`)

// locatedUserLine gives a user row the cwd and git branch Claude Code records.
func locatedUserLine(line, cwd, branch string) string {
	return strings.Replace(line, `"type":"user"`, fmt.Sprintf(`"type":"user","cwd":%q,"gitBranch":%q`, cwd, branch), 1)
}

func ownLines(results []ParseResult) []string {
	var own []string
	for _, m := range results[0].Messages {
		own = append(own, m.Content)
	}
	return own
}

func TestClaudeMarkedForkDropsCopiedLeadIn(t *testing.T) {
	t.Parallel()
	hiddenMeta := `{"type":"user","uuid":"meta1","parentUuid":"a1","timestamp":"2026-01-01T10:00:08Z","sessionId":"c","isMeta":true,"message":{"content":"metadata"}}`
	copiedPrompt := locatedUserLine(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "copied prompt"), "/work/parent", "parent-branch")
	copied := []string{
		markedForkLine(copiedPrompt, "parent"),
		markedForkLine(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "copied answer", 3), "parent"),
		markedForkLine(hiddenMeta, "parent"),
	}
	ownAnswer := lineageAssistantLine("a3", "meta1", "2026-01-01T10:00:10Z", "c", "", "m3", "own answer", 4)
	ownPrompt := func(parent string) string {
		return locatedUserLine(lineageUserLine("u3", parent, "2026-01-01T11:00:00Z", "c", "", "own prompt"), "/work/fork", "fork-branch")
	}
	for _, tt := range []struct {
		name  string
		lines []string
		own   []string
		// Set for the case whose own prompt carries a cwd and branch.
		located bool
	}{
		{"own prompt", append(slices.Clone(copied), ownPrompt("meta1")), []string{"own prompt"}, true},
		{"own assistant row before the first own prompt stays", append(slices.Clone(copied), ownAnswer, ownPrompt("a3")), []string{"own answer", "own prompt"}, false},
		{"queued prompt ends the copy", append(slices.Clone(copied), lineageQueuedCommandLine("2026-01-01T10:30:00Z", "c", "queued prompt")), []string{"queued prompt"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// No parent transcript sits beside the fork.
			path := writeLineageFile(t, "c.jsonl", strings.Join(tt.lines, "\n")+"\n")
			results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
			require.NoError(t, err)
			require.Len(t, results, 1)
			session := results[0].Session
			assert.Equal(t, "parent", session.ParentSessionID)
			assert.Equal(t, RelContinuation, session.RelationshipType)
			assert.Equal(t, tt.own, ownLines(results))
			assert.Equal(t, tt.own[len(tt.own)-1], session.FirstMessage)
			if tt.located {
				assert.Equal(t, "/work/fork", session.Cwd)
				assert.Equal(t, "fork-branch", session.GitBranch)
				assert.Equal(t, time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), session.StartedAt)
			}
		})
	}
}

type forkLocation struct {
	cwd, branch string
	startedAt   time.Time
}

func TestClaudeMarkedForkKeepsBranchesOffCopiedAncestors(t *testing.T) {
	t.Parallel()
	prompt := markedForkLine(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "copied prompt"), "parent")
	answer := markedForkLine(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "copied answer", 1), "parent")
	followUp := markedForkLine(lineageUserLine("u2", "a1", "2026-01-01T10:01:00Z", "c", "", "copied follow-up"), "parent")
	reply := markedForkLine(lineageAssistantLine("a2", "u2", "2026-01-01T10:01:05Z", "c", "", "m2", "copied reply", 1), "parent")
	summary := locatedUserLine(lineageUserLine("s1", "", "2026-01-01T10:00:00Z", "c", "", "copied summary"), "/work/parent", "parent-branch")
	summary = strings.Replace(summary, `"type":"user"`, `"type":"user","isCompactSummary":true`, 1)
	var weightLines []string
	weightParent := ""
	for i := 1; i <= 5; i++ {
		u, a := fmt.Sprintf("u%d", i), fmt.Sprintf("a%d", i)
		weightLines = append(weightLines,
			markedForkLine(lineageUserLine(u, weightParent, fmt.Sprintf("2026-01-01T10:0%d:00Z", i), "c", "", "copied prompt "+u), "parent"),
			markedForkLine(lineageAssistantLine(a, u, fmt.Sprintf("2026-01-01T10:0%d:05Z", i), "c", "", "m"+a, "copied answer "+a, 1), "parent"),
		)
		weightParent = a
	}
	weightLines = append(weightLines,
		lineageUserLine("x1", "a1", "2026-02-01T10:00:00Z", "c", "", "branch early"),
		lineageUserLine("y1", "a5", "2026-02-01T10:01:00Z", "c", "", "branch late"),
	)
	for _, tt := range []struct {
		name   string
		lines  []string
		copied []string
		own    []string
		// across reads every result: both branches survive as separate results.
		across bool
		// A case that sets fork also checks the session's own location.
		fork *forkLocation
	}{
		{"branches off different ancestors", []string{
			prompt, answer, followUp, reply,
			lineageUserLine("x1", "a1", "2026-01-01T10:02:00Z", "c", "", "branch early"),
			lineageUserLine("y1", "a2", "2026-01-01T10:03:00Z", "c", "", "branch late"),
		}, []string{"copied prompt", "copied answer", "copied follow-up", "copied reply"}, []string{"branch early"}, false, nil},
		// Four copied prompts sit between the two attachment points, so the
		// early branch's sibling subtree stays above the retry threshold.
		{"copied turns keep branch weight", weightLines, []string{"copied prompt u1"}, []string{"branch early", "branch late"}, true, nil},
		{"copied channel prompt", []string{
			markedForkLine(originUserLine("u1", "", "2026-01-01T10:00:00Z", "channel", "copied prompt"), "parent"),
			answer,
			lineageUserLine("u3", "a1", "2026-01-01T10:02:00Z", "c", "", "branch one"),
			lineageUserLine("u4", "a1", "2026-01-01T10:03:00Z", "c", "", "branch two"),
		}, []string{"copied prompt", "copied answer"}, []string{"branch two"}, false, nil},
		{
			"copied summary root",
			[]string{
				markedForkLine(summary, "parent"),
				markedForkLine(lineageAssistantLine("a1", "s1", "2026-01-01T10:00:05Z", "c", "", "m1", "copied answer", 1), "parent"),
				locatedUserLine(lineageUserLine("u3", "a1", "2026-02-01T10:00:00Z", "c", "", "branch one"), "/work/fork", "fork-branch"),
				locatedUserLine(lineageUserLine("u4", "a1", "2026-02-01T10:00:00Z", "c", "", "branch two"), "/work/fork", "fork-branch"),
			},
			[]string{"copied summary", "copied answer"},
			[]string{"branch two"},
			false,
			&forkLocation{"/work/fork", "fork-branch", time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := writeLineageFile(t, "c.jsonl", strings.Join(tt.lines, "\n")+"\n")
			results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{recordedLineage: true})
			require.NoError(t, err)
			require.NotEmpty(t, results)
			if tt.across {
				var all []string
				for _, r := range results {
					for _, m := range r.Messages {
						all = append(all, m.Content)
					}
				}
				for _, want := range tt.own {
					assert.Contains(t, all, want)
				}
				for _, copied := range tt.copied {
					assert.NotContains(t, all, copied)
				}
				return
			}
			own := ownLines(results)
			for _, copied := range tt.copied {
				assert.NotContains(t, own, copied)
			}
			// The DAG still picks one branch, as in an unmarked transcript.
			assert.Equal(t, tt.own, own)
			// A hidden copied prompt is not counted as the fork's own.
			assert.Equal(t, len(tt.own), results[0].Session.UserMessageCount)
			if tt.fork != nil {
				session := results[0].Session
				assert.Equal(t, tt.fork.cwd, session.Cwd)
				assert.Equal(t, tt.fork.cwd, session.StartCwd)
				assert.Equal(t, tt.fork.branch, session.GitBranch)
				assert.Equal(t, tt.fork.startedAt, session.StartedAt)
			}
		})
	}
}

func TestClaudeMarkedForkWithOnlyCopiedRowsStaysDAGChecked(t *testing.T) {
	t.Parallel()
	copied := []string{
		markedForkLine(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "copied prompt"), "parent"),
		markedForkLine(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "copied answer", 1), "parent"),
	}
	queued := lineageQueuedCommandLine("2026-02-01T10:00:00Z", "c", "queued prompt")
	path := writeLineageFile(t, "c.jsonl", strings.Join(append(copied, queued), "\n")+"\n")
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{recordedLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	session := results[0].Session
	require.NotNil(t, session.ClaudeLinearParse)
	assert.False(t, *session.ClaudeLinearParse, "a later branch off a copied ancestor must still reach fork detection")

	info, err := os.Stat(path)
	require.NoError(t, err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(
		lineageUserLine("x1", "a1", "2026-02-01T10:01:00Z", "c", "", "branch one") + "\n" +
			lineageUserLine("x2", "a1", "2026-02-01T10:02:00Z", "c", "", "branch two") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, _, _, _, err = claudeParseSessionFrom(t.Context(), path, info.Size(), claudeIncrementalScan{
		startOrdinal:      1,
		storedLinearParse: session.ClaudeLinearParse,
	})
	require.ErrorIs(t, err, ErrDAGDetected)
}

func TestClaudeMarkedForkKeepsRowsWhenCopyIsUnprovable(t *testing.T) {
	t.Parallel()
	// The first uuid line is unmarked, so no leading run is provably a copy.
	path := writeLineageFile(t, "c.jsonl", strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "first"),
		markedForkLine(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "answer", 1), "parent"),
		lineageUserLine("u2", "a1", "2026-01-01T10:01:00Z", "c", "", "second"),
	}, "\n")+"\n")
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.NotEmpty(t, results)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Contains(t, ownLines(results), "first")
}

func TestClaudeMarkedForkOfForkLinksNearestParent(t *testing.T) {
	t.Parallel()
	path := writeLineageFile(t, "c.jsonl", strings.Join([]string{
		markedForkLine(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "grandparent prompt"), "grandparent"),
		markedForkLine(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "grandparent answer", 1), "grandparent"),
		markedForkLine(lineageUserLine("u2", "a1", "2026-01-01T10:01:00Z", "c", "", "parent prompt"), "parent"),
		lineageUserLine("u3", "u2", "2026-01-01T10:02:00Z", "c", "", "own prompt"),
	}, "\n")+"\n")
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "parent", results[0].Session.ParentSessionID)
	assert.Equal(t, []string{"own prompt"}, ownLines(results))
}

func TestClaudeLaunchedChildKeepsInFileForksDelegated(t *testing.T) {
	t.Parallel()
	derived := `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"c"}]}` + "\n"
	lines := []string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "root"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:01Z", "c", "", "m1", "answer", 1),
	}
	// A first branch long enough to stay a fork rather than a retry.
	parent := "a1"
	for i := 2; i <= 5; i++ {
		u, a := fmt.Sprintf("bu%d", i), fmt.Sprintf("ba%d", i)
		lines = append(lines,
			lineageUserLine(u, parent, fmt.Sprintf("2026-01-01T10:01:0%dZ", i), "c", "", "first branch "+u),
			lineageAssistantLine(a, u, fmt.Sprintf("2026-01-01T10:01:1%dZ", i), "c", "", "m"+a, "reply", 1),
		)
		parent = a
	}
	lines = append(lines, lineageUserLine("fu", "a1", "2026-01-01T10:05:00Z", "c", "", "second branch"))
	path := writeLineageFile(t, "c.jsonl", derived+strings.Join(lines, "\n")+"\n")
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{recordedLineage: true})
	require.NoError(t, err)
	require.Greater(t, len(results), 1)
	for _, r := range results {
		assert.Equal(t, RelSubagent, r.Session.RelationshipType, r.Session.ID)
	}
}

func lineageSystemLine(uuid, parentUUID, ts, sessionID string) string {
	return fmt.Sprintf(
		`{"type":"system","uuid":%q,"parentUuid":%q,"timestamp":%q,"sessionId":%q,"sessionKind":"bg","subtype":"informational","content":"note"}`,
		uuid, parentUUID, ts, sessionID,
	)
}

func parseLineageFork(t *testing.T, dir, name string) ParseResult {
	t.Helper()
	results, excluded, err := claudeParseFile(t.Context(),
		filepath.Join(dir, name), "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	return results[0]
}

func writeLineageDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	return dir
}

func TestClaudeBackgroundForksWithoutOriginalKeepSharedPrefix(t *testing.T) {
	t.Parallel()
	// The original transcript is gone and each fork adds its own turns
	// after the shared opening. Neither fork is the other's ancestor, so
	// each keeps every message and names no parent.
	files := map[string]string{}
	names := []string{"fork-2222", "fork-3333", "fork-4444"}
	for i, id := range names {
		tag := fmt.Sprintf("tail%d", i)
		files[id+".jsonl"] = strings.Join([]string{
			lineageUserLine("u1", "", "2026-01-01T10:00:00Z", id, "bg", "first question"),
			lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", id, "bg", "msg_01", "first answer", 20),
			lineageUserLine("u-"+tag, "a1", "2026-01-01T12:00:00Z", id, "bg", "question "+tag),
			lineageAssistantLine("a-"+tag, "u-"+tag, "2026-01-01T12:00:05Z", id, "bg", "msg_"+tag, "answer "+tag, 5),
		}, "\n") + "\n"
	}
	dir := writeLineageDir(t, files)
	for _, id := range names {
		res := parseLineageFork(t, dir, id+".jsonl")
		require.Len(t, res.Messages, 4, id)
		assert.Equal(t, "first question", res.Messages[0].Content, id)
		assert.Empty(t, res.Session.ParentSessionID, id)
		assert.Equal(t, RelNone, res.Session.RelationshipType, id)
	}

	// Two forks only, matching the reported pair.
	delete(files, "fork-4444.jsonl")
	dir = writeLineageDir(t, files)
	for _, id := range names[:2] {
		res := parseLineageFork(t, dir, id+".jsonl")
		require.Len(t, res.Messages, 4, id)
		assert.Equal(t, "first question", res.Messages[0].Content, id)
		assert.Empty(t, res.Session.ParentSessionID, id)
		assert.Equal(t, RelNone, res.Session.RelationshipType, id)
	}
}

func TestClaudeBackgroundForksWithInterleavedRecordsFailOpen(t *testing.T) {
	t.Parallel()
	// y is a uuid-bearing non-chain record. Forks [r,a,b,y,x] and
	// [r,a,y,b,z] hold the same leading uuids in a different order, so
	// neither replays the other.
	const left, right = "left-1111", "right-2222"
	mk := func(id string, order []string, tail string) string {
		lines := []string{
			lineageUserLine("u1", "", "2026-01-01T10:00:00Z", id, "bg", "first question"),
			lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", id, "bg", "msg_01", "first answer", 20),
		}
		for _, o := range order {
			if o == "sys1" {
				lines = append(lines, lineageSystemLine("sys1", "a1", "2026-01-01T10:30:00Z", id))
			} else {
				lines = append(lines, lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", id, "bg", "continued question"))
			}
		}
		lines = append(lines, lineageAssistantLine("a-"+tail, "u2", "2026-01-01T12:00:00Z", id, "bg", "msg_"+tail, "answer "+tail, 5))
		return strings.Join(lines, "\n") + "\n"
	}
	dir := writeLineageDir(t, map[string]string{
		left + ".jsonl":  mk(left, []string{"u2", "sys1"}, "x"),
		right + ".jsonl": mk(right, []string{"sys1", "u2"}, "z"),
	})
	for _, id := range []string{left, right} {
		res := parseLineageFork(t, dir, id+".jsonl")
		assert.Empty(t, res.Session.ParentSessionID, id)
		assert.Equal(t, RelNone, res.Session.RelationshipType, id)
		assert.Equal(t, "first question", res.Messages[0].Content, id)
		assert.Equal(t, 4, res.Session.MessageCount, id)
	}

	// Fork [r,a,b,x] against candidate [r,a,y,b,z].
	const fork = "fork-3333"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", fork, "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", fork, "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", fork, "bg", "continued question"),
		lineageAssistantLine("a-x", "u2", "2026-01-01T12:00:00Z", fork, "bg", "msg_x", "answer x", 5),
	}, "\n") + "\n"
	dir = writeLineageDir(t, map[string]string{
		right + ".jsonl": mk(right, []string{"sys1", "u2"}, "z"),
		fork + ".jsonl":  forkContent,
	})
	res := parseLineageFork(t, dir, fork+".jsonl")
	assert.Empty(t, res.Session.ParentSessionID)
	assert.Equal(t, 4, res.Session.MessageCount)
	res = parseLineageFork(t, dir, right+".jsonl")
	assert.Empty(t, res.Session.ParentSessionID)
	assert.Equal(t, 4, res.Session.MessageCount)
}

func TestClaudeBackgroundForkAncestorWithUnreplayedTailFailsOpen(t *testing.T) {
	t.Parallel()
	// The bg ancestor [r,a,b,c] kept going after the fork point, so the
	// fork [r,a,b,x] never replayed c. Content can't show the fork
	// descends from it: the fork keeps its shared opening, no parent.
	const anc, fork = "anc-1111", "fork-2222"
	ancContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", anc, "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", anc, "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", anc, "bg", "continued question"),
		lineageAssistantLine("a-c", "u2", "2026-01-01T11:30:00Z", anc, "bg", "msg_c", "answer c", 5),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", fork, "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", fork, "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", fork, "bg", "continued question"),
		lineageAssistantLine("a-x", "u2", "2026-01-01T12:00:00Z", fork, "bg", "msg_x", "answer x", 5),
	}, "\n") + "\n"
	dir := writeLineageDir(t, map[string]string{
		anc + ".jsonl":  ancContent,
		fork + ".jsonl": forkContent,
	})
	res := parseLineageFork(t, dir, fork+".jsonl")
	assert.Empty(t, res.Session.ParentSessionID)
	assert.Equal(t, RelNone, res.Session.RelationshipType)
	assert.Equal(t, 4, res.Session.MessageCount)
	assert.Equal(t, "first question", res.Messages[0].Content)
}
