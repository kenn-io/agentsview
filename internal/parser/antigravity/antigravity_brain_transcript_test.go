package antigravity

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// antigravityBrainTranscriptFixture is a four-entry plaintext brain
// transcript. Entry order in the file is deliberately not step order: the
// last two steps are written newest-first so the parse has to sort by
// step_index. step_index 2 is missing because a step that produces no entry
// leaves a gap, which real transcripts do.
const antigravityBrainTranscriptFixture = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-05-20T21:41:49Z","content":"list the files in the project"}
{"step_index":1,"source":"SYSTEM","type":"CONVERSATION_HISTORY","status":"DONE","created_at":"2026-05-20T21:41:50Z"}
{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-05-20T21:41:52Z","content":"there are three files","thinking":"the listing is short enough to answer directly"}
{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-05-20T21:41:51Z","tool_calls":[{"name":"list_dir","args":{"DirectoryPath":"/w/p","toolAction":"Listed directory","toolSummary":"p"}}]}
`

// antigravityBrainTranscriptShort is a two-entry transcript, used where a
// test needs to tell two roots' copies of one conversation apart by their
// message counts.
const antigravityBrainTranscriptShort = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-05-20T22:10:00Z","content":"same conversation, other tree"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-05-20T22:10:01Z","content":"answered"}
`

func newAntigravityProviderForRoots(t *testing.T, roots ...string) parser.Provider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentAntigravity, parser.ProviderConfig{
		Roots:   roots,
		Machine: "devbox",
	})
	require.True(t, ok, "construct antigravity provider")
	return provider
}

// parseAntigravitySources parses every discovered source and returns the
// sessions, so a test can count what a resync over the tree would store.
func parseAntigravitySources(
	t *testing.T, provider parser.Provider, sources []parser.SourceRef,
) []parser.ParseResult {
	t.Helper()
	var results []parser.ParseResult
	for _, source := range sources {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source: source, Machine: "devbox",
		})
		require.NoError(t, err, "parse %s", source.DisplayPath)
		for _, result := range outcome.Results {
			results = append(results, result.Result)
		}
	}
	return results
}

func TestAntigravityBrainQuotedChangePaths(t *testing.T) {
	calls := antigravityBrainToolCalls(gjson.Parse(`[
		{"name":"edit_file","args":{"Path":"\"/w/a.go\""}},
		{"name":"write_file","args":{"Path":"\"/w/b.go\""}}
	]`))
	require.Len(t, calls, 2)
	assert.Equal(t, "/w/a.go", calls[0].FilePath)
	assert.Equal(t, "/w/b.go", calls[1].FilePath)
}

func TestAntigravityBrainReadPath(t *testing.T) {
	calls := antigravityBrainToolCalls(gjson.Parse(`[{"name":"read_file","args":{"Path":"/w/a.go"}}]`))
	require.Len(t, calls, 1)
	assert.Equal(t, "/w/a.go", calls[0].FilePath)
}

