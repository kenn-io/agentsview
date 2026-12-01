package vector

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStampSearchEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		states   []string
		endpoint string
		err      error
		calls    int
	}{
		{name: "empty"},
		{name: "inactive", states: []string{"retired"}},
		{name: "active", states: []string{"retired", "active"}, endpoint: "https://example.com/v1", calls: 1},
		{name: "unknown", states: []string{"active"}, err: errors.New("unknown"), calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gens := make([]GenerationInfo, len(tc.states))
			for i, state := range tc.states {
				gens[i].State = state
			}
			calls := 0
			StampSearchEndpoint(t.Context(), gens, func(context.Context) (string, error) {
				calls++
				return tc.endpoint, tc.err
			})
			assert.Equal(t, tc.calls, calls)
			for _, gen := range gens {
				if gen.State == "active" && tc.err == nil {
					assert.Equal(t, tc.endpoint, gen.SearchEndpoint)
				} else {
					assert.Empty(t, gen.SearchEndpoint)
				}
			}
		})
	}
}
