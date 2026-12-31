package coretest

import (
	"context"
	"sync"
	"sync/atomic"
)

func NewUsageCountdownContext(checks int64) *UsageCountdownContext {
	ctx := &UsageCountdownContext{
		Context: context.Background(), Finished: make(chan struct{}),
	}
	ctx.Remaining.Store(checks)
	return ctx
}

type UsageCountdownContext struct {
	context.Context
	Remaining atomic.Int64
	Finished  chan struct{}
	Cancel    sync.Once
}

func (c *UsageCountdownContext) Done() <-chan struct{} { return c.Finished }

func (c *UsageCountdownContext) Err() error {
	if c.Remaining.Add(-1) < 0 {
		c.Cancel.Do(func() { close(c.Finished) })
		return context.Canceled
	}
	return nil
}
