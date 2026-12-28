//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/readbase"
	"go.kenn.io/agentsview/internal/service"
)

// Mirror shape modeled after a ~200K-session ClickHouse mirror with 10 unmerged
// active parts and a 100-descendant delegated tree across three BFS levels:
// root -> 80 subagents + 5 continuations -> 15 nested subagents/forks (80 leaves).
const (
	benchChildParts           = 10
	benchChildRowsPerPart     = 20_000
	benchChildRootID          = "bench-tree-root"
	benchChildLeafID          = "bench-tree-sub-000"
	benchChildLevel1Subagents = 80
	benchChildLevel1Conts     = 5
	benchChildLevel2PerParent = 3
)

// legacyChildWalkOnly wraps *Store without exposing db.BatchChildUsageStore
// and executes the pre-change single-ID 65-column direct FINAL queries for
// GetChildSessions and GetSessionTreeMarker.
type legacyChildWalkOnly struct {
	archivedb.Store
	usageRows func(context.Context, []string) (*activity.SessionUsageRows, error)
	raw       *Store
}

func (s *legacyChildWalkOnly) GetSessionUsageRows(
	ctx context.Context, ids []string,
) (*activity.SessionUsageRows, error) {
	return s.usageRows(ctx, ids)
}

func (s *legacyChildWalkOnly) GetChildSessions(
	ctx context.Context, parentID string,
) ([]db.Session, error) {
	query, args := (readbase.SessionQueries{}).ChildSessionsSQL(sessionCols, parentID)
	rows, err := s.raw.pageQueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return listingdb.ScanSessionRows(rows, false, false, scanSessionWithSource)
}

func (s *legacyChildWalkOnly) GetSessionTreeMarker(
	ctx context.Context, id string,
) (db.SessionTreeSnapshot, error) {
	query, args := (readbase.SessionQueries{}).SessionTreeMarkerSQL(
		(readbase.SessionQueries{}).SessionVersionColumns(), id,
	)
	rows, err := s.raw.pageQueryContext(ctx, query, args...)
	if err != nil {
		return db.SessionTreeSnapshot{}, err
	}
	defer rows.Close()
	var parent *db.SessionTreeEntry
	var children []db.SessionTreeEntry
	for rows.Next() {
		var e db.SessionTreeEntry
		var count int
		var mtime sql.NullInt64
		var hash sql.NullString
		var updated any
		var fingerprint string
		if err := rows.Scan(&e.ID, &count, &mtime, &hash, &updated, &fingerprint); err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		mStr, hStr := "", ""
		if mtime.Valid {
			mStr = fmt.Sprintf("%d", mtime.Int64)
		}
		if hash.Valid {
			hStr = hash.String
		}
		e.Count = count
		e.Version = db.SessionVersionMarker(mStr, hStr, formatDBTime(updated), fingerprint)
		if e.ID == id {
			parent = &e
		} else {
			children = append(children, e)
		}
	}
	if err := rows.Err(); err != nil {
		return db.SessionTreeSnapshot{}, err
	}
	if parent == nil {
		return db.SessionTreeSnapshot{}, errors.New("session not found")
	}
	return db.NewSessionTreeSnapshot(append([]db.SessionTreeEntry{*parent}, children...))
}

