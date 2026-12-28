package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func newVerifiedSourceArchive(
	t *testing.T,
	count int,
) (*Engine, *syncfixture.VerifiedSourceCountingProvider, []parser.DiscoveredFile) {
	t.Helper()

	return newVerifiedSourceArchiveWithRewriter(t, count, nil)
}

func newVerifiedSourceArchiveWithRewriter(
	t *testing.T,
	count int,
	pathRewriter func(string) string,
) (*Engine, *syncfixture.VerifiedSourceCountingProvider, []parser.DiscoveredFile) {
	t.Helper()

	root := t.TempDir()
	database := openTestDB(t)
	provider := &syncfixture.VerifiedSourceCountingProvider{
		Def: parser.AgentDef{
			Type: parser.AgentCodex, DisplayName: "Codex",
			IDPrefix: "codex:", FileBased: true,
		},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			VerifiedLocalStat:    parser.CapabilitySupported,
		}},
		Root:    root,
		Sources: make(map[string]parser.SourceRef, count),
	}
	factory := syncfixture.VerifiedSourceCountingFactory{Provider: provider}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:           "host",
		PathRewriter:      pathRewriter,
		ProviderFactories: []parser.ProviderFactory{factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
		},
	})

	files := make([]parser.DiscoveredFile, 0, count)
	for i := range count {
		uuid := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
		path := filepath.Join(
			root,
			"rollout-2026-07-11T00-00-00-"+uuid+".jsonl",
		)
		require.NoError(t, os.WriteFile(path, []byte("session\n"), 0o600))
		fingerprint, err := syncfixture.VerifiedSourceFingerprint(path)
		require.NoError(t, err)
		filePath := path
		if pathRewriter != nil {
			filePath = pathRewriter(path)
		}
		fileSize := fingerprint.Size
		fileMtime := fingerprint.MTimeNS
		fileHash := fingerprint.Hash
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: "codex:" + uuid, Project: "project", Machine: "host",
			Agent: string(parser.AgentCodex), FilePath: &filePath,
			FileSize: &fileSize, FileMtime: &fileMtime, FileHash: &fileHash,
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			"codex:"+uuid, db.CurrentDataVersion(),
		))
		seedVerifiedSourceCheckpoint(
			t, database, engine, parser.AgentCodex,
			path, "codex:"+uuid,
			fileSize, fileMtime, fileHash,
		)

		source := parser.SourceRef{
			Provider: parser.AgentCodex, Key: path,
			DisplayPath: path, FingerprintKey: path,
			ProjectHint: "project",
		}
		provider.Sources[filepath.Clean(path)] = source
		sourceCopy := source
		files = append(files, parser.DiscoveredFile{
			Path: path, Agent: parser.AgentCodex,
			ProviderSource: &sourceCopy, ProviderProcess: true,
		})
	}
	return engine, provider, files
}

// seedVerifiedSourceCheckpoint writes a metadata-only checkpoint for a
// gate-test fixture, so the checkpoint gate's decisions apply exactly as
// they do to a session that already went through the upgrade bootstrap.
func seedVerifiedSourceCheckpoint(
	t *testing.T,
	database *archivedb.DB,
	engine *Engine,
	agent parser.AgentType,
	path, sessionID string,
	size, mtime int64,
	fileHash string,
) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	inode, device := filestat.Identity(path, info)
	changeTime, _ := filestat.ChangeTime(path, info)
	require.NoError(t, database.UpsertParserCheckpoint(t.Context(), db.ParserCheckpoint{
		SessionID:        sessionID,
		Agent:            string(agent),
		FilePath:         engine.writer.EffectiveSourcePath(path),
		FileInode:        uint64(inode),
		FileDevice:       uint64(device),
		FileMTime:        mtime,
		FileChangeTime:   changeTime,
		Offset:           size,
		TailAnchorDigest: "seed",
		Hash:             fileHash,
		NextOrdinal:      0,
		Version:          sessionwrite.CodexCheckpointVersion,
	}, db.ParserCheckpointBlobs{
		Cursor:    []byte("seed"),
		HashState: []byte("seed"),
	}))
}

func runVerifiedSourcePass(
	t *testing.T,
	engine *Engine,
	files []parser.DiscoveredFile,
) {
	t.Helper()
	pass := engine.files.BeginVerifiedSourcePass()
	for _, file := range files {
		res := engine.files.Process(t.Context(), file)
		require.NoError(t, res.Err)
		assert.True(t, res.Skip)
	}
	engine.files.FinishVerifiedSourcePass(pass, true)
}

