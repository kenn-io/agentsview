package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type changedPathPlanFactory struct {
	agent    parser.AgentType
	caps     parser.Capabilities
	provider func(parser.ProviderConfig) *changedPathPlanProvider
}

func (f changedPathPlanFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: f.agent, DisplayName: string(f.agent)}
}

func (f changedPathPlanFactory) Capabilities() parser.Capabilities { return f.caps }

func (f changedPathPlanFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	p := f.provider(cfg.Clone())
	p.ProviderBase = parser.ProviderBase{Def: f.Definition(), Caps: f.caps, Config: cfg.Clone()}
	return p
}

type changedPathPlanProvider struct {
	parser.ProviderBase
	relevance     parser.ChangedPathRelevance
	relevanceErr  error
	sources       []parser.SourceRef
	sourcesErr    error
	discovered    []parser.SourceRef
	discoverErr   error
	discoveries   *int
	hintScopes    []parser.StoredSourceHintScope
	requests      *[]parser.ChangedPathRequest
	reconciled    map[string]parser.SourceRef
	fingerprints  map[string]parser.SourceFingerprint
	outcomes      map[string]parser.ParseOutcome
	parseRequests *[]parser.ParseRequest
}

func (p *changedPathPlanProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(p.Config.Roots))
	for _, root := range p.Config.Roots {
		roots = append(roots, parser.WatchRoot{Path: root})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (p *changedPathPlanProvider) ChangedPathRelevance(
	context.Context, parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	return p.relevance, p.relevanceErr
}

func (p *changedPathPlanProvider) SourcesForChangedPath(
	_ context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if p.requests != nil {
		*p.requests = append(*p.requests, req)
	}
	return append([]parser.SourceRef(nil), p.sources...), p.sourcesErr
}

func (p *changedPathPlanProvider) StoredSourceHintScopes(
	parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return append([]parser.StoredSourceHintScope(nil), p.hintScopes...)
}

func (p *changedPathPlanProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	if p.discoveries != nil {
		*p.discoveries++
	}
	return append([]parser.SourceRef(nil), p.discovered...), p.discoverErr
}

func (p *changedPathPlanProvider) SourceForReconciliation(
	_ context.Context, path, _ string,
) (parser.SourceRef, bool, error) {
	source, ok := p.reconciled[path]
	return source, ok, nil
}

func (p *changedPathPlanProvider) Fingerprint(
	_ context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.fingerprints[source.Key], nil
}

func (p *changedPathPlanProvider) Parse(
	_ context.Context, request parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if p.parseRequests != nil {
		*p.parseRequests = append(*p.parseRequests, request)
	}
	return p.outcomes[request.Source.Key], nil
}

func changedPathPlanCapabilities() parser.Capabilities {
	return parser.Capabilities{Source: parser.SourceCapabilities{
		ClassifyChangedPath:  parser.CapabilitySupported,
		ChangedPathRelevance: parser.CapabilitySupported,
		DiscoverSources:      parser.CapabilitySupported,
	}}
}

func newChangedPathPlanEngine(
	t *testing.T,
	roots map[parser.AgentType][]string,
	factories ...changedPathPlanFactory,
) *Engine {
	t.Helper()
	modes := make(map[parser.AgentType]parser.ProviderMigrationMode, len(factories))
	providerFactories := make([]parser.ProviderFactory, 0, len(factories))
	for _, factory := range factories {
		modes[factory.agent] = parser.ProviderMigrationProviderAuthoritative
		providerFactories = append(providerFactories, factory)
	}
	return NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
		AgentDirs:              roots,
		Machine:                "remote",
		ProviderFactories:      providerFactories,
		ProviderMigrationModes: modes,
		StoredPathResolver: func(path string) (string, bool) {
			return path, true
		},
	})
}

func TestPlanChangedPathsExactIrrelevantAndOutsideRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	exactPath := filepath.Join(root, "changed.jsonl")
	nonDataPath := filepath.Join(root, "metadata.json")
	sourcePath := filepath.Join(root, "session.jsonl")
	caps := changedPathPlanCapabilities()
	factory := changedPathPlanFactory{agent: "plan-exact", caps: caps}
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			sources: []parser.SourceRef{{
				Provider: factory.agent, Key: sourcePath,
				DisplayPath: sourcePath, FingerprintKey: sourcePath,
			}},
		}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factory.agent: {root},
	}, factory)

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{exactPath, exactPath})
	require.NoError(t, err)
	assert.True(t, plan.RecognizesPath(exactPath))
	assert.False(t, plan.RecognizesPath(sourcePath))
	require.Len(t, plan.Files, 1)
	assert.Equal(t, sourcePath, plan.Files[0].Path)
	assert.Empty(t, plan.FallbackProviders)

	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{relevance: parser.ChangedPathNonData}
	}
	engine = newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factory.agent: {root},
	}, factory)
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	plan, err = engine.PlanChangedPathsContext(t.Context(), []string{nonDataPath, outside})
	require.NoError(t, err)
	assert.False(t, plan.RecognizesPath(nonDataPath))
	assert.False(t, plan.RecognizesPath(outside))
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)
}

func TestPlanChangedPathsProviderErrorFallsBackWithoutDroppingExactWork(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	caps := changedPathPlanCapabilities()
	exactSource := filepath.Join(rootA, "session.jsonl")
	exactFactory := changedPathPlanFactory{agent: "plan-exact", caps: caps}
	exactFactory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			sources: []parser.SourceRef{{
				Provider: exactFactory.agent, Key: exactSource,
				DisplayPath: exactSource, FingerprintKey: exactSource,
			}},
		}
	}
	fallbackFactory := changedPathPlanFactory{agent: "plan-fallback", caps: caps}
	fallbackFactory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance:  parser.ChangedPathDataBearing,
			sourcesErr: errors.New("classification unavailable"),
		}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		exactFactory.agent:    {rootA},
		fallbackFactory.agent: {rootB},
	}, exactFactory, fallbackFactory)

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{
		filepath.Join(rootA, "changed.jsonl"),
		filepath.Join(rootB, "changed.jsonl"),
	})
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, exactSource, plan.Files[0].Path)
	assert.Equal(t, []parser.AgentType{fallbackFactory.agent}, plan.FallbackProviders)
}

