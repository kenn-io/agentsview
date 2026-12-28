// ABOUTME: Tests for DAG fork detection in Claude JSONL session files.
// ABOUTME: Validates linear, large-gap fork, small-gap retry, and backward compat scenarios.
package claude

import (
	"fmt"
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

func parseTestContent(t *testing.T, name, content string, expectedLen int) []parser.ParseResult {
	t.Helper()
	path := testkit.CreateFile(t, name, content)
	results, err := parseClaudeSession(path, "proj", "local")
	require.NoError(t, err, "ParseClaudeSession")
	require.Len(t, results, expectedLen)
	return results
}

func formatTime(ts time.Time) string {
	return ts.Format(time.RFC3339)
}

func TestForkDetection_RepeatedUUIDKeepsSmallGapRetry(t *testing.T) {
	t.Parallel()
	// Each c record reaches d, so b has three user turns. Repeated visits
	// to d must not inflate that count past the small-gap retry threshold.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "r", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "reply", "b", "r").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:02Z", "part one", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "part two", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:04Z", "part three", "c", "b").
		AddClaudeUserWithUUID("2024-01-01T10:00:05Z", "follow-up", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "retry", "z", "r").
		String()

	results := parseTestContent(t, "repeated-uuid-retry.jsonl", content, 1)
	require.Len(t, results[0].Messages, 2)
	parsertest.AssertMessage(t, results[0].Messages[0], parser.RoleUser, "start")
	parsertest.AssertMessage(t, results[0].Messages[1], parser.RoleUser, "retry")
}

func TestForkDetection_LinearSession(t *testing.T) {
	t.Parallel()
	// Linear chain: a -> b -> c -> d, all with uuid/parentUuid.
	// Should return 1 result with 4 messages.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "hello", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "hi there", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "next question", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "answer", "d", "c").
		String()

	results := parseTestContent(t, "linear.jsonl", content, 1)

	parsertest.AssertSessionMeta(t, &results[0].Session, "linear", "proj", parser.AgentClaude)
	testkit.AssertMessageCount(t, len(results[0].Messages), 4)
}

func TestForkDetection_SequentialForksCountOverlappingSubtrees(t *testing.T) {
	t.Parallel()
	// Each fork's first child continues through the later fork points.
	path := buildForkyClaudeFile(t, 20, 3)
	results, err := parseClaudeSession(path, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 4)
	assert.Equal(t, 20, results[0].Session.UserMessageCount)
	assert.Equal(t, 4, results[1].Session.UserMessageCount)
}

func TestForkDetection_ParentAfterDescendants(t *testing.T) {
	t.Parallel()
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeUserWithUUID("2024-01-01T10:00:01Z", "main1", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:03Z", "main2", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "main3", "e", "d").
		AddClaudeUserWithUUID("2024-01-01T10:00:05Z", "main4", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "retry", "z", "a").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:02Z", "reply", "c", "b").
		String()

	results := parseTestContent(t, "unordered.jsonl", content, 2)
	assert.Equal(t, 5, results[0].Session.UserMessageCount)
	require.Len(t, results[0].Messages, 6)
	assert.Equal(t, "main4", results[0].Messages[5].Content)
	assert.Equal(t, "unordered-z", results[1].Session.ID)
	assert.Equal(t, "unordered", results[1].Session.ParentSessionID)
	assert.Equal(t, 1, results[1].Session.UserMessageCount)
}

func TestForkDetection_LargeGapForkPropagatesPRLinks(t *testing.T) {
	t.Parallel()
	// Main branch: a->b->c->d->e->f->g->h (4+ user turns after fork)
	// Fork from b: i->j
	// Fork point is at node b, which has children c (first) and i.
	// First branch (c side) has user turns at c, e, g = 3 user turns,
	// but we need >3, so add more.
	//
	// Let's make:
	//   a(user) -> b(asst) -> c(user) -> d(asst) -> e(user) -> f(asst)
	//                                    -> g(user) -> h(asst)
	//                      -> i(user) -> j(asst)   [fork from b]
	//
	// User turns on first branch after fork point b: c, e, g = 3,
	// need >3 so add one more pair.
	//   a(user) -> b(asst) -> c(user) -> d(asst) -> e(user) -> f(asst)
	//                                    -> g(user) -> h(asst) -> k(user) -> l(asst)
	//                      -> i(user) -> j(asst)
	//
	// User turns on first branch from c onward: c, e, g, k = 4 > 3 = large gap.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "hello", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "hi", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "q1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "a1", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "q2", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "a2", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "q3", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "a3", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "q4", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "a4", "l", "k").
		// Fork branch from b
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork q1", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "fork a1", "j", "i").
		String()
	content = testjsonl.JoinJSONL(content,
		`{"type":"pr-link","prNumber":7,`+
			`"prUrl":"https://github.com/owner/repo/pull/7",`+
			`"prRepository":"owner/repo","timestamp":"2024-01-01T10:01:02Z"}`)

	results := parseTestContent(t, "fork.jsonl", content, 2)

	rewound := parseTestContent(t, "fork.jsonl", testjsonl.JoinJSONL(content, claudeRewindMarker), 2)
	parsertest.AssertMessage(t, rewound[0].Messages[2], parser.RoleUser, "q1")
	assert.False(t, rewound[0].Messages[2].IsSystem, "original prompt stays visible")
	assert.Equal(t, "fork q1", rewound[1].Session.FirstMessage)

	// Main session: all entries on first branch (a,b,c,d,e,f,g,h,k,l)
	main := results[0]
	parsertest.AssertSessionMeta(t, &main.Session, "fork", "proj", parser.AgentClaude)
	testkit.AssertMessageCount(t, len(main.Messages), 10)
	assert.Empty(t, main.Session.ParentSessionID, "main ParentSessionID")

	// Fork session: entries on fork branch (i,j)
	fork := results[1]
	assert.Equal(t, "fork-i", fork.Session.ID, "fork session ID")
	testkit.AssertMessageCount(t, len(fork.Messages), 2)
	assert.Equal(t, "fork", fork.Session.ParentSessionID, "fork ParentSessionID")
	assert.Equal(t, parser.RelFork, fork.Session.RelationshipType, "fork RelationshipType")
	assert.Equal(t, "fork q1", fork.Session.FirstMessage, "fork FirstMessage")

	for _, r := range results {
		require.Len(t, r.Session.PRLinks, 1, r.Session.ID)
		assert.Equal(t, 7, r.Session.PRLinks[0].Number, r.Session.ID)
	}
}

func TestForkDetection_SmallGapRetry(t *testing.T) {
	t.Parallel()
	// Main: a(user)->b(asst)->c(user)->d(asst) (1 user turn after fork = small gap)
	// Retry from b: e(user)->f(asst)
	// First branch from b has c,d — only 1 user turn (c). ≤3 = small gap.
	// Should follow LAST child (e), so result is: a,b,e,f
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "hello", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "hi", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "first try", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "first answer", "d", "c").
		// Retry from b (later in file)
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "retry", "e", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "retry answer", "f", "e").
		String()

	results := parseTestContent(t, "retry.jsonl", content, 1)

	// Latest branch wins: a, b, e, f
	testkit.AssertMessageCount(t, len(results[0].Messages), 4)
	parsertest.AssertMessage(t, results[0].Messages[0], parser.RoleUser, "hello")
	parsertest.AssertMessage(t, results[0].Messages[1], parser.RoleAssistant, "hi")
	parsertest.AssertMessage(t, results[0].Messages[2], parser.RoleUser, "retry")
	parsertest.AssertMessage(t, results[0].Messages[3], parser.RoleAssistant, "retry answer")
}

