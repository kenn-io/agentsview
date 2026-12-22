package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/friction"
)

func TestFrictionErrorGroupsLatestPosition(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 7, 8, 3, 20, 43, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		times         []*time.Time
		ordinal, call int
	}{
		{"equal", []*time.Time{&at, &at, &at, &at}, 2, 1},
		{"missing", []*time.Time{nil, nil, nil, nil}, 2, 1},
		{"distinct", []*time.Time{new(at.Add(time.Second)), &at, &at, &at}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := testDB(t)
			insertSession(t, archive, "s1", "project")
			key := friction.ErrorGroupKey("claude", "Bash", "tool_result", "build failed")
			var findings []FrictionFinding
			for ordinal := range 3 {
				message := asstMsg("s1", ordinal, "build")
				message.ToolCalls = []ToolCall{{ToolName: "Bash", Category: "Bash"}}
				if ordinal == 2 {
					message.ToolCalls = append(message.ToolCalls, ToolCall{ToolName: "Bash", Category: "Bash"})
				}
				insertMessages(t, archive, message)
				for call := range message.ToolCalls {
					findings = append(findings, FrictionFinding{SessionID: "s1", Kind: "error", Detector: "error", MessageOrdinal: new(ordinal), CallIndex: new(call), ToolName: "Bash", Title: "build error", Fingerprint: "fl1:build", ErrorGroupKey: &key, OccurredAt: tc.times[len(findings)], Seq: len(findings)})
				}
			}
			require.NoError(t, archive.replaceSessionFriction(t.Context(), "s1", findings, friction.RulesVersion, FrictionHash(findings, friction.RulesVersion)))
			for _, filter := range []string{"", "s1"} {
				got, err := archive.FrictionErrorGroups(t.Context(), filter, 100)
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, 4, got[0].OccurrenceCount)
				assert.Equal(t, tc.ordinal, got[0].MessageOrdinal)
				assert.Equal(t, tc.call, got[0].CallIndex)
			}
		})
	}
}

func TestOldReadOnlyArchiveCanStillListFriction(t *testing.T) {
	t.Parallel()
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
		assert.Empty(t, got, "the copied finding stays pending until backfill")
		gotFindings, err := d.SessionFrictionFindings(ctx, "old")
		require.NoError(t, err)
		require.Len(t, gotFindings, len(findings))
		assert.Nil(t, gotFindings[0].ErrorGroupKey)
		assert.Equal(t, legacy[0].Fingerprint, gotFindings[0].Fingerprint)
	}
}

func TestFrictionErrorGroupsCountOnlyLiveCallCoordinates(t *testing.T) {
	t.Parallel()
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
		assert.Equal(t, []FrictionErrorGroup{{
			GroupKey: key, ToolName: "Bash", Title: "build error", OccurrenceCount: 1, SessionCount: 1,
			SessionID: "s1", MessageOrdinal: 0, CallIndex: 0,
		}}, got)
	}
}
