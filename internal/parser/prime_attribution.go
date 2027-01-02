package parser

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// PrimeTokenUsage is the four-field token usage tuple recorded by Prime Agent
// assistant messages and child_usage_attributed entries.
type PrimeTokenUsage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

func (u PrimeTokenUsage) NonZero() bool {
	return u.Input > 0 || u.Output > 0 || u.CacheRead > 0 || u.CacheWrite > 0
}

func (u PrimeTokenUsage) Add(other PrimeTokenUsage) PrimeTokenUsage {
	return PrimeTokenUsage{
		Input:      u.Input + other.Input,
		Output:     u.Output + other.Output,
		CacheRead:  u.CacheRead + other.CacheRead,
		CacheWrite: u.CacheWrite + other.CacheWrite,
	}
}

func (u PrimeTokenUsage) SubClamped(other PrimeTokenUsage) PrimeTokenUsage {
	return PrimeTokenUsage{
		Input:      max(u.Input-other.Input, 0),
		Output:     max(u.Output-other.Output, 0),
		CacheRead:  max(u.CacheRead-other.CacheRead, 0),
		CacheWrite: max(u.CacheWrite-other.CacheWrite, 0),
	}
}

func (u PrimeTokenUsage) Covers(other PrimeTokenUsage) bool {
	return u.Input >= other.Input &&
		u.Output >= other.Output &&
		u.CacheRead >= other.CacheRead &&
		u.CacheWrite >= other.CacheWrite
}

// ParsePrimeTokenUsageJSON parses normalized TokenUsage JSON bytes stored on a
// ParsedMessage or db.Message into a PrimeTokenUsage tuple.
func ParsePrimeTokenUsageJSON(raw []byte) PrimeTokenUsage {
	if len(raw) == 0 || !gjson.ValidBytes(raw) {
		return PrimeTokenUsage{}
	}
	return PrimeTokenUsage{
		Input:      max(gjson.GetBytes(raw, "input_tokens").Int(), 0),
		Output:     max(gjson.GetBytes(raw, "output_tokens").Int(), 0),
		CacheRead:  max(gjson.GetBytes(raw, "cache_read_input_tokens").Int(), 0),
		CacheWrite: max(gjson.GetBytes(raw, "cache_creation_input_tokens").Int(), 0),
	}
}

// PrimeAttributionEntry is one applied child_usage_attributed record in a
// Prime Agent parent transcript.
type PrimeAttributionEntry struct {
	Usage              PrimeTokenUsage
	Timestamp          time.Time
	ExplicitChildUsage bool
	TargetID           string
}

// PrimeParentAttribution summarizes all applied child_usage_attributed records
// in a Prime Agent parent transcript.
type PrimeParentAttribution struct {
	Entries      []PrimeAttributionEntry
	TotalDelta   PrimeTokenUsage
	DiskSiblings []PrimeChildUsageSummary
}

// FingerprintString returns a deterministic encoding of all applied attribution
// entries and total delta so child fingerprints invalidate whenever a parent
// gains or changes child_usage_attributed entries.
func (a PrimeParentAttribution) FingerprintString() string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "delta=%d,%d,%d,%d",
		a.TotalDelta.Input, a.TotalDelta.Output, a.TotalDelta.CacheRead, a.TotalDelta.CacheWrite)
	for _, e := range a.Entries {
		_, _ = fmt.Fprintf(&b, "|%d,%d,%d,%d,%d,%t,%s",
			e.Usage.Input, e.Usage.Output, e.Usage.CacheRead, e.Usage.CacheWrite,
			e.Timestamp.UTC().UnixNano(), e.ExplicitChildUsage, e.TargetID)
	}
	return b.String()
}

const primeParentAttributedPrefix = "prime-attributed:"

const (
	primeChildAttributedLegacy = "prime-parent-attributed"
	primeChildAttributedPrefix = "prime-parent-attributed:"
)

// FormatPrimeChildAttributionSourceVersion encodes the exact assistant message
// ordinals and aggregate token usage suppressed on a Prime Agent subagent child
// because those turns were already rolled into its parent transcript.
func FormatPrimeChildAttributionSourceVersion(ordinals []int, usage PrimeTokenUsage) string {
	return FormatPrimeChildAttributionSourceVersionWithDetails(ordinals, usage, nil)
}

