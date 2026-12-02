package apiclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestObserveArchiveFreshnessCallsEachWarningOnce(t *testing.T) {
	var warnings []string
	ctx, stale := TrackArchiveFreshness(t.Context(), func(warning string) { warnings = append(warnings, warning) })
	response := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}}
	response.Header.Set(ArchiveStaleHeader, "true")
	response.Header.Set(NotCollectingHeader, "true")
	ObserveArchiveFreshness(ctx, response)
	assert.Equal(t, []string{ArchiveStaleWarning, NotCollectingWarning}, warnings)
	assert.True(t, stale())
	ObserveArchiveFreshness(ctx, response)
	assert.Len(t, warnings, 2)
}

func TestFormatArchiveWarning(t *testing.T) {
	assert.Equal(t, "Warning: Archive results may be stale.", FormatArchiveWarning(ArchiveStaleWarning))
	assert.Equal(t, "Warning: this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results.", FormatArchiveWarning(NotCollectingWarning))
}
