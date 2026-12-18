//go:build chtest

package clickhouse

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
)

func newFinalRowsStore(t testing.TB) *Store {
	t.Helper()
	dsn, database := chtest.FreshDatabase(t)
	conn := chtest.Open(t, dsn, database)
	require.NoError(t, EnsureSchemaOn(t.Context(), conn))
	return newTestStore(t, conn, Target{URL: dsn, Database: database})
}

// finalRowsStep is one write to a tracked table and whether the tracker
// must read the whole table to follow it.
type finalRowsStep struct {
	name string
	sql  []string
	full bool
}

// requireTrackerFollows applies each step and checks that the tracker's
// count, hash sum, and kept fields equal what a FINAL read of the table
// returns, and that only the steps that need it read the whole table.
func requireTrackerFollows(
	t *testing.T, store *Store, f *finalRows, want func(context.Context) (string, map[string]finalFields), steps []finalRowsStep,
) {
	t.Helper()
	ctx := t.Context()
	sync := func() *finalRowsChange {
		t.Helper()
		snapshot, err := store.readPartsSnapshot(ctx)
		require.NoError(t, err)
		change, err := store.prepareFinalRows(ctx, f, snapshot[f.spec.table])
		require.NoError(t, err)
		if change != nil {
			f.apply(change)
		}
		return change
	}
	sync()
	for _, step := range steps {
		execPreparedUsage(t, store, step.sql...)
		change := sync()
		require.NotNil(t, change, step.name)
		require.Equal(t, step.full, change.full, step.name)
		identity, rows := want(ctx)
		require.Equal(t, identity, f.identity(), step.name)
		if rows != nil {
			require.Equal(t, rows, f.rows, step.name)
		}
	}
}