// FormatPrimeChildAttributionSourceVersionWithDetails encodes suppressed
// ordinals, aggregate token usage, and (when multiple ordinals are suppressed)
// per-ordinal usage tuples so archived multi-turn children reserve their own
// parent attribution entries accurately even when siblings share the same sum.
func FormatPrimeChildAttributionSourceVersionWithDetails(
	ordinals []int,
	usage PrimeTokenUsage,
	perOrdinal map[int]PrimeTokenUsage,
) string {
	if len(ordinals) == 0 && !usage.NonZero() {
		return ""
	}
	sorted := slices.Clone(ordinals)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	ordParts := make([]string, len(sorted))
	for i, ord := range sorted {
		ordParts[i] = strconv.Itoa(ord)
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "%s%s:%d:%d:%d:%d",
		primeChildAttributedPrefix,
		strings.Join(ordParts, ","),
		usage.Input, usage.Output, usage.CacheRead, usage.CacheWrite)
	if len(sorted) >= 2 && len(perOrdinal) > 0 {
		for _, ord := range sorted {
			u, ok := perOrdinal[ord]
			if !ok || !u.NonZero() {
				continue
			}
			_, _ = fmt.Fprintf(&b, ";%d=%d,%d,%d,%d", ord, u.Input, u.Output, u.CacheRead, u.CacheWrite)
		}
	}
	return b.String()
}

// ParsePrimeChildAttributionSourceVersion decodes a child SourceVersion written
// by FormatPrimeChildAttributionSourceVersion (or the legacy all-messages
// marker "prime-parent-attributed").
func ParsePrimeChildAttributionSourceVersion(s string) (ordinals map[int]bool, usage PrimeTokenUsage, allMessages, ok bool) {
	ordinals, usage, _, allMessages, ok = ParsePrimeChildAttributionDetails(s)
	return ordinals, usage, allMessages, ok
}

// ParsePrimeChildAttributionDetails decodes a child SourceVersion including any
// recorded per-ordinal suppressed token usage tuples.
func ParsePrimeChildAttributionDetails(s string) (
	ordinals map[int]bool,
	usage PrimeTokenUsage,
	perOrdinal map[int]PrimeTokenUsage,
	allMessages bool,
	ok bool,
) {
	if s == primeChildAttributedLegacy {
		return nil, PrimeTokenUsage{}, nil, true, true
	}
	rest, has := strings.CutPrefix(s, primeChildAttributedPrefix)
	if !has {
		return nil, PrimeTokenUsage{}, nil, false, false
	}
	segments := strings.Split(rest, ";")
	parts := strings.Split(segments[0], ":")
	if len(parts) != 5 {
		return nil, PrimeTokenUsage{}, nil, false, false
	}
	vals := make([]int64, 4)
	for i := range 4 {
		v, err := strconv.ParseInt(parts[i+1], 10, 64)
		if err != nil || v < 0 {
			return nil, PrimeTokenUsage{}, nil, false, false
		}
		vals[i] = v
	}
	usage = PrimeTokenUsage{
		Input:      vals[0],
		Output:     vals[1],
		CacheRead:  vals[2],
		CacheWrite: vals[3],
	}
	if parts[0] == "" {
		return nil, usage, nil, true, true
	}
	ordStrs := strings.Split(parts[0], ",")
	ordinals = make(map[int]bool, len(ordStrs))
	for _, os := range ordStrs {
		ord, err := strconv.Atoi(os)
		if err != nil || ord < 0 {
			return nil, PrimeTokenUsage{}, nil, false, false
		}
		ordinals[ord] = true
	}
	if len(segments) > 1 {
		perOrdinal = make(map[int]PrimeTokenUsage, len(segments)-1)
		for _, seg := range segments[1:] {
			if seg == "" {
				continue
			}
			ordStr, tupleStr, hasEq := strings.Cut(seg, "=")
			if !hasEq {
				return nil, PrimeTokenUsage{}, nil, false, false
			}
			ord, err := strconv.Atoi(ordStr)
			if err != nil || ord < 0 {
				return nil, PrimeTokenUsage{}, nil, false, false
			}
			fields := strings.Split(tupleStr, ",")
			if len(fields) != 4 {
				return nil, PrimeTokenUsage{}, nil, false, false
			}
			var uv [4]int64
			for i := range 4 {
				v, err := strconv.ParseInt(fields[i], 10, 64)
				if err != nil || v < 0 {
					return nil, PrimeTokenUsage{}, nil, false, false
				}
				uv[i] = v
			}
			perOrdinal[ord] = PrimeTokenUsage{
				Input:      uv[0],
				Output:     uv[1],
				CacheRead:  uv[2],
				CacheWrite: uv[3],
			}
		}
	} else if len(ordinals) == 1 && usage.NonZero() {
		perOrdinal = make(map[int]PrimeTokenUsage, 1)
		for ord := range ordinals {
			perOrdinal[ord] = usage
		}
	}
	return ordinals, usage, perOrdinal, false, true
}

