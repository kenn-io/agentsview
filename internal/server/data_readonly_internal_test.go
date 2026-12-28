package server

import (
	"context"
	"net/http"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

// readOnlyDataSpy stubs the Store interface and returns
// db.ErrReadOnly from the three Data queries. It lets us
// verify the handlers map the sentinel error to 501 Not
// Implemented without spinning up a real PG instance.
type readOnlyDataSpy struct {
	archivedb.Store
}

func (readOnlyDataSpy) GetMachineAliases(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}

func (readOnlyDataSpy) GetProjectInventory(
	_ context.Context,
	_ projectdb.ProjectDateFilter,
) (projectdb.ProjectInventory, error) {
	return projectdb.ProjectInventory{}, db.ErrReadOnly
}

func (readOnlyDataSpy) ListProjectRules(
	_ context.Context, _ string,
) (projectdb.ProjectRules, error) {
	return projectdb.ProjectRules{}, db.ErrReadOnly
}

func (readOnlyDataSpy) ListArchiveWorktreeCandidates(
	_ context.Context, _ projectdb.ArchiveWorktreeCandidateRequest,
) ([]projectdb.WorktreeReclassificationCandidate, error) {
	return nil, db.ErrReadOnly
}

// TestDataHandlers_ReturnNotImplementedOnReadOnlyStore locks
// in the Postgres-backend contract: when the underlying Store
// reports a Data query as unavailable (db.ErrReadOnly), all
// three Data HTTP endpoints must surface 501 Not Implemented
// rather than silently returning an empty body, which would
// look like "no data" to the user.
func TestDataHandlers_ReturnNotImplementedOnReadOnlyStore(
	t *testing.T,
) {
	s := newRoutedTestServerWithStore(t, readOnlyDataSpy{})

	cases := []struct {
		name string
		path string
	}{
		{
			name: "projects",
			path: "/api/v1/data/projects",
		},
		{
			name: "project-rules",
			path: "/api/v1/data/project-rules?machine=workstation",
		},
		{
			name: "candidates",
			path: "/api/v1/data/project-reclassification/candidates?" +
				"project_label=alpha&project_key=key-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := serveGet(t, s, tc.path)
			assertRecorderStatus(t, w, http.StatusNotImplemented)
		})
	}
}