func TestPlanChangedPathsCancellationAbortsInsteadOfFallingBack(t *testing.T) {
	t.Parallel()
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			factory := changedPathPlanFactory{
				agent: "plan-cancel", caps: changedPathPlanCapabilities(),
			}
			factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
				return &changedPathPlanProvider{relevanceErr: sentinel}
			}
			engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
				factory.agent: {root},
			}, factory)

			plan, err := engine.PlanChangedPathsContext(
				t.Context(), []string{filepath.Join(root, "changed.jsonl")},
			)
			require.ErrorIs(t, err, sentinel)
			assert.Empty(t, plan.Files)
			assert.Empty(t, plan.FallbackProviders)
		})
	}
}

func TestPlanChangedPathsUnprovenPathsUseOwningProviderFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		relevance parser.ChangedPathRelevance
	}{
		{name: "unclassified", relevance: parser.ChangedPathUnclassified},
		{name: "data-bearing without source", relevance: parser.ChangedPathDataBearing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			caps := changedPathPlanCapabilities()
			factory := changedPathPlanFactory{agent: "plan-fallback", caps: caps}
			factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
				return &changedPathPlanProvider{relevance: tc.relevance}
			}
			engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
				factory.agent: {root},
			}, factory)

			plan, err := engine.PlanChangedPathsContext(
				t.Context(), []string{filepath.Join(root, "changed.jsonl")},
			)
			require.NoError(t, err)
			assert.Empty(t, plan.Files)
			assert.Equal(t, []parser.AgentType{factory.agent}, plan.FallbackProviders)
		})
	}
}

func TestPlanChangedPathsPiArtifactBoundary(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO, parser.AgentStepCode} {
		for _, tc := range []struct {
			name       string
			path       string
			rootOrder  string
			wantSource bool
		}{
			{name: "artifact", path: "project/subagent-artifacts/outputs/copy.jsonl"},
			{name: "nested artifact", path: "project/parent/run/subagent-artifacts/copy.jsonl"},
			{name: "nested session", path: "project/parent/run/session.jsonl", wantSource: true},
			{name: "similar directory", path: "project/subagent-artifacts-copy/session.jsonl", wantSource: true},
			{name: "explicit root", path: "project/subagent-artifacts/session.jsonl", rootOrder: "only", wantSource: true},
			{name: "broad root first", path: "project/subagent-artifacts/session.jsonl", rootOrder: "broad", wantSource: true},
			{name: "explicit root first", path: "project/subagent-artifacts/session.jsonl", rootOrder: "explicit", wantSource: true},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				artifactRoot := filepath.Join(root, "project", "subagent-artifacts")
				roots := []string{root}
				switch tc.rootOrder {
				case "only":
					roots = []string{artifactRoot}
				case "broad":
					roots = []string{root, artifactRoot}
				case "explicit":
					roots = []string{artifactRoot, root}
				}
				path := filepath.Join(root, filepath.FromSlash(tc.path))
				for _, candidate := range []string{path, filepath.Join(root, "unrelated.jsonl")} {
					require.NoError(t, os.MkdirAll(filepath.Dir(candidate), 0o755))
					require.NoError(t, os.WriteFile(candidate, []byte(
						"{\"type\":\"session\",\"id\":\"fixture\",\"cwd\":\"/work\"}\n",
					), 0o600))
				}
				engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
					AgentDirs: map[parser.AgentType][]string{agent: roots},
					Machine:   "remote",
				})
				t.Cleanup(engine.Close)

				plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
				require.NoError(t, err)
				type plannedWork struct {
					Paths             []string
					FallbackProviders []parser.AgentType
				}
				got := plannedWork{FallbackProviders: plan.FallbackProviders}
				for _, file := range plan.Files {
					got.Paths = append(got.Paths, file.Path)
				}
				want := plannedWork{}
				if tc.wantSource {
					want.Paths = []string{path}
				}
				assert.Equal(t, want, got)
				if tc.wantSource {
					return
				}
				result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
				require.NoError(t, err)
				assert.Equal(t, ChangedPathSyncResult{
					CachedSourceKeys:        map[string]struct{}{},
					CachedFallbackProviders: map[parser.AgentType]int{},
				}, result)
			})
		}
	}
}

