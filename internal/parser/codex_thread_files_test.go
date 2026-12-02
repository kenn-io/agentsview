package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexExcludedParentCacheTracksArrivalAndChildChanges(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+revertOther+".jsonl")
	parent := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+revertThread+".jsonl")
	fork := testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", tsEarly)
	require.NoError(t, os.WriteFile(child, []byte(fork+"\n"), 0o600))
	cache := &codexThreadFileCache{}
	t.Cleanup(func() { cache.invalidate([]string{root}) })
	sources := newCodexSourceSet(AgentCodex, []string{root})
	sources.threadFiles = cache
	check := sources.excludedParent(child)
	matches := func(path string) bool { return path == parent }
	excluded, err := check(t.Context(), matches)
	require.NoError(t, err)
	assert.False(t, excluded)
	assert.Len(t, cache.parents, 1)
	require.NoError(t, os.WriteFile(parent, []byte("{}\n"), 0o600))
	excluded, err = check(t.Context(), matches)
	require.NoError(t, err)
	assert.True(t, excluded)
	require.NoError(t, os.WriteFile(child, []byte(testjsonl.CodexSessionMetaJSON(revertOther, "/work/project", "user", tsEarly)+"\n"), 0o600))
	excluded, err = check(t.Context(), matches)
	require.NoError(t, err)
	assert.False(t, excluded)
	t.Run("CodexReplayParentCacheAvoidsUnchangedReads", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "child.jsonl")
		writeSourceFile(t, path, "{}\n")
		cache := &codexThreadFileCache{}
		reads := 0
		read := func(ctx context.Context, path string) (string, bool, error) {
			reads++
			return codexReplayParentIDRead(ctx, path)
		}
		cache.replayParent(t.Context(), path, read)
		cache.replayParent(t.Context(), path, read)
		assert.Equal(t, 1, reads)
		writeSourceFile(t, path, "{}\n{}\n")
		cache.replayParent(t.Context(), path, read)
		assert.Equal(t, 2, reads)
	})
	t.Run("CodexForkExcludedParent", func(t *testing.T) {
		root := t.TempDir()
		parentID := "019fc451-42d5-7dc1-9186-e6e41a43461d"
		childID := "019ff37b-7bda-76c0-9120-81a7ffc8cf19"
		parent := filepath.Join(root, "rollout-2024-01-01T09-00-00-"+parentID+".jsonl")
		child := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+childID+".jsonl")
		writeSourceFile(t, parent, testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", tsEarly)+"\n")
		writeSourceFile(t, child, testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/tmp", "user", tsEarly)+"\n")
		provider := newCodexTestProvider(t, root)
		source, ok := provider.sources.sourceRef(root, child, true)
		require.True(t, ok)
		require.NotNil(t, source.ContentExcluded)
		excluded, err := source.ContentExcluded(t.Context(), func(path string) bool { return path == parent })
		require.NoError(t, err)
		assert.True(t, excluded)
	})
}

// A new provider for each parse matches the sync engine's factory lifetime.
func codexForkInventoryFixture(tb testing.TB, files int) (ProviderFactory, ProviderConfig, SourceRef) {
	tb.Helper()
	root := tb.TempDir()
	for i := range files {
		name := fmt.Sprintf("rollout-2026-09-01T10-00-00-00000000-0000-4000-8000-%012d.jsonl", i)
		require.NoError(tb, os.WriteFile(filepath.Join(root, name), nil, 0o600))
	}
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
	)
	require.NoError(tb, os.WriteFile(filepath.Join(root, "rollout-2026-09-01T10-00-00-"+revertThread+".jsonl"), []byte(parent), 0o600))
	fork := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
		testjsonl.CodexMsgJSON("assistant", "copied answer", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", tsEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "new answer", tsEarlyS1),
	)
	path := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+revertOther+".jsonl")
	require.NoError(tb, os.WriteFile(path, []byte(fork), 0o600))
	registered, ok := ProviderFactoryByType(AgentCodex)
	require.True(tb, ok)
	factory := newCodexProviderFactory(registered.Definition())
	cfg := ProviderConfig{Roots: []string{root}}
	tb.Cleanup(func() { factory.(*codexProviderFactory).threadFiles.invalidate(cfg.Roots) })
	source, found, err := factory.NewProvider(cfg).FindSource(tb.Context(), FindSourceRequest{RawSessionID: revertOther})
	require.NoError(tb, err)
	require.True(tb, found)
	return factory, cfg, source
}

