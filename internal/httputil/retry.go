package httputil

import "net/http"

// IsTransientStatus reports whether a request may succeed if retried.
// A 501 means the route is unimplemented, so retrying the request cannot help.
func IsTransientStatus(status int) bool {
	return status != http.StatusNotImplemented && (status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests || status >= 500)
}