func TestPlanChangedPathsRemovedTranscript(t *testing.T) {
	t.Parallel()
	const id = "019eb791-cf7d-75c1-8439-9ed74c122abc"
	const rollout = "rollout-2026-08-15T10-00-00-" + id + ".jsonl"
	for _, tc := range []struct {
		agent      parser.AgentType
		old, moved string
	}{
		{parser.AgentCodex, "2026/08/15/" + rollout, rollout},
		{parser.AgentClaude, "project-a/" + id + ".jsonl", "project-b/" + id + ".jsonl"},
		{parser.AgentAntigravityCLI, "conversations/" + id + ".db", "conversations/" + id + ".db"},
		{parser.AgentAntigravity, "conversations/" + id + ".db", "conversations/" + id + ".db"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root, other := t.TempDir(), t.TempDir()
			path, moved := filepath.Join(root, tc.old), filepath.Join(other, tc.moved)
			d := dbtest.OpenTestDB(t)
			def, ok := parser.AgentByType(tc.agent)
			require.True(t, ok)
			fullID := "remote~" + def.IDPrefix + id
			stored := func(path string) string { return "remote:" + path }
			require.NoError(t, d.UpsertSession(ctx, db.Session{
				ID: fullID, Machine: "remote", Agent: string(tc.agent), FilePath: new(stored(path)),
			}))
			e := NewEngine(ctx, d, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: {root, other}},
				Machine:   "remote", IDPrefix: "remote~", PathRewriter: stored,
			})
			t.Cleanup(e.Close)
			dbtest.WriteTestFile(t, moved, nil)
			// Only the removal was reported. Find the copy that still exists.
			plan, err := e.PlanChangedPathsContext(ctx, []string{path})
			require.NoError(t, err)
			assert.Empty(t, plan.FallbackProviders)
			require.Len(t, plan.Files, 1)
			assert.Equal(t, moved, plan.Files[0].Path)

			require.NoError(t, os.Remove(moved))
			plan, err = e.PlanChangedPathsContext(ctx, []string{path})
			require.NoError(t, err)
			assert.True(t, plan.RecognizesPath(path))
			assert.Empty(t, plan.FallbackProviders)
			assert.Empty(t, plan.Files)
			result, err := e.SyncChangedPathPlanContext(ctx, plan, nil)
			require.NoError(t, err)
			assert.Zero(t, result.FilesDiscovered)
			assert.Equal(t, stored(path), d.GetSessionFilePath(ctx, fullID))

			plan, err = e.PlanChangedPathsContext(ctx, []string{filepath.Join(root, "unknown.bin")})
			require.NoError(t, err)
			assert.Equal(t, []parser.AgentType{tc.agent}, plan.FallbackProviders)
		})
	}
}

func TestCodexUnchangedGeneratedProject(t *testing.T) {
	t.Parallel()
	const id = "019eb791-cf7d-75c1-8439-9ed74c122abc"
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-08-15T10-00-00-"+id+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, "/workspace/roborev-ci-12-345", "codex_cli_rs", "2026-08-15T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "first prompt", "2026-08-15T10:00:01Z"),
	)))
	d := dbtest.OpenTestDB(t)
	cfg := EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "remote", IDPrefix: "remote~",
		PathRewriter: func(path string) string { return "remote:" + path },
	}
	e := NewEngine(t.Context(), d, cfg)
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
	s, err := d.GetSessionFull(t.Context(), "remote~codex:"+id)
	require.NoError(t, err)
	require.NotNil(t, s)
	require.True(t, parser.NeedsProjectReparse(s.Project))
	assert.Zero(t, e.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "second answer", "2026-08-15T10:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "third answer", "2026-08-15T10:00:03Z"),
	)))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
	after, err := d.GetSessionFull(t.Context(), s.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.True(t, after.LastWriteIncremental)
	assert.Equal(t, s.Project, after.Project)
	assert.Equal(t, 3, after.MessageCount)

	// Both usage records arrive after their replies have been committed.
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
		testjsonl.CodexTokenCountJSON("2026-08-15T10:00:04Z", 150, 15, 1000),
		testjsonl.CodexTokenCountJSON("2026-08-15T10:00:05Z", 240, 35, 1000),
	)))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
	e.FlushSignals()
	after, err = d.GetSessionFull(t.Context(), s.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.True(t, after.LastWriteIncremental)
	requireFreshImportParity(t, d, cfg, s.ID, "second", "third")
}

func TestPlanChangedPathsClaudeProcessesOnlyChangedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	var changedPath string
	for i := range 12 {
		path := filepath.Join(projectDir, fmt.Sprintf("session-%02d.jsonl", i))
		body := testjsonl.NewSessionBuilder().AddClaudeUser(
			"2026-08-14T10:00:00Z", fmt.Sprintf("message %d", i),
		).String()
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		if i == 5 {
			changedPath = path
		}
	}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "remote",
	})
	t.Cleanup(engine.Close)

	plan, err := engine.PlanChangedPathsContext(
		t.Context(), []string{changedPath},
	)
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, changedPath, plan.Files[0].Path)
	assert.Empty(t, plan.FallbackProviders)

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.FilesDiscovered)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Synced)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 20})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1,
		"bounded processing must not import unrelated Claude sessions")
	assert.Equal(t, "session-05", page.Sessions[0].ID)
}

// A remote mirror journal lists changed tool-result sidecars as well as
// transcripts. The Claude parse reads those sidecars, so a changed sidecar
// must select its owning transcript instead of re-reading every Claude
// session on the host.
func TestPlanChangedPathsClaudeToolResultSelectsOwningSession(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	for i := range 12 {
		path := filepath.Join(projectDir, fmt.Sprintf("session-%02d.jsonl", i))
		body := testjsonl.NewSessionBuilder().AddClaudeUser(
			"2026-08-14T10:00:00Z", fmt.Sprintf("message %d", i),
		).String()
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	owner := filepath.Join(projectDir, "session-05.jsonl")
	subagent := filepath.Join(projectDir, "session-05", "subagents", "agent-a1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(subagent), 0o755))
	require.NoError(t, os.WriteFile(subagent, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-08-14T10:00:00Z", "subagent").String()), 0o600))
	tests := []struct {
		name  string
		path  string
		files []string
	}{
		{
			// Subagents also read root results, but their transcript-only
			// fingerprints cannot change with them.
			name:  "session result",
			path:  filepath.Join(projectDir, "session-05", "tool-results", "out.txt"),
			files: []string{owner},
		},
		{
			name: "subagent result",
			path: filepath.Join(
				projectDir, "session-05", "subagents", "agent-a1", "tool-results", "out.txt",
			),
			files: []string{subagent},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.MkdirAll(filepath.Dir(tc.path), 0o755))
			require.NoError(t, os.WriteFile(tc.path, []byte("output\n"), 0o600))
			database := dbtest.OpenTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "remote",
			})
			t.Cleanup(engine.Close)

			plan, err := engine.PlanChangedPathsContext(t.Context(), []string{tc.path})
			require.NoError(t, err)
			paths := make([]string, 0, len(plan.Files))
			for _, file := range plan.Files {
				paths = append(paths, file.Path)
			}
			assert.Equal(t, tc.files, paths)
			assert.Empty(t, plan.FallbackProviders)
		})
	}
}