func TestCodexForkInventoryDoesNotAllocatePerUnchangedFile(t *testing.T) {
	var allocations []float64
	for _, files := range []int{10, 1000} {
		factory, cfg, source := codexForkInventoryFixture(t, files)
		allocations = append(allocations, testing.AllocsPerRun(5, func() {
			out, err := factory.NewProvider(cfg).Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			msgs := out.Results[0].Result.Messages
			require.Len(t, msgs, 1)
			require.Equal(t, "new answer", msgs[0].Content)
		}))
	}
	assert.Less(t, allocations[1], 2*allocations[0], "unchanged filenames must not be enumerated per fork")
}

func TestCodexForkInventoryFreshBatchDoesNotAllocatePerUnchangedFile(t *testing.T) {
	var allocations []float64
	for _, files := range []int{10, 1000} {
		factory, cfg, source := codexForkInventoryFixture(t, files)
		allocations = append(allocations, testing.AllocsPerRun(5, func() {
			ctx := WithCodexParentInventoryBatch(t.Context())
			out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			require.Len(t, out.Results[0].Result.Messages, 1)
			require.Equal(t, "new answer", out.Results[0].Result.Messages[0].Content)
			affected, err := ValidateCodexParentInventoryBatch(ctx)
			require.NoError(t, err)
			require.Empty(t, affected)
		}))
	}
	t.Logf("fresh batch allocations: %v", allocations)
	assert.Less(t, allocations[1], 2*allocations[0], "fresh batches must reuse unchanged filenames")
}

func TestCodexForkInventoryCompletionChecksOnlyUsedParents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread string
		retry  bool
	}{
		{name: "parent page", thread: revertThread, retry: true},
		{name: "unrelated page", thread: "55555555-5555-4555-8555-555555555555"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory, cfg, source := codexForkInventoryFixture(t, 0)
			ctx := WithCodexParentInventoryBatch(t.Context())
			provider := factory.NewProvider(cfg)
			out, err := provider.Parse(ctx, ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			page := filepath.Join(cfg.Roots[0], "rollout-2026-09-01T12-00-00-"+tc.thread+"_"+revertRollout+".jsonl")
			require.NoError(t, os.WriteFile(page, []byte(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", tsEarly)), 0o600))
			affected, err := ValidateCodexParentInventoryBatch(ctx)
			require.NoError(t, err)
			if tc.retry {
				assert.Equal(t, []CodexParentInventorySource{{Agent: AgentCodex, Path: source.Opaque.(codexSource).Path}}, affected)
			} else {
				assert.Empty(t, affected)
			}
		})
	}
}

func TestCodexMaterializedForkDoesNotTrackTemporaryRoot(t *testing.T) {
	factory, cfg, source := codexForkInventoryFixture(t, 0)
	source.Opaque = MaterializedFileSource{Path: source.Opaque.(codexSource).Path}
	ctx := WithCodexParentInventoryBatch(t.Context())
	out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Equal(t, DataVersionCurrent, out.Results[0].DataVersion)
	require.Len(t, out.Results[0].Result.Messages, 1)
	require.NoError(t, os.RemoveAll(cfg.Roots[0]))
	affected, err := ValidateCodexParentInventoryBatch(ctx)
	require.NoError(t, err)
	assert.Empty(t, affected, "materialization cleanup must not create retry work")
}

func TestCodexForkInventoryChangedDayDoesNotScanOtherDays(t *testing.T) {
	var allocations []float64
	for _, files := range []int{10, 1000} {
		factory, cfg, source := codexForkInventoryFixture(t, 0)
		oldDay := filepath.Join(cfg.Roots[0], "2026", "09", "01")
		changedDay := filepath.Join(cfg.Roots[0], "2026", "09", "02")
		require.NoError(t, os.MkdirAll(oldDay, 0o700))
		require.NoError(t, os.MkdirAll(changedDay, 0o700))
		for i := range files {
			name := fmt.Sprintf("rollout-2026-09-01T10-00-00-00000000-0000-4000-8000-%012d.jsonl", i)
			require.NoError(t, os.WriteFile(filepath.Join(oldDay, name), nil, 0o600))
		}
		fork := testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", tsEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", tsEarly),
			testjsonl.CodexMsgJSON("assistant", "copied page", tsEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", tsEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "new answer", tsEarlyS1),
		)
		require.NoError(t, os.WriteFile(source.Opaque.(codexSource).Path, []byte(fork), 0o600))
		parse := func(want int) {
			out, err := factory.NewProvider(cfg).Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			messages := out.Results[0].Result.Messages
			require.Len(t, messages, want)
			require.Equal(t, "new answer", messages[len(messages)-1].Content)
		}
		parse(2)
		pagePath := filepath.Join(changedDay, "rollout-2026-09-02T10-00-00-"+revertThread+"_"+revertRollout+".jsonl")
		page := []byte("{\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"page-turn\"}}\n")
		allocations = append(allocations, testing.AllocsPerRun(5, func() {
			require.NoError(t, os.WriteFile(pagePath, page, 0o600))
			parse(1)
			require.NoError(t, os.Remove(pagePath))
			parse(2)
		}))
	}
	assert.Less(t, allocations[1], 2*allocations[0], "a changed day must not enumerate unrelated days' rollouts")
}

func TestCodexForkInventoryConcurrentProviders(t *testing.T) {
	t.Parallel()
	factory, cfg, source := codexParentTurnsFixture(t, 80, 2)
	ctx := WithCodexParentInventoryBatch(t.Context())
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			require.Len(t, out.Results[0].Result.Messages, 1)
			assert.Equal(t, "new answer", out.Results[0].Result.Messages[0].Content)
		})
	}
}

