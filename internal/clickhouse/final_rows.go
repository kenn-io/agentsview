package clickhouse

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

// A finalRows tracker keeps the count and hash sum of the rows a FINAL read
// of one ReplacingMergeTree table returns, and optionally a few fields of
// each key's row. A check after a push reads only the rows of the keys the
// new parts hold, so its cost follows the push instead of the table.
//
// The tracker relates the table's active parts to the parts it last saw.
// Block numbers come from one counter and grow with every insert and
// mutation, and a merge keeps the block range of the parts it combines. A
// new part whose range the vanished parts cover exactly, each already at
// the new part's mutation, is a merge of rows already counted: a merge
// never changes what FINAL returns, so it costs nothing. Any other new
// part holds rows the tracker has not seen. Each key such a part holds is
// read again: its rows in the parts the tracker had already seen give the
// row FINAL returned
// before, and a FINAL read of the key gives the row it returns now. A
// tracker that keeps no per-key rows keeps the rows of small parts (up to
// smallFinalPartRows per part and maxCachedFinalRows total), so a merge
// that folds a small part with unseen inserts diffs the new part against
// its cached sources and queries only the keys that changed. A tracker that
// keeps per-key rows stays incremental across tail merges until changed
// parts hold at least half the table above minKeptIncrementalRows. Anything
// else, such as a mutation, a lightweight delete's patch part, a dropped
// part, or a merge of an uncached large part with unseen rows, rereads the
// whole table.

// finalRowsQueryMark starts the queries a tracker runs, so tests can find
// them in the query log. The log drops it from queries with parameters.
const finalRowsQueryMark = "/* final rows */ "

// smallFinalPartRows is the most rows a part may hold for a non-row-keeping
// tracker to keep its rows in memory, so merges that fold unseen inserts
// into an active tail part stay incremental. A pricing pass writes 20,000-row
// blocks (usagePriceInsertBatch) and background merges fold tiny inserts
// into the active tail part.
const smallFinalPartRows = 131_072

// maxCachedFinalRows caps the total rows a non-row-keeping tracker keeps
// across its cached parts, prioritizing the newest parts (highest maxBlock),
// where ClickHouse merges new inserts.
const maxCachedFinalRows = 262_144

// minKeptIncrementalRows is the floor below which a row-keeping tracker
// always stays incremental even when changed parts cover most of a small
// table. Above it, changed parts holding at least half the tracked rows
// fall back to a full read instead of building an IN set over most of the
// table.
const minKeptIncrementalRows = 8_192

// maxFinalKeys is the most changed keys an incremental check of a tracker
// that keeps no rows reads, which travel in one query parameter; more
// reread the table. A tracker that keeps rows selects its keys on the
// server and has no limit.
const maxFinalKeys = 2_000

// partInfo is one active part of a table, as system.parts lists it.
type partInfo struct {
	name, partition    string
	minBlock, maxBlock int64
	// mutation is the number of the last mutation applied to the part, zero
	// for none.
	mutation int64
	rows     uint64
	// files is the part's hash_of_all_files.
	files string
}

// dataVersion is the block number the part's rows are current as of: its
// last mutation, or its first block when none applied. A mutation numbered
// above it has not reached the part's rows.
func (p partInfo) dataVersion() int64 {
	if p.mutation != 0 {
		return p.mutation
	}
	return p.minBlock
}

// isPatch reports whether the part is a lightweight update's patch part,
// which changes rows of other parts without renaming them.
func (p partInfo) isPatch() bool { return strings.HasPrefix(p.name, "patch-") }

// rowHash is an unsigned 128-bit value: a row hash, a sum of row hashes that
// wraps like sumWithOverflow, or a version.
type rowHash struct{ lo, hi uint64 }

func (h rowHash) add(o rowHash) rowHash {
	lo, carry := bits.Add64(h.lo, o.lo, 0)
	hi, _ := bits.Add64(h.hi, o.hi, carry)
	return rowHash{lo, hi}
}