func TestPlanChangedPathsCodexIndexUsesStoredArchivedDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	liveRoot := filepath.Join(root, "sessions")
	archiveRoot := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(liveRoot, 0o755))
	require.NoError(t, os.MkdirAll(archiveRoot, 0o755))
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122abc"
	livePath := filepath.Join(
		liveRoot, "2026", "08", "15",
		"rollout-2026-08-15T10-00-00-"+uuid+".jsonl",
	)
	archivePath := filepath.Join(
		archiveRoot, "rollout-2026-08-14T10-00-00-"+uuid+".jsonl",
	)
	for path, content := range map[string]string{
		livePath:    "live stale copy",
		archivePath: "archived tracked copy",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		body := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				uuid, "/workspace/project", "codex_cli_rs", "2026-08-15T10:00:00Z",
			),
			testjsonl.CodexMsgJSON("user", content, "2026-08-15T10:00:01Z"),
		)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Renamed title"}`+"\n",
	), 0o600))
	database := dbtest.OpenTestDB(t)
	toStoredPath := func(path string) string {
		rel, err := filepath.Rel(root, path)
		if err == nil && !strings.HasPrefix(rel, "..") {
			return "remote:/codex/" + filepath.ToSlash(rel)
		}
		return path
	}
	storedPath := toStoredPath(archivePath)
	oldName := "Old title"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "remote~codex:" + uuid, Agent: string(parser.AgentCodex),
		Machine: "remote", FilePath: &storedPath, SessionName: &oldName,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {liveRoot, archiveRoot},
		},
		Machine: "remote", IDPrefix: "remote~", PathRewriter: toStoredPath,
	})
	t.Cleanup(engine.Close)

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{indexPath})

	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, archivePath, plan.Files[0].Path)
	assert.Empty(t, plan.FallbackProviders)
}

func TestSyncChangedPathPlanPrefersLiveCodexDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	liveRoot := filepath.Join(root, "sessions")
	archiveRoot := filepath.Join(root, "archived_sessions")
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c123def"
	livePath := filepath.Join(
		liveRoot, "2026", "08", "15",
		"rollout-2026-08-15T10-00-00-"+uuid+".jsonl",
	)
	archivePath := filepath.Join(
		archiveRoot, "rollout-2026-08-14T10-00-00-"+uuid+".jsonl",
	)
	for path, content := range map[string]string{
		livePath:    "preferred live content",
		archivePath: "stale archived content",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		body := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				uuid, "/workspace/project", "codex_cli_rs", "2026-08-15T10:00:00Z",
			),
			testjsonl.CodexMsgJSON("user", content, "2026-08-15T10:00:01Z"),
		)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {liveRoot, archiveRoot},
		},
		Machine: "remote",
	})
	t.Cleanup(engine.Close)

	plan, err := engine.PlanChangedPathsContext(
		t.Context(), []string{archivePath, livePath},
	)
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, livePath, plan.Files[0].Path)
	prune := plan.PruneScope(map[string]struct{}{
		archivePath: {},
		livePath:    {},
	})
	require.Len(t, prune.Files, 2)
	assert.ElementsMatch(t, []string{archivePath, livePath}, []string{
		prune.Files[0].Path,
		prune.Files[1].Path,
	})

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Synced)
	messages, err := database.GetMessages(
		t.Context(), "codex:"+uuid, 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "preferred live content", messages[0].Content)
}

