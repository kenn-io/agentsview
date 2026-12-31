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

func TestHostedAntigravityUploadedProtobufMigratesToDatabase(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	legacy, _ := f.acceptScoped(t, "device-a", "legacy", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/conv.pb")
	out := antigravityOutcome("conv", "original prompt")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, legacy), legacy, out))
	alias := rawBaseAlias(legacy, db.Session{ID: "antigravity-cli:conv", Agent: string(parser.AgentAntigravityCLI)})
	before, err := f.sink.Resolve(t.Context(), alias)
	require.NoError(t, err)
	require.Equal(t, RawIdentityUnique, before.State)
	require.NoError(t, f.sink.SetCuration(t.Context(), alias, "display_name", "Saved conversation"))

	migrated, receipt := f.acceptScoped(t, "device-a", "database", "", parser.AgentAntigravityCLI, "fresh-uploader-root", "/instances/a/conversations/conv.db")
	// The SQLite generation extends the previously uploaded protobuf transcript.
	out.Outcome.Results[0].Result.Messages = append(out.Outcome.Results[0].Result.Messages, parser.ParsedMessage{Ordinal: 2, Role: parser.RoleUser, Content: "database continuation"})
	out.Outcome.Results[0].Result.Session.SourceVersion = "agy-schema:deadbeefcafe"
	out.Outcome.Results[0].Result.Session.TranscriptFidelity = "full"
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, migrated), migrated, out))
	// A subsequent capture of the SQLite source must retain the same session too.
	next, _ := f.acceptScoped(t, "device-a", "database-update", receipt.Receipt, parser.AgentAntigravityCLI, "fresh-uploader-root", migrated.Manifest.SourceKey)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, next), next, out))
	reconfigured, _ := f.acceptScoped(t, "device-a", "explicit-root", "", parser.AgentAntigravityCLI, "explicit-uploader-root", migrated.Manifest.SourceKey)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, reconfigured), reconfigured, out))
	after, err := f.sink.Resolve(t.Context(), alias)
	require.NoError(t, err)
	require.Equal(t, RawIdentityUnique, after.State)
	assert.Equal(t, before.PublicID, after.PublicID)
	var count int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&count))
	assert.Equal(t, 1, count)
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	session, err := h.GetSession(t.Context(), alias)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("Saved conversation"), session.DisplayName)
	messages, err := h.GetMessages(t.Context(), alias, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "database continuation", messages[2].Content)
}

func TestHostedAntigravityParentWithinInstallation(t *testing.T) {
	for _, formats := range [][2]string{{"db", "db"}, {"db", "pb"}, {"pb", "db"}} {
		t.Run(formats[0]+"-"+formats[1], func(t *testing.T) {
			f := newProjectionFixture(t)
			child, _ := f.acceptScoped(t, "device-a", "child", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/child."+formats[0])
			out := antigravityOutcome("child", "child")
			out.Outcome.Results[0].Result.Session.ParentSessionID = "antigravity-cli:parent"
			out.Outcome.Results[0].Result.Session.RelationshipType = parser.RelSubagent
			require.NoError(t, f.sink.Project(t.Context(), f.lease(t, child), child, out))
			parent, _ := f.acceptScoped(t, "device-a", "parent-a", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/parent."+formats[1])
			require.NoError(t, f.sink.Project(t.Context(), f.lease(t, parent), parent, antigravityOutcome("parent", "right parent")))
			other, _ := f.acceptScoped(t, "device-a", "parent-b", "", parser.AgentAntigravityCLI, "root", "/instances/b/conversations/parent."+formats[1])
			require.NoError(t, f.sink.Project(t.Context(), f.lease(t, other), other, antigravityOutcome("parent", "other parent")))
			otherDevice, _ := f.acceptScoped(t, "device-b", "parent-c", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/parent."+formats[1])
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
		})
	}
}

func TestHostedAntigravityParentRequiresSameRoot(t *testing.T) {
	f := newProjectionFixture(t)
	parent, _ := f.acceptScoped(t, "device-a", "parent", "", parser.AgentAntigravityCLI, "old-root", "/instances/a/conversations/parent.pb")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, parent), parent, antigravityOutcome("parent", "archived parent")))
	child, _ := f.acceptScoped(t, "device-a", "child", "", parser.AgentAntigravityCLI, "new-root", "/instances/a/conversations/child.db")
	out := antigravityOutcome("child", "child")
	out.Outcome.Results[0].Result.Session.ParentSessionID = "antigravity-cli:parent"
	out.Outcome.Results[0].Result.Session.RelationshipType = parser.RelSubagent
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, child), child, out))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	childID := rawBaseAlias(child, db.Session{ID: "antigravity-cli:child", Agent: string(parser.AgentAntigravityCLI)})
	parentID := rawBaseAlias(parent, db.Session{ID: "antigravity-cli:parent", Agent: string(parser.AgentAntigravityCLI)})
	got, err := h.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	assert.Nil(t, got.ParentSessionID)
	children, err := h.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	assert.Empty(t, children)
}

func TestHostedAntigravityEqualCountMigration(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	legacy, _ := f.acceptScoped(t, "device-a", "legacy", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/conv.pb")
	out := antigravityOutcome("conv", "original prompt")
	out.Outcome.Results[0].Result.Session.TranscriptFidelity = "full"
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, legacy), legacy, out))
	migrated, _ := f.acceptScoped(t, "device-a", "database", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/conv.db")
	out.Outcome.Results[0].Result.Session.SourceVersion = "agy-schema:deadbeefcafe"
	out.Outcome.Results[0].Result.Session.TranscriptFidelity = "full"
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, migrated), migrated, out))
	alias := rawBaseAlias(legacy, db.Session{ID: "antigravity-cli:conv", Agent: string(parser.AgentAntigravityCLI)})
	identity, err := f.sink.Resolve(t.Context(), alias)
	require.NoError(t, err)
	assert.Equal(t, RawIdentityUnique, identity.State)
	var count int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&count))
	assert.Equal(t, 1, count)
}
