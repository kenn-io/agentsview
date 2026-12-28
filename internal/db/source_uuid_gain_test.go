package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTranscriptMessagesGainSourceIDs(t *testing.T) {
	withID := func(id string) func(*Message) {
		return func(m *Message) { m.SourceUUID = id }
	}
	stored := []Message{
		diffTestMsg("s", 0, "user", "question"),
		diffTestMsg("s", 1, "assistant", "answer"),
	}
	tests := []struct {
		name     string
		stored   []Message
		incoming []Message
		want     bool
	}{
		{
			name:   "rows gain unique ids",
			stored: stored,
			incoming: []Message{
				diffTestMsg("s", 0, "user", "question", withID("u-1")),
				diffTestMsg("s", 1, "assistant", "answer", withID("a-1")),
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
			incoming: []Message{
				diffTestMsg("s", 0, "user", "question", withID("m-1")),
				diffTestMsg("s", 1, "assistant", "answer", withID("m-1")),
			},
			want: false,
		},
		{
			name:   "content changed",
			stored: stored,
			incoming: []Message{
				diffTestMsg("s", 0, "user", "question", withID("u-1")),
				diffTestMsg("s", 1, "assistant", "longer answer", withID("a-1")),
			},
			want: false,
		},
		{
			name: "stored id replaced",
			stored: []Message{
				diffTestMsg("s", 0, "user", "question", withID("old")),
			},
			incoming: []Message{
				diffTestMsg("s", 0, "user", "question", withID("new")),
			},
			want: false,
		},
		{
			name:   "row appended",
			stored: stored,
			incoming: []Message{
				diffTestMsg("s", 0, "user", "question", withID("u-1")),
				diffTestMsg("s", 1, "assistant", "answer", withID("a-1")),
				diffTestMsg("s", 2, "user", "next", withID("u-2")),
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, transcriptMessagesGainSourceIDs(tt.stored, tt.incoming))
		})
	}
}
