//go:build windows

package service_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

// Resolving probes the directory for a Git root. On a network share or a
// device path that probe makes Windows contact another host or device, so
// resolution must refuse those paths before it touches the file system.
func TestResolveProjectRefusesPathsOffLocalDrives(t *testing.T) {
	svc := service.NewDirectBackend(dbtest.OpenTestDB(t), nil)
	for _, cwd := range []string{
		`\\203.0.113.10\share\repo`,
		`\\?\UNC\203.0.113.10\share\repo`,
		`\\?\C:\repo`,
		`\\.\C:\repo`,
	} {
		_, err := service.ResolveProject(t.Context(), svc, cwd)
		var filterErr *service.ProjectFilterError
		require.ErrorAs(t, err, &filterErr, cwd)
	}

	_, err := service.ResolveProject(t.Context(), svc, t.TempDir())
	require.NoError(t, err)
}