func TestVerifiedSourceGateWarmFingerprintWorkIsCardinalityIndependent(
	t *testing.T,
) {
	t.Parallel()
	for _, count := range []int{3, 40} {
		t.Run(fmt.Sprintf("sources=%d", count), func(t *testing.T) {
			t.Parallel()
			engine, provider, files := newVerifiedSourceArchive(t, count)

			// Checkpointed Codex sources skip through the checkpoint gate
			// on every pass: no content fingerprints, ever, at any
			// source count.
			runVerifiedSourcePass(t, engine, files)
			assert.Zero(t, provider.FingerprintCalls,
				"checkpointed sources must skip without fingerprinting")

			runVerifiedSourcePass(t, engine, files)
			assert.Zero(t, provider.FingerprintCalls,
				"the warm pass must also skip without fingerprinting")
			assert.Len(t, engine.files.VerifiedSources, count)
		})
	}
}

func TestVerifiedSourceGateWarmTrustDoesNotMaskDatabaseRepair(t *testing.T) {
	t.Parallel()
	const sessionID = "codex:00000000-0000-0000-0000-000000000001"
	tests := []struct {
		name             string
		wantFingerprints int
		mutate           func(*testing.T, *archivedb.DB)
	}{
		{
			name:             "missing row",
			wantFingerprints: 0,
			mutate: func(t *testing.T, database *archivedb.DB) {
				t.Helper()
				require.NoError(t, database.DeleteSession(t.Context(), sessionID))
			},
		},
		{
			name:             "stale data version",
			wantFingerprints: 1,
			mutate: func(t *testing.T, database *archivedb.DB) {
				t.Helper()
				require.NoError(t, database.SetSessionDataVersion(t.Context(),
					sessionID, db.CurrentDataVersion()-1,
				))
			},
		},
		{
			name:             "project requires reparse",
			wantFingerprints: 1,
			mutate: func(t *testing.T, database *archivedb.DB) {
				t.Helper()

				session, err := database.GetSessionFull(
					t.Context(), sessionID,
				)
				require.NoError(t, err)
				require.NotNil(t, session)
				session.Project = "_tmp_workspace"
				require.NoError(t, database.UpsertSession(t.Context(), *session))
			},
		},
		{
			name: "file mtimes reset",
			// The stored-mtime mismatch declines the checkpoint gate, so
			// the caller fingerprints once before the authoritative
			// parse.
			wantFingerprints: 1,
			mutate: func(t *testing.T, database *archivedb.DB) {
				t.Helper()
				require.NoError(t, database.ResetAllMtimes(t.Context()))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			engine, provider, files := newVerifiedSourceArchive(t, 1)
			runVerifiedSourcePass(t, engine, files)
			runVerifiedSourcePass(t, engine, files)
			require.Zero(t, provider.FingerprintCalls,
				"checkpointed sources skip both passes")

			tt.mutate(t, engine.writer.DB)
			res := engine.files.Process(t.Context(), files[0])

			require.ErrorContains(t, res.Err,
				"unexpected parse after seeding stored source state")
			assert.Equal(t, tt.wantFingerprints, provider.FingerprintCalls,
				"persisted state requiring repair must bypass the checkpoint trust")
		})
	}
}

