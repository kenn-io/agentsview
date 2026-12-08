package db

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/friction"
)

func TestOldReadOnlyArchiveCanStillListFriction(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	archive, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	insertSession(t, archive, "old", "project")
	insertMessages(t, archive, userMsg("old", 0, "run the build"))
	findings := frictionFixture("old")
	const oldVersion = "friction-v2"
	require.NoError(t, archive.replaceSessionFriction(ctx, "old", findings, oldVersion, FrictionHash(findings, oldVersion)))
	require.NoError(t, archive.Close())
	execRawSQLite(t, path, "ALTER TABLE friction_findings DROP COLUMN error_group_key")

	read, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = read.Close() })
	_, err = read.FrictionErrorGroups(ctx, "", 100)
	require.ErrorIs(t, err, ErrFrictionGroupsUnavailable)
	legacy, _, err := read.ListFrictionFindings(ctx, FrictionFindingFilter{Fingerprint: findings[0].Fingerprint})
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	assert.Equal(t, findings[0].Text, legacy[0].Text)
	require.NoError(t, read.Close())

	// Rebuilding from a source that predates the key preserves its finding and
	// leaves it pending. Opening the source for writes also migrates in place.
	copied := testDB(t)
	n, err := copied.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	upgraded, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	for _, d := range []*DB{copied, upgraded} {
		got, err := d.FrictionErrorGroups(ctx, "", 100)
		require.NoError(t, err)
		assert.Equal(t, 1, got.PendingSessions)
		assert.Empty(t, got.Groups)
		gotFindings, err := d.SessionFrictionFindings(ctx, "old")
		require.NoError(t, err)
		require.Len(t, gotFindings, len(findings))
		assert.Nil(t, gotFindings[0].ErrorGroupKey)
		assert.Equal(t, legacy[0].Fingerprint, gotFindings[0].Fingerprint)
	}
}

func TestFrictionErrorGroupsCountOnlyLiveCallCoordinates(t *testing.T) {
	ctx := t.Context()
	archive := testDB(t)
	insertSession(t, archive, "s1", "project")
	message := asstMsg("s1", 0, "build")
	message.ToolCalls = []ToolCall{{ToolName: "Bash", Category: "Bash"}}
	insertMessages(t, archive, message)
	key := friction.ErrorGroupKey("claude", "Bash", "tool_result", "a build failed")
	valid := FrictionFinding{
		SessionID: "s1", Kind: "error", Detector: "error", MessageOrdinal: new(0), CallIndex: new(0),
		ToolName: "Bash", Text: "a build failed", Title: "build error", Fingerprint: "fl1:build", ErrorGroupKey: &key,
	}
	duplicate, missing := valid, valid
	duplicate.Seq, missing.Seq = 1, 2
	missing.CallIndex = new(1)
	findings := []FrictionFinding{valid, duplicate, missing}
	require.NoError(t, archive.replaceSessionFriction(ctx, "s1", findings,
		friction.RulesVersion, FrictionHash(findings, friction.RulesVersion)))

	// An unchanged orphan copy preserves the versioned grouping key as well as
	// the legacy finding; duplicate and orphaned positions never count.
	restored := testDB(t)
	_, err := restored.CopyOrphanedDataFrom(ctx, archive.Path())
	require.NoError(t, err)
	for _, d := range []*DB{archive, restored} {
		got, err := d.FrictionErrorGroups(ctx, "", 100)
		require.NoError(t, err)
		assert.Zero(t, got.PendingSessions)
		require.Len(t, got.Groups, 1)
		assert.Equal(t, FrictionErrorGroup{
			GroupKey: key, ToolName: "Bash", Title: "build error", OccurrenceCount: 1, SessionCount: 1,
			References: []FrictionErrorRef{{SessionID: "s1", MessageOrdinal: 0, CallIndex: 0}},
		}, got.Groups[0])
	}
}