// TestAntigravityBrainTranscriptIsItsOwnSession pins the recovery this change
// exists for: a conversation whose conversations/<id>.pb stream is encrypted
// still has a plaintext transcript under brain/, and that transcript is the
// session when no conversations/<id>.db exists for the same id.
func TestAntigravityBrainTranscriptIsItsOwnSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "04385df3-99c4-4772-81a9-24fb6508046a"
	path := testjsonl.WriteAntigravityBrainTranscript(
		t, root, id, antigravityBrainTranscriptFixture,
	)
	provider := newAntigravityProviderForRoots(t, root)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err, "Discover")
	require.Len(t, sources, 1, "one source for the transcript")
	assert.Equal(t, path, sources[0].DisplayPath, "source path")

	results := parseAntigravitySources(t, provider, sources)
	require.Len(t, results, 1, "one session")
	sess := results[0].Session
	msgs := results[0].Messages

	assert.Equal(t, path, sess.File.Path, "session file path")
	assert.Equal(t, 4, sess.MessageCount,
		"one message per transcript entry")
	require.Len(t, msgs, 4, "messages")
	assert.Equal(t, 1, sess.UserMessageCount, "user messages")
	assert.Equal(t, "antigravity:"+id, sess.ID,
		"the session id is shared with the database representation")

	// Ordered by step_index, not by the order the lines appear in the file.
	assert.Equal(t,
		[]parser.RoleType{parser.RoleUser, parser.RoleSystem, parser.RoleAssistant, parser.RoleAssistant},
		[]parser.RoleType{msgs[0].Role, msgs[1].Role, msgs[2].Role, msgs[3].Role},
		"roles in step order")
	assert.Equal(t, []int{0, 1, 2, 3},
		[]int{msgs[0].Ordinal, msgs[1].Ordinal, msgs[2].Ordinal, msgs[3].Ordinal},
		"ordinals")
	assert.Equal(t, new("list the files in the project"), msgs[0].DialogueText,
		"user prompt carries visible dialogue")
	assert.True(t, msgs[1].IsSystem, "the SYSTEM entry is a system message")
	assert.Nil(t, msgs[1].DialogueText, "system rows leave dialogue unset")

	assert.True(t, msgs[2].HasToolUse, "step 3 calls a tool")
	assert.Equal(t, new(""), msgs[2].DialogueText,
		"tool-only step records explicit empty dialogue")
	require.Len(t, msgs[2].ToolCalls, 1, "tool calls on step 3")
	assert.Equal(t, "list_dir", msgs[2].ToolCalls[0].ToolName, "tool name")
	assert.Contains(t, msgs[2].ToolCalls[0].InputJSON, "DirectoryPath",
		"tool arguments are kept")

	assert.True(t, msgs[3].HasThinking, "step 4 carries reasoning")
	assert.Equal(t, "the listing is short enough to answer directly",
		msgs[3].ThinkingText, "thinking text")
	assert.Equal(t, "there are three files", msgs[3].Content, "content")
	assert.Equal(t, new("there are three files"), msgs[3].DialogueText,
		"assistant reply keeps prose without thinking")

	assert.Equal(t, "2026-05-20T21:41:49Z",
		sess.StartedAt.UTC().Format("2006-01-02T15:04:05Z"), "started_at")
	assert.Equal(t, "2026-05-20T21:41:52Z",
		sess.EndedAt.UTC().Format("2006-01-02T15:04:05Z"), "ended_at")

	// The stored session resolves back to its own file, so a later sync pass
	// re-parses the transcript instead of losing it.
	raw := strings.TrimPrefix(sess.ID, antigravityIDPrefix)
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: raw,
	})
	require.NoError(t, err, "FindSource")
	require.True(t, ok, "FindSource found the transcript")
	assert.Equal(t, path, found.DisplayPath, "round-trip path")
}

func TestAntigravityBrainTranscriptSharesDBSession(t *testing.T) {
	t.Parallel()
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	dbOnly := t.TempDir()
	writeAntigravityIDEProviderFixture(t, dbOnly, id)
	dbOnlyProvider := newAntigravityProviderForRoots(t, dbOnly)
	baseline := parseAntigravitySources(t, dbOnlyProvider,
		mustDiscoverAntigravity(t, dbOnlyProvider),
	)
	require.Len(t, baseline, 1, "one session from the database alone")

	both := t.TempDir()
	writeAntigravityIDEProviderFixture(t, both, id)
	testjsonl.WriteAntigravityBrainTranscript(
		t, both, id, antigravityBrainTranscriptFixture,
	)
	provider := newAntigravityProviderForRoots(t, both)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err, "Discover")
	require.Len(t, sources, 1, "the database is the only source")
	assert.Equal(t, filepath.Join(both, "conversations", id+".db"),
		sources[0].DisplayPath, "source path")
	var streamed []parser.SourceRef
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		streamed = append(streamed, source)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, sources, streamed, "streaming discovery yields the database only once")

	results := parseAntigravitySources(t, provider, sources)
	require.Len(t, results, 1, "one session, not two")
	assert.Equal(t, baseline[0].Messages, results[0].Messages, "the database supplies the transcript")
	assert.Equal(t, baseline[0].Session.ID, results[0].Session.ID,
		"the session keeps its conversation id")
}

func mustDiscoverAntigravity(t *testing.T, provider parser.Provider) []parser.SourceRef {
	t.Helper()
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err, "Discover")
	return sources
}

