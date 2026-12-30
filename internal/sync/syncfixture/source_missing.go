package syncfixture

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// AssertSourceMissingState checks that session is kept as an archived session
// whose source is gone, and is not marked as deleted.
func AssertSourceMissingState(t *testing.T, session *db.Session) {
	t.Helper()

	require.NotNil(t, session)
	assert.Nil(t, session.DeletedAt,
		"missing source material must not put the session in user trash")
	assert.Nil(t, session.DeletionCause,
		"legacy deletion cause must not represent source availability")
	assert.NotNil(t, session.SourceMissingAt)
}
