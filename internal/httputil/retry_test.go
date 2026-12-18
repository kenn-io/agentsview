package httputil

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestParseRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  time.Duration
	}{
		{"2", 2 * time.Second}, {"120", 2 * time.Minute}, {"0", 0}, {"-3", 0}, {"", 0}, {"garbage", 0}, {"Mon, 02 Jan 2006 15:04:05 GMT", 0},
	} {
		assert.Equal(t, tt.want, ParseRetryAfter(tt.value), tt.value)
	}
	future := time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat)
	assert.InDelta(t, 5*time.Second, ParseRetryAfter(future), float64(time.Second))
}

func TestParseRetryAfterOverflow(t *testing.T) {
	assert.Equal(t, time.Duration(9223372036)*time.Second, ParseRetryAfter("9223372036"))
	assert.Equal(t, time.Duration(math.MaxInt64), ParseRetryAfter("9223372037"))
	assert.Equal(t, time.Duration(math.MaxInt64), ParseRetryAfter("18446744074"))
	assert.Equal(t, time.Duration(math.MaxInt64), ParseRetryAfter("99999999999999999999"))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("99999999999999999999x"))
	assert.Equal(t, time.Duration(0), ParseRetryAfter("-99999999999999999999"))
}

func TestIsTransientStatus(t *testing.T) {
	for _, tt := range []struct {
		status int
		want   bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusNotImplemented, false},
		{http.StatusBadGateway, true},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			assert.Equal(t, tt.want, IsTransientStatus(tt.status))
		})
	}
}
