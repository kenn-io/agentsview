package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexProviderSourceMethods(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	sourcePath := writeCodexProviderSession(t, root, uuid, "Rename me")
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Renamed title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
	), 0o644))
	newer := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(indexPath, newer, newer))

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl", "*.jsonl.zst"}, plan.Roots[0].IncludeGlobs)
	assert.Equal(t, base, plan.Roots[1].Path)
	assert.False(t, plan.Roots[1].Recursive)
	assert.Equal(t, []string{parser.CodexSessionIndexFilename}, plan.Roots[1].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	source := discovered[0]
	assert.Equal(t, parser.AgentCodex, source.Provider)
	assert.Equal(t, sourcePath, source.DisplayPath)
	assert.Equal(t, sourcePath, source.FingerprintKey)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~codex:" + uuid,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	for _, path := range []string{sourcePath, indexPath} {
		changed, err := provider.SourcesForChangedPath(
			t.Context(),
			parser.ChangedPathRequest{Path: path, EventKind: "write"},
		)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, sourcePath, changed[0].DisplayPath)
	}

	info, err := os.Stat(sourcePath)
	require.NoError(t, err)
	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
	assert.Equal(t, info.Size(), fingerprint.Size)
	assert.Equal(t, newer.UnixNano(), fingerprint.MTimeNS)
	wantInode, wantDevice := parser.SourceFileIdentityForPath(sourcePath, info)
	assert.Equal(t, wantInode, fingerprint.Inode)
	assert.Equal(t, wantDevice, fingerprint.Device)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      found,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "codex:"+uuid, result.Result.Session.ID)
	assert.Equal(t, parser.AgentCodex, result.Result.Session.Agent)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, "api", result.Result.Session.Project)
	assert.Equal(t, "Renamed title", result.Result.Session.SessionName)
	assert.Equal(t, fingerprint.Hash, result.Result.Session.File.Hash)
	assert.Len(t, result.Result.Messages, 1)
}

func TestCodexProviderUnresolvedParentNeedsRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "child-turn", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "child task", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "child answer", testkit.TimeEarlyS5),
	)
	writeCodexProviderSessionContent(t, root, childID, content)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, childID)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})

	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionNeedsRetry, result.DataVersion)
	assert.Contains(t, result.RetryReason, "forked from")
	require.Len(t, result.Result.Messages, 2)
	assert.Equal(t, "child task", result.Result.Messages[0].Content)
	assert.Equal(t, "child answer", result.Result.Messages[1].Content)
}

func TestCodexProviderTurnlessParentResolvesWithoutRetry(t *testing.T) {
	// Codex Desktop writes a rollout when a thread opens; forking before the
	// first prompt produces a parent holding only session_meta and settings
	// events. Such a parent is present and fully readable, so the fork must
	// parse as current instead of being marked for a retry that can never
	// succeed. Whether the child carries a copied parent session_meta is
	// not a signal: real forks replay parent history with and without it.
	for _, copiedParentMeta := range []bool{false, true} {
		t.Run(fmt.Sprintf("copied_parent_meta_%t", copiedParentMeta), func(t *testing.T) {
			root := t.TempDir()
			const childID = "22222222-2222-4222-8222-222222222222"
			const parentID = "11111111-1111-4111-8111-111111111111"
			writeCodexProviderSessionContent(t, root, parentID, testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly),
			))
			var copiedMeta string
			if copiedParentMeta {
				copiedMeta = testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly)
			}
			writeCodexProviderSessionContent(t, root, childID, testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(
					childID, parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly,
				),
				copiedMeta,
				testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "child-turn", testkit.TimeEarlyS1),
				testjsonl.CodexMsgJSON("user", "child task", testkit.TimeEarlyS1),
				testjsonl.CodexMsgJSON("assistant", "child answer", testkit.TimeEarlyS5),
			))
			provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source := requireCodexProviderSource(t, provider, childID)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})

			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			result := outcome.Results[0]
			assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
			assert.Empty(t, result.RetryReason)
			require.Len(t, result.Result.Messages, 2)
			assert.Equal(t, "child task", result.Result.Messages[0].Content)
			assert.Equal(t, "child answer", result.Result.Messages[1].Content)
		})
	}
}

func TestCodexProviderUnresolvedParentWithoutFinalNewlineNeedsRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	content := strings.TrimSuffix(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly,
		),
	), "\n")
	writeCodexProviderSessionContent(t, root, childID, content)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, childID)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})

	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionNeedsRetry, outcome.Results[0].DataVersion)
}

func TestCodexProviderChildOnlySubagentWithoutParentStaysCurrent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			childID, parentID, "/workspace/project", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "child-turn", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "child task", testkit.TimeEarlyS1),
	)
	writeCodexProviderSessionContent(t, root, childID, content)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, childID)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})

	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
}

func TestCodexActivityHintsUseConfiguredRootParent(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{
		"",
		filepath.Join(base, "sessions"),
		filepath.Join(base, "archived_sessions"),
		"s3://bucket/archive/sessions",
	}})
	require.True(t, ok)

	hints := provider.(parser.ActivityHintProvider)
	sources, err := hints.ActivityHintSources(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []parser.ActivityHintSource{{
		Path: filepath.Join(base, "history.jsonl"),
	}}, sources)
}

func TestCodexActivityHintDecodesIdentityWithoutPrompt(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{t.TempDir()},
	})
	require.True(t, ok)

	hint, accepted := provider.(parser.ActivityHintProvider).DecodeActivityHint(
		[]byte(`{"session_id":"019f0000-0000-7000-8000-000000000001",` +
			`"ts":1785376202,"text":"private prompt sentinel"}`),
	)

	assert.True(t, accepted)
	assert.Equal(t, parser.ActivityHint{
		RawSessionID: "019f0000-0000-7000-8000-000000000001",
		Timestamp:    time.Unix(1785376202, 0).UTC(),
	}, hint)
}

func TestCodexActivityHintRejectsInvalidRecords(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{t.TempDir()},
	})
	require.True(t, ok)
	hints := provider.(parser.ActivityHintProvider)

	for _, line := range []string{
		`{`,
		`{"session_id":"","ts":1785376202}`,
		`{"session_id":"not-a-uuid","ts":1785376202}`,
		`{"session_id":"019f0000-0000-7000-8000-000000000001","ts":0}`,
	} {
		_, accepted := hints.DecodeActivityHint([]byte(line))
		assert.Falsef(t, accepted, "line %q", line)
	}
}

func TestCodexProviderForceParseReloadsSameStatSessionIndex(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f3"
	writeCodexProviderSession(t, root, uuid, "keep this prompt")
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	original := `{"id":"` + uuid + `","thread_name":"Alpha title"}` + "\n"
	rewritten := `{"id":"` + uuid + `","thread_name":"Bravo title"}` + "\n"
	require.Len(t, rewritten, len(original), "index fixtures must have equal length")
	require.NoError(t, os.WriteFile(indexPath, []byte(original), 0o644))
	stableTime := time.Unix(1_800_000_000, 123_000_000)
	require.NoError(t, os.Chtimes(indexPath, stableTime, stableTime))

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	first, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, first.Results, 1)
	assert.Equal(t, "Alpha title", first.Results[0].Result.Session.SessionName)

	before, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(indexPath, []byte(rewritten), 0o644))
	require.NoError(t, os.Chtimes(indexPath, before.ModTime(), before.ModTime()))
	after, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size(), "index size must stay unchanged")
	require.Equal(t, before.ModTime(), after.ModTime(), "index mtime must stay unchanged")

	forced, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      source,
		Fingerprint: fingerprint,
		ForceParse:  true,
	})

	require.NoError(t, err)
	require.Len(t, forced.Results, 1)
	assert.Equal(t, "Bravo title", forced.Results[0].Result.Session.SessionName)
}

func TestCodexProviderFactoryScopesCursorCache(t *testing.T) {
	t.Parallel()
	def, ok := parser.AgentByType(parser.AgentCodex)
	require.True(t, ok)
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e3"
	path := writeCodexProviderSession(t, root, uuid, "seed shared cache")

	sharedFactory := NewProviderFactory(def)
	seedingProvider, ok := sharedFactory.NewProvider(parser.ProviderConfig{
		Roots: []string{root},
	}).(*codexProvider)
	require.True(t, ok)
	siblingProvider, ok := sharedFactory.NewProvider(parser.ProviderConfig{
		Roots: []string{root},
	}).(*codexProvider)
	require.True(t, ok)
	isolatedFactory := NewProviderFactory(def)
	isolatedProvider, ok := isolatedFactory.NewProvider(parser.ProviderConfig{
		Roots: []string{root},
	}).(*codexProvider)
	require.True(t, ok)

	sess, _, err := seedingProvider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	info, err := os.Stat(path)
	require.NoError(t, err)
	inode, device := parser.SourceFileIdentityForPath(path, info)

	_, siblingHit := siblingProvider.cursorCache.Get(
		path, info.Size(), inode, device,
	)
	_, isolatedHit := isolatedProvider.cursorCache.Get(
		path, info.Size(), inode, device,
	)
	assert.True(t, siblingHit)
	assert.False(t, isolatedHit)
}

