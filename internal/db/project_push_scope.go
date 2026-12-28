package db

import (
	"slices"
)

// ProjectMatchesPushScope reports whether project passes the push's include
// and exclude lists.
func ProjectMatchesPushScope(project string, projects, excludeProjects []string) bool {
	if len(projects) > 0 && !slices.Contains(projects, project) {
		return false
	}
	return !slices.Contains(excludeProjects, project)
}
