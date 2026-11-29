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
		if run.NeedsParentTitle && run.ExplicitTitle == "" && run.ParentSessionID != "" {
			titlePending = append(titlePending, run.ParentSessionID)
		}
	}
	launcherExamined := make(map[string]struct{})
	titleExamined := make(map[string]struct{})
	examined := make(map[string]struct{})
	for len(launcherPending) > 0 || len(titlePending) > 0 {
		var launcherIDs []string
		for _, id := range launcherPending {
			if id == "" {
				continue
			}
			if _, ok := launcherExamined[id]; ok {
				continue
			}
			launcherExamined[id] = struct{}{}
			examined[id] = struct{}{}
			launcherIDs = append(launcherIDs, id)
		}
		launcherPending = nil
		var titleIDs []string
		for _, id := range titlePending {
			if id == "" {
				continue
			}
			if _, ok := titleExamined[id]; ok {
				continue
			}
			titleExamined[id] = struct{}{}
			examined[id] = struct{}{}
			titleIDs = append(titleIDs, id)
		}
		titlePending = nil

		var missing []string
		missingSet := make(map[string]struct{})
		for _, id := range launcherIDs {
			if row, ok := rows[id]; ok {
				if row.IsLaunched && row.ParentSessionID != "" {
					launcherPending = append(launcherPending, row.ParentSessionID)
				}
			} else if _, dup := missingSet[id]; !dup {
				missingSet[id] = struct{}{}
				missing = append(missing, id)
			}
		}
		for _, id := range titleIDs {
			if row, ok := rows[id]; ok {
				if row.ExplicitTitle == "" && row.IsSubagent && row.ParentSessionID != "" {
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
			if _, ok := launcherExamined[row.ID]; ok && row.IsLaunched && row.ParentSessionID != "" {
				launcherPending = append(launcherPending, row.ParentSessionID)
			}
			if _, ok := titleExamined[row.ID]; ok && row.ExplicitTitle == "" && row.IsSubagent && row.ParentSessionID != "" {
				titlePending = append(titlePending, row.ParentSessionID)
			}
		}
	}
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
				if !ok {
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
		if run.NeedsParentTitle && run.ExplicitTitle == "" && run.ParentSessionID != "" {
			seen := map[string]bool{run.SessionID: true}
			for cur := run.ParentSessionID; cur != "" && !seen[cur]; {
				seen[cur] = true
				parent, ok := rows[cur]
				if !ok {
					break
				}
				if parent.ExplicitTitle != "" {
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
