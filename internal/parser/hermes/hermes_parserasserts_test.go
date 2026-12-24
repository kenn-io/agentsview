package hermes

import (
	"context"
	"sort"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
)

// memoryFreshnessPager serves rows in ascending path order, honoring afterPath
// and limit, and never more than pageSize rows per call when pageSize > 0.
func memoryFreshnessPager(
	rows []parser.StoredMemberFreshness, pageSize int,
) parser.StoredMemberFreshnessPager {
	sorted := append([]parser.StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]parser.StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]parser.StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}
