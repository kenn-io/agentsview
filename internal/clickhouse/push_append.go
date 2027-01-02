package clickhouse

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"

	"go.kenn.io/agentsview/internal/db"
)

// A session keeps the dependent rows the mirror already holds for the messages
// before the first one that changed, and a push writes only the rows from
// there on.
//
// The mirror's session row records hashes of the rows stored in the
// ordinal-keyed tables (messageOrdinalColumn) for its stored_message_count
// messages: agentsview_message_rows_fingerprint covers all of them,
// agentsview_leading_message_rows_fingerprint all but the last, and
// agentsview_message_rows_checkpoints the shorter runs of leading messages in
// hashedCounts. When the content fingerprint differs, a push hashes the same
// rows for the same counts of leading local messages. A match proves those rows
// are already stored, byte for byte, so the push keeps the rows of the longest
// match, writes the rows of the later messages, and rewrites the small tables
// that are not keyed by message ordinal. Without a match, such as after a parser
// change that touches the first messages, the push rewrites the whole session.
//
// Most changes are near the end. An active session is often pushed while its
// last message waits on a tool result, which fills in that message's tool call
// row when it arrives, and a hook record that Claude Code writes late sorts by
// its timestamp before messages already pushed.
//
// Keeping rows keeps the session's content_version, the push version of the
// oldest of them, and the written rows carry the new push version.
// Reads that pair dependent rows with their session therefore accept rows at
// or above content_version.

// messageOrdinalColumn names, for each table whose rows belong to one
// message, the column holding that message's ordinal. A push that keeps rows
// keeps those at or below the last kept ordinal and replaces the rest.
var messageOrdinalColumn = map[string]string{
	"messages":           "ordinal",
	"tool_calls":         "message_ordinal",
	"tool_result_events": "tool_call_message_ordinal",
	"image_text":         "message_ordinal",
	"usage_messages":     "ordinal",
}

// exactCheckpoints is how many messages from the end of a session a push can
// find the first changed message exactly. In 800 Claude Code transcripts,
// 1,256 of the 1,258 hook and queued prompt records that sorted before an
// earlier line moved past 16 lines or fewer, and the others past 17 and 20.
const exactCheckpoints = 16

// hashedCounts lists the counts of leading messages a session row of n messages
// records hashes for, longest first: all of them, all but the last 1, 2, and so
// on through exactCheckpoints, then all but the last 32, 64, and so on. A push
// therefore writes no unchanged message when the first change is among the last
// exactCheckpoints stored messages, and otherwise writes at most twice the
// stored messages from the change on. Rows recorded under other counts match
// nothing, so changing the counts only costs a rewrite.
func hashedCounts(n int) []int {
	counts := []int{n, n - 1}
	for back := 2; back < n; {
		counts = append(counts, n-back)
		if back < exactCheckpoints {
			back++
		} else {
			back *= 2
		}
	}
	return counts
}

// messageRowHashes are the hashes of a session's stored message rows that its
// session row records, one for each of hashedCounts: of all messages, of all but
// the last, and the checkpoints of the shorter counts.
type messageRowHashes struct {
	all, leading string
	checkpoints  []string
}

// hashMessageRows returns the hashes to record for a session's local rows, and
// how many of its leading messages the mirror already holds, given the hashes
// stored for the mirror's storedMessages messages.
func hashMessageRows(
	messages []db.Message, images []db.ImageTextRow, stored messageRowHashes, storedMessages int,
) (local messageRowHashes, keep int, err error) {
	own, old := hashedCounts(len(messages)), hashedCounts(storedMessages)
	hashes, err := messageRowsFingerprints(messages, images, slices.Concat(own, old)...)
	if err != nil {
		return messageRowHashes{}, 0, err
	}
	local = messageRowHashes{all: hashes[0], leading: hashes[1], checkpoints: hashes[2:len(own):len(own)]}
	want := append([]string{stored.all, stored.leading}, stored.checkpoints...)
	for i, hash := range hashes[len(own):] {
		if i < len(want) && hash != "" && hash == want[i] {
			return local, old[i], nil
		}
	}
	return local, 0, nil
}