func TestAntigravityBrainTranscriptDiscoveryStreams(t *testing.T) {
	for _, sessions := range []int{8, 130} {
		t.Run(fmt.Sprintf("%d sessions", sessions), func(t *testing.T) {
			root := t.TempDir()
			for i := range sessions {
				testjsonl.WriteAntigravityBrainTranscript(t, root,
					fmt.Sprintf("00000000-0000-0000-0000-%012x", i), "{}\n")
			}
			provider := newAntigravityProviderForRoots(t, root)
			entriesRead := 0
			ctx := parser.WithStreamingDiscoveryBufferObserver(t.Context(), func(buffered int) {
				entriesRead += buffered
			})
			count := 0
			err := provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(parser.SourceRef) error {
				if count == 0 {
					require.Positive(t, entriesRead, "directory reads must be bounded and observed")
					assert.LessOrEqual(t, entriesRead, parser.StreamingDirectoryBatchSize,
						"yield the first transcript before reading the rest of the archive")
				}
				count++
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, sessions, count)
		})
	}
}

// TestAntigravityBrainChangedPathRouting pins where a write under brain/
// sends the sync. A brain/<id>/<file> artifact keeps routing to its database
// session exactly as before; a transcript routes to the database session when
// one exists and to itself when none does.
func TestAntigravityBrainChangedPathRouting(t *testing.T) {
	t.Run("artifact and transcript route to the database session", func(t *testing.T) {
		root := t.TempDir()
		id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		writeAntigravityIDEProviderFixture(t, root, id)
		transcript := testjsonl.WriteAntigravityBrainTranscript(
			t, root, id, antigravityBrainTranscriptFixture,
		)
		dbPath := filepath.Join(root, "conversations", id+".db")
		provider := newAntigravityProviderForRoots(t, root)

		for _, changed := range []string{
			filepath.Join(root, "brain", id, "plan.md"),
			transcript,
		} {
			sources, err := provider.SourcesForChangedPath(t.Context(),
				parser.ChangedPathRequest{Path: changed, EventKind: "write"})
			require.NoError(t, err, "SourcesForChangedPath %s", changed)
			require.Len(t, sources, 1, "one source for %s", changed)
			assert.Equal(t, dbPath, sources[0].DisplayPath,
				"routing for %s", changed)
		}
	})

	t.Run("a transcript with no database routes to itself", func(t *testing.T) {
		root := t.TempDir()
		id := "68b6d305-c8a9-45b4-96c8-fbaff15fa2f3"
		transcript := testjsonl.WriteAntigravityBrainTranscript(
			t, root, id, antigravityBrainTranscriptFixture,
		)
		provider := newAntigravityProviderForRoots(t, root)

		sources, err := provider.SourcesForChangedPath(t.Context(),
			parser.ChangedPathRequest{Path: transcript, EventKind: "write"})
		require.NoError(t, err, "SourcesForChangedPath")
		require.Len(t, sources, 1, "one source")
		assert.Equal(t, transcript, sources[0].DisplayPath, "routing")
	})

	t.Run("a deleted transcript still routes to itself", func(t *testing.T) {
		root := t.TempDir()
		id := "68b6d305-c8a9-45b4-96c8-fbaff15fa2f3"
		transcript := testjsonl.WriteAntigravityBrainTranscript(
			t, root, id, antigravityBrainTranscriptFixture,
		)
		require.NoError(t, os.Remove(transcript), "remove the transcript")
		provider := newAntigravityProviderForRoots(t, root)

		sources, err := provider.SourcesForChangedPath(t.Context(),
			parser.ChangedPathRequest{Path: transcript, EventKind: "remove"})
		require.NoError(t, err, "SourcesForChangedPath")
		require.Len(t, sources, 1,
			"a delete must reach the parse so the session can be cleared")
		assert.Equal(t, transcript, sources[0].DisplayPath, "routing")

		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source: sources[0], Machine: "devbox",
		})
		require.NoError(t, err, "Parse")
		assert.Empty(t, outcome.Results, "no session for a removed transcript")
		assert.Equal(t, parser.SkipNoSession, outcome.SkipReason, "skip reason")
	})

	t.Run("the brain watch plan includes the transcript", func(t *testing.T) {
		root := t.TempDir()
		provider := newAntigravityProviderForRoots(t, root)
		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err, "WatchPlan")
		var globs []string
		for _, watch := range plan.Roots {
			if watch.Path == filepath.Join(root, "brain") {
				globs = watch.IncludeGlobs
			}
		}
		assert.Contains(t, globs, "transcript.jsonl",
			"the brain watch must see transcript writes")
	})
}