func TestCodexProviderFullParseSnapshotExcludesLaterGrowth(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229ec"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "captured request", "2024-01-01T10:00:02Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:03Z"),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, initial)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)

	snapshot, err := os.Open(path)
	require.NoError(t, err)
	defer snapshot.Close()
	capturedInfo, err := snapshot.Stat()
	require.NoError(t, err)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.5", "2024-01-01T10:00:04Z"),
		testjsonl.CodexMsgJSON("assistant", "later answer", "2024-01-01T10:00:05Z"),
		codexEventMsgJSON("task_started", "2024-01-01T10:00:06Z"),
	)
	appendCodexProviderContent(t, path, tail)

	sess, messages, err := concrete.parseSessionSnapshot(
		path, "local", false, snapshot, capturedInfo,
	)

	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, int64(len(initial)), sess.File.Size)
	require.Len(t, messages, 1)
	assert.Equal(t, parser.RoleUser, messages[0].Role)
	assert.Equal(t, "captured request", messages[0].Content)
	inode, device := parser.SourceFileIdentityForFile(snapshot, capturedInfo)
	seed, seeded := concrete.cursorCache.Get(
		path, int64(len(initial)), inode, device,
	)
	require.True(t, seeded)
	assert.Equal(t, "gpt-5.4", seed.Model)
	assert.Equal(t, "task_complete", seed.LastTaskEvent)

	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       int64(len(initial)),
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, outcome.Messages, 1)
	assert.Equal(t, parser.RoleAssistant, outcome.Messages[0].Role)
	assert.Equal(t, "later answer", outcome.Messages[0].Content)
	assert.Equal(t, 1, outcome.Messages[0].Ordinal)
	assert.Equal(t, "gpt-5.5", outcome.Messages[0].Model)
	assert.Equal(t, int64(len(tail)), outcome.ConsumedBytes)
}

func TestCodexFullParseHonorsContextBetweenLines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229ed"
	path := writeCodexProviderSession(t, root, uuid, "question")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	snapshot, err := os.Open(path)
	require.NoError(t, err)
	defer snapshot.Close()
	info, err := snapshot.Stat()
	require.NoError(t, err)
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, _, err = concrete.parseSessionSnapshotContext(
		ctx, path, "local", false, snapshot, info,
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestCodexProviderFullParseSnapshotKeepsDescriptorIdentityAfterReplacement(
	t *testing.T,
) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot atomically replace an open file")
	}
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f4"
	original := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/original", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "old snapshot", testkit.TimeEarlyS1),
	)
	replacement := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/replaced", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "new pathname", testkit.TimeEarlyS1),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, original)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)

	snapshot, err := os.Open(path)
	require.NoError(t, err)
	defer snapshot.Close()
	snapshotInfo, err := snapshot.Stat()
	require.NoError(t, err)
	oldInode, oldDevice := parser.SourceFileIdentityForFile(snapshot, snapshotInfo)

	replacementPath := path + ".replacement"
	require.NoError(t, os.WriteFile(replacementPath, []byte(replacement), 0o644))
	require.NoError(t, os.Rename(replacementPath, path))
	currentInfo, err := os.Stat(path)
	require.NoError(t, err)
	newInode, newDevice := parser.SourceFileIdentityForPath(path, currentInfo)

	sess, messages, err := concrete.parseSessionSnapshot(
		path, "local", false, snapshot, snapshotInfo,
	)

	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, messages, 1)
	assert.Equal(t, "old snapshot", messages[0].Content)
	assert.Equal(t, "/workspace/original", sess.Cwd)
	assert.Equal(t, int64(oldInode), sess.File.Inode)
	assert.Equal(t, int64(oldDevice), sess.File.Device)
	_, oldCursor := concrete.cursorCache.Get(
		path, snapshotInfo.Size(), oldInode, oldDevice,
	)
	assert.True(t, oldCursor, "snapshot cursor must use the descriptor identity")
	if oldInode != newInode || oldDevice != newDevice {
		_, replacementCursor := concrete.cursorCache.Get(
			path, snapshotInfo.Size(), newInode, newDevice,
		)
		assert.False(t, replacementCursor,
			"old snapshot state must not be keyed to the replacement identity")
	}
}

func TestCodexProviderIncrementalSnapshotExcludesLaterGrowth(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f1"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "persisted request", "2024-01-01T10:00:02Z"),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, prefix)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	prefixFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: prefixFingerprint,
	})
	require.NoError(t, err)

	capturedTail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "captured answer", "2024-01-01T10:00:03Z"),
	)
	appendCodexProviderContent(t, path, capturedTail)
	capturedFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	laterTail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "later answer", "2024-01-01T10:00:04Z"),
	)
	appendCodexProviderContent(t, path, laterTail)

	first, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  capturedFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       int64(len(prefix)),
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, first.Messages, 1)
	assert.Equal(t, "captured answer", first.Messages[0].Content)
	assert.Equal(t, 1, first.Messages[0].Ordinal)
	assert.Equal(t, int64(len(capturedTail)), first.ConsumedBytes)
	_, capturedStaged := concrete.cursorCache.Get(
		path,
		capturedFingerprint.Size,
		capturedFingerprint.Inode,
		capturedFingerprint.Device,
	)
	_, laterStaged := concrete.cursorCache.Get(
		path,
		capturedFingerprint.Size+int64(len(laterTail)),
		capturedFingerprint.Inode,
		capturedFingerprint.Device,
	)
	assert.True(t, capturedStaged)
	assert.False(t, laterStaged)

	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	second, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       capturedFingerprint.Size,
			StartOrdinal: 2,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, second.Messages, 1)
	assert.Equal(t, "later answer", second.Messages[0].Content)
	assert.Equal(t, 2, second.Messages[0].Ordinal)
	assert.Equal(t, int64(len(laterTail)), second.ConsumedBytes)
}

func TestCodexProviderIncrementalSnapshotKeepsCapturedEOFConservative(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f2"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "persisted request", testkit.TimeEarlyS1),
	)
	unterminated := testjsonl.CodexMsgJSON(
		"assistant", "captured without newline", testkit.TimeLate,
	)
	path := writeCodexProviderSessionContent(
		t, root, uuid, prefix+unterminated,
	)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	capturedFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	later := testjsonl.CodexMsgJSON(
		"assistant", "later answer", testkit.TimeLateS5,
	) + "\n"
	appendCodexProviderContent(t, path, "\n"+later)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  capturedFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       int64(len(prefix)),
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	assert.Empty(t, outcome.Messages)
	_, oldStaged := concrete.cursorCache.Get(
		path,
		int64(len(prefix)),
		capturedFingerprint.Inode,
		capturedFingerprint.Device,
	)
	_, newStaged := concrete.cursorCache.Get(
		path,
		capturedFingerprint.Size,
		capturedFingerprint.Inode,
		capturedFingerprint.Device,
	)
	assert.False(t, oldStaged)
	assert.False(t, newStaged)
}

func TestCodexProviderIncrementalAppendedSessionMetaNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	childID := "019eb791-cf7d-75c1-8439-9ed74c1229f3"
	parentID := "019eb791-cb95-7a14-830f-9968e582f290"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			childID, parentID, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
	)
	path := writeCodexProviderSessionContent(t, root, childID, prefix)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, childID)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			parentID, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON(
			"assistant", "replayed parent answer", testkit.TimeEarlyS5,
		),
	))
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + childID,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 0,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	assert.Empty(t, outcome.Messages)
}

func TestCodexProviderIncrementalRejectsFingerprintIdentityMismatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f3"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "persisted request", testkit.TimeEarlyS1),
	)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "new answer", testkit.TimeLate),
	)
	writeCodexProviderSessionContent(t, root, uuid, prefix+tail)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	fingerprint.Inode++
	if fingerprint.Inode == 0 {
		fingerprint.Inode = 1
	}

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  fingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       int64(len(prefix)),
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	assert.Empty(t, outcome.Messages)
}

func TestCodexProviderIncrementalFirstGenuinePrompt(t *testing.T) {
	const childID = "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	orphanNotification := "<subagent_notification>\n" +
		`{"agent_id":"` + childID +
		`","status":{"completed":"Orphan task finished"}}` + "\n" +
		"</subagent_notification>"
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"user", "first genuine request", testkit.TimeLate,
		),
	)
	prefixes := []struct {
		name        string
		text        string
		wantContent string
		imported    bool
	}{
		{"orphan notification", orphanNotification, "Orphan task finished", false},
		{
			"slash command",
			"<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args></command-args>",
			"<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args></command-args>",
			true,
		},
		{"native wrapper", "<system-reminder>context</system-reminder>", "<system-reminder>context</system-reminder>", false},
	}

	for _, pf := range prefixes {
		for _, mode := range []string{"warm", "cold"} {
			t.Run(pf.name+"/"+mode, func(t *testing.T) {
				testCodexIncrementalFirstGenuinePrompt(t, pf.text, pf.wantContent, tail, mode, pf.imported)
			})
		}
	}
}

