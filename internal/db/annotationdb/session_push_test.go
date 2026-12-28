package annotationdb

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestSessionPushCreatesAndRetryPreservesCuration(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	receipt, write := coretest.SessionPushFixture("snapshot")
	started := "2026-08-10T10:00:00Z"
	write.Session.StartedAt = &started
	write.Messages = []db.Message{coretest.TestImageMessage("snapshot")}
	write.Messages[0].Content = "first snapshot"
	write.Session.UserMessageCount = 0
	write.Messages[0].Timestamp = started
	write.Messages[0].Model = "model"
	filter := usagedb.UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	dUsage := usagedb.New(d.DB)
	usage, err := dUsage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Zero(t, usage.Totals.InputTokens)
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	require.True(t, created)
	usage, err = dUsage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 10, usage.Totals.InputTokens)
	coretest.RequireSessionPushReceipt(t, d.DB, "snapshot")
	messages, err := d.GetAllMessages(ctx, "snapshot")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "first snapshot", messages[0].Content)
	require.NoError(t, d.RenameSession(ctx, "snapshot", coretest.Ptr("local title")))
	_, err = d.StarSession(ctx, "snapshot")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "snapshot", messages[0].ID, coretest.Ptr("local note"))
	require.NoError(t, err)
	before, err := d.GetSessionFull(ctx, "snapshot")
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", before.Machine)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesOffload)
	created, err = d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	assert.False(t, created)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	after, err := d.GetSessionFull(ctx, "snapshot")
	require.NoError(t, err)
	assert.Equal(t, before, after, "retry must not touch any session metadata")
	afterMessages, err := d.GetAllMessages(ctx, "snapshot")
	require.NoError(t, err)
	assert.Equal(t, messages, afterMessages, "retry must preserve message IDs")
	pins, err := d.ListPinnedMessages(ctx, "snapshot", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, coretest.Ptr("local note"), pins[0].Note)
	stars, err := d.ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	assert.Contains(t, stars, "snapshot")
}