func TestForkDetection_ReminderPrefixedIDEContextDoesNotPromoteObsoleteBranch(
	t *testing.T,
) {
	const reminder = "<system-reminder>context</system-reminder>\n"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:02Z",
			reminder+"<ide_opened_file>one</ide_opened_file>",
			"c", "b",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:03Z",
			reminder+"<ide_selection>two</ide_selection>",
			"d", "c",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:04Z",
			reminder+"<ide_opened_file>three</ide_opened_file>",
			"e", "d",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:05Z",
			reminder+"<ide_selection>four</ide_selection>",
			"f", "e",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:01:00Z", "real retry", "z", "b",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:01:01Z", "retry answer", "zz", "z",
		).
		String()

	results := parseTestContent(t, "ide-context-fork.jsonl", content, 1)
	require.Len(t, results[0].Messages, 4)
	assert.Equal(t, "real retry", results[0].Messages[2].Content)
	assert.Equal(t, "retry answer", results[0].Messages[3].Content)
}

func TestForkDetection_IDEEnvelopeWithDiscardedRemainderDoesNotPromoteObsoleteBranch(
	t *testing.T,
) {
	const discardedRemainder = "<ide_opened_file>context</ide_opened_file>\n" +
		"<command-name></command-name>"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "q1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "a1", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "q2", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "a2", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "q3", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "a3", "h", "g").
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:08Z", discardedRemainder, "i", "h",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:01:00Z", "real retry", "z", "b",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:01:01Z", "retry answer", "zz", "z",
		).
		String()

	results := parseTestContent(t, "ide-command-fork.jsonl", content, 1)
	require.Len(t, results[0].Messages, 4)
	assert.Equal(t, "real retry", results[0].Messages[2].Content)
	assert.Equal(t, "retry answer", results[0].Messages[3].Content)
}

