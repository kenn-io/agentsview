package analyticsdb

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Stats holds database-wide statistics.
type Stats struct {
	SessionCount         int     `json:"session_count"`
	MessageCount         int     `json:"message_count"`
	ProjectCount         int     `json:"project_count"`
	MachineCount         int     `json:"machine_count"`
	EarliestSession      *string `json:"earliest_session"`
	EarliestAccountUsage *string `json:"earliest_account_usage,omitempty"`
}

// rootSessionFilter is the WHERE clause shared by session list
// and stats to exclude sub-agent, fork, and trashed sessions.
const rootSessionFilter = `message_count > 0
	AND relationship_type NOT IN ('subagent', 'fork')
	AND deleted_at IS NULL`

func nonSourceBackedAgentPlaceholders() string {
	agents := nonSourceBackedAgents()
	placeholders := make([]string, len(agents))
	for i := range agents {
		placeholders[i] = "?"
	}
	return strings.Join(placeholders, ", ")
}

func nonSourceBackedAgentArgs() []any {
	agents := nonSourceBackedAgents()
	args := make([]any, len(agents))
	for i, a := range agents {
		args[i] = string(a)
	}
	return args
}

func nonSourceBackedAgents() []parser.AgentType {
	var agents []parser.AgentType
	for _, def := range parser.Registry {
		if def.FileBased || def.Type == parser.AgentDevin {
			continue
		}
		agents = append(agents, def.Type)
	}
	return agents
}

// FileBackedSessionCount returns the number of root sessions protected by local
// resync discovery. This includes literal file-backed sessions plus Devin's
// provider-backed local CLI archive sessions.
func (store *Analytics) FileBackedSessionCount(
	ctx context.Context,
) (int, error) {
	return store.fileBackedSessionCount(ctx, "", "", false)
}

// FileBackedSessionCountForMachine returns the protected root-session count
// for one sync source machine. Multi-source rebuilds use it so one healthy
// source cannot satisfy the empty-discovery guard for another source.
func (store *Analytics) FileBackedSessionCountForMachine(
	ctx context.Context, machine string,
) (int, error) {
	return store.fileBackedSessionCount(ctx, machine, "", true)
}

// FileBackedSessionCountForSource returns the protected root-session count
// for one namespaced rebuild contributor. ID prefixes distinguish a remote
// contributor from local sessions when both machines have the same hostname.
func (store *Analytics) FileBackedSessionCountForSource(
	ctx context.Context, machine, idPrefix string,
) (int, error) {
	return store.fileBackedSessionCount(ctx, machine, idPrefix, true)
}