// FormatPrimeParentAttributionSourceVersion encodes the parent's net attributed
// child token delta and individual applied attribution entries in
// sessions.source_version so archived parents retain exact per-entry budgets
// and timestamps even after the parent transcript file is pruned or truncated.
func FormatPrimeParentAttributionSourceVersion(attr PrimeParentAttribution) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "%s%d:%d:%d:%d",
		primeParentAttributedPrefix,
		attr.TotalDelta.Input, attr.TotalDelta.Output,
		attr.TotalDelta.CacheRead, attr.TotalDelta.CacheWrite)
	for _, e := range attr.Entries {
		tsNano := int64(0)
		if !e.Timestamp.IsZero() {
			tsNano = e.Timestamp.UTC().UnixNano()
		}
		explicit := 0
		if e.ExplicitChildUsage {
			explicit = 1
		}
		if e.TargetID != "" {
			_, _ = fmt.Fprintf(&b, ";%d,%d,%d,%d,%d,%d,%s",
				e.Usage.Input, e.Usage.Output, e.Usage.CacheRead, e.Usage.CacheWrite,
				tsNano, explicit, url.QueryEscape(e.TargetID))
		} else {
			_, _ = fmt.Fprintf(&b, ";%d,%d,%d,%d,%d,%d",
				e.Usage.Input, e.Usage.Output, e.Usage.CacheRead, e.Usage.CacheWrite,
				tsNano, explicit)
		}
	}
	return b.String()
}

// ParsePrimeParentAttributionSourceVersion decodes a parent SourceVersion
// written by FormatPrimeParentAttributionSourceVersion (including the legacy
// four-field delta-only encoding).
func ParsePrimeParentAttributionSourceVersion(s string) (PrimeParentAttribution, bool) {
	rest, ok := strings.CutPrefix(s, primeParentAttributedPrefix)
	if !ok {
		return PrimeParentAttribution{}, false
	}
	segments := strings.Split(rest, ";")
	parts := strings.Split(segments[0], ":")
	if len(parts) != 4 {
		return PrimeParentAttribution{}, false
	}
	vals := make([]int64, 4)
	for i, p := range parts {
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || v < 0 {
			return PrimeParentAttribution{}, false
		}
		vals[i] = v
	}
	attr := PrimeParentAttribution{
		TotalDelta: PrimeTokenUsage{
			Input:      vals[0],
			Output:     vals[1],
			CacheRead:  vals[2],
			CacheWrite: vals[3],
		},
	}
	if len(segments) == 1 {
		if attr.TotalDelta.NonZero() {
			attr.Entries = []PrimeAttributionEntry{{Usage: attr.TotalDelta}}
		}
		return attr, true
	}
	entries := make([]PrimeAttributionEntry, 0, len(segments)-1)
	for _, seg := range segments[1:] {
		if seg == "" {
			continue
		}
		fields := strings.Split(seg, ",")
		if len(fields) != 6 && len(fields) != 7 {
			return PrimeParentAttribution{}, false
		}
		var ev [5]int64
		for i := range 5 {
			v, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil || (i < 4 && v < 0) {
				return PrimeParentAttribution{}, false
			}
			ev[i] = v
		}
		var explicit bool
		switch fields[5] {
		case "0":
			explicit = false
		case "1":
			explicit = true
		default:
			return PrimeParentAttribution{}, false
		}
		var targetID string
		if len(fields) == 7 {
			decoded, err := url.QueryUnescape(fields[6])
			if err != nil {
				return PrimeParentAttribution{}, false
			}
			targetID = decoded
		}
		var ts time.Time
		if ev[4] != 0 {
			ts = time.Unix(0, ev[4]).UTC()
		}
		entries = append(entries, PrimeAttributionEntry{
			Usage: PrimeTokenUsage{
				Input:      ev[0],
				Output:     ev[1],
				CacheRead:  ev[2],
				CacheWrite: ev[3],
			},
			Timestamp:          ts,
			ExplicitChildUsage: explicit,
			TargetID:           targetID,
		})
	}
	attr.Entries = entries
	return attr, true
}