func TestForkDetection_NoUUIDs(t *testing.T) {
	t.Parallel()
	// Entries without uuid fields — should work as before, 1 result.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:01Z", "hi").
		AddClaudeUser("2024-01-01T10:00:02Z", "bye").
		AddClaudeAssistant("2024-01-01T10:00:03Z", "goodbye").
		String()

	results := parseTestContent(t, "nouuid.jsonl", content, 1)

	testkit.AssertMessageCount(t, len(results[0].Messages), 4)
	parsertest.AssertMessage(t, results[0].Messages[0], parser.RoleUser, "hello")
}

func TestForkDetection_MixedUUIDs(t *testing.T) {
	t.Parallel()
	// Some entries have uuid, some don't — fall back to linear.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "no uuid").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "has uuid", "x", "").
		AddClaudeUser("2024-01-01T10:00:02Z", "no uuid again").
		String()

	results := parseTestContent(t, "mixed.jsonl", content, 1)

	testkit.AssertMessageCount(t, len(results[0].Messages), 3)
}

func TestForkDetection_NestedFork(t *testing.T) {
	t.Parallel()
	// Main: a->b->c->d->e->f->g->h->k->l (5 user turns)
	// Fork from b: m->n->o->p->q->r->s->t->u->v (5 user turns on fork branch)
	//   Nested fork from n: w->x (fork within the fork branch)
	// Fork from b has 5 user turns on first child path (m,o,q,s,u) > 3 = large gap
	// Nested fork from n has 4 user turns on first child path (o,q,s,u) > 3 = large gap
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		// Main branch from b
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "main1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "m-ok1", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "main2", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "m-ok2", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "main3", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "m-ok3", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "main4", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "m-ok4", "l", "k").
		// Fork branch from b
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork1", "m", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "f-ok1", "n", "m").
		AddClaudeUserWithUUID("2024-01-01T10:01:02Z", "fork2", "o", "n").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:03Z", "f-ok2", "p", "o").
		AddClaudeUserWithUUID("2024-01-01T10:01:04Z", "fork3", "q", "p").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:05Z", "f-ok3", "r", "q").
		AddClaudeUserWithUUID("2024-01-01T10:01:06Z", "fork4", "s", "r").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:07Z", "f-ok4", "tt", "s").
		AddClaudeUserWithUUID("2024-01-01T10:01:08Z", "fork5", "u", "tt").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:09Z", "f-ok5", "v", "u").
		// Nested fork from n (within the fork branch)
		AddClaudeUserWithUUID("2024-01-01T10:02:00Z", "nested", "w", "n").
		AddClaudeAssistantWithUUID("2024-01-01T10:02:01Z", "n-ok", "x", "w").
		String()

	// Expect 3 results: main, nested fork from n, fork from b
	// (depth-first: nested fork discovered during recursive walk of b's fork)
	results := parseTestContent(t, "nested-fork.jsonl", content, 3)

	// Main: a,b,c,d,e,f,g,h,k,l = 10 messages
	testkit.AssertMessageCount(t, len(results[0].Messages), 10)

	// Nested fork from n (discovered first during depth-first walk): w,x = 2 messages
	nested := results[1]
	assert.Equal(t, "nested-fork-w", nested.Session.ID, "nested ID")
	testkit.AssertMessageCount(t, len(nested.Messages), 2)
	assert.Equal(t, parser.RelFork, nested.Session.RelationshipType, "nested RelationshipType")
	// Nested fork's parent should be the fork branch it split
	// from, not the root session.
	assert.Equal(t, "nested-fork-m", nested.Session.ParentSessionID, "nested ParentSessionID")

	// Fork from b: m,n,o,p,q,r,s,tt,u,v = 10 messages
	fork := results[2]
	assert.Equal(t, "nested-fork-m", fork.Session.ID, "fork ID")
	testkit.AssertMessageCount(t, len(fork.Messages), 10)
	assert.Equal(t, parser.RelFork, fork.Session.RelationshipType, "fork RelationshipType")
	// Fork from b's parent should be the root session.
	assert.Equal(t, "nested-fork", fork.Session.ParentSessionID, "fork ParentSessionID")
}

