package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUniqueAnalyticsIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  []string
		want []string
	}{
		{name: "nil", want: []string{}},
		{name: "empty", ids: []string{}, want: []string{}},
		{name: "first-seen order", ids: []string{"b", "a", "b", "", "a", ""}, want: []string{"b", "a", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, UniqueAnalyticsIDs(tc.ids))
		})
	}
}
