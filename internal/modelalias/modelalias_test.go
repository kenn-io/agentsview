package modelalias

import (
	"encoding/json/v2"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertPrivateMode checks the owner-only mode the writer requests.
// Windows ignores POSIX mode bits and reports 0666, so the check is
// meaningful only on the platforms that honor them.
func assertPrivateMode(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestLoadMissingFileYieldsEmptyTable(t *testing.T) {
	table := Load(t.TempDir())

	require.NotNil(t, table)
	assert.True(t, table.IsEmpty())
	assert.Empty(t, table.Resolve("m-7e20df6765"))
}

func TestLoadMalformedFileLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := "{not json"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

	table := Load(dir)

	assert.True(t, table.IsEmpty(),
		"a malformed file disables aliases for this run")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, raw, string(data),
		"the malformed file is left exactly as the operator left it")
}

func TestResolveBlankAndUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	raw := `{"version":1,"models":{"m-blank":"","m-named":"z-ai/glm-5.3-flash"}}`
	require.NoError(t, os.WriteFile(AliasesPath(dir), []byte(raw), 0o600))

	table := Load(dir)

	assert.Empty(t, table.Resolve("m-blank"),
		"a key the operator left blank resolves to no name")
	assert.Empty(t, table.Resolve("m-unknown"))
	assert.Empty(t, table.Resolve("   "))
}

func TestResolveTrimsWhitespace(t *testing.T) {
	dir := t.TempDir()
	raw := `{"version":1,"models":{" m-22ff70c712 ":"  Name With Spaces  "}}`
	require.NoError(t, os.WriteFile(AliasesPath(dir), []byte(raw), 0o600))

	table := Load(dir)

	assert.Equal(t, "Name With Spaces", table.Resolve("  m-22ff70c712  "),
		"a hand-edited file with stray spaces still resolves")
}

func TestFlushPreservesOperatorNames(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := `{"version":1,"models":{"m-named":"operator-name","m-blank":""}}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

	table := Load(dir)
	table.Record("m-new")
	require.NoError(t, table.Flush(dir))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"operator-name"`,
		"the operator's name is preserved byte-for-byte")
	assert.Contains(t, string(data), `"m-blank": ""`,
		"an intentionally blank name survives the rewrite")
	assert.Contains(t, string(data), `"m-new": ""`,
		"a newly seen key is appended blank")
}

func TestFlushRefusesUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := `{"version":1,"models":{"m-operator":"operator-name"}}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	require.NoError(t, os.Chmod(path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		// Windows ignores the mode bits, and root bypasses them; without a
		// real read failure this case cannot distinguish the guard.
		t.Skip("the test user can still read a mode-000 file")
	}

	table := Load(dir)
	table.Record("m-new")
	require.Error(t, table.Flush(dir),
		"a read failure must not be treated as a missing file")

	require.NoError(t, os.Chmod(path, 0o600))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, raw, string(data),
		"the file that could not be read is left exactly as it was")
}

func TestFlushTrimsKeysAlreadyInTheFile(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := `{"version":1,"models":{" m-spaced ":"spaced-name"}}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

	table := Load(dir)
	table.Record("m-spaced")
	require.NoError(t, table.Flush(dir))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), "m-spaced"),
		"a padded key and its trimmed form are one entry, not two")
	assert.Equal(t, "spaced-name", Load(dir).Resolve("m-spaced"),
		"the operator's name survives the rewrite")
}

func TestFlushSkipsRewriteWithoutGrowth(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := `{"version":1,"models":{"m-present":"name"}}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

	table := Load(dir)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, table.Flush(dir))

	info2, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime(), info2.ModTime(),
		"a flush that adds nothing must not rewrite the file")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, raw, string(data))
}

func TestFlushKeepsDeletedKeysDeleted(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	raw := `{"version":1,"models":{"m-keep":"name","m-drop":"name2"}}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

	table := Load(dir)
	// Operator deletes a key between Load and Flush.
	require.NoError(t, os.WriteFile(path,
		[]byte(`{"version":1,"models":{"m-keep":"name"}}`), 0o600))
	table.Record("m-fresh")
	require.NoError(t, table.Flush(dir))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "m-drop",
		"a key the operator deleted is not resurrected")
	assert.Contains(t, string(data), "m-fresh")
}

