package frictiondb

import (
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/friction"
)

func TestFrictionErrorGroupsLatestPosition(t *testing.T) {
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
			coretest.InsertSession(t, archive.DB, "s1", "project")
			key := friction.ErrorGroupKey("claude", "Bash", "tool_result", "build failed")
			var findings []db.FrictionFinding
			for ordinal := range 3 {
				message := coretest.AsstMsg("s1", ordinal, "build")
				message.ToolCalls = []db.ToolCall{{ToolName: "Bash", Category: "Bash"}}
				if ordinal == 2 {
					message.ToolCalls = append(message.ToolCalls, db.ToolCall{ToolName: "Bash", Category: "Bash"})
				}
				coretest.InsertMessages(t, archive.DB, message)
				for call := range message.ToolCalls {
					findings = append(findings, db.FrictionFinding{SessionID: "s1", Kind: "error", Detector: "error", MessageOrdinal: new(ordinal), CallIndex: new(call), ToolName: "Bash", Title: "build error", Fingerprint: "fl1:build", ErrorGroupKey: &key, OccurredAt: tc.times[len(findings)], Seq: len(findings)})
				}
			}
			require.NoError(t, coretest.ReplaceSessionFriction(t.Context(), archive.DB, "s1", findings, friction.RulesVersion, db.FrictionHash(findings, friction.RulesVersion)))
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
	archive, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	coretest.InsertSession(t, archive, "old", "project")
	coretest.InsertMessages(t, archive, coretest.UserMsg("old", 0, "run the build"))
	findings := coretest.FrictionFixture("old")
	const oldVersion = "friction-v2"
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, archive, "old", findings, oldVersion, db.FrictionHash(findings, oldVersion)))
	require.NoError(t, archive.Close())
	coretest.ExecRawSQLite(t, path, "ALTER TABLE friction_findings DROP COLUMN error_group_key")

	readCore, err := db.OpenReadOnly(ctx, path)
	read := New(readCore)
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
	n, err := rebuilddb.New(copied.DB).CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	upgraded, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	for _, d := range []*Friction{copied, New(upgraded)} {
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
	coretest.InsertSession(t, archive.DB, "s1", "project")
	message := coretest.AsstMsg("s1", 0, "build")
	message.ToolCalls = []db.ToolCall{{ToolName: "Bash", Category: "Bash"}}
	coretest.InsertMessages(t, archive.DB, message)
	key := friction.ErrorGroupKey("claude", "Bash", "tool_result", "a build failed")
	valid := db.FrictionFinding{
		SessionID: "s1", Kind: "error", Detector: "error", MessageOrdinal: new(0), CallIndex: new(0),
		ToolName: "Bash", Text: "a build failed", Title: "build error", Fingerprint: "fl1:build", ErrorGroupKey: &key,
	}
	duplicate, missing := valid, valid
	duplicate.Seq, missing.Seq = 1, 2
	missing.CallIndex = new(1)
	findings := []db.FrictionFinding{valid, duplicate, missing}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, archive.DB, "s1", findings,
		friction.RulesVersion, db.FrictionHash(findings, friction.RulesVersion)))

	// An unchanged orphan copy preserves the versioned grouping key as well as
	// the legacy finding; duplicate and orphaned positions never count.
	restored := testDB(t)
	_, err := rebuilddb.New(restored.DB).CopyOrphanedDataFrom(ctx, archive.Path())
	require.NoError(t, err)
	for _, d := range []*Friction{archive, restored} {
		got, err := d.FrictionErrorGroups(ctx, "", 100)
		require.NoError(t, err)
		assert.Equal(t, []FrictionErrorGroup{{
			GroupKey: key, ToolName: "Bash", Title: "build error", OccurrenceCount: 1, SessionCount: 1,
			SessionID: "s1", MessageOrdinal: 0, CallIndex: 0,
		}}, got)
	}
}