// PrimeParentAttributionEqual reports whether a and b carry identical total
// deltas and attribution entries.
func PrimeParentAttributionEqual(a, b PrimeParentAttribution) bool {
	if a.TotalDelta != b.TotalDelta || len(a.Entries) != len(b.Entries) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i].Usage != b.Entries[i].Usage ||
			!a.Entries[i].Timestamp.Equal(b.Entries[i].Timestamp) ||
			a.Entries[i].ExplicitChildUsage != b.Entries[i].ExplicitChildUsage {
			return false
		}
	}
	return true
}

// PrimeNewDiskAttributionEntries returns entries in disk that are not already
// accounted for in stored, collapsing aggregate-only entries whose earlier
// predecessor records on the same target were removed from disk while keeping
// the final aggregate intact.
func PrimeNewDiskAttributionEntries(stored, disk PrimeParentAttribution) []PrimeAttributionEntry {
	return primeAttributionNewEntries(stored.Entries, disk.Entries)
}

func primeAttributionSameTarget(a, b string) bool {
	return a == "" || b == "" || a == b
}

func primeAttributionNewEntries(base, incoming []PrimeAttributionEntry) []PrimeAttributionEntry {
	if len(incoming) == 0 {
		return nil
	}
	usedBase := make([]bool, len(base))
	matchedIncoming := make([]bool, len(incoming))
	// Pass 1: exact entry matching (ignoring TargetID so retargeting the same
	// attribution record onto another surviving turn is not double-counted,
	// while preferring an identical TargetID when multiple entries match).
	for ii, ie := range incoming {
		bestBI := -1
		for bi, be := range base {
			if usedBase[bi] {
				continue
			}
			if be.Usage == ie.Usage &&
				be.Timestamp.Equal(ie.Timestamp) &&
				be.ExplicitChildUsage == ie.ExplicitChildUsage {
				if bestBI < 0 || (ie.TargetID != "" && be.TargetID == ie.TargetID) {
					bestBI = bi
					if ie.TargetID != "" && be.TargetID == ie.TargetID {
						break
					}
				}
			}
		}
		if bestBI >= 0 {
			usedBase[bestBI] = true
			matchedIncoming[ii] = true
		}
	}
	// Pass 2: an aggregate-only record (ExplicitChildUsage == false) computes
	// its delta as aggregateUsage - previousAggregate. If an earlier record on
	// the same target was removed while this later aggregate record remained,
	// its delta equals the sum of this record's original delta plus the removed
	// earlier records' deltas. Collapse against unused stored entries when an
	// unused aggregate-only anchor at the same timestamp exists so removing an
	// intermediate aggregate record never inflates TotalDelta.
	var added []PrimeAttributionEntry
	for ii, ie := range incoming {
		if matchedIncoming[ii] {
			continue
		}
		if !ie.ExplicitChildUsage {
			anchorBI := -1
			for bi, be := range base {
				if usedBase[bi] || be.ExplicitChildUsage {
					continue
				}
				if !primeAttributionSameTarget(be.TargetID, ie.TargetID) {
					continue
				}
				if !ie.Timestamp.IsZero() && !be.Timestamp.IsZero() && !be.Timestamp.Equal(ie.Timestamp) {
					continue
				}
				if ie.Usage.Covers(be.Usage) {
					anchorBI = bi
					break
				}
			}
			if anchorBI >= 0 {
				usedBase[anchorBI] = true
				rem := ie.Usage.SubClamped(base[anchorBI].Usage)
				for bi, be := range base {
					if usedBase[bi] || !rem.NonZero() {
						continue
					}
					if !primeAttributionSameTarget(be.TargetID, ie.TargetID) {
						continue
					}
					if !ie.Timestamp.IsZero() && !be.Timestamp.IsZero() && be.Timestamp.After(ie.Timestamp) {
						continue
					}
					if rem.Covers(be.Usage) {
						usedBase[bi] = true
						rem = rem.SubClamped(be.Usage)
					}
				}
				if !rem.NonZero() {
					continue
				}
				ie.Usage = rem
			}
		}
		added = append(added, ie)
	}
	return added
}

// MergePrimeParentAttribution preserves all attribution entries from stored and
// appends any additional entries present in disk that are not already accounted
// for in stored, keeping TotalDelta at least as large as both inputs.
func MergePrimeParentAttribution(stored, disk PrimeParentAttribution) PrimeParentAttribution {
	if !stored.TotalDelta.NonZero() {
		return disk
	}
	if !disk.TotalDelta.NonZero() {
		return stored
	}
	merged := PrimeParentAttribution{
		Entries:      slices.Clone(stored.Entries),
		TotalDelta:   stored.TotalDelta,
		DiskSiblings: disk.DiskSiblings,
	}
	for _, de := range primeAttributionNewEntries(stored.Entries, disk.Entries) {
		merged.Entries = append(merged.Entries, de)
		merged.TotalDelta = merged.TotalDelta.Add(de.Usage)
	}
	merged.TotalDelta.Input = max(merged.TotalDelta.Input, disk.TotalDelta.Input)
	merged.TotalDelta.Output = max(merged.TotalDelta.Output, disk.TotalDelta.Output)
	merged.TotalDelta.CacheRead = max(merged.TotalDelta.CacheRead, disk.TotalDelta.CacheRead)
	merged.TotalDelta.CacheWrite = max(merged.TotalDelta.CacheWrite, disk.TotalDelta.CacheWrite)
	return merged
}

