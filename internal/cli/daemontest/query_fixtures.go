package daemontest

import (
	"testing"
)

func RegisterSQLiteWritableDaemonRuntime(t *testing.T, dataDir string) {
	t.Helper()
	RegisterSQLiteDaemonRuntimeWithEngine(t, dataDir, true)
}