// The sessions tracker must end every write sequence with the count, row
// hash sum, and fields that FINAL returns, reading only the written keys
// for inserts and for merges that fold new rows into small parts.
func TestFinalRowsFollowSessions(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	want := func(ctx context.Context) (string, map[string]finalFields) {
		var count uint64
		var sum string
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(id, push_version, machine)))))
			FROM sessions FINAL`).Scan(&count, &sum))
		hash, err := parseRowHash(sum)
		require.NoError(t, err)
		rows, err := store.DB().QueryContext(ctx, `SELECT id, push_version, machine, sipHash128Reference(tuple(id, push_version, machine))
			FROM sessions FINAL`)
		require.NoError(t, err)
		defer rows.Close()
		fields := map[string]finalFields{}
		for rows.Next() {
			var id, rowHash string
			var r finalFields
			require.NoError(t, rows.Scan(&id, &r.pushVersion, &r.text, &rowHash))
			r.hash, err = parseRowHash(rowHash)
			require.NoError(t, err)
			fields[id] = r
		}
		require.NoError(t, rows.Err())
		return (&finalRows{count: count, sum: hash}).identity(), fields
	}
	insert := func(ids string, version int, machine, name string) string {
		return fmt.Sprintf(`INSERT INTO sessions (id, machine, display_name, push_version)
			SELECT arrayJoin([%s]), '%s', '%s', %d`, ids, machine, name, version)
	}
	f := &finalRows{spec: sessionsFinalTable}
	requireTrackerFollows(t, store, f, want, []finalRowsStep{
		{name: "first rows", sql: []string{"SYSTEM STOP MERGES sessions", insert("'a','b','c'", 1, "host-a", "one")}},
		{name: "new session", sql: []string{insert("'d'", 1, "host-a", "one")}},
		{name: "rename without a message change", sql: []string{insert("'b'", 2, "host-a", "renamed")}},
		{name: "older version stays hidden", sql: []string{insert("'c'", 0, "host-b", "stale")}},
		{name: "equal version replaces", sql: []string{insert("'d'", 1, "host-b", "tie")}},
		{name: "two pushes between checks", sql: []string{insert("'a'", 2, "host-a", "two"), insert("'e'", 1, "host-a", "one")}},
		{
			name: "merge folding a new row into kept parts",
			sql:  []string{insert("'a'", 3, "host-a", "folded"), "SYSTEM START MERGES sessions", "OPTIMIZE TABLE sessions FINAL", "SYSTEM STOP MERGES sessions"},
		},
		{
			name: "lightweight delete",
			sql:  []string{"SYSTEM START MERGES sessions", "DELETE FROM sessions WHERE id = 'c'", "SYSTEM STOP MERGES sessions"},
			full: true,
		},
		{name: "push after the delete", sql: []string{insert("'e'", 4, "host-a", "one")}},
		{
			// More keys than a query parameter once carried still read only
			// the pushed keys.
			name: "push of 2,500 sessions",
			sql: []string{`INSERT INTO sessions (id, machine, display_name, push_version)
				SELECT if(number = 0, 'b', concat('bulk-', toString(number))), 'host-a', 'bulk', 5 FROM numbers(2500)`},
		},
		{name: "truncate", sql: []string{"TRUNCATE TABLE sessions"}, full: true},
	})
}

// The snapshot tracker orders rows by revision, which a push sets above
// the previous snapshot's.
func TestFinalRowsFollowSnapshots(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	want := func(ctx context.Context) (string, map[string]finalFields) {
		var count uint64
		var sum string
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(id, revision, push_version)))))
			FROM usage_session_snapshots FINAL`).Scan(&count, &sum))
		hash, err := parseRowHash(sum)
		require.NoError(t, err)
		rows, err := store.DB().QueryContext(ctx, `SELECT id, push_version, toString(revision), prepares_usage,
			sipHash128Reference(tuple(id, revision, push_version)) FROM usage_session_snapshots FINAL`)
		require.NoError(t, err)
		defer rows.Close()
		fields := map[string]finalFields{}
		for rows.Next() {
			var id, rowHash string
			var r finalFields
			require.NoError(t, rows.Scan(&id, &r.pushVersion, &r.text, &r.flag, &rowHash))
			r.hash, err = parseRowHash(rowHash)
			require.NoError(t, err)
			fields[id] = r
		}
		require.NoError(t, rows.Err())
		return (&finalRows{count: count, sum: hash}).identity(), fields
	}
	insert := func(id string, version int) string {
		return fmt.Sprintf(`INSERT INTO usage_session_snapshots (id, push_version, usage_messages)
			VALUES ('%s', %d, [(0, 'assistant', NULL, 'claude-test', '', '{"input_tokens":%d}', '', '', '')])`,
			id, version, version)
	}
	f := &finalRows{spec: snapshotsFinalTable}
	requireTrackerFollows(t, store, f, want, []finalRowsStep{
		{name: "first snapshots", sql: []string{"SYSTEM STOP MERGES usage_session_snapshots", insert("a", 1), insert("b", 1)}},
		{name: "new snapshot", sql: []string{insert("a", 2)}},
		{name: "merge alone", sql: []string{"SYSTEM START MERGES usage_session_snapshots", "OPTIMIZE TABLE usage_session_snapshots FINAL"}},
		{name: "snapshot after the merge", sql: []string{"SYSTEM STOP MERGES usage_session_snapshots", insert("b", 3)}},
	})
}

