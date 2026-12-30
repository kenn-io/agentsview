package parser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rawCaptureTestProvider struct {
	ProviderBase
	plan   RawCapturePlan
	err    error
	called bool
}

func (p *rawCaptureTestProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func (p *rawCaptureTestProvider) PlanRawCapture(
	_ context.Context,
	_ SourceRef,
) (RawCapturePlan, error) {
	p.called = true
	return p.plan, p.err
}

type rawCaptureUndeclaredProvider struct {
	ProviderBase
}

type streamingRawCaptureTestProvider struct {
	rawCaptureTestProvider
	sources     []SourceRef
	complete    bool
	streamCalls int
}

func (p *streamingRawCaptureTestProvider) DiscoverRawCaptureSourcesEach(
	_ context.Context,
	yield func(SourceRef) error,
) (bool, error) {
	p.streamCalls++
	for _, source := range p.sources {
		if err := yield(source); err != nil {
			return false, err
		}
	}
	return p.complete, nil
}

func (p *streamingRawCaptureTestProvider) RawCaptureSourcesForChangedPath(
	context.Context,
	ChangedPathRequest,
) ([]SourceRef, error) {
	return nil, nil
}

func (p *rawCaptureUndeclaredProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func rawCaptureTestCapabilities() Capabilities {
	return Capabilities{RawCapture: RawCaptureCapabilities{
		Support:  CapabilitySupported,
		Shape:    RawCaptureShapeFiles,
		Append:   RawCaptureAppendOne,
		Snapshot: RawCaptureSnapshotNone,
	}}
}

func TestStreamRawCaptureSourcesUsesProviderStreamWithoutCollecting(t *testing.T) {
	t.Parallel()
	provider := &streamingRawCaptureTestProvider{
		sources: []SourceRef{
			{Provider: AgentClaude, Key: "a"},
			{Provider: AgentClaude, Key: "b"},
		},
		complete: true,
	}
	provider.Def = AgentDef{Type: AgentClaude}
	provider.Caps = rawCaptureTestCapabilities()
	var got []string

	complete, err := StreamRawCaptureSources(
		t.Context(), provider, func(source SourceRef) error {
			got = append(got, source.Key)
			return nil
		},
	)

	require.NoError(t, err)
	assert.True(t, complete)
	assert.Equal(t, []string{"a", "b"}, got)
	assert.Equal(t, 1, provider.streamCalls)
}

func TestDiscoverRawCaptureSourcesCollectsProviderStream(t *testing.T) {
	t.Parallel()
	provider := &streamingRawCaptureTestProvider{
		sources: []SourceRef{
			{Provider: AgentClaude, Key: "a"},
			{Provider: AgentClaude, Key: "b"},
		},
		complete: true,
	}
	provider.Def = AgentDef{Type: AgentClaude}
	provider.Caps = rawCaptureTestCapabilities()

	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)

	require.NoError(t, err)
	assert.True(t, discovery.Complete)
	assert.Equal(t, []SourceRef{
		{Provider: AgentClaude, Key: "a"},
		{Provider: AgentClaude, Key: "b"},
	}, discovery.Sources)
	assert.Equal(t, 1, provider.streamCalls)
}

func TestResolveRawCapturePlanLeavesUnsupportedProviderUntouched(t *testing.T) {
	t.Parallel()
	provider := &rawCaptureTestProvider{
		Def: AgentDef{Type: AgentClaude},
	}

	plan, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, plan)
	assert.False(t, provider.called, "unsupported capability must not invoke the planner")
}

func TestResolveRawCapturePlanRequiresDeclaredInterface(t *testing.T) {
	t.Parallel()
	provider := &rawCaptureUndeclaredProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
	}

	_, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrUnsupportedProviderFeature)
}

