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
		{"other folder", "/backup/a.jsonl", "/live/a.jsonl", 8, DataVersion, true},
		{"Windows folders", `C:\backup\a.jsonl`, `D:\live\a.jsonl`, 8, DataVersion, true},
		{"remote Windows folders", `host:C:\backup\a.jsonl`, "/live/a.jsonl", 8, DataVersion, true},
		{"same file", "/live/a.jsonl", "/live/a.jsonl", 8, DataVersion, false},
		{"other name", "/live/a.jsonl.zst", "/live/a.jsonl", 8, DataVersion, false},
		{"not longer", "/backup/a.jsonl", "/live/a.jsonl", 4, DataVersion, false},
		{"other parser version", "/backup/a.jsonl", "/live/a.jsonl", 8, DataVersion - 1, false},
	} {
		s := Session{MessageCount: 4, FilePath: &tt.incoming}
		stored := Session{MessageCount: tt.messages, FilePath: &tt.stored, DataVersion: tt.version}
		assert.False(t, s.YieldsTo(stored), "%s without the intent", tt.name)
		s.KeepLongerCopy()
		assert.Equal(t, tt.want, s.YieldsTo(stored), tt.name)
	}
}

func TestSessionYieldsToLaterCopyOfSameFile(t *testing.T) {
	t.Parallel()
	const live, backup = "/live/a.jsonl", "/backup/a.jsonl"
	for _, tt := range []struct {
		name, incoming, stored string
		want                   bool
	}{
		{"stored ends later", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00.5Z", true},
		{"stored ends earlier", "2026-01-01T00:00:00.5Z", "2026-01-01T00:00:00Z", false},
		{"same end", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00.000Z", false},
		{"unknown end", "", "2026-01-01T00:00:00Z", false},
	} {
		s := Session{MessageCount: 4, FilePath: new(backup), EndedAt: &tt.incoming}
		s.KeepLaterCopy()
		assert.Equal(t, tt.want, s.YieldsTo(Session{
			MessageCount: 8, FilePath: new(live), DataVersion: DataVersion, EndedAt: &tt.stored,
		}), tt.name)
	}
}
