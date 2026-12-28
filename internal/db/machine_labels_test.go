package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveMachineFilter(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	d := coretest.Open(t)
	ctx := t.Context()
	localArchive := coretest.Open(t)
	require.NoError(t, localArchive.UpsertSession(ctx, db.Session{ID: "local-session", Machine: "local", Project: "project", Agent: "claude"}))

	for _, id := range []string{"id-a", "id-b", "legacy-host", id, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: id, Project: "project", Machine: id, Agent: "claude"}))
	}
	for key, value := range map[string]string{
		db.MachineLabelKeyPrefix + "id-a":            "A",
		db.MachineLabelKeyPrefix + "id-b":            "B",
		db.MachineLabelKeyPrefix + "id-comma":        "A,B",
		db.MachineAliasKeyPrefix + "old-owner":       "id-a",
		db.MachineAliasKeyPrefix + "empty-alias":     "empty-target",
		db.MachineLabelKeyPrefix + "id-alias-list":   "old-owner,id-b",
		db.MachineLabelKeyPrefix + "hex-comma-owner": id + ", Workstation",
		db.MachineLabelKeyPrefix + "id-shadow":       "id-a",
		db.MachineLabelKeyPrefix + "id-alias":        "old-owner",
		db.MachineLabelKeyPrefix + "old-owner":       "A",
		db.MachineLabelKeyPrefix + "label-owner":     id,
		db.MachineLabelKeyPrefix + "hex-label-owner": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		db.MachineLabelKeyPrefix + "padded-owner":    "  Padded workstation \t",
		db.MachineLabelKeyPrefix + "uppercase-owner": "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
		db.ArtifactLocalInstallationStateKeyForTest:  "id-a",
	} {
		require.NoError(t, d.SetSyncState(ctx, key, value))
	}
	require.NoError(t, d.SetSyncState(ctx, db.MachineAliasKeyPrefix+"CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC", "id-a"))
	for _, tt := range []struct {
		input, want string
		store       db.MachineStore
	}{
		{id, id, d},
		{"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", d},
		{"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", d},
		{"CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC", "id-a", d},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", d},
		// An installation ID without stored sessions stays an exact selector.
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", d},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb,id-a", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb,id-a", d},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb,legacy-host", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb,legacy-host", d},
		{" Padded workstation ", "padded-owner", d},
		{"", "", d},
		{" \t ", "", d},
		{"A", "id-a", d},
		{"id-a", "id-a", d},
		{"old-owner", "id-a", d},
		{"empty-alias", "empty-target", d},
		{"local", "id-a", d},
		{"legacy-host", "legacy-host", d},
		{" id-a, id-b ,old-owner ", "id-a,id-b,id-a", d},
		{"A,B", "id-comma", d},
		{id + ", Workstation", "hex-comma-owner", d},
		{"old-owner,id-b", "id-a,id-b", d},
		{"local", "local", localArchive},
	} {
		t.Run(tt.input, func(t *testing.T) {
			got, err := db.ResolveMachineFilter(ctx, tt.store, tt.input)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("ambiguous label", func(t *testing.T) {
		d := coretest.Open(t)
		require.NoError(t, d.SetSyncState(ctx, db.MachineLabelKeyPrefix+"id-comma", "A,B"))
		require.NoError(t, d.SetSyncState(ctx, db.MachineLabelKeyPrefix+"id-duplicate", "A,B"))
		_, err := db.ResolveMachineFilter(ctx, d, "A,B")
		var filterError *db.MachineFilterError
		require.ErrorAs(t, err, &filterError)
		assert.Equal(t, []string{"id-comma", "id-duplicate"}, filterError.Candidates)
		assert.EqualError(t, err, `ambiguous machine "A,B"; matching IDs: id-comma, id-duplicate; known machines: A,B`)
	})
	t.Run("unknown selectors", func(t *testing.T) {
		for _, input := range []string{"missing", "a"} {
			t.Run(input, func(t *testing.T) {
				_, err := db.ResolveMachineFilter(ctx, d, input)
				var filterError *db.MachineFilterError
				require.ErrorAs(t, err, &filterError)
				assert.Equal(t, input, filterError.Value)
				assert.Equal(t, []string{
					"  Padded workstation \t",
					id,
					id + ", Workstation",
					"A",
					"A,B",
					"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
					"B",
					"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
					"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"empty-target",
					"id-a",
					"legacy-host",
					"old-owner",
					"old-owner,id-b",
				}, filterError.Known)
			})
		}
	})
	t.Run("unknown list members", func(t *testing.T) {
		for _, input := range []string{"id-a,id-gone", "old-owner,id-gone", "id-gone,missing", id + ",missing", id + ",A", ", ,"} {
			_, err := db.ResolveMachineFilter(ctx, d, input)
			var filterError *db.MachineFilterError
			require.ErrorAs(t, err, &filterError)
			assert.Empty(t, filterError.Candidates)
			assert.Contains(t, err.Error(), "unknown machine")
			assert.Contains(t, err.Error(), "comma-separated filters take machine IDs or aliases")
			assert.Contains(t, filterError.Known, "A")
		}
	})
}

func TestMatchingMachineIDsFindsQuotedAndTrashedIDs(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, id := range []string{"id-b", "id'quoted"} {
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: id, Machine: id, Project: "project", Agent: "claude", ParentSessionID: new("missing-parent")}))
	}
	require.NoError(t, d.SoftDeleteSession(t.Context(), "id-b"))
	ids, err := d.GetMatchingMachineIDs(t.Context(), []string{"id-b", "id'quoted", "missing"})
	require.NoError(t, err)
	assert.Equal(t, []string{"id'quoted", "id-b"}, ids)
}