// PrimeParentAttributionRicher reports whether a carries attribution budget or
// entries that are missing from b (for example, when an archived parent retains
// attributions truncated off or replaced on a disk transcript).
func PrimeParentAttributionRicher(a, b PrimeParentAttribution) bool {
	if !a.TotalDelta.NonZero() {
		return false
	}
	if !b.TotalDelta.NonZero() {
		return true
	}
	if !b.TotalDelta.Covers(a.TotalDelta) {
		return true
	}
	if len(a.Entries) > len(b.Entries) {
		return true
	}
	return len(primeAttributionNewEntries(b.Entries, a.Entries)) > 0
}

// PrimeChildMessageUsage describes one assistant message in a Prime Agent
// subagent session for per-child attribution matching.
type PrimeChildMessageUsage struct {
	Ordinal   int
	Usage     PrimeTokenUsage
	Timestamp time.Time
}

// PrimeChildOriginalMessageUsage captures a Prime Agent child message's
// pre-suppression token fields so archive reconciliation can restore tokens
// when an archived sibling already consumed the parent's attribution budget.
type PrimeChildOriginalMessageUsage struct {
	Ordinal          int
	TokenUsage       []byte
	OutputTokens     int
	HasOutputTokens  bool
	ContextTokens    int
	HasContextTokens bool
}

// PrimeChildUsageSummary describes one Prime Agent subagent child for
// deterministic per-child attribution allocation.
type PrimeChildUsageSummary struct {
	ID                            string
	Path                          string
	AlreadyAttributed             bool
	AlreadyAttributedOrdinals     map[int]bool
	AlreadyAttributedUsage        PrimeTokenUsage
	AlreadyAttributedOrdinalUsage map[int]PrimeTokenUsage
	Messages                      []PrimeChildMessageUsage
}

func (c PrimeChildUsageSummary) key() string {
	if c.ID != "" {
		return c.ID
	}
	return c.Path
}

func (c PrimeChildUsageSummary) earliestTimestamp() time.Time {
	var earliest time.Time
	for _, m := range c.Messages {
		if m.Timestamp.IsZero() {
			continue
		}
		if earliest.IsZero() || m.Timestamp.Before(earliest) {
			earliest = m.Timestamp
		}
	}
	return earliest
}

func primeTimeAtOrBefore(msgTS, attrTS time.Time) bool {
	if msgTS.IsZero() || attrTS.IsZero() {
		return true
	}
	return !msgTS.After(attrTS)
}