func TestCodexForkInventoryFindsNewAndMovedPages(t *testing.T) {
	for _, tt := range []struct {
		dir             string
		preserveModTime bool
	}{
		{".", false},
		{"2026/09/01", false},
		{"2026/09/02", false},
		{"2027/01/01", false},
		{".", true},
		{"2026/09/01", true},
		{"2026/09/02", true},
		{"2027/01/01", true},
	} {
		name := tt.dir
		if tt.preserveModTime {
			name += "/unchanged_mtime"
		}
		t.Run(name, func(t *testing.T) {
			factory, cfg, source := codexForkInventoryFixture(t, 0)
			root := cfg.Roots[0]
			archive := t.TempDir()
			// A watcher may keep a Windows directory open while its entries
			// change. Read freshness from the directory itself, not its cached
			// pathname attributes.
			archiveHandle, err := os.Open(archive)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, archiveHandle.Close()) })
			cfg.Roots = append(cfg.Roots, archive)
			t.Cleanup(func() { factory.(*codexProviderFactory).threadFiles.invalidate(cfg.Roots) })
			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				cache := &factory.(*codexProviderFactory).threadFiles
				cache.mu.Lock()
				defer cache.mu.Unlock()
				for i, root := range cfg.Roots {
					walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
						if err != nil {
							return err
						}
						rel, err := filepath.Rel(root, path)
						if err != nil {
							return err
						}
						if !entry.IsDir() {
							t.Logf("root %d discovered file %s", i, rel)
							return nil
						}
						info, changeTime, err := statCodexThreadDirectory(path)
						if err != nil {
							return err
						}
						t.Logf("root %d directory %s current mtime=%d changeTime=%d", i, rel, info.ModTime().UnixNano(), changeTime)
						if elem := cache.roots[filepath.Clean(root)]; elem != nil {
							cached := elem.Value.(*codexThreadDirectory)
							for part := range strings.SplitSeq(rel, string(os.PathSeparator)) {
								if part != "." && cached != nil {
									cached = cached.children[part]
								}
							}
							if cached != nil && cached.info != nil {
								var names []string
								for _, path := range cached.threads[revertThread] {
									names = append(names, filepath.Base(path))
								}
								t.Logf("root %d directory %s cached mtime=%d changeTime=%d files=%v", i, rel, cached.info.ModTime().UnixNano(), cached.changeTime, names)
							}
						}
						return nil
					})
					if walkErr != nil {
						t.Logf("root %d diagnostic walk failed", i)
					}
				}
			})
			require.NoError(t, os.MkdirAll(filepath.Join(root, "2026", "09", "01"), 0o700))
			fork := testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", tsEarly),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
				testjsonl.CodexMsgJSON("assistant", "copied head", tsEarly),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", tsEarly),
				testjsonl.CodexMsgJSON("assistant", "copied page", tsEarly),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", tsEarlyS1),
				testjsonl.CodexMsgJSON("assistant", "new answer", tsEarlyS1),
			)
			require.NoError(t, os.WriteFile(source.Opaque.(codexSource).Path, []byte(fork), 0o600))
			parse := func() ParseResultOutcome {
				t.Helper()
				ctx := WithCodexParentInventoryBatch(t.Context())
				out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
				require.NoError(t, err)
				require.Len(t, out.Results, 1)
				return out.Results[0]
			}
			require.Len(t, parse().Result.Messages, 2, "warm the inventory before the page exists")
			initialDirs := make(map[string]os.FileInfo)
			if tt.preserveModTime {
				require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if entry.IsDir() {
						info, _, err := statCodexThreadDirectory(path)
						if err != nil {
							return err
						}
						initialDirs[path] = info
					}
					return nil
				}))
			}
			pageDir := filepath.Join(root, filepath.FromSlash(tt.dir))
			require.NoError(t, os.MkdirAll(pageDir, 0o700))
			pagePath := filepath.Join(pageDir, "rollout-2026-09-01T12-00-00-"+revertThread+"_"+revertRollout+".jsonl")
			page := testjsonl.JoinJSONL(
				revertPageMeta(revertThread, revertThread, nil),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", tsEarly),
			)
			require.NoError(t, os.WriteFile(pagePath, []byte(page), 0o600))
			for path, info := range initialDirs {
				require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
			}
			got := parse()
			require.Len(t, got.Result.Messages, 1)
			assert.Equal(t, "new answer", got.Result.Messages[0].Content)
			// Content changes do not change the directory inventory. The
			// per-file turn cache must still re-read the changed rollout.
			require.NoError(t, os.WriteFile(pagePath, []byte(testjsonl.JoinJSONL(
				revertPageMeta(revertThread, revertThread, nil),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "replacement-turn", tsEarly),
			)), 0o600))
			require.Len(t, parse().Result.Messages, 2)
			require.NoError(t, os.WriteFile(pagePath, []byte(page), 0o600))
			require.Len(t, parse().Result.Messages, 1)

			// A move need not advance the directory timestamp. Preserve it
			// to prove that change times refresh both inventories.
			dirTimes := make(map[string]os.FileInfo)
			for _, path := range []string{root, pageDir, archive} {
				info, _, err := statCodexThreadDirectory(path)
				require.NoError(t, err)
				dirTimes[path] = info
			}
			require.NoError(t, os.Rename(pagePath, filepath.Join(archive, filepath.Base(pagePath))))
			headName := "rollout-2026-09-01T10-00-00-" + revertThread + ".jsonl"
			require.NoError(t, os.Rename(filepath.Join(root, headName), filepath.Join(archive, headName)))
			for path, info := range dirTimes {
				require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
			}
			got = parse()
			require.Len(t, got.Result.Messages, 1)
			assert.Equal(t, "new answer", got.Result.Messages[0].Content)
			assert.Equal(t, DataVersionCurrent, got.DataVersion)
			require.NoError(t, os.Remove(filepath.Join(archive, headName)))
			assert.Equal(t, DataVersionNeedsRetry, parse().DataVersion, "a cached head cannot resolve a missing original")
			archiveInfo, _, err := statCodexThreadDirectory(archive)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(archive, headName), []byte(testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
			)), 0o600))
			require.NoError(t, os.Chtimes(archive, archiveInfo.ModTime(), archiveInfo.ModTime()))
			got = parse()
			require.Len(t, got.Result.Messages, 1)
			assert.Equal(t, "new answer", got.Result.Messages[0].Content)
			assert.Equal(t, DataVersionCurrent, got.DataVersion)
		})
	}
}

