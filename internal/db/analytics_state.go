package db

import (
	"context"
	"errors"

	"go.kenn.io/agentsview/internal/kept"
)

// analyticsState holds analytics results in memory between requests.
type analyticsState struct {
	activityMemo      activityCandidateMemo
	activityKept      kept.Memo[activityKept]
	analyticsKept     kept.Reads[any]
	dashboardFlights  kept.Flights[dashboardPartsResult]
	dashboardMemo     dashboardPartsMemo
	sessionStatsFacts *sessionStatsFactsMemo
	frustrationMemo   FrustrationMarkerMemo
	prewarmZones      prewarmZones
}

// followArchive keeps results only while the archive they came from is open.
func (db *DB) followArchive() {
	if !db.ReadOnly() {
		db.activityKept = newActivityKeptMemo()
		db.sessionStatsFacts = newSessionStatsFactsMemo()
		db.analyticsKept.Hold = db.holdFill
	}
	db.Follow(Follower{
		SwapReader: func(swap func()) {
			db.activityKept.DeleteSlots(func(string) bool { return true })
			db.analyticsKept.Clear()
			db.activityMemo.swap(func() {
				db.frustrationMemo.Swap(func() { db.sessionStatsFacts.Swap(swap) })
			})
		},
		PricingChanged: db.invalidateSessionStatsFacts,
		CancelHeld:     db.analyticsKept.CancelHeld,
		Stop: func(ctx context.Context) error {
			return errors.Join(db.analyticsKept.Stop(ctx), db.dashboardFlights.Stop(ctx))
		},
	})
}
