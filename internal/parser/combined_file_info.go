package parser

import (
	"os"
	"strings"
	"time"
)

func antigravityCLICombinedFileInfo(
	base os.FileInfo, companions ...string,
) os.FileInfo {
	size := base.Size()
	mtime := base.ModTime().UnixNano()
	for _, p := range companions {
		info, err := os.Stat(p)
		if err != nil || !antigravityCompanionCounts(p, info) {
			continue
		}
		size += info.Size()
		if info.ModTime().UnixNano() > mtime {
			mtime = info.ModTime().UnixNano()
		}
	}
	return fakeFileInfo{
		name:  base.Name(),
		size:  size,
		mtime: mtime,
	}
}

// antigravityCompanionCounts drops a frame-less WAL companion: reading the
// database creates and deletes one, which must not look like a change.
func antigravityCompanionCounts(path string, info os.FileInfo) bool {
	return !strings.HasSuffix(path, "-wal") || SQLiteWALInfoHasFrames(info)
}

type fakeFileInfo struct {
	name  string
	size  int64
	mtime int64
}

func (f fakeFileInfo) Name() string { return f.name }

func (f fakeFileInfo) Size() int64 { return f.size }

func (f fakeFileInfo) Mode() os.FileMode { return 0 }

func (f fakeFileInfo) ModTime() time.Time {
	return time.Unix(0, f.mtime)
}

func (f fakeFileInfo) IsDir() bool { return false }

func (f fakeFileInfo) Sys() any { return nil }