func TestCodexForkInventoryBatchRechecksParentFiles(t *testing.T) {
	factory, cfg, source := codexForkInventoryFixture(t, 0)
	ctx := WithCodexParentInventoryBatch(t.Context())
	parse := func() ParseResultOutcome {
		t.Helper()
		out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		return out.Results[0]
	}
	first := parse()
	require.Equal(t, DataVersionCurrent, first.DataVersion)
	require.Len(t, first.Result.Messages, 1)
	require.Equal(t, "new answer", first.Result.Messages[0].Content)
	head := filepath.Join(cfg.Roots[0], "rollout-2026-09-01T10-00-00-"+revertThread+".jsonl")
	original, err := os.ReadFile(head)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(head, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "replacement-turn", tsEarly),
	)), 0o600))
	changed := parse()
	require.Equal(t, DataVersionCurrent, changed.DataVersion)
	require.Len(t, changed.Result.Messages, 2)
	assert.Equal(t, "copied answer", changed.Result.Messages[0].Content)
	assert.Equal(t, "new answer", changed.Result.Messages[1].Content)
	require.NoError(t, os.Remove(head))
	missing := parse()
	assert.Equal(t, DataVersionNeedsRetry, missing.DataVersion)
	require.Len(t, missing.Result.Messages, 2)
	require.NoError(t, os.WriteFile(head, original, 0o600))
	restored := parse()
	assert.Equal(t, DataVersionCurrent, restored.DataVersion)
	require.Len(t, restored.Result.Messages, 1)
	assert.Equal(t, "new answer", restored.Result.Messages[0].Content)
}