func TestPlanChangedPathsOmnigentIncludesStoredDescendants(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	physicalRoot := t.TempDir()
	physicalContainer := filepath.Join(physicalRoot, "chat.db")
	physicalParent := parser.VirtualSourcePath(physicalContainer, "parent")
	physicalChild := parser.VirtualSourcePath(physicalContainer, "child")
	storedContainer := "/remote/omnigent/chat.db"
	storedParent := parser.VirtualSourcePath(storedContainer, "parent")
	storedChild := parser.VirtualSourcePath(storedContainer, "child")
	parentID := "remote~omnigent:parent"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: parentID, Agent: string(parser.AgentOmnigent), Machine: "remote",
		FilePath: &storedParent,
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "remote~omnigent:child", Agent: string(parser.AgentOmnigent),
		Machine: "remote", ParentSessionID: &parentID, FilePath: &storedChild,
	}))
	parentSource := parser.SourceRef{
		Provider: parser.AgentOmnigent, Key: physicalParent,
		DisplayPath: physicalParent, FingerprintKey: physicalParent,
	}
	childSource := parser.SourceRef{
		Provider: parser.AgentOmnigent, Key: physicalChild,
		DisplayPath: physicalChild, FingerprintKey: physicalChild,
	}
	parentResult := syncfixture.FixtureResult(
		"omnigent:parent", parser.AgentOmnigent, "project",
		physicalParent, parser.SourceFingerprint{Key: physicalParent, MTimeNS: 2},
	)
	parentResult.Session.Cwd = "/workspace/new"
	parentResult.Session.GitBranch = "feature"
	childResult := syncfixture.FixtureResult(
		"omnigent:child", parser.AgentOmnigent, "project",
		physicalChild, parser.SourceFingerprint{Key: physicalChild, MTimeNS: 2},
	)
	childResult.Session.Cwd = "/workspace/new"
	childResult.Session.GitBranch = "feature"
	childResult.Session.ParentSessionID = "omnigent:parent"
	var parseRequests []parser.ParseRequest
	factory := changedPathPlanFactory{
		agent: parser.AgentOmnigent, caps: changedPathPlanCapabilities(),
	}
	factory.caps.Source.CompositeFingerprint = parser.CapabilitySupported
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			sources:   []parser.SourceRef{parentSource},
			reconciled: map[string]parser.SourceRef{
				physicalChild: childSource,
			},
			fingerprints: map[string]parser.SourceFingerprint{
				physicalParent: {Key: physicalParent, MTimeNS: 2},
				physicalChild:  {Key: physicalChild, MTimeNS: 2},
			},
			outcomes: map[string]parser.ParseOutcome{
				physicalParent: {
					Results: []parser.ParseResultOutcome{{
						Result: parentResult, DataVersion: parser.DataVersionCurrent,
					}},
					ResultSetComplete: true,
				},
				physicalChild: {
					Results: []parser.ParseResultOutcome{{
						Result: childResult, DataVersion: parser.DataVersionCurrent,
					}},
					ResultSetComplete: true,
				},
			},
			parseRequests: &parseRequests,
		}
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOmnigent: {physicalRoot},
		},
		Machine: "remote", IDPrefix: "remote~",
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentOmnigent: parser.ProviderMigrationProviderAuthoritative,
		},
		StoredPathResolver: func(path string) (string, bool) {
			if path == storedChild {
				return physicalChild, true
			}
			return "", false
		},
	})
	t.Cleanup(engine.Close)

	plan, err := engine.PlanChangedPathsContext(
		t.Context(), []string{physicalContainer},
	)

	require.NoError(t, err)
	require.Len(t, plan.Files, 2)
	assert.ElementsMatch(t, []string{physicalParent, physicalChild}, []string{
		plan.Files[0].Path, plan.Files[1].Path,
	})
	assert.Empty(t, plan.FallbackProviders)

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, result.FilesProcessed)
	require.Len(t, parseRequests, 2)
	child, err := database.GetSession(t.Context(), "remote~omnigent:child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, "/workspace/new", child.Cwd)
	assert.Equal(t, "feature", child.GitBranch)
}

func TestPlanChangedPathsDeletionClassifiesWithoutPhysicalStat(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	deletedPath := filepath.Join(root, "deleted.jsonl")
	ownerPath := filepath.Join(root, "owner.jsonl")
	caps := changedPathPlanCapabilities()
	factory := changedPathPlanFactory{agent: "plan-delete", caps: caps}
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			sources: []parser.SourceRef{{
				Provider: factory.agent, Key: ownerPath,
				DisplayPath: ownerPath, FingerprintKey: ownerPath,
			}},
		}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factory.agent: {root},
	}, factory)
	require.NoFileExists(t, deletedPath)

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{deletedPath})
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, ownerPath, plan.Files[0].Path)
}

func TestPlanChangedPathsExactUsesPreferredClaudeDuplicate(t *testing.T) {
	t.Parallel()
	liveRoot := t.TempDir()
	archiveRoot := t.TempDir()
	livePath := filepath.Join(liveRoot, "proj-live", "exact-duplicate.jsonl")
	archivePath := filepath.Join(archiveRoot, "proj-archive", "exact-duplicate.jsonl")
	for _, path := range []string{livePath, archivePath} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	}
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, older, older))
	require.NoError(t, os.Chtimes(livePath, newer, newer))

	database := dbtest.OpenTestDB(t)
	liveInfo, err := os.Stat(livePath)
	require.NoError(t, err)
	liveSize := liveInfo.Size()
	liveMtime := liveInfo.ModTime().UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "exact-duplicate", Agent: string(parser.AgentClaude), Machine: "remote",
		FilePath: &livePath, FileSize: &liveSize, FileMtime: &liveMtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"exact-duplicate", db.CurrentDataVersion(),
	))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {liveRoot, archiveRoot},
		},
		Machine: "remote",
	})
	t.Cleanup(engine.Close)
	scanCalls := 0
	engine.claudeProjectSessionFiles = func(string) []parser.DiscoveredFile {
		scanCalls++
		return nil
	}

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{archivePath})
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	assert.Equal(t, livePath, plan.Files[0].Path)
	assert.Zero(t, scanCalls,
		"exact duplicate lookup must not enumerate the full Claude corpus")
}

func TestPlanChangedPathsDoesNotScanClaudeCorpusForExactBatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "project", "shared-session.jsonl")
	caps := changedPathPlanCapabilities()
	factory := changedPathPlanFactory{agent: parser.AgentClaude, caps: caps}
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			sources: []parser.SourceRef{{
				Provider: parser.AgentClaude, Key: sourcePath,
				DisplayPath: sourcePath, FingerprintKey: sourcePath,
			}},
		}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		parser.AgentClaude: {root},
	}, factory)
	scanCalls := 0
	engine.claudeProjectSessionFiles = func(string) []parser.DiscoveredFile {
		scanCalls++
		return nil
	}
	changedPaths := make([]string, 16)
	for i := range changedPaths {
		changedPaths[i] = filepath.Join(root, fmt.Sprintf("changed-%02d.jsonl", i))
	}

	plan, err := engine.PlanChangedPathsContext(t.Context(), changedPaths)

	require.NoError(t, err)
	assert.Zero(t, scanCalls,
		"exact planning must not enumerate the full Claude corpus")
	require.Len(t, plan.Files, 1)
	assert.Equal(t, sourcePath, plan.Files[0].Path)
	for _, changedPath := range changedPaths {
		attribution, ok := plan.attribution[changedPath]
		require.True(t, ok)
		require.Len(t, attribution.files, 1)
		assert.Equal(t, sourcePath, attribution.files[0].Path)
	}
}

