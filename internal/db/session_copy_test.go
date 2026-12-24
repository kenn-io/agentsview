package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSessionYieldsToLongerCopyOfSameFile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, incoming, stored string
		messages, version      int
		want                   bool
	}{
		{"other folder", "/backup/a.jsonl", "/live/a.jsonl", 8, dataVersion, true},
		{"Windows folders", `C:\backup\a.jsonl`, `D:\live\a.jsonl`, 8, dataVersion, true},
		{"remote Windows folders", `host:C:\backup\a.jsonl`, "/live/a.jsonl", 8, dataVersion, true},
		{"same file", "/live/a.jsonl", "/live/a.jsonl", 8, dataVersion, false},
		{"other name", "/live/a.jsonl.zst", "/live/a.jsonl", 8, dataVersion, false},
		{"database member", "/backup/crush.db#s1", "/live/crush.db#s1", 8, dataVersion, false},
		{"not longer", "/backup/a.jsonl", "/live/a.jsonl", 4, dataVersion, false},
		{"other parser version", "/backup/a.jsonl", "/live/a.jsonl", 8, dataVersion - 1, false},
	} {
		s := Session{MessageCount: 4, FilePath: &tt.incoming}
		assert.False(t, s.YieldsTo(tt.stored, tt.messages, tt.version), "%s without the intent", tt.name)
		s.KeepLongerCopy()
		assert.Equal(t, tt.want, s.YieldsTo(tt.stored, tt.messages, tt.version), tt.name)
	}
}