func (h rowHash) sub(o rowHash) rowHash {
	lo, borrow := bits.Sub64(h.lo, o.lo, 0)
	hi, _ := bits.Sub64(h.hi, o.hi, borrow)
	return rowHash{lo, hi}
}

func (h rowHash) compare(o rowHash) int {
	return cmp.Or(cmp.Compare(h.hi, o.hi), cmp.Compare(h.lo, o.lo))
}

// parseRowHash reads the 16 little-endian bytes reinterpretAsFixedString
// and sipHash128Reference return.
func parseRowHash(b string) (rowHash, error) {
	if len(b) != 16 {
		return rowHash{}, fmt.Errorf("128-bit value has %d bytes", len(b))
	}
	return rowHash{binary.LittleEndian.Uint64([]byte(b[:8])), binary.LittleEndian.Uint64([]byte(b[8:]))}, nil
}

// finalTable describes a table a tracker follows.
type finalTable struct {
	table string
	// key is the leading sorting key column the tracker names rows by.
	key string
	// version is the ReplacingMergeTree version column.
	version string
	// hash lists the columns the row hash covers.
	hash string
	// fields selects the push version, text, and flag kept per key, or is
	// empty to keep none.
	fields string
	// byDigest limits the rows to one pricing digest's partition.
	byDigest bool
}

// finalFields are the fields a tracker keeps of each key's row.
type finalFields struct {
	pushVersion uint64
	text        string
	flag        bool
	hash        rowHash
}

var (
	// Every push stamps a new push_version on each session row it writes,
	// and machine is already selected for usage coverage, so the hash skips
	// the other session columns.
	sessionsFinalTable = finalTable{
		table: "sessions", key: "id", version: "push_version", hash: "id, push_version, machine",
		fields: "push_version, machine, false",
	}
	// The snapshot's revision names its usage arrays and push_version its
	// publication, so the hash skips the arrays.
	snapshotsFinalTable = finalTable{
		table: usageSessionSnapshotTable, key: "id", version: "revision", hash: "id, revision, push_version",
		fields: "push_version, toString(revision), " + chSnapshotPreparesUsage,
	}
	pricesFinalTable = finalTable{
		table: chUsagePriceTable, key: "price_key", version: "push_version", hash: "*", byDigest: true,
	}
)

// finalRow is one stored row of a tracked key.
type finalRow struct {
	key     string
	version rowHash
	// block and offset order rows of equal version: FINAL keeps the last
	// inserted, which is in the part with the higher blocks, and within a
	// part the later row.
	block  int64
	offset uint64
	hash   rowHash
}

// finalRows is the state of one tracker. The usageVersions mutex guards it.
type finalRows struct {
	spec   finalTable
	digest string
	// partition is the partition id of the digest's rows, found once rows
	// exist; noPartitionAt is the table's parts digest at which none did.
	partition, noPartitionAt string
	// parts are the parts the state was derived from; nil before the first
	// read. uuid names the table they belonged to.
	parts map[string]partInfo
	uuid  string
	count uint64
	sum   rowHash
	// cached holds the rows of the small parts in parts, by part name, for
	// a tracker that keeps no rows.
	cached map[string][]finalRow
	// rows holds each key's row when spec.fields is set.
	rows map[string]finalFields
}

// keepsRows reports whether the tracker keeps each key's row, which then
// gives the row FINAL returned before a change.
func (f *finalRows) keepsRows() bool { return f.spec.fields != "" }

// identity names the rows the state counts.
func (f *finalRows) identity() string {
	return fmt.Sprintf("(%d,%016x%016x)", f.count, f.sum.hi, f.sum.lo)
}

// finalRowsChange is a new state for a tracker, applied once the parts it
// was read from proved stable.
type finalRowsChange struct {
	// full replaces cached and rows; otherwise cached adds parts and set
	// updates rows.
	full   bool
	parts  map[string]partInfo
	uuid   string
	count  uint64
	sum    rowHash
	cached map[string][]finalRow
	rows   map[string]finalFields
	set    map[string]finalFields
	// rowParts names the parts that gave a full read of kept rows at
	// least one returned row; see settle.
	rowParts map[string]bool
}

