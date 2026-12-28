package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func TestT3PromptImagesResyncAmbiguousMatch(t *testing.T) {
	t.Parallel()
	msg := parser.ParsedMessage{Role: parser.RoleUser, SourceUUID: "same", Content: "Look\n[Attached image \"image.png\" is saved at: /attachments/image.png]"}
	saved := db.Message{Role: string(parser.RoleUser), SourceUUID: "same", Timestamp: timeutil.Format(msg.Timestamp), Content: "![image](data:image/png;base64,AAEC)\n\nLook"}
	match, _ := matchingT3Message([]db.Message{saved}, msg)
	require.NotNil(t, match)
	match, _ = matchingT3Message([]db.Message{saved, saved}, msg)
	assert.Nil(t, match)
}
