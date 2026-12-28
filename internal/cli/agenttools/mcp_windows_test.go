//go:build windows

package agenttools

import "testing"

func TestMCPDaemonServiceReusesVerifiedLegacyDaemonAtOriginalPath(t *testing.T) {
	testMCPDaemonServiceReusesVerifiedDaemon(t, true)
}