func testCodexIncrementalFirstGenuinePrompt(
	t *testing.T, prefixText, wantPrefixContent, tail, mode string, imported bool,
) {
	t.Helper()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f4"
	lines := []string{testjsonl.CodexSessionMetaJSON(
		uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
	)}
	if imported {
		lines = append(lines, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`)
	}
	lines = append(lines, testjsonl.CodexMsgJSON("user", prefixText, testkit.TimeEarlyS1))
	prefix := testjsonl.JoinJSONL(lines...)
	content := prefix
	if mode == "cold" {
		content += tail
	}
	path := writeCodexProviderSessionContent(
		t, root, uuid, content,
	)
	provider, ok := newTestProvider(
		parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}},
	)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)

	if mode == "warm" {
		prefixFingerprint, err := provider.Fingerprint(
			t.Context(), source,
		)
		require.NoError(t, err)
		full, err := provider.Parse(
			t.Context(),
			parser.ParseRequest{
				Source: source, Fingerprint: prefixFingerprint,
			},
		)
		require.NoError(t, err)
		require.Len(t, full.Results, 1)
		require.Len(t, full.Results[0].Result.Messages, 1)
		assert.Equal(t,
			wantPrefixContent,
			full.Results[0].Result.Messages[0].Content,
		)
		appendCodexProviderContent(t, path, tail)
	}

	fingerprint, err := provider.Fingerprint(
		t.Context(), source,
	)
	require.NoError(t, err)
	prefixOffset := int64(len(prefix))

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  fingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       prefixOffset,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.False(t, outcome.ForceReplace)
	require.Len(t, outcome.Messages, 1)
	assert.Equal(t, "first genuine request", outcome.Messages[0].Content)
}

func TestCodexProviderIncrementalCustomToolOutputUpdatesStoredCall(t *testing.T) {
	const (
		uuid   = "019eb791-cf7d-75c1-8439-9ed74c1229f7"
		call   = `{"timestamp":"2026-08-02T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"call_patch","input":"*** Begin Patch\n*** End Patch"}}`
		output = `{"timestamp":"2026-08-02T09:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_patch","output":"Success. Updated one file.","status":"completed"}}`
	)
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "apply the patch", testkit.TimeEarlyS1),
		call,
	)
	tail := testjsonl.JoinJSONL(output)

	for _, mode := range []string{"warm", "cold"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			content := prefix
			if mode == "cold" {
				content += tail
			}
			path := writeCodexProviderSessionContent(
				t, root, uuid, content,
			)
			provider, ok := newTestProvider(
				parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}},
			)
			require.True(t, ok)
			source := requireCodexProviderSource(t, provider, uuid)

			if mode == "warm" {
				fingerprint, err := provider.Fingerprint(
					t.Context(), source,
				)
				require.NoError(t, err)
				_, err = provider.Parse(t.Context(), parser.ParseRequest{
					Source: source, Fingerprint: fingerprint,
				})
				require.NoError(t, err)
				appendCodexProviderContent(t, path, tail)
			}

			fingerprint, err := provider.Fingerprint(
				t.Context(), source,
			)
			require.NoError(t, err)
			outcome, status, err := provider.ParseIncremental(
				t.Context(), parser.IncrementalRequest{
					Source:       source,
					Fingerprint:  fingerprint,
					SessionID:    "codex:" + uuid,
					Offset:       int64(len(prefix)),
					StartOrdinal: 2,
				},
			)

			require.NoError(t, err)
			assert.Equal(t, parser.IncrementalApplied, status)
			assert.Empty(t, outcome.Messages)
			require.Len(t, outcome.ToolCallUpdates, 1)
			assert.Equal(t, "call_patch", outcome.ToolCallUpdates[0].ToolUseID)
			require.Len(t, outcome.ToolCallUpdates[0].ResultEvents, 1)
			event := outcome.ToolCallUpdates[0].ResultEvents[0]
			assert.Equal(t, "custom_tool_call_output", event.Source)
			assert.Equal(t, "completed", event.Status)
			assert.Equal(t, "Success. Updated one file.", event.Content)
		})
	}
}

func TestCodexProviderIncrementalLateOutputAttachesCommittedUsage(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f8"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "inspect the repository", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"shell", "call_late", map[string]any{"cmd": "git status"}, testkit.TimeEarlyS5,
		),
	)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_late", "working tree clean", testkit.TimeLate,
		),
		testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 100_000, 250, 64_000),
	)

	root := t.TempDir()
	path := writeCodexProviderSessionContent(t, root, uuid, prefix)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	prefixFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	full, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: prefixFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, full.Results, 1)
	require.Len(t, full.Results[0].Result.Messages, 2)
	assert.Equal(t, parser.RoleAssistant, full.Results[0].Result.Messages[1].Role)

	appendCodexProviderContent(t, path, tail)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	pendingUsageOrdinal := 1
	outcome, status, err := provider.ParseIncremental(
		t.Context(), parser.IncrementalRequest{
			Source:                    source,
			Fingerprint:               fingerprint,
			SessionID:                 "codex:" + uuid,
			Offset:                    prefixFingerprint.Size,
			StartOrdinal:              2,
			StoredPendingUsageOrdinal: &pendingUsageOrdinal,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.False(t, outcome.ForceReplace)
	assert.Empty(t, outcome.Messages)
	require.Len(t, outcome.ToolCallUpdates, 1)
	assert.Equal(t, "call_late", outcome.ToolCallUpdates[0].ToolUseID)
	require.Len(t, outcome.MessageTokenUsageUpdates, 1)
	usage := outcome.MessageTokenUsageUpdates[0]
	assert.Equal(t, 1, usage.Ordinal)
	assert.Equal(t, 100_000, usage.ContextTokens)
	assert.Equal(t, 250, usage.OutputTokens)
	assert.True(t, usage.HasContextTokens)
	assert.True(t, usage.HasOutputTokens)
	assert.NotEmpty(t, usage.TokenUsage)
}

func TestCodexProviderColdIncrementalStagesRetryCursorVersions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229ed"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "persisted request", "2024-01-01T10:00:02Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:03Z"),
	)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.5", "2024-01-01T10:00:04Z"),
		testjsonl.CodexMsgJSON("assistant", "proposed answer", "2024-01-01T10:00:05Z"),
		codexEventMsgJSON("task_started", "2024-01-01T10:00:06Z"),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, prefix+tail)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	prefixOffset := int64(len(prefix))
	_, oldBefore := concrete.cursorCache.Get(
		path, prefixOffset, fingerprint.Inode, fingerprint.Device,
	)
	_, newBefore := concrete.cursorCache.Get(
		path, fingerprint.Size, fingerprint.Inode, fingerprint.Device,
	)
	assert.False(t, oldBefore)
	assert.False(t, newBefore)

	req := parser.IncrementalRequest{
		Source:       source,
		Fingerprint:  fingerprint,
		SessionID:    "codex:" + uuid,
		Offset:       prefixOffset,
		StartOrdinal: 1,
	}
	first, status, err := provider.ParseIncremental(t.Context(), req)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, first.Messages, 1)
	assert.Equal(t, parser.RoleAssistant, first.Messages[0].Role)
	assert.Equal(t, "proposed answer", first.Messages[0].Content)
	assert.Equal(t, 1, first.Messages[0].Ordinal)
	assert.Equal(t, "gpt-5.5", first.Messages[0].Model)
	oldCursor, oldStaged := concrete.cursorCache.Get(
		path, prefixOffset, fingerprint.Inode, fingerprint.Device,
	)
	newCursor, newStaged := concrete.cursorCache.Get(
		path, fingerprint.Size, fingerprint.Inode, fingerprint.Device,
	)
	require.True(t, oldStaged, "persisted offset must be warm for a DB retry")
	require.True(t, newStaged, "proposed offset must keep its separate cursor")
	assert.Equal(t, "gpt-5.4", oldCursor.Model)
	assert.Equal(t, "task_complete", oldCursor.LastTaskEvent)
	assert.Equal(t, "gpt-5.5", newCursor.Model)
	assert.Equal(t, "task_started", newCursor.LastTaskEvent)

	// Simulate a failed DB write: the persisted offset remains unchanged and
	// the same tail is retried from the old cursor version.
	retry, retryStatus, err := provider.ParseIncremental(
		t.Context(), req,
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, retryStatus)
	assert.Equal(t, first, retry)
}

