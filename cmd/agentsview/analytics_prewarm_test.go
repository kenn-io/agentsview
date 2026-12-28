package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/server"
)

// prewarmProbe runs the prewarm loop in a synctest bubble and records when each
// pass starts, relative to the start of the loop.
type prewarmProbe struct {
	broadcaster *server.Broadcaster
	zoneWakes   chan struct{}
	day         atomic.Value
	passTime    time.Duration
	failures    atomic.Int32
	starts      []time.Duration
}

func startPrewarmProbe(t *testing.T, passTime time.Duration) *prewarmProbe {
	t.Helper()
	p := &prewarmProbe{broadcaster: server.NewBroadcaster(0), zoneWakes: make(chan struct{}), passTime: passTime}
	p.day.Store("monday")
	begin := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAnalyticsPrewarm(ctx, func(context.Context) error {
			p.starts = append(p.starts, time.Since(begin))
			time.Sleep(p.passTime) //nolint:kennlint // sleeptest: every caller runs the probe in a synctest bubble
			if p.failures.Add(-1) >= 0 {
				return errors.New("archive busy")
			}
			return nil
		}, func() string { return p.day.Load().(string) }, p.broadcaster, p.zoneWakes)
	}()
	t.Cleanup(func() { cancel(); <-done })
	synctest.Wait()
	return p
}

// write emits one sync event every 5 seconds for d.
func (p *prewarmProbe) write(d time.Duration) {
	for range d / (5 * time.Second) {
		p.broadcaster.Emit("sync")
		synctest.Sleep(5 * time.Second)
	}
}

func TestAnalyticsPrewarmWaitsForWritesToSettle(t *testing.T) {
	t.Parallel()
	const s, m = time.Second, time.Minute
	tests := []struct {
		name     string
		passTime time.Duration
		run      func(p *prewarmProbe)
		want     []time.Duration
	}{
		{"no change, no pass", 0, func(p *prewarmProbe) {
			synctest.Sleep(3 * time.Hour)
		}, []time.Duration{0}},
		{"one pass after a burst", 0, func(p *prewarmProbe) {
			p.write(5 * m)
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 4*m + 55*s + 2*m}},
		{"steady writes", 0, func(p *prewarmProbe) {
			p.write(25 * m)
		}, []time.Duration{0, 10 * m, 20 * m}},
		{"change during a pass", 30 * s, func(p *prewarmProbe) {
			synctest.Sleep(10 * s)
			p.broadcaster.Emit("sync")
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 30*s + 2*m}},
		{"failed pass", 0, func(p *prewarmProbe) {
			p.failures.Store(1)
			p.broadcaster.Emit("sync")
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 2 * m, 4 * m}},
		{"new timezone", 0, func(p *prewarmProbe) {
			synctest.Sleep(m)
			p.zoneWakes <- struct{}{}
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, m}},
		{"new day", 0, func(p *prewarmProbe) {
			synctest.Sleep(14 * m)
			p.day.Store("tuesday")
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 15*m + s}},
		{"quarter hour before writes settle", 0, func(p *prewarmProbe) {
			synctest.Sleep(14 * m)
			p.broadcaster.Emit("sync")
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 16 * m}},
		{"new day while an agent writes", 0, func(p *prewarmProbe) {
			synctest.Sleep(15*m + s/2)
			p.day.Store("tuesday")
			p.broadcaster.Emit("sync")
			synctest.Sleep(time.Hour)
		}, []time.Duration{0, 15*m + s/2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p := startPrewarmProbe(t, tc.passTime)
				tc.run(p)
				synctest.Wait()
				assert.Equal(t, tc.want, p.starts)
			})
		})
	}
}
