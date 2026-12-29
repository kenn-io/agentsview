package annotationdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestLegacyPromptPinMatchingWithImages(t *testing.T) {
	imageA := "![image](asset://" + strings.Repeat("a", 64) + ".png)\n\nhello"
	imageB := "![image](asset://" + strings.Repeat("b", 64) + ".png)\n\nhello"
	for _, tc := range []struct {
		name   string
		before []string
		after  []string
		pinned int
		want   int
	}{
		{"same text image inserted first", []string{"hello", imageA}, []string{imageA, "hello"}, 0, 0},
		{"plain after image", []string{"hello", "hello"}, []string{imageA, "hello"}, 1, 1},
		{"plain before image", []string{"hello", "hello"}, []string{"hello", imageA}, 0, 0},
		{"changed count", []string{"hello", "hello"}, []string{imageA}, 1, -1},
		{"changed attachment", []string{imageA}, []string{imageB}, 0, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "session", "project")
			for i, content := range tc.before {
				coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Ordinal: i, Role: "user", Content: content})
			}
			messages, err := d.GetAllMessages(ctx, "session")
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, "session", messages[tc.pinned].ID, new("note"))
			require.NoError(t, err)
			var replacement []db.Message
			for i, content := range tc.after {
				replacement = append(replacement, db.Message{SessionID: "session", Ordinal: i, Role: "user", Content: content})
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "session", replacement))
			pins, err := d.ListPinnedMessages(ctx, "session", "")
			require.NoError(t, err)
			if tc.want < 0 {
				assert.Empty(t, pins)
				return
			}
			require.Len(t, pins, 1)
			assert.Equal(t, tc.want, pins[0].Ordinal)
			assert.Equal(t, new("note"), pins[0].Note)
		})
	}
}