func TestForkDetection_MultipleRoots(t *testing.T) {
	t.Parallel()
	// Two entries with empty parentUuid = two roots.
	// A well-formed DAG has exactly one root, so multiple roots
	// should fall back to linear parsing, returning all messages.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "root one", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "reply one", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "root two", "c", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "reply two", "d", "c").
		String()

	results := parseTestContent(t, "multi-root.jsonl", content, 1)

	// All 4 messages must be present.
	testkit.AssertMessageCount(t, len(results[0].Messages), 4)
	parsertest.AssertMessage(t, results[0].Messages[0], parser.RoleUser, "root one")
	parsertest.AssertMessage(t, results[0].Messages[1], parser.RoleAssistant, "reply one")
	parsertest.AssertMessage(t, results[0].Messages[2], parser.RoleUser, "root two")
	parsertest.AssertMessage(t, results[0].Messages[3], parser.RoleAssistant, "reply two")
}

func TestForkDetection_DisconnectedParent(t *testing.T) {
	t.Parallel()
	// Entry "c" has parentUuid "nonexistent" which doesn't match
	// any entry's uuid. This means the DAG is disconnected, so
	// we should fall back to linear parsing.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "hello", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "hi", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "orphan", "c", "nonexistent").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "orphan reply", "d", "c").
		String()

	results := parseTestContent(t, "disconnected.jsonl", content, 1)

	// All 4 messages must be present.
	testkit.AssertMessageCount(t, len(results[0].Messages), 4)
	parsertest.AssertMessage(t, results[0].Messages[0], parser.RoleUser, "hello")
	parsertest.AssertMessage(t, results[0].Messages[1], parser.RoleAssistant, "hi")
	parsertest.AssertMessage(t, results[0].Messages[2], parser.RoleUser, "orphan")
	parsertest.AssertMessage(t, results[0].Messages[3], parser.RoleAssistant, "orphan reply")
}

func TestSessionBoundsIncludeNonMessageEvents(t *testing.T) {
	t.Parallel()
	// A trailing queue-operation event has a later timestamp
	// than any user/assistant message. Session endedAt should
	// still reflect that later timestamp.
	queueLine := `{"type":"queue-operation","operation":"enqueue",` +
		`"timestamp":"2024-01-01T11:00:00Z","content":"{}"}`

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:01Z", "hi").
		AddRaw(queueLine).
		String()

	results := parseTestContent(t, "queue-ts.jsonl", content, 1)

	sess := results[0].Session
	assert.Equal(t, "2024-01-01T11:00:00Z", formatTime(sess.EndedAt), "EndedAt")
}

