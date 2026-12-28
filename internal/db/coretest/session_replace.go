package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TrashedSessionIDs(t *testing.T, d *db.DB) []string {
	t.Helper()
	trashed, err := d.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	var ids []string
	for _, s := range trashed {
		ids = append(ids, s.ID)
	}
	return ids
}
