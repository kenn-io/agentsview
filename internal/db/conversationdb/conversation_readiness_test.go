package conversationdb

import (
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestVisibleExportChecksPendingBackfillOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)

	recorder := &coretest.ReadinessConnector{
		Dsn: db.MakeDSN(d.Path(), true),
		Match: func(_ string, args []driver.NamedValue) bool {
			return len(args) == 1 && args[0].Value == db.ConversationVisibleBackfillPendingKey
		},
	}
	reader := sql.OpenDB(recorder)
	original := d.SwapReaderForTest(reader)
	t.Cleanup(func() {
		d.SwapReaderForTest(original)
		assert.NoError(t, reader.Close())
	})
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, recorder.Reads.Load())
}
