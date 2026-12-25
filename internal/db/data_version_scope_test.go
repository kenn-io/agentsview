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
	codexIndex := parser.CodexSessionIndexPath(codexTranscript)
	require.NoError(t, os.WriteFile(codexIndex, []byte(`{"id":"session","title":"sidecar-only-marker"}`), 0o600))
	codexRunTranscript := filepath.Join(root, ".codex-run-v1-test", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(codexRunTranscript), 0o700))
	require.NoError(t, os.WriteFile(codexRunTranscript, []byte(`{"message":"ordinary"}`), 0o600))
	codexRunMetadata := filepath.Join(root, ".codex-run-v1-test", parser.CodexRunMetadataFilename)
	require.NoError(t, os.WriteFile(codexRunMetadata, []byte(`{"label":"run-label-only-marker"}`), 0o600))
	d := testDB(t)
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
			query := "SELECT " + transcriptContains(tc.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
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
				query := "SELECT " + transcriptContains(check.text) + " FROM (SELECT ? AS agent, ? AS file_path)"
				require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(agent), file).Scan(&got))
				assert.Equal(t, check.want, got)
			}
		})
	}
	var got bool
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT "+transcriptContains("absent")+" FROM (SELECT 'codex' AS agent, NULL AS file_path)").Scan(&got))
	assert.True(t, got)
}

func TestTranscriptContainsEscapedDependencies(t *testing.T) {
	root := t.TempDir()
	d := testDB(t)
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
			query := "SELECT " + transcriptContains("missing-marker") + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, string(tc.agent), path).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCompactionUpgradeScope(t *testing.T) {
	providers := ScopedDataVersionProviders(256, 257)
	assert.Contains(t, providers, parser.AgentKimiWork)
	assert.Contains(t, providers, parser.AgentIcodemate)
}

func TestScopedDataVersionProviders(t *testing.T) {
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent}, ScopedDataVersionProviders(263, 264))
	assert.ElementsMatch(t, parser.CodexFormatAgents(), ScopedDataVersionProviders(265, 266))
	assert.ElementsMatch(t, parser.CodexFormatAgents(), ScopedDataVersionProviders(269, 270))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, ScopedDataVersionProviders(196, 197))
	assert.Contains(t, ScopedDataVersionProviders(197, 198), parser.AgentInterpreter, "every provider on the Codex parser reparses launched runs")
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex}, ScopedDataVersionProviders(201, 202))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}, ScopedDataVersionProviders(202, 203))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}, ScopedDataVersionProviders(205, 206))
	assert.Empty(t, ScopedDataVersionProviders(206, 207))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI}, ScopedDataVersionProviders(211, 212))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentAntigravityCLI}, ScopedDataVersionProviders(212, 213))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentAntigravityCLI}, ScopedDataVersionProvidersForArchive(212, 213, false))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI}, ScopedDataVersionProvidersForArchive(212, 213, true))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI}, ScopedDataVersionProviders(213, 214))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate}, ScopedDataVersionProviders(214, 215))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate}, ScopedDataVersionProviders(216, 217))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent}, ScopedDataVersionProviders(217, 218))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, ScopedDataVersionProviders(218, 219))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter}, ScopedDataVersionProviders(219, 220))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, ScopedDataVersionProviders(220, 221))
	assert.Equal(t, []parser.AgentType{parser.AgentFx}, ScopedDataVersionProviders(221, 222))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, ScopedDataVersionProviders(222, 223))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude}, ScopedDataVersionProviders(223, 224))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCrush, parser.AgentDevin, parser.AgentAntigravityCLI, parser.AgentGrok}, ScopedDataVersionProviders(224, 225))
	assert.Equal(t, []parser.AgentType{parser.AgentGrok}, ScopedDataVersionProviders(225, 226))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentGrok}, ScopedDataVersionProviders(226, 227))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter}, ScopedDataVersionProviders(227, 228))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI}, ScopedDataVersionProviders(228, 229))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent}, ScopedDataVersionProviders(229, 230))
	assert.Equal(t, []parser.AgentType{parser.AgentPi}, ScopedDataVersionProviders(237, 238))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCopilot, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf}, ScopedDataVersionProviders(254, 255))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCline, parser.AgentGoose, parser.AgentForge, parser.AgentRooCode, parser.AgentZCode, parser.AgentKiloLegacy, parser.AgentQwen, parser.AgentCopilot}, ScopedDataVersionProviders(278, 279))
	assert.Equal(t, []parser.AgentType{parser.AgentQwen}, ScopedDataVersionProviders(279, 280))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentFx}, ScopedDataVersionProviders(220, 222))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI, parser.AgentClaude, parser.AgentCodex}, ScopedDataVersionProviders(232, 233))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentKimi, parser.AgentKimiWork}, ScopedDataVersionProviders(241, 242))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentKimi, parser.AgentKimiWork}, ScopedDataVersionProviders(258, 259))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentGemini, parser.AgentQwen}, ScopedDataVersionProviders(244, 245))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentGemini, parser.AgentQwen}, ScopedDataVersionProviders(271, 272))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, ScopedDataVersionProviders(272, 273))
	assert.Equal(t, []parser.AgentType{parser.AgentQwenPaw}, ScopedDataVersionProviders(277, 278))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentCrush, parser.AgentDeepSeekHarness}, ScopedDataVersionProviders(281, 282))
	assert.ElementsMatch(t, []parser.AgentType{
		parser.AgentQwen, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent,
		parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentGemini, parser.AgentGptme, parser.AgentKiro, parser.AgentOpenHands,
	}, ScopedDataVersionProviders(243, 244))
	assert.Equal(t, []parser.AgentType{parser.AgentWorkBuddy}, ScopedDataVersionProviders(249, 250))
	assert.Equal(t, []parser.AgentType{parser.AgentCline}, ScopedDataVersionProviders(259, 260))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentKimi, parser.AgentKimiWork, parser.AgentCline}, ScopedDataVersionProviders(257, 260))
	assert.Equal(t, []parser.AgentType{parser.AgentGptme}, ScopedDataVersionProviders(261, 262))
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