// The price tracker counts only its digest's records, so records under
// other digests change nothing it reports.
func TestFinalRowsFollowOneDigestsPrices(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	want := func(ctx context.Context) (string, map[string]finalFields) {
		var count uint64
		var sum string
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(*)))))
			FROM usage_event_prices FINAL WHERE pricing_digest = 'current'`).Scan(&count, &sum))
		hash, err := parseRowHash(sum)
		require.NoError(t, err)
		return (&finalRows{count: count, sum: hash}).identity(), nil
	}
	insert := func(digest, keys string, cost, version int) string {
		return fmt.Sprintf(`INSERT INTO usage_event_prices (pricing_digest, price_key, token_cost_microdollars, priced, push_version)
			SELECT '%s', arrayJoin([%s]), %d, 1, %d`, digest, keys, cost, version)
	}
	f := &finalRows{spec: pricesFinalTable, digest: "current"}
	requireTrackerFollows(t, store, f, want, []finalRowsStep{
		{name: "first records", sql: []string{"SYSTEM STOP MERGES usage_event_prices", insert("current", "'k1','k2'", 10, 1)}},
		{name: "new record", sql: []string{insert("current", "'k3'", 10, 1)}},
		{name: "repriced record", sql: []string{insert("current", "'k1'", 11, 2)}},
	})
	before := f.identity()
	snapshot, err := store.readPartsSnapshot(t.Context())
	require.NoError(t, err)
	execPreparedUsage(t, store, insert("retired", "'k1','k9'", 99, 5))
	after, err := store.readPartsSnapshot(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, snapshot[chUsagePriceTable].digest, after[chUsagePriceTable].digest)
	change, err := store.prepareFinalRows(t.Context(), f, after[chUsagePriceTable])
	require.NoError(t, err)
	require.Nil(t, change, "records of another digest must not change the tracked ones")
	require.Equal(t, before, f.identity())
}

// Each kind of write that changes what usage coverage reads must change
// the version that keys it, and a merge alone must leave the version and
// the Activity probe as they were.
func TestUsageCoverageVersionInvalidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, _, store := newPreparedUsageStore(t)
	state, err := store.preparedUsageState(ctx)
	require.NoError(t, err)
	require.True(t, state.ready)
	var digest string
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT pricing_digest FROM prepared_usage LIMIT 1 SETTINGS final=0`).Scan(&digest))
	require.NotEmpty(t, digest)
	version := func() string {
		t.Helper()
		v, ok, err := store.usageRowsVersion(ctx, chUsageCoverageTables, digest)
		require.NoError(t, err)
		require.True(t, ok)
		return v
	}
	probe := func() any {
		t.Helper()
		p, err := store.ActivityReportSourceProbe(ctx)
		require.NoError(t, err)
		return p
	}
	merge := func() {
		t.Helper()
		for _, table := range chUsageCoverageTables {
			execPreparedUsage(t, store, "OPTIMIZE TABLE "+table+" FINAL")
		}
	}
	previous, previousProbe := version(), probe()
	merge()
	require.Equal(t, previous, version(), "a merge alone must keep the version")
	require.Equal(t, previousProbe, probe(), "a merge alone must keep the probe")

	for _, change := range []struct {
		name string
		sql  string
	}{
		{"session edit without a message change", `INSERT INTO sessions
			SELECT * REPLACE (push_version + 1 AS push_version, 'renamed' AS display_name)
			FROM sessions ORDER BY id LIMIT 1`},
		{"new snapshot", `INSERT INTO usage_session_snapshots
			SELECT * REPLACE (push_version + 1 AS push_version, revision + 2 AS revision)
			FROM usage_session_snapshots ORDER BY id LIMIT 1`},
		{"price record change", fmt.Sprintf(`INSERT INTO usage_event_prices
			SELECT * REPLACE (push_version + 1 AS push_version, token_cost_microdollars + 1 AS token_cost_microdollars)
			FROM usage_event_prices WHERE pricing_digest = '%s' ORDER BY price_key LIMIT 1`, digest)},
	} {
		execPreparedUsage(t, store, change.sql)
		current := version()
		require.NotEqual(t, previous, current, change.name)
		previous = current
		merge()
		require.Equal(t, previous, version(), "a merge after the %s must keep the version", change.name)
	}

	previousProbe = probe()
	runPreparedUsageRefresh(t, store)
	require.NotEqual(t, previousProbe, probe(), "a prepared usage refresh must change the probe")
}

// The highest message id must match max(id) under FINAL when the rows with
// the highest stored ids were replaced by rows with lower ids.
func TestActivitySourceProbeMaxIDWithReplacedTopRows(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store,
		"SYSTEM STOP MERGES messages",
		`INSERT INTO messages (id, session_id, ordinal, push_version) SELECT 1001 + number, 'a', number, 1 FROM numbers(40)`,
		`INSERT INTO messages (id, session_id, ordinal, push_version) SELECT 1 + number, 'b', number, 1 FROM numbers(3)`,
		// The 20 highest ids of a move to ids below 100.
		`INSERT INTO messages (id, session_id, ordinal, push_version) SELECT number - 19, 'a', number, 2 FROM numbers(20, 20)`,
	)
	got, err := store.ActivityReportSourceProbe(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1020, got.MaxMessageID)

	execPreparedUsage(t, store, `INSERT INTO messages (id, session_id, ordinal, push_version) VALUES (5000, 'b', 0, 2)`)
	got, err = store.ActivityReportSourceProbe(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 5000, got.MaxMessageID)
}

// A part whose highest ids belong to one session and whose many lower ids
// belong to another must give its highest id.
func TestActivitySourceProbeMaxIDFromOnePartOfTwoSessions(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store, `INSERT INTO messages (id, session_id, ordinal, push_version)
		SELECT if(number < 20, 1 + number, 981 + number), if(number < 20, 'a', 'b'), number, 1 FROM numbers(40)`)
	got, err := store.ActivityReportSourceProbe(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1020, got.MaxMessageID)
}

