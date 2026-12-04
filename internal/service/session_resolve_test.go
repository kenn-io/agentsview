package service_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

type exactResolveStore struct {
	db.Store
	filter db.SessionFilter
	page   db.SessionPage
}

func (s *exactResolveStore) ListSessions(_ context.Context, filter db.SessionFilter) (db.SessionPage, error) {
	s.filter = filter
	return s.page, nil
}

type unexpectedResolveGet struct{ service.SessionService }

func (unexpectedResolveGet) Get(context.Context, string) (*service.SessionDetail, error) {
	panic("unexpected per-session lookup")
}

func TestResolveLegacySessionIDUsesExactBatch(t *testing.T) {
	store := &exactResolveStore{page: db.SessionPage{Sessions: []db.Session{{ID: "copilot:abc"}, {ID: "codex:abc"}}}}
	id, err := service.ResolveLegacySessionID(t.Context(), store, unexpectedResolveGet{}, []string{"abc", "codex:abc", "copilot:abc"})
	require.NoError(t, err)
	assert.Equal(t, "codex:abc", id)
	assert.True(t, store.filter.IDsExact)
	assert.Contains(t, store.filter.IDs, "abc")
	assert.Contains(t, store.filter.IDs, "codex:abc")
}

type resolveGetService struct {
	service.SessionService
	calls []string
}

func (s *resolveGetService) Get(_ context.Context, id string) (*service.SessionDetail, error) {
	s.calls = append(s.calls, id)
	if id == "codex:abc" {
		return &service.SessionDetail{}, nil
	}
	return nil, nil
}

type aliasResolveStore struct{ *exactResolveStore }

func (*aliasResolveStore) SessionLookupIDsMayDiffer() bool { return true }

func TestResolveLegacySessionIDHandlesHostedAliases(t *testing.T) {
	store := &aliasResolveStore{&exactResolveStore{page: db.SessionPage{Sessions: []db.Session{{ID: "copilot:abc"}}}}}
	sessions := &resolveGetService{}
	id, err := service.ResolveLegacySessionID(t.Context(), store, sessions, []string{"abc", "codex:abc", "copilot:abc"})
	require.NoError(t, err)
	assert.Equal(t, "codex:abc", id)
}
