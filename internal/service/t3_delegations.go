package service

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ReplayT3Delegations links each run T3 Code's delegate tool started under the
// session that started it, as a launcher-supplied parent. A run whose parent
// the user edited with `agentsview session parent` is left alone while the
// edit marker lasts. It reports whether any link changed.
func ReplayT3Delegations(ctx context.Context, path, dataDir string, database *db.DB) (bool, error) {
	pairs, err := parser.ReadT3Delegations(ctx, path)
	if err != nil || len(pairs) == 0 {
		return false, err
	}
	children := make([]string, len(pairs))
	for i, pair := range pairs {
		children[i] = pair.Child
	}
	linked, err := database.SessionExternalParentsBySession(ctx, children)
	if err != nil {
		return false, err
	}
	var parents []string
	runs := make(map[string][]string)
	for _, pair := range pairs {
		if _, ok := linked[pair.Child]; ok {
			continue
		}
		if runs[pair.Parent] == nil {
			parents = append(parents, pair.Parent)
		}
		runs[pair.Parent] = append(runs[pair.Parent], pair.Child)
	}
	skip := func(id string) bool {
		return PendingLauncherEditedSince(dataDir, id, time.Time{})
	}
	moved := false
	for _, parent := range parents {
		changed, err := database.SaveLaunchedRuns(ctx, parent, runs[parent], skip)
		if err != nil {
			return moved, err
		}
		moved = moved || changed
	}
	return moved, nil
}