// A merge between the parts snapshot and the read of each part's top ids
// leaves the snapshot naming parts that no longer exist. The highest id
// must still come back, not the zero the missing parts would give.
func TestActivitySourceProbeMaxIDAfterMergeDuringRead(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	ctx := t.Context()
	execPreparedUsage(t, store,
		"SYSTEM STOP MERGES messages",
		`INSERT INTO messages (id, session_id, ordinal, push_version) SELECT 1 + number, 'a', number, 1 FROM numbers(3)`,
		`INSERT INTO messages (id, session_id, ordinal, push_version) VALUES (700, 'b', 0, 1)`,
	)
	snapshot, err := store.readPartsSnapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot["messages"].parts, 2)
	execPreparedUsage(t, store, "SYSTEM START MERGES messages", "OPTIMIZE TABLE messages FINAL")

	got, err := store.maxFinalID(ctx, "messages", snapshot["messages"], &finalIDs{})
	require.NoError(t, err)
	require.EqualValues(t, 700, got)
}

// A coverage check whose parts move while it reads keeps what its trackers
// read, so each retry reads only the new parts. Before, every retry reread
// both tables in full.
func TestUsageCoverageRetryReadsOnlyMovedParts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, syncer, store := newPreparedUsageStore(t)
	fullReads := func() (sessions, snapshots int) {
		t.Helper()
		// A key lookup names its keys in has(...) or selects them in an
		// IN subquery; a full read does neither.
		execPreparedUsage(t, store, "SYSTEM FLUSH LOGS query_log")
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT
			countIf(query LIKE '%sipHash128Reference(tuple(id, push_version, machine))%FROM sessions%'),
			countIf(query LIKE '%sipHash128Reference(tuple(id, revision, push_version))%FROM usage_session_snapshots%')
			FROM system.query_log
			WHERE current_database = currentDatabase() AND type = 'QueryFinish'
				AND query NOT LIKE '%has(%' AND query NOT LIKE '% IN (SELECT %'
				AND query NOT LIKE '%system.query_log%'`).Scan(&sessions, &snapshots))
		return sessions, snapshots
	}
	// A store that has not read the tables yet, as after a restart.
	cold := newTestStore(t, syncer.conn, syncer.target)
	moves := 0
	cold.afterTrackerReads = func() {
		if moves < 2 {
			moves++
			execPreparedUsage(t, store, fmt.Sprintf(`INSERT INTO sessions
				SELECT * REPLACE (concat(id, '-moved-%d') AS id) FROM sessions ORDER BY id LIMIT 1`, moves))
		}
	}
	sessionsBefore, snapshotsBefore := fullReads()
	got, err := cold.readPreparedUsageState(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 2, moves)
	sessionsAfter, snapshotsAfter := fullReads()
	assert.Equal(t, 1, sessionsAfter-sessionsBefore, "full sessions reads")
	assert.Equal(t, 1, snapshotsAfter-snapshotsBefore, "full snapshot reads")

	want, err := store.readPreparedUsageState(ctx, false)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// A full read of kept rows that names parts a merge removes still
// describes the parts it read, and the next check reads only the merged
// part when the read missed the rows. An incremental read whose parts
// vanished cannot tell what it missed, so it is not kept.
func TestFinalRowsSettleAfterMerge(t *testing.T) {
	t.Parallel()
	insert := func(ids string) string {
		return fmt.Sprintf(`INSERT INTO sessions (id, machine, display_name, push_version)
			SELECT arrayJoin([%s]), 'host-a', 'one', 1`, ids)
	}
	merge := []string{"SYSTEM START MERGES sessions", "OPTIMIZE TABLE sessions FINAL", "SYSTEM STOP MERGES sessions"}
	for _, tc := range []struct {
		name string
		// tracked runs before the tracker's first read.
		tracked bool
		// mergeBeforeRead merges the parts between the snapshot and the read.
		mergeBeforeRead bool
		settles         bool
	}{
		{name: "full read after the merge", mergeBeforeRead: true, settles: true},
		{name: "full read before the merge", settles: true},
		{name: "incremental read before the merge", tracked: true, settles: false},
		{name: "incremental read after the merge", tracked: true, mergeBeforeRead: true, settles: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := newFinalRowsStore(t)
			f := &finalRows{spec: sessionsFinalTable}
			execPreparedUsage(t, store, "SYSTEM STOP MERGES sessions", insert("'a','b'"))
			if tc.tracked {
				snapshot, err := store.readPartsSnapshot(ctx)
				require.NoError(t, err)
				change, err := store.prepareFinalRows(ctx, f, snapshot["sessions"])
				require.NoError(t, err)
				f.apply(change)
			}
			execPreparedUsage(t, store, insert("'b','c'"))
			snapshot, err := store.readPartsSnapshot(ctx)
			require.NoError(t, err)
			if tc.mergeBeforeRead {
				execPreparedUsage(t, store, merge...)
			}
			change, err := store.prepareFinalRows(ctx, f, snapshot["sessions"])
			require.NoError(t, err)
			require.Equal(t, !tc.tracked, change.full)
			if !tc.mergeBeforeRead {
				execPreparedUsage(t, store, merge...)
			}
			fresh, err := store.readPartsSnapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.settles, change.settle(fresh["sessions"]))
			if !tc.settles {
				return
			}
			f.apply(change)

			next, err := store.prepareFinalRows(ctx, f, fresh["sessions"])
			require.NoError(t, err)
			require.NotNil(t, next)
			assert.False(t, next.full, "the check after a kept read must not reread the table")
			f.apply(next)
			var count uint64
			var sum string
			require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
				reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(id, push_version, machine)))))
				FROM sessions FINAL`).Scan(&count, &sum))
			require.EqualValues(t, 3, count)
			hash, err := parseRowHash(sum)
			require.NoError(t, err)
			assert.Equal(t, (&finalRows{count: count, sum: hash}).identity(), f.identity())
		})
	}
}

