package sessionwrite

import (
	"context"
	"fmt"
	"log"
	gosync "sync"

	"go.kenn.io/agentsview/internal/db"
)

// WorktreeProjectResolver maps a working folder to its configured project.
type WorktreeProjectResolver func(
	machine, cwd, currentProject string,
) (string, bool)

func (w *Writer) LoadWorktreeProjectResolver() WorktreeProjectResolver {
	return w.LoadWorktreeProjectResolverContext(context.Background())
}

func (w *Writer) LoadWorktreeProjectResolverContext(
	ctx context.Context,
) WorktreeProjectResolver {
	var mu gosync.Mutex
	cache := map[string][]db.WorktreeProjectMapping{}
	failed := map[string]bool{}
	return func(machine, cwd, currentProject string) (string, bool) {
		if machine == "" {
			return currentProject, false
		}
		mu.Lock()
		mappings, ok := cache[machine]
		if !ok {
			if failed[machine] {
				mu.Unlock()
				return currentProject, false
			}
			var err error
			mappings, err = w.DB.ListActiveWorktreeProjectMappings(
				ctx, machine,
			)
			if err != nil {
				log.Printf(
					"load worktree project mappings for machine %s: %v",
					machine, err,
				)
				failed[machine] = true
				mu.Unlock()
				return currentProject, false
			}
			cache[machine] = mappings
		}
		mu.Unlock()
		if len(mappings) == 0 {
			return currentProject, false
		}
		return db.ResolveWorktreeProjectFromSortedMappings(
			mappings, cwd, currentProject,
		)
	}
}

func (w *Writer) applyWorktreeMappingToSingleSession(
	ctx context.Context, sessionID string,
) (string, error) {
	sess, err := w.DB.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil {
		return "", fmt.Errorf(
			"apply worktree mapping to session %s: session disappeared",
			sessionID,
		)
	}

	machine := sess.Machine
	if machine == "" {
		machine = w.Machine
	}
	updated, err := w.DB.ApplyWorktreeProjectMappingToSessionFromSync(
		ctx, machine, sess.ID, sess.Cwd, sess.Project,
	)
	if err != nil {
		return "", fmt.Errorf(
			"apply worktree mapping to session %s: %w",
			sessionID, err,
		)
	}
	if !updated {
		return sess.Project, nil
	}
	mapped, err := w.DB.GetSession(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf(
			"reload mapped session %s: %w",
			sessionID, err,
		)
	}
	if mapped == nil {
		return "", fmt.Errorf(
			"reload mapped session %s: session disappeared",
			sessionID,
		)
	}
	return mapped.Project, nil
}
