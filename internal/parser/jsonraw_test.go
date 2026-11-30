package parser

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// jsonStringSeeds are raw JSON string literals, well formed and not, that
// decodeJSONString must decode as gjson does or decline.
var jsonStringSeeds = []string{
	`""`,
	`"plain"`,
	`"line1\nline2\t\"quoted\"\\slash\/\b\f\r"`,
	`"\u0041\u00e9\u4e2d"`,
	`"\uD83D\uDE00"`,
	`"\uD83D"`,
	`"\uDE00\uD83D"`,
	`"\uD83D\u0041"`,
	`"\uD83Dx"`,
	`"\uD83D\u00"`,
	`"\u00zz"`,
	`"\u12"`,
	`"\x"`,
	`"trailing\"`,
	`"a" "b"`,
	`  "padded"  `,
	"\"raw\ttab\\n\"",
	"\"raw\ttab\"",
	"\"bad utf8 \xff\\n\"",
	`"`,
	`x`,
	``,
	`["not","a","string"]`,
}

func TestDecodeJSONStringLiterals(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", `""`, ""},
		{"no escapes", `"plain text"`, "plain text"},
		{"short escapes", `"a\nb\t\"c\"\\d\/e\bf\fg\r"`, "a\nb\t\"c\"\\d/e\bf\fg\r"},
		{"unicode escapes", `"\u0041\u00e9\u4e2d\u0000"`, "A\u00e9\u4e2d\x00"},
		{"surrogate pair", `"x\uD83D\uDE00y"`, "x\U0001F600y"},
		{"lone surrogate", `"x\uD83Dy"`, "x\uFFFDy"},
		{"surrogate then other escape", `"\uD83D\u0041"`, "\uFFFD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decodeJSONString(tt.raw)
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want, DecodeContent(tt.raw))
			assert.Equal(t, len(tt.want), rawToolResultContentLength(tt.raw))
		})
	}
}

func TestDecodeJSONStringDeclinesWhatGJSONHandlesSpecially(t *testing.T) {
	for _, raw := range []string{
		`"\x"`, `"\u12"`, `"\u00zz"`, `"\uD83D\u00"`, `"trailing\"`,
		`"a" "b"`, `  "padded"`, "\"raw\ttab\\n\"", `"`, ``, `[1]`,
	} {
		_, ok := decodeJSONString(raw)
		assert.False(t, ok, "raw %q", raw)
	}
}

// assertDecodesLikeGJSON checks the contract of the string helpers: whenever
// they decode raw themselves, the result is what gjson returns.
func assertDecodesLikeGJSON(t *testing.T, raw string) {
	t.Helper()
	want := gjson.Parse(raw)
	if got, ok := decodeJSONString(raw); ok {
		require.Equal(t, gjson.String, want.Type, "raw %q", raw)
		require.Equal(t, want.Str, got, "raw %q", raw)
	}
	require.Equal(t, decodeContent(want), DecodeContent(raw), "raw %q", raw)
	require.Equal(t, toolResultContentLength(want), rawToolResultContentLength(raw), "raw %q", raw)
}

func TestDecodeJSONStringMatchesGJSON(t *testing.T) {
	for _, raw := range jsonStringSeeds {
		assertDecodesLikeGJSON(t, raw)
	}
}

func FuzzDecodeJSONString(f *testing.F) {
	for _, raw := range jsonStringSeeds {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		assertDecodesLikeGJSON(t, raw)
	})
}

// jsonObjectSeeds are objects, well formed and not, that forEachObjectMember
// must read as gjson does or decline.
var jsonObjectSeeds = []string{
	`{}`,
	` { } `,
	`{"content":"x"}`,
	`{"type":"tool_result","tool_use_id":"t","content":"a\"}\\","is_error":false}`,
	`{"a":{"content":"nested"},"content":[1,{"b":"]}"},"c"],"z":null}`,
	`{"a":1,"content":-1.5e+3,"content":"second"}`,
	`{ "a" : true , "content" : "spaced" }`,
	`{"cont\u0065nt":"escaped name"}`,
	`{"a":tru"content":1,"content":2}`,
	`{"a":truex,"content":1}`,
	`{"a":1 "content":2}`,
	`{"a":1,}`,
	`{"a":(1),"content":2}`,
	`{"a":[(],"content":2}`,
	`{"a":"unterminated`,
	`{"a":[1,2`,
	`{"a":NaN,"content":1}`,
	`{"a":,"content":1}`,
	`{"content":}`,
	`{"a":1}trailing`,
	`{}""000`,
	`{"":.}`,
	`{"a":01,"b":-0.5e-3,"c":1E+2,"d":-,"e":1.}`,
	`{"a":1}"content":2`,
	`{"a":1} `,
	`["content"]`,
	`"content"`,
	``,
}

