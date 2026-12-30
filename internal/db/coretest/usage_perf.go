package coretest

import "time"

func Round(d time.Duration) string {
	return d.Round(time.Millisecond).String()
}