func TestCodexProviderParseIncrementalSuccess(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e4"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "initial request", "2024-01-01T10:00:02Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:03Z"),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, initial)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	full, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      source,
		Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, full.Results, 1)
	require.Len(t, full.Results[0].Result.Messages, 1)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.5", "2024-01-01T10:00:04Z"),
		testjsonl.CodexMsgJSON("user", "follow-up request", "2024-01-01T10:00:05Z"),
		codexEventMsgJSON("task_started", "2024-01-01T10:00:06Z"),
		testjsonl.CodexMsgJSON("assistant", "tail answer", "2024-01-01T10:00:07Z"),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:08Z", 100_000, 250, 64_000),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:09Z"),
	)
	appendCodexProviderContent(t, path, tail)
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.Equal(t, "codex:"+uuid, outcome.SessionID)
	require.Len(t, outcome.Messages, 2)
	assert.Equal(t, parser.RoleUser, outcome.Messages[0].Role)
	assert.Equal(t, "follow-up request", outcome.Messages[0].Content)
	assert.Equal(t, 1, outcome.Messages[0].Ordinal)
	assert.Equal(t, "gpt-5.5", outcome.Messages[0].Model)
	assert.Equal(t, parser.RoleAssistant, outcome.Messages[1].Role)
	assert.Equal(t, "tail answer", outcome.Messages[1].Content)
	assert.Equal(t, 2, outcome.Messages[1].Ordinal)
	assert.Equal(t, "gpt-5.5", outcome.Messages[1].Model)
	assert.Equal(t, time.Date(2024, time.January, 1, 10, 0, 9, 0, time.UTC), outcome.EndedAt)
	assert.Equal(t, int64(len(tail)), outcome.ConsumedBytes)
	assert.Equal(t, 2, outcome.MessageCount)
	assert.Equal(t, 1, outcome.UserMessageCount)
	assert.Equal(t, 250, outcome.TotalOutputTokens)
	assert.Equal(t, 100_000, outcome.PeakContextTokens)
	assert.True(t, outcome.HasTotalOutputTokens)
	assert.True(t, outcome.HasPeakContextTokens)
	require.NotNil(t, outcome.TerminationStatus)
	assert.Equal(t, parser.TerminationAwaitingUser, *outcome.TerminationStatus)
	assert.False(t, outcome.ForceReplace)

	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	oldSeed, oldOK := concrete.cursorCache.Get(
		path,
		initialFingerprint.Size,
		initialFingerprint.Inode,
		initialFingerprint.Device,
	)
	newSeed, newOK := concrete.cursorCache.Get(
		path,
		initialFingerprint.Size+int64(len(tail)),
		currentFingerprint.Inode,
		currentFingerprint.Device,
	)
	require.True(t, oldOK)
	require.True(t, newOK)
	assert.Equal(t, "task_complete", oldSeed.LastTaskEvent)
	assert.Equal(t, "task_complete", newSeed.LastTaskEvent)
}

func TestCodexProviderTokenCountCursorParity(t *testing.T) {
	cases := []struct {
		name            string
		uuid            string
		tailToken       string
		wantHasTokens   bool
		wantOutput      int
		wantPeakContext int
	}{
		{
			name:      "duplicate usage stays suppressed",
			uuid:      "019eb791-cf7d-75c1-8439-9ed74c1229ee",
			tailToken: testjsonl.CodexTokenCountJSON("2024-01-01T10:00:06Z", 100_000, 250, 64_000),
		},
		{
			name:            "changed usage attaches",
			uuid:            "019eb791-cf7d-75c1-8439-9ed74c1229ef",
			tailToken:       testjsonl.CodexTokenCountJSON("2024-01-01T10:00:06Z", 110_000, 300, 70_000),
			wantHasTokens:   true,
			wantOutput:      300,
			wantPeakContext: 110_000,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(
					tc.uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
				),
				testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
				testjsonl.CodexMsgJSON("user", "measure usage", "2024-01-01T10:00:02Z"),
				testjsonl.CodexMsgJSON("assistant", "prefix answer", "2024-01-01T10:00:03Z"),
				testjsonl.CodexTokenCountJSON("2024-01-01T10:00:04Z", 100_000, 250, 64_000),
			)
			tail := testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "tail answer", "2024-01-01T10:00:05Z"),
				tc.tailToken,
			)
			fullRoot := t.TempDir()
			writeCodexProviderSessionContent(
				t, fullRoot, tc.uuid, prefix+tail,
			)
			fullProvider, ok := newTestProvider(
				parser.AgentCodex, parser.ProviderConfig{Roots: []string{fullRoot}},
			)
			require.True(t, ok)
			fullSource := requireCodexProviderSource(t, fullProvider, tc.uuid)
			fullFingerprint, err := fullProvider.Fingerprint(
				t.Context(), fullSource,
			)
			require.NoError(t, err)
			full, err := fullProvider.Parse(t.Context(), parser.ParseRequest{
				Source: fullSource, Fingerprint: fullFingerprint,
			})
			require.NoError(t, err)
			require.Len(t, full.Results, 1)
			require.Len(t, full.Results[0].Result.Messages, 3)
			fullTail := full.Results[0].Result.Messages[2]
			assert.Equal(t, parser.RoleAssistant, fullTail.Role)
			assert.Equal(t, "tail answer", fullTail.Content)
			assert.Equal(t, tc.wantHasTokens, fullTail.HasOutputTokens)
			assert.Equal(t, tc.wantOutput, fullTail.OutputTokens)
			assert.Equal(t, tc.wantPeakContext, fullTail.ContextTokens)

			for _, mode := range []string{"warm", "cold"} {
				t.Run(mode, func(t *testing.T) {
					root := t.TempDir()
					content := prefix
					if mode == "cold" {
						content += tail
					}
					path := writeCodexProviderSessionContent(
						t, root, tc.uuid, content,
					)
					provider, ok := newTestProvider(
						parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}},
					)
					require.True(t, ok)
					source := requireCodexProviderSource(t, provider, tc.uuid)
					if mode == "warm" {
						prefixFingerprint, err := provider.Fingerprint(
							t.Context(), source,
						)
						require.NoError(t, err)
						_, err = provider.Parse(t.Context(), parser.ParseRequest{
							Source: source, Fingerprint: prefixFingerprint,
						})
						require.NoError(t, err)
						appendCodexProviderContent(t, path, tail)
					}
					fingerprint, err := provider.Fingerprint(
						t.Context(), source,
					)
					require.NoError(t, err)
					outcome, status, err := provider.ParseIncremental(
						t.Context(),
						parser.IncrementalRequest{
							Source:       source,
							Fingerprint:  fingerprint,
							SessionID:    "codex:" + tc.uuid,
							Offset:       int64(len(prefix)),
							StartOrdinal: 2,
						},
					)
					require.NoError(t, err)
					assert.Equal(t, parser.IncrementalApplied, status)
					require.Len(t, outcome.Messages, 1)
					message := outcome.Messages[0]
					assert.Equal(t, parser.RoleAssistant, message.Role)
					assert.Equal(t, "tail answer", message.Content)
					assert.Equal(t, 2, message.Ordinal)
					assert.Equal(t, tc.wantHasTokens, message.HasOutputTokens)
					assert.Equal(t, tc.wantOutput, message.OutputTokens)
					assert.Equal(t, tc.wantPeakContext, message.ContextTokens)
					assert.Equal(t, tc.wantOutput, outcome.TotalOutputTokens)
					assert.Equal(t, tc.wantPeakContext, outcome.PeakContextTokens)
					assert.Equal(t, tc.wantHasTokens, outcome.HasTotalOutputTokens)
					assert.Equal(t, tc.wantHasTokens, outcome.HasPeakContextTokens)
					assert.Equal(t, int64(len(tail)), outcome.ConsumedBytes)
				})
			}
		})
	}
}

func TestCodexProviderParseIncrementalInboundAgentMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const uuid = "01900000-0000-7000-8000-000000000002"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			uuid, "01900000-0000-7000-8000-000000000001",
			"/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Task received from parent.",
			"Inspect the parser.", testkit.TimeEarlyS1,
		),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, initial)
	provider, ok := newTestProvider(
		parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}},
	)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(
		t.Context(), source,
	)
	require.NoError(t, err)
	full, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, full.Results, 1)
	require.Len(t, full.Results[0].Result.Messages, 1)

	tail := testjsonl.CodexAgentMessageJSON(
		"/root", "/root/worker", "Follow-up received from parent.",
		"Check incremental parsing too.", testkit.TimeEarlyS5,
	) + "\n"
	appendCodexProviderContent(t, path, tail)
	currentFingerprint, err := provider.Fingerprint(
		t.Context(), source,
	)
	require.NoError(t, err)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source: source, Fingerprint: currentFingerprint,
			SessionID: "codex:" + uuid,
			Offset:    initialFingerprint.Size, StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, outcome.Messages, 1)
	assert.Equal(t, parser.RoleUser, outcome.Messages[0].Role)
	assert.Equal(t, "Check incremental parsing too.", outcome.Messages[0].Content)
	assert.Equal(t, 1, outcome.Messages[0].Ordinal)
}