func TestResolveRawCapturePlanValidatesProviderOwnedPlan(t *testing.T) {
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0o755))
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))

	valid := RawCapturePlan{
		ConfiguredRoot: captureRoot,
		CaptureRoot:    captureRoot,
		SourceKey:      "source-1",
		Entries: []RawCaptureEntry{{
			Path:       "project/session.jsonl",
			LocalPath:  localPath,
			Appendable: true,
		}},
	}

	tests := []struct {
		name       string
		source     SourceRef
		mutatePlan func(*RawCapturePlan)
	}{
		{
			name:   "provider mismatch",
			source: SourceRef{Provider: AgentCodex, Key: "source-1"},
		},
		{
			name:   "absolute logical path",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "/session.jsonl"
			},
		},
		{
			name:   "parent traversal",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "../session.jsonl"
			},
		},
		{
			name:   "control character",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session\x01.jsonl"
			},
		},
		{
			name:   "alternate data stream",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session.jsonl:secret"
			},
		},
		{
			name:   "Windows reserved component",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/CON.txt"
			},
		},
		{
			name:   "Windows trailing dot",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session."
			},
		},
		{
			name:   "duplicate logical path",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries = append(plan.Entries, plan.Entries[0])
			},
		},
		{
			name:   "outside capture root",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				outside := filepath.Join(t.TempDir(), "session.jsonl")
				require.NoError(t, os.WriteFile(outside, []byte("two\n"), 0o600))
				plan.Entries[0].LocalPath = outside
			},
		},
		{
			name:   "two appendable entries",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				other := filepath.Join(captureRoot, "project", "other.jsonl")
				require.NoError(t, os.WriteFile(other, []byte("two\n"), 0o600))
				plan.Entries = append(plan.Entries, RawCaptureEntry{
					Path:       "project/other.jsonl",
					LocalPath:  other,
					Appendable: true,
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := valid
			plan.Entries = append([]RawCaptureEntry(nil), valid.Entries...)
			if tt.mutatePlan != nil {
				tt.mutatePlan(&plan)
			}
			provider := &rawCaptureTestProvider{
				Def:  AgentDef{Type: AgentClaude},
				Caps: rawCaptureTestCapabilities(),
				plan: plan,
			}

			_, ok, err := ResolveRawCapturePlan(t.Context(), provider, tt.source)

			require.Error(t, err)
			assert.False(t, ok)
			assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
		})
	}
}

func TestResolveRawCapturePlanReturnsIndependentValidatedCopy(t *testing.T) {
	t.Parallel()
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		plan: RawCapturePlan{
			ConfiguredRoot: captureRoot,
			CaptureRoot:    captureRoot,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path:       "session.jsonl",
				LocalPath:  localPath,
				Appendable: true,
			}},
		},
	}

	plan, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "session.jsonl", plan.Entries[0].Path)
	provider.plan.Entries[0].Path = "mutated.jsonl"
	assert.Equal(t, "session.jsonl", plan.Entries[0].Path)
}

func TestResolveRawCapturePlanRejectsUnknownAppendPolicy(t *testing.T) {
	t.Parallel()
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))
	capabilities := rawCaptureTestCapabilities()
	capabilities.RawCapture.Append = RawCaptureAppendPolicy(99)
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: capabilities,
		plan: RawCapturePlan{
			ConfiguredRoot: captureRoot,
			CaptureRoot:    captureRoot,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path:       "session.jsonl",
				LocalPath:  localPath,
				Appendable: true,
			}},
		},
	}

	_, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.False(t, supported)
	assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
}

func TestResolveRawCapturePlanPropagatesProviderError(t *testing.T) {
	t.Parallel()
	want := errors.New("capture plan failed")
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		err:  want,
	}

	_, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	assert.False(t, supported)
	assert.ErrorIs(t, err, want)
}

func TestResolveRawCapturePlanDoesNotExposeLocalPathInFilesystemError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	missing := filepath.Join(root, "private", "missing.jsonl")
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		plan: RawCapturePlan{
			ConfiguredRoot: root,
			CaptureRoot:    root,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path: "project/session.jsonl", LocalPath: missing, Appendable: true,
			}},
		},
	}

	_, _, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.NotContains(t, err.Error(), root)
	assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
}

func TestSQLiteArchiveCapturePlanMembership(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"state.db", "session.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0o600))
	}
	for _, tc := range []struct {
		name, snapshot        string
		shape                 RawCaptureShape
		appendable, wantError bool
	}{
		{name: "database and companion", snapshot: "state.db", shape: RawCaptureShapeSQLiteArchive},
		{name: "file only", shape: RawCaptureShapeSQLiteArchive},
		{name: "missing snapshot", snapshot: "missing.db", shape: RawCaptureShapeSQLiteArchive, wantError: true},
		{name: "appendable archive", snapshot: "state.db", shape: RawCaptureShapeSQLiteArchive, appendable: true, wantError: true},
		{name: "single database shape unchanged", shape: RawCaptureShapeSQLite, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &rawCaptureTestProvider{Def: AgentDef{Type: AgentHermes}, Caps: Capabilities{RawCapture: RawCaptureCapabilities{Support: CapabilitySupported, Shape: tc.shape, Snapshot: RawCaptureSnapshotOnlineBackup}}, plan: RawCapturePlan{ConfiguredRoot: root, CaptureRoot: root, SourceKey: "archive", SnapshotPath: tc.snapshot, Entries: []RawCaptureEntry{{Path: "state.db", LocalPath: filepath.Join(root, "state.db")}, {Path: "session.jsonl", LocalPath: filepath.Join(root, "session.jsonl"), Appendable: tc.appendable}}}}
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{Provider: AgentHermes, Key: "archive"})
			if tc.wantError {
				require.ErrorIs(t, err, ErrInvalidRawCapturePlan)
				return
			}
			require.NoError(t, err)
			require.True(t, supported)
			assert.Equal(t, tc.snapshot, plan.SnapshotPath)
			require.Len(t, plan.Entries, 2)
		})
	}
}
