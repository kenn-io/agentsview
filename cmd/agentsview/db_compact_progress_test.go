package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
)

type compactTestClock struct{ now time.Time }

func (c *compactTestClock) Now() time.Time { return c.now }

func TestCompactProgressPrinter(t *testing.T) {
	clock := &compactTestClock{now: time.Unix(1_700_000_000, 0)}
	var out bytes.Buffer
	printer := newCompactProgressPrinter(&out, clock.Now)
	printer.Print(rebuilddb.CompactProgress{Phase: "pruning"})
	printer.Print(rebuilddb.CompactProgress{Phase: "paused"})
	clock.now = clock.now.Add(time.Second)
	printer.Print(rebuilddb.CompactProgress{Phase: "building", Bytes: 1 << 30, TotalBytes: 2 << 30})
	printer.Print(rebuilddb.CompactProgress{Phase: "verifying"})
	printer.Print(rebuilddb.CompactProgress{Phase: "checking"})
	printer.Print(rebuilddb.CompactProgress{Phase: "resumed"})
	assert.Equal(t, "[0s] Removing deleted-message records\n[0s] Saving paused\n[1s] Writing compacted copy: 1.0 GB of about 2.0 GB\n[1s] Hashing compacted copy\n[1s] Checking compacted copy integrity\n[1s] Saving resumed\n", out.String())
}
