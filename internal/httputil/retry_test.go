package httputil

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		value   string
		want    time.Duration
		wantErr error
	}{
		{"2", 2 * time.Second, nil},
		{"120", 2 * time.Minute, nil},
		{"0", 0, nil},
		{"Mon, 02 Jan 2006 15:04:05 GMT", 0, nil},
		{"", 0, ErrMissingRetryAfter},
		{"-3", 0, ErrInvalidRetryAfter},
		{"garbage", 0, ErrInvalidRetryAfter},
		{"9223372036", 9223372036 * time.Second, nil},
		{"9223372037", 0, ErrRetryAfterRange},
		{"18446744074", 0, ErrRetryAfterRange},
		{"99999999999999999999", 0, ErrRetryAfterRange},
		{"99999999999999999999x", 0, ErrInvalidRetryAfter},
		{"-99999999999999999999", 0, ErrInvalidRetryAfter},
		{"Fri, 31 Dec 9999 23:59:59 GMT", 0, ErrRetryAfterRange},
	} {
		got, err := ParseRetryAfter(tt.value)
		require.ErrorIs(t, err, tt.wantErr, tt.value)
		assert.Equal(t, tt.want, got, tt.value)
	}
	future := time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat)
	got, err := ParseRetryAfter(future)
	require.NoError(t, err)
	assert.InDelta(t, 5*time.Second, got, float64(time.Second))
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
