package antigravity

// Fuzz targets for the Antigravity wire-walk (GitHub #648).
//
// The Antigravity format is an undocumented, unversioned protobuf
// schema that has changed across dot releases; fixtures only cover
// payload shapes we have happened to observe. These targets assert
// output INVARIANTS instead of expected values, so corner cases we
// cannot enumerate still have pinned properties:
//
//   - AgProtoParse: never panics, returns a structurally sound
//     field tree bounded by the input, and is deterministic. The
//     total-fields allocation budget (each two-byte wire field
//     decodes into a ~100-byte struct, so unbudgeted parses
//     amplify memory two orders of magnitude) is asserted here
//     but pinned deterministically by TestAgProtoFieldBudget:
//     mutated inputs stay far too small to probe it.
//   - decodeAntigravityStep: messages contain text, thinking, a tool call,
//     or a result. Text is valid UTF-8 without NUL bytes. Calls belong to
//     the assistant and results to the user. Timestamps are zero or
//     inside the 2000..2100 plausibility window.
//   - extractModelName: empty or printable with at least one letter
//     (the 2026-06-11 incident: a nested protobuf fragment whose
//     bytes are all < 0x80 is valid UTF-8, leaked into
//     messages.model, and broke pg push with SQLSTATE 22021).
//   - extractTokenUsage: counts are non-negative and bounded by
//     maxPlausibleTokens, including the input+output sum used as a
//     combined plausibility guard. Reasoning is always 0 (no per-field
//     breakdown available in gen_metadata).
//
// Plain `go test` runs the f.Add seeds plus any regression inputs
// committed under testdata/fuzz/<Target>/, so the corpus is enforced
// on every CI run; `go test -fuzz=<Target>` explores from there.

import (
	"bytes"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// agIncidentFragment is the real gen_metadata fragment (hex
// 080020022A0201024001) that extractModelName persisted verbatim as
// a model name before isPlausibleModelName existed: every byte is
// < 0x80, so it passes utf8.Valid while containing a NUL.
var agIncidentFragment = []byte{
	0x08, 0x00, 0x20, 0x02, 0x2A, 0x02, 0x01, 0x02, 0x40, 0x01,
}

// fuzzAgTimestamp encodes a google.protobuf.Timestamp-shaped message.
func fuzzAgTimestamp(sec, nanos uint64) []byte {
	return parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: sec},
		{Num: 2, Wire: parser.PbWireVarint, Varint: nanos},
	})
}