func TestSessionBoundsStartedAtFromLeadingEvent(t *testing.T) {
	t.Parallel()
	// A leading non-message event has an earlier timestamp
	// than the first user message. StartedAt should reflect it.
	earlyLine := `{"type":"queue-operation","operation":"enqueue",` +
		`"timestamp":"2024-01-01T09:00:00Z","content":"{}"}`

	content := testjsonl.NewSessionBuilder().
		AddRaw(earlyLine).
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:01Z", "hi").
		String()

	results := parseTestContent(t, "early-queue.jsonl", content, 1)

	sess := results[0].Session
	assert.Equal(t, "2024-01-01T09:00:00Z", formatTime(sess.StartedAt), "StartedAt")
}

func TestForkDetection_NestedForkCountsFullSubtree(t *testing.T) {
	t.Parallel()
	// Regression test: when the first child at a fork point
	// itself contains nested forks early in its chain, the
	// old first-child-only user-turn count would see only 1
	// user turn (following first children that dead-end
	// quickly) and treat the entire large branch as a small
	// retry, discarding it.
	//
	// DAG:  root(a) -> b (fork point)
	//   First child:  c -> d (fork) -> e -> f -> g -> h -> i -> j
	//                          \-> d2 (retry, 1 entry)
	//   Second child: z (1 entry, the "retry")
	//
	// The first child subtree has 5 user turns total (c,e,g,i
	// plus d2). With first-child-only traversal, the path
	// c->d->d2 sees only 1 user turn (c is user, d is asst,
	// d2 is user but d2 is the SECOND child not the first) --
	// actually c->d->(first child of d's fork)=e gives more.
	// Let's build a clearer case: the first child at the fork
	// is a dead-end assistant reply, so first-child traversal
	// stops after 0 user turns.
	//
	// DAG:  root(a) -> b (fork)
	//   First child:  c(user) -> d(asst, fork)
	//                   d -> e(asst, dead-end first child)
	//                   d -> f(user) -> g(asst) -> h(user) ->
	//                        i(asst) -> j(user) -> k(asst)
	//   Second child: z(user, 1 msg)
	//
	// Old first-child-only user-turn count for c: c(user,1) -> d(asst) ->
	//   e(asst, no children) = 1 user turn <= 3 -> retry!
	// Full subtree user-turn count for c: 1+0+1+0+1+0+1+0 = 4 > 3
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		// First child branch from b: large subtree
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "main1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "m-ok1", "d", "c").
		// Nested fork at d: first child is a dead-end
		AddClaudeAssistantWithUUID("2024-01-01T10:00:04Z", "dead-end", "e", "d").
		// Second child of d's fork continues the real conversation
		AddClaudeUserWithUUID("2024-01-01T10:00:05Z", "main2", "f", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:06Z", "m-ok2", "g", "f").
		AddClaudeUserWithUUID("2024-01-01T10:00:07Z", "main3", "h", "g").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:08Z", "m-ok3", "i", "h").
		AddClaudeUserWithUUID("2024-01-01T10:00:09Z", "main4", "j", "i").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:10Z", "m-ok4", "k", "j").
		// Second child of b's fork: trivial retry
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "retry", "z", "b").
		String()

	// The first child subtree has 4 user turns (c,f,h,j) > 3,
	// so it should be treated as a large-gap fork. We expect
	// 2 results: main path (a,b,c,d,f,g,h,i,j,k = 10 msgs)
	// and the fork (z = 1 msg).
	results := parseTestContent(t, "nested-fork-subtree.jsonl", content, 2)

	// Main path should follow first child at b, then second
	// child at d (the retry heuristic picks last child when
	// first child has <= 3 user turns — here "e" is a dead
	// end with 0 user turns so the nested fork follows "f").
	main := results[0]
	assert.GreaterOrEqual(t, main.Session.MessageCount, 8,
		"main MessageCount (first child subtree should not be discarded)")

	// The trivial "retry" branch should be the fork.
	fork := results[1]
	parsertest.AssertMessage(t, fork.Messages[0], parser.RoleUser, "retry")
}