func seedChildBenchMirror(b *testing.B, withParentIndex bool) *Store {
	b.Helper()
	ctx := b.Context()
	dsn, database := chtest.FreshDatabase(b)
	conn := chtest.Open(b, dsn, database)
	require.NoError(b, EnsureSchemaOn(ctx, conn))
	if !withParentIndex {
		_, err := conn.ExecContext(ctx,
			"ALTER TABLE sessions DROP INDEX IF EXISTS parent_session_id SETTINGS mutations_sync = 2")
		require.NoError(b, err)
	}
	// Keep all inserted batches as separate active parts to reproduce a live
	// multi-part ReplacingMergeTree table before background merge.
	_, err := conn.ExecContext(ctx, "SYSTEM STOP MERGES sessions")
	require.NoError(b, err)

	for p := range benchChildParts {
		offset := p * benchChildRowsPerPart
		_, err := conn.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO sessions (
				id, project, machine, agent, first_message, display_name,
				started_at, ended_at, created_at, message_count, user_message_count,
				parent_session_id, relationship_type,
				total_output_tokens, peak_context_tokens,
				has_total_output_tokens, has_peak_context_tokens,
				cwd, git_branch, source_session_id, pr_links, labels,
				fact_velocity_turn_cycles, push_version
			)
			SELECT
				concat('bg-', lower(hex(sipHash128(number + %d)))),
				concat('proj-', toString(number %% 32)),
				'bench-host',
				'claude',
				repeat('synthetic prompt text for realistic column width ', 5),
				concat('Session ', toString(number + %d)),
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC') + toIntervalSecond(number %% 86400),
				toDateTime64('2026-01-01 00:05:00', 6, 'UTC') + toIntervalSecond(number %% 86400),
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC') + toIntervalSecond(number %% 86400),
				12, 4,
				if(number %% 4 = 0, concat('bg-parent-', toString((number + %d) %% 15000)), NULL),
				if(number %% 4 = 0, 'subagent', ''),
				500, 12000, true, true,
				'/workspace/synthetic/project',
				'main',
				concat('src-', toString(number + %d)),
				'[]',
				['synthetic', 'bench'],
				[1.5, 2.5, 3.5],
				%d
			FROM numbers(%d)
		`, offset, offset, offset, offset, p+1, benchChildRowsPerPart))
		require.NoError(b, err)
	}

	// Insert the 101-session target tree (root + 80 subagents + 5 continuations + 15 grandchildren).
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(b, err)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO sessions (
			id, project, machine, agent, first_message,
			started_at, ended_at, created_at, message_count, user_message_count,
			parent_session_id, relationship_type,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens,
			push_version
		)`)
	require.NoError(b, err)
	base := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	insertTreeRow := func(id string, parent *string, rel string, sec int) {
		ts := base.Add(time.Duration(sec) * time.Second)
		_, execErr := stmt.ExecContext(ctx,
			id, "proj-tree", "bench-host", "claude", "synthetic tree prompt",
			ts, ts.Add(time.Minute), ts, 2, 1,
			parent, rel,
			500, 2000, true, true,
			uint64(benchChildParts+1),
		)
		require.NoError(b, execErr)
	}
	insertTreeRow(benchChildRootID, nil, "", 0)
	for i := range benchChildLevel1Subagents {
		parent := benchChildRootID
		insertTreeRow(fmt.Sprintf("bench-tree-sub-%03d", i), &parent, "subagent", 10+i)
	}
	for i := range benchChildLevel1Conts {
		parent := benchChildRootID
		contID := fmt.Sprintf("bench-tree-cont-%02d", i)
		insertTreeRow(contID, &parent, "continuation", 200+i)
		for j := range benchChildLevel2PerParent {
			grandParent := contID
			insertTreeRow(
				fmt.Sprintf("bench-tree-nested-%02d-%02d", i, j),
				&grandParent, "subagent", 300+i*10+j,
			)
		}
	}
	require.NoError(b, stmt.Close())
	require.NoError(b, tx.Commit())

	// Seed pricing and a root + one subagent usage message so GetSessionUsageRollup
	// returns a real priced rollup.
	_, err = conn.ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok,
			updated_at, push_version
		) VALUES ('claude-bench', 3000000, 15000000, 3750000, 300000, toDateTime64('2026-01-01 00:00:00', 6, 'UTC'), 1)`)
	require.NoError(b, err)
	_, err = conn.ExecContext(ctx, `
		INSERT INTO messages (
			id, session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, output_tokens, has_output_tokens, push_version
		) VALUES
			(1, ?, 0, 'assistant', 'root work', toDateTime64('2026-02-01 10:00:10', 6, 'UTC'), 9,
			 'claude-bench', '{"input_tokens":1000,"output_tokens":500}', 500, true, 11),
			(2, ?, 0, 'assistant', 'sub work', toDateTime64('2026-02-01 10:00:20', 6, 'UTC'), 8,
			 'claude-bench', '{"input_tokens":1000,"output_tokens":500}', 500, true, 11)`,
		benchChildRootID, benchChildLeafID)
	require.NoError(b, err)

	store, err := NewStore(ctx, Target{URL: dsn, Database: database})
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	return store
}

func reportBenchQueryLog(b *testing.B, conn *sql.DB, comment string) {
	b.Helper()
	_, err := conn.ExecContext(b.Context(), `SYSTEM FLUSH LOGS`)
	require.NoError(b, err)
	var statements, readRows, readBytes, sumMem, peakMem uint64
	var cpuSeconds float64
	require.NoError(b, conn.QueryRowContext(b.Context(), `
		SELECT
			count(),
			sum(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds']) / 1e6,
			sum(read_rows),
			sum(read_bytes),
			sum(memory_usage),
			max(memory_usage)
		FROM system.query_log
		WHERE type = 'QueryFinish' AND log_comment = ?`,
		comment,
	).Scan(&statements, &cpuSeconds, &readRows, &readBytes, &sumMem, &peakMem))
	n := float64(b.N)
	const mib = 1024 * 1024
	b.ReportMetric(float64(statements)/n, "statements/op")
	b.ReportMetric(cpuSeconds/n, "server-cpu-s/op")
	b.ReportMetric(float64(readRows)/n, "read-rows/op")
	b.ReportMetric(float64(readBytes)/mib/n, "read-MiB/op")
	b.ReportMetric(float64(sumMem)/mib/n, "server-mem-MiB/op")
	b.ReportMetric(float64(peakMem)/mib, "peak-server-mem-MiB")
}

// BenchmarkClickHouseChildSessionsBeforeAfter compares wall time, Go
// allocations, and ClickHouse server CPU/memory/I/O before and after batching
// descendant lookups and adding the parent_session_id bloom_filter index on a
// 200K-session, 10-part mirror with a 100-descendant session tree.
func BenchmarkClickHouseChildSessionsBeforeAfter(b *testing.B) {
	beforeRaw := seedChildBenchMirror(b, false)
	beforeStore := &legacyChildWalkOnly{
		Store:     beforeRaw,
		usageRows: beforeRaw.GetSessionUsageRows,
		raw:       beforeRaw,
	}
	afterStore := seedChildBenchMirror(b, true)

	const wantSubagents = benchChildLevel1Subagents + benchChildLevel1Conts*benchChildLevel2PerParent

	cases := []struct {
		name  string
		conn  *sql.DB
		runOp func(context.Context) error
	}{
		{
			name: "descendant_rollup/before",
			conn: beforeRaw.conn,
			runOp: func(ctx context.Context) error {
				rollup, err := service.GetSessionUsageRollup(ctx, beforeStore, benchChildRootID, false)
				if err != nil {
					return err
				}
				if rollup == nil || rollup.SubagentCount != wantSubagents {
					return fmt.Errorf("unexpected rollup: %+v", rollup)
				}
				return nil
			},
		},
		{
			name: "descendant_rollup/after",
			conn: afterStore.conn,
			runOp: func(ctx context.Context) error {
				rollup, err := service.GetSessionUsageRollup(ctx, afterStore, benchChildRootID, false)
				if err != nil {
					return err
				}
				if rollup == nil || rollup.SubagentCount != wantSubagents {
					return fmt.Errorf("unexpected rollup: %+v", rollup)
				}
				return nil
			},
		},
		{
			name: "single_child_leaf/before",
			conn: beforeRaw.conn,
			runOp: func(ctx context.Context) error {
				children, err := beforeStore.GetChildSessions(ctx, benchChildLeafID)
				if err != nil {
					return err
				}
				if len(children) != 0 {
					return fmt.Errorf("expected 0 children, got %d", len(children))
				}
				return nil
			},
		},
		{
			name: "single_child_leaf/after",
			conn: afterStore.conn,
			runOp: func(ctx context.Context) error {
				children, err := afterStore.GetChildSessions(ctx, benchChildLeafID)
				if err != nil {
					return err
				}
				if len(children) != 0 {
					return fmt.Errorf("expected 0 children, got %d", len(children))
				}
				return nil
			},
		},
		{
			name: "tree_marker_leaf/before",
			conn: beforeRaw.conn,
			runOp: func(ctx context.Context) error {
				_, err := beforeStore.GetSessionTreeMarker(ctx, benchChildLeafID)
				return err
			},
		},
		{
			name: "tree_marker_leaf/after",
			conn: afterStore.conn,
			runOp: func(ctx context.Context) error {
				_, err := afterStore.GetSessionTreeMarker(ctx, benchChildLeafID)
				return err
			},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			comment := fmt.Sprintf("bench-child-%s-%d", tc.name, time.Now().UnixNano())
			ctx := chdriver.Context(b.Context(),
				chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, tc.runOp(ctx))
			}
			b.StopTimer()
			reportBenchQueryLog(b, tc.conn, comment)
		})
	}
}
