package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestNormalizeSessionLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want int }{
		{-1, db.DefaultSessionLimit},
		{0, db.DefaultSessionLimit},
		{1, 1},
		{db.MaxSessionLimit, db.MaxSessionLimit},
		{db.MaxSessionLimit + 1, db.DefaultSessionLimit},
	} {
		assert.Equal(t, tc.want, db.NormalizeSessionLimit(tc.input))
	}
}
