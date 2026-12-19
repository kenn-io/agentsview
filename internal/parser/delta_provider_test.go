package parser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDeltaProvider(t *testing.T, root string) Provider {
	t.Helper()
	provider, ok := NewProvider(AgentDelta, ProviderConfig{
		Roots: []string{root}, Machine: "local",
	})
	require.True(t, ok)
	return provider
}

func deltaDiscoverAll(t *testing.T, provider Provider) []SourceRef {
	t.Helper()
	discoverer, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)
	var sources []SourceRef
	require.NoError(t, discoverer.DiscoverEach(context.Background(), func(source SourceRef) error {
		sources = append(sources, source)
		return nil
	}))
	return sources
}

func TestDeltaProviderCapabilities(t *testing.T) {
	factory, ok := ProviderFactoryByType(AgentDelta)
	require.True(t, ok)
	require.NotNil(t, factory)
	caps := factory.Capabilities()
	assert.Equal(t, CapabilitySupported, caps.Content.Relationships)
	assert.Equal(t, CapabilitySupported, caps.Content.Subagents)
	assert.Equal(t, CapabilitySupported, caps.Content.ToolCalls)
	assert.Equal(t, CapabilitySupported, caps.Content.ToolResults)
	assert.Equal(t, CapabilitySupported, caps.Content.Thinking)
	assert.Equal(t, CapabilitySupported, caps.Content.Model)
	assert.Equal(t, CapabilitySupported, caps.Source.PersistentArchive)
	assert.Equal(t, CapabilitySupported, caps.Source.PerSessionErrors)
	assert.Equal(t, UnchangedResultMTimeAndHash, caps.Sync.UnchangedResults)
	assert.True(t, caps.Sync.FingerprintHashRequiredForFreshness,
		"a thread's boundary digest, not only its last message time, gates freshness")
	assert.Equal(t, CapabilityUnsupported, caps.Content.AggregateUsageEvents,
		"Delta's token totals are only reachable through a debug CRDT dump")
	assert.Equal(t, CapabilityUnsupported, caps.Content.Cwd)
	assert.Equal(t, CapabilityUnsupported, caps.Content.PerMessageTokenUsage)
}

func TestDeltaProviderSourceMethods(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "parent", Name: "Parent thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
		deltaThreadMeta{ID: "child", Name: "Child thread", CreatedAtUTC: "2026-12-16 10:05:00 UTC"},
	)
	fake.setSearch(deltaSearchHit{ID: "parent", Repositories: []string{"agentsview"}})

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()

	plan, err := provider.WatchPlan(ctx)
	require.NoError(t, err)
	assert.Empty(t, plan.Roots,
		"store writes must not fan out a full thread scan; Delta refreshes on the persistent poller")

	sources, err := provider.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, fake.store, sources[0].DisplayPath)
	assert.Equal(t, fake.store, sources[0].FingerprintKey)

	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 2)
	assert.Equal(t, VirtualSourcePath(fake.store, "parent"), members[0].DisplayPath)
	assert.Equal(t, "agentsview", members[0].ProjectHint)
	assert.Equal(t, VirtualSourcePath(fake.store, "child"), members[1].DisplayPath)

	found, ok, err := provider.FindSource(ctx, FindSourceRequest{
		RawSessionID: "child", RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, VirtualSourcePath(fake.store, "child"), found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(ctx, ChangedPathRequest{
		Path: fake.store + "-wal", EventKind: "write", WatchRoot: filepath.Dir(fake.store),
	})
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestDeltaProviderFingerprintTracksLastMessageTime(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
		deltaFullMsg{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:00:05.000Z"},
	)
	fake.setWatch("thread-1",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hello"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)

	fingerprint, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, members[0].DisplayPath, fingerprint.Key)
	assert.Equal(t,
		parseTimestamp("2026-12-16T10:00:05.000Z").UnixNano(), fingerprint.MTimeNS,
		"a thread's freshness is the timestamp of its last persisted message")

	// A store write that leaves the thread's transcript alone keeps the same
	// thread watermark, so the member is not re-parsed for unrelated activity.
	fake.touch()
	again, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, fingerprint.MTimeNS, again.MTimeNS)

	// A new message advances the watermark.
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
		deltaFullMsg{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:00:05.000Z"},
		deltaFullMsg{Number: 3, Role: "assistant", CreatedAtUTC: "2026-12-16T10:01:00.000Z"},
	)
	fake.touch()
	later, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Greater(t, later.MTimeNS, fingerprint.MTimeNS)

	// The store's own fingerprint is its composite file mtime.
	container, err := provider.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, container, 1)
	containerFingerprint, err := provider.Fingerprint(ctx, container[0])
	require.NoError(t, err)
	assert.NotZero(t, containerFingerprint.MTimeNS)
}

