package db

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStoredSourcePathHintScopesContainDirectoryAndMemberBranches(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "archive")
	memberScope := []StoredSourcePathHintScope{{
		Path: filepath.Join(root, "state.db"), IncludeVirtualMembers: true,
	}}
	directoryScope := []StoredSourcePathHintScope{{Path: root}}

	assert.True(t, StoredSourcePathHintScopesContain(root, directoryScope))
	assert.True(t, StoredSourcePathHintScopesContain(
		filepath.Join(root, "sessions", "a.jsonl"), directoryScope,
	))
	assert.False(t, StoredSourcePathHintScopesContain(
		filepath.Join(filepath.Dir(root), "sibling", "a.jsonl"), directoryScope,
	))
	assert.False(t, StoredSourcePathHintScopesContain(root+"suffix", directoryScope),
		"a sibling sharing the root as a string prefix is outside the scope")

	member := filepath.Join(root, "state.db") + "#session-1"
	assert.True(t, StoredSourcePathHintScopesContain(member, memberScope))
	assert.False(t, StoredSourcePathHintScopesContain(
		member,
		[]StoredSourcePathHintScope{{Path: filepath.Join(root, "state.db")}},
	), "virtual members of the scope path itself require the provider's declaration")
	assert.False(t, StoredSourcePathHintScopesContain(
		filepath.Join(root, "state.db")+"#nested/session.json", memberScope,
	), "nested member segments belong to other sources")
}

func TestStoredSourcePathHintScopesContainMatchesPlatformCase(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Archive")
	variant := strings.ToUpper(root)
	if variant == root {
		t.Skip("path has no case variant")
	}
	scope := []StoredSourcePathHintScope{{Path: variant}}
	memberScope := []StoredSourcePathHintScope{{
		Path:                  strings.ToUpper(filepath.Join(root, "state.db")),
		IncludeVirtualMembers: true,
	}}
	inRoot := filepath.Join(root, "sessions", "a.jsonl")
	member := filepath.Join(root, "state.db") + "#session-1"

	if runtime.GOOS == "windows" {
		assert.True(t, StoredSourcePathHintScopesContain(inRoot, scope),
			"Windows containment folds case like the filesystem")
		assert.True(t, StoredSourcePathHintScopesContain(member, memberScope),
			"the member container prefix folds like the directory branch")
	} else {
		assert.False(t, StoredSourcePathHintScopesContain(inRoot, scope),
			"case-sensitive filesystems keep byte-exact containment")
		assert.False(t, StoredSourcePathHintScopesContain(member, memberScope))
	}
}
