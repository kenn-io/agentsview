package activity

import (
	"context"
	"maps"
	"slices"
)

// Launcher describes an ancestor and whether it passes the report filters.
type Launcher struct {
	ID              string
	ExplicitTitle   string
	IsDeleted       bool
	IsAutomated     bool
	IsSubagent      bool
	IsLaunched      bool
	ParentSessionID string
	MatchesFilter   bool
}

type Launchers struct {
	Waiting      map[string]string
	ParentTitles map[string]string
	Examined     []string
}

// ResolveLaunchers loads unknown ancestors, finds interactive launchers for
// launched runs, and resolves inherited parent titles for unnamed subagents.
func ResolveLaunchers(ctx context.Context, runs []SessionMeta, selected map[string]bool, load func(context.Context, []string) ([]Launcher, error)) (Launchers, error) {
	rows := make(map[string]Launcher, len(runs))
	var launcherPending []string
	var titlePending []string
	for _, run := range runs {
		rows[run.SessionID] = Launcher{
			ID: run.SessionID, ExplicitTitle: run.ExplicitTitle,
			IsAutomated: run.IsAutomated, IsSubagent: run.IsSubagent,
			IsLaunched: run.IsLaunched, ParentSessionID: run.ParentSessionID,
			MatchesFilter: selected[run.SessionID],
		}
		if run.IsLaunched && run.ParentSessionID != "" {
			launcherPending = append(launcherPending, run.ParentSessionID)
		}
		if run.NeedsParentTitle {
			titlePending = append(titlePending, run.ParentSessionID)
		}
	}
	launcherExamined := make(map[string]struct{})
	titleExamined := make(map[string]struct{})
	drain := func(pending *[]string, seen map[string]struct{}) []string {
		var ids []string
		for _, id := range *pending {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		*pending = nil
		return ids
	}
	shouldWalkTitle := func(row Launcher) bool {
		return (row.IsDeleted || row.ExplicitTitle == "") && row.IsSubagent && row.ParentSessionID != ""
	}
	for len(launcherPending) > 0 || len(titlePending) > 0 {
		launcherIDs := drain(&launcherPending, launcherExamined)
		titleIDs := drain(&titlePending, titleExamined)

		var missing []string
		missingSet := make(map[string]struct{})
		for _, id := range launcherIDs {
			if row, ok := rows[id]; ok {
				if !row.IsDeleted && row.IsLaunched && row.ParentSessionID != "" {
					launcherPending = append(launcherPending, row.ParentSessionID)
				}
			} else if _, dup := missingSet[id]; !dup {
				missingSet[id] = struct{}{}
				missing = append(missing, id)
			}
		}
		for _, id := range titleIDs {
			if row, ok := rows[id]; ok {
				if shouldWalkTitle(row) {
					titlePending = append(titlePending, row.ParentSessionID)
				}
			} else if _, dup := missingSet[id]; !dup {
				missingSet[id] = struct{}{}
				missing = append(missing, id)
			}
		}
		if len(missing) == 0 {
			continue
		}
		loaded, err := load(ctx, missing)
		if err != nil {
			return Launchers{}, err
		}
		for _, row := range loaded {
			rows[row.ID] = row
			if _, ok := launcherExamined[row.ID]; ok && !row.IsDeleted && row.IsLaunched && row.ParentSessionID != "" {
				launcherPending = append(launcherPending, row.ParentSessionID)
			}
			if _, ok := titleExamined[row.ID]; ok && shouldWalkTitle(row) {
				titlePending = append(titlePending, row.ParentSessionID)
			}
		}
	}
	examined := make(map[string]struct{}, len(launcherExamined)+len(titleExamined))
	maps.Copy(examined, launcherExamined)
	maps.Copy(examined, titleExamined)
	result := Launchers{
		Waiting:      make(map[string]string),
		ParentTitles: make(map[string]string),
		Examined:     slices.Sorted(maps.Keys(examined)),
	}
	for _, run := range runs {
		if run.IsLaunched {
			pending := []string{run.SessionID}
			seen := map[string]bool{}
			for len(pending) > 0 {
				id := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				if seen[id] {
					continue
				}
				seen[id] = true
				current, ok := rows[id]
				if !ok || current.IsDeleted {
					continue
				}
				if id != run.SessionID && current.MatchesFilter && !current.IsSubagent && !current.IsAutomated {
					result.Waiting[run.SessionID] = id
				}
				if current.IsLaunched {
					pending = append(pending, current.ParentSessionID)
				}
			}
		}
		if run.NeedsParentTitle {
			seen := map[string]bool{run.SessionID: true}
			for cur := run.ParentSessionID; cur != "" && !seen[cur]; {
				seen[cur] = true
				parent, ok := rows[cur]
				if !ok {
					break
				}
				if !parent.IsDeleted && parent.ExplicitTitle != "" {
					result.ParentTitles[run.SessionID] = parent.ExplicitTitle
					break
				}
				if !parent.IsSubagent {
					break
				}
				cur = parent.ParentSessionID
			}
		}
	}
	return result, nil
}

// LauncherBackend loads ancestors outside the candidate date range.
type LauncherBackend interface {
	ActivityReportLaunchers(context.Context, []SessionMeta, map[string]bool, Query) (Launchers, error)
}
