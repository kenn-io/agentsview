package annotationdb

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func requireSidebarIndexIDs(
	t *testing.T, sessions []listingdb.SidebarSessionIndexRow, wantIDs []string,
) {
	t.Helper()
	gotIDs := make([]string, len(sessions))
	for i, s := range sessions {
		gotIDs[i] = s.ID
	}
	wantSorted := make([]string, len(wantIDs))
	copy(wantSorted, wantIDs)
	slices.Sort(wantSorted)

	gotSorted := make([]string, len(gotIDs))
	copy(gotSorted, gotIDs)
	slices.Sort(gotSorted)

	diff := cmp.Diff(wantSorted, gotSorted)
	assert.Empty(t, diff, "sidebar index sessions mismatch (-want +got)")
}