func BenchmarkCodexForkParentInventory(b *testing.B) {
	for _, files := range []int{10, 1000} {
		b.Run(strconv.Itoa(files), func(b *testing.B) {
			factory, cfg, source := codexForkInventoryFixture(b, files)
			out, err := factory.NewProvider(cfg).Parse(b.Context(), ParseRequest{Source: source})
			require.NoError(b, err)
			require.Len(b, out.Results, 1)
			require.Len(b, out.Results[0].Result.Messages, 1)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := factory.NewProvider(cfg).Parse(b.Context(), ParseRequest{Source: source})
				require.NoError(b, err)
				require.Len(b, out.Results, 1)
				require.Len(b, out.Results[0].Result.Messages, 1)
			}
		})
	}
}

func codexForkDatedDirectoryFixture(tb testing.TB, days int) (ProviderFactory, ProviderConfig, SourceRef) {
	tb.Helper()
	factory, cfg, source := codexForkInventoryFixture(tb, 0)
	start := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i := range days {
		day := start.AddDate(0, 0, i).Format("2006/01/02")
		require.NoError(tb, os.MkdirAll(filepath.Join(cfg.Roots[0], day), 0o700))
	}
	return factory, cfg, source
}

func TestCodexForkInventoryBatchDoesNotAllocatePerUnchangedDirectory(t *testing.T) {
	var allocations []float64
	for _, days := range []int{10, 1000} {
		factory, cfg, source := codexForkDatedDirectoryFixture(t, days)
		ctx := WithCodexParentInventoryBatch(t.Context())
		allocations = append(allocations, testing.AllocsPerRun(5, func() {
			out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			result := out.Results[0]
			require.Equal(t, DataVersionCurrent, result.DataVersion)
			require.Len(t, result.Result.Messages, 1)
			require.Equal(t, "new answer", result.Result.Messages[0].Content)
		}))
	}
	assert.Less(t, allocations[1], 2*allocations[0], "warm forks must not stat unrelated dated directories")
}

func TestCodexHasParentRollout(t *testing.T) {
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const rollout = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	liveRoot := t.TempDir()
	archivedRoot := t.TempDir()
	childPath := filepath.Join(liveRoot, "2026", "07", "08", "rollout-2026-07-08T10-00-00-"+child+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(childPath), 0o700))
	require.NoError(t, os.WriteFile(childPath, []byte("{}\n"), 0o600))

	registered, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	factory := newCodexProviderFactory(registered.Definition())
	cfg := ProviderConfig{Roots: []string{liveRoot, archivedRoot}}
	t.Cleanup(func() { factory.(*codexProviderFactory).threadFiles.invalidate(cfg.Roots) })
	provider := factory.NewProvider(cfg)
	checker, ok := provider.(CodexParentRolloutChecker)
	require.True(t, ok)

	has, err := checker.HasCodexParentRollout(t.Context(), childPath, parent)
	require.NoError(t, err)
	assert.False(t, has, "missing parent must report false")

	// A revert page alone cannot identify turns copied from the original rollout.
	pagePath := filepath.Join(archivedRoot, "rollout-2026-07-08T09-00-00-"+parent+"_"+rollout+".jsonl")
	require.NoError(t, os.WriteFile(pagePath, []byte("{}\n"), 0o600))
	has, err = checker.HasCodexParentRollout(t.Context(), childPath, parent)
	require.NoError(t, err)
	assert.False(t, has, "revert page alone must not count as the original parent rollout")

	// A compressed original rollout in archived_sessions resolves the parent.
	compressedParent := filepath.Join(archivedRoot, "rollout-2026-07-08T08-00-00-"+parent+".jsonl.zst")
	require.NoError(t, os.WriteFile(compressedParent, []byte("zst"), 0o600))
	has, err = checker.HasCodexParentRollout(t.Context(), childPath, parent)
	require.NoError(t, err)
	assert.True(t, has, "compressed original rollout must resolve parent presence")

	// A child path must never resolve itself as its own parent.
	has, err = checker.HasCodexParentRollout(t.Context(), childPath, child)
	require.NoError(t, err)
	assert.False(t, has, "child rollout must not satisfy its own parent lookup")
}

