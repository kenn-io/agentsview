//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
)

func antigravityOutcome(id, text string) rawderive.ParsedManifest {
	out := projectionOutcome(text)
	s := &out.Outcome.Results[0].Result.Session
	s.ID = "antigravity-cli:" + id
	s.SourceSessionID = id
	s.Agent = parser.AgentAntigravityCLI
	return out
}

func TestHostedAntigravityParentWithinInstallation(t *testing.T) {
	f := newProjectionFixture(t)
	child, _ := f.acceptScoped(t, "device-a", "child", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/child.pb")
	out := antigravityOutcome("child", "child")
	out.Outcome.Results[0].Result.Session.ParentSessionID = "antigravity-cli:parent"
	out.Outcome.Results[0].Result.Session.RelationshipType = parser.RelSubagent
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, child), child, out))
	parent, _ := f.acceptScoped(t, "device-a", "parent-a", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/parent.db")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, parent), parent, antigravityOutcome("parent", "right parent")))
	other, _ := f.acceptScoped(t, "device-a", "parent-b", "", parser.AgentAntigravityCLI, "root", "/instances/b/conversations/parent.db")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, other), other, antigravityOutcome("parent", "other parent")))
	otherDevice, _ := f.acceptScoped(t, "device-b", "parent-c", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/parent.db")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, otherDevice), otherDevice, antigravityOutcome("parent", "other device")))
	implicit, _ := f.acceptScoped(t, "device-a", "implicit-child", "", parser.AgentAntigravityCLI, "root", "/instances/a/implicit/child.pb")
	implicitOut := antigravityOutcome("implicit-child", "implicit child")
	implicitOut.Outcome.Results[0].Result.Session.ParentSessionID = "antigravity-cli:parent"
	implicitOut.Outcome.Results[0].Result.Session.RelationshipType = parser.RelSubagent
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, implicit), implicit, implicitOut))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	childID := rawBaseAlias(child, db.Session{ID: "antigravity-cli:child", Agent: string(parser.AgentAntigravityCLI)})
	parentID := rawBaseAlias(parent, db.Session{ID: "antigravity-cli:parent", Agent: string(parser.AgentAntigravityCLI)})
	got, err := h.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, got.ParentSessionID)
	assert.Equal(t, parentID, *got.ParentSessionID)
	children, err := h.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	implicitID := rawBaseAlias(implicit, db.Session{ID: "antigravity-cli:implicit-child", Agent: string(parser.AgentAntigravityCLI)})
	assert.ElementsMatch(t, []string{childID, implicitID}, []string{children[0].ID, children[1].ID})
	sidebar, err := h.GetSidebarSessionIndex(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 3, sidebar.Total)
	assert.Len(t, sidebar.Sessions, 5)
}

func TestHostedAntigravityFormatTransition(t *testing.T) {
	f := newProjectionFixture(t)
	pb, receipt := f.acceptScoped(t, "device-a", "preview", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.pb")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, pb), pb, antigravityOutcome("one", "preview")))
	id := rawBaseAlias(pb, db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI)})
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	_, err = h.StarSession(t.Context(), f.alias(t, pb))
	require.NoError(t, err)
	require.NoError(t, f.sink.SetPin(t.Context(), f.alias(t, pb), 0, true, "saved preview"))
	sqlite, dbReceipt := f.acceptScoped(t, "device-a", "database", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.db")

	partial := antigravityOutcome("one", "summary prompt")
	partial.Outcome.Results[0].Result.Session.TranscriptFidelity = parser.TranscriptFidelitySummary
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, sqlite), sqlite, partial))
	pageBefore, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, pageBefore.Sessions, 1)
	assert.Equal(t, id, pageBefore.Sessions[0].ID)
	var contents []string
	for _, session := range pageBefore.Sessions {
		messages, err := h.GetAllMessages(t.Context(), session.ID)
		require.NoError(t, err)
		for _, message := range messages {
			contents = append(contents, message.Content)
		}
	}
	assert.Contains(t, contents, "preview")
	sqlite, _ = f.acceptScoped(t, "device-a", "database-complete", dbReceipt.Receipt, parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.db")
	complete := antigravityOutcome("one", "full transcript")
	complete.Outcome.Results[0].Result.Session.TranscriptFidelity = parser.TranscriptFidelityFull
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, sqlite), sqlite, complete))
	pb, _ = f.acceptScoped(t, "device-a", "preview-again", receipt.Receipt, parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.pb")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, pb), pb, antigravityOutcome("one", "preview")))
	page, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, id, page.Sessions[0].ID)
	messages, err := h.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "full transcript", messages[0].Content)
	stars, err := h.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Contains(t, stars, id)
	pins, err := f.sink.PinReferences(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.True(t, pins[0].Pinned)
	assert.False(t, pins[0].Resolved)
	assert.Equal(t, "saved preview", pins[0].Note)
	var sources, revisions int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), "SELECT count(*), count(DISTINCT session_id) FROM session_sources WHERE physical_session_id=(SELECT session_id FROM raw_session_branches WHERE source_id=$1)", rawSourceID(sqlite)).Scan(&sources, &revisions))
	assert.Equal(t, 2, sources)
	assert.Equal(t, 2, revisions)
}