func TestScopedUpgradeFromOldestVersion(t *testing.T) {
	t.Parallel()
	oldest := dataVersion - 1
	for oldest > 0 && ScopedDataVersionProviders(oldest-1, dataVersion) != nil {
		oldest--
	}
	d := testDB(t)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := writeUserVersion(t.Context(), tx, oldest); err != nil {
			return err
		}
		return advanceDataVersion(t.Context(), tx, dataVersion)
	}), "upgrading from version %d", oldest)
}

func TestCommitLinkUpgradeScope(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

func TestFoldedSearchCompatibilityVersion(t *testing.T) {
	t.Parallel()
	// Older binaries lack the function the folded search triggers call.
	providers := ScopedDataVersionProviders(282, 283)
	require.NotNil(t, providers)
	require.Empty(t, providers)
}

func TestFoldedSearchUpgradeReparsesOnlyChangedProviders(t *testing.T) {
	providers := ScopedDataVersionProviders(272, CurrentDataVersion())
	require.NotNil(t, providers, "an upgrade from 272 must not rebuild every provider")
	for _, agent := range []parser.AgentType{parser.AgentQwen, parser.AgentCrush, parser.AgentDeepSeekHarness} {
		assert.Contains(t, providers, agent)
	}
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "folded search upgrade")
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return writeUserVersion(t.Context(), tx, 272)
	}))
	require.NoError(t, d.Close())

	reopened, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assert.False(t, reopened.NeedsResync())
}

func TestUsageKeyCompatibilityVersion(t *testing.T) {
	const legacyVersion = 204
	// Later scoped versions reparse nothing, so no scope entry decides the result.
	t.Cleanup(EmptyDataVersionScopesAfterForTest(legacyVersion))
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "usage key compatibility")
	insertSession(t, d, "complete", "project", func(s *Session) { s.Agent = "gemini" })
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "complete", legacyVersion))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return writeUserVersion(t.Context(), tx, legacyVersion)
	}))
	require.NoError(t, d.Close())

	reopened, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var version int
	require.NoError(t, reopened.getWriter().QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	assert.Greater(t, version, legacyVersion, "usage key storage changes require a data version bump")
	assert.False(t, reopened.NeedsResync())
	assert.Equal(t, version, reopened.GetSessionDataVersion(t.Context(), "complete"))
}

func TestEmptyScopeUpgradeKeepsEarlierPendingMarker(t *testing.T) {
	ctx := t.Context()
	// An earlier scoped upgrade still waits for its full sync pass. A version
	// that reparses nothing must not clear that marker, or the earlier
	// upgrade's sources are never reparsed.
	const previous = dataVersion - 1
	t.Cleanup(InstallDataVersionScopesForTest(map[int][]parser.AgentType{dataVersion: {}}))
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "empty scope upgrade")
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, previous); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO stats(key, value) VALUES (?, ?)", scopedUpgradePendingKey, previous)
		return err
	}))
	require.NoError(t, d.Close())
	reopened, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var pending int
	require.NoError(t, reopened.getReader().QueryRow(ctx, "SELECT value FROM stats WHERE key = ?", scopedUpgradePendingKey).Scan(&pending))
	assert.Equal(t, previous, pending)
}

