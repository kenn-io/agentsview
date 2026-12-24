package parser

import (
	"context"
	"sort"
	"testing"
)

// The parsertest package has these helpers for the tests of agent parsers. It
// imports this package, so tests inside it need their own.

func refKeys(sources []SourceRef) []string {
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func refProjects(sources []SourceRef) []string {
	projects := make([]string, 0, len(sources))
	for _, source := range sources {
		projects = append(projects, source.ProjectHint)
	}
	return projects
}

func refPaths(sources []SourceRef) []string {
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, source.DisplayPath)
	}
	return paths
}

func freshnessPager(
	rows []StoredMemberFreshness, pageSize int,
) StoredMemberFreshnessPager {
	sorted := append([]StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}

func collectEach(
	t *testing.T, provider Provider, req ParseRequest,
) (ParseOutcome, []ParseResultOutcome, error) {
	t.Helper()
	var got []ParseResultOutcome
	outcome, err := ParseEach(t.Context(), provider, req, func(r ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}
