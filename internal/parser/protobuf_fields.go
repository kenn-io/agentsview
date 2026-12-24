package parser

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"
)

const (
	PbWireVarint     = 0
	PbWireFixed64    = 1
	PbWireBytes      = 2
	PbWireStartGroup = 3 // deprecated, ignored
	PbWireEndGroup   = 4 // deprecated, ignored
	PbWireFixed32    = 5

	// AgProtoMaxDepth caps nested-message recursion to keep
	// malformed payloads from exploding the call stack.
	AgProtoMaxDepth = 32

	// AgProtoMaxFields caps the total number of fields decoded
	// across one parse, including speculative nested re-parses.
	// Each wire field can be as small as two bytes but decodes
	// into a ~100-byte AgProtoField, so without a budget a flat
	// run of minimal varint fields amplifies memory by two
	// orders of magnitude (an 8 MiB blob allocates over 1 GiB).
	// Step payloads, gen_metadata, and decrypted .pb transcripts
	// are unbounded blobs, so the depth cap alone does not bound
	// allocation: the blowup is breadth, not nesting. On
	// exhaustion the walk truncates rather than fails (see
	// AgProtoParse), so a payload past the budget degrades to a
	// decoded prefix instead of losing everything. Real payloads
	// sit well under the cap (the largest observed gen_metadata
	// blob, 186 KB, could hold at most ~95k minimal fields).
	AgProtoMaxFields = 1 << 20
)

// errAgProtoBudget signals that the shared total-fields budget ran
// out mid-walk. It never escapes AgProtoParse: the partial result is
// returned instead.
var errAgProtoBudget = errors.New("antigravity proto: too many fields")

// AgProtoField is one wire-format field decoded from a payload.
// For length-delimited fields, Bytes holds the raw payload and
// Nested holds the recursively-decoded sub-fields when the
// payload looks like a well-formed message; Nested is nil when
// the payload is opaque (likely a string or binary blob).
type AgProtoField struct {
	Number int
	Wire   int
	// Varint holds the value when Wire == PbWireVarint.
	Varint uint64
	// Fixed holds the raw 4 or 8 bytes when Wire is fixed32/64.
	Fixed []byte
	// Bytes holds the length-delimited payload as-is.
	Bytes []byte
	// Nested is set when Bytes was successfully reparsed as a
	// nested message. Nil if the payload is not a message.
	Nested []AgProtoField
}

// AgProtoParse decodes a protobuf payload into a flat slice of
// fields at the top level. Length-delimited sub-payloads are
// speculatively re-parsed as nested messages. A payload that runs
// past the total-fields budget yields the decoded prefix rather
// than an error: the memory bound holds either way, and a huge
// transcript should degrade to partial content, not disappear.
func AgProtoParse(data []byte) ([]AgProtoField, error) {
	budget := AgProtoMaxFields
	fields, err := agProtoParseDepth(data, 0, &budget)
	if errors.Is(err, errAgProtoBudget) {
		return fields, nil
	}
	return fields, err
}

// agProtoParseDepth decodes one message level. budget is shared
// across the whole parse tree (failed speculative nested parses
// included, since their discarded fields were still allocated)
// and makes total allocation independent of how adversarially
// dense the input packs its fields. On exhaustion it returns the
// fields decoded so far alongside errAgProtoBudget; a nested
// caller drops the partial slice (the payload stays opaque) while
// the top-level caller keeps it.
func agProtoParseDepth(
	data []byte, depth int, budget *int,
) ([]AgProtoField, error) {
	if depth > AgProtoMaxDepth {
		return nil, errors.New("antigravity proto: max depth")
	}
	var out []AgProtoField
	pos := 0
	for pos < len(data) {
		if *budget <= 0 {
			return out, errAgProtoBudget
		}
		*budget--
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return nil, errors.New("antigravity proto: bad tag")
		}
		pos += n
		number := int(tag >> 3)
		wire := int(tag & 0x7)
		if number <= 0 {
			return nil, errors.New("antigravity proto: zero field")
		}
		f := AgProtoField{Number: number, Wire: wire}
		switch wire {
		case PbWireVarint:
			v, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return nil, errors.New(
					"antigravity proto: bad varint",
				)
			}
			f.Varint = v
			pos += m
		case PbWireFixed64:
			if pos+8 > len(data) {
				return nil, errors.New(
					"antigravity proto: short fixed64",
				)
			}
			f.Fixed = data[pos : pos+8]
			pos += 8
		case PbWireFixed32:
			if pos+4 > len(data) {
				return nil, errors.New(
					"antigravity proto: short fixed32",
				)
			}
			f.Fixed = data[pos : pos+4]
			pos += 4
		case PbWireBytes:
			ln, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return nil, errors.New(
					"antigravity proto: bad length",
				)
			}
			pos += m
			// Overflow-safe: pos <= len(data) is invariant (Uvarint
			// caps m), so len(data)-pos is non-negative. Comparing
			// against ln without addition avoids uint64 wrap on a
			// malformed huge length varint.
			if ln > uint64(len(data)-pos) {
				return nil, errors.New(
					"antigravity proto: short bytes",
				)
			}
			f.Bytes = data[pos : pos+int(ln)]
			pos += int(ln)
			if nested, err := agProtoParseDepth(
				f.Bytes, depth+1, budget,
			); err == nil && agProtoLooksLikeMessage(nested) {
				f.Nested = nested
			}
		case PbWireStartGroup, PbWireEndGroup:
			// Skip; deprecated and not used by Antigravity.
		default:
			return nil, errors.New(
				"antigravity proto: unknown wire type",
			)
		}
		out = append(out, f)
	}
	return out, nil
}

// agProtoLooksLikeMessage returns true when the decoded fields
// look more like a nested message than coincidentally-parseable
// random bytes (e.g. UTF-8 strings whose first byte happens to
// decode as a valid tag). The heuristic: at least one field and
// every field's number is in a reasonable range.
func agProtoLooksLikeMessage(fields []AgProtoField) bool {
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		if f.Number < 1 || f.Number > 100000 {
			return false
		}
	}
	return true
}

// AgProtoString returns the payload of f as a UTF-8 string when
// f is length-delimited and the bytes parse as valid UTF-8.
func AgProtoString(f AgProtoField) (string, bool) {
	if f.Wire != PbWireBytes {
		return "", false
	}
	if !utf8.Valid(f.Bytes) {
		return "", false
	}
	return string(f.Bytes), true
}

// AgProtoFind returns the first sub-field with the given field
// number, descending into Nested messages.
func AgProtoFind(
	fields []AgProtoField, number int,
) (AgProtoField, bool) {
	for _, f := range fields {
		if f.Number == number {
			return f, true
		}
	}
	return AgProtoField{}, false
}
