package parser

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

// Generic protobuf wire-format walker used by both Antigravity
// agents. Callers read fields by the numbers in the producer's
// descriptors (see the gemini_coder.Step constants in
// antigravity.go); the walker extracts a permissive field tree and
// exposes helpers for strings and Timestamp-like (seconds, nanos)
// values by field number.

// agProtoCollectStrings walks the field tree and returns every
// UTF-8 string with at least minLen runes. Returned in encounter
// order. Duplicates are preserved (callers can dedupe). NUL runes
// are replaced with U+FFFD: they are valid UTF-8 (NUL-delimited
// tool output like `git ls-files -z` is realistic content), but a
// NUL that leaks into persisted content breaks `pg push`
// (PostgreSQL rejects NUL in text columns with SQLSTATE 22021),
// so the strings are sanitized rather than dropped.
func agProtoCollectStrings(
	fields []agProtoField, minLen int,
) []string {
	var out []string
	var walk func([]agProtoField)
	walk = func(fs []agProtoField) {
		for _, f := range fs {
			if f.Wire == pbWireBytes && f.Nested == nil {
				if s, ok := agProtoString(f); ok &&
					utf8.RuneCountInString(s) >= minLen {
					out = append(out,
						strings.ReplaceAll(s, "\x00", "\uFFFD"))
				}
			}
			if f.Nested != nil {
				walk(f.Nested)
			}
		}
	}
	walk(fields)
	return out
}

// agProtoLooksLikePrefix returns true when data starts with a
// well-formed protobuf field sequence — even if the final field
// runs off the end of data. Used to validate decryption
// candidates against a fixed-size sniff (e.g. the first 4KB):
// agProtoParse would reject a buffer truncated mid-field, which
// can throw away valid large transcripts. This validator accepts
// any clean prefix of fields plus a partially-read tail, as long
// as at least one full field decoded cleanly first.
func agProtoLooksLikePrefix(data []byte) bool {
	pos := 0
	parsed := 0
	for pos < len(data) {
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return parsed > 0
		}
		pos += n
		number := int(tag >> 3)
		wire := int(tag & 0x7)
		if number < 1 || number > 100000 {
			return false
		}
		switch wire {
		case pbWireVarint:
			_, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return parsed > 0
			}
			pos += m
		case pbWireFixed64:
			if pos+8 > len(data) {
				return parsed > 0
			}
			pos += 8
		case pbWireFixed32:
			if pos+4 > len(data) {
				return parsed > 0
			}
			pos += 4
		case pbWireBytes:
			ln, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return parsed > 0
			}
			pos += m
			if ln > uint64(len(data)-pos) {
				return parsed > 0
			}
			pos += int(ln)
		case pbWireStartGroup, pbWireEndGroup:
			// deprecated; skip
		default:
			return false
		}
		parsed++
	}
	return parsed > 0
}

// agProtoTimestamp returns (seconds, nanos, ok) when fields
// match the google.protobuf.Timestamp shape: field 1 varint
// seconds, optional field 2 varint nanos, and no other fields.
// A nanos value outside [0, 1e9) marks the message as not a
// Timestamp: the spec bounds nanos to that range, and a larger
// varint cast to int32 could go negative and shift time.Unix
// results outside the plausibility window callers check on
// seconds alone.
func agProtoTimestamp(
	fields []agProtoField,
) (int64, int32, bool) {
	var sec int64
	var nanos int32
	sawSec := false
	for _, f := range fields {
		if f.Wire != pbWireVarint {
			return 0, 0, false
		}
		switch f.Number {
		case 1:
			sec = int64(f.Varint)
			sawSec = true
		case 2:
			if f.Varint >= 1_000_000_000 {
				return 0, 0, false
			}
			nanos = int32(f.Varint)
		default:
			return 0, 0, false
		}
	}
	return sec, nanos, sawSec
}
