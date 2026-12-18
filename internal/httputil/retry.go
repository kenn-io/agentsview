package httputil

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	ErrMissingRetryAfter = errors.New("missing Retry-After header")
	ErrInvalidRetryAfter = errors.New("invalid Retry-After header")
	ErrRetryAfterRange   = errors.New("Retry-After delay exceeds time.Duration")
)

// ParseRetryAfter reads a delay in seconds or an HTTP date. Zero seconds
// and dates in the past are valid and require no additional wait.
func ParseRetryAfter(value string) (time.Duration, error) {
	if value == "" {
		return 0, ErrMissingRetryAfter
	}
	// Validate all digits first. ParseUint can overflow before an invalid suffix.
	if strings.TrimLeft(value, "0123456789") == "" {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > math.MaxInt64/uint64(time.Second) {
			return 0, ErrRetryAfterRange
		}
		return time.Duration(seconds) * time.Second, nil
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, ErrInvalidRetryAfter
	}
	now := time.Now()
	if when.After(now.Add(math.MaxInt64)) {
		return 0, ErrRetryAfterRange
	}
	return max(0, when.Sub(now)), nil
}

// IsTransientStatus reports whether a request may succeed if retried.
// A 501 means the route is unimplemented, so retrying the request cannot help.
func IsTransientStatus(status int) bool {
	return status != http.StatusNotImplemented && (status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests || status >= 500)
}
