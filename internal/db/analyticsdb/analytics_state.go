package analyticsdb

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// analyticsState holds analytics results in memory between requests.
type analyticsState struct {
	toolsSaveMu       sync.Mutex
	toolsSaveRevision atomic.Uint64
	activityMemo      activityCandidateMemo
	activityKept      kept.Memo[activityKept]
	analyticsKept     kept.Reads[any]
	dashboardFlights  kept.Flights[dashboardPartsResult]
	dashboardMemo     dashboardPartsMemo
	sessionStatsFacts *sessionStatsFactsMemo
	frustrationMemo   db.FrustrationMarkerMemo
	prewarmZones      prewarmZones
}

// followArchive keeps results only while the archive they came from is open.
func (store *Analytics) followArchive() {
	if !store.ReadOnly() {
		store.activityKept = newActivityKeptMemo()
		store.sessionStatsFacts = newSessionStatsFactsMemo()
		store.analyticsKept.Hold = store.HoldFill
	}
	store.Follow(db.Follower{
		SwapReader: func(swap func()) {
			store.activityKept.DeleteSlots(func(string) bool { return true })
			store.analyticsKept.Clear()
			store.activityMemo.swap(func() {
				store.frustrationMemo.Swap(func() { store.sessionStatsFacts.Swap(swap) })
			})
		},
		PricingChanged: store.invalidateSessionStatsFacts,
		CancelHeld:     store.analyticsKept.CancelHeld,
		Stop: func(ctx context.Context) error {
			return errors.Join(store.analyticsKept.Stop(ctx), store.dashboardFlights.Stop(ctx))
		},
	})
}