func TestCodexProviderParseIncrementalNoLifecycleMarker(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	path := writeCodexProviderSession(t, root, uuid, "initial request")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "tail answer", testkit.TimeLate),
	)
	appendCodexProviderContent(t, path, tail)
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, outcome.Messages, 1)
	assert.Equal(t, "tail answer", outcome.Messages[0].Content)
	assert.Nil(t, outcome.TerminationStatus)
}

func TestCodexProviderParseIncrementalStagesCursorWithoutMessages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229eb"
	path := writeCodexProviderSessionContent(t, root, uuid, testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/work/project", "codex_cli_rs", testkit.TimeEarly),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`,
		testjsonl.CodexMsgJSON("user", "<command-name>/model</command-name>", testkit.TimeEarlyS1),
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"external-import-turn-1"}}`,
	))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.6", "2024-01-01T10:00:04Z"),
		`{"timestamp":"2024-01-01T10:00:05Z","type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-2"}}`,
	)
	appendCodexProviderContent(t, path, tail)
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.Empty(t, outcome.Messages)
	assert.Equal(t, 0, outcome.MessageCount)
	assert.Equal(t, 0, outcome.UserMessageCount)
	assert.Equal(t, int64(len(tail)), outcome.ConsumedBytes)
	assert.Equal(t, time.Date(2024, time.January, 1, 10, 0, 5, 0, time.UTC), outcome.EndedAt)
	require.NotNil(t, outcome.TerminationStatus)
	assert.Equal(t, parser.TerminationToolCallPending, *outcome.TerminationStatus)

	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	seed, staged := concrete.cursorCache.Get(
		path,
		currentFingerprint.Size,
		currentFingerprint.Inode,
		currentFingerprint.Device,
	)
	require.True(t, staged)
	assert.Equal(t, "gpt-5.6", seed.Model)
	assert.Equal(t, "task_started", seed.LastTaskEvent)
	assert.True(t, seed.ImportedTurn)
	require.NotEmpty(t, outcome.NextCursor)
	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "<system-reminder>context</system-reminder> repair", testkit.TimeEarlyS5)))
	nextFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	for _, cursor := range [][]byte{outcome.NextCursor, nil} {
		fresh, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		next, status, err := fresh.ParseIncremental(t.Context(), parser.IncrementalRequest{Source: source, Fingerprint: nextFingerprint, SessionID: "codex:" + uuid, Offset: currentFingerprint.Size, StartOrdinal: 1, Seed: cursor})
		require.NoError(t, err)
		require.Equal(t, parser.IncrementalApplied, status)
		require.Len(t, next.Messages, 1)
		assert.True(t, next.Messages[0].CodexImported)
		assert.Equal(t, "repair", CodexPreviewText(next.Messages[0].Content, next.Messages[0].CodexImported))
	}
}

func TestCodexProviderParseIncrementalNoDataAndTruncation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e6"
	writeCodexProviderSession(t, root, uuid, "initial request")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: fingerprint,
	})
	require.NoError(t, err)

	noData, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:      source,
			Fingerprint: fingerprint,
			SessionID:   "codex:" + uuid,
			Offset:      fingerprint.Size,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNoNewData, status)
	assert.Equal(t, parser.IncrementalOutcome{}, noData)

	truncated, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:      source,
			Fingerprint: fingerprint,
			SessionID:   "codex:" + uuid,
			Offset:      fingerprint.Size + 1,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, truncated.ForceReplace)
	assert.Empty(t, truncated.Messages)
}

func TestCodexProviderParseIncrementalUnsafePartialOffset(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e7"
	messageLine := testjsonl.CodexMsgJSON(
		"user", "record completed after the first parse", testkit.TimeEarlyS1,
	)
	cut := len(messageLine) / 2
	partial := testjsonl.CodexSessionMetaJSON(
		uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly,
	) + "\n" + messageLine[:cut]
	path := writeCodexProviderSessionContent(t, root, uuid, partial)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	partialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	initial, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: partialFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, initial.Results, 1)
	assert.Empty(t, initial.Results[0].Result.Messages)
	assert.Equal(t, int64(len(partial)), initial.Results[0].Result.Session.File.Size)

	appendCodexProviderContent(t, path, messageLine[cut:]+"\n")
	completeFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  completeFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       partialFingerprint.Size,
			StartOrdinal: 0,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	assert.Empty(t, outcome.Messages)

	full, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: completeFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, full.Results, 1)
	require.Len(t, full.Results[0].Result.Messages, 1)
	assert.Equal(t, "record completed after the first parse",
		full.Results[0].Result.Messages[0].Content,
	)
}

func TestCodexProviderParseIncrementalStagesCompleteRecordsOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e8"
	path := writeCodexProviderSession(t, root, uuid, "initial request")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)

	completeRecord := testjsonl.CodexMsgJSON(
		"assistant", "complete tail record", testkit.TimeLate,
	) + "\n"
	deferredRecord := testjsonl.CodexMsgJSON(
		"user", "partial record completed later", testkit.TimeLateS5,
	)
	deferredCut := len(deferredRecord) / 2
	appendCodexProviderContent(
		t, path, completeRecord+deferredRecord[:deferredCut],
	)
	unterminatedFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  unterminatedFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, outcome.Messages, 1)
	assert.Equal(t, "complete tail record", outcome.Messages[0].Content)
	assert.Equal(t, 1, outcome.Messages[0].Ordinal)
	assert.Equal(t, int64(len(completeRecord)), outcome.ConsumedBytes)
	stagedOffset := initialFingerprint.Size + int64(len(completeRecord))
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	_, stagedOK := concrete.cursorCache.Get(
		path,
		stagedOffset,
		unterminatedFingerprint.Inode,
		unterminatedFingerprint.Device,
	)
	_, eofOK := concrete.cursorCache.Get(
		path,
		unterminatedFingerprint.Size,
		unterminatedFingerprint.Inode,
		unterminatedFingerprint.Device,
	)
	assert.True(t, stagedOK)
	assert.False(t, eofOK)

	appendCodexProviderContent(t, path, deferredRecord[deferredCut:]+"\n")
	completeFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	completed, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  completeFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       stagedOffset,
			StartOrdinal: 2,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	require.Len(t, completed.Messages, 1)
	assert.Equal(t, parser.RoleUser, completed.Messages[0].Role)
	assert.Equal(t, "partial record completed later", completed.Messages[0].Content)
	assert.Equal(t, 2, completed.Messages[0].Ordinal)
	assert.Equal(t, int64(len(deferredRecord)+1), completed.ConsumedBytes)
}

func TestCodexProviderParseIncrementalValidEOFNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229ea"
	path := writeCodexProviderSession(t, root, uuid, "initial request")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: initialFingerprint,
	})
	require.NoError(t, err)

	unterminatedRecord := testjsonl.CodexMsgJSON(
		"assistant", "valid record without newline", testkit.TimeLate,
	)
	appendCodexProviderContent(t, path, unterminatedRecord)
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 1,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	_, staged := concrete.cursorCache.Get(
		path,
		currentFingerprint.Size,
		currentFingerprint.Inode,
		currentFingerprint.Device,
	)
	assert.False(t, staged)

	full, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source, Fingerprint: currentFingerprint,
	})
	require.NoError(t, err)
	require.Len(t, full.Results, 1)
	require.Len(t, full.Results[0].Result.Messages, 2)
	assert.Equal(t, "valid record without newline",
		full.Results[0].Result.Messages[1].Content,
	)
}

func TestCodexProviderParseIncrementalFallbackDoesNotStage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e9"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "initial request", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "initial answer", testkit.TimeLate),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, initial)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	initialFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 100_000, 250, 64_000),
	)
	appendCodexProviderContent(t, path, tail)
	currentFingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:       source,
			Fingerprint:  currentFingerprint,
			SessionID:    "codex:" + uuid,
			Offset:       initialFingerprint.Size,
			StartOrdinal: 2,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
	_, oldStaged := concrete.cursorCache.Get(
		path,
		initialFingerprint.Size,
		currentFingerprint.Inode,
		currentFingerprint.Device,
	)
	_, newStaged := concrete.cursorCache.Get(
		path,
		currentFingerprint.Size,
		currentFingerprint.Inode,
		currentFingerprint.Device,
	)
	assert.False(t, oldStaged)
	assert.False(t, newStaged)
}

func TestCodexProviderColdSeedErrorDoesNotStage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229f0"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "persisted request", testkit.TimeEarlyS1),
	)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "new answer", testkit.TimeLate),
	)
	path := writeCodexProviderSessionContent(t, root, uuid, prefix+tail)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	concrete, ok := provider.(*codexProvider)
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, uuid)
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	wantErr := errors.New("cold prefix failed")
	tailReadCalled := false

	result, err := concrete.parseSessionFromWithReaders(t.Context(),
		path,
		int64(len(prefix)),
		1,
		false,
		func(string, int64, func(string)) (int64, error) {
			tailReadCalled = true
			return int64(len(tail)), nil
		},
		func(context.Context, string, int64) (codexIncrementalSeed, error) {
			return codexIncrementalSeed{}, wantErr
		},
	)

	require.ErrorIs(t, err, wantErr)
	assert.Empty(t, result.messages)
	assert.False(t, tailReadCalled)
	_, oldStaged := concrete.cursorCache.Get(
		path,
		int64(len(prefix)),
		fingerprint.Inode,
		fingerprint.Device,
	)
	_, newStaged := concrete.cursorCache.Get(
		path,
		fingerprint.Size,
		fingerprint.Inode,
		fingerprint.Device,
	)
	assert.False(t, oldStaged)
	assert.False(t, newStaged)
}

func TestCodexProviderParseIncrementalHonorsContext(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{})
	require.True(t, ok)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, status, err := provider.ParseIncremental(ctx, parser.IncrementalRequest{})

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, parser.IncrementalUnsupported, status)
}

func TestCodexProviderRawDiscoveryKeepsLiveAndArchivedPhysicalSources(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	liveRoot := filepath.Join(base, "sessions")
	archivedRoot := filepath.Join(base, "archived_sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	livePath := writeCodexProviderSession(t, liveRoot, uuid, "live")
	archivedPath := writeCodexProviderArchivedSession(
		t, archivedRoot, uuid, "archived",
	)
	sharedMeta := testjsonl.CodexSessionMetaJSON(
		uuid, "/home/user/code/api", "codex_cli_rs", "2026-06-11T12:44:06Z",
	) + "\n"
	require.NoError(t, os.WriteFile(livePath, []byte(sharedMeta), 0o644))
	require.NoError(t, os.WriteFile(archivedPath, []byte(sharedMeta), 0o644))
	renamedArchivedPath := filepath.Join(
		archivedRoot, "rollout-2026-06-12T08-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.Rename(archivedPath, renamedArchivedPath))
	archivedPath = renamedArchivedPath

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{archivedRoot, liveRoot},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, livePath, discovered[0].DisplayPath)
	assert.NotEqual(t, archivedPath, discovered[0].DisplayPath)

	rawDiscovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, rawDiscovery.Complete)
	require.Len(t, rawDiscovery.Sources, 2)
	assert.ElementsMatch(t, []string{archivedPath, livePath},
		parsertest.SourceDisplayPaths(rawDiscovery.Sources))
}

func TestCodexProviderDiscoverEachYieldsDuplicateCandidates(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	liveRoot := filepath.Join(base, "sessions")
	archivedRoot := filepath.Join(base, "archived_sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	livePath := writeCodexProviderSession(t, liveRoot, uuid, "live")
	archivedPath := writeCodexProviderArchivedSession(t, archivedRoot, uuid, "archived")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{archivedRoot, liveRoot},
	})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)

	var paths []string
	require.NoError(t, discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		paths = append(paths, source.DisplayPath)
		return nil
	}))

	assert.ElementsMatch(t, []string{archivedPath, livePath}, paths)
}

func TestCodexRawCaptureDiscoveryContinuesAfterIncompleteRoot(t *testing.T) {
	t.Parallel()
	unreadableRoot := t.TempDir()
	healthyRoot := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	healthyPath := writeCodexProviderSession(t, healthyRoot, uuid, "healthy")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{unreadableRoot, healthyRoot},
	})
	require.True(t, ok)
	ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
		ctx context.Context,
		dir string,
		yield func(os.DirEntry) error,
	) error {
		if dir == unreadableRoot {
			return os.ErrPermission
		}
		return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
	})

	discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)
	require.Error(t, err)
	_, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err)
	require.True(t, incomplete)
	assert.False(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	assert.Equal(t, healthyPath, discovery.Sources[0].DisplayPath)
}

func TestCodexProviderDiscoverEachIncludesNoncanonicalRollout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(
		root, "2026", "06", "11", "rollout-manually-restored.jsonl",
	)
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229ef"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "Restore this session", testkit.TimeEarlyS1),
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	changed, err := provider.SourcesForChangedPath(
		t.Context(), parser.ChangedPathRequest{Path: path, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var streamed []parser.SourceRef
	require.NoError(t, discoverer.DiscoverEach(
		t.Context(), func(source parser.SourceRef) error {
			streamed = append(streamed, source)
			return nil
		},
	))

	assert.Equal(t, []string{path}, parsertest.SourceDisplayPaths(discovered))
	assert.Equal(t, []string{path}, parsertest.SourceDisplayPaths(changed))
	assert.Equal(t, []string{path}, parsertest.SourceDisplayPaths(streamed),
		"streaming discovery must preserve direct-path rollout fallback parity")
}

func TestCodexProviderDiscoverEachExcludesNoncanonicalRolloutOutsideSupportedLayouts(
	t *testing.T,
) {
	root := t.TempDir()
	path := filepath.Join(
		root, "arbitrary", "nesting", "rollout-manually-restored.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o644))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, discovered)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var streamed []parser.SourceRef
	require.NoError(t, discoverer.DiscoverEach(
		t.Context(), func(source parser.SourceRef) error {
			streamed = append(streamed, source)
			return nil
		},
	))

	assert.Empty(t, streamed,
		"streaming discovery must preserve slice discovery's layout boundary")
}

func TestCodexProviderFindSourcePinsExactArchivedDuplicate(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	liveRoot := filepath.Join(base, "sessions")
	archivedRoot := filepath.Join(base, "archived_sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e6"
	livePath := writeCodexProviderSession(t, liveRoot, uuid, "live")
	archivedPath := writeCodexProviderArchivedSession(
		t, archivedRoot, uuid, "archived",
	)

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{archivedRoot, liveRoot},
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: archivedPath,
		FullSessionID:  "codex:" + uuid,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, archivedPath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "codex:" + uuid,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, livePath, found.DisplayPath)
}

func TestCodexProviderFindSourcePreferStoredSourceKeepsArchivedDuplicate(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	liveRoot := filepath.Join(base, "sessions")
	archivedRoot := filepath.Join(base, "archived_sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e6"
	livePath := writeCodexProviderSession(t, liveRoot, uuid, "live")
	archivedPath := writeCodexProviderArchivedSession(
		t, archivedRoot, uuid, "archived",
	)

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{archivedRoot, liveRoot},
	})
	require.True(t, ok)

	// PreferStoredSource pins the stored archived duplicate even when a fresh
	// source is required, instead of canonicalizing to the live duplicate.
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     archivedPath,
		FullSessionID:      "codex:" + uuid,
		RequireFreshSource: true,
		PreferStoredSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, archivedPath, found.DisplayPath,
		"PreferStoredSource must preserve the stored archived path")

	// Without the hint, RequireFreshSource canonicalizes to the live duplicate,
	// which is exactly the behavior PreferStoredSource opts out of.
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     archivedPath,
		FullSessionID:      "codex:" + uuid,
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, livePath, found.DisplayPath,
		"RequireFreshSource without PreferStoredSource canonicalizes to live")
}

func TestCodexProviderFindSourceAcceptsLegacyShapedStoredPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "test-uuid"
	sourcePath := filepath.Join(
		root,
		"2024",
		"01",
		"15",
		"rollout-20240115-"+sessionID+".jsonl",
	)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			sessionID,
			"/home/user/code/api",
			"codex_cli_rs",
			testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "Add tests", testkit.TimeEarlyS1),
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte(content), 0o644))

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: sourcePath,
		FingerprintKey: sourcePath,
	})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, parser.AgentCodex, source.Provider)
	assert.Equal(t, sourcePath, source.DisplayPath)
	assert.Equal(t, sourcePath, source.FingerprintKey)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      source,
		Fingerprint: fingerprint,
		Machine:     "devbox",
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, "codex:"+sessionID, result.Result.Session.ID)
	assert.Equal(t, "api", result.Result.Session.Project)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, fingerprint.Hash, result.Result.Session.File.Hash)
	assert.Len(t, result.Result.Messages, 1)
}

func TestCodexProviderChangedPathPinsArchivedDuplicate(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	liveRoot := filepath.Join(base, "sessions")
	archivedRoot := filepath.Join(base, "archived_sessions")
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e7"
	_ = writeCodexProviderSession(t, liveRoot, uuid, "live")
	archivedPath := writeCodexProviderArchivedSession(
		t, archivedRoot, uuid, "archived",
	)

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{archivedRoot, liveRoot},
	})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: archivedPath, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, archivedPath, changed[0].DisplayPath)

	rawChanged, err := parser.RawCaptureSourcesForChangedPath(
		t.Context(), provider,
		parser.ChangedPathRequest{Path: archivedPath, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, rawChanged, 1)
	assert.Equal(t, archivedPath, rawChanged[0].DisplayPath)
}

func TestCodexProviderChangedPathClassifiesRemovedTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e8"
	sourcePath := writeCodexProviderSession(t, root, uuid, "remove")
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	require.NoError(t, os.Remove(sourcePath))

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestCodexProviderIndexPathClassifiesAllSiblingSources(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	firstUUID := "019eb791-cf7d-75c1-8439-9ed74c1229e9"
	secondUUID := "019eb791-cf7d-75c1-8439-9ed74c1229ea"
	firstPath := writeCodexProviderSession(t, root, firstUUID, "first")
	secondPath := writeCodexProviderSession(t, root, secondUUID, "second")
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+firstUUID+`","thread_name":"Only first remains","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
	), 0o644))

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: indexPath, EventKind: "write"},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{firstPath, secondPath}, parsertest.SourceDisplayPaths(changed))
}