func TestHostedAntigravityIncompleteDatabaseKeepsLinksAndDeletion(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	pb, _ := f.acceptScoped(t, "device-a", "preview", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.pb")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, pb), pb, antigravityOutcome("one", "preview")))
	child, _ := f.acceptScoped(t, "device-a", "child", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/child.db")
	out := antigravityOutcome("child", "child")
	out.Outcome.Results[0].Result.Session.ParentSessionID = "antigravity-cli:one"
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, child), child, out))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	id := rawBaseAlias(pb, db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI)})
	childID := rawBaseAlias(child, db.Session{ID: "antigravity-cli:child", Agent: string(parser.AgentAntigravityCLI)})
	sqlite, _ := f.acceptScoped(t, "device-a", "partial", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/one.db")
	partial := antigravityOutcome("one", "partial")
	partial.Outcome.Results[0].Result.Session.TranscriptFidelity = parser.TranscriptFidelitySummary
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, sqlite), sqlite, partial))
	got, err := h.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, got.ParentSessionID)
	assert.Equal(t, id, *got.ParentSessionID)
	children, err := h.GetChildSessions(t.Context(), id)
	require.NoError(t, err)
	assert.Len(t, children, 1)
	require.NoError(t, h.SoftDeleteSession(t.Context(), id))
	deleted, err := h.DeleteSessionIfTrashed(t.Context(), id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)
	resolved, err := f.sink.Resolve(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, RawIdentityGone, resolved.State)
}

func TestHostedAntigravityPreviewSurvivesKeyLoss(t *testing.T) {
	f := newProjectionFixture(t)
	path := "/instances/a/conversations/one.pb"
	first, receipt := f.acceptScoped(t, "device-a", "with-preview", "", parser.AgentAntigravityCLI, "root", path)
	out := antigravityOutcome("one", "old prompt")
	s := &out.Outcome.Results[0].Result.Session
	s.File.Path = path
	s.TranscriptFidelity = parser.TranscriptFidelitySummary
	out.Outcome.Results[0].Result.Messages = []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "old prompt"},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "[Antigravity CLI: decrypted transcript preview]\nreadable reply"},
	}
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, first), first, out))
	next, _ := f.acceptScoped(t, "device-a", "without-preview", receipt.Receipt, parser.AgentAntigravityCLI, "root", path)
	out.Outcome.Results[0].Result.Messages = []parser.ParsedMessage{{Role: parser.RoleUser, Content: "updated prompt"}}
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, next), next, out))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	id := rawBaseAlias(first, db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI)})
	messages, err := h.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "old prompt", messages[0].Content)
	assert.Contains(t, messages[1].Content, "readable reply")
	assert.Equal(t, "updated prompt", messages[2].Content)
}

func TestHostedAntigravityFallbackRetainsUsage(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	path := "/instances/a/conversations/one.db"
	first, receipt := f.acceptScoped(t, "device-a", "complete", "", parser.AgentAntigravityCLI, "root", path)
	out := antigravityOutcome("one", "original prompt")
	parsed := &out.Outcome.Results[0].Result
	parsed.Session.File.Path = path
	parsed.Session.TranscriptFidelity = parser.TranscriptFidelityFull
	parsed.UsageEvents = []parser.ParsedUsageEvent{{Source: "turn", DedupKey: "saved", OutputTokens: 42}}
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, first), first, out))
	next, _ := f.acceptScoped(t, "device-a", "fallback", receipt.Receipt, parser.AgentAntigravityCLI, "root", path)
	out = antigravityOutcome("one", "fallback")
	parsed = &out.Outcome.Results[0].Result
	parsed.Session.File.Path = path
	parsed.Session.TranscriptFidelity = parser.TranscriptFidelitySummary
	parsed.Session.SessionName = "updated title"
	parsed.Session.SessionNamePresent = true
	parsed.Messages = nil
	parsed.UsageEvents = nil
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, next), next, out))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	id := rawBaseAlias(first, db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI)})
	messages, err := h.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "original prompt", messages[0].Content)
	var count, output int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), "SELECT count(*), coalesce(sum(output_tokens),0) FROM usage_events WHERE session_id=(SELECT session_id FROM raw_session_branches WHERE source_id=$1)", rawSourceID(next)).Scan(&count, &output))
	assert.Equal(t, 1, count)
	assert.Equal(t, 42, output)
	var title *string
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), "SELECT session_name FROM sessions WHERE id=(SELECT session_id FROM raw_session_branches WHERE source_id=$1)", rawSourceID(next)).Scan(&title))
	assert.Equal(t, new("updated title"), title)
}