// settle checks the change against fresh, the table's parts after the
// reads, and reports whether the change still describes the rows of its
// parts. The reads named their parts, so a part that went inactive
// before a read started gave it no rows. A part still active in fresh
// was active through every read. A full read of kept rows lists the parts
// its returned rows came from. A vanished part that returned a row was
// read, so it stays. A vanished part that returned none changed no
// returned row whether or not the read saw it, so the change drops it
// from its parts and still holds; a later check reads the keys of the
// part its rows moved to. Any other change with a vanished part may miss
// rows, and settle reports false.
func (c *finalRowsChange) settle(fresh tableParts) bool {
	active := make(map[string]partInfo, len(fresh.parts))
	for _, p := range fresh.parts {
		active[p.name] = p
	}
	var dropped []string
	for name, p := range c.parts {
		if active[name] == p {
			continue
		}
		switch {
		case !c.full || c.rowParts == nil:
			return false
		case !c.rowParts[name]:
			dropped = append(dropped, name)
		}
	}
	if len(dropped) > 0 {
		c.parts = maps.Clone(c.parts)
		for _, name := range dropped {
			delete(c.parts, name)
		}
	}
	return true
}

func (f *finalRows) apply(c *finalRowsChange) {
	f.parts, f.uuid, f.count, f.sum = c.parts, c.uuid, c.count, c.sum
	if c.full {
		f.cached, f.rows = c.cached, c.rows
		return
	}
	maps.DeleteFunc(f.cached, func(name string, _ []finalRow) bool { _, ok := c.parts[name]; return !ok })
	if len(c.cached) > 0 {
		if f.cached == nil {
			f.cached = make(map[string][]finalRow, len(c.cached))
		}
		maps.Copy(f.cached, c.cached)
	}
	evictCachedParts(f.cached, c.parts, maxCachedFinalRows)
	if f.rows != nil {
		maps.Copy(f.rows, c.set)
	}
}

// filter returns the condition limiting a read to the tracked rows.
func (f *finalRows) filter() string {
	if f.spec.byDigest {
		return "pricing_digest = {final_digest:String}"
	}
	return "1"
}

// queryContext adds the parameters a tracker query names.
func (f *finalRows) queryContext(ctx context.Context, keys []string) context.Context {
	params := chdriver.Parameters{"final_digest": f.digest}
	if keys != nil {
		params["final_keys"] = chStringArrayLiteral(keys)
	}
	return chdriver.Context(ctx, chdriver.WithParameters(params))
}

func partsClause(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = chStringLiteral(name)
	}
	return "_part IN (" + strings.Join(quoted, ",") + ")"
}

// prepareFinalRows reads what changed since the tracker's state, against
// the table's parts in the snapshot. It returns nil when nothing did.
func (s *Store) prepareFinalRows(ctx context.Context, f *finalRows, tp tableParts) (*finalRowsChange, error) {
	cur, err := s.finalRowsParts(ctx, f, tp)
	if err != nil {
		return nil, err
	}
	// Block numbers relate parts only within one table. A table swapped in
	// under the same name, such as the rebuilt snapshot table, needs a full
	// read. A table without parts lists no uuid, and a state without parts
	// has nothing to relate, so it reads incrementally.
	sameTable := f.parts != nil && (len(f.parts) == 0 || f.uuid == tp.uuid)
	if sameTable && maps.EqualFunc(f.parts, cur, func(a, b partInfo) bool { return a == b }) {
		return nil, nil
	}
	read := func() (*finalRowsChange, error) {
		if sameTable {
			if plan, ok := f.plan(cur); ok {
				return s.readFinalRowsPlan(ctx, f, cur, plan)
			}
		}
		return s.readFinalRows(ctx, f, cur, true)
	}
	change, err := read()
	if err != nil {
		return nil, err
	}
	change.uuid = tp.uuid
	return change, nil
}

