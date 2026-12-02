package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolname"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestToolNames(t *testing.T) {
	for _, profile := range []Profile{ProfileFull, ProfileMemory} {
		t.Run(string(profile), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			server := newServer(ServeOptions{
				Service: service.NewDirectBackend(d, nil, withTestDocbank()),
				Profile: profile,
			})
			require.NoError(t, mcptoolname.Check(t.Context(), server))
		})
	}
}
