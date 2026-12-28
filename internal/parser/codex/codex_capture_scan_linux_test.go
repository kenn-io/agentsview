package codex

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexRawCaptureReadsChildMetadataOnce(t *testing.T) {
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly))
	writeRevertRollout(t, root, revertThread, parent)
	path := writeRevertRollout(t, root, revertOther,
		testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarlyS1, map[string]any{
			"forked_from_id": revertThread,
			"history_base":   map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)},
		}))
	p, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := p.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: path})
	require.NoError(t, err)
	require.True(t, found)

	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	// Include closes so separate opens can't coalesce in the event queue.
	_, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_CLOSE_NOWRITE)
	require.NoError(t, err)
	plan, err := p.(parser.RawCaptureProvider).PlanRawCapture(t.Context(), source)
	require.NoError(t, err)
	require.Len(t, plan.Entries, 2)

	var events [4096]byte
	n, err := unix.Read(fd, events[:])
	require.NoError(t, err)
	opens := 0
	for offset := 0; offset < n; {
		require.GreaterOrEqual(t, n-offset, unix.SizeofInotifyEvent)
		mask := binary.NativeEndian.Uint32(events[offset+4 : offset+8])
		require.Zero(t, mask&unix.IN_Q_OVERFLOW)
		if mask&unix.IN_OPEN != 0 {
			opens++
		}
		nameLen := int(binary.NativeEndian.Uint32(events[offset+12 : offset+16]))
		offset += unix.SizeofInotifyEvent + nameLen
	}
	require.Equal(t, 1, opens, "capture should share the child's lineage and usage-base scan")
}