// messageRowsFingerprints hashes the rows a push stores in the ordinal-keyed
// tables, in one pass over the messages, and returns for each count in cuts
// the hash of the rows of that many leading messages. Each message
// contributes its message row, its tool call and result event rows, then the
// image text rows anchored after the previous message's ordinal and at or
// before its own; image text after the last message is not hashed. The hash
// of a grown session's leading messages therefore equals the hash a push
// stored before the session grew. A count of 0 or above len(messages) gets
// "", and every count gets "" when the messages are not in strictly
// increasing ordinal order, since a push then cannot tell kept rows from
// new ones.
func messageRowsFingerprints(messages []db.Message, images []db.ImageTextRow, cuts ...int) ([]string, error) {
	out := make([]string, len(cuts))
	if !ordinalsIncrease(messages) {
		return out, nil
	}
	byOrdinal := slices.Clone(images)
	slices.SortStableFunc(byOrdinal, func(a, b db.ImageTextRow) int {
		return cmp.Compare(a.MessageOrdinal, b.MessageOrdinal)
	})
	h := sha256.New()
	write := func(row []any) error {
		if err := json.MarshalWrite(h, row, jsontext.AllowInvalidUTF8(true)); err != nil {
			return fmt.Errorf("encoding message rows fingerprint: %w", err)
		}
		_, _ = h.Write([]byte{'\n'})
		return nil
	}
	record := func(n int) {
		var sum string
		for i, cut := range cuts {
			if cut == n && n > 0 {
				if sum == "" {
					sum = hex.EncodeToString(h.Sum(nil))
				}
				out[i] = sum
			}
		}
	}
	next := 0
	for i, m := range messages {
		record(i)
		if err := write(messageRow(m, 0)); err != nil {
			return nil, err
		}
		for j, tc := range m.ToolCalls {
			callIndex := db.ResolvedToolCallIndex(j, tc)
			if err := write(toolCallRow(m, tc, callIndex, 0)); err != nil {
				return nil, err
			}
			for _, ev := range tc.ResultEvents {
				if err := write(toolResultEventRow(m, callIndex, ev, 0)); err != nil {
					return nil, err
				}
			}
		}
		for ; next < len(byOrdinal) && byOrdinal[next].MessageOrdinal <= m.Ordinal; next++ {
			if err := write(imageTextRow(byOrdinal[next], 0)); err != nil {
				return nil, err
			}
		}
	}
	record(len(messages))
	return out, nil
}

func ordinalsIncrease(messages []db.Message) bool {
	for i := 1; i < len(messages); i++ {
		if messages[i].Ordinal <= messages[i-1].Ordinal {
			return false
		}
	}
	return true
}

// keptOrdinalBound renders the condition that compares an ordinal-keyed
// table's column, with op, to the last kept ordinal of each session:
// ">" limits a vanished-rows delete to the rows after the kept ones, and "<="
// selects the kept rows. Sessions not in keptThrough are compared with the
// lowest Int64. It returns the SQL and its arguments, or "" when no session
// keeps rows.
func keptOrdinalBound(column, op string, ids []string, keptThrough map[string]int) (string, []any) {
	var from []string
	var args, to []any
	for _, id := range ids {
		if last, ok := keptThrough[id]; ok {
			args = append(args, id)
			to = append(to, int64(last))
			from = append(from, "?")
		}
	}
	if len(from) == 0 {
		return "", nil
	}
	list := strings.Join(from, ",")
	return " AND " + column + " " + op + " transform(session_id, [" + list + "], CAST([" + list +
		"] AS Array(Int64)), toInt64(-9223372036854775808))", append(args, to...)
}

// keptRows describes the stored rows a push keeps for one session: those
// of its messages through ordinal through, written from contentVersion
// through rowsVersion. counts holds how many rows each of keptRowsTables
// should have for them.
type keptRows struct {
	through        int
	contentVersion uint64
	rowsVersion    uint64
	counts         [len(keptRowsTables)]uint64
}