// finalRowsParts returns the parts that can hold the tracked rows.
func (s *Store) finalRowsParts(ctx context.Context, f *finalRows, tp tableParts) (map[string]partInfo, error) {
	if f.spec.byDigest && f.partition == "" && f.noPartitionAt != tp.digest {
		var partition string
		err := s.queryRowContext(f.queryContext(ctx, nil), finalRowsQueryMark+`SELECT _partition_id FROM `+
			f.spec.table+` WHERE `+f.filter()+` LIMIT 1 SETTINGS final=0`).Scan(&partition)
		switch {
		case err == nil:
			f.partition = partition
		case errors.Is(err, sql.ErrNoRows):
			f.noPartitionAt = tp.digest
		default:
			return nil, fmt.Errorf("finding %s partition: %w", f.spec.table, err)
		}
	}
	cur := map[string]partInfo{}
	if f.spec.byDigest && f.partition == "" {
		return cur, nil
	}
	for _, p := range tp.parts {
		if !f.spec.byDigest || p.partition == f.partition {
			cur[p.name] = p
		}
	}
	return cur, nil
}

// finalChangedPart pairs a new part holding rows the state has not seen
// with the vanished cached parts it replaced.
type finalChangedPart struct {
	part     partInfo
	replaced []string
}

// finalMergedPart pairs a pure-merge part with the vanished cached parts
// whose rows combine into it without querying ClickHouse.
type finalMergedPart struct {
	part    partInfo
	sources []string
}

// finalRowsPlan is an incremental check: the new parts holding rows the
// state has not seen, the pure-merge parts that can be combined from kept
// rows in memory, and the new parts whose rows to read and keep.
type finalRowsPlan struct {
	changed []finalChangedPart
	merged  []finalMergedPart
	keep    []partInfo
}

// plan relates cur to the state's parts. It reports false when only a
// full read can tell what changed.
func (f *finalRows) plan(cur map[string]partInfo) (finalRowsPlan, bool) {
	var plan finalRowsPlan
	var appeared, vanished []partInfo
	for name, p := range cur {
		if _, ok := f.parts[name]; !ok {
			if p.isPatch() {
				return plan, false
			}
			appeared = append(appeared, p)
		}
	}
	for name, p := range f.parts {
		if _, ok := cur[name]; !ok && !p.isPatch() {
			vanished = append(vanished, p)
		}
	}
	consumed := map[string]bool{}
	var changedRows uint64
	for _, p := range appeared {
		var sources []partInfo
		for _, q := range vanished {
			if q.partition == p.partition && q.minBlock >= p.minBlock && q.maxBlock <= p.maxBlock {
				sources = append(sources, q)
			}
		}
		for name, q := range f.parts {
			if _, kept := cur[name]; kept && !q.isPatch() && q.partition == p.partition &&
				q.minBlock <= p.maxBlock && p.minBlock <= q.maxBlock {
				return plan, false
			}
		}
		mutation := int64(0)
		for _, q := range sources {
			mutation = max(mutation, q.mutation)
			consumed[q.name] = true
		}
		// A source that had not yet taken the merged part's mutation was
		// mutated after the state read it, which can change its rows.
		if p.mutation != mutation || slices.ContainsFunc(sources, func(q partInfo) bool {
			return q.dataVersion() < p.mutation
		}) {
			return plan, false
		}
		if coversBlocks(sources, p) {
			if !f.keepsRows() && p.rows <= smallFinalPartRows && allCached(f.cached, sources) {
				plan.merged = append(plan.merged, finalMergedPart{part: p, sources: partNames(sources)})
			}
			continue
		}
		if f.keepsRows() {
			changedRows += p.rows
			plan.changed = append(plan.changed, finalChangedPart{part: p})
			continue
		}
		if p.rows > smallFinalPartRows {
			return plan, false
		}
		// A merge drops no key FINAL returns, so the part holds every key
		// its sources did; only the rows they returned before are needed.
		replaced := make([]string, len(sources))
		for i, q := range sources {
			if _, ok := f.cached[q.name]; !ok {
				return plan, false
			}
			replaced[i] = q.name
		}
		plan.keep = append(plan.keep, p)
		plan.changed = append(plan.changed, finalChangedPart{part: p, replaced: replaced})
	}
	for _, q := range vanished {
		if !consumed[q.name] {
			return plan, false
		}
	}
	if f.keepsRows() && changedRows > minKeptIncrementalRows && changedRows >= f.count/2 {
		return plan, false
	}
	return plan, true
}

