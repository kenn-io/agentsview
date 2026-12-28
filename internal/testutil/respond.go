package testutil

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// RespondJSON writes value as the JSON response body of a test server. It is
// safe outside the test goroutine: a value that does not encode marks tb as
// failed. It ignores a write error, because a client under test may
// disconnect before it reads the response.
func RespondJSON(tb testing.TB, w http.ResponseWriter, value any) {
	tb.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		assert.Fail(tb, "encode test response", err.Error())
		return
	}
	_, _ = w.Write(body)
}