func TestCodexProviderRawIndexPathDefersToBoundedAudit(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	writeCodexProviderSession(
		t, root, "019eb791-cf7d-75c1-8439-9ed74c1229e9", "first",
	)
	writeCodexProviderSession(
		t, root, "019eb791-cf7d-75c1-8439-9ed74c1229ea", "second",
	)
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte("{}\n"), 0o644))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	changed, err := parser.RawCaptureSourcesForChangedPath(
		t.Context(), provider, parser.ChangedPathRequest{
			Path: indexPath, EventKind: "write", WatchRoot: base,
		},
	)

	require.NoError(t, err)
	assert.Empty(t, changed)
}

func writeCodexProviderSession(
	t *testing.T,
	root, uuid, prompt string,
) string {
	t.Helper()
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/home/user/code/api", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
	)
	return writeCodexProviderSessionContent(t, root, uuid, content)
}

func writeCodexProviderArchivedSession(
	t *testing.T,
	root, uuid, prompt string,
) string {
	t.Helper()
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/home/user/code/archive", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
	)
	path := filepath.Join(root, "rollout-2026-06-11T12-44-06-"+uuid+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func writeCodexProviderSessionContent(
	t *testing.T,
	root, uuid, content string,
) string {
	t.Helper()
	path := filepath.Join(
		root,
		"2026",
		"06",
		"11",
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func requireCodexProviderSource(
	t *testing.T,
	provider parser.Provider,
	uuid string,
) parser.SourceRef {
	t.Helper()
	source, found, err := provider.FindSource(
		t.Context(),
		parser.FindSourceRequest{FullSessionID: "codex:" + uuid},
	)
	require.NoError(t, err)
	require.True(t, found)
	return source
}

func appendCodexProviderContent(t *testing.T, path, content string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestCodexProviderIncrementalUserBoundaryDoesNotBackfillCommittedUsage(t *testing.T) {
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f9"
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "first request", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "first response", testkit.TimeEarlyS5),
	)

	t.Run("user without a new assistant blocks committed target", func(t *testing.T) {
		root := t.TempDir()
		path := writeCodexProviderSessionContent(t, root, uuid, prefix)
		provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		source := requireCodexProviderSource(t, provider, uuid)
		prefixFingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)

		tail := testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("user", "second request", testkit.TimeLate),
			testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 100_000, 250, 64_000),
		)
		appendCodexProviderContent(t, path, tail)
		fingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)
		pendingUsageOrdinal := 1
		outcome, status, err := provider.ParseIncremental(
			t.Context(), parser.IncrementalRequest{
				Source:                    source,
				Fingerprint:               fingerprint,
				SessionID:                 "codex:" + uuid,
				Offset:                    prefixFingerprint.Size,
				StartOrdinal:              2,
				StoredPendingUsageOrdinal: &pendingUsageOrdinal,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, parser.IncrementalApplied, status)
		require.Len(t, outcome.Messages, 2)
		assert.Equal(t, parser.RoleUser, outcome.Messages[0].Role)
		hidden := outcome.Messages[1]
		assert.Equal(t, parser.RoleAssistant, hidden.Role)
		assert.True(t, hidden.IsSystem, "the usage-only row stays out of the transcript")
		assert.Empty(t, hidden.Content)
		assert.Equal(t, 100_000, hidden.ContextTokens)
		assert.Equal(t, 250, hidden.OutputTokens)
		assert.Empty(t, outcome.MessageTokenUsageUpdates,
			"usage after a real user boundary must not update the prior turn")
	})

	t.Run("new assistant after the user receives usage", func(t *testing.T) {
		root := t.TempDir()
		path := writeCodexProviderSessionContent(t, root, uuid, prefix)
		provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		source := requireCodexProviderSource(t, provider, uuid)
		prefixFingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)

		tail := testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("user", "second request", testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "second response", testkit.TimeLateS5),
			testjsonl.CodexTokenCountJSON("2026-08-02T09:00:06Z", 100_000, 250, 64_000),
		)
		appendCodexProviderContent(t, path, tail)
		fingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)
		pendingUsageOrdinal := 1
		outcome, status, err := provider.ParseIncremental(
			t.Context(), parser.IncrementalRequest{
				Source:                    source,
				Fingerprint:               fingerprint,
				SessionID:                 "codex:" + uuid,
				Offset:                    prefixFingerprint.Size,
				StartOrdinal:              2,
				StoredPendingUsageOrdinal: &pendingUsageOrdinal,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, parser.IncrementalApplied, status)
		require.Len(t, outcome.Messages, 2)
		assert.Equal(t, parser.RoleAssistant, outcome.Messages[1].Role)
		assert.NotEmpty(t, outcome.Messages[1].TokenUsage)
		assert.Empty(t, outcome.MessageTokenUsageUpdates)
	})
}

