package httputil

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

// ParseRetryAfter reads a Retry-After header in either the delay-seconds or
// HTTP-date form, returning zero for absent or unparseable values.
// Delays that exceed the range of time.Duration saturate at its maximum.
func ParseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds > maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		// ParseInt can report overflow before reading a malformed suffix.
		digits := strings.TrimPrefix(value, "+")
		if seconds > 0 && strings.TrimLeft(digits, "0123456789") == "" {
			return time.Duration(math.MaxInt64)
		}
		return 0
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

// IsTransientStatus reports whether a request may succeed if retried.
// A 501 means the route is unimplemented, so retrying the request cannot help.
func IsTransientStatus(status int) bool {
	return status != http.StatusNotImplemented && (status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests || status >= 500)
}
