package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

func TestTranscriptContains(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "transcript.jsonl")
	const needle = "it's here"
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("a", 32*1024+len(needle)-1)+needle+strings.Repeat("b", 65536)), 0o600))
	directory := filepath.Join(root, "directory.jsonl")
	require.NoError(t, os.Mkdir(directory, 0o700))
	metadata := filepath.Join(root, "metadata.json")
	require.NoError(t, os.WriteFile(metadata, []byte(`{"title":"session"}`), 0o600))
	geminiDir := filepath.Join(root, "tmp", "project", "chats")
	require.NoError(t, os.MkdirAll(geminiDir, 0o700))
	geminiTranscript := filepath.Join(geminiDir, "session-2026-06-19T12-00-gemini.json")
	cursorTranscript := filepath.Join(root, "project", "agent-transcripts", "session.txt")
	poolsideTranscript := filepath.Join(root, "trajectories", "trajectory-standalone_1.ndjson")
	nulPrefixTranscript := filepath.Join(root, "project", "agent-transcripts", "nul-prefix.txt")
	copilotDir := filepath.Join(root, "copilot", "session")
	copilotEvents := filepath.Join(copilotDir, "events.jsonl")
	codexParent := filepath.Join(root, "rollout-2026-09-01T10-00-00-parent.jsonl")
	codexFork := filepath.Join(root, "rollout-2026-09-01T10-00-00-child.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(cursorTranscript), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(poolsideTranscript), 0o700))
	require.NoError(t, os.MkdirAll(copilotDir, 0o700))
	require.NoError(t, os.WriteFile(cursorTranscript, []byte("plain transcript marker"), 0o600))
	require.NoError(t, os.WriteFile(poolsideTranscript, []byte("plain transcript marker"), 0o600))
	require.NoError(t, os.WriteFile(nulPrefixTranscript, []byte("marker without the remaining bytes"), 0o600))
	require.NoError(t, os.WriteFile(copilotEvents, []byte("ordinary transcript"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(copilotDir, "workspace.yaml"), []byte("name: sidecar-only-marker\n"), 0o600))
	require.NoError(t, os.WriteFile(codexParent, []byte("marker appears only in the parent transcript"), 0o600))
	require.NoError(t, os.WriteFile(codexFork, []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"child\",\"forked_from_id\":\"parent\"}}\n"), 0o600))
	jsonFiles := []struct {
		agent parser.AgentType
		path  string
	}{
		{parser.AgentGemini, geminiTranscript},
		{parser.AgentAmp, filepath.Join(root, "T-thread.json")},
		{parser.AgentDeepSeekTUI, filepath.Join(root, "session_123.json")},
		{parser.AgentQwenPaw, filepath.Join(root, "workspace", "sessions", "session.json")},
		{parser.AgentQwenPaw, filepath.Join(root, "workspace", "sessions", "subdir", "another.json")},
		{parser.AgentHermes, filepath.Join(root, "session_20260403_153620_5a3e2ff1.json")},
		{parser.AgentKiroIDE, filepath.Join(root, "workspace-sessions", "encoded-workspace", "12345678-1234-1234-1234-123456789abc.json")},
		{parser.AgentPositron, filepath.Join(root, "workspaceStorage", "project", "chatSessions", "12345678-1234-1234-1234-123456789abc.json")},
		{parser.AgentVSCodeCopilot, filepath.Join(root, "workspaceStorage", "project", "chatSessions", "12345678-1234-1234-1234-123456789def.json")},
		{parser.AgentCortex, filepath.Join(root, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.json")},
	}
	for _, tc := range jsonFiles {
		require.NoError(t, os.MkdirAll(filepath.Dir(tc.path), 0o700))
		require.NoError(t, os.WriteFile(tc.path, []byte(`{"message":"ordinary"}`), 0o600))
	}
	kiroChat := filepath.Join(root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.chat")
	kiroMetadata := filepath.Join(root, "workspace-sessions", "encoded-workspace", "sessions.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(kiroChat), 0o700))
	require.NoError(t, os.WriteFile(kiroChat, []byte("ordinary transcript"), 0o600))
	require.NoError(t, os.WriteFile(kiroMetadata, []byte("[]"), 0o600))
	withAlternative := filepath.Join(root, "workspaceStorage", "project", "chatSessions", "12345678-1234-1234-1234-123456789fed.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(withAlternative), 0o700))
	require.NoError(t, os.WriteFile(withAlternative, []byte(`{"message":"ordinary"}`), 0o600))
	require.NoError(t, os.WriteFile(strings.TrimSuffix(withAlternative, ".json")+".jsonl", []byte("{}\n"), 0o600))
	cortexWithAlternative := filepath.Join(root, "ffffffff-bbbb-cccc-dddd-eeeeeeeeeeee.json")
	require.NoError(t, os.WriteFile(cortexWithAlternative, []byte(`{"message":"ordinary"}`), 0o600))
	require.NoError(t, os.WriteFile(strings.TrimSuffix(cortexWithAlternative, ".json")+".history.jsonl", []byte("{}\n"), 0o600))
	hermesWithAlternative := filepath.Join(root, "session_20260403_153620_5a3e2ff2.json")
	require.NoError(t, os.WriteFile(hermesWithAlternative, []byte(`{"message":"ordinary"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "20260403_153620_5a3e2ff2.jsonl"), []byte("{}\n"), 0o600))
	d := testDB(t)
	for _, tc := range []struct {
		agent      parser.AgentType
		path, text string
		want       bool
	}{
		{parser.AgentCodex, path, "it's here", true},
		{parser.AgentCodex, path, "absent", false},
		{parser.AgentCodex, codexFork, "marker", true},
		{parser.AgentCodex, filepath.Join(root, "missing.jsonl"), "absent", true},
		{parser.AgentVSCodeCopilot, copilotEvents, "sidecar-only-marker", true},
		{parser.AgentCursor, cursorTranscript, "marker", true},
		{parser.AgentPoolside, poolsideTranscript, "marker", true},
		{parser.AgentCursor, nulPrefixTranscript, "marker\x00tail", false},
		{parser.AgentCodex, directory, "absent", true},
		{parser.AgentGemini, metadata, "absent", true},
		{parser.AgentCodex, metadata, "absent", true},
		{parser.AgentGemini, filepath.Join(geminiDir, "projects.json"), "absent", true},
		{parser.AgentDeepSeekTUI, filepath.Join(root, "latest.json"), "absent", true},
		{parser.AgentHermes, hermesWithAlternative, "absent", true},
		{parser.AgentVSCodeCopilot, withAlternative, "absent", true},
		{parser.AgentCortex, cortexWithAlternative, "absent", true},
		{parser.AgentKiroIDE, kiroChat, "absent", true},
		{parser.AgentKiroIDE, kiroMetadata, "absent", true},
		{parser.AgentCodex, kiroChat, "absent", true},
		{parser.AgentCodexCloud, filepath.Join(root, "account", "thread-a.jsonl.zstd"), "absent", true},
		{parser.AgentCursor, filepath.Join(root, "state.vscdb#session"), "absent", true},
	} {
		t.Run(string(tc.agent)+"/"+filepath.Base(tc.path)+"/"+tc.text, func(t *testing.T) {
			var got bool
			query := "SELECT " + transcriptContains(tc.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(tc.agent), tc.path).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
	for _, tc := range jsonFiles {
		t.Run(string(tc.agent)+"/"+filepath.Base(tc.path), func(t *testing.T) {
			for _, check := range []struct {
				text string
				want bool
			}{{"absent", tc.agent == parser.AgentKiroIDE}, {"ordinary", true}} {
				var got bool
				query := "SELECT " + transcriptContains(check.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
				require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(tc.agent), tc.path).Scan(&got))
				assert.Equal(t, check.want, got)
			}
		})
	}
	var got bool
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT "+transcriptContains("absent")+" FROM (SELECT 'codex' AS agent, NULL AS file_path)").Scan(&got))
	assert.True(t, got)
}

func TestTranscriptScopeAcrossProviderWideUpgrade(t *testing.T) {
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentCursor, parser.AgentPoolside}, 132: {parser.AgentCursor}}))
	t.Cleanup(InstallDataVersionSessionScopesForTest(map[int]string{131: transcriptContains("marker")}))
	ctx := t.Context()
	d := testDB(t)
	root := t.TempDir()
	for _, tc := range []struct{ id, agent, ext, content string }{
		{"cursor-unmatched", "cursor", ".txt", "ordinary"},
		{"poolside-matched", "poolside", ".ndjson", "marker"},
		{"poolside-unmatched", "poolside", ".ndjson", "ordinary"},
	} {
		path := filepath.Join(root, tc.id+tc.ext)
		require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
		insertSession(t, d, tc.id, "example", func(s *Session) { s.Agent = tc.agent; s.FilePath = &path })
		require.NoError(t, d.SetSessionDataVersion(ctx, tc.id, 130))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 130); err != nil {
			return err
		}
		return advanceDataVersion(ctx, tx, 132)
	}))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "cursor-unmatched"))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "poolside-matched"))
	assert.Equal(t, 132, d.GetSessionDataVersion(ctx, "poolside-unmatched"))
}

func TestScopedDataVersionProviders(t *testing.T) {
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, ScopedDataVersionProviders(196, 197))
	assert.Contains(t, ScopedDataVersionProviders(197, 198), parser.AgentInterpreter, "every provider on the Codex parser reparses launched runs")
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, ScopedDataVersionProviders(201, 202))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}, ScopedDataVersionProviders(202, 203))
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{
		131: {parser.AgentHermes},
		132: {parser.AgentAugureDesktop},
	}))
	assert.Nil(t, ScopedDataVersionProviders(129, 132))
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop},
		ScopedDataVersionProviders(130, 132),
	)
}

func TestCommitLinkUpgradeScope(t *testing.T) {
	d := testDB(t)
	for _, agent := range []string{"codex", "claude"} {
		insertSession(t, d, agent, "project", func(s *Session) { s.Agent = agent })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), agent, 169))
	}
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := writeUserVersion(t.Context(), tx, 169); err != nil {
			return err
		}
		return advanceDataVersion(t.Context(), tx, 170)
	}))
	assert.Equal(t, 169, d.GetSessionDataVersion(t.Context(), "codex"))
	assert.Equal(t, 170, d.GetSessionDataVersion(t.Context(), "claude"))
}

func TestImageTextCompatibilityVersion(t *testing.T) {
	require.Equal(t, 173, ImageTextDataVersion)
	require.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, ScopedDataVersionProviders(170, 171))
	require.ElementsMatch(t, []parser.AgentType{parser.AgentCursorIDE}, ScopedDataVersionProviders(171, 172))
	providers := ScopedDataVersionProviders(172, ImageTextDataVersion)
	require.NotNil(t, providers)
	require.Empty(t, providers)
	d := testDB(t)
	for _, id := range []string{"complete", "retry"} {
		insertSession(t, d, id, "project", func(s *Session) { s.Agent = "codex" })
	}
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "complete", 172))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "retry", 171))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := writeUserVersion(t.Context(), tx, 172); err != nil {
			return err
		}
		return advanceDataVersion(t.Context(), tx, ImageTextDataVersion)
	}))
	assert.Equal(t, ImageTextDataVersion, d.GetSessionDataVersion(t.Context(), "complete"))
	assert.Equal(t, 171, d.GetSessionDataVersion(t.Context(), "retry"))
}

func TestDialogueUpgradeReparsesClassifiedProviders(t *testing.T) {
	// The version before preserving classification, even after later upgrades.
	const completedVersion = 145
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "completed Codex upgrade")
	for _, agent := range []string{"codex", "pi", "vibe"} {
		insertSession(t, d, agent, "project", func(s *Session) { s.Agent = agent })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), agent, completedVersion))
	}
	// Keep the current schema and model the completed parser upgrade on disk.
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return writeUserVersion(t.Context(), tx, completedVersion)
	}))
	require.NoError(t, d.Close())
	reopened, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assert.False(t, reopened.NeedsResync())
	assert.Equal(t, CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), "vibe"))
	assert.Equal(t, completedVersion, reopened.GetSessionDataVersion(t.Context(), "codex"))
	assert.Equal(t, completedVersion, reopened.GetSessionDataVersion(t.Context(), "pi"))
}

func TestValidateDataVersionScopes(t *testing.T) {
	require.NoError(t, validateDataVersionScopes(dataVersionScopes),
		"declared parser upgrades must stay within the scoped-upgrade rules")
	tests := []struct {
		name    string
		scopes  map[int][]parser.AgentType
		wantErr string
	}{
		{
			name:    "released version",
			scopes:  map[int][]parser.AgentType{130: {parser.AgentHermes}},
			wantErr: "declare only versions",
		},
		{
			name: "future version",
			scopes: map[int][]parser.AgentType{
				dataVersion + 1: {parser.AgentHermes},
			},
			wantErr: "declare only versions",
		},
		{
			name:    "stored alias",
			scopes:  map[int][]parser.AgentType{dataVersion: {parser.AgentFreebuff}},
			wantErr: `"freebuff" is not a registered provider`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorContains(t, validateDataVersionScopes(tt.scopes), tt.wantErr)
		})
	}
}

func TestAgentDataVersionConditionedScope(t *testing.T) {
	version := dataVersion
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: {parser.AgentCursorIDE}, version - 1: {parser.AgentCursorIDE}}))
	t.Cleanup(InstallDataVersionSessionScopesForTest(map[int]string{version: "1"}))
	assert.Equal(t, version, AgentDataVersion(parser.AgentCursorIDE))
}

func TestAdvanceScopedDataVersion(t *testing.T) {
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentCodebuff}}))
	for _, rollback := range []bool{false, true} {
		t.Run(strconv.FormatBool(rollback), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedArtifactOrigin(t, d)
			versions := map[string]int{"codebuff": 130, "freebuff": 130, "claude": 130, "retry": 129}
			for id, version := range versions {
				insertSession(t, d, id, "example", func(s *Session) {
					s.Agent = id
					if id == "retry" {
						s.Agent = "claude"
					}
				})
				require.NoError(t, d.SetSessionDataVersion(ctx, id, version))
			}
			_, err := d.getWriter().ExecContext(ctx, `UPDATE sessions SET created_at='2000-01-01T00:00:00Z', local_modified_at='2000-01-01T00:00:00Z'`)
			require.NoError(t, err)
			skips := map[string]int64{"legacy": 1, "p?agent=codebuff": 1, "p?agent=freebuff": 1, "p?agent=claude": 1}
			require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
			require.NoError(t, d.ReplaceSourceFailures(ctx, map[string]SourceFailure{"p?agent=freebuff": {MTimeNS: 1}, "p?agent=claude": {MTimeNS: 1}}))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return writeUserVersion(ctx, tx, 130) }))
			clearArtifactExportQueue(t, d)
			err = d.Update(ctx, func(tx *sql.Tx) error {
				if err := advanceDataVersion(ctx, tx, 131); err != nil {
					return err
				}
				if rollback {
					return context.Canceled
				}
				return nil
			})
			if rollback {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				versions["claude"] = 131
			}
			for id, version := range versions {
				assert.Equal(t, version, d.GetSessionDataVersion(ctx, id))
			}
			got, err := d.LoadSkippedFiles(ctx)
			require.NoError(t, err)
			failures, err := d.LoadSourceFailures(ctx)
			require.NoError(t, err)
			if rollback {
				assert.Equal(t, skips, got)
			} else {
				var pending int
				require.NoError(t, d.getReader().QueryRow(ctx, "SELECT value FROM stats WHERE key='scoped_upgrade_pending'").Scan(&pending))
				assert.Equal(t, 131, pending)
				assert.Equal(t, map[string]int64{"p?agent=claude": 1}, got)
				assert.Len(t, failures, 1)
				assert.Equal(t, []string{"claude"}, artifactExportQueueIDs(t, d))
				candidates, err := d.ListSessionsForMirrorWindow(ctx, "2001-01-01T00:00:00Z", nil, nil)
				require.NoError(t, err)
				assert.Empty(t, candidates, "parser bookkeeping leaves unaffected mirror candidates unchanged")
			}
		})
	}
}

func TestConditionedUpgradeInvalidatesStaleSourceCaches(t *testing.T) {
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentCursorIDE, parser.AgentCodebuff}, 132: {parser.AgentCodex}}))
	t.Cleanup(InstallDataVersionSessionScopesForTest(map[int]string{131: "id IN ('matched', 'file-matched', 'lookalike')"}))
	ctx := t.Context()
	d := testDB(t)
	for id, path := range map[string]string{"matched": "/a/state.vscdb#match", "unmatched": "/b/state.vscdb#other", "lookalike": "/boundary/state.vscdb2/state.vscdb#x"} {
		insertSession(t, d, id, "example", func(s *Session) { s.Agent = string(parser.AgentCursorIDE); s.FilePath = &path })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	for id, path := range map[string]string{"file-matched": "/transcript", "file-unmatched": "/other"} {
		insertSession(t, d, id, "example", func(s *Session) { s.Agent = string(parser.AgentFreebuff); s.FilePath = &path })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	skips := map[string]int64{"/a/state.vscdb?agent=cursor-ide?source_hash=abc&data_version=1": 1, "/b/state.vscdb?agent=cursor-ide?source_hash=def&data_version=1": 1, "/transcript?agent=codebuff": 1, "/other?agent=codebuff": 1, "/codex?agent=codex": 1, "/boundary/state.vscdb?agent=cursor-ide": 1}
	failures := make(map[string]SourceFailure)
	for key := range skips {
		failures[key] = SourceFailure{MTimeNS: 1}
	}
	failures["/no-session?agent=codebuff"] = SourceFailure{MTimeNS: 1}
	require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
	require.NoError(t, d.ReplaceSourceFailures(ctx, failures))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 130); err != nil {
			return err
		}
		return advanceDataVersion(ctx, tx, 132)
	}))
	delete(skips, "/a/state.vscdb?agent=cursor-ide?source_hash=abc&data_version=1")
	delete(skips, "/transcript?agent=codebuff")
	delete(skips, "/codex?agent=codex")
	for key := range failures {
		if strings.Contains(key, "?agent=cursor-ide") || strings.Contains(key, "?agent=codebuff") || strings.Contains(key, "?agent=codex") {
			delete(failures, key)
		}
	}
	got, err := d.LoadSkippedFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, skips, got)
	gotFailures, err := d.LoadSourceFailures(ctx)
	require.NoError(t, err)
	assert.Equal(t, failures, gotFailures)
}

func TestAdvanceScopedDataVersionSessionConditions(t *testing.T) {
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentClaude}, 132: {parser.AgentCodex}}))
	t.Cleanup(InstallDataVersionSessionScopesForTest(map[int]string{131: "first_message = 'matched'"}))
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"matched", "unmatched", "codex"} {
		insertSession(t, d, id, "example", func(s *Session) {
			s.Agent = "claude"
			if id == "codex" {
				s.Agent = "codex"
			}
			if id == "matched" {
				s.FirstMessage = &id
			}
		})
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 130); err != nil {
			return err
		}
		return advanceDataVersion(ctx, tx, 132)
	}))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "matched"))
	assert.Equal(t, 132, d.GetSessionDataVersion(ctx, "unmatched"))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "codex"))
}

func TestScopedUpgradePending(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)

	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"INSERT INTO stats(key, value) VALUES (?, ?)",
			scopedUpgradePendingKey, dataVersion,
		)
		return err
	}))
	pending, err = d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending)

	require.NoError(t, d.CompleteScopedUpgrade(ctx))
	pending, err = d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = d.ScopedUpgradePending(canceled)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestCompleteScopedUpgradeWithoutPending(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	dropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Close())
	d, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.True(t, d.SearchRepairPending())
	require.NoError(t, d.CompleteScopedUpgrade(ctx))
	assert.True(t, d.SearchRepairPending())
}

func TestCodexUsageVersionScope(t *testing.T) {
	for _, usageOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(usageOnly), func(t *testing.T) {
			d := testDB(t)
			for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentClaude} {
				id := string(agent)
				insertSession(t, d, id, "example", func(s *Session) { s.Agent = id })
				require.NoError(t, d.SetSessionDataVersion(t.Context(), id, 203))
			}
			skips := map[string]int64{"path?agent=codex": 1, "path?agent=claude": 1}
			failures := map[string]SourceFailure{"path?agent=codex": {MTimeNS: 1}, "path?agent=claude": {MTimeNS: 1}}
			require.NoError(t, d.ReplaceSkippedFiles(t.Context(), skips))
			require.NoError(t, d.ReplaceSourceFailures(t.Context(), failures))
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				if err := writeUserVersion(t.Context(), tx, 203); err != nil {
					return err
				}
				return advanceDataVersionForArchive(t.Context(), tx, 204, usageOnly)
			}))
			pending, err := d.ScopedUpgradePending(t.Context())
			require.NoError(t, err)
			assert.Equal(t, usageOnly, pending)
			if usageOnly {
				delete(skips, "path?agent=codex")
				delete(failures, "path?agent=codex")
			}
			gotSkips, err := d.LoadSkippedFiles(t.Context())
			require.NoError(t, err)
			assert.Equal(t, skips, gotSkips)
			gotFailures, err := d.LoadSourceFailures(t.Context())
			require.NoError(t, err)
			assert.Equal(t, failures, gotFailures)
			for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentClaude} {
				want := 204
				if usageOnly && parser.IsCodexFormatAgent(agent) {
					want = 203
				}
				assert.Equal(t, want, d.GetSessionDataVersion(t.Context(), string(agent)), string(agent))
			}
		})
	}
}

func TestReplacedCurrentDataVersionScope(t *testing.T) {
	version := CurrentDataVersion()
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: {parser.AgentCodebuff}}))
	d := testDB(t)
	for _, agent := range []parser.AgentType{parser.AgentFreebuff, parser.AgentClaude} {
		id := string(agent)
		insertSession(t, d, id, "example", func(s *Session) { s.Agent = id })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), id, version-1))
	}
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := writeUserVersion(t.Context(), tx, version-1); err != nil {
			return err
		}
		return advanceDataVersionForArchive(t.Context(), tx, version, false)
	}))
	assert.Equal(t, version-1, d.GetSessionDataVersion(t.Context(), string(parser.AgentFreebuff)))
	assert.Equal(t, version, d.GetSessionDataVersion(t.Context(), string(parser.AgentClaude)))
}

func TestCodexUsageVersionScopeKeepsEarlierUpgrade(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentAntigravity} {
		id := string(agent)
		insertSession(t, d, id, "example", func(s *Session) { s.Agent = id })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 202))
	}
	require.NoError(t, d.ReplaceSkippedFiles(ctx, map[string]int64{"path?agent=codex": 1, "path?agent=antigravity": 1}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 202); err != nil {
			return err
		}
		return advanceDataVersionForArchive(ctx, tx, 204, false)
	}))
	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending)
	assert.Equal(t, 204, d.GetSessionDataVersion(ctx, string(parser.AgentCodex)))
	assert.Equal(t, 202, d.GetSessionDataVersion(ctx, string(parser.AgentAntigravity)))
	skips, err := d.LoadSkippedFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"path?agent=codex": 1}, skips)
}