// A table swapped in under the same name starts its block numbers over, so
// its merged part can cover the old table's parts exactly and look like a
// merge of rows already counted. The tracker reads the new table in full.
func TestFinalRowsFollowSwappedTable(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	want := func(ctx context.Context) (string, map[string]finalFields) {
		var count uint64
		var sum string
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(id, push_version, machine)))))
			FROM sessions FINAL`).Scan(&count, &sum))
		hash, err := parseRowHash(sum)
		require.NoError(t, err)
		return (&finalRows{count: count, sum: hash}).identity(), nil
	}
	insert := func(table, ids string, version int, name string) string {
		return fmt.Sprintf(`INSERT INTO %s (id, machine, display_name, push_version)
			SELECT arrayJoin([%s]), 'host-a', '%s', %d`, table, ids, name, version)
	}
	f := &finalRows{spec: sessionsFinalTable}
	requireTrackerFollows(t, store, f, want, []finalRowsStep{
		{name: "first rows", sql: []string{"SYSTEM STOP MERGES sessions", insert("sessions", "'a','b'", 1, "one")}},
		{name: "second insert", sql: []string{insert("sessions", "'c'", 1, "one")}},
		{
			name: "swap in a table whose merged part covers the old blocks",
			sql: []string{
				"CREATE TABLE sessions_swap AS sessions",
				insert("sessions_swap", "'a','b'", 1, "one"),
				insert("sessions_swap", "'c'", 5, "changed"),
				"OPTIMIZE TABLE sessions_swap FINAL",
				"EXCHANGE TABLES sessions AND sessions_swap",
				"DROP TABLE sessions_swap SYNC",
			},
			full: true,
		},
	})
}

// An incremental read covers only the parts of its snapshot. A push that
// lands between the snapshot and the read waits for the next check, which
// reads the key again.
func TestFinalRowsIncrementalReadKeepsToSnapshotParts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newFinalRowsStore(t)
	insert := func(ids string, version int) string {
		return fmt.Sprintf(`INSERT INTO sessions (id, machine, display_name, push_version)
			SELECT arrayJoin([%s]), 'host-a', 'one', %d`, ids, version)
	}
	f := &finalRows{spec: sessionsFinalTable}
	versions := func() map[string]uint64 {
		out := map[string]uint64{}
		for key, r := range f.rows {
			out[key] = r.pushVersion
		}
		return out
	}
	check := func() *finalRowsChange {
		t.Helper()
		snapshot, err := store.readPartsSnapshot(ctx)
		require.NoError(t, err)
		change, err := store.prepareFinalRows(ctx, f, snapshot["sessions"])
		require.NoError(t, err)
		return change
	}
	execPreparedUsage(t, store, "SYSTEM STOP MERGES sessions", insert("'a','b'", 1))
	f.apply(check())
	execPreparedUsage(t, store, insert("'a','c'", 2))
	snapshot, err := store.readPartsSnapshot(ctx)
	require.NoError(t, err)
	execPreparedUsage(t, store, insert("'a'", 3))
	change, err := store.prepareFinalRows(ctx, f, snapshot["sessions"])
	require.NoError(t, err)
	require.False(t, change.full)
	f.apply(change)
	assert.Equal(t, map[string]uint64{"a": 2, "b": 1, "c": 2}, versions())
	assert.EqualValues(t, 3, f.count)

	change = check()
	require.False(t, change.full)
	f.apply(change)
	assert.Equal(t, map[string]uint64{"a": 3, "b": 1, "c": 2}, versions())
	assert.EqualValues(t, 3, f.count)
}

// Merging tiny inserts into a 12,000-row active tail part of usage_event_prices
// (above both the old 8,192 part limit and the 2,000 key limit) must stay
// incremental by diffing the merged part against its cached source, and a pure
// merge of cached parts must run zero ClickHouse tracker queries.
func TestFinalRowsPricesActiveTailMergeStaysIncremental(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newFinalRowsStore(t)
	want := func() string {
		t.Helper()
		var count uint64
		var sum string
		require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(*)))))
			FROM usage_event_prices FINAL WHERE pricing_digest = 'current'`).Scan(&count, &sum))
		hash, err := parseRowHash(sum)
		require.NoError(t, err)
		return (&finalRows{count: count, sum: hash}).identity()
	}
	f := &finalRows{spec: pricesFinalTable, digest: "current"}
	sync := func() *finalRowsChange {
		t.Helper()
		snapshot, err := store.readPartsSnapshot(ctx)
		require.NoError(t, err)
		change, err := store.prepareFinalRows(ctx, f, snapshot[chUsagePriceTable])
		require.NoError(t, err)
		if change != nil {
			f.apply(change)
		}
		return change
	}

	execPreparedUsage(t, store,
		"SYSTEM STOP MERGES usage_event_prices",
		`INSERT INTO usage_event_prices (pricing_digest, price_key, token_cost_microdollars, priced, push_version)
			SELECT 'current', concat('tail-', toString(number)), number, 1, 1 FROM numbers(12000)`,
	)
	initial := sync()
	require.NotNil(t, initial)
	require.True(t, initial.full)
	require.Equal(t, want(), f.identity())

	// Fold 2 new keys, 2 repriced keys, and 1 older-version (losing) key into
	// the 12,000-row active tail part via a merge before the next check.
	execPreparedUsage(t, store,
		`INSERT INTO usage_event_prices (pricing_digest, price_key, token_cost_microdollars, priced, push_version) VALUES
			('current', 'tail-new-1', 50, 1, 2),
			('current', 'tail-new-2', 60, 1, 2),
			('current', 'tail-0', 999, 1, 2),
			('current', 'tail-1', 888, 1, 2),
			('current', 'tail-2', 777, 1, 0)`,
		"SYSTEM START MERGES usage_event_prices",
		"OPTIMIZE TABLE usage_event_prices FINAL",
		"SYSTEM STOP MERGES usage_event_prices",
	)
	change := sync()
	require.NotNil(t, change)
	require.False(t, change.full, "merging tiny inserts into a 12k active tail part must stay incremental")
	require.Equal(t, want(), f.identity())
	require.EqualValues(t, 12002, f.count)

	// A second insert followed by a sync and then a pure merge must combine
	// cached parts in memory with zero tracker queries on the pure merge.
	execPreparedUsage(t, store,
		`INSERT INTO usage_event_prices (pricing_digest, price_key, token_cost_microdollars, priced, push_version)
			VALUES ('current', 'tail-new-3', 70, 1, 3)`,
	)
	change = sync()
	require.NotNil(t, change)
	require.False(t, change.full)
	require.Equal(t, want(), f.identity())

	probesBefore, _ := identityQueryCounts(t, store)
	execPreparedUsage(t, store,
		"SYSTEM START MERGES usage_event_prices",
		"OPTIMIZE TABLE usage_event_prices FINAL",
		"SYSTEM STOP MERGES usage_event_prices",
	)
	change = sync()
	require.NotNil(t, change)
	require.False(t, change.full)
	require.Equal(t, want(), f.identity())
	probesAfter, _ := identityQueryCounts(t, store)
	assert.Equal(t, probesBefore, probesAfter, "pure merge of cached parts must run zero tracker queries")

	// Lightweight delete must fall back to a full read and stay exact.
	execPreparedUsage(t, store,
		"SYSTEM START MERGES usage_event_prices",
		"DELETE FROM usage_event_prices WHERE pricing_digest = 'current' AND price_key = 'tail-0'",
		"SYSTEM STOP MERGES usage_event_prices",
	)
	change = sync()
	require.NotNil(t, change)
	require.True(t, change.full, "lightweight delete must reread the partition")
	require.Equal(t, want(), f.identity())
	require.EqualValues(t, 12002, f.count)
}