// Copies in different roots share the same conversation identity.
func TestAntigravityTwoRootsShareConversationID(t *testing.T) {
	t.Parallel()
	first := t.TempDir()
	second := t.TempDir()
	id := "68b6d305-c8a9-45b4-96c8-fbaff15fa2f3"
	firstPath := testjsonl.WriteAntigravityBrainTranscript(
		t, first, id, antigravityBrainTranscriptFixture,
	)
	secondPath := testjsonl.WriteAntigravityBrainTranscript(
		t, second, id, antigravityBrainTranscriptShort,
	)

	byPath := func(results []parser.ParseResult) map[string]parser.ParsedSession {
		out := make(map[string]parser.ParsedSession, len(results))
		for _, result := range results {
			out[result.Session.File.Path] = result.Session
		}
		return out
	}

	provider := newAntigravityProviderForRoots(t, first, second)
	sources := mustDiscoverAntigravity(t, provider)
	require.Len(t, sources, 2, "one source per root")
	sessions := byPath(parseAntigravitySources(t, provider, sources))
	require.Len(t, sessions, 2, "one session per root")
	require.Contains(t, sessions, firstPath, "first root's session")
	require.Contains(t, sessions, secondPath, "second root's session")
	assert.Equal(t, sessions[firstPath].ID, sessions[secondPath].ID,
		"copies of one conversation must share their session id")
	assert.Equal(t, 4, sessions[firstPath].MessageCount, "first root messages")
	assert.Equal(t, 2, sessions[secondPath].MessageCount, "second root messages")

	// Same two sessions with the roots configured the other way round.
	reversed := newAntigravityProviderForRoots(t, second, first)
	reversedSessions := byPath(parseAntigravitySources(
		t, reversed, mustDiscoverAntigravity(t, reversed),
	))
	require.Len(t, reversedSessions, 2, "one session per root, reversed")
	assert.Equal(t, sessions[firstPath].ID, reversedSessions[firstPath].ID,
		"first root's session id depends on the walk order")
	assert.Equal(t, sessions[secondPath].ID, reversedSessions[secondPath].ID,
		"second root's session id depends on the walk order")
}

// TestAntigravityEncryptedStreamsStayUnstored is the guard on the recovery
// above. An AES-encrypted conversations/<id>.pb or implicit/<id>.pb with no
// key yields a session with no messages when a provider is pointed at it,
// and a session row is all the archive needs to call the file stored. So the
// count of Antigravity sessions over a tree of encrypted streams must not
// rise: only the plaintext transcript becomes a session.
func TestAntigravityEncryptedStreamsStayUnstored(t *testing.T) {
	t.Setenv("ANTIGRAVITY_KEY", "")
	root := t.TempDir()
	conversationID := "082b3e07-5c1b-4f4e-9a3e-7c5d2f1e8a90"
	implicitID := "e3afabb0-3561-4c2a-8b7f-1d9e4a6c2b83"
	transcriptID := "68b6d305-c8a9-45b4-96c8-fbaff15fa2f3"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "implicit"))
	mustWrite(t, filepath.Join(root, "conversations", conversationID+".pb"),
		[]byte("encrypted-conversation-stream"))
	mustWrite(t, filepath.Join(root, "implicit", implicitID+".pb"),
		[]byte("encrypted-implicit-conversation"))
	transcript := testjsonl.WriteAntigravityBrainTranscript(
		t, root, transcriptID, antigravityBrainTranscriptFixture,
	)

	provider := newAntigravityProviderForRoots(t, root)
	sources := mustDiscoverAntigravity(t, provider)
	for _, source := range sources {
		assert.NotContains(t, source.DisplayPath, ".pb",
			"an encrypted stream was discovered as a source")
	}
	require.Len(t, sources, 1, "only the plaintext transcript is a source")
	assert.Equal(t, transcript, sources[0].DisplayPath, "source path")

	results := parseAntigravitySources(t, provider, sources)
	require.Len(t, results, 1, "one session, for the transcript only")
	assert.Equal(t, transcript, results[0].Session.File.Path, "session file")
	assert.Positive(t, results[0].Session.MessageCount,
		"the stored session has messages")

	// The changed-path route must not make a source of one either: a watch
	// event on an encrypted stream has nothing for this provider to store.
	for _, encrypted := range []string{
		filepath.Join(root, "conversations", conversationID+".pb"),
		filepath.Join(root, "implicit", implicitID+".pb"),
	} {
		changed, err := provider.SourcesForChangedPath(t.Context(),
			parser.ChangedPathRequest{Path: encrypted, EventKind: "write"})
		require.NoError(t, err, "SourcesForChangedPath %s", encrypted)
		assert.Empty(t, changed, "encrypted stream routed to a source")
	}
}