// fuzzAgWireSeeds returns payloads exercising the walker: realistic
// step and gen_metadata shapes, the incident fragment, and malformed
// edges (truncated varints, oversized lengths, deep nesting, group
// wire types, window-boundary timestamps).
func fuzzAgWireSeeds() [][]byte {
	userStep := agTestUserStep(1_779_326_586, "Please refactor the sync engine to retry failed pushes.")
	nulStep := agTestUserStep(1_779_326_586, "Text with a NUL\x00inside.")
	// f2=5529 (uncached input), f3=72 (total output), f5=38885 (cache-read).
	// Remapped field semantics cross-validated against sidecar ground truth.
	usageBlock := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1020},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 5529},
		{Num: 3, Wire: parser.PbWireVarint, Varint: 72},
		{Num: 5, Wire: parser.PbWireVarint, Varint: 38885},
	})
	genMeta := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 17, Wire: parser.PbWireBytes, Bytes: usageBlock},
		{Num: 21, Wire: parser.PbWireBytes, Bytes: []byte("gemini-3.5-flash")},
	})
	nestedFragmentModel := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 2, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
			{Num: 21, Wire: parser.PbWireBytes, Bytes: agIncidentFragment},
		})},
	})
	// Decoy: f2 input above cap.
	usageDecoyLatency := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1020},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 2_000_001},
		{Num: 3, Wire: parser.PbWireVarint, Varint: 1},
	})
	// Decoy: f3 output with wrong wire type.
	usageDecoyWire := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1020},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 5},
		{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte("xx")},
	})
	// Decoy: f2+f3 sum above cap (each individually plausible).
	usageDecoyFoldedCap := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1020},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 2_000_000},
		{Num: 3, Wire: parser.PbWireVarint, Varint: 2_000_000},
	})
	onion := []byte("core")
	for range parser.AgProtoMaxDepth + 4 {
		onion = parsertest.EncodePB([]testkit.ProtoField{
			{Num: 1, Wire: parser.PbWireBytes, Bytes: onion},
		})
	}
	// A displayable step exercises timestamp validation in the decoder.
	stepWithTS := func(sec, nanos uint64) []byte {
		return agTestStep(15, 0,
			[]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: fuzzAgTimestamp(sec, nanos)}},
			testkit.ProtoField{Num: 20, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("Timestamp probe")},
			})})
	}
	return [][]byte{
		nil,
		{0x00},                               // zero field number
		{0x80},                               // truncated tag varint
		{0x08},                               // varint field, missing value
		{0x0A, 0xFF, 0xFF, 0xFF, 0xFF, 0x0F}, // length far past input
		{0x09, 0x01},                         // short fixed64
		{0x0D, 0x01, 0x02},                   // short fixed32
		{0x0B, 0x0C},                         // start/end group pair
		{0x08, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x01}, // 10-byte varint
		agIncidentFragment,
		userStep,
		nulStep,
		genMeta,
		nestedFragmentModel,
		usageDecoyLatency,
		usageDecoyWire,
		usageDecoyFoldedCap,
		onion,
		bytes.Repeat([]byte{0x08, 0x00}, 64), // dense minimal fields
		fuzzAgTimestamp(1_779_326_586, 4_000_000_000), // nanos out of range
		// Out-of-range nanos in a planner step with a response.
		stepWithTS(1_779_326_586, 4_000_000_000),
		stepWithTS(946_684_800, 0),             // window lower bound (excluded)
		stepWithTS(946_684_801, 999_999_999),   // first inside window
		stepWithTS(4_102_444_799, 999_999_999), // last inside window
		stepWithTS(4_102_444_800, 0),           // window upper bound (excluded)
		parsertest.EncodePB([]testkit.ProtoField{
			{Num: 21, Wire: parser.PbWireBytes, Bytes: []byte("   ")},
		}), // whitespace-only model candidate
		parsertest.EncodePB([]testkit.ProtoField{
			{Num: 19, Wire: parser.PbWireBytes, Bytes: []byte("123-456_789")},
		}), // letterless model candidate
	}
}

// checkAgProtoFieldTree asserts the structural invariants of a
// decoded field tree against the buffer it was parsed from: positive
// field numbers, wire types from the wire-format enum, fixed payloads
// of exactly 4/8 bytes, length-delimited payloads no longer than the
// enclosing buffer, and nesting bounded by the recursion cap. Returns
// the total number of fields in the tree so callers can assert the
// allocation budget.
func checkAgProtoFieldTree(
	t *testing.T, fields []parser.AgProtoField, buf []byte, depth int,
) int {
	t.Helper()

	require.LessOrEqual(t, depth, parser.AgProtoMaxDepth,
		"nested past the recursion cap")
	total := len(fields)
	for _, f := range fields {
		assert.GreaterOrEqual(t, f.Number, 1, "field number")
		switch f.Wire {
		case parser.PbWireVarint:
			assert.Nil(t, f.Fixed, "varint field carries fixed bytes")
			assert.Nil(t, f.Bytes, "varint field carries payload")
		case parser.PbWireFixed64:
			assert.Len(t, f.Fixed, 8, "fixed64 payload")
		case parser.PbWireFixed32:
			assert.Len(t, f.Fixed, 4, "fixed32 payload")
		case parser.PbWireBytes:
			assert.LessOrEqual(t, len(f.Bytes), len(buf),
				"payload longer than enclosing buffer")
			if f.Nested != nil {
				total += checkAgProtoFieldTree(
					t, f.Nested, f.Bytes, depth+1,
				)
			}
		case parser.PbWireStartGroup, parser.PbWireEndGroup:
			assert.Nil(t, f.Fixed, "group field carries fixed bytes")
			assert.Nil(t, f.Bytes, "group field carries payload")
		default:
			assert.Failf(t, "unknown wire type",
				"field %d wire %d", f.Number, f.Wire)
		}
	}
	return total
}

func FuzzAgProtoParse(f *testing.F) {
	for _, seed := range fuzzAgWireSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		fields, err := parser.AgProtoParse(data)
		if err != nil {
			return
		}
		total := checkAgProtoFieldTree(t, fields, data, 0)
		assert.LessOrEqual(t, total, parser.AgProtoMaxFields,
			"decoded fields exceed the allocation budget")
		again, err := parser.AgProtoParse(data)
		require.NoError(t, err, "second parse of accepted input")
		assert.Equal(t, fields, again, "parse is not deterministic")
	})
}

