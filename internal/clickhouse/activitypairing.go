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

func (m *activitySessionMemo) lookup(id string, pushVersion uint64, gapCap float64) (activitySessionDerived, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[id]
	if !ok || entry.pushVersion != pushVersion || entry.gapCap != gapCap {
		return activitySessionDerived{}, false
	}
	return entry, true
}

func (m *activitySessionMemo) store(id string, entry activitySessionDerived) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	limit := cmp.Or(m.maxBytes, activitySessionMemoBytes)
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
	derived := make(map[string]activitySessionDerived, len(ids))
	var uncached []string
	for _, id := range ids {
		if entry, hit := s.activitySessions.lookup(id, versions[id], gapCap); hit {
			derived[id] = entry
			continue
		}
		uncached = append(uncached, id)
	}
	if len(uncached) == 0 {
		return derived, nil
	}
	parts := s.pairingRanges(uncached)
	batches := make([][]activitySessionDerived, len(parts))
	if err := s.scanActivitySlices(ctx, parts, func(i int, part []string) func(uint32, activitySessionInputs) {
		deriver := newActivityDeriver(gapCap)
		out := make([]activitySessionDerived, len(part))
		batches[i] = out
		return func(idx uint32, in activitySessionInputs) { out[idx] = deriver.derive(part[idx], in) }
	}); err != nil {
		return nil, err
	}
	for i, part := range parts {
		for j, id := range part {
			entry := batches[i][j]
			entry.gapCap = gapCap
			entry.pushVersion = versions[id]
			s.activitySessions.store(id, entry)
			derived[id] = entry
		}
	}
	return derived, nil
}

// scanActivitySlices attaches a per-slice activity_pairing_ids external table
// (mapping each sorted session ID to its UInt32 index) and scans each slice's
// terminal events and messages in parallel, invoking visit(i, part) once per
// slice to obtain the per-session handler. The messages slice passed to the
// handler is reused between sessions.
func (s *Store) scanActivitySlices(
	ctx context.Context, parts [][]string,
	visit func(i int, part []string) func(idx uint32, in activitySessionInputs),
) error {
	s.activityInputQueries.Add(1)
	g, readCtx := errgroup.WithContext(ctx)
	for i, part := range parts {
		g.Go(func() error {
			table, err := ext.NewTable("activity_pairing_ids",
				ext.Column("id", "String"),
				ext.Column("idx", "UInt32"),
			)
			if err != nil {
				return fmt.Errorf("creating activity_pairing_ids table: %w", err)
			}
			for j, id := range part {
				if err := table.Append(id, uint32(j)); err != nil {
					return fmt.Errorf("populating activity_pairing_ids table: %w", err)
				}
			}
			sliceCtx := chdriver.Context(readCtx, chdriver.WithExternalTable(table))
			events, err := s.readActivityTerminalEvents(sliceCtx, part)
			if err != nil {
				return err
			}
			onSession := visit(i, part)
			if err := s.scanActivityMessages(sliceCtx, part, func(idx uint32, msgs []clickActivityMessage) {
				onSession(idx, activitySessionInputs{messages: msgs, events: events[idx]})
				events[idx] = nil
			}); err != nil {
				return err
			}
			for idx, es := range events {
				if len(es) > 0 {
					onSession(uint32(idx), activitySessionInputs{events: es})
				}
			}
			return nil
		})
	}
	return g.Wait()
}

const (
	// activityPairingSliceSessions is the default fewest sessions worth a slice
	// of their own in a pairing read; operators can override it with
	// activity_pairing_slice_sessions.
	activityPairingSliceSessions = 1024
	// activityPairingMaxSlices is the default cap on concurrent range slices in
	// a pairing read. Contiguous primary-key ranges let ClickHouse prune other
	// slices' granules so total scanned rows stay ~1x across slices.
	activityPairingMaxSlices = 8
)

func (s *Store) pairingRanges(ids []string) [][]string {
	maxSlices, sliceSessions := activityPairingMaxSlices, activityPairingSliceSessions
	if s.tuning.ActivityPairingMaxSlices != nil && *s.tuning.ActivityPairingMaxSlices > 0 {
		maxSlices = *s.tuning.ActivityPairingMaxSlices
	}
	if s.tuning.ActivityPairingSliceSessions != nil && *s.tuning.ActivityPairingSliceSessions > 0 {
		sliceSessions = *s.tuning.ActivityPairingSliceSessions
	}
	return activityPairingRanges(ids, maxSlices, sliceSessions)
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
	n := max(1, min(len(sorted), min(maxSlices, (len(sorted)+sliceSessions-1)/sliceSessions)))
	parts := make([][]string, n)
	for i := range n {
		parts[i] = sorted[i*len(sorted)/n : (i+1)*len(sorted)/n]
	}
	return parts
}

// readActivitySessionInputs reads every message and every timestamped
// terminal tool event of the sessions in ids, partitioned into contiguous
// session_id ranges so ClickHouse prunes granules per slice.
func (s *Store) readActivitySessionInputs(ctx context.Context, ids []string) (map[string]activitySessionInputs, error) {
	parts := s.pairingRanges(ids)
	batches := make([][]activitySessionInputs, len(parts))
	if err := s.scanActivitySlices(ctx, parts, func(i int, part []string) func(uint32, activitySessionInputs) {
		out := make([]activitySessionInputs, len(part))
		batches[i] = out
		return func(idx uint32, in activitySessionInputs) {
			in.messages = slices.Clone(in.messages)
			out[idx] = in
		}
	}); err != nil {
		return nil, err
	}
	read := make(map[string]activitySessionInputs, len(ids))
	for i, part := range parts {
		for j, id := range part {
			if in := batches[i][j]; len(in.messages) > 0 || len(in.events) > 0 {
				read[id] = in
			}
		}
	}
	return read, nil
}

