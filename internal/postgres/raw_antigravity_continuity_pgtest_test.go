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