func TestCodexHasParentRolloutInLabeledHome(t *testing.T) {
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	root := t.TempDir()
	sessions := filepath.Join(root, "experiment", "case", ".codex-run-v1-abc", "sessions")
	day := filepath.Join(sessions, "2026", "07", "08")
	require.NoError(t, os.MkdirAll(day, 0o700))
	childPath := filepath.Join(day, "rollout-2026-07-08T10-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(childPath, []byte(testjsonl.CodexSessionMetaJSON(child, "/work/project", "codex_exec", tsEarly)+"\n"), 0o600))
	parentPath := filepath.Join(day, "rollout-2026-07-08T08-00-00-"+parent+".jsonl")
	require.NoError(t, os.WriteFile(parentPath, []byte(testjsonl.CodexSessionMetaJSON(parent, "/work/project", "codex_exec", tsEarly)+"\n"), 0o600))

	registered, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	factory := newCodexProviderFactory(registered.Definition())
	cfg := ProviderConfig{Roots: []string{root}}
	t.Cleanup(func() { factory.(*codexProviderFactory).threadFiles.invalidate([]string{root, sessions}) })
	checker := factory.NewProvider(cfg).(CodexParentRolloutChecker)

	has, err := checker.HasCodexParentRollout(t.Context(), childPath, parent)
	require.NoError(t, err)
	assert.True(t, has, "parent in the labeled home must resolve the fork")
}

func TestCodexLabeledForkResolvesAndCapturesParent(t *testing.T) {
	root := t.TempDir()
	sessions := filepath.Join(root, "label", ".codex-run-v1-a", "sessions", "2026", "09", "01")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	parent := filepath.Join(sessions, "rollout-2026-09-01T10-00-00-"+revertThread+".jsonl")
	child := filepath.Join(sessions, "rollout-2026-09-01T11-00-00-"+revertOther+".jsonl")
	require.NoError(t, os.WriteFile(parent, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
	)), 0o600))
	require.NoError(t, os.WriteFile(child, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", tsEarly),
		testjsonl.CodexMsgJSON("assistant", "copied answer", tsEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", tsEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "new answer", tsEarlyS1),
	)), 0o600))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, ok := provider.(interface {
		SourceRefForPath(string) (SourceRef, bool)
	}).SourceRefForPath(child)
	require.True(t, ok)
	out, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Len(t, out.Results[0].Result.Messages, 1)
	assert.Equal(t, "new answer", out.Results[0].Result.Messages[0].Content)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
	require.NoError(t, err)
	require.True(t, supported)
	var paths []string
	for _, entry := range plan.Entries {
		paths = append(paths, entry.LocalPath)
	}
	assert.Contains(t, paths, parent)
}

func BenchmarkCodexForkParentDatedDirectories(b *testing.B) {
	for _, days := range []int{10, 1000} {
		b.Run(strconv.Itoa(days), func(b *testing.B) {
			factory, cfg, source := codexForkDatedDirectoryFixture(b, days)
			ctx := WithCodexParentInventoryBatch(b.Context())
			parse := func() {
				out, err := factory.NewProvider(cfg).Parse(ctx, ParseRequest{Source: source})
				require.NoError(b, err)
				require.Len(b, out.Results, 1)
				require.Len(b, out.Results[0].Result.Messages, 1)
				require.Equal(b, "new answer", out.Results[0].Result.Messages[0].Content)
			}
			parse()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				parse()
			}
		})
	}
}