func TestDialogueUpgradeReparsesClassifiedProviders(t *testing.T) {
	// The version before preserving classification, even after later upgrades.
	const completedVersion = 145
	// Isolate the dialogue upgrade. Version 261 reparses Vibe for shell exit codes.
	t.Cleanup(EmptyDataVersionScopesAfterForTest(146))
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
	require.NoError(t, validateDataVersionScopes(dataVersionUsageOnlyProviders),
		"declared usage-only parser upgrades must stay within the scoped-upgrade rules")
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestAntigravityCLIImplicitPlaceholderUpgradeScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	rows := []struct {
		id           string
		agent        parser.AgentType
		messageCount int
		wantVersion  int
	}{
		{"antigravity-cli:implicit-empty", parser.AgentAntigravityCLI, 0, 211},
		{"remote-a~antigravity-cli:implicit-empty", parser.AgentAntigravityCLI, 0, 211},
		{"antigravity-cli:implicit-real", parser.AgentAntigravityCLI, 1, 212},
		{"remote-a~antigravity-cli:implicit-real", parser.AgentAntigravityCLI, 1, 212},
		{"antigravity-cli:conv-1", parser.AgentAntigravityCLI, 0, 212},
		{"codex:unrelated", parser.AgentCodex, 1, 212},
	}
	for _, row := range rows {
		insertSession(t, d, row.id, "example", func(s *Session) {
			s.Agent = string(row.agent)
			s.MessageCount = row.messageCount
		})
		require.NoError(t, d.SetSessionDataVersion(ctx, row.id, 211))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 211); err != nil {
			return err
		}
		return advanceDataVersionForArchive(ctx, tx, 212, false)
	}))
	for _, row := range rows {
		assert.Equal(t, row.wantVersion, d.GetSessionDataVersion(ctx, row.id), row.id)
	}
}

func TestRepositoryTouchReadOnlyUpgradeScope(t *testing.T) {
	for _, usageOnly := range []bool{false, true} {
		t.Run("usageOnly="+strconv.FormatBool(usageOnly), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			agents := []parser.AgentType{
				parser.AgentClaude,
				parser.AgentCodex,
				parser.AgentAntigravityCLI,
				parser.AgentCursor,
			}
			for _, agent := range agents {
				id := string(agent)
				insertSession(t, d, id, "example", func(s *Session) { s.Agent = id })
				require.NoError(t, d.SetSessionDataVersion(ctx, id, 212))
			}
			skips := map[string]int64{
				"path?agent=claude":          1,
				"path?agent=codex":           1,
				"path?agent=antigravity-cli": 1,
				"path?agent=cursor":          1,
			}
			require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := writeUserVersion(ctx, tx, 212); err != nil {
					return err
				}
				return advanceDataVersionForArchive(ctx, tx, 213, usageOnly)
			}))
			gotSkips, err := d.LoadSkippedFiles(ctx)
			require.NoError(t, err)
			assert.NotContains(t, gotSkips, "path?agent=codex")
			assert.NotContains(t, gotSkips, "path?agent=antigravity-cli")
			assert.Contains(t, gotSkips, "path?agent=cursor")
			if usageOnly {
				assert.NotContains(t, gotSkips, "path?agent=claude")
				assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentClaude)))
			} else {
				assert.Contains(t, gotSkips, "path?agent=claude")
				assert.Equal(t, 213, d.GetSessionDataVersion(ctx, string(parser.AgentClaude)))
			}
			assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentCodex)))
			assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentAntigravityCLI)))
			assert.Equal(t, 213, d.GetSessionDataVersion(ctx, string(parser.AgentCursor)))
		})
	}
}

func TestRewindVersionScope(t *testing.T) {
	d := testDB(t)
	for agent, marker := range map[string]string{"codex": "thread_rolled_back", "gemini": "$rewindTo", "qwen": "rewind"} {
		texts := []string{"ordinary"}
		if agent != "qwen" {
			texts = append(texts, marker)
		}
		for _, text := range texts {
			path := filepath.Join(t.TempDir(), "example.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
			var matched bool
			query := "SELECT " + dataVersionSessionScopes[263] + " FROM (SELECT ? AS agent, ? AS file_path)"
			require.NoError(t, d.Reader().QueryRow(t.Context(), query, agent, path).Scan(&matched))
			assert.Equal(t, agent == "qwen" || text == marker, matched, agent)
		}
	}
}