func TestVerifiedSourceGateDoesNotBorrowRepairState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(
		root,
		"rollout-2026-07-11T00-00-00-00000000-0000-0000-0000-000000000001.jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte("session\n"), 0o600))
	fingerprint, err := syncfixture.VerifiedSourceFingerprint(path)
	require.NoError(t, err)

	newProvider := func(agent parser.AgentType) *syncfixture.VerifiedSourceCountingProvider {
		return &syncfixture.VerifiedSourceCountingProvider{
			Def: parser.AgentDef{
				Type: agent, DisplayName: string(agent),
				IDPrefix: string(agent) + ":", FileBased: true,
			},
			Caps: parser.Capabilities{Source: parser.SourceCapabilities{
				WatchSources:         parser.CapabilitySupported,
				ClassifyChangedPath:  parser.CapabilitySupported,
				CompositeFingerprint: parser.CapabilitySupported,
				VerifiedLocalStat:    parser.CapabilitySupported,
			}},
			Root: root,
			Sources: map[string]parser.SourceRef{
				filepath.Clean(path): {
					Provider: agent, Key: path,
					DisplayPath: path, FingerprintKey: path,
					ProjectHint: "project",
				},
			},
		}
	}
	codexProvider := newProvider(parser.AgentCodex)
	traexProvider := newProvider(parser.AgentTraeX)
	database := openTestDB(t)
	filePath := path
	fileSize := fingerprint.Size
	fileMtime := fingerprint.MTimeNS
	fileHash := fingerprint.Hash
	for _, agent := range []parser.AgentType{
		parser.AgentCodex, parser.AgentTraeX,
	} {
		id := string(agent) + ":shared"
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "project", Machine: "host",
			Agent: string(agent), FilePath: &filePath,
			FileSize: &fileSize, FileMtime: &fileMtime,
			FileHash: &fileHash,
		}))
		require.NoError(t, database.SetSessionDataVersion(t.Context(),
			id, db.CurrentDataVersion(),
		))
	}

	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root}, parser.AgentTraeX: {root},
		},
		Machine: "host",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.VerifiedSourceCountingFactory{Provider: codexProvider},
			syncfixture.VerifiedSourceCountingFactory{Provider: traexProvider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCodex: parser.ProviderMigrationProviderAuthoritative,
			parser.AgentTraeX: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	for _, agent := range []parser.AgentType{
		parser.AgentCodex, parser.AgentTraeX,
	} {
		seedVerifiedSourceCheckpoint(
			t, database, engine, agent, path, string(agent)+":shared",
			fileSize, fileMtime, fileHash,
		)
	}
	fileFor := func(agent parser.AgentType) parser.DiscoveredFile {
		source := parser.SourceRef{
			Provider: agent, Key: path,
			DisplayPath: path, FingerprintKey: path,
			ProjectHint: "project",
		}
		return parser.DiscoveredFile{
			Path: path, Agent: agent,
			ProviderSource: &source, ProviderProcess: true,
		}
	}

	runVerifiedSourcePass(t, engine, []parser.DiscoveredFile{
		fileFor(parser.AgentCodex),
	})
	runVerifiedSourcePass(t, engine, []parser.DiscoveredFile{
		fileFor(parser.AgentTraeX),
	})
	require.NoError(t, database.DeleteSession(t.Context(), "traex:shared"))

	res := engine.files.Process(t.Context(), fileFor(parser.AgentTraeX))
	require.ErrorContains(t, res.Err,
		"unexpected parse after seeding stored source state")
	assert.Zero(t, traexProvider.FingerprintCalls,
		"the checkpointed pass must not fingerprint; the missing TraeX row declines and reverifies")
}

func TestVerifiedSourceGateRechecksAfterStatAndWatcherInvalidation(t *testing.T) {
	t.Parallel()
	engine, provider, files := newVerifiedSourceArchive(t, 1)
	file := files[0]
	runVerifiedSourcePass(t, engine, files)
	runVerifiedSourcePass(t, engine, files)
	require.Zero(t, provider.FingerprintCalls,
		"checkpointed sources skip both passes")

	info, err := os.Stat(file.Path)
	require.NoError(t, err)
	baselineChangeTime, ok := filestat.ChangeTime(file.Path, info)
	require.True(t, ok, "native change time unavailable")
	changeTime := baselineChangeTime
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		if !assert.NoError(c, os.WriteFile(file.Path, []byte("changed\n"), 0o600)) {
			return
		}
		if !assert.NoError(c, os.Chtimes(file.Path, info.ModTime(), info.ModTime())) {
			return
		}
		changedInfo, statErr := os.Stat(file.Path)
		if !assert.NoError(c, statErr) {
			return
		}
		changeTime, ok = filestat.ChangeTime(file.Path, changedInfo)
		assert.True(c, ok, "native change time unavailable after rewrite")
		assert.NotEqual(c, baselineChangeTime, changeTime)
	}, 2*time.Second, time.Millisecond)
	require.NotEqual(t, baselineChangeTime, changeTime,
		"fixture must cross a native change-time tick")
	runVerifiedSourcePass(t, engine, files)
	assert.Equal(t, 1, provider.FingerprintCalls,
		"same-size rewrite with restored mtime must deep-verify")

	classified := requireClassifyPaths(t, engine, []string{file.Path})
	require.Len(t, classified, 1)
	res := engine.files.Process(t.Context(), classified[0])
	require.NoError(t, res.Err)
	assert.True(t, res.Skip)
	assert.Equal(t, 2, provider.FingerprintCalls,
		"a watcher-classified source must invalidate warm trust")

	engine.clearWatcherOverflowCaches(t.Context())
	res = engine.files.Process(t.Context(), file)
	require.NoError(t, res.Err)
	assert.True(t, res.Skip)
	assert.Equal(t, 3, provider.FingerprintCalls,
		"watcher overflow must clear every verified-source trust record")
}

func TestVerifiedSourceGateBypassesPathRewrittenSources(t *testing.T) {
	t.Parallel()
	rewriter := func(path string) string { return "remote:" + path }
	engine, provider, files := newVerifiedSourceArchiveWithRewriter(
		t, 1, rewriter,
	)

	runVerifiedSourcePass(t, engine, files)
	runVerifiedSourcePass(t, engine, files)
	assert.Equal(t, 2, provider.FingerprintCalls,
		"remote materializations must deep-verify on every pass")
	assert.Empty(t, engine.files.VerifiedSources)
}
