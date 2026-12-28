package icodemate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

func TestOpenCodeFormatWatchPathRelevance(t *testing.T) {
	tests := []struct {
		name  string
		agent parser.AgentType
		db    string
	}{
		{name: "OpenCode", agent: parser.AgentOpenCode, db: "opencode.db"},
		{name: "Kilo", agent: parser.AgentKilo, db: "kilo.db"},
		{name: "MiMoCode", agent: parser.AgentMiMoCode, db: "mimocode.db"},
		{name: "Icodemate", agent: parser.AgentIcodemate, db: "icodemate.db"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			provider, ok := newTestProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)

			check := func(path string) parser.ChangedPathRelevance {
				relevance, err := parser.ResolveChangedPathRelevance(
					t.Context(), provider, parser.ChangedPathRequest{
						Path: path, WatchRoot: root,
					},
				)
				require.NoError(t, err)
				return relevance
			}

			assert.Equal(t, parser.ChangedPathNonData,
				check(filepath.Join(root, tc.db+"-shm")))
			assert.Equal(t, parser.ChangedPathNonData,
				check(filepath.Join(root, tc.db+"-wal")),
				"missing WAL is non-data")
			walPath := filepath.Join(root, tc.db+"-wal")
			require.NoError(t, os.WriteFile(walPath, make([]byte, 32), 0o600))
			assert.Equal(t, parser.ChangedPathNonData, check(walPath),
				"32-byte WAL header has no transaction frame")
			require.NoError(t, os.WriteFile(walPath, make([]byte, 33), 0o600))
			assert.Equal(t, parser.ChangedPathDataBearing, check(walPath),
				"WAL data begins after the 32-byte header")
			assert.Equal(t, parser.ChangedPathDataBearing,
				check(filepath.Join(root, tc.db)),
				"the main database remains push-worthy even when absent")
			assert.Equal(t, parser.ChangedPathUnclassified,
				check(filepath.Join(root, tc.db+"-backup")))
			assert.Equal(t, parser.ChangedPathUnclassified,
				check(filepath.Join(t.TempDir(), tc.db+"-shm")),
				"the same basename outside the configured root is unclaimed")
		})
	}
}

func TestOpenCodeFamilyProviderFallsBackToProjectMetadata(t *testing.T) {
	for _, tc := range []struct {
		agent         parser.AgentType
		sessionSubdir string
		prefix        string
	}{
		{agent: parser.AgentKilo, sessionSubdir: "session", prefix: "kilo:"},
		{agent: parser.AgentMiMoCode, sessionSubdir: "session_diff", prefix: "mimocode:"},
		{agent: parser.AgentIcodemate, sessionSubdir: "session_diff", prefix: "icodemate:"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			const projectID = "global"
			const sessionID = "ses-project-fallback"
			sessionPath := opencodefixture.WriteStorageSession(
				t, root, tc.sessionSubdir, sessionID, "fork-app", "Fallback",
			)
			opencodefixture.WriteStorageFile(t, sessionPath, map[string]any{
				"id": sessionID, "projectID": projectID, "title": "Fallback",
				"time": map[string]any{
					"created": int64(1700000000000),
					"updated": int64(1700000060000),
				},
			})
			opencodefixture.WriteStorageFile(t, filepath.Join(
				root, "storage", "project", projectID+".json",
			), map[string]any{
				"id": projectID, "worktree": "/home/user/code/fork-app",
			})

			provider, ok := newTestProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)
			source := discovered[0]
			assert.Equal(t, "fork_app", source.ProjectHint)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			result := outcome.Results[0].Result
			assert.Equal(t, tc.agent, result.Session.Agent)
			assert.Equal(t, tc.prefix+sessionID, result.Session.ID)
			assert.Equal(t, "/home/user/code/fork-app", result.Session.Cwd)
			assert.Equal(t, "fork_app", result.Session.Project)
		})
	}
}

func TestIcodemateReconciliationUsesSourceStateResolver(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, seeder, db := opencodefixture.NewDBAt(t, filepath.Join(root, "icodemate.db"))
	seeder.AddSession(
		"ses_a", "prj_1", "", "A", 1700000000000, 1700000010000,
	)
	t.Cleanup(func() { _ = db.Close() })

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	resolver, ok := provider.(parser.ReconciliationSourceStateResolver)
	require.True(t, ok)
	source, found, err := resolver.SourceForReconciliationWithState(
		t.Context(), dbPath+"#ses_a", "",
		parser.ReconciliationSourceState{Version: 1, Payload: []byte("state")},
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, parser.AgentIcodemate, source.Provider)
	assert.Equal(t, dbPath+"#ses_a", source.DisplayPath)
}
