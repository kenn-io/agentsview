package coretest

import (
	"sync/atomic"
	"testing"

	"go.kenn.io/agentsview/internal/db"
)

func ObserveReadAhead(t *testing.T) *atomic.Int64 {
	t.Helper()
	var rows atomic.Int64
	previousFinished, previousStarted := db.ReadAheadFinished, db.ReadAheadStarted
	db.ReadAheadFinished = func(n int64) { rows.Add(n) }
	t.Cleanup(func() { db.ReadAheadFinished, db.ReadAheadStarted = previousFinished, previousStarted })
	return &rows
}
