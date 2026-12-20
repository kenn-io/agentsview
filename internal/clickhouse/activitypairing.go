package clickhouse

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"
	"unique"
	"unsafe"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"golang.org/x/sync/errgroup"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/stringutil"
)

// clickActivityMessage is one message's pairing input. Role and model
// repeat across messages, so they are interned handles. Timestamps are
// kept as microseconds since the epoch, the precision of the UTC
// DateTime64(6) columns they are read from. counted marks a message the
// Activity message counts include: neither a system entry nor a tool result.
type clickActivityMessage struct {
	ordinal     int
	us          int64
	role, model unique.Handle[string]
	counted     bool
}

// noTimestamp marks a message without a timestamp.
const noTimestamp = math.MinInt64

var (
	assistantRole = unique.Make("assistant")
	userRole      = unique.Make("user")
	noModel       = unique.Make("")
)

func (m clickActivityMessage) stamped() bool { return m.us != noTimestamp }

func (m clickActivityMessage) at() time.Time { return time.UnixMicro(m.us).UTC() }

type clickActivityTerminal struct {
	ordinal, callIndex, eventIndex int
	us                             int64
}

func (e clickActivityTerminal) at() time.Time { return time.UnixMicro(e.us).UTC() }

type clickOrderedCandidate struct {
	activity.IntervalCandidate
	callIndex, eventIndex int
}

// activitySessionInputs are one session's pairing inputs: every message
// in ordinal order and every terminal tool event with a timestamp in time
// order. They depend only on the session's push version, not on the query.
type activitySessionInputs struct {
	messages []clickActivityMessage
	events   []clickActivityTerminal
}

// activitySessionDerived is what a report needs of one session at one push
// version and gap cap: its activity runs and the times of the messages the
// report counts. Neither depends on the report range.
type activitySessionDerived struct {
	pushVersion uint64
	gapCap      float64
	runs        activity.SessionRuns
	// users and assistants are the ascending Unix microsecond timestamps of
	// the counted user and assistant messages.
	users, assistants []int64
}

func (d activitySessionDerived) bytes(id string) int64 {
	// 48 bytes stand in for the map entry and the eviction order slot.
	return int64(unsafe.Sizeof(d)) + d.runs.Bytes() + 8*int64(len(d.users)+len(d.assistants)) +
		int64(len(id)) + 48
}

// activitySessionMemo keeps each session's derived activity per push
// version, so a report reads and pairs only the sessions a push changed.
type activitySessionMemo struct {
	mu       sync.Mutex
	entries  map[string]activitySessionDerived
	order    []string
	bytes    int64
	maxBytes int64
}

// activitySessionMemoBytes is the default bound on kept entries. A report over
// every session should find them all kept: a bound below what a report reads
// evicts each session before the next report reaches it, so every report reads
// them all again. Operators can override this with activity_session_memo_mib.
const activitySessionMemoBytes = 256 << 20

func (m *activitySessionMemo) limit() int64 {
	if m.maxBytes > 0 {
		return m.maxBytes
	}
	return activitySessionMemoBytes
}

func (m *activitySessionMemo) lookup(id string, pushVersion uint64, gapCap float64) (activitySessionDerived, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[id]
	if !ok || entry.pushVersion != pushVersion || entry.gapCap != gapCap {
		return activitySessionDerived{}, false
	}
	return entry, true
}

func (m *activitySessionMemo) lookupBatch(
	ids []string, versions map[string]uint64, gapCap float64,
) (map[string]activitySessionDerived, []string) {
	derived := make(map[string]activitySessionDerived, len(ids))
	var uncached []string
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if entry, ok := m.entries[id]; ok && entry.pushVersion == versions[id] && entry.gapCap == gapCap {
			derived[id] = entry
			continue
		}
		uncached = append(uncached, id)
	}
	return derived, uncached
}

func (m *activitySessionMemo) store(id string, entry activitySessionDerived) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeLocked(id, entry)
}

func (m *activitySessionMemo) storeBatch(batches []map[string]activitySessionDerived, versions map[string]uint64, dst map[string]activitySessionDerived) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, batch := range batches {
		for id, entry := range batch {
			entry.pushVersion = versions[id]
			m.storeLocked(id, entry)
			dst[id] = entry
		}
	}
}

