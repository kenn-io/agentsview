package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestResolveRecordedPathLiteralTilde(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/repo/~/.config/app", db.ResolveRecordedPath("~/.config/app", "/repo"))
	assert.Equal(t, "c:/repo/~/.config/app", db.ResolveRecordedPath("~/.config/app", "C:/repo"))
}