func TestPlanChangedPathsTranslatesStoredHintsOrFallsBack(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	changedPath := filepath.Join(root, "container.db")
	require.NoError(t, os.WriteFile(changedPath, []byte("fixture"), 0o600))
	storedPath := "remote:/sessions/container.db#member"
	physicalHint := changedPath + "#member"
	storedContainer := "remote:/sessions/container.db"
	caps := changedPathPlanCapabilities()
	caps.Source.StoredSourceHints = parser.CapabilitySupported
	var requests []parser.ChangedPathRequest
	factory := changedPathPlanFactory{agent: "plan-hints", caps: caps}
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			relevance: parser.ChangedPathDataBearing,
			hintScopes: []parser.StoredSourceHintScope{{
				Path: changedPath, IncludeVirtualMembers: true,
			}},
			requests: &requests,
			sources: []parser.SourceRef{{
				Provider: factory.agent, Key: physicalHint,
				DisplayPath: physicalHint, FingerprintKey: physicalHint,
			}},
		}
	}
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "plan-hints:member", Agent: string(factory.agent), Machine: "remote",
		Project: "fixture", FilePath: &storedPath,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{factory.agent: {root}},
		Machine:   "remote", ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			factory.agent: parser.ProviderMigrationProviderAuthoritative,
		},
		StoredPathResolver: func(path string) (string, bool) {
			return physicalHint, path == storedPath
		},
		PathRewriter: func(path string) string {
			if path == changedPath {
				return storedContainer
			}
			return path
		},
	})

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{changedPath})
	require.NoError(t, err)
	assert.Empty(t, plan.FallbackProviders)
	require.Len(t, requests, 1)
	assert.Equal(t, []string{physicalHint}, requests[0].StoredSourcePaths)

	engine.files.StoredPathResolver = func(string) (string, bool) { return "", false }
	requests = nil
	plan, err = engine.PlanChangedPathsContext(t.Context(), []string{changedPath})
	require.NoError(t, err)
	assert.Empty(t, plan.Files)
	assert.Equal(t, []parser.AgentType{factory.agent}, plan.FallbackProviders)
	assert.Empty(t, requests, "untranslated hints must prevent bounded classification")
}

func TestPlanChangedPathsRejectsUntrustedInputAndOwnership(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	caps := changedPathPlanCapabilities()
	factory := changedPathPlanFactory{agent: "configured-owner", caps: caps}
	factory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{relevance: parser.ChangedPathNonData}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factory.agent: {root},
	}, factory)

	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{"relative/path"})
	require.Error(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)

	mismatched := factory
	mismatched.agent = "different-owner"
	engine.writer.Sources().ProviderFactories[factory.agent] = mismatched
	plan, err = engine.PlanChangedPathsContext(
		t.Context(), []string{filepath.Join(root, "changed.jsonl")},
	)
	require.Error(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)
}

func TestChangedPathPlanPruneScopeUsesOnlyArmedAttribution(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	armedPath := filepath.Join(root, "armed.jsonl")
	disarmedPath := filepath.Join(root, "disarmed.jsonl")
	armedSource := filepath.Join(root, "armed-session.jsonl")
	disarmedSource := filepath.Join(root, "disarmed-session.jsonl")
	agent := parser.AgentType("plan-projection")
	plan := ChangedPathPlan{
		Files: []parser.DiscoveredFile{
			{Agent: agent, Path: armedSource},
			{Agent: agent, Path: disarmedSource},
		},
		FallbackProviders: []parser.AgentType{agent},
		attribution: map[string]changedPathAttribution{
			armedPath: {
				files: []parser.DiscoveredFile{{Agent: agent, Path: armedSource}},
			},
			disarmedPath: {
				files:             []parser.DiscoveredFile{{Agent: agent, Path: disarmedSource}},
				fallbackProviders: []parser.AgentType{agent},
			},
		},
	}

	nonCanonicalArmedPath := filepath.Join(root, "nested", "..", filepath.Base(armedPath))
	prune := plan.PruneScope(map[string]struct{}{nonCanonicalArmedPath: {}})
	require.Len(t, prune.Files, 1)
	assert.Equal(t, armedSource, prune.Files[0].Path)
	assert.Empty(t, prune.FallbackProviders)
	assert.Len(t, plan.Files, 2)
	assert.Equal(t, []parser.AgentType{agent}, plan.FallbackProviders)
}

func TestChangedPathPlanCountsEveryDisarmedFallbackInput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	agent := parser.AgentType("plan-fallback")
	first := filepath.Join(root, "first.jsonl")
	second := filepath.Join(root, "second.jsonl")
	plan := ChangedPathPlan{attribution: map[string]changedPathAttribution{
		first:  {fallbackProviders: []parser.AgentType{agent}},
		second: {fallbackProviders: []parser.AgentType{agent}},
	}}

	assert.Equal(t, 2, plan.CountCachedSuppressedInputs(
		map[string]struct{}{}, nil, map[parser.AgentType]int{agent: 1},
	))
	assert.Equal(t, 1, plan.CountCachedSuppressedInputs(
		map[string]struct{}{filepath.Join(root, "nested", "..", "first.jsonl"): {}},
		nil, map[parser.AgentType]int{agent: 1},
	))
}