// Codex's home directory holds the title index next to Codex's own databases,
// logs, and lock files. Only the index, and the transcript roots inside the
// home directory, may keep a watch event alive.
func TestCodexChangedPathRelevance(t *testing.T) {
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	archived := filepath.Join(home, "archived_sessions")
	rollout := filepath.Join(sessions, "2026", "11", "15", "rollout-2026-11-15T10-00-00-019eb791-cf7d-75c1-8439-9ed74c1229e3.jsonl")
	other := t.TempDir()
	newProvider := func(agent parser.AgentType) parser.Provider {
		def, ok := parser.AgentByType(agent)
		require.True(t, ok)
		factory := NewProviderFactory(def)
		if agent == parser.AgentTraeX {
			factory = NewTraeXProviderFactory(def)
		}
		return factory.NewProvider(parser.ProviderConfig{Roots: []string{sessions, archived}})
	}
	for _, tc := range []struct {
		name      string
		agent     parser.AgentType
		watchRoot string
		path      string
		want      parser.ChangedPathRelevance
	}{
		{"own database", parser.AgentCodex, home, filepath.Join(home, "logs_2.sqlite"), parser.ChangedPathNonData},
		{"own database log", parser.AgentCodex, home, filepath.Join(home, "state_5.sqlite-wal"), parser.ChangedPathNonData},
		{"index lock", parser.AgentCodex, home, filepath.Join(home, "session_index.jsonl.lock"), parser.ChangedPathNonData},
		{"installation id", parser.AgentCodex, home, filepath.Join(home, "installation_id"), parser.ChangedPathNonData},
		{"polled activity hints", parser.AgentCodex, home, filepath.Join(home, "history.jsonl"), parser.ChangedPathNonData},
		{"title index", parser.AgentCodex, home, filepath.Join(home, parser.CodexSessionIndexFilename), parser.ChangedPathDataBearing},
		{"transcript root", parser.AgentCodex, home, sessions, parser.ChangedPathUnclassified},
		{"archive root", parser.AgentCodex, home, archived, parser.ChangedPathUnclassified},
		{"rollout", parser.AgentCodex, sessions, rollout, parser.ChangedPathUnclassified},
		{"nested under home", parser.AgentCodex, home, filepath.Join(home, "log", "codex-tui.log"), parser.ChangedPathUnclassified},
		{"unrelated directory", parser.AgentCodex, other, filepath.Join(other, "logs_2.sqlite"), parser.ChangedPathUnclassified},
		{"fork", parser.AgentTraeX, home, filepath.Join(home, "logs_2.sqlite"), parser.ChangedPathUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parser.ResolveChangedPathRelevance(t.Context(), newProvider(tc.agent),
				parser.ChangedPathRequest{Path: tc.path, WatchRoot: tc.watchRoot})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCodexLabeledRunDiscoveryAndParse(t *testing.T) {
	const id = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	for _, tc := range []struct {
		name, homeDir, metadata, project, kind string
		recorded                               bool
		roots                                  []string
	}{
		{"nested", "experiment/case/.codex-run-v1-abc", `{"label":`, "experiment/case", parser.SessionKindRoborev, false, []string{"."}},
		{"root", ".codex-run-v1-abc", `{"label":`, "project", parser.SessionKindRoborev, false, []string{"."}},
		{"parent root missing", "team/case/.codex-run-v1-abc", "", "project", parser.SessionKindRoborev, false, []string{"team/case"}},
		{"sessions root missing", "team/case/.codex-run-v1-abc", "", "project", parser.SessionKindRoborev, false, []string{"team/case/.codex-run-v1-abc/sessions"}},
		{"sessions root malformed", "team/case/.codex-run-v1-abc", `{"label":`, "project", parser.SessionKindRoborev, false, []string{"team/case/.codex-run-v1-abc/sessions"}},
		{"outer root first", "team/case/.codex-run-v1-abc", "", "team/case", parser.SessionKindRoborev, false, []string{".", "team"}},
		{"inner root first", "team/case/.codex-run-v1-abc", "", "team/case", parser.SessionKindRoborev, false, []string{"team", "."}},
		{"sessions root", "team/case/.codex-run-v1-abc", `{"label":"team/case"}`, "team/case", parser.SessionKindRoborev, true, []string{"team/case/.codex-run-v1-abc/sessions"}},
		{"wider root", "other/place/.codex-run-v1-abc", `{"label":"team/case"}`, "team/case", parser.SessionKindRoborev, true, []string{"."}},
		{"ordinary home", ".codex", `{"label":"team/case"}`, "project", parser.SessionKindNonInteractive, false, []string{".codex/sessions"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, filepath.FromSlash(tc.homeDir))
			meta := testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_exec", testkit.TimeEarly)
			path := writeCodexProviderSessionContent(t, filepath.Join(home, "sessions"), id, testjsonl.JoinJSONL(meta, testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1)))
			if tc.metadata != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, parser.CodexRunMetadataFilename), []byte(tc.metadata), 0o600))
			}
			roots := make([]string, len(tc.roots))
			for i, dir := range tc.roots {
				roots[i] = filepath.Join(root, filepath.FromSlash(dir))
			}
			provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: roots})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			assert.Equal(t, path, sources[0].DisplayPath)
			if tc.name == "root" {
				assert.NotZero(t, CodexSourceRank(sources[0]).Class)
			}
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, tc.project, outcome.Results[0].Result.Session.Project)
			assert.Equal(t, tc.kind, outcome.Results[0].Result.Session.SessionKind)
			assert.Equal(t, tc.recorded, outcome.Results[0].Result.Session.RecordedProject)
			index := filepath.Join(home, parser.CodexSessionIndexFilename)
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: index, EventKind: "write"})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, path, changed[0].DisplayPath)
		})
	}
}