func allCached(cached map[string][]finalRow, parts []partInfo) bool {
	for _, p := range parts {
		if _, ok := cached[p.name]; !ok {
			return false
		}
	}
	return true
}

func partNames(parts []partInfo) []string {
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = p.name
	}
	return names
}

// comparePartsNewest orders parts with higher block numbers first so the
// active tail parts ClickHouse merges new inserts into stay cached.
func comparePartsNewest(a, b partInfo) int {
	return cmp.Or(cmp.Compare(b.maxBlock, a.maxBlock), cmp.Compare(b.minBlock, a.minBlock), cmp.Compare(b.name, a.name))
}

func selectCachedParts(parts []partInfo, budget uint64) []partInfo {
	slices.SortFunc(parts, comparePartsNewest)
	var kept []partInfo
	var total uint64
	for _, p := range parts {
		if total+p.rows > budget {
			continue
		}
		total += p.rows
		kept = append(kept, p)
	}
	return kept
}

func evictCachedParts(cached map[string][]finalRow, parts map[string]partInfo, budget uint64) {
	var total uint64
	for _, rows := range cached {
		total += uint64(len(rows))
	}
	if total <= budget {
		return
	}
	names := slices.SortedFunc(maps.Keys(cached), func(a, b string) int {
		return comparePartsNewest(parts[b], parts[a])
	})
	for _, name := range names {
		if total <= budget {
			break
		}
		total -= uint64(len(cached[name]))
		delete(cached, name)
	}
}

// coversBlocks reports whether the parts cover p's block range exactly,
// with no block the state did not see.
func coversBlocks(parts []partInfo, p partInfo) bool {
	if len(parts) == 0 {
		return false
	}
	parts = slices.SortedFunc(slices.Values(parts), func(a, b partInfo) int { return cmp.Compare(a.minBlock, b.minBlock) })
	next := p.minBlock
	for _, q := range parts {
		if q.minBlock != next {
			return false
		}
		next = q.maxBlock + 1
	}
	return next == p.maxBlock+1
}

