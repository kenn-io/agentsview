package frictiondb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/friction"
)

func TestUsageOnlyBatchWritesClearExistingFriction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		atomic bool
	}{
		{name: "context batch"},
		{name: "atomic batch", atomic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{
				coretest.MessageCountWrite("session", 4),
			})
			require.NoError(t, err)

			findings := coretest.FrictionFixture("session")
			require.NoError(t, coretest.ReplaceSessionFriction(
				t.Context(), d.DB, "session", findings,
				friction.RulesVersion,
				db.FrictionHash(findings, friction.RulesVersion),
			))
			existingFindings, err := d.SessionFrictionFindings(
				t.Context(), "session",
			)
			require.NoError(t, err)
			require.Len(t, existingFindings, len(findings))
			d.SetArchiveContent(config.ArchiveContentUsage)

			write := coretest.MessageCountWrite("session", 4)
			var result db.SessionBatchResult
			if tc.atomic {
				result, err = d.WriteSessionBatchAtomic(
					t.Context(), []db.SessionBatchWrite{write},
				)
			} else {
				result, err = d.WriteSessionBatchContext(
					t.Context(), []db.SessionBatchWrite{write},
				)
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.WrittenSessions)

			storedFindings, err := d.SessionFrictionFindings(
				t.Context(), "session",
			)
			require.NoError(t, err)
			assert.Empty(t, storedFindings)
			stored, err := d.GetSessionFull(t.Context(), "session")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Zero(t, stored.FrictionCount)
			assert.Equal(t, friction.RulesVersion, stored.FrictionRulesVersion)
			assert.Equal(t,
				db.FrictionHash(nil, friction.RulesVersion),
				stored.FrictionHash,
			)
		})
	}
}