func FuzzAgProtoLooksLikePrefix(f *testing.F) {
	for _, seed := range fuzzAgWireSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// Panic safety only: the prefix sniff runs on untrusted
		// decryption candidates, but shares no output contract
		// with the full parse (it bounds field numbers, the
		// parser does not).
		first := agProtoLooksLikePrefix(data)
		assert.Equal(t, first, agProtoLooksLikePrefix(data),
			"prefix sniff is not deterministic")
	})
}

func FuzzDecodeAntigravityStep(f *testing.F) {
	for i, seed := range fuzzAgWireSeeds() {
		f.Add(i, 14, seed)
		f.Add(i, 2, seed)
	}
	call := agTestToolCall{id: "tc-1", name: "view_file", args: `{}`}
	f.Add(0, 15, agTestPlannerStep(1_779_326_586, "", "", call))
	f.Add(0, 15, agTestPlannerStep(1_779_326_586, "", "thinking"))
	f.Add(1, 132, agTestToolStep(1_779_326_587, call, "file contents"))
	f.Add(2, 17, agTestErrorStep(1_779_326_588, "error details"))
	f.Add(3, 101, agTestSystemStep(1_779_326_589, "system message"))
	windowMin := time.Unix(946_684_801, 0)
	windowMax := time.Unix(4_102_444_800, 0)
	f.Fuzz(func(t *testing.T, idx, stepType int, payload []byte) {
		msg, ok := decodeAntigravityStep(idx, stepType, payload)
		if !ok {
			return
		}
		require.True(t, msg.Content != "" || msg.ThinkingText != "" || len(msg.ToolCalls) > 0 || len(msg.ToolResults) > 0,
			"decoded message has no text, thinking, calls, or results")
		assert.True(t, utf8.ValidString(msg.Content),
			"content is not valid UTF-8")
		assert.NotContains(t, msg.Content, "\x00",
			"content contains a NUL byte")
		assert.Equal(t, len(msg.Content), msg.ContentLength)
		assert.Contains(t, []parser.RoleType{parser.RoleUser, parser.RoleAssistant}, msg.Role)
		if len(msg.ToolResults) > 0 || msg.IsSystem {
			assert.Equal(t, parser.RoleUser, msg.Role)
		}
		if len(msg.ToolCalls) > 0 || msg.HasThinking {
			assert.Equal(t, parser.RoleAssistant, msg.Role)
		}
		if !msg.Timestamp.IsZero() {
			assert.False(t, msg.Timestamp.Before(windowMin),
				"timestamp %v before plausibility window", msg.Timestamp)
			assert.True(t, msg.Timestamp.Before(windowMax),
				"timestamp %v after plausibility window", msg.Timestamp)
		}
	})
}

func FuzzExtractModelName(f *testing.F) {
	for _, seed := range fuzzAgWireSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, model := range []string{
			extractModelName(data),
			func() string {
				m, _ := resolveAntigravityGenerationModel(data, "")
				return m
			}(),
		} {
			if model == "" {
				continue
			}
			hasLetter := false
			for _, r := range model {
				assert.True(t, unicode.IsPrint(r),
					"model %q contains non-printable rune %q", model, r)
				if unicode.IsLetter(r) {
					hasLetter = true
				}
			}
			assert.True(t, hasLetter, "model %q has no letters", model)
		}
	})
}

func FuzzExtractTokenUsage(f *testing.F) {
	for _, seed := range fuzzAgWireSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		block, ok := extractTokenUsage(data)
		if !ok {
			assert.Zero(t, block.UncachedInput)
			assert.Zero(t, block.TotalOutput)
			assert.Zero(t, block.CacheRead)
			return
		}
		for name, v := range map[string]int{
			"uncachedInput": block.UncachedInput, "totalOutput": block.TotalOutput, "cacheRead": block.CacheRead,
		} {
			assert.GreaterOrEqual(t, v, 0, "%s tokens negative", name)
			assert.LessOrEqual(t, v, maxPlausibleTokens,
				"%s tokens above plausibility cap", name)
		}
		// The caller uses input+output as a combined plausibility guard
		// (each independently bounded, but decoys with both near the cap
		// are implausible for a single generation).
		assert.LessOrEqual(t, block.UncachedInput+block.TotalOutput, maxPlausibleTokens,
			"input+output above plausibility cap")
	})
}