// readFinalRowsPlan reads the rows an incremental plan names.
func (s *Store) readFinalRowsPlan(
	ctx context.Context, f *finalRows, cur map[string]partInfo, plan finalRowsPlan,
) (*finalRowsChange, error) {
	change := &finalRowsChange{parts: cur, count: f.count, sum: f.sum}
	if f.keepsRows() {
		return s.readKeptFinalRowsPlan(ctx, f, cur, plan, change)
	}
	kept, err := s.readFinalPartRows(ctx, f, plan.keep)
	if err != nil {
		return nil, err
	}
	for _, mp := range plan.merged {
		winners := finalWinners(cachedPartRows(f.cached, mp.sources))
		mergedRows := make([]finalRow, 0, len(winners))
		for _, r := range winners {
			r.block = mp.part.minBlock
			r.offset = 0
			mergedRows = append(mergedRows, r)
		}
		kept[mp.part.name] = mergedRows
	}
	change.cached = kept
	// Diff each changed part against the vanished cached sources it replaced:
	// no kept part overlaps [p.minBlock, p.maxBlock], so a key with the same
	// winning version and hash keeps the same relative order against every
	// other part in cur and cannot change what FINAL returns.
	keySet := map[string]bool{}
	for _, cp := range plan.changed {
		afterPart := finalWinners(kept[cp.part.name])
		if len(cp.replaced) == 0 {
			for key := range afterPart {
				keySet[key] = true
			}
			continue
		}
		beforePart := finalWinners(cachedPartRows(f.cached, cp.replaced))
		for key, a := range afterPart {
			if b, ok := beforePart[key]; !ok || a.version != b.version || a.hash != b.hash {
				keySet[key] = true
			}
		}
		for key := range beforePart {
			if _, ok := afterPart[key]; !ok {
				keySet[key] = true
			}
		}
	}
	if len(keySet) > maxFinalKeys {
		return s.readFinalRows(ctx, f, cur, true)
	}
	if len(keySet) == 0 {
		return change, nil
	}
	keys := slices.Sorted(maps.Keys(keySet))
	changed := make(map[string]bool, len(plan.changed))
	for _, cp := range plan.changed {
		changed[cp.part.name] = true
	}
	var seen []string
	for name := range cur {
		if !changed[name] {
			seen = append(seen, name)
		}
	}
	before, err := s.lookupFinalRows(ctx, f, keys, seen, cur)
	if err != nil {
		return nil, err
	}
	for _, cp := range plan.changed {
		for _, name := range cp.replaced {
			for _, r := range f.cached[name] {
				if keySet[r.key] {
					before = append(before, r)
				}
			}
		}
	}
	after, err := s.readFinalKeys(ctx, f, keys, slices.Collect(maps.Keys(cur)))
	if err != nil {
		return nil, err
	}
	winners := finalWinners(before)
	change.count = change.count - uint64(len(winners)) + uint64(len(after))
	for _, r := range winners {
		change.sum = change.sum.sub(r.hash)
	}
	for _, r := range after {
		change.sum = change.sum.add(r.hash)
	}
	return change, nil
}

// readKeptFinalRowsPlan reads an incremental plan for a tracker that keeps
// each key's row, which is the row FINAL returned before.
func (s *Store) readKeptFinalRowsPlan(
	ctx context.Context, f *finalRows, cur map[string]partInfo, plan finalRowsPlan, change *finalRowsChange,
) (*finalRowsChange, error) {
	if len(plan.changed) == 0 {
		return change, nil
	}
	names := make([]string, len(plan.changed))
	for i, cp := range plan.changed {
		names[i] = cp.part.name
	}
	// The keys of the changed parts stay on the server: a subquery selects
	// them, so the query text does not grow with their number. The _part
	// lists drop a part before FINAL reads it, and settle discards the
	// change if a part merged away during the read, so every key a changed
	// part holds comes back with the row FINAL keeps for it. No tracked
	// table has an is_deleted column, so FINAL drops no key.
	keys := `SELECT ` + f.spec.key + ` FROM ` + f.spec.table + ` WHERE ` + f.filter() + ` AND ` +
		partsClause(names) + ` SETTINGS final=0`
	after, err := s.scanFinalKeys(f.queryContext(ctx, nil), finalRowsQueryMark+`SELECT `+f.finalColumns()+
		` FROM `+f.spec.table+` WHERE `+f.filter()+` AND `+f.spec.key+` IN (`+keys+`) AND `+
		partsClause(slices.Collect(maps.Keys(cur))), true, nil)
	if err != nil {
		return nil, err
	}
	change.set = make(map[string]finalFields, len(after))
	for key, r := range after {
		if old, ok := f.rows[key]; ok {
			change.count--
			change.sum = change.sum.sub(old.hash)
		}
		change.count++
		change.sum = change.sum.add(r.hash)
		change.set[key] = r.fields
	}
	return change, nil
}

// cachedPartRows returns the cached rows across names without copying when
// only one part is named.
func cachedPartRows(cached map[string][]finalRow, names []string) []finalRow {
	if len(names) == 1 {
		return cached[names[0]]
	}
	var total int
	for _, name := range names {
		total += len(cached[name])
	}
	rows := make([]finalRow, 0, total)
	for _, name := range names {
		rows = append(rows, cached[name]...)
	}
	return rows
}

