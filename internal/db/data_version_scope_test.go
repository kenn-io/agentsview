package db_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
)

func TestTranscriptContains(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "transcript.jsonl")
	const needle = "it's here"
	// The first read is 32,786 bytes, including room for the longest parent marker.
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("a", 32785)+needle+strings.Repeat("b", 65536)), 0o600))
	cursor := filepath.Join(root, "project", "agent-transcripts", "session.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(cursor), 0o700))
	require.NoError(t, os.WriteFile(cursor, []byte("ordinary transcript"), 0o600))
	parent := filepath.Join(root, "parent.jsonl")
	require.NoError(t, os.WriteFile(parent, []byte("parent-only-marker"), 0o600))
	wrongExtension := filepath.Join(root, "other.txt")
	require.NoError(t, os.WriteFile(wrongExtension, []byte("ordinary transcript"), 0o600))
	fork := filepath.Join(root, "child.jsonl")
	require.NoError(t, os.WriteFile(fork, []byte(`{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}`), 0o600))
	directory := filepath.Join(root, "directory.jsonl")
	require.NoError(t, os.Mkdir(directory, 0o700))
	piChild := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(piChild, []byte(`{"type":"session"}`), 0o600))
	piFork := filepath.Join(root, "pi-fork.jsonl")
	require.NoError(t, os.WriteFile(piFork, []byte(`{"parentSession":"parent.jsonl"}`), 0o600))
	claudeChild := filepath.Join(root, "agent-child.jsonl")
	require.NoError(t, os.WriteFile(claudeChild, []byte(`{"type":"user"}`), 0o600))
	claudeFork := filepath.Join(root, "claude-fork.jsonl")
	require.NoError(t, os.WriteFile(claudeFork, []byte(`{"sessionKind":"bg"}`), 0o600))
	claudeOutput := filepath.Join(root, "claude-output.jsonl")
	require.NoError(t, os.WriteFile(claudeOutput, []byte(`{"persistedOutputPath":"/tool-results/output"}`), 0o600))
	// The first Claude read is 32,787 bytes; the escape spans its end.
	escapedNeedle := filepath.Join(root, "escaped-needle.jsonl")
	require.NoError(t, os.WriteFile(escapedNeedle, []byte(strings.Repeat("a", 32780)+`{"plan\u0043ontent":"x"}`), 0o600))
	escaped := filepath.Join(root, "escaped.jsonl")
	require.NoError(t, os.WriteFile(escaped, []byte(`{"parent\u0053ession":"parent"}`), 0o600))
	codexTranscript := filepath.Join(root, ".codex", "sessions", "2026", "01", "rollout.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(codexTranscript), 0o700))
	require.NoError(t, os.WriteFile(codexTranscript, []byte(`{"message":"ordinary"}`), 0o600))
	codexIndex := codex.CodexSessionIndexPath(codexTranscript)
	require.NoError(t, os.WriteFile(codexIndex, []byte(`{"id":"session","title":"sidecar-only-marker"}`), 0o600))
	codexRunTranscript := filepath.Join(root, ".codex-run-v1-test", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(codexRunTranscript), 0o700))
	require.NoError(t, os.WriteFile(codexRunTranscript, []byte(`{"message":"ordinary"}`), 0o600))
	codexRunMetadata := filepath.Join(root, ".codex-run-v1-test", parser.CodexRunMetadataFilename)
	require.NoError(t, os.WriteFile(codexRunMetadata, []byte(`{"label":"run-label-only-marker"}`), 0o600))
	d := coretest.Open(t)
	for _, tc := range []struct {
		name       string
		agent      parser.AgentType
		path, text string
		want       bool
	}{
		{"crosses read boundary", parser.AgentCodex, path, needle, true},
		{"absent", parser.AgentCodex, path, "absent", false},
		{"escaped needle crosses read boundary", parser.AgentClaude, escapedNeedle, "planContent", true},
		{"fork parent", parser.AgentCodex, fork, "parent-only-marker", true},
		{"missing", parser.AgentCodex, filepath.Join(root, "missing.jsonl"), "absent", true},
		{"directory", parser.AgentCodex, directory, "absent", true},
		{"cursor supplementary store", parser.AgentCursor, cursor, "store-only-marker", true},
		{"codex session index only", parser.AgentCodex, codexTranscript, "sidecar-only-marker", true},
		{"codex run metadata only", parser.AgentCodex, codexRunTranscript, "run-label-only-marker", true},
		{"pi subagent", parser.AgentPi, piChild, "absent", true},
		{"pi parent", parser.AgentPi, piFork, "absent", true},
		{"escaped pi parent", parser.AgentPi, escaped, "absent", true},
		{"claude subagent", parser.AgentClaude, claudeChild, "absent", true},
		{"claude fork", parser.AgentClaude, claudeFork, "absent", true},
		{"claude output", parser.AgentClaude, claudeOutput, "absent", true},
		{"wrong extension", parser.AgentCodex, wrongExtension, "absent", true},
		{"NUL in needle", parser.AgentCodex, path, "it's here\x00tail", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			query := "SELECT " + db.TranscriptContains(tc.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(tc.agent), tc.path).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
	for _, tc := range []struct {
		agent parser.AgentType
		ext   string
	}{
		{parser.AgentCodex, ".jsonl"},
		{parser.AgentPi, ".jsonl"},
		{parser.AgentClaude, ".jsonl"},
		{parser.AgentPoolside, ".ndjson"},
		{parser.AgentGemini, ".json"},
		{parser.AgentGemini, ".jsonl"},
		{parser.AgentAmp, ".json"},
		{parser.AgentDeepSeekTUI, ".json"},
		{parser.AgentQwenPaw, ".json"},
	} {
		agent, ext := tc.agent, tc.ext
		t.Run(string(agent)+ext, func(t *testing.T) {
			file := filepath.Join(root, string(agent)+ext)
			require.NoError(t, os.WriteFile(file, []byte(`{"message":"ordinary\nmarker"}`), 0o600))
			for _, check := range []struct {
				text string
				want bool
			}{{"marker", true}, {"absent", false}} {
				var got bool
				query := "SELECT " + db.TranscriptContains(check.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
				require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(agent), file).Scan(&got))
				assert.Equal(t, check.want, got)
			}
		})
	}
	var got bool
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT "+db.TranscriptContains("absent")+" FROM (SELECT 'codex' AS agent, NULL AS file_path)").Scan(&got))
	assert.True(t, got)
}

