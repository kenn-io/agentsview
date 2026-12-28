//go:build !darwin && !linux && !windows

package parser

import "os"

func CodexIndexChangeTimeForFile(_ *os.File, _ os.FileInfo) (int64, bool) {
	return 0, false
}

func CodexIndexChangeTime(_ string, info os.FileInfo) (int64, bool) {
	return CodexIndexChangeTimeForFile(nil, info)
}
