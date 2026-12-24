package parser

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderConfigCloneCopiesRoots(t *testing.T) {
	t.Parallel()
	cfg := ProviderConfig{
		Roots:   []string{"one", "two"},
		Machine: "devbox",
	}

	clone := cfg.Clone()
	rootsCopy := cfg.RootsCopy()
	cfg.Roots[0] = "mutated"
	clone.Roots[1] = "clone-mutated"
	rootsCopy[1] = "copy-mutated"

	assert.Equal(t, []string{"one", "clone-mutated"}, clone.Roots)
	assert.Equal(t, []string{"one", "copy-mutated"}, rootsCopy)
	assert.Equal(t, []string{"mutated", "two"}, cfg.Roots)
	assert.Equal(t, "devbox", clone.Machine)
}

func TestProviderBaseZeroValueOptionalMethods(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var base ProviderBase

	discovered, err := base.Discover(ctx)
	require.NoError(t, err)
	assert.Empty(t, discovered)

	plan, err := base.WatchPlan(ctx)
	require.NoError(t, err)
	assert.Empty(t, plan.Roots)

	changed, err := base.SourcesForChangedPath(ctx, ChangedPathRequest{
		Path:      "/tmp/session.jsonl",
		EventKind: "write",
		WatchRoot: "/tmp",
	})
	require.NoError(t, err)
	assert.Empty(t, changed)

	source, found, err := base.FindSource(ctx, FindSourceRequest{
		RawSessionID:       "raw",
		FullSessionID:      "agent:raw",
		StoredFilePath:     "/tmp/session.jsonl",
		FingerprintKey:     "/tmp/session.jsonl",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, source)

	fingerprint, err := base.Fingerprint(ctx, SourceRef{
		Provider: AgentCodex,
		Key:      "source",
	})
	require.Error(t, err)
	assert.Empty(t, fingerprint)
	require.ErrorIs(t, err, ErrUnsupportedProviderFeature)
	var unsupported UnsupportedProviderFeatureError
	require.ErrorAs(t, err, &unsupported)
	assert.Equal(t, AgentType(""), unsupported.Provider)
	assert.Equal(t, ProviderFeatureFingerprint, unsupported.Feature)

	incremental, status, err := base.ParseIncremental(ctx, IncrementalRequest{
		Source:       SourceRef{Provider: AgentCodex, Key: "source"},
		Fingerprint:  SourceFingerprint{Key: "source"},
		SessionID:    "codex:session",
		Offset:       1024,
		StartOrdinal: 7,
		Machine:      "devbox",
	})
	require.NoError(t, err)
	assert.Equal(t, IncrementalUnsupported, status)
	assert.Empty(t, incremental)

	_, ok := any(base).(Provider)
	assert.False(t, ok, "ProviderBase must not satisfy Provider without Parse")
}

func TestUnsupportedProviderFeatureErrorWrapsSentinel(t *testing.T) {
	t.Parallel()
	err := UnsupportedProviderFeatureError{
		Provider: AgentCodex,
		Feature:  ProviderFeatureFingerprint,
	}

	require.ErrorIs(t, err, ErrUnsupportedProviderFeature)
	assert.Contains(t, err.Error(), string(AgentCodex))
	assert.Contains(t, err.Error(), ProviderFeatureFingerprint)
}

func TestCapabilitySupportTextAndJSON(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "unsupported", CapabilityUnsupported.String())
	assert.Equal(t, "supported", CapabilitySupported.String())
	assert.Equal(t, "not_applicable", CapabilityNotApplicable.String())

	marshaled, err := json.Marshal(CapabilitySupported)
	require.NoError(t, err)
	assert.JSONEq(t, `"supported"`, string(marshaled))

	var decoded CapabilitySupport
	require.NoError(t, json.Unmarshal([]byte(`"not_applicable"`), &decoded))
	assert.Equal(t, CapabilityNotApplicable, decoded)

	text, err := CapabilitySupported.MarshalText()
	require.NoError(t, err)
	assert.Equal(t, "supported", string(text))

	require.NoError(t, decoded.UnmarshalText([]byte("unsupported")))
	assert.Equal(t, CapabilityUnsupported, decoded)
	assert.Error(t, decoded.UnmarshalText([]byte("bogus")))
}

func TestStoredSourceHintScopesDistinguishContainersFromExactMembers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	forge, ok := newTestProvider(AgentForge, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	forgeScopes := forge.(StoredSourceHintScopeProvider)
	dbPath := filepath.Join(root, ForgeDBFilename)
	assert.Equal(t, []StoredSourceHintScope{{
		Path: dbPath, IncludeVirtualMembers: true,
	}}, forgeScopes.StoredSourceHintScopes(ChangedPathRequest{
		Path: dbPath + "-wal", WatchRoot: root,
	}))
	virtualPath := VirtualSourcePath(dbPath, "conversation-a")
	assert.Equal(t, []StoredSourceHintScope{{Path: virtualPath}},
		forgeScopes.StoredSourceHintScopes(ChangedPathRequest{
			Path: virtualPath, WatchRoot: root,
		}))

	visualStudio, ok := newTestProvider(AgentVSCopilot, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	visualStudioScopes := visualStudio.(StoredSourceHintScopeProvider)
	conversationID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	container := filepath.Join(
		root, ".vs", "SampleApp", "copilot-chat", "thread", "sessions",
		conversationID,
	)
	assert.Equal(t, []StoredSourceHintScope{{
		Path: container, IncludeVirtualMembers: true,
	}}, visualStudioScopes.StoredSourceHintScopes(ChangedPathRequest{Path: container}))
	member := VisualStudioCopilotVirtualPath(container, conversationID)
	assert.Equal(t, []StoredSourceHintScope{{Path: member}},
		visualStudioScopes.StoredSourceHintScopes(ChangedPathRequest{Path: member}))
}

func TestProviderMigrationModesRestrictImportOnlyMode(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: AgentDef{
			Type:        AgentCodex,
			DisplayName: "Codex",
		},
	}
	modes := map[AgentType]ProviderMigrationMode{
		AgentCodex: ProviderMigrationImportOnly,
	}

	err := ValidateProviderMigrationModes([]ProviderFactory{factory}, modes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(AgentCodex))
	assert.Contains(t, err.Error(), string(ProviderMigrationImportOnly))
}

type testProviderFactory struct {
	def  AgentDef
	caps Capabilities
}

func (f testProviderFactory) Definition() AgentDef {
	return CloneAgentDef(f.def)
}

func (f testProviderFactory) Capabilities() Capabilities {
	return f.caps
}

func (f testProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	return &testProvider{
		Def:    CloneAgentDef(f.def),
		Caps:   f.caps,
		Config: cfg.Clone(),
	}
}

type testProvider struct {
	ProviderBase
}

func (p *testProvider) Parse(context.Context, ParseRequest) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}