type jsonMember struct{ name, value string }

// assertScansLikeGJSON checks the contract of the object scanner: whenever it
// reads an object itself, it reports the members gjson reports.
func assertScansLikeGJSON(t *testing.T, obj string) {
	t.Helper()
	var got []jsonMember
	ok := forEachObjectMember(obj, func(name, value string) bool {
		got = append(got, jsonMember{name, value})
		return true
	})
	if ok {
		var want []jsonMember
		gjson.Parse(obj).ForEach(func(key, value gjson.Result) bool {
			want = append(want, jsonMember{key.Str, value.Raw})
			return true
		})
		require.Equal(t, want, got, "object %q", obj)
	}

	var gotBytes []jsonMember
	okBytes := forEachObjectMember([]byte(obj), func(name, value []byte) bool {
		gotBytes = append(gotBytes, jsonMember{string(name), string(value)})
		return true
	})
	require.Equal(t, ok, okBytes, "object %q", obj)
	require.Equal(t, got, gotBytes, "object %q", obj)

	if raw, ok := objectMemberRaw(obj, "content"); ok {
		require.Equal(t, gjson.Get(obj, "content").Raw, raw, "object %q", obj)
	}
}

func TestForEachObjectMemberMatchesGJSON(t *testing.T) {
	for _, obj := range jsonObjectSeeds {
		assertScansLikeGJSON(t, obj)
	}
}

func FuzzForEachObjectMember(f *testing.F) {
	for _, obj := range jsonObjectSeeds {
		f.Add(obj)
	}
	f.Fuzz(func(t *testing.T, obj string) {
		assertScansLikeGJSON(t, obj)
	})
}

func TestObjectMemberRaw(t *testing.T) {
	tests := []struct {
		name   string
		obj    string
		want   string
		wantOK bool
	}{
		{"string with braces and escapes", `{"type":"tool_result","content":"a\"}\\","is_error":false}`, `"a\"}\\"`, true},
		{"array", `{"content":[{"type":"text","text":"]"}],"x":1}`, `[{"type":"text","text":"]"}]`, true},
		{"first duplicate wins", `{"content":1,"content":2}`, `1`, true},
		{"nested member is not a match", `{"a":{"content":1}}`, ``, true},
		{"absent", `{"a":1}`, ``, true},
		{"escaped name is left to gjson", `{"cont\u0065nt":1}`, ``, false},
		{"missing comma is left to gjson", `{"a":1 "content":2}`, ``, false},
		{"not an object", `[1]`, ``, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := objectMemberRaw(tt.obj, "content")
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// allocatedBytes reports the heap bytes fn allocates. Callers must not run
// in parallel, because the counter is process-wide.
func allocatedBytes(t *testing.T, fn func()) uint64 {
	t.Helper()
	if raceEnabled {
		t.Skip("allocation sizes are unreliable under the race detector")
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestLargeToolResultIsNotCopiedToReadOrDecodeIt(t *testing.T) {
	payload := strings.Repeat("line of tool output with \"quotes\"\n", 30_000) // ~1 MiB
	raw := mustJSONString(t, payload)
	content := gjson.Parse(`[{"type":"tool_result","tool_use_id":"toolu_1","content":` + raw + `,"is_error":true}]`)

	var results []ParsedToolResult
	parsed := allocatedBytes(t, func() {
		_, _, _, _, _, _, results = ExtractTextContent(t.Context(), content)
	})
	require.Len(t, results, 1)
	assert.Equal(t, raw, results[0].ContentRaw)
	assert.Equal(t, len(payload), results[0].ContentLength)
	assert.Equal(t, "errored", results[0].Status)
	assert.Less(t, parsed, uint64(len(payload)/8),
		"reading a tool result's raw text and length must not decode it")

	var decoded string
	decodedBytes := allocatedBytes(t, func() {
		decoded = DecodeContent(results[0].ContentRaw)
	})
	assert.Equal(t, payload, decoded)
	assert.Less(t, decodedBytes, uint64(len(payload)*3/2),
		"decoding a tool result must allocate it once")
}