// finalWinners returns, per key, the row FINAL keeps: the highest version,
// then the last inserted.
func finalWinners(rows []finalRow) map[string]finalRow {
	winners := make(map[string]finalRow, len(rows))
	for _, r := range rows {
		w, ok := winners[r.key]
		if !ok || cmp.Or(r.version.compare(w.version), cmp.Compare(r.block, w.block), cmp.Compare(r.offset, w.offset)) > 0 {
			winners[r.key] = r
		}
	}
	return winners
}

func (f *finalRows) rowColumns() string {
	return f.spec.key + ", reinterpretAsFixedString(toUInt128(" + f.spec.version + ")), _part_offset, " +
		"sipHash128Reference(tuple(" + f.spec.hash + "))"
}

// readFinalPartRows reads the stored rows of the parts, by part name. Every
// part gets an entry, so an empty one is kept too.
func (s *Store) readFinalPartRows(ctx context.Context, f *finalRows, parts []partInfo) (map[string][]finalRow, error) {
	out := make(map[string][]finalRow, len(parts))
	if len(parts) == 0 {
		return out, nil
	}
	known := make(map[string]partInfo, len(parts))
	names := make([]string, len(parts))
	for i, p := range parts {
		known[p.name], names[i] = p, p.name
		if p.rows > 0 {
			out[p.name] = make([]finalRow, 0, p.rows)
		} else {
			out[p.name] = nil
		}
	}
	err := s.scanFinalRows(f.queryContext(ctx, nil), finalRowsQueryMark+`SELECT `+f.rowColumns()+`, _part FROM `+
		f.spec.table+` WHERE `+f.filter()+` AND `+partsClause(names)+` SETTINGS final=0`, known,
		func(part string, r finalRow) { out[part] = append(out[part], r) })
	if err != nil {
		return nil, err
	}
	// Keep only the per-key winner within each cached part; a losing row in
	// the same part can never win FINAL against other parts.
	for name, rows := range out {
		if len(rows) > 1 {
			winners := finalWinners(rows)
			if len(winners) < len(rows) {
				out[name] = slices.Collect(maps.Values(winners))
			}
		}
	}
	return out, nil
}

// lookupFinalRows reads the stored rows of the keys in the named parts.
func (s *Store) lookupFinalRows(
	ctx context.Context, f *finalRows, keys, names []string, cur map[string]partInfo,
) ([]finalRow, error) {
	if len(names) == 0 {
		return nil, nil
	}
	var out []finalRow
	err := s.scanFinalRows(f.queryContext(ctx, keys), finalRowsQueryMark+`SELECT `+f.rowColumns()+`, _part FROM `+
		f.spec.table+` WHERE `+f.filter()+` AND has({final_keys:Array(String)}, `+f.spec.key+`) AND `+
		partsClause(names)+` SETTINGS final=0`, cur, func(_ string, r finalRow) { out = append(out, r) })
	return out, err
}

