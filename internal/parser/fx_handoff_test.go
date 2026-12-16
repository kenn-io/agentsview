package parser

import (
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFxLookupAvoidsUnrelatedSessions(t *testing.T) {
	path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	writeSourceFile(t, filepath.Join(root, "unrelated", "events.jsonl"), `{}`)
	provider, ok := NewProvider(AgentFx, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	p := provider.(*fxSessionProvider)
	sources := p.sources.(JSONLSourceSet)
	descend := sources.options.DescendPath
	sources.options.DescendPath = func(root, path string) bool {
		assert.NotEqual(t, "unrelated", filepath.Base(path), "ID lookup must not enumerate unrelated sessions")
		return descend(root, path)
	}
	p.sources = sources
	source, found, err := provider.FindSource(t.Context(), FindSourceRequest{FullSessionID: "fx:session-a"})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, path, source.DisplayPath)
}

func TestFxLegacyCertifierDoesNotRetainHistory(t *testing.T) {
	cert := newFxCertifier()
	var event fxEvent
	require.NoError(t, json.Unmarshal([]byte(`{"tool_result":{"call_id":"read","tool_name":"read_file"}}`), &event))
	cert.observe(&event)
	assert.Equal(t, 1, cert.resultsPerCall["read"])
	assert.Empty(t, cert.log, "legacy parsing never rolls back")
}