// TestRenderAntigravityBrainToolOutputs pins how tool outputs, which the brain
// logs as MODEL steps, pair with their calls: in call order, with IDs derived
// from the step. An output with no pending call keeps its text.
func TestRenderAntigravityBrainToolOutputs(t *testing.T) {
	planner := antigravityBrainTranscriptEntry{
		stepIndex: 3, source: "MODEL", stepType: "PLANNER_RESPONSE",
		toolCalls: []parser.ParsedToolCall{
			{ToolName: "read_file", Category: "Read"},
			{ToolName: "run_command", Category: "Bash"},
		},
	}
	output := func(idx int64, text string) antigravityBrainTranscriptEntry {
		return antigravityBrainTranscriptEntry{
			stepIndex: idx, source: "MODEL", stepType: "GENERIC", status: "DONE",
			content: "Created At: 2026-11-30T20:43:42Z\nCompleted At: 2026-11-30T20:43:43Z\n" + text,
		}
	}
	tests := []struct {
		name        string
		entries     []antigravityBrainTranscriptEntry
		wantCalls   []string
		wantResults [][2]string // tool use ID, output text
		wantProse   []string    // content of messages without tool results
	}{
		{
			name:        "no database pairs in call order",
			entries:     []antigravityBrainTranscriptEntry{planner, output(4, "file text"), output(5, "exit 0")},
			wantCalls:   []string{"agy-brain-3-0", "agy-brain-3-1"},
			wantResults: [][2]string{{"agy-brain-3-0", "file text"}, {"agy-brain-3-1", "exit 0"}},
			wantProse:   []string{"[Read: read_file]\n[Bash: run_command]"},
		},
		{
			name:      "output without a pending call stays visible",
			entries:   []antigravityBrainTranscriptEntry{output(4, "stray output")},
			wantProse: []string{"stray output"},
		},
		{
			name: "thinking-only model turn has empty dialogue",
			entries: []antigravityBrainTranscriptEntry{{
				stepIndex: 6, source: "MODEL", stepType: "PLANNER_RESPONSE", status: "DONE",
				thinking: "internal reasoning only",
			}},
			wantProse: []string{""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps := renderAntigravityBrainTranscriptSteps(tt.entries)
			var calls []string
			var results [][2]string
			var prose []string
			for _, step := range steps {
				assert.Equal(t, new(""), step.msg.DialogueText,
					"tool-only, tool-output, and thinking-only steps have no visible dialogue")
				for _, call := range step.msg.ToolCalls {
					calls = append(calls, call.ToolUseID)
				}
				for _, result := range step.msg.ToolResults {
					assert.Equal(t, parser.RoleUser, step.msg.Role)
					assert.Empty(t, step.msg.Content)
					results = append(results, [2]string{result.ToolUseID, result.DecodedContent()})
				}
				if len(step.msg.ToolResults) == 0 {
					prose = append(prose, step.msg.Content)
				}
			}
			assert.Equal(t, tt.wantCalls, calls)
			assert.Equal(t, tt.wantResults, results)
			assert.Equal(t, tt.wantProse, prose)
		})
	}
}

func TestAntigravityDeepTranscriptLines(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", parser.NestingCheckBytes+1)
	content := testjsonl.JoinJSONL(`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"before"}`, deep, `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"after"}`)
	path := testkit.CreateFile(t, "test.jsonl", content)
	session, msgs, err := parseAntigravityBrainTranscriptSession(path, "test", "proj", "local")
	require.NoError(t, err)
	assert.Equal(t, 1, session.MalformedLines)
	require.Len(t, msgs, 2)
	assert.Equal(t, "after", msgs[1].Content)
}
