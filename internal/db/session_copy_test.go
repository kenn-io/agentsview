package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSessionYieldsToLongerCopyOfSameFile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, incoming, stored string
		size                   int64
		want                   bool
	}{
		{"other folder", "/backup/a.jsonl", "/live/a.jsonl", 8, true},
		{"Windows folders", `C:\backup\a.jsonl`, `D:\live\a.jsonl`, 8, true},
		{"remote Windows folders", `host:C:\backup\a.jsonl`, "/live/a.jsonl", 8, true},
		{"same file", "/live/a.jsonl", "/live/a.jsonl", 8, false},
		{"other name", "/live/a.jsonl.zst", "/live/a.jsonl", 8, false},
		{"not longer", "/backup/a.jsonl", "/live/a.jsonl", 4, false},
	} {
		s := Session{FileSize: new(int64(4)), FilePath: &tt.incoming}
		assert.False(t, s.YieldsTo(tt.stored, tt.size), "%s without the intent", tt.name)
		s.KeepLongerCopy()
		assert.Equal(t, tt.want, s.YieldsTo(tt.stored, tt.size), tt.name)
	}
}
