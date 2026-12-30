package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSQLiteScratchDSNEscapesPortablePaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "posix special characters",
			path: "/tmp/archive #?%/reconcile.db",
			want: "file:/tmp/archive%20%23%3F%25/reconcile.db?_stmt_cache_size=64",
		},
		{
			name: "windows drive",
			path: `C:\Data\archive #?%\reconcile.db`,
			want: "file:/C:/Data/archive%20%23%3F%25/reconcile.db?_stmt_cache_size=64",
		},
		{
			name: "windows UNC",
			path: `\\server\share\archive #%\reconcile.db`,
			want: `\\server\share\archive #%\reconcile.db?_stmt_cache_size=64`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, SqliteScratchDSN(tc.path))
		})
	}
}