func TestSessionBoundsDAGMainWidenedNotFork(t *testing.T) {
	t.Parallel()
	// DAG session with a trailing queue-operation after all
	// messages. Main session's EndedAt should be widened;
	// fork session should use only its own message bounds.
	queueLine := `{"type":"queue-operation","operation":"enqueue",` +
		`"timestamp":"2024-01-01T12:00:00Z","content":"{}"}`

	// Main: a->b->c->d->e->f->g->h->k->l (5 user turns)
	// Fork from b: i->j
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "hello", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "hi", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "q1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "a1", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "q2", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "a2", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "q3", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "a3", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "q4", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "a4", "l", "k").
		// Fork from b
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "fork-a", "j", "i").
		AddRaw(queueLine).
		String()

	results := parseTestContent(t, "dag-queue.jsonl", content, 2)

	// Main session EndedAt should be widened to queue timestamp.
	assert.Equal(t, "2024-01-01T12:00:00Z", formatTime(results[0].Session.EndedAt), "main EndedAt")

	// Fork session EndedAt should NOT be widened.
	assert.Equal(t, "2024-01-01T10:01:01Z", formatTime(results[1].Session.EndedAt), "fork EndedAt")
}

const claudeRewindMarker = `{"type":"last-prompt","leafUuid":"00000000-0000-0000-0000-000000000000","explicit":true}`