func TestDeltaProviderParsesThreadsWithRelationships(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{
			ID: "parent", Name: "Parent thread",
			CreatedAtUTC: "2026-12-16 10:00:00 UTC",
			Summary:      "coordinated the prototypes",
		},
		deltaThreadMeta{
			ID: "subagent", Name: "Subagent thread",
			CreatedAtUTC: "2026-12-16 10:05:00 UTC",
		},
		deltaThreadMeta{
			ID: "fork", Name: "Forked subthread",
			CreatedAtUTC: "2026-12-16 10:06:00 UTC",
		},
	)
	fake.setSearch(deltaSearchHit{ID: "parent", Repositories: []string{"agentsview"}})
	fake.setTree(deltaTreePage{
		RootID: "parent",
		Threads: []deltaTreeRow{
			{ID: "subagent", ParentID: "parent", Name: "Subagent thread", Kind: "plain", AgentSpawned: true},
			{ID: "fork", ParentID: "parent", Name: "Forked subthread", Kind: "plain"},
		},
	})
	fake.setTranscript("parent",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
		deltaFullMsg{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:00:05.000Z"},
	)
	fake.setTranscript("subagent",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:05:01.000Z"},
	)
	fake.setTranscript("fork",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:06:01.000Z"},
	)
	fake.setWatch("parent",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"split the work"}`),
		deltaTestItem(
			"tool_call", "turn-1", "openai-subscribed/gpt-6.2-sol", 1797390001500,
			`{"toolCallId":"call_spawn","name":"spawn_subthread",`+
				`"rawInput":{"profile":"worker"},`+
				`"rawOutput":{"thread_id":"subagent","status":"started"}}`,
		),
		deltaTestItem(
			"agent_message", "turn-1", "openai-subscribed/gpt-6.2-sol", 1797390002000,
			`{"text":"delegated"}`,
		),
	)
	fake.setWatch("subagent",
		deltaTestItem("user_message", "", "owner", 1797390301000, `{"text":"do the thing"}`),
		deltaTestItem("agent_message", "turn-1", "openai-subscribed/gpt-6.2-sol", 1797390302000, `{"text":"did it"}`),
	)
	fake.setWatch("fork",
		deltaTestItem("user_message", "", "owner", 1797390361000, `{"text":"try another way"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 3)

	results := map[string]ParseResult{}
	for _, source := range members {
		outcome, err := provider.Parse(ctx, ParseRequest{Source: source, Machine: "local"})
		require.NoError(t, err)
		require.True(t, outcome.ResultSetComplete)
		require.True(t, outcome.ForceReplace)
		require.Len(t, outcome.Results, 1)
		results[outcome.Results[0].Result.Session.ID] = outcome.Results[0].Result
	}

	parent := results["delta:parent"]
	assert.Equal(t, "Parent thread", parent.Session.SessionName)
	assert.True(t, parent.Session.SessionNamePresent)
	assert.Equal(t, "agentsview", parent.Session.Project)
	assert.Equal(t, "split the work", parent.Session.FirstMessage)
	assert.Equal(t, RelNone, parent.Session.RelationshipType)
	assert.Empty(t, parent.Session.ParentSessionID)
	assert.Equal(t, VirtualSourcePath(fake.store, "parent"), parent.Session.File.Path)
	require.Len(t, parent.Messages, 2)
	assistant := parent.Messages[1]
	require.Len(t, assistant.ToolCalls, 1)
	assert.Equal(t, "delta:subagent", assistant.ToolCalls[0].SubagentSessionID,
		"the spawn tool output links the child thread")
	assert.Equal(t, "openai-subscribed/gpt-6.2-sol", assistant.Model)
	assert.Equal(t, "delegated", assistant.Content)

	subagent := results["delta:subagent"]
	assert.Equal(t, "delta:parent", subagent.Session.ParentSessionID)
	assert.Equal(t, RelSubagent, subagent.Session.RelationshipType)
	assert.Equal(t, AgentDelta, subagent.Session.Agent)

	fork := results["delta:fork"]
	assert.Equal(t, "delta:parent", fork.Session.ParentSessionID)
	assert.Equal(t, RelContinuation, fork.Session.RelationshipType,
		"a forked subthread is a continuation of its parent, not a subagent")

	// The stored session mtime and boundary digest must equal the fingerprint's
	// so an unchanged thread is skipped on the next pass.
	var parentSource SourceRef
	for _, source := range members {
		if source.DisplayPath == VirtualSourcePath(fake.store, "parent") {
			parentSource = source
		}
	}
	require.NotEmpty(t, parentSource.DisplayPath)
	parentFingerprint, err := provider.Fingerprint(ctx, parentSource)
	require.NoError(t, err)
	assert.Equal(t, parentFingerprint.MTimeNS, parent.Session.File.Mtime)
	assert.Equal(t, parentFingerprint.Hash, parent.Session.File.Hash)
}

