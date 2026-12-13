//go:build windows

package testutil

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// PrivateTempDir creates a temporary directory whose files inherit a private ACL.
func PrivateTempDir(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(tb, err)
	sd, err := windows.SecurityDescriptorFromString(
		"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	require.NoError(tb, err)
	dacl, _, err := sd.DACL()
	require.NoError(tb, err)
	require.NoError(tb, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil))
	runtime.KeepAlive(sd)
	return dir
}