func TestClaudeRewind(t *testing.T) {
	t.Parallel()
	const opening = `{"type":"user","uuid":"start","parentUuid":null,"message":{"content":"start"}}
{"type":"attachment","uuid":"file","parentUuid":"start","attachment":{"type":"file"}}
{"type":"system","subtype":"turn_duration","uuid":"time","parentUuid":"file"}
`
	const old = `{"type":"user","uuid":"old","parentUuid":"time","message":{"content":"discard"}}
{"type":"assistant","uuid":"reply","parentUuid":"old","message":{"content":"old reply","usage":{"input_tokens":10,"output_tokens":7}}}
`
	const timedReplacement = `{"type":"user","uuid":"new","parentUuid":"time","message":{"content":"replacement"}}
`
	const base = `{"type":"user","uuid":"start","message":{"content":"start"}}
{"type":"system","subtype":"turn_duration","uuid":"root","parentUuid":"start"}
{"type":"user","uuid":"old","parentUuid":"root","message":{"content":"old"}}
`
	const replacement = `{"type":"user","uuid":"new","parentUuid":"root","message":{"content":"replacement"}}
`
	const compact = `{"type":"system","uuid":"boundary","parentUuid":null,"logicalParentUuid":"old","subtype":"compact_boundary"}
{"type":"user","uuid":"summary","parentUuid":"boundary","isCompactSummary":true,"message":{"content":"summary"}}
`
	const marker = claudeRewindMarker + "\n"
	const prefix = `{"type":"user","uuid":"start","message":{"content":"start"}}
{"type":"system","subtype":"turn_duration","uuid":"time","parentUuid":"start"}
{"type":"user","uuid":"old","parentUuid":"time","message":{"content":"discard"}}
{"type":"user","uuid":"caveat","parentUuid":"time","isMeta":true,"message":{"content":"<local-command-caveat>ignore</local-command-caveat>"}}
{"type":"user","uuid":"cmd","parentUuid":"caveat","message":{"content":"<command-name>/model</command-name>"}}
{"type":"user","uuid":"out","parentUuid":"cmd","message":{"content":"<local-command-stdout>changed</local-command-stdout>"}}
`
	const prompt = `{"type":"user","uuid":"new","parentUuid":"out","message":{"content":"replacement"}}` + "\n"
	const queuedOnNew = `{"type":"attachment","uuid":"queued","parentUuid":"new","attachment":{"type":"queued_command","prompt":"back"}}
`

	for _, tc := range []struct {
		name, content   string
		hidden, visible []string
	}{
		{"first with unlinked message", opening + `{"type":"assistant","uuid":"orphan","message":{"content":"kept"}}
{"type":"user","uuid":"new","parentUuid":null,"message":{"content":"replacement"}}
` + marker, []string{"start"}, []string{"kept", "replacement"}},
		{"resume", opening + old + `{"type":"system","uuid":"resume","parentUuid":"file","subtype":"turn_duration"}
{"type":"attachment","uuid":"hook","parentUuid":"resume","attachment":{"type":"hook_success","stdout":"hook"}}
{"type":"user","uuid":"new","parentUuid":"hook","message":{"content":"replacement"}}
` + marker, []string{"discard", "old reply"}, []string{"start", "Output:\nhook", "replacement"}},
		{"ordinary", opening + old + timedReplacement + marker, []string{"discard", "old reply"}, []string{"start", "replacement"}},
		{"first", opening + old + `{"type":"user","uuid":"new","parentUuid":null,"message":{"content":"replacement"}}
` + marker, []string{"start", "discard", "old reply"}, []string{"replacement"}},
		{"usage after first", opening + old + `{"type":"user","uuid":"usage","parentUuid":null,"message":{"content":"<command-name>/usage</command-name>"}}
` + marker, []string{"start", "discard", "old reply"}, []string{"/usage"}},
		{"compact before", base + compact + replacement + marker, []string{"old", "summary"}, []string{"start", "replacement"}},
		{"attachments", base + `{"type":"attachment","uuid":"queued","parentUuid":"old","attachment":{"type":"queued_command","prompt":"queued"}}
{"type":"attachment","uuid":"hook","parentUuid":"queued","attachment":{"type":"hook_success","stdout":"hook"}}
` + replacement + marker, []string{"old", "queued", "Output:\nhook"}, []string{"start", "replacement"}},
		{"missing link", base + `{"type":"assistant","uuid":"orphan","parentUuid":"missing","message":{"content":"kept"}}
` + replacement + marker, []string{"old"}, []string{"start", "kept", "replacement"}},
		{"cycle", `{"type":"user","uuid":"start","parentUuid":null,"message":{"content":"start"}}
{"type":"assistant","uuid":"start","parentUuid":"start","message":{"content":"reply"}}
{"type":"user","uuid":"old","parentUuid":"start","message":{"content":"old"}}
{"type":"user","uuid":"new","parentUuid":"start","message":{"content":"replacement"}}
` + marker, []string{"old"}, []string{"start", "reply", "replacement"}},
		{"ordinary last prompt", base + replacement + `{"type":"last-prompt","leafUuid":"old"}`, nil, nil},
		{"bash before prompt", opening + old + `{"type":"user","uuid":"cmd","parentUuid":"time","message":{"content":"<bash-input>git status</bash-input>"}}
{"type":"user","uuid":"out","parentUuid":"cmd","message":{"content":"<bash-stdout>clean</bash-stdout>"}}
` + prompt + marker, []string{"discard", "old reply"}, nil},
		{"command before", prefix + marker + prompt, []string{"discard"}, nil},
		{"command after", prefix + prompt + marker, []string{"discard"}, nil},
		{"never replaces prompt", base + replacement + queuedOnNew + marker, []string{"old"}, []string{"start", "replacement", "back"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := parseTestContent(t, "rewind.jsonl", tc.content+"\n", 1)[0]
			var hidden, visible []string
			var tokens int
			for _, m := range result.Messages {
				tokens += m.OutputTokens
				if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
					hidden = append(hidden, m.Content)
					assert.True(t, m.IsSystem)
					assert.False(t, m.IsCompactBoundary)
				} else {
					visible = append(visible, m.Content)
				}
			}
			assert.ElementsMatch(t, tc.hidden, hidden)
			if tc.visible != nil {
				assert.ElementsMatch(t, tc.visible, visible)
			}
			switch tc.name {
			case "ordinary", "first":
				assert.Equal(t, tc.visible[0], result.Session.FirstMessage)
				assert.Equal(t, len(tc.visible), result.Session.UserMessageCount)
				assert.Equal(t, 7, tokens)
			case "command before", "command after":
				require.NotEmpty(t, visible)
				assert.Equal(t, "replacement", visible[len(visible)-1])
			}
		})
	}
}

