//go:build !windows

package parser

import "os"

func SourceFileIdentityForFile(_ *os.File, info os.FileInfo) (inode, device uint64) {
	return SourceFileIdentity(info)
}

func SourceFileIdentityForPath(_ string, info os.FileInfo) (inode, device uint64) {
	return SourceFileIdentity(info)
}