// A sessions active tail part larger than 8,192 rows must stay incremental on
// a larger table, and must never hash all 95 columns via tuple(*).
func TestFinalRowsSessionsLargeTailPartStaysIncremental(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store,
		"SYSTEM STOP MERGES sessions",
		`INSERT INTO sessions (id, machine, display_name, push_version)
			SELECT concat('base-', toString(number)), 'host-a', 'base', 1 FROM numbers(30000)`,
	)
	f := &finalRows{spec: sessionsFinalTable}
	sync := func() *finalRowsChange {
		t.Helper()
		snapshot, err := store.readPartsSnapshot(ctx)
		require.NoError(t, err)
		change, err := store.prepareFinalRows(ctx, f, snapshot["sessions"])
		require.NoError(t, err)
		if change != nil {
			f.apply(change)
		}
		return change
	}
	initial := sync()
	require.NotNil(t, initial)
	require.True(t, initial.full)
	require.EqualValues(t, 30000, f.count)

	// Insert 10,000 rows (above the old 8,192 cap, below half of 30,000),
	// rewriting 100 existing sessions and adding 9,900 new ones.
	execPreparedUsage(t, store,
		`INSERT INTO sessions (id, machine, display_name, push_version)
			SELECT if(number < 100, concat('base-', toString(number)), concat('tail-', toString(number))),
				if(number < 50, 'host-b', 'host-a'), 'updated', 2
			FROM numbers(10000)`,
	)
	change := sync()
	require.NotNil(t, change)
	require.False(t, change.full, "10,000-row part on 30,000-row table must stay incremental")
	require.EqualValues(t, 39900, f.count)

	var count uint64
	var sum string
	require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(),
		reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(id, push_version, machine)))))
		FROM sessions FINAL`).Scan(&count, &sum))
	hash, err := parseRowHash(sum)
	require.NoError(t, err)
	assert.Equal(t, (&finalRows{count: count, sum: hash}).identity(), f.identity())

	// Confirm no sessions tracker query hashed tuple(*).
	execPreparedUsage(t, store, "SYSTEM FLUSH LOGS query_log")
	var wildcardQueries uint64
	require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count()
		FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish'
			AND query LIKE '%sipHash128Reference(tuple(*))%FROM sessions%'
			AND query NOT LIKE '%system.query_log%'`).Scan(&wildcardQueries))
	assert.Zero(t, wildcardQueries, "sessions tracker must never hash tuple(*)")
}