func (m *activitySessionMemo) storeLocked(id string, entry activitySessionDerived) {
	if m.entries == nil {
		m.entries = map[string]activitySessionDerived{}
	}
	if old, ok := m.entries[id]; ok {
		m.bytes -= old.bytes(id)
	} else {
		m.order = append(m.order, id)
	}
	m.entries[id] = entry
	m.bytes += entry.bytes(id)
	limit := m.limit()
	for m.bytes > limit && len(m.order) > 1 {
		oldest := m.order[0]
		m.bytes -= m.entries[oldest].bytes(oldest)
		delete(m.entries, oldest)
		m.order = m.order[1:]
	}
}

// activityReportDerived returns the derived activity of the candidate
// sessions. versions gives each candidate's push version; sessions kept at
// that version and gap cap are not read again.
func (s *Store) activityReportDerived(
	ctx context.Context, ids []string, versions map[string]uint64, gapCap float64,
) (map[string]activitySessionDerived, error) {
	derived, uncached := s.activitySessions.lookupBatch(ids, versions, gapCap)
	if len(uncached) == 0 {
		return derived, nil
	}
	s.activityInputQueries.Add(1)
	parts := activityPairingRanges(uncached, s.pairingMaxSlices(), s.pairingSliceSessions())
	batches := make([]map[string]activitySessionDerived, len(parts))
	g, readCtx := errgroup.WithContext(ctx)
	for i, part := range parts {
		g.Go(func() error {
			var err error
			batches[i], err = s.readAndDeriveActivitySlice(readCtx, part, gapCap)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	s.activitySessions.storeBatch(batches, versions, derived)
	return derived, nil
}

// activityPairingIDsTable builds the per-slice external table mapping each
// session ID in ids to its 0-based index in ids. Returning p.idx (UInt32)
// instead of session_id (String) avoids repeating 36-byte session IDs on
// every message and terminal-event row over the wire and in Go.
func activityPairingIDsTable(ids []string) (*ext.Table, error) {
	table, err := ext.NewTable("activity_pairing_ids",
		ext.Column("id", "String"),
		ext.Column("idx", "UInt32"),
	)
	if err != nil {
		return nil, fmt.Errorf("creating activity_pairing_ids table: %w", err)
	}
	for i, id := range ids {
		if err := table.Append(id, uint32(i)); err != nil {
			return nil, fmt.Errorf("populating activity_pairing_ids table: %w", err)
		}
	}
	return table, nil
}

// readAndDeriveActivitySlice reads one contiguous session-ID range's terminal
// events and messages on the native connection and derives each session as its
// message group completes, reusing one message scratch buffer and one deriver
// per slice so raw message inputs never pile up across the full archive.
func (s *Store) readAndDeriveActivitySlice(
	ctx context.Context, ids []string, gapCap float64,
) (map[string]activitySessionDerived, error) {
	table, err := activityPairingIDsTable(ids)
	if err != nil {
		return nil, err
	}
	sliceCtx := chdriver.Context(ctx, chdriver.WithExternalTable(table))
	minID, maxID := slices.Min(ids), slices.Max(ids)
	events, err := s.readActivityTerminalEventsWithTable(sliceCtx, ids, minID, maxID)
	if err != nil {
		return nil, err
	}
	deriver := newActivityDeriver(gapCap)
	out := make(map[string]activitySessionDerived, len(ids))
	if err := s.scanActivityMessagesWithTable(sliceCtx, ids, minID, maxID, func(id string, msgs []clickActivityMessage) error {
		out[id] = deriver.derive(id, activitySessionInputs{messages: msgs, events: events[id]})
		delete(events, id)
		return nil
	}); err != nil {
		return nil, err
	}
	for id, es := range events {
		out[id] = deriver.derive(id, activitySessionInputs{events: es})
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			out[id] = activitySessionDerived{gapCap: gapCap}
		}
	}
	return out, nil
}

// activityPairingSliceSessions is the default fewest sessions worth a slice of
// their own in a pairing read; operators can override it with
// activity_pairing_slice_sessions.
const activityPairingSliceSessions = 1024

// activityPairingMaxSlices is the default cap on concurrent range slices in a
// pairing read. Because slices partition the primary key (session_id) into
// contiguous ranges, ClickHouse's sparse primary index prunes other slices'
// granules and total scanned rows stay ~1x across slices. Operators can
// override this with activity_pairing_max_slices.
const activityPairingMaxSlices = 8

func (s *Store) pairingMaxSlices() int {
	if s.activityPairingMaxSlices > 0 {
		return s.activityPairingMaxSlices
	}
	return activityPairingMaxSlices
}

func (s *Store) pairingSliceSessions() int {
	if s.activityPairingSliceSessions > 0 {
		return s.activityPairingSliceSessions
	}
	return activityPairingSliceSessions
}

// activityPairingRanges sorts and deduplicates ids and splits them into
// contiguous primary-key ranges so each slice scans only its own granules of
// messages and tool_result_events.
func activityPairingRanges(ids []string, maxSlices, sliceSessions int) [][]string {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	maxSlices = max(1, maxSlices)
	sliceSessions = max(1, sliceSessions)
	n := min(maxSlices, (len(sorted)+sliceSessions-1)/sliceSessions)
	n = max(1, min(n, len(sorted)))
	parts := make([][]string, n)
	for i := range n {
		start := i * len(sorted) / n
		end := (i + 1) * len(sorted) / n
		parts[i] = sorted[start:end]
	}
	return parts
}

// activitySessionMessages is one session's pairing messages in ordinal order.
type activitySessionMessages struct {
	id       string
	messages []clickActivityMessage
}

// readActivitySessionInputs reads every message and every timestamped
// terminal tool event of the sessions in ids, partitioned into contiguous
// session_id ranges so ClickHouse prunes granules per slice.
func (s *Store) readActivitySessionInputs(ctx context.Context, ids []string) (map[string]activitySessionInputs, error) {
	s.activityInputQueries.Add(1)
	read := make(map[string]activitySessionInputs, len(ids))
	if len(ids) == 0 {
		return read, nil
	}
	parts := activityPairingRanges(ids, s.pairingMaxSlices(), s.pairingSliceSessions())
	messages := make([][]activitySessionMessages, len(parts))
	events := make([]map[string][]clickActivityTerminal, len(parts))
	g, readCtx := errgroup.WithContext(ctx)
	for i, part := range parts {
		g.Go(func() error {
			var err error
			events[i], err = s.readActivityTerminalEvents(readCtx, part)
			if err != nil {
				return err
			}
			messages[i], err = s.readActivityMessages(readCtx, part)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for _, part := range messages {
		for _, session := range part {
			read[session.id] = activitySessionInputs{messages: session.messages}
		}
	}
	for _, part := range events {
		for id, es := range part {
			entry := read[id]
			entry.events = es
			read[id] = entry
		}
	}
	return read, nil
}

// activityPairingSettings lets ClickHouse filter before deduplicating
// under the connection's final=1.
const activityPairingSettings = " SETTINGS optimize_move_to_prewhere_if_final=1"

var activityNoTimestampSQL = strconv.FormatInt(noTimestamp, 10)

// scanActivityMessages streams the pairing messages of ids grouped by
// session_id in ordinal order, invoking onSession once per session. The msgs
// slice passed to onSession is reused between sessions; callers that retain it
// must copy it.
func (s *Store) scanActivityMessages(
	ctx context.Context, ids []string, onSession func(id string, msgs []clickActivityMessage) error,
) error {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	table, err := activityPairingIDsTable(sorted)
	if err != nil {
		return err
	}
	sliceCtx := chdriver.Context(ctx, chdriver.WithExternalTable(table))
	return s.scanActivityMessagesWithTable(sliceCtx, sorted, sorted[0], sorted[len(sorted)-1], onSession)
}

func (s *Store) scanActivityMessagesWithTable(
	ctx context.Context, ids []string, minID, maxID string, onSession func(id string, msgs []clickActivityMessage) error,
) error {
	rows, err := s.bulk.Query(ctx, `SELECT p.idx, m.ordinal,
		ifNull(toUnixTimestamp64Micro(m.timestamp), toInt64(`+activityNoTimestampSQL+`)),
		multiIf(m.role = 'user', toUInt8(1), m.role = 'assistant', toUInt8(2), toUInt8(0)),
		if(m.role IN ('user', 'assistant'), '', m.role),
		m.model,
		toBool(m.is_system = false AND `+db.CountsAsPromptSQL("m.source_subtype")+`)
		FROM messages m
		INNER JOIN activity_pairing_ids p ON p.id = m.session_id
		WHERE m.session_id >= ? AND m.session_id <= ? AND m.session_id IN (SELECT id FROM activity_pairing_ids)
		ORDER BY p.idx, m.ordinal`+activityPairingSettings, minID, maxID)
	if err != nil {
		return fmt.Errorf("querying pairing messages: %w", err)
	}
	defer rows.Close()
	// Roles and models take few values; look each up in the global table once.
	handles := stringutil.Interner{}
	// The native API requires destinations that match the column types.
	// Pre-allocate the Scan destination slice once so rows.Scan does not heap-
	// allocate a variadic []any per row.
	var otherRole, model string
	var idx uint32
	var ordinal, us int64
	var roleCode uint8
	var counted bool
	dest := []any{&idx, &ordinal, &us, &roleCode, &otherRole, &model, &counted}
	curIdx := ^uint32(0)
	var msgs []clickActivityMessage
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("scanning pairing message: %w", err)
		}
		// Rows arrive grouped by session.
		if idx != curIdx {
			if curIdx != ^uint32(0) {
				if err := onSession(ids[curIdx], msgs); err != nil {
					return err
				}
			}
			curIdx = idx
			msgs = msgs[:0]
		}
		var roleHandle unique.Handle[string]
		switch roleCode {
		case 1:
			roleHandle = userRole
		case 2:
			roleHandle = assistantRole
		default:
			roleHandle = handles.Intern(otherRole)
		}
		modelHandle := noModel
		if model != "" {
			modelHandle = handles.Intern(model)
		}
		msgs = append(msgs, clickActivityMessage{
			ordinal: int(ordinal),
			us:      us,
			role:    roleHandle,
			model:   modelHandle,
			counted: counted,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating pairing messages: %w", err)
	}
	if curIdx != ^uint32(0) {
		if err := onSession(ids[curIdx], msgs); err != nil {
			return err
		}
	}
	return nil
}

// readActivityMessages reads the pairing messages of the sessions in ids
// on the native connection, each session's in ordinal order.
func (s *Store) readActivityMessages(ctx context.Context, ids []string) ([]activitySessionMessages, error) {
	out := make([]activitySessionMessages, 0, len(ids))
	err := s.scanActivityMessages(ctx, ids, func(id string, msgs []clickActivityMessage) error {
		out = append(out, activitySessionMessages{id: id, messages: slices.Clone(msgs)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readActivityTerminalEvents reads the timestamped terminal tool events of
// the sessions in ids on the native connection, each session's in time order.
func (s *Store) readActivityTerminalEvents(ctx context.Context, ids []string) (map[string][]clickActivityTerminal, error) {
	if len(ids) == 0 {
		return map[string][]clickActivityTerminal{}, nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	table, err := activityPairingIDsTable(sorted)
	if err != nil {
		return nil, err
	}
	sliceCtx := chdriver.Context(ctx, chdriver.WithExternalTable(table))
	return s.readActivityTerminalEventsWithTable(sliceCtx, sorted, sorted[0], sorted[len(sorted)-1])
}

func (s *Store) readActivityTerminalEventsWithTable(
	ctx context.Context, ids []string, minID, maxID string,
) (map[string][]clickActivityTerminal, error) {
	read := map[string][]clickActivityTerminal{}
	rows, err := s.bulk.Query(ctx, `SELECT p.idx, e.tool_call_message_ordinal, e.call_index, e.event_index,
		toUnixTimestamp64Micro(assumeNotNull(e.timestamp))
		FROM tool_result_events e
		INNER JOIN activity_pairing_ids p ON p.id = e.session_id
		WHERE e.session_id >= ? AND e.session_id <= ? AND e.session_id IN (SELECT id FROM activity_pairing_ids)
		AND e.source='tool_execution' AND e.status IN ('completed','errored')
		AND e.timestamp IS NOT NULL ORDER BY p.idx, e.timestamp, e.call_index, e.event_index`+activityPairingSettings,
		minID, maxID)
	if err != nil {
		return nil, fmt.Errorf("querying pairing tool events: %w", err)
	}
	defer rows.Close()
	curIdx := ^uint32(0)
	var session []clickActivityTerminal
	var next uint32
	var ordinal, callIndex, eventIndex, us int64
	dest := []any{&next, &ordinal, &callIndex, &eventIndex, &us}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning pairing tool event: %w", err)
		}
		// Rows arrive grouped by session.
		if next != curIdx {
			if session != nil {
				read[ids[curIdx]] = session
			}
			curIdx, session = next, nil
		}
		session = append(session, clickActivityTerminal{
			ordinal:    int(ordinal),
			callIndex:  int(callIndex),
			eventIndex: int(eventIndex),
			us:         us,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if session != nil {
		read[ids[curIdx]] = session
	}
	return read, rows.Close()
}

// pairActivitySessions runs the pairing over the sessions' inputs and
// orders the pairs as the candidate stream emits them. Events before lower
// are left out here rather than by the read, so the inputs stay
// query-independent. The inputs are only read.
func (s *Store) pairActivitySessions(
	ctx context.Context, inputs map[string]activitySessionInputs, ids []string, lower, end time.Time, q activity.Query,
) ([]activity.IntervalCandidate, []activity.IntervalCandidate, error) {
	// A DateTime64(6) comparison in the read saw the bound at microseconds.
	lower = lower.Truncate(time.Microsecond)
	gapCap := time.Duration(q.GapCapSeconds) * time.Second
	pairLower := q.RangeStart.Add(-gapCap)
	// A message pair starts at a stamped message inside the pairing window,
	// so their count bounds the pairs; reserving it avoids regrowing.
	pairs := 0
	for _, id := range ids {
		for _, m := range inputs[id].messages {
			if m.stamped() && !m.at().Before(pairLower) && m.at().Before(q.EffectiveEnd) {
				pairs++
			}
		}
	}
	transcript := make([]activity.IntervalCandidate, 0, pairs)
	var out []clickOrderedCandidate
	var pairer activityPairer
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		entry, ok := inputs[id]
		if !ok {
			continue
		}
		transcript, out = pairer.pair(id, entry, lower, pairLower, end, transcript, out)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(out, compareClickOrderedCandidates)
	result := make([]activity.IntervalCandidate, len(out))
	for i, c := range out {
		result[i] = c.IntervalCandidate
	}
	if len(transcript) == 0 {
		// activity.PairActivityEvents returns nil for no pairs.
		transcript = nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(transcript, compareTranscriptCandidates)
	return transcript, result, nil
}

func compareTranscriptCandidates(a, b activity.IntervalCandidate) int {
	return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.SessionID, b.SessionID),
		cmp.Compare(a.StartOrdinal, b.StartOrdinal))
}

func compareClickOrderedCandidates(a, b clickOrderedCandidate) int {
	return cmp.Or(compareTranscriptCandidates(a.IntervalCandidate, b.IntervalCandidate),
		cmp.Compare(a.callIndex, b.callIndex), cmp.Compare(a.eventIndex, b.eventIndex))
}

// activityPairer pairs one session at a time, reusing its scratch space.
type activityPairer struct {
	tree, priorAt []int
}

// pair appends one session's message pairs that start in [pairLower, end)
// to transcript, and its tool intervals that start before end to out. Tool
// events before eventLower are left out.
func (p *activityPairer) pair(
	id string, entry activitySessionInputs, eventLower, pairLower, end time.Time,
	transcript []activity.IntervalCandidate, out []clickOrderedCandidate,
) ([]activity.IntervalCandidate, []clickOrderedCandidate) {
	ms := entry.messages
	transcript = appendMessagePairs(transcript, id, ms, pairLower, end)
	first := len(entry.events)
	for i, e := range entry.events {
		if !e.at().Before(eventLower) {
			first = i
			break
		}
	}
	es := entry.events[first:]
	if len(es) == 0 {
		return transcript, out
	}
	// priorAt[i] is the latest assistant message with a model at or
	// before message i, or -1.
	p.priorAt = slices.Grow(p.priorAt[:0], len(ms))[:len(ms)]
	priorAt := p.priorAt
	prior := -1
	lastStamped := -1
	for i := range ms {
		if ms[i].role == assistantRole && ms[i].model != noModel {
			prior = i
		}
		priorAt[i] = prior
		if ms[i].stamped() {
			lastStamped = i
		}
	}
	// Each node records the latest timestamp in its ordinal range. Search
	// left first to find the lowest eligible ordinal, even for clock reversals.
	// This takes linear memory and logarithmic work per tool event instead
	// of comparing every tool event with every message in its session.
	size := max(1, 4*len(ms))
	p.tree = slices.Grow(p.tree[:0], size)[:size]
	tree := p.tree
	for i := range tree {
		tree[i] = -1
	}
	var build func(int, int, int) int
	build = func(node, lo, hi int) int {
		if lo == hi {
			return -1
		}
		if hi-lo == 1 {
			if ms[lo].stamped() {
				tree[node] = lo
			}
			return tree[node]
		}
		mid := (lo + hi) / 2
		a, b := build(node*2, lo, mid), build(node*2+1, mid, hi)
		if a == -1 || (b != -1 && ms[b].us > ms[a].us) {
			a = b
		}
		tree[node] = a
		return a
	}
	build(1, 0, len(ms))
	var next func(int, int, int, int, int64) int
	next = func(node, lo, hi, start int, us int64) int {
		if lo == hi || hi <= start || tree[node] == -1 || ms[tree[node]].us <= us {
			return -1
		}
		if hi-lo == 1 {
			return lo
		}
		mid := (lo + hi) / 2
		if i := next(node*2, lo, mid, start, us); i != -1 {
			return i
		}
		return next(node*2+1, mid, hi, start, us)
	}
	appendCandidate := func(c activity.IntervalCandidate, e clickActivityTerminal, start int) {
		if !c.Start.Before(end) {
			return
		}
		c.PriorModel = "unknown"
		if start > 0 && priorAt[start-1] != -1 {
			c.PriorModel = ms[priorAt[start-1]].model.Value()
		}
		out = append(out, clickOrderedCandidate{c, e.callIndex, e.eventIndex})
	}
	for i, e := range es {
		start, _ := slices.BinarySearchFunc(ms, e.ordinal, func(m clickActivityMessage, ordinal int) int { return cmp.Compare(m.ordinal, ordinal) })
		if start < len(ms) && ms[start].ordinal == e.ordinal {
			start++
		}
		j := next(1, 0, len(ms), start, e.us)
		c := activity.IntervalCandidate{SessionID: id, StartOrdinal: e.ordinal, Start: e.at()}
		if i+1 < len(es) && (j == -1 || es[i+1].us < ms[j].us) {
			c.EndOrdinal, c.End, c.ClosingRole = es[i+1].ordinal, es[i+1].at(), "tool"
		} else if j != -1 {
			c.EndOrdinal, c.End, c.ClosingRole, c.ClosingModel = ms[j].ordinal, ms[j].at(), ms[j].role.Value(), ms[j].model.Value()
		} else {
			continue
		}
		appendCandidate(c, e, start)
	}
	if lastStamped != -1 {
		m := ms[lastStamped]
		for _, e := range es {
			if e.us > m.us {
				appendCandidate(activity.IntervalCandidate{SessionID: id, StartOrdinal: m.ordinal, EndOrdinal: m.ordinal, Start: m.at(), End: e.at(), ClosingRole: "tool"}, e, lastStamped+1)
				break
			}
		}
	}
	return transcript, out
}

// activityAllTime bounds a pairing that leaves no candidate out. The
// candidates a report range leaves out of its pairing are ones the
// aggregator rejects for that range anyway.
var activityAllTime = [2]time.Time{time.Unix(-1<<50, 0), time.Unix(1<<50, 0)}

// activityDeriver derives sessions' activity, reusing its scratch space.
type activityDeriver struct {
	gapCap     float64
	pairer     activityPairer
	runs       *activity.SessionRunsBuilder
	transcript []activity.IntervalCandidate
	terminal   []clickOrderedCandidate
}

func newActivityDeriver(gapCap float64) *activityDeriver {
	return &activityDeriver{gapCap: gapCap, runs: activity.NewSessionRunsBuilder(gapCap)}
}

// derive pairs one session over all time and reduces its candidates to
// runs, taking them in the order the report's candidate stream emits them.
func (d *activityDeriver) derive(id string, entry activitySessionInputs) activitySessionDerived {
	d.transcript, d.terminal = d.pairer.pair(id, entry, activityAllTime[0], activityAllTime[0], activityAllTime[1],
		d.transcript[:0], d.terminal[:0])
	if !transcriptCandidatesSorted(d.transcript) {
		slices.SortFunc(d.transcript, compareTranscriptCandidates)
	}
	if !clickOrderedCandidatesSorted(d.terminal) {
		slices.SortFunc(d.terminal, compareClickOrderedCandidates)
	}
	// activity.MergeCandidateSlice emits a message pair before a tool
	// interval with the same start and ordinal.
	terminal := d.terminal
	for _, c := range d.transcript {
		for len(terminal) > 0 && activity.CandidateLess(terminal[0].IntervalCandidate, c) {
			d.runs.Add(terminal[0].IntervalCandidate)
			terminal = terminal[1:]
		}
		d.runs.Add(c)
	}
	for _, c := range terminal {
		d.runs.Add(c.IntervalCandidate)
	}
	derived := activitySessionDerived{gapCap: d.gapCap, runs: d.runs.Finish()}
	var nUsers, nAssistants int
	for _, m := range entry.messages {
		if !m.counted || !m.stamped() {
			continue
		}
		switch m.role {
		case userRole:
			nUsers++
		case assistantRole:
			nAssistants++
		}
	}
	if nUsers > 0 {
		derived.users = make([]int64, 0, nUsers)
	}
	if nAssistants > 0 {
		derived.assistants = make([]int64, 0, nAssistants)
	}
	usersSorted, assistantsSorted := true, true
	for _, m := range entry.messages {
		if !m.counted || !m.stamped() {
			continue
		}
		switch m.role {
		case userRole:
			if n := len(derived.users); n > 0 && m.us < derived.users[n-1] {
				usersSorted = false
			}
			derived.users = append(derived.users, m.us)
		case assistantRole:
			if n := len(derived.assistants); n > 0 && m.us < derived.assistants[n-1] {
				assistantsSorted = false
			}
			derived.assistants = append(derived.assistants, m.us)
		}
	}
	if !usersSorted {
		slices.Sort(derived.users)
	}
	if !assistantsSorted {
		slices.Sort(derived.assistants)
	}
	return derived
}

// transcriptCandidatesSorted reports whether one session's transcript
// candidates are already in compareTranscriptCandidates order. All elements
// share a SessionID, so checking Start and StartOrdinal skips sorting on the
// common monotonic-clock path.
func transcriptCandidatesSorted(cs []activity.IntervalCandidate) bool {
	for i := 1; i < len(cs); i++ {
		if c := cs[i-1].Start.Compare(cs[i].Start); c > 0 || (c == 0 && cs[i-1].StartOrdinal > cs[i].StartOrdinal) {
			return false
		}
	}
	return true
}

func clickOrderedCandidatesSorted(cs []clickOrderedCandidate) bool {
	for i := 1; i < len(cs); i++ {
		if c := cs[i-1].Start.Compare(cs[i].Start); c != 0 {
			if c > 0 {
				return false
			}
			continue
		}
		if cmp.Or(
			cmp.Compare(cs[i-1].StartOrdinal, cs[i].StartOrdinal),
			cmp.Compare(cs[i-1].callIndex, cs[i].callIndex),
			cmp.Compare(cs[i-1].eventIndex, cs[i].eventIndex),
		) > 0 {
			return false
		}
	}
	return true
}

// appendMessagePairs pairs each stamped message with the next stamped one
// in ordinal order, the way activity.PairActivityEvents pairs a session's
// transcript, without rendering and reparsing every timestamp.
func appendMessagePairs(
	out []activity.IntervalCandidate, id string, ms []clickActivityMessage, lower, calculationEnd time.Time,
) []activity.IntervalCandidate {
	lastModel := "unknown"
	previous := -1
	for i := range ms {
		// PairActivityEvents keeps only timestamps that render as RFC 3339.
		if !ms[i].stamped() || ms[i].at().Year() < 0 || ms[i].at().Year() > 9999 {
			continue
		}
		if previous == -1 {
			previous = i
			continue
		}
		prev, cur := ms[previous].at(), ms[i].at()
		if !prev.Before(lower) && prev.Before(calculationEnd) {
			out = append(out, activity.IntervalCandidate{
				SessionID:    id,
				StartOrdinal: ms[previous].ordinal,
				EndOrdinal:   ms[i].ordinal,
				Start:        prev,
				End:          cur,
				ClosingRole:  ms[i].role.Value(),
				ClosingModel: ms[i].model.Value(),
				PriorModel:   lastModel,
			})
		}
		if cur.After(prev) && ms[i].role == assistantRole && ms[i].model != noModel {
			lastModel = ms[i].model.Value()
		}
		previous = i
	}
	return out
}
