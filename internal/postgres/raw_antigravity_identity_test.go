package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func TestAntigravityProjectionIdentityAcrossUploaderRoots(t *testing.T) {
	s := db.Session{ID: "antigravity-cli:conv", Agent: string(parser.AgentAntigravityCLI), SourceSessionID: "conv"}
	m := rawsync.CanonicalManifest{Manifest: rawsync.Manifest{Provider: parser.AgentAntigravityCLI, ConfiguredRootID: "root-a", SourceKey: "/instances/a/conversations/conv.db"}}
	group, _ := rawGroupID(m, s)
	alias := rawBaseAlias(m, s)
	m.Manifest.ConfiguredRootID = "root-b"
	otherGroup, _ := rawGroupID(m, s)
	assert.Equal(t, group, otherGroup)
	assert.Equal(t, alias, rawBaseAlias(m, s))
	// Copies from separate installations must remain separate conversations.
	m.Manifest.SourceKey = "/instances/b/conversations/conv.db"
	otherGroup, _ = rawGroupID(m, s)
	assert.NotEqual(t, group, otherGroup)
	assert.NotEqual(t, alias, rawBaseAlias(m, s))
	// Other source-local providers retain their configured-root identity.
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentPiebald} {
		m.Manifest.Provider = agent
		before := rawLocalSourceID(m)
		m.Manifest.ConfiguredRootID += "-new"
		assert.NotEqual(t, before, rawLocalSourceID(m))
	}
}