func (s *Store) scanFinalRows(
	ctx context.Context, query string, parts map[string]partInfo, add func(part string, r finalRow),
) error {
	rows, err := s.queryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("reading %s rows: %w", query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var r finalRow
		var version, hash, part string
		if err := rows.Scan(&r.key, &version, &r.offset, &hash, &part); err != nil {
			return fmt.Errorf("scanning tracked row: %w", err)
		}
		if r.version, err = parseRowHash(version); err != nil {
			return fmt.Errorf("reading tracked row version: %w", err)
		}
		if r.hash, err = parseRowHash(hash); err != nil {
			return fmt.Errorf("reading tracked row hash: %w", err)
		}
		r.block = parts[part].minBlock
		add(part, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating tracked rows: %w", err)
	}
	return nil
}

// finalKeyRow is the row FINAL returns for a key.
type finalKeyRow struct {
	hash   rowHash
	fields finalFields
}

func (f *finalRows) finalColumns() string {
	columns := f.spec.key + ", sipHash128Reference(tuple(" + f.spec.hash + "))"
	if f.spec.fields != "" {
		columns += ", " + f.spec.fields
	}
	return columns
}

// readFinalKeys reads the rows FINAL returns for the keys over the named
// parts.
func (s *Store) readFinalKeys(ctx context.Context, f *finalRows, keys, names []string) (map[string]finalKeyRow, error) {
	return s.scanFinalKeys(f.queryContext(ctx, keys), finalRowsQueryMark+`SELECT `+f.finalColumns()+` FROM `+
		f.spec.table+` WHERE `+f.filter()+` AND has({final_keys:Array(String)}, `+f.spec.key+`) AND `+
		partsClause(names), f.spec.fields != "", nil)
}

// scanFinalKeys scans the rows of query. With rowParts set, the query
// selects _part last and rowParts records each part a row came from.
func (s *Store) scanFinalKeys(
	ctx context.Context, query string, withFields bool, rowParts map[string]bool,
) (map[string]finalKeyRow, error) {
	rows, err := s.queryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", query, err)
	}
	defer rows.Close()
	out := map[string]finalKeyRow{}
	for rows.Next() {
		var key, hash, part string
		var r finalKeyRow
		targets := []any{&key, &hash}
		if withFields {
			targets = append(targets, &r.fields.pushVersion, &r.fields.text, &r.fields.flag)
		}
		if rowParts != nil {
			targets = append(targets, &part)
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, fmt.Errorf("scanning tracked key: %w", err)
		}
		if rowParts != nil {
			rowParts[part] = true
		}
		if r.hash, err = parseRowHash(hash); err != nil {
			return nil, fmt.Errorf("reading tracked key hash: %w", err)
		}
		r.fields.hash = r.hash
		out[key] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating tracked keys: %w", err)
	}
	return out, nil
}

// readFinalRows reads the whole tracked state. With restrict it reads only
// cur's parts, so the state can be kept once they prove stable; without it
// reads whatever is active, for a state used once.
func (s *Store) readFinalRows(ctx context.Context, f *finalRows, cur map[string]partInfo, restrict bool) (*finalRowsChange, error) {
	change := &finalRowsChange{full: true, parts: cur, cached: map[string][]finalRow{}}
	if f.spec.fields != "" {
		change.rows = map[string]finalFields{}
	}
	if restrict && len(cur) == 0 {
		return change, nil
	}
	where := f.filter()
	if restrict {
		where += " AND " + partsClause(slices.Collect(maps.Keys(cur)))
	}
	if f.spec.fields != "" {
		columns := f.finalColumns()
		if restrict {
			// The parts the rows came from let settle keep the read when
			// one of cur's parts vanished as it ran.
			change.rowParts = map[string]bool{}
			columns += ", _part"
		}
		rows, err := s.scanFinalKeys(f.queryContext(ctx, nil), finalRowsQueryMark+`SELECT `+columns+
			` FROM `+f.spec.table+` WHERE `+where, true, change.rowParts)
		if err != nil {
			return nil, err
		}
		change.count = uint64(len(rows))
		for key, r := range rows {
			change.sum = change.sum.add(r.hash)
			change.rows[key] = r.fields
		}
	} else {
		var sum string
		err := s.queryRowContext(f.queryContext(ctx, nil), finalRowsQueryMark+`SELECT count(),
			reinterpretAsFixedString(sumWithOverflow(reinterpretAsUInt128(sipHash128Reference(tuple(`+f.spec.hash+`)))))
			FROM `+f.spec.table+` WHERE `+where).Scan(&change.count, &sum)
		if err != nil {
			return nil, fmt.Errorf("counting %s rows: %w", f.spec.table, err)
		}
		if change.sum, err = parseRowHash(sum); err != nil {
			return nil, fmt.Errorf("reading %s row sum: %w", f.spec.table, err)
		}
	}
	if !restrict || f.keepsRows() {
		return change, nil
	}
	var small []partInfo
	for _, p := range cur {
		if p.rows <= smallFinalPartRows && !p.isPatch() {
			small = append(small, p)
		}
	}
	kept, err := s.readFinalPartRows(ctx, f, selectCachedParts(small, maxCachedFinalRows))
	if err != nil {
		return nil, err
	}
	change.cached = kept
	return change, nil
}