func TestDiscoverChangedPathFallbackIsProviderBounded(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	var discoveriesA, discoveriesB int
	caps := changedPathPlanCapabilities()
	source := filepath.Join(rootA, "session.jsonl")
	factoryA := changedPathPlanFactory{agent: "fallback-a", caps: caps}
	factoryA.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			discoveries: &discoveriesA,
			discovered: []parser.SourceRef{
				{Provider: factoryA.agent, Key: source, DisplayPath: source},
				{Provider: factoryA.agent, Key: source, DisplayPath: source},
			},
		}
	}
	factoryB := changedPathPlanFactory{agent: "fallback-b", caps: caps}
	factoryB.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{discoveries: &discoveriesB}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factoryA.agent: {rootA}, factoryB.agent: {rootB},
	}, factoryA, factoryB)

	discovery, err := engine.discoverChangedPathFallbackProviders(
		t.Context(), []parser.AgentType{factoryA.agent},
	)
	require.NoError(t, err)
	require.Len(t, discovery.files, 1)
	assert.Equal(t, source, discovery.files[0].Path)
	assert.Equal(t, map[parser.AgentType]int{factoryA.agent: 1}, discovery.counts)
	assert.Equal(t, 1, discoveriesA)
	assert.Zero(t, discoveriesB)
}

func TestPlanChangedPathsAntigravityCompanions(t *testing.T) {
	for _, provider := range []struct {
		agent parser.AgentType
		dir   string
	}{
		{parser.AgentAntigravityCLI, "antigravity-cli"},
		{parser.AgentAntigravity, "antigravity"},
	} {
		for _, count := range []int{1, 64} {
			t.Run(fmt.Sprintf("%s_sessions_%d", provider.agent, count), func(t *testing.T) {
				root := t.TempDir()
				nestedRoot := filepath.Join(root, provider.dir)
				conversations := filepath.Join(nestedRoot, "conversations")
				require.NoError(t, os.MkdirAll(conversations, 0o700))
				for i := range count {
					path := filepath.Join(conversations, fmt.Sprintf("session-%d.db", i))
					require.NoError(t, os.WriteFile(path, nil, 0o600))
				}
				source := filepath.Join(conversations, "session-0.db")
				engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentGemini: {root},
						provider.agent:     {nestedRoot},
					},
					Machine: "remote",
				})
				t.Cleanup(engine.Close)

				for _, suffix := range []string{"", "-wal", "-shm"} {
					t.Run(suffix, func(t *testing.T) {
						path := source + suffix
						require.NoError(t, os.WriteFile(path, nil, 0o600))
						plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
						require.NoError(t, err)
						assert.Empty(t, plan.FallbackProviders,
							"SQLite companions must not rescan overlapping roots")
						if suffix == "-shm" {
							assert.Empty(t, plan.Files, "a WAL index contains no session changes")
						} else if assert.Len(t, plan.Files, 1) {
							assert.Equal(t, source, plan.Files[0].Path)
							assert.Equal(t, provider.agent, plan.Files[0].Agent)
						}
					})
				}

				require.NoError(t, os.Remove(source+"-shm"))
				plan, err := engine.PlanChangedPathsContext(t.Context(), []string{source + "-shm"})
				require.NoError(t, err)
				assert.Empty(t, plan.Files)
				assert.Empty(t, plan.FallbackProviders, "removed SHM files are also non-data")

				plan, err = engine.PlanChangedPathsContext(t.Context(),
					[]string{filepath.Join(conversations, "unknown.bin")})
				require.NoError(t, err)
				assert.Equal(t, []parser.AgentType{provider.agent}, plan.FallbackProviders,
					"unknown nested inputs must retain their conservative fallback")
			})
		}
	}
}

func TestPlanChangedPathsAntigravityTitleStoreIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ideRoot := filepath.Join(root, "antigravity")
	require.NoError(t, os.MkdirAll(ideRoot, 0o700))
	engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini:      {root},
			parser.AgentAntigravity: {ideRoot},
		},
		Machine: "remote",
	})
	t.Cleanup(engine.Close)

	path := filepath.Join(ideRoot, parser.AntigravitySummariesDBName+"-shm")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
	require.NoError(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders,
		"reading titles rewrites their WAL index without changing any session")
}

func TestPlanChangedPathsAntigravityCLITitleStore(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	directRoot := filepath.Join(base, "antigravity-cli")
	container := filepath.Join(base, ".t3", "userdata", "providers", "antigravity")
	instanceRoot := filepath.Join(container, "hash1", "antigravity-acp")
	require.NoError(t, os.MkdirAll(filepath.Join(directRoot, "conversations"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(instanceRoot, "conversations"), 0o700))

	engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {directRoot, container},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	for _, root := range []string{directRoot, instanceRoot} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			path := filepath.Join(root, parser.AntigravitySummariesDBName+suffix)
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
			require.NoError(t, err)
			assert.Empty(t, plan.Files, "path %s", path)
			assert.Empty(t, plan.FallbackProviders, "path %s must not trigger fallback scan", path)
		}
	}
}