// activityPairingSettings lets ClickHouse filter before deduplicating
// under the connection's final=1.
const activityPairingSettings = " SETTINGS optimize_move_to_prewhere_if_final=1"

var activityNoTimestampSQL = strconv.FormatInt(noTimestamp, 10)

// scanActivityMessages streams the pairing messages of sorted non-empty ids
// grouped by session_id in ordinal order, invoking onSession once per session.
// Callers must have attached activity_pairing_ids via scanActivitySlices.
// The msgs slice passed to onSession is reused between sessions.
func (s *Store) scanActivityMessages(
	ctx context.Context, ids []string, onSession func(idx uint32, msgs []clickActivityMessage),
) error {
	rows, err := s.bulk.Query(ctx, `SELECT p.idx, m.ordinal,
		ifNull(toUnixTimestamp64Micro(m.timestamp), toInt64(`+activityNoTimestampSQL+`)),
		multiIf(m.role = 'user', toUInt8(1), m.role = 'assistant', toUInt8(2), toUInt8(0)),
		if(m.role IN ('user', 'assistant'), '', m.role), m.model,
		toBool(m.is_system = false AND `+db.CountsAsPromptSQL("m.source_subtype")+`)
		FROM messages m
		INNER JOIN activity_pairing_ids p ON p.id = m.session_id
		WHERE m.session_id >= ? AND m.session_id <= ? AND m.session_id IN (SELECT id FROM activity_pairing_ids)
		AND m.source_type != 'inherited'
		ORDER BY p.idx, m.ordinal`+activityPairingSettings, ids[0], ids[len(ids)-1])
	if err != nil {
		return fmt.Errorf("querying pairing messages: %w", err)
	}
	defer rows.Close()
	// Roles and models take few values; look each up in the global table once.
	handles := stringutil.Interner{}
	// Pre-allocate the Scan destination slice once so rows.Scan does not heap-
	// allocate a variadic []any per row.
	var roleCode uint8
	var otherRole, model string
	var idx uint32
	var ordinal, us int64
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
				onSession(curIdx, msgs)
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
		onSession(curIdx, msgs)
	}
	return nil
}

// readActivityTerminalEvents reads the timestamped terminal tool events of
// sorted non-empty ids on the native connection, each session's in time order,
// indexed by the session's position in ids.
// Callers must have attached activity_pairing_ids via scanActivitySlices.
func (s *Store) readActivityTerminalEvents(
	ctx context.Context, ids []string,
) ([][]clickActivityTerminal, error) {
	rows, err := s.bulk.Query(ctx, `SELECT p.idx, e.tool_call_message_ordinal, e.call_index, e.event_index,
		toUnixTimestamp64Micro(assumeNotNull(e.timestamp))
		FROM tool_result_events e
		INNER JOIN activity_pairing_ids p ON p.id = e.session_id
		WHERE e.session_id >= ? AND e.session_id <= ? AND e.session_id IN (SELECT id FROM activity_pairing_ids)
		AND e.source='tool_execution' AND e.status IN ('completed','errored')
		AND e.timestamp IS NOT NULL ORDER BY p.idx, e.timestamp, e.call_index, e.event_index`+activityPairingSettings,
		ids[0], ids[len(ids)-1])
	if err != nil {
		return nil, fmt.Errorf("querying pairing tool events: %w", err)
	}
	defer rows.Close()
	events := make([][]clickActivityTerminal, len(ids))
	var idx uint32
	var ordinal, callIndex, eventIndex, us int64
	dest := []any{&idx, &ordinal, &callIndex, &eventIndex, &us}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning pairing tool event: %w", err)
		}
		events[idx] = append(events[idx], clickActivityTerminal{
			ordinal:    int(ordinal),
			callIndex:  int(callIndex),
			eventIndex: int(eventIndex),
			us:         us,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, rows.Close()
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
	gapCap            float64
	pairer            activityPairer
	runs              *activity.SessionRunsBuilder
	transcript        []activity.IntervalCandidate
	terminal          []clickOrderedCandidate
	users, assistants []int64
}

func newActivityDeriver(gapCap float64) *activityDeriver {
	return &activityDeriver{gapCap: gapCap, runs: activity.NewSessionRunsBuilder(gapCap)}
}

// derive pairs one session over all time and reduces its candidates to
// runs, taking them in the order the report's candidate stream emits them.
func (d *activityDeriver) derive(id string, entry activitySessionInputs) activitySessionDerived {
	d.transcript, d.terminal = d.pairer.pair(id, entry, activityAllTime[0], activityAllTime[0], activityAllTime[1],
		d.transcript[:0], d.terminal[:0])
	slices.SortFunc(d.transcript, compareTranscriptCandidates)
	slices.SortFunc(d.terminal, compareClickOrderedCandidates)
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
	d.users, d.assistants = d.users[:0], d.assistants[:0]
	for _, m := range entry.messages {
		if !m.counted || !m.stamped() {
			continue
		}
		switch m.role {
		case userRole:
			d.users = append(d.users, m.us)
		case assistantRole:
			d.assistants = append(d.assistants, m.us)
		}
	}
	if len(d.users) > 0 {
		slices.Sort(d.users)
		derived.users = slices.Clone(d.users)
	}
	if len(d.assistants) > 0 {
		slices.Sort(d.assistants)
		derived.assistants = slices.Clone(d.assistants)
	}
	return derived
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
