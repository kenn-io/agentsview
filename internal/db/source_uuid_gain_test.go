package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestTranscriptMessagesGainSourceIDs(t *testing.T) {
	withID := func(id string) func(*db.Message) {
		return func(m *db.Message) { m.SourceUUID = id }
	}
	stored := []db.Message{
		coretest.DiffTestMsg("s", 0, "user", "question"),
		coretest.DiffTestMsg("s", 1, "assistant", "answer"),
	}
	tests := []struct {
		name     string
		stored   []db.Message
		incoming []db.Message
		want     bool
	}{
		{
			name:   "rows gain unique ids",
			stored: stored,
			incoming: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("u-1")),
				coretest.DiffTestMsg("s", 1, "assistant", "answer", withID("a-1")),
			},
			want: true,
		},
		{
			name:     "nothing gained",
			stored:   stored,
			incoming: stored,
			want:     false,
		},
		{
			name:   "shared id cannot identify either row",
			stored: stored,
			incoming: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("m-1")),
				coretest.DiffTestMsg("s", 1, "assistant", "answer", withID("m-1")),
			},
			want: false,
		},
		{
			name:   "content changed",
			stored: stored,
			incoming: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("u-1")),
				coretest.DiffTestMsg("s", 1, "assistant", "longer answer", withID("a-1")),
			},
			want: false,
		},
		{
			name: "stored id replaced",
			stored: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("old")),
			},
			incoming: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("new")),
			},
			want: false,
		},
		{
			name:   "row appended",
			stored: stored,
			incoming: []db.Message{
				coretest.DiffTestMsg("s", 0, "user", "question", withID("u-1")),
				coretest.DiffTestMsg("s", 1, "assistant", "answer", withID("a-1")),
				coretest.DiffTestMsg("s", 2, "user", "next", withID("u-2")),
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, db.TranscriptMessagesGainSourceIDsForTest(tt.stored, tt.incoming))
		})
	}
}