func TestPlanChangedPathsAntigravityCLISummaryWorkspaceChangeSelectsOnlyAffected(t *testing.T) {
	t.Parallel()
	const (
		idChanged   = "11111111-2222-3333-4444-555555555551"
		idUnchanged = "11111111-2222-3333-4444-555555555552"
		idParent    = "cccccccc-dddd-eeee-ffff-000000000000"
	)
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	instanceRoot := filepath.Join(container, "hash1", "antigravity-acp")
	convDir := filepath.Join(instanceRoot, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o700))

	writeSession := func(id, prompt string) string {
		t.Helper()
		dbPath := filepath.Join(convDir, id+".db")
		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(),
			"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)")
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		testjsonl.WriteAntigravityBrainTranscript(t, instanceRoot, id,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"`+prompt+`"}`+"\n")
		return dbPath
	}
	changedDB := writeSession(idChanged, "first session")
	writeSession(idUnchanged, "second session")

	store := testjsonl.WriteAntigravitySummaries(t, instanceRoot, map[string]testjsonl.AntigravitySummary{
		idChanged:   {Title: "Alpha", WorkspaceURIs: `["file:///tmp/ws-old"]`},
		idUnchanged: {Title: "Beta", WorkspaceURIs: `["file:///tmp/ws-keep"]`},
	})

	archive := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {container}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	// Title-only edit selects zero transcripts.
	testjsonl.WriteAntigravitySummaries(t, instanceRoot, map[string]testjsonl.AntigravitySummary{
		idChanged:   {Title: "Alpha renamed", WorkspaceURIs: `["file:///tmp/ws-old"]`},
		idUnchanged: {Title: "Beta", WorkspaceURIs: `["file:///tmp/ws-keep"]`},
	})
	titlePlan, err := engine.PlanChangedPathsContext(t.Context(), []string{store})
	require.NoError(t, err)
	assert.Empty(t, titlePlan.Files)
	assert.Empty(t, titlePlan.FallbackProviders)

	unchangedBefore, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+idUnchanged)
	require.NoError(t, err)
	require.NotNil(t, unchangedBefore)

	// Workspace and parent change selects only the affected conversation,
	// while a title-only rename on the sibling reconciles without reparsing.
	testjsonl.WriteAntigravitySummaries(t, instanceRoot, map[string]testjsonl.AntigravitySummary{
		idChanged:   {Title: "Alpha renamed", WorkspaceURIs: `["file:///tmp/ws-new"]`, ParentID: idParent},
		idUnchanged: {Title: "Beta renamed", WorkspaceURIs: `["file:///tmp/ws-keep"]`},
	})
	metaPlan, err := engine.PlanChangedPathsContext(t.Context(), []string{store})
	require.NoError(t, err)
	assert.Empty(t, metaPlan.FallbackProviders)
	require.Len(t, metaPlan.Files, 1)
	assert.Equal(t, changedDB, metaPlan.Files[0].Path)

	res, err := engine.SyncChangedPathPlanContext(t.Context(), metaPlan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Stats.Synced)
	assert.Equal(t, 1, res.Stats.TitlesUpdated)
	updated, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+idChanged)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, "/tmp/ws-new", updated.Cwd)
	assert.Equal(t, "ws_new", updated.Project)
	assert.Equal(t, new("antigravity-cli:"+idParent), updated.ParentSessionID)
	assert.Equal(t, "subagent", updated.RelationshipType)
	assert.Equal(t, new("Alpha renamed"), updated.SessionName)

	unchangedAfter, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+idUnchanged)
	require.NoError(t, err)
	require.NotNil(t, unchangedAfter)
	assert.Equal(t, new("Beta renamed"), unchangedAfter.SessionName)
	assert.Equal(t, unchangedBefore.FileHash, unchangedAfter.FileHash)
}

func TestPlanChangedPathsAntigravitySummaryReadFailureRetainsPendingWorkWhenTitlesSucceed(t *testing.T) {
	t.Parallel()
	const (
		convID   = "11111111-2222-3333-4444-555555555551"
		parentID = "cccccccc-dddd-eeee-ffff-000000000000"
	)
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	instanceRoot := filepath.Join(container, "hash1", "antigravity-acp")
	convDir := filepath.Join(instanceRoot, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o700))

	dbPath := filepath.Join(convDir, convID+".db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	testjsonl.WriteAntigravityBrainTranscript(t, instanceRoot, convID,
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"first session"}`+"\n")
	store := testjsonl.WriteAntigravitySummaries(t, instanceRoot, map[string]testjsonl.AntigravitySummary{
		convID: {Title: "Alpha", WorkspaceURIs: `["file:///tmp/ws-old"]`},
	})

	archive := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {container}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate an unreadable store during planning, then restore a readable
	// updated store before execution so title reconciliation succeeds.
	require.NoError(t, os.WriteFile(store, []byte("not a database"), 0o600))
	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{store})
	require.NoError(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)

	require.NoError(t, os.Remove(store))
	testjsonl.WriteAntigravitySummaries(t, instanceRoot, map[string]testjsonl.AntigravitySummary{
		convID: {
			Title:         "Alpha renamed",
			WorkspaceURIs: `["file:///tmp/ws-new"]`,
			ParentID:      parentID,
		},
	})

	res, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Stats.TitlesUpdated)
	assert.Equal(t, 1, res.Stats.Failed)
	assert.False(t, res.Stats.ProcessingComplete(), "metadata-read failure must prevent retiring pending remote work")
	assert.Empty(t, engine.SnapshotAntigravityTitleStates(), "title state must not persist after metadata-read failure")

	// Next pass re-plans against the readable store and refreshes metadata.
	retryPlan, err := engine.PlanChangedPathsContext(t.Context(), []string{store})
	require.NoError(t, err)
	require.Len(t, retryPlan.Files, 1)
	assert.Equal(t, dbPath, retryPlan.Files[0].Path)

	retryRes, err := engine.SyncChangedPathPlanContext(t.Context(), retryPlan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, retryRes.Stats.Synced)
	assert.True(t, retryRes.Stats.ProcessingComplete())
	assert.Contains(t, engine.SnapshotAntigravityTitleStates(), store)

	updated, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+convID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, "/tmp/ws-new", updated.Cwd)
	assert.Equal(t, "ws_new", updated.Project)
	assert.Equal(t, new("antigravity-cli:"+parentID), updated.ParentSessionID)
	assert.Equal(t, "subagent", updated.RelationshipType)
	assert.Equal(t, new("Alpha renamed"), updated.SessionName)
}

// Codex's own databases and lock files in its home directory change
// constantly. Before Codex classified them, each event fell back to a scan
// of every Codex transcript.
func TestPlanChangedPathsCodexHomeFilesNeedNoSync(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	paths := []string{filepath.Join(home, "logs_2.sqlite"), filepath.Join(home, "session_index.jsonl.lock")}
	for _, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	}
	engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {sessions}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	plan, err := engine.PlanChangedPathsContext(t.Context(), paths)

	require.NoError(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)
}