// Pushing session metadata edits (display_name, project, soft-delete) without
// changing messages must advance push_version and invalidate usageRowsVersion
// and kept Search results under the narrowed sessions hash.
func TestSessionsNarrowHashInvalidatesCachesOnPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)

	version := func() string {
		t.Helper()
		v, ok, err := store.usageRowsVersion(ctx, []string{"sessions", "messages"}, "")
		require.NoError(t, err)
		require.True(t, ok)
		return v
	}
	prev := version()

	// 1. Rename a session without changing its messages.
	require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, new("Renamed Alpha")))
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	afterRename := version()
	require.NotEqual(t, prev, afterRename, "session rename must invalidate sessions identity")

	page, err := store.Search(ctx, db.SearchFilter{Query: "Renamed Alpha"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, fixtureAlphaID, page.Results[0].SessionID)
	prev = afterRename

	// 2. Soft-delete a session without changing its messages.
	require.NoError(t, local.SoftDeleteSession(ctx, fixtureAlphaID))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	afterDelete := version()
	require.NotEqual(t, prev, afterDelete, "soft-delete must invalidate sessions identity")

	page, err = store.Search(ctx, db.SearchFilter{Query: "Renamed Alpha"})
	require.NoError(t, err)
	assert.Empty(t, page.Results, "soft-deleted session must disappear from cached search")
}
