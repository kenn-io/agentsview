package db

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

func (db *DB) TrendsPartsDisk() {
	db.trendsDiskOnce.Do(func() {
		if db.ReadOnly() || db.UsageOnlyStorage() || db.Path() == "" {
			return
		}
		sum := sha256.Sum256([]byte(db.Path()))
		if db.TrendsDisk.Open("sqlite-trends", hex.EncodeToString(sum[:8]), 128<<20, 256<<20) == nil {
			db.TrendsDisk.Sweep(time.Now())
		}
	})
}

func TrendTimestamp(message, started, created string) (time.Time, string) {
	for _, value := range []string{message, started, created} {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed, value
		}
	}
	return time.Time{}, ""
}
