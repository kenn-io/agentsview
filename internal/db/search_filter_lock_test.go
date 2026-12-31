package db

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
)

func TestQuotedQueriesShareSyntaxCheckWithVirtualTime(t *testing.T) {
	FTSSyntaxDB() // its connection goroutine must start outside the bubble
	const query = `"one" OR "two"`
	var stop atomic.Bool
	var outside sync.WaitGroup
	for range 4 {
		outside.Go(func() {
			for !stop.Load() {
				PrepareFTSQuery(query)
			}
		})
	}
	defer outside.Wait()
	defer stop.Store(true)
	synctest.Test(t, func(t *testing.T) {
		for range 200 {
			assert.Equal(t, query, PrepareFTSQuery(query))
		}
	})
}