func TestFlushResurrectsKeyMetAgain(t *testing.T) {
	dir := t.TempDir()
	path := AliasesPath(dir)
	require.NoError(t, os.WriteFile(path,
		[]byte(`{"version":1,"models":{"m-x":"name"}}`), 0o600))

	table := Load(dir)
	require.NoError(t, os.WriteFile(path,
		[]byte(`{"version":1,"models":{}}`), 0o600))
	table.Record("m-x")
	require.NoError(t, table.Flush(dir))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"m-x": ""`,
		"a key met again this run reappears blank")
}

func TestFlushAtomicWriteLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	table := Load(dir)
	table.Record("m-new")
	require.NoError(t, table.Flush(dir))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.Contains(t, []string{AliasesFileName, AliasesFileName + aliasesLockSuffix},
			entry.Name(), "no staging file is left behind")
	}
	data, err := os.ReadFile(AliasesPath(dir))
	require.NoError(t, err)
	var shape fileShape
	require.NoError(t, json.Unmarshal(data, &shape),
		"the published file is complete and parseable")

	assertPrivateMode(t, AliasesPath(dir))
}

func TestSerializedTableContainsOnlyKeysAndNames(t *testing.T) {
	dir := t.TempDir()
	table := Load(dir)
	table.Record("m-new")
	require.NoError(t, table.Flush(dir))

	data, err := os.ReadFile(AliasesPath(dir))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"version"`,
		"the envelope carries a version field")
	assert.NotContains(t, string(data), "session")
	assert.NotContains(t, string(data), "project")
	assert.NotContains(t, string(data), "path")

	var top map[string]any
	require.NoError(t, json.Unmarshal(data, &top))
	for key := range top {
		assert.Contains(t, []string{"version", "models"}, key,
			"no private data leaks into the file")
	}
}

func TestResolveOnNilTableIsEmpty(t *testing.T) {
	var table *Table

	assert.True(t, table.IsEmpty())
	assert.Empty(t, table.Resolve("m-7e20df6765"))
}

func TestWriteRoundTripsThroughLoad(t *testing.T) {
	dir := t.TempDir()
	table := Load(dir)
	table.Merge(map[string]string{
		"m-7e20df6765": "z-ai/glm-5.3-flash",
		"m-9a7e098cc1": "upstage/solar-pro4",
	})

	require.NoError(t, table.Write(AliasesPath(dir)))

	reloaded := Load(dir)
	assert.Equal(t, "z-ai/glm-5.3-flash", reloaded.Resolve("m-7e20df6765"))
	assert.Equal(t, "upstage/solar-pro4", reloaded.Resolve("m-9a7e098cc1"))

	assertPrivateMode(t, AliasesPath(dir))
}

// TestReloadAppliesNewNamesAndKeepsRecordedKeys pins the in-place reload a
// long-lived server uses. Replacing the table instead would drop keys recorded
// by a parser that still holds the old table.
func TestReloadAppliesNewNamesAndKeepsRecordedKeys(t *testing.T) {
	dir := t.TempDir()
	table := Load(dir)
	table.Record("m-recorded")
	table.Record("m-unlisted")

	operator := Load(dir)
	operator.Merge(map[string]string{
		"m-recorded": "z-ai/glm-5.3-flash",
	})
	require.NoError(t, operator.Write(AliasesPath(dir)))

	require.NoError(t, table.Reload(dir))

	assert.Equal(t, "z-ai/glm-5.3-flash", table.Resolve("m-recorded"),
		"the operator's newer name applies without a restart")
	require.NoError(t, table.Flush(dir))
	data, err := os.ReadFile(AliasesPath(dir))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"m-recorded": "z-ai/glm-5.3-flash"`,
		"a key recorded before the reload keeps the operator's name")
	assert.Contains(t, string(data), `"m-unlisted": ""`,
		"a key only this table recorded survives the reload for the flush")
}

func TestReloadMissingFileClearsDeletedNames(t *testing.T) {
	dir := t.TempDir()
	table := Load(dir)
	table.Merge(map[string]string{"m-gone": "old/name"})
	require.NoError(t, table.Write(AliasesPath(dir)))

	require.NoError(t, os.Remove(AliasesPath(dir)))
	require.NoError(t, table.Reload(dir))

	assert.Empty(t, table.Resolve("m-gone"),
		"a name the operator removed is not resurrected by the reload")
}

func TestMergeKeepsExistingEntries(t *testing.T) {
	table := Load(t.TempDir())

	added := table.Merge(map[string]string{
		"m-7e20df6765": "z-ai/glm-5.3-flash",
		"m-9a7e098cc1": "upstage/solar-pro4",
	})
	require.Equal(t, 2, added)

	added = table.Merge(map[string]string{
		"m-7e20df6765": "operator-curated-name",
		"m-00032eaeec": "mimo/mimo-v2.5",
	})

	assert.Equal(t, 1, added)
	assert.Equal(t, "z-ai/glm-5.3-flash", table.Resolve("m-7e20df6765"))
	assert.Equal(t, "mimo/mimo-v2.5", table.Resolve("m-00032eaeec"))
}