// FileBackedSessionCountForArchiveSource counts protected sessions belonging to
// one accepted source, regardless of which attachment originally imported it.
func (store *Analytics) FileBackedSessionCountForArchiveSource(
	ctx context.Context, provenance db.ArchiveSourceProvenance,
) (int, error) {
	source := provenance.Source
	args := []any{source.ArchiveID, source.DeviceID, source.RootID, source.SourceKey, provenance.ManifestID}
	args = append(args, nonSourceBackedAgentArgs()...)
	var count int
	err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*)
		FROM archive_session_provenance p JOIN sessions ON sessions.id=p.session_id
		WHERE p.archive_id=? AND p.device_id=? AND p.root_id=? AND p.source_key=? AND p.manifest_id=?
		AND agent NOT IN (`+nonSourceBackedAgentPlaceholders()+`)
		AND `+rootSessionFilter, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting archive source file sessions: %w", err)
	}
	return count, nil
}

// RebuildAgentExclusion names an agent whose sessions leave the protected
// rebuild count. KeepJSONLRows spares the agent's Claude-layout .jsonl
// transcript rows: ICodeMate shares one agent label across self-preserving
// OpenCode containers and ordinary CLI transcripts, and the coordinator
// decides per resync whether the transcript rows stay protected (provider
// enabled) or leave with the rest (provider disabled, nothing discovered).
type RebuildAgentExclusion struct {
	Agent         string
	KeepJSONLRows bool
}

// FileBackedSessionCountForRebuildOwner returns the protected root-session
// count owned by the local rebuild phase. Current, empty, and legacy local
// machine values cover archives created before source baselines; exact
// baseline rows preserve ownership after a structured root is relabeled.
// Contributor namespaces and agents whose source format can legitimately move
// between storage backends are excluded by the coordinator.
func (store *Analytics) FileBackedSessionCountForRebuildOwner(
	ctx context.Context,
	localMachine string,
	excludedIDPrefixes []string,
	excludedAgents []RebuildAgentExclusion,
) (int, error) {
	conditions := []string{`(
		machine = ? OR machine = '' OR machine = 'local' OR EXISTS (
			SELECT 1
			FROM local_session_source_baselines AS b
			WHERE b.session_id = sessions.id
			  AND b.machine = sessions.machine
			  AND b.agent = sessions.agent
			  AND b.file_path = sessions.file_path
		)
	)`}
	args := nonSourceBackedAgentArgs()
	args = append(args, localMachine)
	seenPrefixes := make(map[string]struct{}, len(excludedIDPrefixes))
	for _, prefix := range excludedIDPrefixes {
		if prefix == "" {
			continue
		}
		if _, seen := seenPrefixes[prefix]; seen {
			continue
		}
		seenPrefixes[prefix] = struct{}{}
		conditions = append(conditions, `substr(id, 1, length(?)) <> ?`)
		args = append(args, prefix, prefix)
	}
	seenAgents := make(map[string]struct{}, len(excludedAgents))
	for _, exclusion := range excludedAgents {
		if exclusion.Agent == "" {
			continue
		}
		if _, seen := seenAgents[exclusion.Agent]; seen {
			continue
		}
		seenAgents[exclusion.Agent] = struct{}{}
		if exclusion.KeepJSONLRows {
			conditions = append(conditions,
				`(agent <> ? OR file_path LIKE '%.jsonl')`)
			args = append(args, exclusion.Agent)
			continue
		}
		conditions = append(conditions, `agent <> ?`)
		args = append(args, exclusion.Agent)
	}

	var count int
	err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE agent NOT IN (`+nonSourceBackedAgentPlaceholders()+`)
		 AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = sessions.id)
		 AND `+rootSessionFilter+`
		 AND `+strings.Join(conditions, "\n AND "),
		args...,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf(
			"counting local rebuild-owned file sessions: %w", err,
		)
	}
	return count, nil
}

func (store *Analytics) fileBackedSessionCount(
	ctx context.Context, machine, idPrefix string, scoped bool,
) (int, error) {
	machinePredicate := ""
	args := nonSourceBackedAgentArgs()
	if scoped {
		machinePredicate = " AND machine = ?"
		args = append(args, machine)
	}
	if idPrefix != "" {
		machinePredicate += " AND substr(id, 1, length(?)) = ?"
		args = append(args, idPrefix, idPrefix)
	}
	var count int
	err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE agent NOT IN (`+nonSourceBackedAgentPlaceholders()+`)
		 AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = sessions.id)
		 AND `+rootSessionFilter+machinePredicate,
		args...,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf(
			"counting file-backed sessions: %w", err,
		)
	}
	return count, nil
}

// GetStats counts sessions with the sidebar's canonical root rule.
// Other totals include the same roots and continuation segments.
func (store *Analytics) GetStats(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) (Stats, error) {
	billingStart := "NULL"
	if store.HasCursorUsageTable(ctx) {
		billingStart = "(SELECT MIN(occurred_at) FROM cursor_usage_events)"
	}
	query, args := statsSQL(excludeOneShot, excludeAutomated, billingStart)

	var s Stats
	err := store.Reader().QueryRowContext(ctx, query, args...).Scan(
		&s.SessionCount,
		&s.MessageCount,
		&s.ProjectCount,
		&s.MachineCount,
		&s.EarliestSession,
		&s.EarliestAccountUsage,
	)
	if err != nil {
		return Stats{}, fmt.Errorf("fetching stats: %w", err)
	}
	return s, nil
}

func statsSQL(excludeOneShot, excludeAutomated bool, billingStart string) (string, []any) {
	filter := "message_count > 0 AND deleted_at IS NULL AND " + db.StatsTotalsRootWhere(db.SQLiteQueryDialect())
	if excludeOneShot {
		if !excludeAutomated {
			filter += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			filter += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		filter += " AND is_automated = 0"
	}
	count, args := db.StatsRootCountSQL(db.SQLiteQueryDialect(), excludeOneShot, excludeAutomated)
	return `SELECT ` + count + `, COALESCE(SUM(message_count), 0),
		COUNT(DISTINCT project), COUNT(DISTINCT machine),
		MIN(COALESCE(NULLIF(started_at, ''), created_at)), ` + billingStart + `
		FROM sessions WHERE ` + filter, args
}