func TestTranscriptContainsEscapedDependencies(t *testing.T) {
	root := t.TempDir()
	d := coretest.Open(t)
	for _, tc := range []struct {
		name    string
		agent   parser.AgentType
		content string
		want    bool
	}{
		{"codex escaped fork key", parser.AgentCodex, `{"forked_from_\u0069d":"parent"}`, true},
		{"codex literal escaped text", parser.AgentCodex, `{"message":"\\u0022forked_from_id\\u0022"}`, false},
		{"pi unicode message", parser.AgentPi, `{"message":"caf\u00e9"}`, false},
		{"claude unicode message", parser.AgentClaude, `{"message":"caf\u00e9"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			var got bool
			query := "SELECT " + db.TranscriptContains("missing-marker") + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(tc.agent), path).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCompactionUpgradeScope(t *testing.T) {
	providers := db.ScopedDataVersionProviders(256, 257)
	assert.Contains(t, providers, parser.AgentKimiWork)
	assert.Contains(t, providers, parser.AgentIcodemate)
}

func TestScopedDataVersionProviders(t *testing.T) {
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent}, db.ScopedDataVersionProviders(263, 264))
	assert.ElementsMatch(t, parser.CodexFormatAgents(), db.ScopedDataVersionProviders(265, 266))
	assert.ElementsMatch(t, parser.CodexFormatAgents(), db.ScopedDataVersionProviders(269, 270))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, db.ScopedDataVersionProviders(288, 289))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, db.ScopedDataVersionProviders(196, 197))
	assert.Contains(t, db.ScopedDataVersionProviders(197, 198), parser.AgentInterpreter, "every provider on the Codex parser reparses launched runs")
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, db.ScopedDataVersionProviders(201, 202))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(202, 203))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(205, 206))
	assert.Empty(t, db.ScopedDataVersionProviders(206, 207))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(211, 212))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(212, 213))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentAntigravityCLI}, db.ScopedDataVersionProvidersForArchive(212, 213, false))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI}, db.ScopedDataVersionProvidersForArchive(212, 213, true))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(213, 214))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate}, db.ScopedDataVersionProviders(214, 215))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate}, db.ScopedDataVersionProviders(216, 217))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent}, db.ScopedDataVersionProviders(217, 218))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, db.ScopedDataVersionProviders(218, 219))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter}, db.ScopedDataVersionProviders(219, 220))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, db.ScopedDataVersionProviders(220, 221))
	assert.Equal(t, []parser.AgentType{parser.AgentFx}, db.ScopedDataVersionProviders(221, 222))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, db.ScopedDataVersionProviders(222, 223))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, db.ScopedDataVersionProviders(223, 224))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCrush, parser.AgentDevin, parser.AgentAntigravityCLI, parser.AgentGrok}, db.ScopedDataVersionProviders(224, 225))
	assert.Equal(t, []parser.AgentType{parser.AgentGrok}, db.ScopedDataVersionProviders(225, 226))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentGrok}, db.ScopedDataVersionProviders(226, 227))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter}, db.ScopedDataVersionProviders(227, 228))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI}, db.ScopedDataVersionProviders(228, 229))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent}, db.ScopedDataVersionProviders(229, 230))
	assert.Equal(t, []parser.AgentType{parser.AgentPi}, db.ScopedDataVersionProviders(237, 238))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCopilot, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf}, db.ScopedDataVersionProviders(254, 255))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCline, parser.AgentGoose, parser.AgentForge, parser.AgentRooCode, parser.AgentZCode, parser.AgentKiloLegacy, parser.AgentQwen, parser.AgentCopilot}, db.ScopedDataVersionProviders(278, 279))
	assert.Equal(t, []parser.AgentType{parser.AgentQwen}, db.ScopedDataVersionProviders(279, 280))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentFx}, db.ScopedDataVersionProviders(220, 222))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI, parser.AgentClaude, parser.AgentCodex}, db.ScopedDataVersionProviders(232, 233))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentKimi, parser.AgentKimiWork}, db.ScopedDataVersionProviders(241, 242))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentKimi, parser.AgentKimiWork}, db.ScopedDataVersionProviders(258, 259))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentGemini, parser.AgentQwen}, db.ScopedDataVersionProviders(244, 245))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentGemini, parser.AgentQwen}, db.ScopedDataVersionProviders(271, 272))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, db.ScopedDataVersionProviders(272, 273))
	assert.Equal(t, []parser.AgentType{parser.AgentQwenPaw}, db.ScopedDataVersionProviders(277, 278))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCrush, parser.AgentDeepSeekHarness}, db.ScopedDataVersionProviders(281, 282))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop}, db.ScopedDataVersionProviders(284, 285))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentForge, parser.AgentDeepSeekTUI}, db.ScopedDataVersionProviders(287, 288))
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentQwen, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent,
		parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentGemini, parser.AgentGptme, parser.AgentKiro, parser.AgentOpenHands,
	}, db.ScopedDataVersionProviders(243, 244))
	assert.Equal(t, []parser.AgentType{parser.AgentWorkBuddy}, db.ScopedDataVersionProviders(249, 250))
	assert.Equal(t, []parser.AgentType{parser.AgentCline}, db.ScopedDataVersionProviders(259, 260))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentKimi, parser.AgentKimiWork, parser.AgentCline}, db.ScopedDataVersionProviders(257, 260))
	assert.Equal(t, []parser.AgentType{parser.AgentGptme}, db.ScopedDataVersionProviders(261, 262))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, db.ScopedDataVersionProviders(289, 291))
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{
		131: {parser.AgentHermes},
		132: {parser.AgentAugureDesktop},
	}))
	assert.Nil(t, db.ScopedDataVersionProviders(129, 132))
	assert.ElementsMatch(t,
		[]parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop},
		db.ScopedDataVersionProviders(130, 132),
	)
}

func TestScopedUpgradeFromOldestVersion(t *testing.T) {
	t.Parallel()
	oldest := db.DataVersion - 1
	for oldest > 0 && db.ScopedDataVersionProviders(oldest-1, db.DataVersion) != nil {
		oldest--
	}
	d := coretest.Open(t)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, oldest); err != nil {
			return err
		}
		return db.AdvanceDataVersion(t.Context(), tx, db.DataVersion)
	}), "upgrading from version %d", oldest)
}

func TestCommitLinkUpgradeScope(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, agent := range []string{"codex", "claude"} {
		coretest.InsertSession(t, d, agent, "project", func(s *db.Session) { s.Agent = agent })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), agent, 169))
	}
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, 169); err != nil {
			return err
		}
		return db.AdvanceDataVersion(t.Context(), tx, 170)
	}))
	assert.Equal(t, 169, d.GetSessionDataVersion(t.Context(), "codex"))
	assert.Equal(t, 170, d.GetSessionDataVersion(t.Context(), "claude"))
}

func TestImageTextCompatibilityVersion(t *testing.T) {
	t.Parallel()
	require.Equal(t, 173, db.ImageTextDataVersion)
	require.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, db.ScopedDataVersionProviders(170, 171))
	require.ElementsMatch(t, []parser.AgentType{parser.AgentCursorIDE}, db.ScopedDataVersionProviders(171, 172))
	providers := db.ScopedDataVersionProviders(172, db.ImageTextDataVersion)
	require.NotNil(t, providers)
	require.Empty(t, providers)
	d := coretest.Open(t)
	for _, id := range []string{"complete", "retry"} {
		coretest.InsertSession(t, d, id, "project", func(s *db.Session) { s.Agent = "codex" })
	}
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "complete", 172))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "retry", 171))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, 172); err != nil {
			return err
		}
		return db.AdvanceDataVersion(t.Context(), tx, db.ImageTextDataVersion)
	}))
	assert.Equal(t, db.ImageTextDataVersion, d.GetSessionDataVersion(t.Context(), "complete"))
	assert.Equal(t, 171, d.GetSessionDataVersion(t.Context(), "retry"))
}

func TestUsageKeyCompatibilityVersion(t *testing.T) {
	const legacyVersion = 204
	// Later scoped versions reparse nothing, so no scope entry decides the result.
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(legacyVersion))
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "usage key compatibility")
	coretest.InsertSession(t, d, "complete", "project", func(s *db.Session) { s.Agent = "gemini" })
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "complete", legacyVersion))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return db.WriteUserVersion(t.Context(), tx, legacyVersion)
	}))
	require.NoError(t, d.Close())

	reopened, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var version int
	require.NoError(t, reopened.Writer().QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	assert.Greater(t, version, legacyVersion, "usage key storage changes require a data version bump")
	assert.False(t, reopened.NeedsResync())
	assert.Equal(t, version, reopened.GetSessionDataVersion(t.Context(), "complete"))
}

func TestEmptyScopeUpgradeKeepsEarlierPendingMarker(t *testing.T) {
	ctx := t.Context()
	// An earlier scoped upgrade still waits for its full sync pass. A version
	// that reparses nothing must not clear that marker, or the earlier
	// upgrade's sources are never reparsed.
	const previous = db.DataVersion - 1
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{db.DataVersion: {}}))
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "empty scope upgrade")
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(ctx, tx, previous); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO stats(key, value) VALUES (?, ?)", db.ScopedUpgradePendingKeyForTest, previous)
		return err
	}))
	require.NoError(t, d.Close())
	reopened, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var pending int
	require.NoError(t, reopened.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key = ?", db.ScopedUpgradePendingKeyForTest).Scan(&pending))
	assert.Equal(t, previous, pending)
}

func TestDialogueUpgradeReparsesClassifiedProviders(t *testing.T) {
	// The version before preserving classification, even after later upgrades.
	const completedVersion = 145
	// Isolate the dialogue upgrade. Version 261 reparses Vibe for shell exit codes.
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(146))
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "completed Codex upgrade")
	for _, agent := range []string{"codex", "pi", "vibe"} {
		coretest.InsertSession(t, d, agent, "project", func(s *db.Session) { s.Agent = agent })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), agent, completedVersion))
	}
	// Keep the current schema and model the completed parser upgrade on disk.
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return db.WriteUserVersion(t.Context(), tx, completedVersion)
	}))
	require.NoError(t, d.Close())
	reopened, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assert.False(t, reopened.NeedsResync())
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), "vibe"))
	assert.Equal(t, completedVersion, reopened.GetSessionDataVersion(t.Context(), "codex"))
	assert.Equal(t, completedVersion, reopened.GetSessionDataVersion(t.Context(), "pi"))
}

func TestValidateDataVersionScopes(t *testing.T) {
	require.NoError(t, db.ValidateDataVersionScopesForTest(db.DataVersionScopes),
		"declared parser upgrades must stay within the scoped-upgrade rules")
	require.NoError(t, db.ValidateDataVersionScopesForTest(db.DataVersionUsageOnlyProviders),
		"declared usage-only parser upgrades must stay within the scoped-upgrade rules")
	for version := range db.DataVersionSessionScopes {
		if version > 292 {
			require.Contains(t, db.DataVersionScopes, version-1)
			assert.Empty(t, db.DataVersionScopes[version-1], "reserve the version before %d for retries", version)
		}
	}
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
				db.DataVersion + 1: {parser.AgentHermes},
			},
			wantErr: "declare only versions",
		},
		{
			name:    "stored alias",
			scopes:  map[int][]parser.AgentType{db.DataVersion: {parser.AgentFreebuff}},
			wantErr: `"freebuff" is not a registered provider`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorContains(t, db.ValidateDataVersionScopesForTest(tt.scopes), tt.wantErr)
		})
	}
}

func TestAgentDataVersionConditionedScope(t *testing.T) {
	version := db.DataVersion
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: {parser.AgentCursorIDE}, version - 1: {parser.AgentCursorIDE}}))
	t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{version: "1"}))
	assert.Equal(t, version, db.AgentDataVersion(parser.AgentCursorIDE))
}

func TestAdvanceScopedDataVersionSessionConditions(t *testing.T) {
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentClaude}, 132: {parser.AgentCodex}}))
	t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{131: "first_message = 'matched'"}))
	d := coretest.Open(t)
	ctx := t.Context()
	for _, id := range []string{"matched", "unmatched", "codex", "pi"} {
		coretest.InsertSession(t, d, id, "example", func(s *db.Session) {
			s.Agent = "claude"
			if id == "codex" || id == "pi" {
				s.Agent = id
			}
			if id == "matched" {
				s.FirstMessage = &id
			}
		})
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(ctx, tx, 130); err != nil {
			return err
		}
		return db.AdvanceDataVersion(ctx, tx, 132)
	}))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "matched"))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "unmatched"))
	assert.Equal(t, 132, d.GetSessionDataVersion(ctx, "pi"))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "codex"))
}

func TestSplitResponseUpgradeScope(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(291))
	d := coretest.Open(t)
	ctx := t.Context()
	const path = "/source.jsonl"
	for _, tc := range []struct {
		id, agent, path, second string
		version                 int
	}{
		{"split", "claude", path, "m", 289},
		{"distinct", "claude", path, "other", 289},
		{"gone", "icodemate", "/saved#gone.jsonl", "m", 289},
		{"older", "claude", "/older.jsonl", "m", 288},
	} {
		coretest.InsertSession(t, d, tc.id, "project", func(s *db.Session) {
			s.Agent, s.FilePath = tc.agent, &tc.path
			s.TotalOutputTokens, s.HasTotalOutputTokens = 20, true
		})
		require.NoError(t, d.SetSessionDataVersion(ctx, tc.id, tc.version))
		for ordinal, messageID := range []string{"m", tc.second} {
			coretest.InsertMessages(t, d, db.Message{
				SessionID: tc.id, Ordinal: ordinal, Role: "assistant", ClaudeMessageID: messageID,
				OutputTokens: 10, HasOutputTokens: true,
			})
		}
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		return db.WriteUserVersion(ctx, tx, 289)
	}))
	require.NoError(t, d.SetDataVersion(ctx))
	assert.Equal(t, 289, d.GetSessionDataVersion(ctx, "split"))
	assert.Equal(t, 289, d.GetSessionDataVersion(ctx, "distinct"))

	// A label edit advances only the mirror cursor, not the content timestamp.
	_, err := d.Writer().Exec(ctx, "UPDATE sessions SET created_at = '2000-01-01', local_modified_at = '2000-01-01' WHERE id = 'distinct'")
	require.NoError(t, err)
	_, err = d.SetSessionLabels(ctx, "distinct", []string{"pending"})
	require.NoError(t, err)
	var marker string
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT sync_marker FROM sessions WHERE id = 'distinct'").Scan(&marker))
	changed, err := d.SettleUnaffectedSource(ctx, parser.AgentClaude, path)
	require.NoError(t, err)
	assert.True(t, changed)
	check := func(id string, total, version int) {
		t.Helper()
		session, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, total, session.TotalOutputTokens, id)
		assert.Equal(t, version, d.GetSessionDataVersion(ctx, id), id)
	}
	check("split", 10, db.DataVersion)
	check("distinct", 20, db.DataVersion)
	var queued bool
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT sync_marker >= ? FROM sessions WHERE id = 'distinct'", marker).Scan(&queued))
	assert.True(t, queued, "the label edit must still be eligible for the next push")
	for _, want := range []int{2, 0} {
		corrected, err := d.CorrectClaudeOutputTotals(ctx)
		require.NoError(t, err)
		assert.Equal(t, want, corrected)
		check("gone", 10, db.DataVersion)
		check("older", 10, db.DataVersion-1)
	}
}

func TestScopedUpgradePending(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)

	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"INSERT INTO stats(key, value) VALUES (?, ?)",
			db.ScopedUpgradePendingKeyForTest, db.DataVersion,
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
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	coretest.DropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Close())
	d, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.True(t, d.SearchRepairPending())
	require.NoError(t, d.CompleteScopedUpgrade(ctx))
	assert.True(t, d.SearchRepairPending())
}

func TestReplacedCurrentDataVersionScope(t *testing.T) {
	version := db.CurrentDataVersion()
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{version: {parser.AgentCodebuff}}))
	d := coretest.Open(t)
	for _, agent := range []parser.AgentType{parser.AgentFreebuff, parser.AgentClaude} {
		id := string(agent)
		coretest.InsertSession(t, d, id, "example", func(s *db.Session) { s.Agent = id })
		require.NoError(t, d.SetSessionDataVersion(t.Context(), id, version-1))
	}
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, version-1); err != nil {
			return err
		}
		return db.AdvanceDataVersionForArchive(t.Context(), tx, version, false)
	}))
	assert.Equal(t, version-1, d.GetSessionDataVersion(t.Context(), string(parser.AgentFreebuff)))
	assert.Equal(t, version, d.GetSessionDataVersion(t.Context(), string(parser.AgentClaude)))
}

func TestAntigravityCLIImplicitPlaceholderUpgradeScope(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(212))
	d := coretest.Open(t)
	ctx := t.Context()
	path := "/conversations.db"

	rows := []struct {
		id           string
		agent        parser.AgentType
		messageCount int
		wantVersion  int
	}{
		{"antigravity-cli:implicit-empty", parser.AgentAntigravityCLI, 0, 211},
		{"remote-a~antigravity-cli:implicit-empty", parser.AgentAntigravityCLI, 0, 211},
		{"antigravity-cli:implicit-real", parser.AgentAntigravityCLI, 1, db.DataVersion},
		{"remote-a~antigravity-cli:implicit-real", parser.AgentAntigravityCLI, 1, db.DataVersion},
		{"antigravity-cli:conv-1", parser.AgentAntigravityCLI, 0, db.DataVersion},
		{"codex:unrelated", parser.AgentCodex, 1, db.DataVersion},
	}
	for _, row := range rows {
		coretest.InsertSession(t, d, row.id, "example", func(s *db.Session) {
			s.Agent = string(row.agent)
			s.FilePath = &path
			s.MessageCount = row.messageCount
		})
		require.NoError(t, d.SetSessionDataVersion(ctx, row.id, 211))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		return db.WriteUserVersion(ctx, tx, 211)
	}))
	require.NoError(t, d.SetDataVersion(ctx))
	_, err := d.SettleUnaffectedSource(ctx, parser.AgentAntigravityCLI, path)
	require.NoError(t, err)
	for _, row := range rows {
		assert.Equal(t, row.wantVersion, d.GetSessionDataVersion(ctx, row.id), row.id)
	}
}

func TestAntigravityClearedInputUpgradeScope(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(296))
	ctx := t.Context()
	d := coretest.Open(t)
	path := "/conversations/session.db"
	rows := []struct {
		id      string
		agent   parser.AgentType
		input   string
		reparse bool
	}{
		{"antigravity-cli:cleared", parser.AgentAntigravityCLI, "", true},
		{"remote~antigravity:cleared", parser.AgentAntigravity, "", true},
		{"antigravity-cli:whole", parser.AgentAntigravityCLI, `{"Path":"/w/a.go"}`, false},
		{"codex:cleared", parser.AgentCodex, "", false},
	}
	for _, row := range rows {
		coretest.InsertSession(t, d, row.id, "example", func(s *db.Session) {
			s.Agent = string(row.agent)
			s.FilePath = &path
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, row.id, []db.Message{{
			SessionID: row.id, Role: "assistant", Content: "[Read]", HasToolUse: true,
			ToolCalls: []db.ToolCall{{SessionID: row.id, ToolName: "read_file", Category: "Read", InputJSON: row.input}},
		}}))
		require.NoError(t, d.SetSessionDataVersion(ctx, row.id, 294))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 294) }))
	require.NoError(t, d.SetDataVersion(ctx))
	for _, agent := range []parser.AgentType{parser.AgentAntigravityCLI, parser.AgentAntigravity} {
		_, err := d.SettleUnaffectedSource(ctx, agent, path)
		require.NoError(t, err)
	}
	for _, row := range rows {
		assert.Equal(t, row.reparse, d.GetSessionDataVersion(ctx, row.id) < db.DataVersion, row.id)
	}
}

func TestCommandExitScope(t *testing.T) {
	t.Parallel()
	require.ElementsMatch(t, parser.CodexFormatAgents(), db.ScopedDataVersionProviders(291, 292))
	d := coretest.Open(t)
	query := "SELECT " + db.DataVersionSessionScopes[292] + " FROM (SELECT 'codex' AS agent, ? AS file_path)"
	for input, want := range map[string]bool{
		`{"type":"CommandExecution"}`:      true,
		`{"type":"Command\u0045xecution"}`: true,
		`{"type":"FileChange"}`:            false,
	} {
		path := filepath.Join(t.TempDir(), "session.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
		var matched bool
		require.NoError(t, d.Reader().QueryRow(t.Context(), query, path).Scan(&matched))
		assert.Equal(t, want, matched, input)
	}
}

func TestRewindVersionScope(t *testing.T) {
	d := coretest.Open(t)
	for agent, marker := range map[string]string{"codex": "thread_rolled_back", "gemini": "$rewindTo", "qwen": "rewind"} {
		texts := []string{"ordinary"}
		if agent != "qwen" {
			texts = append(texts, marker)
		}
		for _, text := range texts {
			path := filepath.Join(t.TempDir(), "example.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
			var matched bool
			query := "SELECT " + db.DataVersionSessionScopes[263] + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, agent, path).Scan(&matched))
			assert.Equal(t, agent == "qwen" || text == marker, matched, agent)
		}
	}
}

func TestSettleUnaffectedSource(t *testing.T) {
	const v = db.DataVersion
	for _, tc := range []struct {
		name            string
		from, row, want int
		alsoWide        bool
	}{
		{"unaffected", v - 2, v - 2, v, false},
		{"affected", v - 2, v - 2, v - 2, false},
		{"retry", v - 2, v - 1, v - 1, false},
		{"earlier failure", v - 2, v - 3, v - 3, false},
		{"provider wide", v - 3, v - 3, v - 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes := map[int][]parser.AgentType{v - 1: {}, v: {parser.AgentClaude}}
			if tc.alsoWide {
				scopes[v-2] = []parser.AgentType{parser.AgentClaude}
			}
			t.Cleanup(coretest.InstallDataVersionScopesForTest(scopes))
			t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{v: "id = 'affected'"}))
			d := coretest.Open(t)
			ctx := t.Context()
			path := "/source"
			coretest.InsertSession(t, d, tc.name, "project", func(s *db.Session) { s.Agent = "claude"; s.FilePath = &path })
			require.NoError(t, d.SetSessionDataVersion(ctx, tc.name, tc.row))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, tc.from) }))
			require.NoError(t, d.SetDataVersion(ctx))
			changed, err := d.SettleUnaffectedSource(ctx, parser.AgentClaude, path)
			require.NoError(t, err)
			assert.Equal(t, tc.want == v, changed)
			assert.Equal(t, tc.want, d.GetSessionDataVersion(ctx, tc.name))
		})
	}
}

func TestScopedUpgradeConcurrentEdits(t *testing.T) {
	const from = db.DataVersion - 2
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{from + 1: {}, db.DataVersion: {parser.AgentClaude}}))
	t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{db.DataVersion: "0"}))
	for _, edit := range []string{"restore", "cwd"} {
		t.Run(edit, func(t *testing.T) {
			ctx := t.Context()
			d := coretest.Open(t)
			path := "/shared.jsonl"
			ids := []string{"edited", "other"}
			for _, id := range ids {
				coretest.InsertSession(t, d, id, "project", func(s *db.Session) { s.Agent = "claude"; s.FilePath = &path })
				require.NoError(t, d.SetSessionDataVersion(ctx, id, from))
			}
			if edit == "restore" {
				require.NoError(t, d.SoftDeleteSession(ctx, "edited"))
			}
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, from) }))
			require.NoError(t, d.SetDataVersion(ctx))
			if edit == "restore" {
				_, err := d.RestoreSessionIDs(ctx, "edited")
				require.NoError(t, err)
			} else {
				require.NoError(t, d.UpdateSessionCwd(ctx, "edited", "/new"))
			}
			// The read already returned both IDs before the edit committed.
			changed, err := d.StampUnaffectedSessionsForTest(ctx, ids, from)
			require.NoError(t, err)
			assert.True(t, changed)
			assert.Equal(t, from-1, d.GetSessionDataVersion(ctx, "edited"))
			assert.Equal(t, db.DataVersion, d.GetSessionDataVersion(ctx, "other"))
		})
	}
}

func TestScopedUpgradeRefreshesStartingVersion(t *testing.T) {
	const v = db.DataVersion
	for _, tc := range []struct {
		name        string
		nextUpgrade bool
		want        int
	}{
		{"next upgrade", true, v - 4},
		{"provider disabled during sync", false, v},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{v - 3: {}, v - 2: {parser.AgentClaude}, v - 1: {}, v: {parser.AgentClaude}}))
			t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{v - 2: "0", v: "0"}))
			ctx := t.Context()
			d := coretest.Open(t)
			path := "/source"
			coretest.InsertSession(t, d, "old", "project", func(s *db.Session) { s.Agent = "claude"; s.FilePath = &path })
			require.NoError(t, d.SetSessionDataVersion(ctx, "old", v-4))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := db.WriteUserVersion(ctx, tx, v-4); err != nil {
					return err
				}
				if !tc.nextUpgrade {
					return nil
				}
				return db.AdvanceDataVersion(ctx, tx, v-2)
			}))
			require.NoError(t, d.SetDataVersion(ctx))
			if !tc.nextUpgrade {
				require.NoError(t, d.CompleteScopedUpgrade(ctx))
				require.NoError(t, d.SetDataVersion(ctx))
			}
			changed, err := d.SettleUnaffectedSource(ctx, parser.AgentClaude, path)
			require.NoError(t, err)
			assert.Equal(t, tc.want == v, changed)
			assert.Equal(t, tc.want, d.GetSessionDataVersion(ctx, "old"))
		})
	}
}

func TestTranscriptMayContainInvalidUTF8(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	dir := t.TempDir()

	// Valid 4-byte emoji straddling the 32 KiB read chunk boundary must not
	// trigger a false positive.
	cleanPath := filepath.Join(dir, "clean.jsonl")
	cleanContent := strings.Repeat("a", 32*1024-2) + "😀" + "\n"
	require.NoError(t, os.WriteFile(cleanPath, []byte(cleanContent), 0o644))

	// Valid UTF-16 surrogate pair straddling the 32 KiB chunk boundary must not
	// trigger a false positive either.
	validPairPath := filepath.Join(dir, "valid-pair.jsonl")
	validPairContent := strings.Repeat("a", 32*1024-5) + `\ud83d\ude00` + "\n"
	require.NoError(t, os.WriteFile(validPairPath, []byte(validPairContent), 0o644))

	// Lone UTF-16 surrogate escape straddling the 32 KiB read chunk boundary.
	surrogateBoundaryPath := filepath.Join(dir, "surrogate-boundary.jsonl")
	surrogateContent := strings.Repeat("a", 32*1024-3) + `\ud83d` + "tail\n"
	require.NoError(t, os.WriteFile(surrogateBoundaryPath, []byte(surrogateContent), 0o644))

	// Raw invalid UTF-8 byte.
	rawInvalidPath := filepath.Join(dir, "raw-invalid.jsonl")
	require.NoError(t, os.WriteFile(rawInvalidPath, []byte("{\"text\":\"bad \xff byte\"}\n"), 0o644))

	// Escaped backslash before \ud83d leaves \ude00 as a real lone low surrogate,
	// including when the \\ pair straddles the 32 KiB read chunk boundary.
	escapedThenLonePath := filepath.Join(dir, "escaped-then-lone.jsonl")
	require.NoError(t, os.WriteFile(escapedThenLonePath, []byte(
		strings.Repeat("a", 32*1024-1)+`\\ud83d\ude00`+"\n",
	), 0o644))

	// Escaped backslash before both halves is literal text, not a surrogate.
	escapedLiteralPath := filepath.Join(dir, "escaped-literal.jsonl")
	require.NoError(t, os.WriteFile(escapedLiteralPath, []byte(
		strings.Repeat("a", 32*1024-1)+`\\ud83d\\ude00`+"\n",
	), 0o644))

	// Escaped backslash immediately before a real valid surrogate pair.
	escapedBeforeValidPairPath := filepath.Join(dir, "escaped-before-valid-pair.jsonl")
	require.NoError(t, os.WriteFile(escapedBeforeValidPairPath, []byte(
		strings.Repeat("a", 32*1024-1)+`\\\ud83d\ude00`+"\n",
	), 0o644))

	// Real high surrogate followed by escaped literal \ude00 is a lone high surrogate.
	loneHighBeforeEscapedPath := filepath.Join(dir, "lone-high-before-escaped.jsonl")
	require.NoError(t, os.WriteFile(loneHighBeforeEscapedPath, []byte(
		`{"text":"\ud83d\\ude00"}`+"\n",
	), 0o644))

	// Nested lone surrogate inside JSON-encoded tool arguments (e.g. Codex launch args).
	nestedLoneSurrogatePath := filepath.Join(dir, "nested-lone-surrogate.jsonl")
	require.NoError(t, os.WriteFile(nestedLoneSurrogatePath, []byte(
		`{"type":"function_call","arguments":"{\"cmd\":\"echo \\ud83d\"}"}`+"\n",
	), 0o644))

	// Nested lone surrogate straddling the 32 KiB read chunk boundary.
	nestedBoundaryPath := filepath.Join(dir, "nested-boundary.jsonl")
	require.NoError(t, os.WriteFile(nestedBoundaryPath, []byte(
		strings.Repeat("a", 32*1024-1)+`\\ud83d`+"tail\n",
	), 0o644))

	// Doubly-nested paired surrogate must not trigger a false positive.
	doublyNestedPairPath := filepath.Join(dir, "doubly-nested-pair.jsonl")
	require.NoError(t, os.WriteFile(doublyNestedPairPath, []byte(
		`{"text":"\\\\ud83d\\\\ude00"}`+"\n",
	), 0o644))

	// Long backslash run (18 backslashes) ending right at the 32 KiB chunk
	// boundary followed by a lone surrogate must still be detected.
	longRunLonePath := filepath.Join(dir, "long-run-lone-boundary.jsonl")
	require.NoError(t, os.WriteFile(longRunLonePath, []byte(
		strings.Repeat("a", 32*1024-18)+strings.Repeat(`\`, 18)+`ud83d`+"tail\n",
	), 0o644))

	// Same 18-backslash run at the 32 KiB chunk boundary followed by a properly
	// paired low surrogate at matching escape width (18 & -18 == 2) must not
	// trigger a false positive.
	longRunPairedPath := filepath.Join(dir, "long-run-paired-boundary.jsonl")
	require.NoError(t, os.WriteFile(longRunPairedPath, []byte(
		strings.Repeat("a", 32*1024-18)+strings.Repeat(`\`, 18)+`ud83d\\ude00`+"tail\n",
	), 0o644))

	// Nested lone surrogate encoded via ASCII \u005c escape in Codex tool
	// arguments (decodes to \ud83d inside ShellInputCommands) must be caught.
	nestedU005cLonePath := filepath.Join(dir, "nested-u005c-lone.jsonl")
	require.NoError(t, os.WriteFile(nestedU005cLonePath, []byte(
		`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"echo \u005cud83d\"}"}}`+"\n",
	), 0o644))

	nestedU005cU0075Path := filepath.Join(dir, "nested-u005c-u0075.jsonl")
	require.NoError(t, os.WriteFile(nestedU005cU0075Path, []byte(
		`{"arguments":"{\"cmd\":\"echo \u005c\u0075d83d\"}"}`+"\n",
	), 0o644))

	nestedU005cBoundaryPath := filepath.Join(dir, "nested-u005c-boundary.jsonl")
	require.NoError(t, os.WriteFile(nestedU005cBoundaryPath, []byte(
		strings.Repeat("a", 32*1024-3)+`\u005cud83d`+"tail\n",
	), 0o644))

	doubleNestedU005cPath := filepath.Join(dir, "double-nested-u005c.jsonl")
	require.NoError(t, os.WriteFile(doubleNestedU005cPath, []byte(
		`{"outer":"{\\"cmd\\":\\"echo \\u005cud83d\\"}"}`+"\n",
	), 0o644))

	// Valid surrogate pair encoded via \u005c must not trigger a false positive.
	nestedU005cPairPath := filepath.Join(dir, "nested-u005c-pair.jsonl")
	require.NoError(t, os.WriteFile(nestedU005cPairPath, []byte(
		`{"arguments":"{\"cmd\":\"echo \u005cud83d\u005cude00\"}"}`+"\n",
	), 0o644))

	query := "SELECT " + db.TranscriptMayContainInvalidUTF8() + " FROM (SELECT ? AS agent, ? AS file_path)"
	for _, tc := range []struct {
		name  string
		agent string
		path  string
		want  bool
	}{
		{name: "clean_chunk_boundary_utf8", agent: "claude", path: cleanPath, want: false},
		{name: "valid_surrogate_pair_chunk_boundary", agent: "claude", path: validPairPath, want: false},
		{name: "surrogate_chunk_boundary", agent: "claude", path: surrogateBoundaryPath, want: true},
		{name: "raw_invalid_utf8", agent: "codex", path: rawInvalidPath, want: true},
		{name: "escaped_backslash_before_lone_low_surrogate_chunk_boundary", agent: "pi", path: escapedThenLonePath, want: true},
		{name: "escaped_literal_surrogate_text_chunk_boundary", agent: "pi", path: escapedLiteralPath, want: false},
		{name: "escaped_backslash_before_valid_pair_chunk_boundary", agent: "pi", path: escapedBeforeValidPairPath, want: false},
		{name: "lone_high_before_escaped_literal", agent: "pi", path: loneHighBeforeEscapedPath, want: true},
		{name: "nested_lone_surrogate_in_codex_arguments", agent: "codex", path: nestedLoneSurrogatePath, want: true},
		{name: "nested_lone_surrogate_chunk_boundary", agent: "codex", path: nestedBoundaryPath, want: true},
		{name: "doubly_nested_valid_surrogate_pair", agent: "codex", path: doublyNestedPairPath, want: false},
		{name: "long_backslash_run_lone_surrogate_chunk_boundary", agent: "codex", path: longRunLonePath, want: true},
		{name: "long_backslash_run_paired_surrogate_chunk_boundary", agent: "codex", path: longRunPairedPath, want: false},
		{name: "nested_u005c_lone_surrogate_in_codex_arguments", agent: "codex", path: nestedU005cLonePath, want: true},
		{name: "nested_u005c_u0075_lone_surrogate", agent: "codex", path: nestedU005cU0075Path, want: true},
		{name: "nested_u005c_lone_surrogate_chunk_boundary", agent: "codex", path: nestedU005cBoundaryPath, want: true},
		{name: "double_nested_u005c_lone_surrogate", agent: "codex", path: doubleNestedU005cPath, want: true},
		{name: "nested_u005c_valid_surrogate_pair", agent: "codex", path: nestedU005cPairPath, want: false},
		{name: "non_plain_sqlite_source", agent: "opencode", path: filepath.Join(dir, "opencode.db#ses_1"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got bool
			require.NoError(t, d.Reader().QueryRowContext(ctx, query, tc.agent, tc.path).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}
