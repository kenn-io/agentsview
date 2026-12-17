package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestModelSourceNativeConversionAndDiff(t *testing.T) {
	t.Parallel()
	rows := toDBMessages(pendingWrite{
		sess: parser.ParsedSession{ID: "sync-session"},
		msgs: []parser.ParsedMessage{
			{
				Ordinal:     0,
				Role:        parser.RoleAssistant,
				Content:     "answer",
				Model:       "model-test",
				ModelSource: "entry",
			},
			{
				Ordinal: 1,
				Role:    parser.RoleUser,
				Content: "question",
			},
		},
	}, nil)
	require.Len(t, rows, 2)
	assert.Equal(t, "entry", rows[0].ModelSource)
	assert.Empty(t, rows[1].ModelSource)

	changed := rows[0]
	changed.ModelSource = "inherited"
	assert.NotEqual(t, messageTokenFingerprintTwin(rows),
		messageTokenFingerprintTwin([]db.Message{changed, rows[1]}),
	)
	assert.Equal(t, `model_source "entry" -> "inherited"`,
		messageMetadataDiff(rows[0], changed))
}