func TestCodexDirectRunRootPreferredOverOrdinaryCopy(t *testing.T) {
	t.Parallel()
	const id = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	root := t.TempDir()
	content := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_exec", testkit.TimeEarly), testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1))
	runRoot := filepath.Join(root, "z", ".codex-run-v1-abc", "sessions")
	run := writeCodexProviderSessionContent(t, runRoot, id, content)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(runRoot), parser.CodexRunMetadataFilename), []byte(`{"label":"team/case"}`), 0o600))
	ordinary := writeCodexProviderSessionContent(t, filepath.Join(root, "ordinary"), id, content)
	now := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(ordinary, now, now))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{filepath.Join(root, "ordinary"), runRoot}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, run, sources[0].DisplayPath)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: id})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, run, source.DisplayPath)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "team/case", outcome.Results[0].Result.Session.Project)
	assert.True(t, outcome.Results[0].Result.Session.RecordedProject)
}

func TestCodexLookupAndDiscoverySelectCopies(t *testing.T) {
	t.Parallel()
	const id = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	root := t.TempDir()
	content := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_exec", testkit.TimeEarly))
	older := writeCodexProviderSessionContent(t, filepath.Join(root, "team", "older", ".codex-run-v1-abc", "sessions"), id, content)
	ordinary := writeCodexProviderSessionContent(t, root, id, content)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	newer := writeCodexProviderSessionContent(t, filepath.Join(root, "team", "newer", ".codex-run-v1-abc", "sessions"), id, content)
	now := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(ordinary, now.Add(time.Hour), now.Add(time.Hour)))
	require.NoError(t, os.Chtimes(newer, now, now))
	require.NoError(t, os.WriteFile(newer+".zst", zstdCompress(t, []byte(content)), 0o600))
	check := func(want string) {
		t.Helper()
		found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: id})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, want, found.DisplayPath)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, want, sources[0].DisplayPath)
	}
	require.NoError(t, os.Remove(newer))
	require.NoError(t, os.Chtimes(newer+".zst", now, now))
	check(newer + ".zst")
	require.NoError(t, os.WriteFile(newer, []byte(content), 0o600))
	old := now.Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(newer, old, old))
	check(older)
}

func TestCodexRecordedLabelReadErrorRetries(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("file read permissions are not enforced on Windows")
	}
	root := t.TempDir()
	home := filepath.Join(root, "team", ".codex-run-v1-test")
	const id = "019eb791-cf7d-75c1-8439-9ed74c1229e2"
	meta := testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_exec", testkit.TimeEarly)
	writeCodexProviderSessionContent(t, filepath.Join(home, "sessions"), id, testjsonl.JoinJSONL(meta, testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1)))
	metadataPath := filepath.Join(home, parser.CodexRunMetadataFilename)
	require.NoError(t, os.WriteFile(metadataPath, []byte(`{"label":"team/case"}`), 0o600))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(metadataPath, 0o600)) })
	require.NoError(t, os.Chmod(metadataPath, 0o000))
	_, err := os.ReadFile(metadataPath)
	if err == nil {
		t.Skip("the current user bypasses file permissions")
	}
	require.ErrorIs(t, err, os.ErrPermission)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.ErrorIs(t, err, os.ErrPermission)
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.Equal(t, metadataPath, pathErr.Path)
	assert.Empty(t, outcome.SourceErrors)
	assert.Empty(t, outcome.Results)
}

func TestCodexProviderIncrementalStoredUsageTargets(t *testing.T) {
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f9"
	reasoningRow := `{"timestamp":"2024-01-01T10:01:00Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}}`
	count := testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 100_000, 250, 64_000)
	count2 := testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 110_000, 300, 64_000)
	pending, reasoning := 1, 2
	for _, tc := range []struct {
		name               string
		tail               []string
		pending, reasoning *int
		status             parser.IncrementalStatus
		ordinal            *int
		messages           int
	}{
		{"reasoning newest", []string{count}, &pending, &reasoning, parser.IncrementalApplied, &reasoning, 0},
		{"new response", []string{testjsonl.CodexMsgJSON("assistant", "new", testkit.TimeLate), count, count2}, &pending, &reasoning, parser.IncrementalApplied, &pending, 1},
		{"no target exact", []string{count}, nil, nil, parser.IncrementalApplied, nil, 1},
		// The first count consumes the pending target; the next needs a full parse.
		{"second count", []string{count, count2}, &pending, nil, parser.IncrementalNeedsFullParse, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rows := []string{
				testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly),
				testjsonl.CodexMsgJSON("user", "question", testkit.TimeEarlyS1),
			}
			startOrdinal := 1
			if tc.pending != nil {
				rows = append(rows, testjsonl.CodexMsgJSON("assistant", "answer", testkit.TimeEarlyS5))
				startOrdinal++
			}
			if tc.reasoning != nil {
				rows = append(rows, reasoningRow)
				startOrdinal++
			}
			path := writeCodexProviderSessionContent(t, root, uuid, testjsonl.JoinJSONL(rows...))
			provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source := requireCodexProviderSource(t, provider, uuid)
			before, err := provider.Fingerprint(t.Context(), source)
			require.NoError(t, err)
			appendCodexProviderContent(t, path, testjsonl.JoinJSONL(tc.tail...))
			fingerprint, err := provider.Fingerprint(t.Context(), source)
			require.NoError(t, err)
			outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
				Source: source, Fingerprint: fingerprint, SessionID: "codex:" + uuid,
				Offset: before.Size, StartOrdinal: startOrdinal, StoredPendingUsageOrdinal: tc.pending,
				StoredReasoningOrdinal: tc.reasoning, StoredUsageTargetsExact: true,
			})
			require.NoError(t, err)
			require.Equal(t, tc.status, status)
			if tc.status != parser.IncrementalApplied {
				return
			}
			assert.Len(t, outcome.Messages, tc.messages)
			if tc.ordinal != nil {
				require.Len(t, outcome.MessageTokenUsageUpdates, 1)
				assert.Equal(t, *tc.ordinal, outcome.MessageTokenUsageUpdates[0].Ordinal)
			} else {
				assert.Empty(t, outcome.MessageTokenUsageUpdates)
				assert.NotEmpty(t, outcome.Messages[0].TokenUsage)
			}
		})
	}
}