// keptRowsTables are the tables whose kept rows a push checks.
// usage_messages copies the messages rows, so checking messages covers it.
var keptRowsTables = [...]string{"messages", "tool_calls", "tool_result_events", "image_text"}

// newKeptRows describes the rows of the first keep messages of p, which the
// session row published from contentVersion through rowsVersion.
func newKeptRows(p sessionPayload, keep int, contentVersion, rowsVersion uint64) keptRows {
	k := keptRows{
		through: p.messages[keep-1].Ordinal, contentVersion: contentVersion, rowsVersion: rowsVersion,
	}
	k.counts[0] = uint64(keep)
	for _, m := range p.messages[:keep] {
		k.counts[1] += uint64(len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			k.counts[2] += uint64(len(tc.ResultEvents))
		}
	}
	for _, r := range p.imageText {
		if r.MessageOrdinal <= k.through {
			k.counts[3]++
		}
	}
	return k
}

// keptRowsPublished reports, for each session in kept, whether the mirror
// still holds exactly the rows the session row published for the kept
// messages. Another archive's push of the same session that stopped before
// publishing its session row leaves rows at a newer version than the session
// row's rows_version, which win on read over the rows this push would keep.
// Its delete, or its deletion of the session, can remove kept rows. Either way
// the push would publish a mix of two archives' rows, so it rewrites the
// session instead. Pushes are versioned by start time, so this misses only
// a push that runs at the same time as this one.
func (s *Sync) keptRowsPublished(ctx context.Context, kept map[string]keptRows) (map[string]bool, error) {
	out := make(map[string]bool, len(kept))
	through := make(map[string]int, len(kept))
	for id, k := range kept {
		through[id] = k.through
	}
	for batch := range idBatches(slices.Sorted(maps.Keys(kept))) {
		placeholders, idArgs := inArgs(batch)
		parts := make([]string, 0, len(keptRowsTables))
		var args []any
		for i, table := range keptRowsTables {
			bound, boundArgs := keptOrdinalBound(messageOrdinalColumn[table], "<=", batch, through)
			parts = append(parts, fmt.Sprintf("SELECT %d AS t, session_id, push_version FROM %s WHERE session_id IN (%s)%s",
				i, table, placeholders, bound))
			args = slices.Concat(args, idArgs, boundArgs)
		}
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx, `SELECT session_id,
					countIf(t = 0), countIf(t = 1), countIf(t = 2), countIf(t = 3),
					min(push_version), max(push_version)
				FROM (`+strings.Join(parts, " UNION ALL ")+`) GROUP BY session_id`, args...)
			if err != nil {
				return fmt.Errorf("reading clickhouse kept message row versions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var counts [len(keptRowsTables)]uint64
				var oldest, newest uint64
				if err := rows.Scan(&id, &counts[0], &counts[1], &counts[2], &counts[3], &oldest, &newest); err != nil {
					return fmt.Errorf("scanning clickhouse kept message row versions: %w", err)
				}
				k := kept[id]
				out[id] = counts == k.counts && oldest >= k.contentVersion && newest <= k.rowsVersion
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// A session's usage snapshot is one row holding every usage message of the
// session, so a push that sent the row whole would resend the usage of every
// kept message. When the push keeps a session's stored message rows, or all
// of its content, the mirror's current snapshot already holds those
// messages' usage: a snapshot copies its session row, including the message
// rows fingerprint, and the push builds both from one payload. The usage
// tuple holds message fields that the message rows fingerprint covers, so a
// snapshot that records the kept rows' fingerprint holds their usage too.
//
// The push sends such a session's snapshot fields, its usage events, and the
// usage messages after the last kept ordinal in an external table, and the
// server builds the complete row from the stored snapshot that records the
// fingerprint. Readers still find one complete snapshot per session. A
// session whose stored snapshot no longer records the fingerprint, such as
// after an interrupted push replaced it, gets its whole row sent.

// snapshotCarry says which usage messages a session's new snapshot takes
// from the mirror's snapshot: those at or below through, from the snapshot
// whose message rows fingerprint is rows.
type snapshotCarry struct {
	rows    string
	through int
}

// carriedSnapshot is a snapshot row the server completes. tail is the row
// with only the usage messages after the carried ones, followed by the
// carry's fingerprint and last ordinal; full is the whole row, sent when the
// mirror has no matching snapshot.
type carriedSnapshot struct {
	id         string
	tail, full []any
}

const carriedSnapshotsTable = "carried_snapshots"

// insertCarriedSnapshots writes the carried snapshots the mirror can
// complete and returns the full rows of the rest.
func (s *Sync) insertCarriedSnapshots(
	ctx context.Context, spec tableSpec, carried []carriedSnapshot, version uint64,
) ([][]any, error) {
	if len(carried) == 0 {
		return nil, nil
	}
	columns := make([]func(*ext.Table) error, 0, len(spec.columns)+3)
	names := make([]string, 0, len(spec.columns)+1)
	values := make([]string, 0, len(spec.columns)+1)
	for _, c := range spec.columns {
		columns = append(columns, chExternalColumn(ext.Column, c.name, strings.Join(strings.Fields(c.typ), " ")))
		names = append(names, c.name)
		value := "n." + c.name
		if c.name == "usage_messages" {
			value = "arrayConcat(arrayFilter(m -> tupleElement(m, 'ordinal') <= n.carry_through, p.usage_messages), n.usage_messages)"
		}
		values = append(values, value)
	}
	columns = append(columns, ext.Column(pushVersionCol, "UInt64"),
		ext.Column("carry_rows", "String"), ext.Column("carry_through", "Int64"))
	names = append(names, pushVersionCol)
	values = append(values, "n."+pushVersionCol)
	table, err := ext.NewTable(carriedSnapshotsTable, columns...)
	if err != nil {
		return nil, fmt.Errorf("describing carried usage snapshots: %w", err)
	}
	ids := make([]string, len(carried))
	for i, c := range carried {
		ids[i] = c.id
		if err := table.Append(c.tail...); err != nil {
			return nil, fmt.Errorf("encoding carried usage snapshot %s: %w", c.id, err)
		}
	}
	// FINAL, which the connection applies, reads the current snapshot of
	// each session, so a newer snapshot with other rows sends the full row.
	query := "INSERT INTO " + spec.name + " (" + strings.Join(names, ", ") + ") SELECT " +
		strings.Join(values, ", ") + " FROM " + carriedSnapshotsTable + ` AS n
		INNER JOIN (
			SELECT id, agentsview_message_rows_fingerprint AS kept_rows, usage_messages FROM ` + spec.name + `
			WHERE id IN (SELECT id FROM ` + carriedSnapshotsTable + `) LIMIT 1 BY id
		) AS p ON p.id = n.id AND p.kept_rows = n.carry_rows`
	if _, err := s.conn.ExecContext(chdriver.Context(ctx, chdriver.WithExternalTable(table)), query); err != nil {
		return nil, fmt.Errorf("writing carried usage snapshots: %w", err)
	}
	written := make(map[string]bool, len(ids))
	for batch := range idBatches(ids) {
		placeholders, args := inArgs(batch)
		if err := func() error {
			rows, err := s.conn.QueryContext(ctx, "SELECT DISTINCT id FROM "+spec.name+" WHERE id IN ("+
				placeholders+") AND "+pushVersionCol+" = ? SETTINGS final = 0", append(args, version)...)
			if err != nil {
				return fmt.Errorf("reading carried usage snapshots: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning carried usage snapshot: %w", err)
				}
				written[id] = true
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	var missing [][]any
	for _, c := range carried {
		if !written[c.id] {
			missing = append(missing, c.full)
		}
	}
	return missing, nil
}