// MatchPrimeChildAttributions deterministically matches applied
// child_usage_attributed entries from a Prime Agent parent against sibling
// child sessions and returns, per child key (ID if non-empty, else Path), the
// set of message ordinals whose usage was already rolled into the parent.
//
// Matching is strictly bounded by the parent's net attributed delta so sibling
// children interrupted before their usage reached the parent keep their own
// tokens and costs.
func MatchPrimeChildAttributions(
	attr PrimeParentAttribution,
	children []PrimeChildUsageSummary,
) map[string]map[int]bool {
	if len(attr.Entries) == 0 || !attr.TotalDelta.NonZero() || len(children) == 0 {
		return nil
	}

	sorted := slices.Clone(children)
	slices.SortStableFunc(sorted, func(a, b PrimeChildUsageSummary) int {
		ta, tb := a.earliestTimestamp(), b.earliestTimestamp()
		if !ta.Equal(tb) {
			if ta.IsZero() {
				return 1
			}
			if tb.IsZero() {
				return -1
			}
			if ta.Before(tb) {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})

	remaining := attr.TotalDelta
	entryUsed := make([]bool, len(attr.Entries))
	msgMatched := make([][]bool, len(sorted))
	for ci, child := range sorted {
		msgMatched[ci] = make([]bool, len(child.Messages))
	}

	// Track live (non-zeroed) child message usage tuples so Pass 0 avoids
	// stealing a live sibling's exact attribution entries when an archived
	// child only knows its aggregate AlreadyAttributedUsage.
	liveUsageCounts := make(map[PrimeTokenUsage]int)
	for _, child := range sorted {
		for _, m := range child.Messages {
			if m.Usage.NonZero() {
				liveUsageCounts[m.Usage]++
			}
		}
	}

	// Pass 0: already-suppressed archived children (or partially attributed
	// children) have zeroed message tokens in SQLite for their already-counted
	// turns. Reserve matching parent entries for those turns so their consumed
	// parent budget is not re-allocated to an unattributed sibling with
	// identical tokens, and so an archived multi-turn child reserves its own
	// entries rather than stealing a different sibling's entry.
	for _, child := range sorted {
		if !child.AlreadyAttributed && len(child.AlreadyAttributedOrdinals) == 0 && !child.AlreadyAttributedUsage.NonZero() {
			continue
		}
		var zeroedMsgs []PrimeChildMessageUsage
		for _, m := range child.Messages {
			if m.Usage.NonZero() {
				continue
			}
			if !child.AlreadyAttributed && !child.AlreadyAttributedOrdinals[m.Ordinal] {
				continue
			}
			zeroedMsgs = append(zeroedMsgs, m)
		}
		// Pass 0a: exact per-ordinal reservation when the archived child
		// recorded its per-message suppressed usage tuples.
		remainingUsage := child.AlreadyAttributedUsage
		var unmatchedZeroed []PrimeChildMessageUsage
		if len(child.AlreadyAttributedOrdinalUsage) > 0 {
			for _, m := range zeroedMsgs {
				want, ok := child.AlreadyAttributedOrdinalUsage[m.Ordinal]
				if !ok || !want.NonZero() {
					unmatchedZeroed = append(unmatchedZeroed, m)
					continue
				}
				bestEI := -1
				for ei, entry := range attr.Entries {
					if entryUsed[ei] || entry.Usage != want || !remaining.Covers(entry.Usage) {
						continue
					}
					if !primeTimeAtOrBefore(m.Timestamp, entry.Timestamp) {
						continue
					}
					if bestEI == -1 || (liveUsageCounts[entry.Usage] == 0 && liveUsageCounts[attr.Entries[bestEI].Usage] > 0) {
						bestEI = ei
						if liveUsageCounts[entry.Usage] == 0 {
							break
						}
					}
				}
				if bestEI >= 0 {
					entryUsed[bestEI] = true
					remaining = remaining.SubClamped(attr.Entries[bestEI].Usage)
					remainingUsage = remainingUsage.SubClamped(attr.Entries[bestEI].Usage)
				} else {
					unmatchedZeroed = append(unmatchedZeroed, m)
				}
			}
			if !remainingUsage.NonZero() && len(unmatchedZeroed) == 0 {
				continue
			}
			zeroedMsgs = unmatchedZeroed
		}
		if remainingUsage.NonZero() {
			chosen := findPrimeEntrySubset(
				attr.Entries, entryUsed, remaining,
				remainingUsage, zeroedMsgs, liveUsageCounts, true,
			)
			if len(chosen) == 0 {
				chosen = findPrimeEntrySubset(
					attr.Entries, entryUsed, remaining,
					remainingUsage, zeroedMsgs, liveUsageCounts, false,
				)
			}
			if len(chosen) > 0 {
				for _, ei := range chosen {
					entryUsed[ei] = true
					remaining = remaining.SubClamped(attr.Entries[ei].Usage)
				}
				continue
			}
		}
		reservedUsage := PrimeTokenUsage{}
		for _, m := range zeroedMsgs {
			bestEI := -1
			for ei, entry := range attr.Entries {
				if entryUsed[ei] || !entry.Usage.NonZero() || !remaining.Covers(entry.Usage) {
					continue
				}
				if !primeTimeAtOrBefore(m.Timestamp, entry.Timestamp) {
					continue
				}
				if remainingUsage.NonZero() && entry.Usage == remainingUsage {
					if bestEI == -1 || attr.Entries[bestEI].Usage != remainingUsage ||
						(liveUsageCounts[entry.Usage] == 0 && liveUsageCounts[attr.Entries[bestEI].Usage] > 0) {
						bestEI = ei
					}
					continue
				}
				if bestEI == -1 || (liveUsageCounts[entry.Usage] == 0 && liveUsageCounts[attr.Entries[bestEI].Usage] > 0) {
					bestEI = ei
				}
			}
			if bestEI >= 0 {
				entryUsed[bestEI] = true
				remaining = remaining.SubClamped(attr.Entries[bestEI].Usage)
				reservedUsage = reservedUsage.Add(attr.Entries[bestEI].Usage)
			}
		}
		if unreserved := remainingUsage.SubClamped(reservedUsage); unreserved.NonZero() {
			for ei, entry := range attr.Entries {
				if entryUsed[ei] || !entry.Usage.NonZero() || !remaining.Covers(entry.Usage) {
					continue
				}
				if entry.Usage != unreserved {
					continue
				}
				entryUsed[ei] = true
				remaining = remaining.SubClamped(entry.Usage)
				unreserved = unreserved.SubClamped(entry.Usage)
				break
			}
			for ei, entry := range attr.Entries {
				if !unreserved.NonZero() {
					break
				}
				if entryUsed[ei] || !entry.Usage.NonZero() || !remaining.Covers(entry.Usage) {
					continue
				}
				if !unreserved.Covers(entry.Usage) {
					continue
				}
				entryUsed[ei] = true
				remaining = remaining.SubClamped(entry.Usage)
				unreserved = unreserved.SubClamped(entry.Usage)
			}
			if unreserved.NonZero() {
				remaining = remaining.SubClamped(unreserved)
			}
		}
	}

	// Pass 1: exact per-message match (matches Prime Agent's real message_end
	// attribution 1-to-1).
	for ei, entry := range attr.Entries {
		if entryUsed[ei] || !entry.Usage.NonZero() || !remaining.Covers(entry.Usage) {
			continue
		}
		bestCI, bestMI := -1, -1
		var bestTS time.Time
		for ci, child := range sorted {
			for mi, msg := range child.Messages {
				if msgMatched[ci][mi] || !msg.Usage.NonZero() {
					continue
				}
				if msg.Usage != entry.Usage || !primeTimeAtOrBefore(msg.Timestamp, entry.Timestamp) {
					continue
				}
				if bestCI == -1 {
					bestCI, bestMI, bestTS = ci, mi, msg.Timestamp
					continue
				}
				if !msg.Timestamp.IsZero() && (bestTS.IsZero() || msg.Timestamp.Before(bestTS)) {
					bestCI, bestMI, bestTS = ci, mi, msg.Timestamp
				}
			}
		}
		if bestCI >= 0 {
			entryUsed[ei] = true
			msgMatched[bestCI][bestMI] = true
			remaining = remaining.SubClamped(entry.Usage)
		}
	}

	// Pass 2: whole-child aggregate match for entries covering multiple
	// assistant messages in one child.
	for ei, entry := range attr.Entries {
		if entryUsed[ei] || !entry.Usage.NonZero() || !remaining.Covers(entry.Usage) {
			continue
		}
		for ci, child := range sorted {
			var sum PrimeTokenUsage
			var eligible []int
			for mi, msg := range child.Messages {
				if msgMatched[ci][mi] || !msg.Usage.NonZero() {
					continue
				}
				if !primeTimeAtOrBefore(msg.Timestamp, entry.Timestamp) {
					continue
				}
				sum = sum.Add(msg.Usage)
				eligible = append(eligible, mi)
			}
			if len(eligible) > 0 && sum == entry.Usage {
				entryUsed[ei] = true
				for _, mi := range eligible {
					msgMatched[ci][mi] = true
				}
				remaining = remaining.SubClamped(entry.Usage)
				break
			}
		}
	}

	// Pass 3: cumulative delta match when multiple non-explicit aggregate
	// overwrites on the same target sum to a child's unmatched usage.
	if remaining.NonZero() {
		var hasNonExplicit bool
		var latestTS time.Time
		for ei, entry := range attr.Entries {
			if entryUsed[ei] || entry.ExplicitChildUsage {
				continue
			}
			hasNonExplicit = true
			if !entry.Timestamp.IsZero() && (latestTS.IsZero() || entry.Timestamp.After(latestTS)) {
				latestTS = entry.Timestamp
			}
		}
		if hasNonExplicit {
			for ci, child := range sorted {
				var sum PrimeTokenUsage
				var eligible []int
				for mi, msg := range child.Messages {
					if msgMatched[ci][mi] || !msg.Usage.NonZero() {
						continue
					}
					if !primeTimeAtOrBefore(msg.Timestamp, latestTS) {
						continue
					}
					sum = sum.Add(msg.Usage)
					eligible = append(eligible, mi)
				}
				if len(eligible) > 0 && sum == remaining {
					for _, mi := range eligible {
						msgMatched[ci][mi] = true
					}
					break
				}
			}
		}
	}

	out := make(map[string]map[int]bool)
	for ci, child := range sorted {
		key := child.key()
		for mi, matched := range msgMatched[ci] {
			if !matched {
				continue
			}
			if out[key] == nil {
				out[key] = make(map[int]bool)
			}
			out[key][child.Messages[mi].Ordinal] = true
		}
	}
	return out
}

// findPrimeEntrySubset finds an exact subset of unused eligible entries summing
// to target within remaining. When matchCount is true and zeroedMsgs is
// non-empty, it requires one entry per zeroed message matching each message's
// timestamp; otherwise it accepts any subset whose entries are at or after the
// earliest zeroed message timestamp. Entries that do not match any live child's
// exact usage tuple are ordered ahead of entries matching live children so an
// archived sibling does not steal a surviving sibling's entries when both sum
// to the same aggregate.
func findPrimeEntrySubset(
	entries []PrimeAttributionEntry,
	entryUsed []bool,
	remaining PrimeTokenUsage,
	target PrimeTokenUsage,
	zeroedMsgs []PrimeChildMessageUsage,
	liveUsageCounts map[PrimeTokenUsage]int,
	matchCount bool,
) []int {
	if !target.NonZero() || !remaining.Covers(target) {
		return nil
	}
	if matchCount && len(zeroedMsgs) == 0 {
		return nil
	}
	var earliestTS time.Time
	for _, m := range zeroedMsgs {
		if m.Timestamp.IsZero() {
			continue
		}
		if earliestTS.IsZero() || m.Timestamp.Before(earliestTS) {
			earliestTS = m.Timestamp
		}
	}
	eligible := make([]int, 0, len(entries))
	for ei, entry := range entries {
		if entryUsed[ei] || !entry.Usage.NonZero() || !target.Covers(entry.Usage) {
			continue
		}
		if !matchCount && !primeTimeAtOrBefore(earliestTS, entry.Timestamp) {
			continue
		}
		eligible = append(eligible, ei)
	}
	if len(eligible) == 0 {
		return nil
	}
	slices.SortStableFunc(eligible, func(a, b int) int {
		la := liveUsageCounts[entries[a].Usage] > 0
		lb := liveUsageCounts[entries[b].Usage] > 0
		if la != lb {
			if !la {
				return -1
			}
			return 1
		}
		return cmp.Compare(a, b)
	})
	const maxSteps = 4096
	steps := 0
	if matchCount {
		picked := make([]bool, len(eligible))
		chosen := make([]int, 0, len(zeroedMsgs))
		var dfs func(mi int, sum PrimeTokenUsage) bool
		dfs = func(mi int, sum PrimeTokenUsage) bool {
			if steps >= maxSteps {
				return false
			}
			steps++
			if mi == len(zeroedMsgs) {
				return sum == target
			}
			msgTS := zeroedMsgs[mi].Timestamp
			for idx, ei := range eligible {
				if picked[idx] {
					continue
				}
				entry := entries[ei]
				if !primeTimeAtOrBefore(msgTS, entry.Timestamp) {
					continue
				}
				next := sum.Add(entry.Usage)
				if !target.Covers(next) {
					continue
				}
				picked[idx] = true
				chosen = append(chosen, ei)
				if dfs(mi+1, next) {
					return true
				}
				chosen = chosen[:len(chosen)-1]
				picked[idx] = false
			}
			return false
		}
		if dfs(0, PrimeTokenUsage{}) {
			return chosen
		}
		return nil
	}

	suffix := make([]PrimeTokenUsage, len(eligible)+1)
	for i := len(eligible) - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1].Add(entries[eligible[i]].Usage)
	}
	if !suffix[0].Covers(target) {
		return nil
	}
	chosen := make([]int, 0, len(eligible))
	var dfs func(idx int, sum PrimeTokenUsage) bool
	dfs = func(idx int, sum PrimeTokenUsage) bool {
		if steps >= maxSteps {
			return false
		}
		steps++
		if sum == target {
			return true
		}
		if idx == len(eligible) {
			return false
		}
		if !sum.Add(suffix[idx]).Covers(target) {
			return false
		}
		ei := eligible[idx]
		next := sum.Add(entries[ei].Usage)
		if target.Covers(next) {
			chosen = append(chosen, ei)
			if dfs(idx+1, next) {
				return true
			}
			chosen = chosen[:len(chosen)-1]
		}
		return dfs(idx+1, sum)
	}
	if dfs(0, PrimeTokenUsage{}) {
		return chosen
	}
	return nil
}