func TestDeltaProviderContainerParse(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "parent", Name: "Parent", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
		deltaThreadMeta{ID: "child", Name: "Child", CreatedAtUTC: "2026-12-16 10:05:00 UTC"},
	)
	fake.setTree(deltaTreePage{
		RootID: "parent",
		Threads: []deltaTreeRow{
			{ID: "child", ParentID: "parent", AgentSpawned: true},
		},
	})
	fake.setTranscript("parent",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	// The child thread's transcript cannot be read: it must become a per-session
	// source error while the parent still parses.
	fake.setWatch("parent",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"root"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	containers, err := provider.Discover(context.Background())
	require.NoError(t, err)
	require.Len(t, containers, 1)

	outcome, err := provider.Parse(context.Background(), ParseRequest{
		Source: containers[0], Machine: "local",
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "delta:parent", outcome.Results[0].Result.Session.ID)
	require.Len(t, outcome.SourceErrors, 1)
	assert.Equal(t, "delta:child", outcome.SourceErrors[0].SessionID)
	assert.False(t, outcome.SourceErrors[0].Retryable)
}

func TestDeltaProviderContainerParseIsolatesThreadTimeouts(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "slow", Name: "Slow", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
		deltaThreadMeta{ID: "quick", Name: "Quick", CreatedAtUTC: "2026-12-16 10:01:00 UTC"},
	)
	fake.setTranscript("slow",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setTranscript("quick",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:01:01.000Z"},
	)
	fake.setWatch("quick",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"still parsed"}`),
	)

	previous := deltaCLIWatchTimeout
	deltaCLIWatchTimeout = 150 * time.Millisecond
	t.Cleanup(func() { deltaCLIWatchTimeout = previous })
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "hang-watch-slow"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	containers, err := provider.Discover(context.Background())
	require.NoError(t, err)
	require.Len(t, containers, 1)
	outcome, err := provider.Parse(context.Background(), ParseRequest{Source: containers[0]})
	require.NoError(t, err)
	// Only the hung thread fails; the store's other threads still parse.
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "delta:quick", outcome.Results[0].Result.Session.ID)
	require.Len(t, outcome.SourceErrors, 1)
	assert.Equal(t, "delta:slow", outcome.SourceErrors[0].SessionID)
	assert.ErrorIs(t, outcome.SourceErrors[0].Err, errDeltaCLITimeout)
}

// A Delta store that is present but cannot be listed through the CLI must fail
// discovery. An empty answer would be read as proof of absence and retire every
// archived Delta session.
func TestDeltaProviderMissingCLIErrorsDiscovery(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread"})
	provider := newDeltaProvider(t, fake.root)
	discoverer, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)

	t.Run("override missing", func(t *testing.T) {
		t.Setenv(DeltaCLIEnvVar, filepath.Join(t.TempDir(), "no-delta"))
		err := discoverer.DiscoverEach(context.Background(), func(SourceRef) error {
			return nil
		})
		require.Error(t, err)
	})

	t.Run("not on PATH", func(t *testing.T) {
		t.Setenv(DeltaCLIEnvVar, "")
		t.Setenv("PATH", t.TempDir())
		err := discoverer.DiscoverEach(context.Background(), func(SourceRef) error {
			return nil
		})
		require.Error(t, err)
	})

	t.Run("root without a store", func(t *testing.T) {
		plain := newDeltaProvider(t, t.TempDir())
		plainDiscoverer, ok := plain.(StreamingDiscoverer)
		require.True(t, ok)
		require.NoError(t, plainDiscoverer.DiscoverEach(
			context.Background(), func(SourceRef) error { return nil },
		))
	})
}

func TestDeltaProviderPropagatesContextCancellation(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("thread-1",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	containers, err := provider.Discover(context.Background())
	require.NoError(t, err)
	require.Len(t, containers, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = provider.Fingerprint(ctx, members[0])
	assert.ErrorIs(t, err, context.Canceled)
	_, err = provider.Parse(ctx, ParseRequest{Source: members[0]})
	assert.ErrorIs(t, err, context.Canceled)
	_, err = provider.Parse(ctx, ParseRequest{Source: containers[0]})
	assert.ErrorIs(t, err, context.Canceled,
		"a cancelled pass must abandon the store, not record every thread as a failed source")
}

// A thread with neither a message boundary nor a creation time has no watermark
// of its own. The store's mtime stands in for it, and the parse result reports
// that same value so the engine's unchanged-skip stays reachable.
func TestDeltaProviderZeroWatermarkMatchesParseFileMtime(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "timeless", Name: "Timeless"})
	fake.setTranscript("timeless")
	fake.setWatch("timeless",
		deltaTestItem("user_message", "", "owner", 0, `{"text":"no timestamp"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)

	fingerprint, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.NotZero(t, fingerprint.MTimeNS,
		"a thread with no timestamps falls back to the store's mtime")

	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, fingerprint.MTimeNS, outcome.Results[0].Result.Session.File.Mtime)
}

func TestDeltaProviderEmptyStoreRetiresStoredThreads(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	provider := newDeltaProvider(t, fake.root)
	containers, err := provider.Discover(context.Background())
	require.NoError(t, err)
	require.Len(t, containers, 1)

	outcome, err := provider.Parse(context.Background(), ParseRequest{Source: containers[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a present store with no threads retires every stored member of it")
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

// A thread whose replay carries no items falls back to the thread metadata for
// its summary, start time, and end time.
func TestDeltaProviderThreadWithNoItemsUsesThreadMetadata(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID:           "empty",
		Name:         "Empty thread",
		Summary:      "nothing was recorded locally",
		CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("empty")
	fake.setWatch("empty")

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Equal(t, "Empty thread", session.SessionName)
	assert.Equal(t, "nothing was recorded locally", session.FirstMessage)
	assert.Equal(t, deltaParseThreadTime("2026-12-16 10:00:00 UTC"), session.StartedAt)
	assert.Equal(t, session.StartedAt, session.EndedAt)
	assert.Zero(t, session.MessageCount)
}

// A thread deleted while its transcript is being replayed must retire, not be
// written out with no name, no project, and no lineage.
func TestDeltaProviderThreadDeletedMidReplayRetires(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "vanishing", Name: "Vanishing", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("vanishing",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("vanishing",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	// Serving the watch replay drops the thread from the listing and advances the
	// store, mirroring a deletion in the Delta app during the replay.
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "drop-watch-vanishing"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(
		context.Background(), ParseRequest{Source: members[0], Machine: "local"},
	)
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace)
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

// The base looks membership up by source path, so the batch map must be keyed by
// the virtual member path rather than the raw thread ID.
func TestDeltaBatchMemberPresentKeysByVirtualPath(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "kept", Name: "Kept", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	container := multiSessionSource{
		Root: fake.root, Path: fake.store, Container: fake.store,
	}
	members := []multiSessionSource{
		{
			Root: fake.root, Path: VirtualSourcePath(fake.store, "kept"),
			Container: fake.store, MemberID: "kept",
		},
		{
			Root: fake.root, Path: VirtualSourcePath(fake.store, "gone"),
			Container: fake.store, MemberID: "gone",
		},
	}

	present := deltaBatchMemberPresent(t.Context(), container, members)
	assert.True(t, present[members[0].Path])
	assert.False(t, present[members[1].Path])
	_, keyedByThreadID := present["kept"]
	assert.False(t, keyedByThreadID,
		"membership is keyed by the virtual source path the base looks up")
}

// A turn the app is still streaming keeps its last boundary timestamp but grows
// its boundary offsets, which must still read as fresh content.
func TestDeltaProviderBoundaryDigestTracksStreamingContent(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "streaming", Name: "Streaming", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	boundaries := func(assistantEnd int64) []deltaFullMsg {
		return []deltaFullMsg{
			{
				Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z",
				StartByte: 1, EndByte: 100,
			},
			{
				Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:00:05.000Z",
				StartByte: 100, EndByte: assistantEnd,
			},
		}
	}
	fake.setTranscript("streaming", boundaries(400)...)
	fake.setWatch("streaming",
		deltaTestItem("agent_message", "turn-1", "provider/model", 1797390005000, `{"text":"partial"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)

	first, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	require.NotEmpty(t, first.Hash)
	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, first.Hash, outcome.Results[0].Result.Session.File.Hash,
		"the stored boundary digest must match the fingerprint so unchanged-skip works")

	fake.setTranscript("streaming", boundaries(900)...)
	fake.touch()
	later, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, first.MTimeNS, later.MTimeNS,
		"the last boundary keeps its start timestamp while the turn streams")
	assert.NotEqual(t, first.Hash, later.Hash,
		"growing boundary offsets are a content change")
}

// A failed thread search must not read as "no repositories" and clear stored
// project attribution.
func TestDeltaProviderSearchFailurePreservesProjectAttribution(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setSearch(deltaSearchHit{ID: "thread-1", Repositories: []string{"agentsview"}})
	provider := newDeltaProvider(t, fake.root)

	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	require.Equal(t, "agentsview", members[0].ProjectHint)

	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "search-fail"), nil, 0o644,
	))
	fake.touch()
	members = deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	assert.Equal(t, "agentsview", members[0].ProjectHint,
		"a transient search failure keeps the previous attribution")
}

// A rename, a new title, a summary change, or a moved parent link each move the
// freshness digest even though no message boundary changed.
func TestDeltaProviderMetadataChangeMovesDigest(t *testing.T) {
	cases := []struct {
		name  string
		setup func(fake *deltaFakeCLI)
		edit  func(fake *deltaFakeCLI)
	}{
		{
			name: "thread name",
			edit: func(fake *deltaFakeCLI) {
				fake.setList(deltaThreadMeta{
					ID: "thread-1", Name: "New name", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
				})
			},
		},
		{
			name: "generated title",
			edit: func(fake *deltaFakeCLI) {
				fake.setList(deltaThreadMeta{
					ID: "thread-1", Name: "Old name", GeneratedTitle: "Generated title",
					CreatedAtUTC: "2026-12-16 10:00:00 UTC",
				})
			},
		},
		{
			name: "summary",
			edit: func(fake *deltaFakeCLI) {
				fake.setList(deltaThreadMeta{
					ID: "thread-1", Name: "Old name", Summary: "summarized work",
					CreatedAtUTC: "2026-12-16 10:00:00 UTC",
				})
			},
		},
		{
			name: "project attribution",
			edit: func(fake *deltaFakeCLI) {
				fake.setSearch(deltaSearchHit{ID: "thread-1", Repositories: []string{"new-repo"}})
			},
		},
		{
			name: "creation time",
			edit: func(fake *deltaFakeCLI) {
				fake.setList(deltaThreadMeta{
					ID: "thread-1", Name: "Old name", CreatedAtUTC: "2026-12-16 11:00:00 UTC",
				})
			},
		},
		{
			name: "parent link",
			edit: func(fake *deltaFakeCLI) {
				fake.setTree(deltaTreePage{
					RootID: "parent",
					Threads: []deltaTreeRow{
						{ID: "thread-1", ParentID: "parent", AgentSpawned: true},
					},
				})
			},
		},
		{
			name: "agent-spawned flag",
			setup: func(fake *deltaFakeCLI) {
				fake.setTree(deltaTreePage{
					RootID: "parent",
					Threads: []deltaTreeRow{
						{ID: "thread-1", ParentID: "parent", AgentSpawned: true},
					},
				})
			},
			edit: func(fake *deltaFakeCLI) {
				fake.setTree(deltaTreePage{
					RootID: "parent",
					Threads: []deltaTreeRow{
						{ID: "thread-1", ParentID: "parent", AgentSpawned: false},
					},
				})
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			fake := newDeltaFakeCLI(t)
			fake.setList(deltaThreadMeta{
				ID: "thread-1", Name: "Old name", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
			})
			fake.setSearch(deltaSearchHit{ID: "thread-1", Repositories: []string{"old-repo"}})
			fake.setTranscript("thread-1",
				deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
			)
			if tt.setup != nil {
				tt.setup(fake)
			}
			provider := newDeltaProvider(t, fake.root)
			ctx := context.Background()
			members := deltaDiscoverAll(t, provider)
			require.Len(t, members, 1)
			before, err := provider.Fingerprint(ctx, members[0])
			require.NoError(t, err)

			tt.edit(fake)
			fake.touch()
			after, err := provider.Fingerprint(ctx, members[0])
			require.NoError(t, err)
			assert.NotEqual(t, before.Hash, after.Hash, "a metadata change is a content change")
			assert.Equal(t, before.MTimeNS, after.MTimeNS,
				"the message watermark did not move")
		})
	}
}

// A store write between the replay and the details read must not stamp the old
// replay with the newer fingerprint: the read is retried and reports the newer
// state's content and digest.
func TestDeltaProviderStaleReplayIsReRead(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("thread-1",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"old text"}`),
	)
	// The first replay of the store moves it: while the replay is still being
	// emitted, a second message appears in the projection, the replay, and the
	// store's mtime.
	fake.writeJSON("stale-show-thread-1.json", []deltaThreadTranscript{{
		ID: "thread-1",
		Messages: []deltaFullMsg{
			{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
			{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:05:00.000Z"},
		},
	}})
	fake.writeWatchFixture("stale-watch-thread-1.items", false,
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"old text"}`),
	)
	fake.writeWatchFixture("stale-watch-thread-1.items.next", true,
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"old text"}`),
		deltaTestItem("agent_message", "turn-1", "provider/model", 1797390300000, `{"text":"new reply"}`),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "stale-watch-thread-1"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	// The engine parses with the fingerprint it read before the parse started.
	stale, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(ctx, ParseRequest{
		Source: members[0], Fingerprint: stale, Machine: "local",
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	require.NotEmpty(t, result.Messages)
	assert.Equal(t, "new reply", result.Messages[len(result.Messages)-1].Content,
		"the parsed content must come from the state its digest describes")

	fresh, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, fresh.Hash, result.Session.File.Hash,
		"the parse keeps the digest of the content it read over the stale request fingerprint")
	assert.Equal(t, fresh.MTimeNS, result.Session.File.Mtime)
}

// A live Delta app can write the store throughout a read, so exhausting the
// retries returns the last read rather than failing the session. The details
// were read before the replay, so the next pass still sees the newer store and
// reparses instead of skipping it.
func TestDeltaProviderContinuouslyMovingStoreStillParses(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.writeWatchFixture("watch-thread-1.jsonl", false,
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"old text"}`),
	)
	fake.writeWatchFixture("moving-watch-thread-1.next", false,
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"old text"}`),
		deltaTestItem("agent_message", "turn-1", "provider/model", 1797390300000, `{"text":"new reply"}`),
	)
	// Every replay moves the store: the first replay advances the projection and
	// transcript to state 2, and the second replay advances only the projection to
	// state 3 while returning the state-2 transcript. The parse keeps the state-2
	// details, so its stored digest stays older than the store and a later pass
	// reparses instead of skipping state 3.
	fake.writeJSON("moving-show-thread-1.state2", []deltaThreadTranscript{{
		ID: "thread-1",
		Messages: []deltaFullMsg{
			{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
			{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:05:00.000Z"},
		},
	}})
	fake.writeJSON("moving-show-thread-1.state3", []deltaThreadTranscript{{
		ID: "thread-1",
		Messages: []deltaFullMsg{
			{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
			{Number: 2, Role: "assistant", CreatedAtUTC: "2026-12-16T10:05:00.000Z"},
			{Number: 3, Role: "assistant", CreatedAtUTC: "2026-12-16T10:10:00.000Z"},
		},
	}})
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "moving-watch-thread-1"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	require.NotEmpty(t, result.Messages)
	assert.Equal(t, "new reply", result.Messages[len(result.Messages)-1].Content)
	fresh, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.NotEqual(t, fresh.Hash, result.Session.File.Hash,
		"the stored digest is older than the store, so the next pass reparses")
}

// A failing retry keeps the earlier completed read instead of losing the
// session to a transient CLI error while the store was already moving.
func TestDeltaProviderRetryErrorKeepsEarlierRead(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("thread-1",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.writeWatchFixture("watch-thread-1.jsonl", false,
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "retry-watch-thread-1"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	require.NotEmpty(t, result.Messages)
	assert.Equal(t, "hi", result.Messages[0].Content)
}

// A context that expires during the thread search abandons the snapshot instead
// of caching it as an account with no project attribution.
func TestDeltaProviderCancellationDuringSearchPropagates(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "search-hang"), nil, 0o644,
	))
	provider := newDeltaProvider(t, fake.root)
	discoverer, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := discoverer.DiscoverEach(ctx, func(SourceRef) error { return nil })
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// A parent ID that is not a valid session ID leaves the thread a root rather
// than classifying it as a child of something that cannot be addressed.
func TestDeltaProviderMalformedParentLeavesRoot(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "child", Name: "Child", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTree(deltaTreePage{
		RootID: "root",
		Threads: []deltaTreeRow{
			{ID: "child", ParentID: "../escape", AgentSpawned: true},
		},
	})
	fake.setTranscript("child",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("child",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(
		context.Background(), ParseRequest{Source: members[0], Machine: "local"},
	)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Empty(t, session.ParentSessionID)
	assert.Equal(t, RelNone, session.RelationshipType)
}

// A cold process that cannot read the thread list's project attribution has
// nothing trustworthy to report: the failure stands so the scope is retried
// instead of caching an account whose threads all lost their project.
func TestDeltaProviderColdSearchFailureErrors(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "search-fail"), nil, 0o644,
	))
	provider := newDeltaProvider(t, fake.root)
	discoverer, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)
	err := discoverer.DiscoverEach(context.Background(), func(SourceRef) error {
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delta thread search")

	// The failed build was not cached: once search works the account lists.
	require.NoError(t, os.Remove(filepath.Join(fake.fixtures, "search-fail")))
	fake.setSearch(deltaSearchHit{ID: "thread-1", Repositories: []string{"agentsview"}})
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	assert.Equal(t, "agentsview", members[0].ProjectHint)
}

// A thread deleted between the details read and the watch startup makes the CLI
// refuse the replay; the deletion must retire the session, not surface as a
// per-source failure.
func TestDeltaProviderThreadDeletedBeforeReplayRetires(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "vanishing", Name: "Vanishing", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("vanishing",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("vanishing",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	// The replay refuses: by the time the watch starts, the thread is gone.
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "gone-watch-vanishing"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(
		context.Background(), ParseRequest{Source: members[0], Machine: "local"},
	)
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
	assert.Empty(t, outcome.SourceErrors)
}

// The snapshot cache prefers the build that read project attribution fresh over
// one that carried the previous map forward, and never lets an older store
// version displace a newer one unless the store on disk no longer reports it.
func TestDeltaPublishSnapshotKeepsFreshProjects(t *testing.T) {
	storePath := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), deltaStoreDBName)
		require.NoError(t, os.WriteFile(path, []byte("store"), 0o644))
		t.Cleanup(func() {
			deltaStoreCache.mu.Lock()
			delete(deltaStoreCache.containers, path)
			deltaStoreCache.mu.Unlock()
		})
		return path
	}
	build := func(store string, version int64, projects map[string]string, carried bool) *deltaContainerSnapshot {
		return &deltaContainerSnapshot{
			store:           store,
			version:         version,
			projects:        projects,
			projectsCarried: carried,
			lineage:         map[string]deltaLineageRow{},
			stamps:          map[string]deltaThreadStamp{},
		}
	}

	t.Run("carried map cannot displace a fresh one", func(t *testing.T) {
		store := storePath(t)
		version := deltaStoreVersion(store)
		fresh := build(store, version, map[string]string{"thread-1": "new-repo"}, false)
		carried := build(store, version, map[string]string{"thread-1": "old-repo"}, true)

		assert.Same(t, fresh, deltaPublishSnapshot(store, fresh))
		assert.Same(t, fresh, deltaPublishSnapshot(store, carried))

		duplicate := build(store, version, map[string]string{"thread-1": "other-repo"}, false)
		assert.Same(t, fresh, deltaPublishSnapshot(store, duplicate),
			"a same-version duplicate build keeps the installed snapshot")
	})

	t.Run("fresh map displaces a carried one", func(t *testing.T) {
		store := storePath(t)
		version := deltaStoreVersion(store)
		carried := build(store, version, map[string]string{"thread-1": "old-repo"}, true)
		fresh := build(store, version, map[string]string{"thread-1": "new-repo"}, false)

		assert.Same(t, carried, deltaPublishSnapshot(store, carried))
		assert.Same(t, fresh, deltaPublishSnapshot(store, fresh))
	})

	t.Run("stale build keeps the snapshot the disk still reports", func(t *testing.T) {
		store := storePath(t)
		disk := deltaStoreVersion(store)
		current := build(store, disk, nil, false)
		stale := build(store, disk-1, nil, false)

		assert.Same(t, current, deltaPublishSnapshot(store, current))
		assert.Same(t, current, deltaPublishSnapshot(store, stale))
	})

	t.Run("a newer version installs over an older one", func(t *testing.T) {
		store := storePath(t)
		disk := deltaStoreVersion(store)
		older := build(store, disk-1, nil, false)
		newer := build(store, disk, nil, false)

		assert.Same(t, older, deltaPublishSnapshot(store, older))
		assert.Same(t, newer, deltaPublishSnapshot(store, newer))
	})

	t.Run("a version the disk no longer reports is replaced", func(t *testing.T) {
		store := storePath(t)
		disk := deltaStoreVersion(store)
		stale := build(store, disk+5, nil, false)
		current := build(store, disk, nil, false)

		assert.Same(t, stale, deltaPublishSnapshot(store, stale))
		assert.Same(t, current, deltaPublishSnapshot(store, current),
			"a restored or replaced store must not pin a snapshot forever")
	})
}

// A lineage read that failed degrades to a root for that store version, and the
// next store write re-reads the tree so the child gets its parent.
func TestDeltaProviderLineageRecoversOnNextStoreVersion(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "child", Name: "Child", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("child",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("child",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	// No tree fixture yet: the fake CLI exits 1 for `thread tree`.
	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Empty(t, outcome.Results[0].Result.Session.ParentSessionID)
	degraded, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	repeated, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, degraded, repeated, "the degraded read stays stable within a store version")

	fake.setTree(deltaTreePage{
		RootID: "parent",
		Threads: []deltaTreeRow{
			{ID: "child", ParentID: "parent", AgentSpawned: true},
		},
	})
	// Same store version: the cached degrade stands until the store is written.
	still, err := provider.Fingerprint(ctx, members[0])
	require.NoError(t, err)
	assert.Equal(t, degraded, still)

	fake.touch()
	outcome, err = provider.Parse(ctx, ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "delta:parent", outcome.Results[0].Result.Session.ParentSessionID)
	assert.Equal(t, RelSubagent, outcome.Results[0].Result.Session.RelationshipType)
}

func TestDeltaProviderStoredVirtualPathFreshness(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread"})
	provider := newDeltaProvider(t, fake.root)
	path := VirtualSourcePath(fake.store, "thread-1")
	ctx := context.Background()

	found, ok, err := provider.FindSource(ctx, FindSourceRequest{
		StoredFilePath: path, RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, path, found.DisplayPath)

	// The thread is deleted from the still-present store: the stored virtual path
	// must stop resolving fresh.
	fake.setList(deltaThreadMeta{ID: "other", Name: "Other"})
	fake.touch()
	_, ok, err = provider.FindSource(ctx, FindSourceRequest{
		StoredFilePath: path, RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestDeltaProviderDeletedMemberTombstone(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "surviving", Name: "Surviving", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
	)
	fake.setWatch("surviving",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"kept"}`),
	)
	survivingPath := VirtualSourcePath(fake.store, "surviving")
	deletedPath := VirtualSourcePath(fake.store, "deleted")

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()

	changed, err := provider.SourcesForChangedPath(ctx, ChangedPathRequest{
		Path:              fake.store,
		EventKind:         "write",
		WatchRoot:         filepath.Dir(fake.store),
		StoredSourcePaths: []string{survivingPath, deletedPath},
	})
	require.NoError(t, err)
	// The surviving thread refreshes on the scheduled pass; only the deleted
	// thread is emitted here, and the store is not fanned out as a source.
	require.Len(t, changed, 1)
	assert.Equal(t, deletedPath, changed[0].DisplayPath)

	fingerprint, err := provider.Fingerprint(ctx, changed[0])
	require.NoError(t, err)
	assert.Zero(t, fingerprint.Size, "a deleted thread fingerprint carries no store size")
	assert.Zero(t, fingerprint.MTimeNS, "a deleted thread fingerprint carries no store mtime")
	assert.Empty(t, fingerprint.Hash)

	outcome, err := provider.Parse(ctx, ParseRequest{Source: changed[0], Fingerprint: fingerprint})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a thread deleted from a present store is force-replaced out of the archive")
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDeltaProviderDeletedMemberRetiresSession(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "surviving", Name: "Surviving", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
	)
	fake.setWatch("surviving",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"kept"}`),
	)
	deletedPath := VirtualSourcePath(fake.store, "deleted")

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()

	// A thread the store no longer lists is a member source the engine still
	// holds from an earlier pass.
	deleted := SourceRef{
		Provider:       AgentDelta,
		Key:            deletedPath,
		DisplayPath:    deletedPath,
		FingerprintKey: deletedPath,
	}
	fingerprint, err := provider.Fingerprint(ctx, deleted)
	require.NoError(t, err)
	assert.Zero(t, fingerprint.Size, "a deleted thread fingerprint carries no store size")
	assert.Zero(t, fingerprint.MTimeNS, "a deleted thread fingerprint carries no store mtime")
	assert.Empty(t, fingerprint.Hash)

	outcome, err := provider.Parse(ctx, ParseRequest{Source: deleted, Fingerprint: fingerprint})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.True(t, outcome.ForceReplace,
		"a thread deleted from a present store is force-replaced out of the archive")
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDeltaProviderDeletedStorePreservesSessions(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC"})
	require.NoError(t, os.Remove(fake.store))

	provider := newDeltaProvider(t, fake.root)
	ctx := context.Background()
	changed, err := provider.SourcesForChangedPath(ctx, ChangedPathRequest{
		Path:              fake.store,
		EventKind:         "remove",
		WatchRoot:         filepath.Dir(fake.store),
		StoredSourcePaths: []string{VirtualSourcePath(fake.store, "thread-1")},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, fake.store, changed[0].DisplayPath)

	outcome, err := provider.Parse(ctx, ParseRequest{Source: changed[0]})
	require.NoError(t, err)
	assert.True(t, outcome.ResultSetComplete)
	assert.False(t, outcome.ForceReplace,
		"a vanished store preserves archived sessions")
	assert.Equal(t, SkipNoSession, outcome.SkipReason)
	assert.Empty(t, outcome.Results)
}

func TestDeltaProviderRejectsInvalidStoredVirtualPaths(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC"})

	provider := newDeltaProvider(t, fake.root)
	for _, path := range []string{
		fake.store + "#",
		VirtualSourcePath(fake.store, "../escape"),
		VirtualSourcePath(filepath.Join(fake.root, "user_other", deltaStoreDBName), "thread-1"),
		VirtualSourcePath(filepath.Join(fake.root, "debug", deltaStoreDBName), "thread-1"),
	} {
		_, ok, err := provider.FindSource(context.Background(), FindSourceRequest{
			StoredFilePath: path, RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.Falsef(t, ok, "path %q must not resolve", path)
	}
}

func TestDeltaProviderLineageFromChildTreeCall(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(
		deltaThreadMeta{ID: "root", Name: "Root", CreatedAtUTC: "2026-12-16 10:00:00 UTC"},
		deltaThreadMeta{ID: "child", Name: "Child", CreatedAtUTC: "2026-12-16 10:05:00 UTC"},
	)
	// Delta's tree projection answers with the whole tree containing the
	// requested thread, keyed here by the child so the contract is pinned.
	fake.setTreeFor("child", deltaTreePage{
		RootID: "root",
		Threads: []deltaTreeRow{
			{ID: "child", ParentID: "root", AgentSpawned: true},
		},
	})
	fake.setTranscript("child",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:05:01.000Z"},
	)
	fake.setWatch("child",
		deltaTestItem("user_message", "", "owner", 1797390301000, `{"text":"child work"}`),
	)

	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 2)
	var child SourceRef
	for _, source := range members {
		if source.DisplayPath == VirtualSourcePath(fake.store, "child") {
			child = source
		}
	}
	require.NotEmpty(t, child.DisplayPath)
	outcome, err := provider.Parse(context.Background(), ParseRequest{Source: child, Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Equal(t, "delta:root", session.ParentSessionID)
	assert.Equal(t, RelSubagent, session.RelationshipType)
}

func TestDeltaProviderLineageErrorDegradesToRoot(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "orphan", Name: "Orphan", CreatedAtUTC: "2026-12-16 10:00:00 UTC"})
	fake.setTranscript("orphan",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("orphan",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"still readable"}`),
	)
	// No tree fixture at all: the fake CLI exits 1 for `thread tree`.

	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	outcome, err := provider.Parse(context.Background(), ParseRequest{Source: members[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Equal(t, "delta:orphan", session.ID)
	assert.Empty(t, session.ParentSessionID, "losing lineage must not lose the conversation")
	assert.Equal(t, RelNone, session.RelationshipType)
}

// A thread tree read that times out is not a missing parent: the thread fails so
// the next pass retries it instead of caching a root.
func TestDeltaProviderLineageTimeoutIsAnError(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{
		ID: "child", Name: "Child", CreatedAtUTC: "2026-12-16 10:00:00 UTC",
	})
	fake.setTranscript("child",
		deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"},
	)
	fake.setWatch("child",
		deltaTestItem("user_message", "", "owner", 1797390001000, `{"text":"hi"}`),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "hang-tree"), nil, 0o644,
	))
	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	// Shorten the request deadline only for the parse, so listing and search are
	// never raced by the fake CLI's startup cost.
	previous := deltaCLIRequestTimeout
	deltaCLIRequestTimeout = 300 * time.Millisecond
	t.Cleanup(func() { deltaCLIRequestTimeout = previous })
	_, err := provider.Parse(
		context.Background(), ParseRequest{Source: members[0], Machine: "local"},
	)
	require.Error(t, err)
	assert.ErrorIs(t, err, errDeltaCLITimeout)
}

func TestDeltaProviderMemberParseSurfacesTimeout(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread", CreatedAtUTC: "2026-12-16 10:00:00 UTC"})
	fake.setTranscript("thread-1", deltaFullMsg{Number: 1, Role: "user", CreatedAtUTC: "2026-12-16T10:00:01.000Z"})

	previous := deltaCLIWatchTimeout
	deltaCLIWatchTimeout = 150 * time.Millisecond
	t.Cleanup(func() { deltaCLIWatchTimeout = previous })
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "hang-watch-thread-1"), nil, 0o644,
	))

	provider := newDeltaProvider(t, fake.root)
	members := deltaDiscoverAll(t, provider)
	require.Len(t, members, 1)
	_, err := provider.Parse(context.Background(), ParseRequest{Source: members[0]})
	require.Error(t, err)
	assert.True(t, errors.Is(err, errDeltaCLITimeout), "err = %v", err)
}