func TestClaudeEntriesThatLoopParseInFileOrder(t *testing.T) {
	t.Parallel()
	line := func(uuid, parent, role, text string) string {
		b := testjsonl.NewSessionBuilder()
		if role == "user" {
			b.AddClaudeUserWithUUID(testkit.TimeEarly, text, uuid, parent)
		} else {
			b.AddClaudeAssistantWithUUID(testkit.TimeEarly, text, uuid, parent)
		}
		return b.String()
	}
	for _, tt := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"repeated root", []string{line("a", "", "user", "one"), line("a", "a", "assistant", "two")}, []string{"one", "two"}},
		{"longer loop with a fork", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"),
			line("c", "a", "user", "three"), line("a", "b", "assistant", "four"),
		}, []string{"one", "two", "three", "four"}},
		{"entries that name each other", []string{
			line("a", "", "user", "one"), line("b", "c", "user", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
		{"repeated line without a loop", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"), line("b", "a", "assistant", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			results := parseTestContent(t, "session.jsonl", strings.Join(tt.lines, "\n"), 1)
			var got []string
			for _, m := range results[0].Messages {
				got = append(got, m.Content)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClaudeDoubledLinesStayInOneSession(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().AddClaudeUserWithUUID(testkit.TimeEarly, "root", "r", "")
	parent := "r"
	for i := range 6 {
		id := fmt.Sprintf("u%d", i)
		b.AddClaudeUserWithUUID(testkit.TimeEarlyS1, id, id, parent).
			AddClaudeUserWithUUID(testkit.TimeEarlyS1, id, id, parent)
		parent = id
	}
	results := parseTestContent(t, "s.jsonl", b.String(), 1)
	require.Len(t, results[0].Messages, 7)
	assert.Equal(t, "u5", results[0].Messages[6].Content)
}

func TestClaudeForkKeepsDifferentRepliesWithSameUUID(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(testkit.TimeEarly, "root", "r", "").
		AddClaudeAssistantWithUUID(testkit.TimeEarlyS1, "first", "x", "r").
		AddClaudeAssistantWithUUID(testkit.TimeEarlyS1, "second", "x", "r")
	parent := "x"
	for _, id := range []string{"a", "b", "c", "d"} {
		b.AddClaudeUserWithUUID(testkit.TimeEarlyS5, id, id, parent)
		parent = id
	}
	results := parseTestContent(t, "s.jsonl", b.String(), 2)
	require.Len(t, results[0].Messages, 6)
	require.Len(t, results[1].Messages, 5)
	assert.Equal(t, "first", results[0].Messages[1].Content)
	assert.Equal(t, "second", results[1].Messages[0].Content)
}

func TestClaudeRepeatedForkKeepsLastParent(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(testkit.TimeEarly, "root", "r", "").
		AddClaudeAssistantWithUUID(testkit.TimeEarlyS1, "reply", "x", "r").
		AddClaudeAssistantWithUUID(testkit.TimeEarlyS1, "other", "y", "r").
		AddClaudeAssistantWithUUID(testkit.TimeEarlyS1, "reply", "x", "r")
	parent := "x"
	for i := range 5 {
		uuid := fmt.Sprintf("u%d", i)
		b.AddClaudeUserWithUUID(testkit.TimeEarlyS5, uuid, uuid, parent)
		parent = uuid
	}
	b.AddClaudeUserWithUUID(testkit.TimeEarlyS5, "fork", "f", "x")
	results := parseTestContent(t, "s.jsonl", b.String(), 4)
	var parents []string
	for _, result := range results {
		if result.Session.ID == "s-f" {
			parents = append(parents, result.Session.ParentSessionID)
		}
	}
	assert.Equal(t, []string{"s"}, parents)
}
