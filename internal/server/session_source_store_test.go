package server

import (
	"context"
	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"net/http"
	"testing"
)

type sessionSourceFake struct {
	db.Store
	revisionCalls, proofCalls int
	found                     bool
	err                       error
}

func (f *sessionSourceFake) SessionSourceRevision(context.Context, string) (string, bool, error) {
	f.revisionCalls++
	return "revision", f.found, f.err
}
func (f *sessionSourceFake) SessionSourceProof(context.Context, string) (string, string, bool, error) {
	f.proofCalls++
	return "snapshot revision", "proof", f.found, f.err
}
func TestSessionSourceStore(t *testing.T) {
	f := &sessionSourceFake{found: true}
	s := &Server{db: f}
	out, err := s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo", Proof: true})
	require.NoError(t, err)
	require.Equal(t, "snapshot revision", out.Body.SourceRevision)
	require.Equal(t, 1, f.proofCalls)
	require.Zero(t, f.revisionCalls)
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.NoError(t, err)
	require.Equal(t, 1, f.revisionCalls)
	f.found = false
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.Equal(t, http.StatusNotFound, err.(huma.StatusError).GetStatus())
	f.err = db.ErrSessionRevisionUnavailable
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.Equal(t, http.StatusNotImplemented, err.(huma.StatusError).GetStatus())
	s.db = struct{ db.Store }{}
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.Equal(t, http.StatusNotFound, err.(huma.StatusError).GetStatus())
}
