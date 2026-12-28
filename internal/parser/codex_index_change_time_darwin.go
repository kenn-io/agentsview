//go:build darwin

package parser

import (
	"os"
	"syscall"
)

func CodexIndexChangeTimeForFile(_ *os.File, info os.FileInfo) (int64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Ctimespec.Sec*1_000_000_000 + stat.Ctimespec.Nsec, true
}

func CodexIndexChangeTime(_ string, info os.FileInfo) (int64, bool) {
	return CodexIndexChangeTimeForFile(nil, info)
}
