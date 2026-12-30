package antigravity

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestAntigravityCLIUserRequestContent(t *testing.T) {
	tests := []struct {
		name, content, want string
		assistant           bool
	}{
		{name: "plain", content: "  Keep my spacing\n", want: "  Keep my spacing\n"},
		{name: "missing closing tag", content: "<USER_REQUEST>unfinished", want: "<USER_REQUEST>unfinished"},
		{name: "complete", content: "<USER_REQUEST>\nFirst line\nSecond line\n</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", want: "First line\nSecond line"},
		{name: "request whitespace", content: "<USER_REQUEST>\n\n    code  \n\n</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", want: "\n    code  \n"},
		{name: "bare literal wrapper", content: "<USER_REQUEST>Prompt</USER_REQUEST>", want: "<USER_REQUEST>Prompt</USER_REQUEST>"},
		{name: "nested literal tags", content: "<USER_REQUEST>Explain <USER_REQUEST>hello</USER_REQUEST> tags.</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", want: "Explain <USER_REQUEST>hello</USER_REQUEST> tags."},
		{name: "closing tag in metadata", content: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>Describe </USER_REQUEST> here.</ADDITIONAL_METADATA>", want: "Prompt"},
		{name: "CRLF and settings", content: " \r\n<USER_REQUEST>\r\nPrompt\r\n</USER_REQUEST>\r\n<ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>\r\n<USER_SETTINGS_CHANGE>setting</USER_SETTINGS_CHANGE>\r\n", want: "Prompt"},
		{name: "unknown tail", content: "<USER_REQUEST>Prompt</USER_REQUEST><OTHER>context</OTHER>", want: "<USER_REQUEST>Prompt</USER_REQUEST><OTHER>context</OTHER>"},
		{name: "trailing prose", content: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>prose", want: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>prose"},
		{name: "incomplete metadata", content: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context", want: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context"},
		{name: "incomplete settings", content: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA><USER_SETTINGS_CHANGE>setting", want: "<USER_REQUEST>Prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA><USER_SETTINGS_CHANGE>setting"},
		{name: "empty request", content: "<USER_REQUEST> \n</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", want: "<USER_REQUEST> \n</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>"},
		{name: "mid-text literal tags", content: "Explain <USER_REQUEST>Prompt</USER_REQUEST> tags.", want: "Explain <USER_REQUEST>Prompt</USER_REQUEST> tags."},
		{name: "assistant", content: "<USER_REQUEST>quoted prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", want: "<USER_REQUEST>quoted prompt</USER_REQUEST><ADDITIONAL_METADATA>context</ADDITIONAL_METADATA>", assistant: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.assistant {
				msg := parser.ParsedMessage{Role: parser.RoleAssistant, Content: tc.content}
				normalizeAntigravityCLIUserMessage(&msg, nil)
				assert.Equal(t, tc.want, msg.Content)
				return
			}
			assert.Equal(t, tc.want, extractAntigravityCLIUserRequest(tc.content))
		})
	}
}

// newAntigravityTestProvider builds a concrete antigravityProvider for the given
// roots so package tests can exercise the folded discovery, source-lookup, and
// parse behavior directly through provider methods.
func newAntigravityTestProvider(t *testing.T, roots ...string) *antigravityProvider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentAntigravity, parser.ProviderConfig{Roots: roots})
	require.True(t, ok)
	ap, ok := provider.(*antigravityProvider)
	require.True(t, ok)
	return ap
}

// newAntigravityCLITestProvider builds a concrete antigravityCLIProvider for the
// given roots.
func newAntigravityCLITestProvider(t *testing.T, roots ...string) *antigravityCLIProvider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: roots})
	require.True(t, ok)
	cp, ok := provider.(*antigravityCLIProvider)
	require.True(t, ok)
	return cp
}

// discoverAntigravityTestSessions discovers IDE sessions under root through the
// provider, returning the legacy DiscoveredFile shape the tests assert against.
// It replaces the removed package-level DiscoverAntigravitySessions entrypoint.
func discoverAntigravityTestSessions(t *testing.T, root string) []parser.DiscoveredFile {
	t.Helper()
	paths, err := newAntigravityTestProvider(t, root).sources.discoverSessionPaths(root)
	require.NoError(t, err)
	files := make([]parser.DiscoveredFile, 0, len(paths))
	for _, path := range paths {
		files = append(files, parser.DiscoveredFile{Path: path, Agent: parser.AgentAntigravity})
	}
	return files
}

// findAntigravityTestSourceFile resolves an IDE session id to a DB path through
// the provider, replacing the removed FindAntigravitySourceFile.
func findAntigravityTestSourceFile(t *testing.T, root, id string) string {
	t.Helper()
	return newAntigravityTestProvider(t, root).sources.findSourceFile(root, id)
}

// parseAntigravityTestSession parses an IDE session DB through the provider-owned
// parse method, replacing the removed package-level ParseAntigravitySession.
func parseAntigravityTestSession(
	t *testing.T, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	t.Helper()
	return newAntigravityTestProvider(t).parseSession(t.Context(), path, project, machine)
}

// discoverAntigravityCLITestSessions discovers CLI sessions under root through
// the provider, replacing the removed DiscoverAntigravityCLISessions.
func discoverAntigravityCLITestSessions(t *testing.T, root string) []parser.DiscoveredFile {
	t.Helper()
	return newAntigravityCLITestProvider(t, root).sources.discoverSessions(root)
}

// findAntigravityCLITestSourceFile resolves a CLI session id to a source path
// through the provider, replacing the removed FindAntigravityCLISourceFile.
func findAntigravityCLITestSourceFile(t *testing.T, root, id string) string {
	t.Helper()
	return newAntigravityCLITestProvider(t, root).sources.findSourceFile(root, id)
}

// parseAntigravityCLITestSessionWithStatus parses a CLI session through the
// provider-owned parse method, replacing the removed package-level
// ParseAntigravityCLISessionWithStatus.
func parseAntigravityCLITestSessionWithStatus(
	t *testing.T, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, AntigravityCLIParseStatus, error) {
	t.Helper()
	return newAntigravityCLITestProvider(t).parseSessionWithStatus(
		t.Context(), path, project, "", machine,
	)
}

// parseAntigravityCLITestSession is the no-status convenience wrapper the tests
// use, replacing the removed package-level ParseAntigravityCLISession.
func parseAntigravityCLITestSession(
	t *testing.T, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()
	sess, msgs, _, _, err := parseAntigravityCLITestSessionWithStatus(t, path, project, machine)
	return sess, msgs, err
}

// ---- protobuf wire walker -------------------------------------

// Step payload builders in the gemini_coder.Step layout the Antigravity
// CLI stores in steps.step_payload.

// agTestToolCall is one ChatToolCall.
type agTestToolCall struct{ id, name, args string }

func (c agTestToolCall) encode() []byte {
	return parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(c.id)},
		{Num: 2, Wire: parser.PbWireBytes, Bytes: []byte(c.name)},
		{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte(c.args)},
	})
}

// agTestStep encodes a step of kind created at unix seconds, with extra
// metadata fields and the given body fields. Zero omits created_at.
func agTestStep(kind int, unix uint64, metadata []testkit.ProtoField, body ...testkit.ProtoField) []byte {
	if unix != 0 {
		created := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireVarint, Varint: unix}})
		metadata = append([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: created}}, metadata...)
	}
	return parsertest.EncodePB(append([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: uint64(kind)},
		{Num: 4, Wire: parser.PbWireVarint, Varint: 3},
		{Num: 5, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB(metadata)},
	}, body...))
}

// agTestUserStep is a USER_INPUT step whose user_input.items holds text.
func agTestUserStep(unix uint64, text string) []byte {
	item := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(text)}})
	input := parsertest.EncodePB([]testkit.ProtoField{{Num: 3, Wire: parser.PbWireBytes, Bytes: item}})
	return agTestStep(14, unix, nil, testkit.ProtoField{Num: 19, Wire: parser.PbWireBytes, Bytes: input})
}

// agTestPlannerStep is a PLANNER_RESPONSE step with a reply, thinking, and
// tool calls; empty strings are left out.
func agTestPlannerStep(unix uint64, response, thinking string, calls ...agTestToolCall) []byte {
	var planner []testkit.ProtoField
	if response != "" {
		planner = append(planner, testkit.ProtoField{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(response)})
	}
	if thinking != "" {
		planner = append(planner, testkit.ProtoField{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte(thinking)})
	}
	for _, call := range calls {
		planner = append(planner, testkit.ProtoField{Num: 7, Wire: parser.PbWireBytes, Bytes: call.encode()})
	}
	return agTestStep(15, unix, nil, testkit.ProtoField{Num: 20, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB(planner)})
}

// agTestToolStep is a GENERIC step that ran call and returned output.
func agTestToolStep(unix uint64, call agTestToolCall, output string) []byte {
	result := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(output)}})
	generic := parsertest.EncodePB([]testkit.ProtoField{{Num: 2, Wire: parser.PbWireBytes, Bytes: result}})
	return agTestStep(132, unix,
		[]testkit.ProtoField{{Num: 4, Wire: parser.PbWireBytes, Bytes: call.encode()}},
		testkit.ProtoField{Num: 140, Wire: parser.PbWireBytes, Bytes: generic})
}

// agTestErrorStep is an ERROR_MESSAGE step with a user-facing message.
func agTestErrorStep(unix uint64, text string) []byte {
	details := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(text)}})
	errMsg := parsertest.EncodePB([]testkit.ProtoField{{Num: 3, Wire: parser.PbWireBytes, Bytes: details}})
	return agTestStep(17, unix, nil, testkit.ProtoField{Num: 24, Wire: parser.PbWireBytes, Bytes: errMsg})
}

// agTestSystemStep is a SYSTEM_MESSAGE step.
func agTestSystemStep(unix uint64, text string) []byte {
	msg := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(text)}})
	return agTestStep(101, unix, nil, testkit.ProtoField{Num: 114, Wire: parser.PbWireBytes, Bytes: msg})
}

func TestAgProtoParseAndExtract(t *testing.T) {
	t.Parallel()
	inner := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1779326586},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 12345},
	})
	payload := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 7},
		{
			Num:   17,
			Wire:  parser.PbWireBytes,
			Bytes: []byte("Hi, what's up next?"),
		},
		{Num: 5, Wire: parser.PbWireBytes, Bytes: inner},
	})

	fields, err := parser.AgProtoParse(payload)
	require.NoError(t, err, "parse")
	require.Len(t, fields, 3)

	// Field 17 should be a UTF-8 string with no nested decoding.
	got, _ := parser.AgProtoFind(fields, 17)
	s, ok := parser.AgProtoString(got)
	require.True(t, ok, "field 17 string ok")
	assert.Equal(t, "Hi, what's up next?", s, "field 17")

	// Field 5 should have nested fields parsed as a Timestamp.
	tsf, _ := parser.AgProtoFind(fields, 5)
	require.NotNil(t, tsf.Nested, "field 5 not parsed as nested")
	sec, nanos, ok := agProtoTimestamp(tsf.Nested)
	require.True(t, ok, "timestamp ok")
	assert.Equal(t, int64(1779326586), sec, "timestamp sec")
	assert.Equal(t, int32(12345), nanos, "timestamp nanos")

	strs := agProtoCollectStrings(fields, 5)
	require.Len(t, strs, 1)
	assert.Equal(t, "Hi, what's up next?", strs[0])
}

// TestAgProtoTimestampNanosRange pins the nanos guard: the protobuf
// Timestamp spec bounds nanos to [0, 1e9), and an out-of-range varint
// cast to int32 could go negative and shift time.Unix results outside
// the plausibility window callers check on seconds alone.
func TestAgProtoTimestampNanosRange(t *testing.T) {
	tests := []struct {
		name   string
		nanos  uint64
		wantOK bool
	}{
		{"max valid nanos", 999_999_999, true},
		{"one past the cap", 1_000_000_000, false},
		{"int32-overflowing nanos", 4_000_000_000, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := parsertest.EncodePB([]testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1_779_326_586},
				{Num: 2, Wire: parser.PbWireVarint, Varint: tt.nanos},
			})
			fields, err := parser.AgProtoParse(payload)
			require.NoError(t, err, "parse")
			sec, nanos, ok := agProtoTimestamp(fields)
			assert.Equal(t, tt.wantOK, ok, "timestamp ok")
			if tt.wantOK {
				assert.Equal(t, int64(1_779_326_586), sec, "timestamp sec")
				assert.Equal(t, int32(tt.nanos), nanos, "timestamp nanos")
			}
		})
	}
}

// TestAgProtoLengthOverflow feeds a length-delimited field whose
// declared length is near uint64-max. The pre-fix code computed
// pos+ln in uint64 and wrapped, then sliced with int(ln) which
// panicked. The fix compares ln against (len(data)-pos) without
// addition.
func TestAgProtoLengthOverflow(t *testing.T) {
	t.Parallel()
	// Tag for field 1, wire 2 (length-delimited).
	tag := []byte{0x0A}
	// Encode the largest uvarint (10 bytes, value 2^64-1).
	huge := make([]byte, 10)
	for i := range 9 {
		huge[i] = 0xFF
	}
	huge[9] = 0x01
	payload := append(append([]byte{}, tag...), huge...)
	payload = append(payload, []byte("only-a-few-bytes")...)

	// Must return an error rather than panicking or returning a
	// bogus slice.
	defer func() {
		if r := recover(); r != nil {
			require.FailNowf(t, "test failed", "agProtoParse panicked: %v", r)
		}
	}()
	_, err := parser.AgProtoParse(payload)
	require.Error(t, err, "expected error for oversized length")
}

// TestAgProtoFieldBudget verifies the total-fields cap: a flat run
// of minimal two-byte varint fields amplifies into ~100-byte field
// structs, so without the budget an unbounded blob could allocate
// two orders of magnitude more memory than its size. Exhaustion
// truncates instead of failing, so a payload past the budget keeps
// its decoded prefix rather than losing all content.
func TestAgProtoFieldBudget(t *testing.T) {
	t.Parallel()
	// One field per two bytes: tag 0x08 (field 1, varint), value 0.
	dense := func(fields int) []byte {
		return bytes.Repeat([]byte{0x08, 0x00}, fields)
	}

	within, err := parser.AgProtoParse(dense(1000))
	require.NoError(t, err)
	assert.Len(t, within, 1000)

	truncated, err := parser.AgProtoParse(dense(parser.AgProtoMaxFields + 10))
	require.NoError(t, err)
	assert.Len(t, truncated, parser.AgProtoMaxFields,
		"expected truncation at the field budget")

	// Speculative nested re-parses consume the shared budget too: a
	// small envelope around a dense payload must not bypass it. The
	// exhausted child stays opaque (no Nested) and the field after
	// it is truncated away, but the parse itself still succeeds.
	fields, err := parser.AgProtoParse(parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: dense(parser.AgProtoMaxFields)},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 1},
	}))
	require.NoError(t, err)
	require.Len(t, fields, 1,
		"expected the post-exhaustion field to be truncated")
	assert.Nil(t, fields[0].Nested,
		"expected the budget-exhausted child to stay opaque")
}

// TestAgProtoLooksLikePrefix exercises the prefix-tolerant
// validator used by the decryption retry loop. It must accept a
// well-formed prefix followed by a truncated final field, but
// reject random bytes.
func TestAgProtoLooksLikePrefix(t *testing.T) {
	t.Parallel()
	complete := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 42},
		{Num: 2, Wire: parser.PbWireBytes, Bytes: []byte("hello there")},
	})
	require.True(t, agProtoLooksLikePrefix(complete), "complete message rejected")

	// Append a length-delimited field whose declared length runs
	// past the end of the buffer - AgProtoParse rejects this, but
	// the prefix-tolerant check should accept since at least one
	// full field decoded cleanly first.
	truncated := append(append([]byte{}, complete...),
		// tag for field 3, wire 2; length 100; only 3 actual bytes
		0x1A, 0x64, 0x41, 0x42, 0x43,
	)
	assert.True(t, agProtoLooksLikePrefix(truncated), "truncated tail rejected")
	_, err := parser.AgProtoParse(truncated)
	require.Error(t, err, "agProtoParse should still reject truncated tail")

	// Pure garbage with zero clean fields → reject.
	assert.False(t, agProtoLooksLikePrefix([]byte{0x00, 0x00, 0x00}), "zero-field-number garbage accepted")
	assert.False(t, agProtoLooksLikePrefix(nil), "empty input accepted")
}

// ---- CLI parser -----------------------------------------------

func TestAntigravityCLIDiscoverAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "implicit"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	// Encrypted .pb stub (content does not matter without a key)
	mustWrite(t, filepath.Join(root, "conversations", id+".pb"),
		[]byte("encrypted-placeholder"))

	// brain artifact + metadata
	mustWrite(t, filepath.Join(root, "brain", id, "task.md"),
		[]byte("# Task\n\n- step one"))
	mustWrite(t,
		filepath.Join(root, "brain", id, "task.md.metadata.json"),
		[]byte(`{
			"artifactType": "ARTIFACT_TYPE_TASK",
			"summary": "Top task summary",
			"updatedAt": "2026-05-20T22:47:27.078Z"
		}`))

	// history.jsonl: one row for our session, one for another
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"hello world","timestamp":1779000000000,`+
			`"workspace":"/tmp/proj","conversationId":"`+id+`"}
{"display":"other","timestamp":1779000001000,"workspace":"/tmp/x","conversationId":"other-id"}`))

	// Discovery should return the .pb with the right project.
	files := discoverAntigravityCLITestSessions(t, root)
	require.Len(t, files, 1, "discover")
	assert.Equal(t, "/tmp/proj", files[0].Project, "project")

	provider := newAntigravityCLITestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, parser.SourceCwdResolved, sources[0].CwdResolution.State)
	assert.Equal(t, "/tmp/proj", sources[0].CwdResolution.Path)
	assert.Equal(t, parser.CapabilitySupported, provider.Capabilities().Content.Cwd)

	// Find by id should locate the same .pb.
	assert.Equal(t, files[0].Path, findAntigravityCLITestSourceFile(t, root, id), "find")

	sess, msgs, err := parseAntigravityCLITestSession(t,
		files[0].Path, files[0].Project, "test-machine",
	)
	require.NoError(t, err, "parse")
	assert.Equal(t, "antigravity-cli:"+id, sess.ID)
	assert.Equal(t, "/tmp/proj", sess.Cwd)
	// One user message from history + one assistant from brain.
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Contains(t, msgs[0].Content, "hello world")
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Contains(t, msgs[1].Content, "step one")
	assert.Contains(t, msgs[1].Content, "Top task summary")
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "hello world", sess.FirstMessage)
	// StartedAt is the user message timestamp (epoch ms).
	assert.Equal(t, int64(1779000000000), sess.StartedAt.UnixMilli())
}

func TestAntigravityCLIDiscoverAndParseDB(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "33333333-4444-5555-6666-777777777777"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath)
	mustWrite(t, filepath.Join(root, "conversations", id+".pb"),
		[]byte("old-encrypted-placeholder"))
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"db prompt fallback","timestamp":1779000000000,`+
			`"workspace":"/tmp/db-proj","conversationId":"`+id+`"}`))

	files := discoverAntigravityCLITestSessions(t, root)
	require.Len(t, files, 1, "discover")
	assert.Equal(t, dbPath, files[0].Path, "prefer db over pb")
	assert.Equal(t, "/tmp/db-proj", files[0].Project, "project")
	assert.Equal(t, dbPath, findAntigravityCLITestSourceFile(t, root, id), "find")

	sess, msgs, err := parseAntigravityCLITestSession(t,
		files[0].Path, files[0].Project, "test-machine",
	)
	require.NoError(t, err, "parse")
	assert.Equal(t, "antigravity-cli:"+id, sess.ID)
	assert.Equal(t, parser.AgentAntigravityCLI, sess.Agent)
	assert.Equal(t, dbPath, sess.File.Path)
	assert.Equal(t, "db_proj", sess.Project)
	assert.Equal(t, "/tmp/db-proj", sess.Cwd)
	require.Len(t, msgs, 3)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Equal(t, parser.RoleUser, msgs[1].Role)
	assert.Equal(t, "db prompt fallback", msgs[1].Content)
	assert.Equal(t, parser.RoleAssistant, msgs[2].Role)
	assert.Contains(t, msgs[2].Content, "assistant reply content body")
	assert.Equal(t, 3, sess.MessageCount)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.Equal(t, "user prompt text goes here", sess.FirstMessage)
}

func TestAntigravityCLIDBPreservesTypedPromptMissingFromHistory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "33333333-4444-5555-6666-777777777777"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	item := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("typed prompt")}})
	input := parsertest.EncodePB([]testkit.ProtoField{{Num: 3, Wire: parser.PbWireBytes, Bytes: item}})
	payload := parsertest.EncodePB([]testkit.ProtoField{{Num: 19, Wire: parser.PbWireBytes, Bytes: input}})
	testkit.MustExec(t, db, `UPDATE steps SET step_payload = ? WHERE idx = 0`, payload)
	require.NoError(t, db.Close())
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"different history prompt","timestamp":1779000000000,`+
			`"conversationId":"`+id+`"}`))

	sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, "typed prompt", msgs[0].Content)
	assert.Equal(t, "different history prompt", msgs[1].Content)
	assert.Equal(t, "typed prompt", sess.FirstMessage)
}

func TestAntigravityCLIDBNoToolCallNudgeIsNotAUserTurn(t *testing.T) {
	const id = "33333333-4444-5555-6666-777777777777"
	const prompt = "You are a code reviewer. Review the diff."
	// The runner text as agy stores it, with surrounding whitespace and a
	// line break that normalization must ignore.
	const nudge = "  You did not call any tools.\nYou should continue calling tools until you've completed your task. If you have completed your task call the finish tool.\n"

	writeSession := func(t *testing.T, nudgeText string) (string, string) {
		t.Helper()
		root := t.TempDir()
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		createAntigravityStepTables(t, db)
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			0, 14, agTestUserStep(1779000000, prompt))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			1, 15, agTestPlannerStep(1779000100, "review verdict", ""))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			2, 14, agTestUserStep(1779000200, nudgeText))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			3, 15, agTestPlannerStep(1779000300, "done", ""))
		require.NoError(t, db.Close())
		return root, dbPath
	}

	t.Run("runner nudge is a system row", func(t *testing.T) {
		_, dbPath := writeSession(t, nudge)
		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, parser.RoleUser, msgs[2].Role)
		assert.Contains(t, msgs[2].Content, "You did not call any tools.")
		assert.True(t, msgs[2].IsSystem, "runner nudge is a system row")
		assert.Nil(t, msgs[2].DialogueText, "system rows leave dialogue unset")
		assert.Equal(t, 1, sess.UserMessageCount)
		assert.Equal(t, prompt, sess.FirstMessage)
	})

	t.Run("wrapped runner nudge is a system row", func(t *testing.T) {
		wrapped := "<USER_REQUEST>\n" + strings.TrimSpace(nudge) + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA>"
		_, dbPath := writeSession(t, wrapped)
		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, parser.RoleUser, msgs[2].Role)
		assert.Equal(t, strings.TrimSpace(nudge), msgs[2].Content)
		assert.True(t, msgs[2].IsSystem, "wrapped runner nudge is a system row")
		assert.Nil(t, msgs[2].DialogueText, "system rows leave dialogue unset")
		assert.Equal(t, 1, sess.UserMessageCount)
		assert.Equal(t, prompt, sess.FirstMessage)
	})

	t.Run("same text in history stays a user turn", func(t *testing.T) {
		root, dbPath := writeSession(t, nudge)
		promptJSON, err := json.Marshal(prompt)
		require.NoError(t, err)
		typedJSON, err := json.Marshal(strings.TrimSpace(nudge))
		require.NoError(t, err)
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(
			`{"display":`+string(promptJSON)+`,"timestamp":1779000000000,"conversationId":"`+id+`"}`+"\n"+
				`{"display":`+string(typedJSON)+`,"timestamp":1779000200000,"conversationId":"`+id+`"}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, parser.RoleUser, msgs[2].Role)
		assert.False(t, msgs[2].IsSystem, "a typed prompt keeps its user turn")
		assert.Equal(t, new(strings.TrimSpace(nudge)), msgs[2].DialogueText)
		assert.Equal(t, 2, sess.UserMessageCount)
	})

	t.Run("untagged history preserves typed reminder matching workspace and time", func(t *testing.T) {
		root, dbPath := writeSession(t, nudge)
		promptJSON, err := json.Marshal(prompt)
		require.NoError(t, err)
		typedJSON, err := json.Marshal(strings.TrimSpace(nudge))
		require.NoError(t, err)
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(
			`{"display":`+string(promptJSON)+`,"timestamp":1779000005000,"workspace":"/tmp/interactive-proj"}`+"\n"+
				`{"display":`+string(typedJSON)+`,"timestamp":1779000205000,"workspace":"/tmp/interactive-proj"}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, "/tmp/interactive-proj", sess.Cwd)
		assert.False(t, msgs[2].IsSystem, "untagged CLI 1.4.7 typed prompt keeps its user turn")
		assert.Equal(t, new(strings.TrimSpace(nudge)), msgs[2].DialogueText)
		assert.Equal(t, 2, sess.UserMessageCount)
	})

	t.Run("untagged history in different workspace still demotes runner nudge", func(t *testing.T) {
		root, dbPath := writeSession(t, nudge)
		promptJSON, err := json.Marshal(prompt)
		require.NoError(t, err)
		typedJSON, err := json.Marshal(strings.TrimSpace(nudge))
		require.NoError(t, err)
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(
			`{"display":`+string(promptJSON)+`,"timestamp":1779000005000,"workspace":"/tmp/session-proj"}`+"\n"+
				`{"display":`+string(typedJSON)+`,"timestamp":1779000205000,"workspace":"/tmp/other-proj"}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, "/tmp/session-proj", sess.Cwd)
		assert.True(t, msgs[2].IsSystem, "different workspace untagged history must not preserve runner nudge")
		assert.Nil(t, msgs[2].DialogueText)
		assert.Equal(t, 1, sess.UserMessageCount)
	})

	t.Run("untagged history outside timestamp window still demotes runner nudge", func(t *testing.T) {
		root, dbPath := writeSession(t, nudge)
		promptJSON, err := json.Marshal(prompt)
		require.NoError(t, err)
		typedJSON, err := json.Marshal(strings.TrimSpace(nudge))
		require.NoError(t, err)
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(
			`{"display":`+string(promptJSON)+`,"timestamp":1779000005000,"workspace":"/tmp/session-proj"}`+"\n"+
				`{"display":`+string(typedJSON)+`,"timestamp":1779000320000,"workspace":"/tmp/session-proj"}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.True(t, msgs[2].IsSystem, "stale untagged history outside 60s window must not preserve runner nudge")
		assert.Nil(t, msgs[2].DialogueText)
		assert.Equal(t, 1, sess.UserMessageCount)
	})

	t.Run("one untagged history row preserves only the closest matching turn", func(t *testing.T) {
		root := t.TempDir()
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		createAntigravityStepTables(t, db)
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			0, 14, agTestUserStep(1779000000, prompt))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			1, 15, agTestPlannerStep(1779000100, "first answer", ""))
		// Typed prompt at 1779000200 (5s from history), followed by an
		// injected runner nudge at 1779000220 (15s from the same history row).
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			2, 14, agTestUserStep(1779000200, nudge))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			3, 15, agTestPlannerStep(1779000210, "second answer", ""))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			4, 14, agTestUserStep(1779000220, nudge))
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			5, 15, agTestPlannerStep(1779000230, "done", ""))
		require.NoError(t, db.Close())

		promptJSON, err := json.Marshal(prompt)
		require.NoError(t, err)
		typedJSON, err := json.Marshal(strings.TrimSpace(nudge))
		require.NoError(t, err)
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(
			`{"display":`+string(promptJSON)+`,"timestamp":1779000005000,"workspace":"/tmp/session-proj"}`+"\n"+
				`{"display":`+string(typedJSON)+`,"timestamp":1779000205000,"workspace":"/tmp/session-proj"}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
		require.NoError(t, err)
		require.Len(t, msgs, 6)
		assert.False(t, msgs[2].IsSystem, "typed reminder matched to untagged history stays a user turn")
		assert.Equal(t, new(strings.TrimSpace(nudge)), msgs[2].DialogueText)
		assert.True(t, msgs[4].IsSystem, "subsequent injected nudge without its own history row is demoted")
		assert.Nil(t, msgs[4].DialogueText)
		assert.Equal(t, 2, sess.UserMessageCount)
	})
}

func TestAntigravityCLIHistoryKeepsTurnOrder(t *testing.T) {
	type historyRow struct {
		prompt    string
		timestamp int64
	}
	for _, tc := range []struct {
		name       string
		prompts    []string
		replyTimes []uint64
		history    []historyRow
		want       []string
		userTimes  []int64
	}{
		{
			name:       "partial history copies the last prompt timestamp",
			prompts:    []string{"first prompt", "second prompt"},
			replyTimes: []uint64{1779000100},
			history:    []historyRow{{"second prompt", 1779000200000}},
			want:       []string{"first prompt", "assistant reply content body", "second prompt"},
			userTimes:  []int64{0, 1779000200000},
		},
		{
			name:       "partial history leaves first prompt untimed",
			prompts:    []string{"first prompt", "second prompt"},
			replyTimes: []uint64{0},
			history:    []historyRow{{"first prompt", 1779000000000}},
			want:       []string{"first prompt", "assistant reply content body", "second prompt"},
			userTimes:  []int64{0, 0},
		},
		{
			name:       "complete matching history supplies prompt timestamps",
			prompts:    []string{"first prompt", "second prompt", "third prompt"},
			replyTimes: []uint64{1779000050, 1779000150},
			history:    []historyRow{{"first prompt", 1779000000000}, {"second prompt", 1779000100000}, {"third prompt", 1779000200000}},
			want:       []string{"first prompt", "assistant reply content body", "second prompt", "assistant reply content body", "third prompt"},
			userTimes:  []int64{1779000000000, 1779000100000, 1779000200000},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id := "33333333-4444-5555-6666-777777777777"
			mustMkdir(t, filepath.Join(root, "conversations"))
			dbPath := filepath.Join(root, "conversations", id+".db")
			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			createAntigravityStepTables(t, db)
			for i, prompt := range tc.prompts {
				testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
					i*2, 14, agTestUserStep(0, prompt))
				if i < len(tc.replyTimes) {
					testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
						i*2+1, 15, agTestPlannerStep(tc.replyTimes[i], "assistant reply content body", ""))
				}
			}
			require.NoError(t, db.Close())
			var history []byte
			for _, row := range tc.history {
				line, err := json.Marshal(map[string]any{"display": row.prompt, "timestamp": row.timestamp, "conversationId": id})
				require.NoError(t, err)
				history = append(history, line...)
				history = append(history, '\n')
			}
			mustWrite(t, filepath.Join(root, "history.jsonl"), history)
			sess, msgs, err := parseAntigravityCLITestSession(t, dbPath, "", "test-machine")
			require.NoError(t, err)
			require.Len(t, msgs, len(tc.want))
			for i, content := range tc.want {
				assert.Equal(t, content, msgs[i].Content)
			}
			for i, timestamp := range tc.userTimes {
				if timestamp == 0 {
					assert.True(t, msgs[i*2].Timestamp.IsZero())
				} else {
					assert.Equal(t, timestamp, msgs[i*2].Timestamp.UnixMilli())
				}
			}
			assert.Equal(t, "first prompt", sess.FirstMessage)
		})
	}
}

func TestAntigravityCLIProjectFallbackPromptAndProximity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "f0f0f0f0-f1f1-f2f2-f3f3-f4f4f4f4f4f4"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // user prompt: "user prompt text goes here", ts: 1779000000

	// Create history.jsonl with a row omitting conversationId, matching text, and close timestamp (1779000000000 ms)
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"  user prompt text goes here  ","timestamp":1779000010000,"workspace":"/tmp/fallback-proj"}`))

	provider := newAntigravityCLITestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, parser.SourceCwdUnspecified, sources[0].CwdResolution.State)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:  sources[0],
		Machine: "m",
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := &outcome.Results[0].Result.Session
	msgs := outcome.Results[0].Result.Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "fallback_proj", sess.Project, "should normalize the inferred project label")
	assert.Equal(t, "/tmp/fallback-proj", sess.Cwd, "should successfully fallback infer cwd")
}

// TestAntigravityCLIParse_GroupsGitWorktreesUnderOneProject reproduces
// GitHub issue #1484: two Antigravity CLI sessions recorded from different
// git worktrees of the same repo must resolve to the same project, matching
// how the Codex provider already normalizes cwd through
// ExtractProjectFromCwdWithBranchContext (see
// TestParseCodexSession_WorktreeBranchFallback).
func TestAntigravityCLIParse_GroupsGitWorktreesUnderOneProject(t *testing.T) {
	t.Parallel()
	testkit.SkipIfNoGit(t)

	root := t.TempDir()
	mainRepo := filepath.Join(root, "agentsview")
	testkit.MustMkdirAll(t, mainRepo)
	testkit.GitRun(t, mainRepo, "init", "-q", "-b", "main")
	testkit.GitRun(t, mainRepo,
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test User",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-q", "-m", "seed",
	)
	worktree := filepath.Join(root, "agentsview-feature")
	testkit.GitRun(t, mainRepo, "worktree", "add", "-q", "-b", "feature", worktree)

	cliRoot := t.TempDir()
	mustMkdir(t, filepath.Join(cliRoot, "conversations"))
	mainID := "11111111-2222-3333-4444-555555555555"
	worktreeID := "66666666-7777-8888-9999-000000000000"
	mustMkdir(t, filepath.Join(cliRoot, "brain", mainID))
	mustMkdir(t, filepath.Join(cliRoot, "brain", worktreeID))
	createAntigravityTestDB(t, filepath.Join(cliRoot, "conversations", mainID+".db"))
	createAntigravityTestDB(t, filepath.Join(cliRoot, "conversations", worktreeID+".db"))
	mustWrite(t, filepath.Join(cliRoot, "history.jsonl"), []byte(
		antigravityCLIHistoryLine(t, mainID, mainRepo)+
			antigravityCLIHistoryLine(t, worktreeID, worktree),
	))

	files := discoverAntigravityCLITestSessions(t, cliRoot)
	require.Len(t, files, 2, "discover")

	projects := make(map[string]string, 2)
	for _, f := range files {
		sess, _, err := parseAntigravityCLITestSession(t, f.Path, f.Project, "test-machine")
		require.NoError(t, err, "parse %s", f.Path)
		projects[f.Path] = sess.Project
	}

	mainSess := projects[filepath.Join(cliRoot, "conversations", mainID+".db")]
	worktreeSess := projects[filepath.Join(cliRoot, "conversations", worktreeID+".db")]
	assert.Equal(t, "agentsview", mainSess, "main checkout project")
	assert.Equal(t, "agentsview", worktreeSess, "worktree project")
	assert.Equal(t, mainSess, worktreeSess,
		"sessions from different worktrees of the same repo must group under one project")
}

// TestAntigravityCLIParse_RemoteParseSkipsLocalGitDiscovery guards the remote
// (path-rewritten) parse path: history.jsonl's workspace names a path on the
// remote machine, so project attribution must not run git-root discovery on
// the importing host, where a same-named local checkout would misattribute
// the session to the local repository. Lexical normalization still applies.
func TestAntigravityCLIParse_RemoteParseSkipsLocalGitDiscovery(t *testing.T) {
	t.Parallel()
	testkit.SkipIfNoGit(t)

	root := t.TempDir()
	mainRepo := filepath.Join(root, "agentsview")
	testkit.MustMkdirAll(t, mainRepo)
	testkit.GitRun(t, mainRepo, "init", "-q", "-b", "main")
	testkit.GitRun(t, mainRepo,
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test User",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-q", "-m", "seed",
	)
	worktree := filepath.Join(root, "agentsview-feature")
	testkit.GitRun(t, mainRepo, "worktree", "add", "-q", "-b", "feature", worktree)

	cliRoot := t.TempDir()
	mustMkdir(t, filepath.Join(cliRoot, "conversations"))
	id := "11111111-2222-3333-4444-555555555555"
	createAntigravityTestDB(t, filepath.Join(cliRoot, "conversations", id+".db"))
	mustWrite(t, filepath.Join(cliRoot, "history.jsonl"), []byte(
		antigravityCLIHistoryLine(t, id, worktree),
	))

	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{
		Roots:        []string{cliRoot},
		PathRewriter: func(path string) string { return "remote-host:" + path },
	})
	require.True(t, ok)
	cp, ok := provider.(*antigravityCLIProvider)
	require.True(t, ok)

	sess, _, _, _, err := cp.parseSessionWithStatus(
		t.Context(),
		filepath.Join(cliRoot, "conversations", id+".db"),
		worktree, "", "remote-host",
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "agentsview_feature", sess.Project,
		"remote parse must not resolve the workspace against the local checkout")
}

func TestAntigravityCLIProjectFallbackStrictWindow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "e0e0e0e0-e1e1-e2e2-e3e3-e4e4e4e4e4e4"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // user prompt: "user prompt text goes here", ts: 1779000000

	// Create history.jsonl with timestamp outside the 1-minute window (e.g., 65 seconds later)
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"user prompt text goes here","timestamp":1779000065000,"workspace":"/tmp/too-late-proj"}`))

	sess, _, err := parseAntigravityCLITestSession(t, dbPath, "", "m")
	require.NoError(t, err)
	assert.Empty(t, sess.Project, "should reject match outside 1-minute window")
	assert.Empty(t, sess.Cwd, "should reject cwd outside 1-minute window")
}

func TestAntigravityCLIProjectFallbackAmbiguous(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "d0d0d0d0-d1d1-d2d2-d3d3-d4d4d4d4d4d4"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // user prompt: "user prompt text goes here", ts: 1779000000

	// Create history.jsonl with two rows having matching prompts, same timestamp difference, but different workspaces
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"user prompt text goes here","timestamp":1779000005000,"workspace":"/tmp/proj-a"}
{"display":"user prompt text goes here","timestamp":1779000005000,"workspace":"/tmp/proj-b"}`))

	sess, _, err := parseAntigravityCLITestSession(t, dbPath, "", "m")
	require.NoError(t, err)
	assert.Empty(t, sess.Project, "should reject ambiguous match with different workspaces at same time closeness")
	assert.Empty(t, sess.Cwd, "should reject ambiguous cwd match")
}

func TestAntigravityCLIProjectFallbackShortPrompt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "c0c0c0c0-c1c1-c2c2-c3c3-c4c4c4c4c4c4"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityOvershortPromptDB(t, dbPath) // user prompt: "hi", ts: 1779000000

	// Create history.jsonl with matching short prompt "hi"
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"hi","timestamp":1779000005000,"workspace":"/tmp/short-proj"}`))

	sess, _, err := parseAntigravityCLITestSession(t, dbPath, "", "m")
	require.NoError(t, err)
	assert.Empty(t, sess.Project, "should reject matching short prompts")
	assert.Empty(t, sess.Cwd, "should reject cwd from matching short prompts")
}

func TestAntigravityCLIRejectsRelativeWorkspaceAsCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "b0b0b0b0-b1b1-b2b2-b3b3-b4b4b4b4b4b4"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustWrite(t, filepath.Join(root, "conversations", id+".pb"),
		[]byte("encrypted-placeholder"))
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"relative workspace","timestamp":1779000000000,`+
			`"workspace":"relative/project","conversationId":"`+id+`"}`))

	provider := newAntigravityCLITestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, parser.SourceCwdAmbiguous, sources[0].CwdResolution.State)
	assert.Empty(t, sources[0].CwdResolution.Path)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Empty(t, outcome.Results[0].Result.Session.Cwd)
}

func createAntigravityOvershortPromptDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open")
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, agTestUserStep(1779000000, "hi"))
}

// TestAntigravityCLIDBFileInfoIncludesWALButNotSHM pins the SQLite
// sidecar set: the -wal carries committed writes and counts, while the
// -shm index is rewritten by readers (including the parse itself) and must
// not move the effective size or mtime.
func TestAntigravityCLIDBFileInfoIncludesWALButNotSHM(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "44444444-5555-6666-7777-888888888888"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")
	mustWrite(t, dbPath, []byte("db"))
	mustWrite(t, dbPath+"-wal", []byte(testkit.WALWithFrames))
	mustWrite(t, dbPath+"-shm", []byte("shm"))

	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	latest := time.Unix(1779000600, 0)
	require.NoError(t, os.Chtimes(dbPath, early, early))
	require.NoError(t, os.Chtimes(dbPath+"-wal", late, late))
	require.NoError(t, os.Chtimes(dbPath+"-shm", latest, latest))

	info, err := AntigravityCLIFileInfo(dbPath)
	require.NoError(t, err)
	assert.Equal(t, int64(len("db")+len(testkit.WALWithFrames)), info.Size())
	assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
}

// TestAntigravityCLIDBFileInfoIgnoresFramelessWAL pins that the empty WAL a
// read connection leaves behind moves neither the effective size nor mtime.
func TestAntigravityCLIDBFileInfoIgnoresFramelessWAL(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999999"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")
	mustWrite(t, dbPath, []byte("db"))
	early := time.Unix(1779000000, 0)
	require.NoError(t, os.Chtimes(dbPath, early, early))
	before, err := AntigravityCLIFileInfo(dbPath)
	require.NoError(t, err)

	mustWrite(t, dbPath+"-wal", make([]byte, 32))
	late := time.Unix(1779000300, 0)
	require.NoError(t, os.Chtimes(dbPath+"-wal", late, late))
	after, err := AntigravityCLIFileInfo(dbPath)
	require.NoError(t, err)
	assert.Equal(t, before.Size(), after.Size())
	assert.Equal(t, before.ModTime(), after.ModTime())
	hashBefore, err := antigravityCompositeHash(dbPath)
	require.NoError(t, err)
	hashAfter, err := antigravityCompositeHash(dbPath, dbPath+"-wal")
	require.NoError(t, err)
	assert.Equal(t, hashBefore, hashAfter)
}

func TestAntigravityCLIFileInfoIncludesHistoryForLegacySync(t *testing.T) {
	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	history := []byte(`{"display":"history prompt","timestamp":1779000000000,` +
		`"workspace":"/tmp/proj","conversationId":"id"}` + "\n")

	t.Run("db session", func(t *testing.T) {
		root := t.TempDir()
		id := "14141414-2525-3636-4747-585858585858"
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		historyPath := filepath.Join(root, "history.jsonl")
		mustWrite(t, dbPath, []byte("db"))
		mustWrite(t, historyPath, history)
		require.NoError(t, os.Chtimes(dbPath, early, early))
		require.NoError(t, os.Chtimes(historyPath, late, late))

		info, err := AntigravityCLIFileInfo(dbPath)
		require.NoError(t, err)
		assert.Equal(t, int64(len("db")+len(history)), info.Size())
		assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
	})

	t.Run("pb session", func(t *testing.T) {
		root := t.TempDir()
		id := "15151515-2626-3737-4848-595959595959"
		mustMkdir(t, filepath.Join(root, "implicit"))
		pbPath := filepath.Join(root, "implicit", id+".pb")
		historyPath := filepath.Join(root, "history.jsonl")
		mustWrite(t, pbPath, []byte("pb"))
		mustWrite(t, historyPath, history)
		require.NoError(t, os.Chtimes(pbPath, early, early))
		require.NoError(t, os.Chtimes(historyPath, late, late))

		info, err := AntigravityCLIFileInfo(pbPath)
		require.NoError(t, err)
		assert.Equal(t, int64(len("pb")+len(history)), info.Size())
		assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
	})
}

func TestAntigravityCLIFileInfoIncludesWorkspaceCacheMtime(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "14141414-2525-3636-4747-585858585858"
	sourcePath := filepath.Join(root, "conversations", id+".pb")
	cachePath := filepath.Join(root, "cache", "last_conversations.json")
	mustMkdir(t, filepath.Dir(sourcePath))
	mustMkdir(t, filepath.Dir(cachePath))
	mustWrite(t, sourcePath, []byte("pb"))
	mustWrite(t, cachePath, []byte(`{"/tmp/proj":"`+id+`"}`))

	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	require.NoError(t, os.Chtimes(sourcePath, early, early))
	require.NoError(t, os.Chtimes(cachePath, late, late))

	info, err := AntigravityCLIFileInfo(sourcePath)
	require.NoError(t, err)
	assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
}

// TestAntigravityCLIFileInfoIncludesBrainArtifacts pins brain
// artifacts into the CLI composite fingerprint: the parser renders
// brain/<id>/*.md (+ .metadata.json) as messages, so a brain-only
// add/edit/delete must change the effective file info or skip checks
// keep stale brain messages.
func TestAntigravityCLIFileInfoIncludesBrainArtifacts(t *testing.T) {
	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)

	t.Run("db session", func(t *testing.T) {
		root := t.TempDir()
		id := "14141414-2525-3636-4747-585858585858"
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		mustWrite(t, dbPath, []byte("db"))

		brainDir := filepath.Join(root, "brain", id)
		mustMkdir(t, brainDir)
		mdPath := filepath.Join(brainDir, "task.md")
		mustWrite(t, mdPath, []byte("brain doc"))
		require.NoError(t, os.Chtimes(dbPath, early, early))
		require.NoError(t, os.Chtimes(mdPath, late, late))

		info, err := AntigravityCLIFileInfo(dbPath)
		require.NoError(t, err)
		assert.Equal(t, int64(len("db")+len("brain doc")), info.Size())
		assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
	})

	t.Run("pb session", func(t *testing.T) {
		root := t.TempDir()
		id := "15151515-2626-3737-4848-595959595959"
		mustMkdir(t, filepath.Join(root, "implicit"))
		pbPath := filepath.Join(root, "implicit", id+".pb")
		mustWrite(t, pbPath, []byte("pb"))

		brainDir := filepath.Join(root, "brain", id)
		mustMkdir(t, brainDir)
		mdPath := filepath.Join(brainDir, "task.md")
		mustWrite(t, mdPath, []byte("brain doc"))
		require.NoError(t, os.Chtimes(pbPath, early, early))
		require.NoError(t, os.Chtimes(mdPath, late, late))

		info, err := AntigravityCLIFileInfo(pbPath)
		require.NoError(t, err)
		assert.Equal(t, int64(len("pb")+len("brain doc")), info.Size())
		assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano())
	})
}

func TestAntigravityCLIDBInsertsShortHistoryPrompt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999999"

	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityShortPromptDB(t, dbPath)
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"fix lint","timestamp":1779000000000,`+
			`"workspace":"/tmp/db-proj","conversationId":"`+id+`"}`))

	sess, msgs, err := parseAntigravityCLITestSession(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "fix lint", msgs[0].Content)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Contains(t, msgs[1].Content, "assistant reply content body")
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "fix lint", sess.FirstMessage)
}

func TestAntigravityCLIDiscoverIgnoresJunk(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "conversations"))
	// Non-.pb files in the conversations dir are ignored.
	mustWrite(t,
		filepath.Join(root, "conversations", "README.txt"),
		[]byte("x"))
	// .pb files whose stem isn't a valid session id (contains
	// characters outside [A-Za-z0-9_-]) are skipped.
	mustWrite(t,
		filepath.Join(root, "conversations", "bad.name.pb"),
		[]byte("x"))
	assert.Empty(t, discoverAntigravityCLITestSessions(t, root))
}

// ---- IDE parser -----------------------------------------------

func TestAntigravityIDEDiscoverAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "annotations"))
	mustMkdir(t, filepath.Join(root, "brain", id))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath)

	mustWrite(t,
		filepath.Join(root, "annotations", id+".pbtxt"),
		[]byte("last_user_view_time:{seconds:1779326586 nanos:0}\n"))
	mustWrite(t,
		filepath.Join(root, "brain", id, "plan.md"),
		[]byte("# Plan"))
	mustWrite(t,
		filepath.Join(root, "brain", id, "plan.md.metadata.json"),
		[]byte(`{"summary":"Plan summary","updatedAt":"2026-05-20T22:47:27Z"}`))

	files := discoverAntigravityTestSessions(t, root)
	require.Len(t, files, 1)
	assert.Equal(t, dbPath, files[0].Path)
	assert.Equal(t, dbPath, findAntigravityTestSourceFile(t, root, id))

	sess, msgs, _, err := parseAntigravityTestSession(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err, "parse")
	assert.Equal(t, "antigravity:"+id, sess.ID)
	// 2 step rows + 1 brain artifact = 3 messages
	require.Len(t, msgs, 3)
	// step_type=14 should be flagged as user
	var sawUser, sawAssistant bool
	for _, m := range msgs {
		if m.Role == parser.RoleUser {
			sawUser = true
			assert.Contains(t, m.Content, "user prompt text")
		}
		if m.Role == parser.RoleAssistant &&
			strings.Contains(m.Content, "Plan summary") {
			sawAssistant = true
		}
	}
	assert.True(t, sawUser, "missing user role")
	assert.True(t, sawAssistant, "missing assistant role")
	// Annotation overrides endedAt to 2026-05-20T... =
	// 1779326586
	assert.Equal(t, int64(1779326586), sess.EndedAt.Unix())
}

func TestMergeAntigravityDBHistoryMessagesAppendsMissingPrompts(t *testing.T) {
	t.Parallel()
	msgs := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "first decoded prompt"},
		{Role: parser.RoleAssistant, Content: "assistant"},
		{Role: parser.RoleUser, Content: "second decoded prompt"},
	}
	history := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "only tagged history prompt"},
	}

	got := mergeAntigravityDBHistoryMessages(msgs, history)

	require.Len(t, got, 4)
	assert.Equal(t, "first decoded prompt", got[0].Content)
	assert.Equal(t, "second decoded prompt", got[2].Content)
	assert.Equal(t, "only tagged history prompt", got[3].Content)
}

func TestMergeAntigravityDBHistoryMessagesIgnoresBlankHistoryRows(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1779000000, 0)
	msgs := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "decoded prompt"},
		{Role: parser.RoleAssistant, Content: "assistant"},
	}
	history := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: ""},
		{Role: parser.RoleUser, Content: "history prompt", Timestamp: ts},
		{Role: parser.RoleUser, Content: "   "},
	}

	got := mergeAntigravityDBHistoryMessages(msgs, history)

	assert.Equal(t, "history prompt", got[0].Content)
	assert.Equal(t, len("history prompt"), got[0].ContentLength)
	assert.Equal(t, ts, got[0].Timestamp)
}

// ---- crypto: cipher round-trips -------------------------------

// TestDecryptAesGCMRoundTrip encrypts a payload with stdlib AES-GCM
// in the same layout decryptAesGCM expects (12-byte nonce prefix +
// ciphertext-with-tag) and confirms recovery. GCM is Antigravity's
// primary cipher per the handoff.
func TestDecryptAesGCMRoundTrip(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte("hello antigravity gcm world")

	block, err := aes.NewCipher(key)
	require.NoError(t, err, "new cipher")
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err, "new gcm")
	nonce := bytes.Repeat([]byte{0x01}, 12)
	ct := gcm.Seal(nil, nonce, plaintext, nil)
	data := append(append([]byte{}, nonce...), ct...)

	got := decryptAesGCM(data, key, 0)
	assert.True(t, bytes.Equal(got, plaintext), "decrypt: got %q want %q", got, plaintext)

	// Wrong key → nil (auth tag fails).
	bad := bytes.Repeat([]byte{0x43}, 32)
	assert.Nil(t, decryptAesGCM(data, bad, 0), "wrong key should fail")

	// Too-short input → nil, not panic.
	assert.Nil(t, decryptAesGCM([]byte{0x00}, key, 0), "short input should return nil")
}

// TestDecryptAesGCMSkip confirms the leading-bytes skip works as
// documented (the brute-forcer tries 0/1/2/4/8 byte prefixes).
func TestDecryptAesGCMSkip(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte("with leading junk bytes")

	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := bytes.Repeat([]byte{0x02}, 12)
	ct := gcm.Seal(nil, nonce, plaintext, nil)

	prefix := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	data := append(append([]byte{}, prefix...), nonce...)
	data = append(data, ct...)

	got := decryptAesGCM(data, key, len(prefix))
	assert.True(t, bytes.Equal(got, plaintext), "decrypt with skip: got %q want %q", got, plaintext)
}

func TestStripPKCS7(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{
			name: "valid one-byte pad",
			in:   []byte{0x41, 0x42, 0x43, 0x01},
			want: []byte{0x41, 0x42, 0x43},
		},
		{
			name: "valid four-byte pad",
			in: []byte{
				0x41, 0x42, 0x43, 0x44,
				0x04, 0x04, 0x04, 0x04,
			},
			want: []byte{0x41, 0x42, 0x43, 0x44},
		},
		{
			name: "empty input passes through",
			in:   []byte{},
			want: []byte{},
		},
		{
			name: "pad byte zero is invalid → unchanged",
			in:   []byte{0x41, 0x00},
			want: []byte{0x41, 0x00},
		},
		{
			name: "pad larger than block size → unchanged",
			in:   []byte{0x41, 0x42, 0xFF},
			want: []byte{0x41, 0x42, 0xFF},
		},
		{
			name: "inconsistent pad bytes → unchanged",
			in:   []byte{0x41, 0x02, 0x03},
			want: []byte{0x41, 0x02, 0x03},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stripPKCS7(tc.in))
		})
	}
}

// ---- CLI parser: discovery edges ------------------------------

// TestAntigravityCLIDiscoverImplicit confirms .pb files under
// implicit/ are discovered alongside conversations/.
func TestAntigravityCLIDiscoverImplicit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	convID := "aaaaaaaa-1111-2222-3333-444444444444"
	implID := "bbbbbbbb-5555-6666-7777-888888888888"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "implicit"))
	mustWrite(t,
		filepath.Join(root, "conversations", convID+".pb"),
		[]byte("x"))
	mustWrite(t,
		filepath.Join(root, "implicit", implID+".pb"),
		[]byte("x"))

	files := discoverAntigravityCLITestSessions(t, root)
	require.Len(t, files, 2, "got files, want 2 (one per subdir)")
	var sawConv, sawImpl bool
	for _, f := range files {
		switch filepath.Base(filepath.Dir(f.Path)) {
		case "conversations":
			sawConv = true
		case "implicit":
			sawImpl = true
		}
	}
	assert.True(t, sawConv, "missing conv subdir")
	assert.True(t, sawImpl, "missing impl subdir")

	// The provider source lookup routes implicit-tagged ids to the
	// implicit/ subdir; bare ids resolve under conversations/.
	wantImpl := filepath.Join("implicit", implID+".pb")
	gotImpl := findAntigravityCLITestSourceFile(t, root, "implicit-"+implID)
	require.NotEmpty(t, gotImpl)
	assert.True(t, strings.HasSuffix(gotImpl, wantImpl), "find implicit: %q", gotImpl)
	wantConv := filepath.Join("conversations", convID+".pb")
	gotConv := findAntigravityCLITestSourceFile(t, root, convID)
	require.NotEmpty(t, gotConv)
	assert.True(t, strings.HasSuffix(gotConv, wantConv), "find conv: %q", gotConv)
	// A bare implicit-only UUID must NOT resolve under conversations/.
	assert.Empty(t, findAntigravityCLITestSourceFile(t, root, implID),
		"bare implicit id should not resolve")
}

// TestAntigravityCLIImplicitSessionIDDistinct ensures a UUID that
// appears under both conversations/ and implicit/ produces two
// distinct storage IDs, so one record doesn't overwrite the other.
func TestAntigravityCLIImplicitSessionIDDistinct(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "cccccccc-9999-aaaa-bbbb-dddddddddddd"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "implicit"))
	convPath := filepath.Join(root, "conversations", id+".pb")
	implPath := filepath.Join(root, "implicit", id+".pb")
	mustWrite(t, convPath, []byte("x"))
	mustWrite(t, implPath, []byte("x"))
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"conversationId":"`+id+`","workspace":"/tmp/distinct-proj","display":"hello","timestamp":1760000000000}`+"\n"))

	convSess, _, err := parseAntigravityCLITestSession(t, convPath, "", "m")
	require.NoError(t, err, "parse conv")
	require.NotNil(t, convSess, "conv session")
	implSess, _, err := parseAntigravityCLITestSession(t, implPath, "", "m")
	require.NoError(t, err, "parse impl")
	require.NotNil(t, implSess, "impl session")
	assert.NotEqual(t, implSess.ID, convSess.ID, "session ids collide")
	assert.Equal(t, "antigravity-cli:"+id, convSess.ID, "conv id")
	assert.Equal(t, "antigravity-cli:implicit-"+id, implSess.ID, "impl id")

	// Round-trip: each storage id resolves back to its own file.
	assert.Equal(t, convPath, findAntigravityCLITestSourceFile(t, root, id), "round-trip conv")
	assert.Equal(t, implPath, findAntigravityCLITestSourceFile(t, root, "implicit-"+id), "round-trip impl")
}

// TestAntigravityCLIImplicitEmptyPlaceholderSkipped verifies that an encrypted
// implicit/*.pb file with no recoverable messages or usage events is skipped as
// SkipNoSession instead of persisting an empty placeholder row, while implicit
// files backed by history prompts or sidecar usage events still parse normally.
func TestAntigravityCLIImplicitEmptyPlaceholderSkipped(t *testing.T) {
	t.Run("empty implicit pb returns SkipNoSession", func(t *testing.T) {
		root := t.TempDir()
		id := "11111111-2222-3333-4444-555555555555"
		mustMkdir(t, filepath.Join(root, "implicit"))
		implPath := filepath.Join(root, "implicit", id+".pb")
		mustWrite(t, implPath, []byte("encrypted-placeholder"))

		sess, msgs, err := parseAntigravityCLITestSession(t, implPath, "", "m")
		require.NoError(t, err)
		assert.Nil(t, sess)
		assert.Nil(t, msgs)

		provider := newAntigravityCLITestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source:  sources[0],
			Machine: "m",
		})
		require.NoError(t, err)
		assert.Empty(t, outcome.Results)
		assert.Empty(t, outcome.ExcludedSessionIDs)
		assert.Equal(t, []string{"antigravity-cli:implicit-" + id}, outcome.EmptyPlaceholderSessionIDs)
		assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
		assert.True(t, outcome.ResultSetComplete)
		assert.False(t, outcome.ForceReplace)
	})

	t.Run("implicit pb with history prompt still parses", func(t *testing.T) {
		root := t.TempDir()
		id := "22222222-3333-4444-5555-666666666666"
		mustMkdir(t, filepath.Join(root, "implicit"))
		implPath := filepath.Join(root, "implicit", id+".pb")
		mustWrite(t, implPath, []byte("encrypted-placeholder"))
		mustWrite(t, filepath.Join(root, "history.jsonl"),
			[]byte(`{"conversationId":"`+id+`","workspace":"/tmp/proj-a","display":"implicit prompt","timestamp":1760000000000}`+"\n"))

		sess, msgs, err := parseAntigravityCLITestSession(t, implPath, "", "m")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, "antigravity-cli:implicit-"+id, sess.ID)
		assert.Len(t, msgs, 1)
	})

	t.Run("implicit pb with metadata-only sidecar usage still parses", func(t *testing.T) {
		root := t.TempDir()
		id := "33333333-4444-5555-6666-777777777777"
		mustMkdir(t, filepath.Join(root, "implicit"))
		implPath := filepath.Join(root, "implicit", id+".pb")
		mustWrite(t, implPath, []byte("encrypted-placeholder"))
		sidecarPath := filepath.Join(root, "implicit", id+".trajectory.json")
		mustWrite(t, sidecarPath, []byte(`{
			"trajectoryId": "traj",
			"cascadeId": "`+id+`",
			"steps": [],
			"generatorMetadata": [{
				"stepIndices": [0],
				"chatModel": {
					"model": "MODEL_PLACEHOLDER_M20",
					"usage": {
						"inputTokens": "500",
						"outputTokens": "40"
					}
				}
			}]
		}`))

		provider := newAntigravityCLITestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source:  sources[0],
			Machine: "m",
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		got := outcome.Results[0].Result
		assert.Equal(t, "antigravity-cli:implicit-"+id, got.Session.ID)
		assert.Empty(t, got.Messages)
		require.Len(t, got.UsageEvents, 1)
		assert.Equal(t, 500, got.UsageEvents[0].InputTokens)
		assert.Equal(t, 40, got.UsageEvents[0].OutputTokens)
	})
}

func TestBuildAntigravityProjectMapRobust(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "history.jsonl")

	// Missing file → empty map, no error.
	assert.Empty(t, buildAntigravityProjectMap(path), "missing file")

	// Mix of valid rows, blank lines, garbage, and rows missing
	// one of the two required fields. Only the valid rows survive.
	mustWrite(t, path, []byte(
		`{"conversationId":"id-1","workspace":"/tmp/a"}`+"\n"+
			""+"\n"+
			`not json at all`+"\n"+
			`{"conversationId":"id-2"}`+"\n"+
			`{"workspace":"/tmp/orphan"}`+"\n"+
			`{"conversationId":"id-3","workspace":"/tmp/c"}`+"\n",
	))
	m := buildAntigravityProjectMap(path)
	require.Len(t, m, 2, "map entries")
	assert.Equal(t, "/tmp/a", m["id-1"])
	assert.Equal(t, "/tmp/c", m["id-3"])
	_, ok := m["id-2"]
	assert.False(t, ok, "id-2 had no workspace, should be absent")
}

func TestAntigravityProjectMapFromLastConversations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "last_conversations.json")
	assert.Empty(t, antigravityProjectMapFromLastConversations(path))
	mustWrite(t, path, []byte(
		`{"/tmp/a":"id-1","/tmp/b":"id-1",`+
			`"relative/project":"id-2","/tmp/empty":""}`,
	))
	m := antigravityProjectMapFromLastConversations(path)
	require.Len(t, m, 2)
	assert.Equal(t, "/tmp/a", m["id-1"])
	assert.Equal(t, "relative/project", m["id-2"])
}

func TestNormalizeAntigravityCLIWorkspaceAcceptsForeignAbsolutePaths(t *testing.T) {
	tests := []struct {
		workspace string
		want      string
	}{
		{workspace: "/home/user/project", want: "/home/user/project"},
		{workspace: `C:\Users\dev\project`, want: `C:\Users\dev\project`},
		{workspace: `\\server\share\project`, want: `\\server\share\project`},
		{workspace: "relative/project"},
	}
	for _, tt := range tests {
		t.Run(tt.workspace, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeAntigravityCLIWorkspace(tt.workspace))
		})
	}
}

// ---- helpers --------------------------------------------------

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(p, 0o755), "mkdir %s", p)
}

// antigravityCLIHistoryLine renders one history.jsonl row with real JSON
// encoding. Workspace paths must go through json.Marshal because Windows
// paths contain backslashes, which are escape characters inside a JSON
// string literal.
func antigravityCLIHistoryLine(t *testing.T, conversationID, workspace string) string {
	t.Helper()
	line, err := json.Marshal(map[string]string{
		"conversationId": conversationID,
		"workspace":      workspace,
	})
	require.NoError(t, err, "marshal history line")
	return string(line) + "\n"
}

func mustWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(p, b, 0o644), "write %s", p)
}

// createAntigravityTestDB writes a minimal antigravity IDE
// SQLite database with two synthetic steps: a user prompt
// (step_type=14) and a planner response (step_type=15).
func createAntigravityTestDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open")
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, agTestUserStep(1779000000, "user prompt text goes here"))
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		1, 15, agTestPlannerStep(1779000100, "assistant reply content body", ""))
}

func createAntigravityShortPromptDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open")
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, agTestUserStep(1779000000, "fix lint"))
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		1, 15, agTestPlannerStep(1779000100, "assistant reply content body", ""))
}

func createAntigravityStepTables(t *testing.T, db *sql.DB) {
	t.Helper()
	testkit.MustExec(t, db, `CREATE TABLE trajectory_meta (
		trajectory_id text, cascade_id text,
		trajectory_type integer, source integer,
		PRIMARY KEY (trajectory_id))`)
	testkit.MustExec(t, db, `CREATE TABLE steps (
		idx integer, step_type integer NOT NULL DEFAULT 0,
		status integer NOT NULL DEFAULT 0,
		has_subtrajectory numeric NOT NULL DEFAULT false,
		metadata blob, error_details blob,
		permissions blob, task_details blob,
		render_info blob, step_payload blob,
		step_format integer NOT NULL DEFAULT 0,
		PRIMARY KEY (idx))`)
}

// createAntigravityToolCallDB creates a .db where the user asks for a file,
// the planner calls view_file, and a generic step returns the file.
func createAntigravityToolCallDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open")
	defer db.Close()
	createAntigravityStepTables(t, db)
	call := agTestToolCall{
		id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/main.go"}`,
	}
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		0, 14, agTestUserStep(1779000000, "please check the file"))
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		1, 15, agTestPlannerStep(1779000100, "I will read the file for you", "", call))
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		2, 132, agTestToolStep(1779000101, call, "package main"))
}

// TestDecodeAntigravityStepToolCall is the tracer bullet: parsing a .db
// session whose assistant step contains a known tool name ("view_file")
// produces a message with HasToolUse=true and one ToolCall entry.
func TestDecodeAntigravityStepToolCall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityToolCallDB(t, dbPath)

	sess, msgs, _, err := parseAntigravityTestSession(t, dbPath, "/tmp/proj", "m")
	require.NoError(t, err)
	require.NotNil(t, sess)

	// Find the assistant message.
	var asstMsg *parser.ParsedMessage
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant {
			asstMsg = &msgs[i]
			break
		}
	}
	require.NotNil(t, asstMsg, "expected an assistant message")

	assert.True(t, asstMsg.HasToolUse, "assistant message should have HasToolUse=true")
	require.Len(t, asstMsg.ToolCalls, 1, "expected one tool call")
	assert.Equal(t, "view_file", asstMsg.ToolCalls[0].ToolName)
	assert.Equal(t, "Read", asstMsg.ToolCalls[0].Category)
}

// silence unused warning on time import in case the file is
// trimmed in the future.
var _ = time.Time{}

func TestAntigravityCLITrajectoryParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "22222222-3333-4444-5555-666666666666"

	mustMkdir(t, filepath.Join(root, "conversations"))
	mustMkdir(t, filepath.Join(root, "implicit"))

	// Create stub .pb file
	pbPath := filepath.Join(root, "conversations", id+".pb")
	mustWrite(t, pbPath, []byte("pb-stub"))

	// Create trajectory JSON sidecar
	trajectoryJSON := `{
		"trajectoryId": "traj-id",
		"cascadeId": "` + id + `",
		"steps": [
			{
				"type": "CORTEX_STEP_TYPE_USER_INPUT",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:40:00Z"
				},
				"userInput": {
					"userResponse": "check files please"
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:41:00Z"
				},
				"plannerResponse": {
					"thinking": "I should run a command",
					"response": "running command now",
					"toolCalls": [
						{
							"name": "run_command",
							"argumentsJson": "{\"command\":\"ls -la\"}",
							"id": "tc-1"
						}
					]
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_RUN_COMMAND",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:42:00Z",
					"executionId": "tc-1"
				},
				"runCommand": {
					"commandLine": "ls -la",
					"cwd": "/tmp",
					"combinedOutput": "\"file1.txt\nfile2.txt\""
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_SYSTEM_MESSAGE",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:43:00Z"
				},
				"systemMessage": {
					"message": "system warning: low memory"
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_CHECKPOINT",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:44:00Z"
				},
				"checkpoint": {
					"userRequests": ["request1"],
					"sessionSummary": "everything is fine"
				}
			}
		]
	}`
	sidecarPath := filepath.Join(root, "conversations", id+".trajectory.json")
	mustWrite(t, sidecarPath, []byte(trajectoryJSON))

	sess, msgs, err := parseAntigravityCLITestSession(t, pbPath, "", "test-machine")
	require.NoError(t, err)

	assert.Equal(t, "antigravity-cli:"+id, sess.ID)
	assert.Equal(t, "check files please", sess.FirstMessage)

	// Expected messages:
	// 1. User: check files please
	// 2. Assistant: running command now (with tool call)
	// 3. User: synthetic message with tool results
	// 4. User (IsSystem): Low memory warning
	// 5. User (IsSystem): Checkpoint info
	require.Len(t, msgs, 5)

	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "check files please", msgs[0].Content)

	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "running command now", msgs[1].Content)
	assert.True(t, msgs[1].HasThinking)
	assert.Equal(t, "I should run a command", msgs[1].ThinkingText)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "tc-1", msgs[1].ToolCalls[0].ToolUseID)
	assert.Equal(t, "run_command", msgs[1].ToolCalls[0].ToolName)
	assert.Equal(t, "Bash", msgs[1].ToolCalls[0].Category)

	assert.Equal(t, parser.RoleUser, msgs[2].Role)
	assert.Empty(t, msgs[2].Content)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "tc-1", msgs[2].ToolResults[0].ToolUseID)
	assert.Contains(t, msgs[2].ToolResults[0].ContentRaw, "file1.txt")

	assert.Equal(t, parser.RoleUser, msgs[3].Role)
	assert.True(t, msgs[3].IsSystem)
	assert.Equal(t, "system warning: low memory", msgs[3].Content)

	assert.Equal(t, parser.RoleUser, msgs[4].Role)
	assert.True(t, msgs[4].IsSystem)
	assert.Contains(t, msgs[4].Content, "everything is fine")

	// Verify FileInfo size and mtime are effective (sum of sizes, max of mtimes)
	pbStat, _ := os.Stat(pbPath)
	sidecarStat, _ := os.Stat(sidecarPath)
	expectedSize := pbStat.Size() + sidecarStat.Size()
	assert.Equal(t, expectedSize, sess.File.Size)
}

func TestAntigravityCLITrajectoryWithoutSupportedMessagesFallsBack(t *testing.T) {
	tcs := []struct {
		name    string
		sidecar string
	}{
		{
			name:    "empty object",
			sidecar: `{}`,
		},
		{
			name: "unknown step only",
			sidecar: `{
				"steps": [
					{
						"type": "CORTEX_STEP_TYPE_FUTURE_ONLY",
						"metadata": {
							"createdAt": "2026-05-20T22:40:00Z"
						},
						"futurePayload": {
							"text": "not supported yet"
						}
					}
				]
			}`,
		},
		{
			name: "tool result only",
			sidecar: `{
				"steps": [
					{
						"type": "CORTEX_STEP_TYPE_RUN_COMMAND",
						"metadata": {
							"createdAt": "2026-05-20T22:40:00Z",
							"executionId": "tc-1"
						},
						"runCommand": {
							"commandLine": "ls",
							"combinedOutput": "\"file1.txt\""
						}
					}
				]
			}`,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id := "33333333-4444-5555-6666-777777777777"

			mustMkdir(t, filepath.Join(root, "conversations"))

			pbPath := filepath.Join(root, "conversations", id+".pb")
			mustWrite(t, pbPath, []byte("pb-stub"))
			mustWrite(t, filepath.Join(root, "conversations", id+".trajectory.json"), []byte(tc.sidecar))
			mustWrite(t, filepath.Join(root, "history.jsonl"),
				[]byte(`{"display":"history fallback","timestamp":1779000000000,`+
					`"workspace":"/tmp/proj","conversationId":"`+id+`"}`))

			sess, msgs, err := parseAntigravityCLITestSession(t, pbPath, "", "test-machine")
			require.NoError(t, err)

			require.Len(t, msgs, 1)
			assert.Equal(t, parser.RoleUser, msgs[0].Role)
			assert.Equal(t, "history fallback", msgs[0].Content)
			assert.Equal(t, 1, sess.MessageCount)
			assert.Equal(t, "history fallback", sess.FirstMessage)
		})
	}
}

func TestAntigravityCLIReadsAgyReaderParentLink(t *testing.T) {
	const (
		childID  = "12121212-3434-5656-7878-909090909090"
		parentID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		storeID  = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	)
	tests := []struct {
		name             string
		ext              string
		parentCascadeID  string
		storeParent      string
		wantParent       string
		wantRelationship parser.RelationshipType
	}{
		{
			name:             "summary store parent without reader metadata",
			ext:              ".db",
			storeParent:      storeID,
			wantParent:       antigravityCLIIDPrefix + storeID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name:             "reader metadata wins over the summary store",
			ext:              ".db",
			parentCascadeID:  parentID,
			storeParent:      storeID,
			wantParent:       antigravityCLIIDPrefix + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name:             "self parent in the summary store is ignored",
			ext:              ".db",
			storeParent:      childID,
			wantRelationship: parser.RelNone,
		},
		{
			name:             "invalid summary store parent is ignored",
			ext:              ".db",
			storeParent:      "../../not-a-cascade",
			wantRelationship: parser.RelNone,
		},
		{
			name:             "legacy pb with parent metadata",
			ext:              ".pb",
			parentCascadeID:  strings.ToUpper(parentID),
			wantParent:       antigravityCLIIDPrefix + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name:             "modern db with lagging sidecar metadata",
			ext:              ".db",
			parentCascadeID:  parentID,
			wantParent:       antigravityCLIIDPrefix + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name:             "old sidecar without reader metadata",
			ext:              ".pb",
			wantRelationship: parser.RelNone,
		},
		{
			name:             "invalid parent metadata is ignored",
			ext:              ".pb",
			parentCascadeID:  "../../not-a-cascade",
			wantRelationship: parser.RelNone,
		},
		{
			name:             "self parent metadata is ignored",
			ext:              ".pb",
			parentCascadeID:  childID,
			wantRelationship: parser.RelNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustMkdir(t, filepath.Join(root, "conversations"))
			sourcePath := filepath.Join(root, "conversations", childID+tc.ext)
			if tc.ext == ".db" {
				createAntigravityTestDB(t, sourcePath) // two raw DB steps
			} else {
				mustWrite(t, sourcePath, []byte("pb-stub"))
			}
			reader := ""
			if tc.parentCascadeID != "" {
				reader = `,"agyReader":{"parentCascadeId":` +
					strconv.Quote(tc.parentCascadeID) + `}`
			}
			// One displayable sidecar step deliberately lags the two-step DB
			// fixture. Parent metadata is independent of transcript-source
			// selection and must still be ingested.
			sidecar := `{"trajectoryId":"traj","cascadeId":"` + childID + `"` + reader + `,"steps":[{` +
				`"type":"CORTEX_STEP_TYPE_USER_INPUT",` +
				`"metadata":{"createdAt":"2026-07-15T00:00:00Z"},` +
				`"userInput":{"userResponse":"child prompt"}}]}`
			mustWrite(t, strings.TrimSuffix(sourcePath, tc.ext)+".trajectory.json", []byte(sidecar))
			if tc.storeParent != "" {
				testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{
					childID: {ParentID: tc.storeParent},
				})
			}

			sess, _, err := parseAntigravityCLITestSession(
				t, sourcePath, "", "test-machine",
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantParent, sess.ParentSessionID)
			assert.Equal(t, tc.wantRelationship, sess.RelationshipType)
		})
	}
}

// writeAntigravityTestSidecar writes a trajectory sidecar with the first
// numSteps of a fixed user-input / planner-response / run-command sequence.
func writeAntigravityTestSidecar(
	t *testing.T, root, id string, numSteps int,
) string {
	t.Helper()
	return writeAntigravityTestSidecarWithGenMetadata(
		t, root, id, numSteps, "",
	)
}

// writeAntigravityTestSidecarWithGenMetadata writes the same fixed
// step sequence as writeAntigravityTestSidecar plus an optional
// generatorMetadata JSON array (steps: 0=USER_INPUT,
// 1=PLANNER_RESPONSE, 2=RUN_COMMAND; realistic generations use
// stepIndices [1,2]).
func writeAntigravityTestSidecarWithGenMetadata(
	t *testing.T, root, id string, numSteps int, genMetadataJSON string,
) string {
	t.Helper()
	allSteps := []string{
		`{
			"type": "CORTEX_STEP_TYPE_USER_INPUT",
			"status": "STATUS_COMPLETED",
			"metadata": {"createdAt": "2026-06-10T20:40:00Z"},
			"userInput": {"userResponse": "sidecar prompt"}
		}`,
		`{
			"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
			"status": "STATUS_COMPLETED",
			"metadata": {"createdAt": "2026-06-10T20:41:00Z"},
			"plannerResponse": {
				"thinking": "sidecar thinking",
				"response": "sidecar assistant reply",
				"toolCalls": [{
					"name": "run_command",
					"argumentsJson": "{\"command\":\"ls\"}",
					"id": "tc-1"
				}]
			}
		}`,
		`{
			"type": "CORTEX_STEP_TYPE_RUN_COMMAND",
			"status": "STATUS_COMPLETED",
			"metadata": {"createdAt": "2026-06-10T20:42:00Z", "executionId": "tc-1"},
			"runCommand": {
				"commandLine": "ls",
				"cwd": "/tmp",
				"combinedOutput": "\"out.txt\""
			}
		}`,
	}
	require.LessOrEqual(t, numSteps, len(allSteps))
	body := `{"trajectoryId":"traj","cascadeId":"` + id + `","steps":[` +
		strings.Join(allSteps[:numSteps], ",") + `]`
	if genMetadataJSON != "" {
		body += `,"generatorMetadata":` + genMetadataJSON
	}
	body += `}`
	p := filepath.Join(root, "conversations", id+".trajectory.json")
	mustWrite(t, p, []byte(body))
	return p
}

func TestAntigravityCLIDBWinsWithCoveringSidecar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "66666666-7777-8888-9999-aaaaaaaaaaaa"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps
	writeAntigravityTestSidecar(t, root, id, 2)

	sess, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)

	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Equal(t, "assistant reply content body", msgs[1].Content)
	assert.Equal(t, msgs[0].Content, sess.FirstMessage)
	assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
}

func TestAntigravityCLIDBKeepsDBDecodeWhenSidecarLags(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps
	// Sidecar covers only 1 of 2 steps -- a live session agy-reader has
	// not caught up with yet. The fuller DB decode must win.
	writeAntigravityTestSidecar(t, root, id, 1)
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"history prompt","timestamp":1779000000000,`+
			`"workspace":"/tmp/db-proj","conversationId":"`+id+`"}`))

	_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)
	require.Len(t, msgs, 3)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Equal(t, "history prompt", msgs[1].Content, "history merge applies")
	assert.Contains(t, msgs[2].Content, "assistant reply content body")
}

func TestAntigravityCLIDBSidecarUsedWhenDBDecodeEmpty(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "88888888-9999-aaaa-bbbb-cccccccccccc"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	require.NoError(t, db.Close())
	writeAntigravityTestSidecar(t, root, id, 2)

	_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry,
		"sidecar provided full-resolution data; no retry needed")
	require.Len(t, msgs, 2)
	assert.Equal(t, "sidecar prompt", msgs[0].Content)
	require.Len(t, msgs[1].ToolCalls, 1)
}

func TestAntigravityCLIDBFileInfoIncludesTrajectorySidecar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	mustWrite(t, dbPath, []byte("db"))
	sidecarPath := filepath.Join(
		root, "conversations", id+".trajectory.json",
	)
	mustWrite(t, sidecarPath, []byte("sidecar"))

	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	require.NoError(t, os.Chtimes(dbPath, early, early))
	require.NoError(t, os.Chtimes(sidecarPath, late, late))

	info, err := AntigravityCLIFileInfo(dbPath)
	require.NoError(t, err)
	assert.Equal(t, int64(len("db")+len("sidecar")), info.Size())
	assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano(),
		"agy-reader sidecar update must change the .db fingerprint")
}

func TestAntigravityCLIPBUsesSidecarDespiteOlderMtime(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	mustMkdir(t, filepath.Join(root, "conversations"))

	pbPath := filepath.Join(root, "conversations", id+".pb")
	mustWrite(t, pbPath, []byte("pb-stub"))
	sidecarPath := writeAntigravityTestSidecar(t, root, id, 2)

	// Sidecar predates the .pb -- e.g. the encrypted file was touched
	// after the final agy-reader sync. The old mtime gate rejected the
	// sidecar here and fell back to low-fidelity history rows; the
	// sidecar must win regardless because .pb has no richer decode.
	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	require.NoError(t, os.Chtimes(sidecarPath, early, early))
	require.NoError(t, os.Chtimes(pbPath, late, late))
	mustWrite(t, filepath.Join(root, "history.jsonl"),
		[]byte(`{"display":"history prompt","timestamp":1779000000000,`+
			`"workspace":"/tmp/pb-proj","conversationId":"`+id+`"}`))

	sess, msgs, err := parseAntigravityCLITestSession(t, pbPath, "", "test-machine")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "sidecar prompt", msgs[0].Content)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "sidecar prompt", sess.FirstMessage)
}

// createAntigravityUndecodableDB writes a .db whose steps rows carry
// payloads the decoder cannot turn into displayable messages.
func createAntigravityUndecodableDB(t *testing.T, path string, rows int) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	createAntigravityStepTables(t, db)
	for i := range rows {
		testkit.MustExec(t, db,
			`INSERT INTO steps (idx, step_type, step_payload) `+
				`VALUES (?, ?, ?)`,
			i, 99, []byte{0xff, 0xff, 0xff})
	}
}

func TestAntigravityCLIDBPartialSidecarNotPersistedAsCurrent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityUndecodableDB(t, dbPath, 3)
	// Sidecar lags the DB (2 of 3 steps): best available transcript, but
	// the row must stay retryable rather than persist as current.
	writeAntigravityTestSidecar(t, root, id, 2)

	_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.True(t, status.NeedsRetry,
		"partial sidecar with undecodable DB rows must leave the row stale")
	require.Len(t, msgs, 2)
	assert.Equal(t, "sidecar prompt", msgs[0].Content)
}

func TestAntigravityCLIDBCoveringSidecarRescuesUndecodableRows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "cccccccc-dddd-eeee-ffff-000000000000"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityUndecodableDB(t, dbPath, 3)
	writeAntigravityTestSidecar(t, root, id, 3)

	_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry,
		"covering sidecar is full-resolution data; no retry needed")
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
}

func TestAntigravityCLISidecarRescueKeepsGenMetadataUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "eeeeeeee-ffff-0000-1111-222222222222"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
	// Both step payloads are malformed.
	for i := range 2 {
		testkit.MustExec(t, db,
			`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			i, 99, []byte{0xff, 0xff, 0xff})
	}
	genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))
	require.NoError(t, db.Close())

	// Covering sidecar rescues the undecodable rows.
	writeAntigravityTestSidecar(t, root, id, 2)

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry, "covering sidecar is full-resolution data")
	require.NotEmpty(t, msgs)
	assert.Equal(t, "sidecar prompt", msgs[0].Content, "sidecar transcript should win")

	// gen_metadata usage must survive even though no DB step decoded.
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "test-gemini-3.5", usageEvents[0].Model)
	assert.Equal(t, 2400, usageEvents[0].InputTokens)
	assert.Equal(t, 180, usageEvents[0].OutputTokens)
	assert.Equal(t, 0, usageEvents[0].ReasoningTokens, "reasoning not available in gen_metadata")
	assert.Equal(t, 180, sess.TotalOutputTokens)
	assert.Equal(t, 2400, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

func TestAntigravityCLIPBSidecarEmitsUsageEvents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "ffffffff-0000-1111-2222-333333333333"
	mustMkdir(t, filepath.Join(root, "conversations"))

	pbPath := filepath.Join(root, "conversations", id+".pb")
	mustWrite(t, pbPath, []byte("pb-junk-bytes"))

	// Gen A claims the planner step (1) and its tool step (2). Gen B
	// only claims a non-planner step. Gen C is the failed/retried
	// usage:{} case and must be skipped.
	genJSON := `[
		{
			"stepIndices": [1, 2],
			"chatModel": {
				"model": "MODEL_PLACEHOLDER_M20",
				"chatStartMetadata": {"createdAt": "2026-06-10T20:40:30Z"},
				"usage": {
					"inputTokens": "19733",
					"outputTokens": "253",
					"thinkingOutputTokens": "208"
				}
			}
		},
		{
			"stepIndices": [2],
			"chatModel": {
				"model": "MODEL_PLACEHOLDER_M20",
				"usage": {
					"inputTokens": "1820",
					"outputTokens": "97",
					"cacheReadTokens": "18661"
				}
			}
		},
		{
			"stepIndices": [2],
			"chatModel": {
				"model": "MODEL_PLACEHOLDER_M20",
				"usage": {}
			}
		}
	]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 3, genJSON)

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		pbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)

	require.Len(t, usageEvents, 2, "usage:{} generation must be skipped")

	evA := usageEvents[0]
	assert.Equal(t, "sidecar", evA.Source)
	assert.Equal(t, "MODEL_PLACEHOLDER_M20", evA.Model,
		"placeholder model names are kept verbatim")
	assert.Equal(t, 19733, evA.InputTokens)
	assert.Equal(t, 253, evA.OutputTokens,
		"outputTokens already includes thinking; no re-fold")
	assert.Equal(t, 208, evA.ReasoningTokens)
	assert.Equal(t, 0, evA.CacheReadInputTokens)
	assert.Equal(t, "2026-06-10T20:40:30Z", evA.OccurredAt,
		"chatStartMetadata.createdAt formatted RFC3339Nano")
	assert.Empty(t, evA.DedupKey)
	require.NotNil(t, evA.MessageOrdinal)
	assert.Equal(t, 1, *evA.MessageOrdinal)
	assert.Equal(t, sess.ID, evA.SessionID)

	evB := usageEvents[1]
	assert.Equal(t, "sidecar", evB.Source)
	assert.Equal(t, 1820, evB.InputTokens)
	assert.Equal(t, 97, evB.OutputTokens)
	assert.Equal(t, 0, evB.ReasoningTokens)
	assert.Equal(t, 18661, evB.CacheReadInputTokens)
	assert.Empty(t, evB.OccurredAt,
		"no chatStartMetadata and no mapped planner step")
	assert.Nil(t, evB.MessageOrdinal)
	assert.Equal(t, sess.ID, evB.SessionID)

	// Gen A attributes its tokens to the planner message.
	require.Len(t, msgs, 3)
	planner := msgs[1]
	assert.Equal(t, parser.RoleAssistant, planner.Role)
	assert.Equal(t, "MODEL_PLACEHOLDER_M20", planner.Model)
	assert.Equal(t, 19733, planner.ContextTokens,
		"context = input + cacheRead of the first attributing gen")
	assert.Equal(t, 253, planner.OutputTokens)
	assert.True(t, planner.HasContextTokens)
	assert.True(t, planner.HasOutputTokens)
	assert.Empty(t, planner.TokenUsage,
		"raw token_usage must stay empty or analytics double-count")

	// Session totals come from the events: output sums, peak context
	// is max(input + cacheRead).
	assert.Equal(t, 253+97, sess.TotalOutputTokens)
	assert.Equal(t, 1820+18661, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

func TestAntigravityCLIDBGenMetadataWinsOverSidecarUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "abababab-cdcd-efef-0101-232323232323"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityUndecodableDB(t, dbPath, 2)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))
	require.NoError(t, db.Close())

	// Covering sidecar whose generatorMetadata carries DIFFERENT
	// numbers than the DB gen_metadata: the DB events must win so the
	// generation is not double counted, while the sidecar transcript
	// still carries per-message attribution from the sidecar numbers.
	genJSON := `[{
		"stepIndices": [1],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M132",
			"usage": {
				"inputTokens": "5000",
				"outputTokens": "111",
				"thinkingOutputTokens": "60"
			}
		}
	}]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 2, genJSON)

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "sidecar prompt", msgs[0].Content, "sidecar transcript should win")

	// Exactly one event: gen_metadata wins, sidecar events fill gaps only.
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "generation", usageEvents[0].Source)
	assert.Equal(t, 2400, usageEvents[0].InputTokens)
	assert.Equal(t, 180, usageEvents[0].OutputTokens)

	// Session totals follow the winning gen_metadata events.
	assert.Equal(t, 180, sess.TotalOutputTokens)
	assert.Equal(t, 2400, sess.PeakContextTokens)

	// Per-message attribution comes from the sidecar generatorMetadata.
	require.Len(t, msgs, 2)
	planner := msgs[1]
	assert.Equal(t, parser.RoleAssistant, planner.Role)
	assert.Equal(t, "MODEL_PLACEHOLDER_M132", planner.Model)
	assert.Equal(t, 5000, planner.ContextTokens)
	assert.Equal(t, 111, planner.OutputTokens)
	assert.True(t, planner.HasContextTokens)
	assert.True(t, planner.HasOutputTokens)
}

func TestAntigravityCLIDBWithoutGenMetadataGetsSidecarUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "acacacac-bdbd-cece-dfdf-454545454545"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps, no gen_metadata table

	genJSON := `[{
		"stepIndices": [1],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M20",
			"usage": {
				"inputTokens": "1500",
				"outputTokens": "77",
				"thinkingOutputTokens": "20",
				"cacheReadTokens": "300"
			}
		}
	}]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 2, genJSON)

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)

	// No gen_metadata table: sidecar generatorMetadata fills the gap.
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "sidecar", usageEvents[0].Source)
	assert.Equal(t, "MODEL_PLACEHOLDER_M20", usageEvents[0].Model)
	assert.Equal(t, 1500, usageEvents[0].InputTokens)
	assert.Equal(t, 77, usageEvents[0].OutputTokens)
	assert.Equal(t, 20, usageEvents[0].ReasoningTokens)
	assert.Equal(t, 300, usageEvents[0].CacheReadInputTokens)
	assert.Equal(t, sess.ID, usageEvents[0].SessionID)

	assert.Equal(t, 77, sess.TotalOutputTokens)
	assert.Equal(t, 1800, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

func TestAntigravityCLISidecarModelUsesCoveringExecutorEffort(t *testing.T) {
	tests := []struct {
		name                  string
		executorLastStepIndex int
		wantModel             string
		wantEffort            string
	}{
		{
			name:                  "covered serving variant normalizes to base slug with executor effort",
			executorLastStepIndex: 1,
			wantModel:             "gemini-3.7-flash",
			wantEffort:            "high",
		},
		{
			name:                  "step outside executor range preserves serving variant",
			executorLastStepIndex: 0,
			wantModel:             "gemini-3.7-flash-exp-b",
			wantEffort:            "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			id := "adadadad-bebe-cfcf-d0d0-e1e1e1e1e1e1"
			mustMkdir(t, filepath.Join(root, "conversations"))

			dbPath := filepath.Join(root, "conversations", id+".db")
			createAntigravityUndecodableDB(t, dbPath, 2)
			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			testkit.MustExec(t, db, `CREATE TABLE executor_metadata (
				idx integer, data blob, size integer, PRIMARY KEY (idx))`)
			executorData := createAntigravityMockExecutorMetadata(
				tt.executorLastStepIndex, "gemini-3.7-flash-high",
			)
			testkit.MustExec(t, db,
				`INSERT INTO executor_metadata (idx, data, size) VALUES (0, ?, ?)`,
				executorData, len(executorData))
			require.NoError(t, db.Close())

			genJSON := `[{
				"stepIndices": [1],
				"chatModel": {
					"model": "gemini-3.7-flash-exp-b",
					"usage": {
						"inputTokens": "1500",
						"outputTokens": "77"
					}
				}
			}]`
			writeAntigravityTestSidecarWithGenMetadata(
				t, root, id, 2, genJSON,
			)

			_, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(
				t, dbPath, "", "test-machine",
			)
			require.NoError(t, err)
			assert.False(t, status.NeedsRetry)
			require.Len(t, msgs, 2)
			assert.Equal(t, tt.wantModel, msgs[1].Model)
			assert.Equal(t, tt.wantEffort, msgs[1].ReasoningEffort)
			assert.Equal(t, 1500, msgs[1].ContextTokens)
			assert.Equal(t, 77, msgs[1].OutputTokens)

			require.Len(t, usageEvents, 1)
			assert.Equal(t, "sidecar", usageEvents[0].Source)
			assert.Equal(t, tt.wantModel, usageEvents[0].Model)
			assert.Equal(t, 1500, usageEvents[0].InputTokens)
			assert.Equal(t, 77, usageEvents[0].OutputTokens)
		})
	}
}

func TestAntigravityCLINonCoveringSidecarUsageRejected(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "acacacac-bdbd-cece-dfdf-565656565656"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps, no gen_metadata table

	// Sidecar lags the DB: 1 step vs 2 raw rows. Its generatorMetadata
	// would decode to a usage event, but a lagging sidecar has only seen
	// part of the session, so persisting it would underreport totals on
	// a row that looks current.
	genJSON := `[{
		"stepIndices": [0],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M20",
			"usage": {
				"inputTokens": "1500",
				"outputTokens": "77"
			}
		}
	}]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 1, genJSON)

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.False(t, status.NeedsRetry)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content,
		"non-covering sidecar must lose the transcript to the DB decode")

	assert.Empty(t, usageEvents,
		"non-covering sidecar usage must be rejected like its transcript")
	assert.False(t, sess.HasTotalOutputTokens)
	assert.False(t, sess.HasPeakContextTokens)
}

func TestAgyTokenCountUnmarshal(t *testing.T) {
	tcs := []struct {
		name string
		json string
		want int
	}{
		{"quoted number", `"21186"`, 21186},
		{"bare number", `21186`, 21186},
		{"empty string", `""`, 0},
		{"null", `null`, 0},
		{"garbage string", `"abc"`, 0},
		{"object garbage", `{"bogus":true}`, 0},
		{"negative quoted", `"-5"`, 0},
		{"negative bare", `-5`, 0},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			var c agyTokenCount
			require.NoError(t, json.Unmarshal([]byte(tc.json), &c),
				"garbage must decode to 0, never error")
			assert.Equal(t, tc.want, int(c))
		})
	}

	t.Run("surrounding object survives garbage", func(t *testing.T) {
		var u agyChatModelUsage
		require.NoError(t, json.Unmarshal([]byte(
			`{"inputTokens":{"bogus":true},"outputTokens":"5"}`,
		), &u))
		assert.Equal(t, 0, int(u.InputTokens))
		assert.Equal(t, 5, int(u.OutputTokens))
	})
}

func TestAntigravityCLISidecarUsageStepIndexEdgeCases(t *testing.T) {
	const usageJSON = `"usage":{"inputTokens":"100","outputTokens":"10"}`
	tcs := []struct {
		name        string
		gens        string
		wantEvents  int
		wantAttrib  bool
		wantContext int
		wantOutput  int
	}{
		{
			name: "non-planner step indices emit event without attribution",
			gens: `[{"stepIndices":[2],"chatModel":{` +
				`"model":"MODEL_PLACEHOLDER_M20",` + usageJSON + `}}]`,
			wantEvents: 1,
		},
		{
			name: "empty step indices",
			gens: `[{"stepIndices":[],"chatModel":{` +
				`"model":"MODEL_PLACEHOLDER_M20",` + usageJSON + `}}]`,
			wantEvents: 1,
		},
		{
			name: "out of range step index does not panic",
			gens: `[{"stepIndices":[99],"chatModel":{` +
				`"model":"MODEL_PLACEHOLDER_M20",` + usageJSON + `}}]`,
			wantEvents: 1,
		},
		{
			name: "two gens claiming one planner: first attributes",
			gens: `[{"stepIndices":[1],"chatModel":{` +
				`"model":"MODEL_PLACEHOLDER_M20",` + usageJSON + `}},` +
				`{"stepIndices":[1],"chatModel":{` +
				`"model":"MODEL_PLACEHOLDER_M132",` +
				`"usage":{"inputTokens":"999","outputTokens":"99"}}}]`,
			wantEvents:  2,
			wantAttrib:  true,
			wantContext: 100,
			wantOutput:  10,
		},
		{
			name:       "missing chatModel skipped",
			gens:       `[{"stepIndices":[1]}]`,
			wantEvents: 0,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id := "edededed-0101-2323-4545-676767676767"
			mustMkdir(t, filepath.Join(root, "conversations"))
			pbPath := filepath.Join(root, "conversations", id+".pb")
			mustWrite(t, pbPath, []byte("pb-junk-bytes"))
			writeAntigravityTestSidecarWithGenMetadata(
				t, root, id, 3, tc.gens,
			)

			_, msgs, usageEvents, _, err := parseAntigravityCLITestSessionWithStatus(t,
				pbPath, "", "test-machine",
			)
			require.NoError(t, err)
			assert.Len(t, usageEvents, tc.wantEvents)

			var planner *parser.ParsedMessage
			for i := range msgs {
				if msgs[i].Role == parser.RoleAssistant {
					planner = &msgs[i]
					break
				}
			}
			require.NotNil(t, planner)
			if tc.wantAttrib {
				assert.True(t, planner.HasContextTokens)
				assert.True(t, planner.HasOutputTokens)
				assert.Equal(t, tc.wantContext, planner.ContextTokens)
				assert.Equal(t, tc.wantOutput, planner.OutputTokens)
				assert.Equal(t, "MODEL_PLACEHOLDER_M20", planner.Model,
					"second gen claiming the planner stays event-only")
			} else {
				assert.False(t, planner.HasContextTokens)
				assert.False(t, planner.HasOutputTokens)
				assert.Zero(t, planner.ContextTokens)
				assert.Zero(t, planner.OutputTokens)
			}
		})
	}
}

// TestAntigravitySessionFileMetadataIncludesWAL verifies the persisted
// file fingerprint covers WAL sidecars: WAL-only commits do not touch
// the main .db, so size/mtime must combine the sidecar set or the sync
// skip check will never reparse a live session.
func TestAntigravitySessionFileMetadataIncludesWAL(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "12121212-3434-5656-7878-909090909090"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath)

	mainInfo, err := os.Stat(dbPath)
	require.NoError(t, err)

	walPath := dbPath + "-wal"
	mustWrite(t, walPath, []byte(testkit.WALWithFrames))
	walTime := mainInfo.ModTime().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(walPath, walTime, walTime))

	sess, _, _, err := parseAntigravityTestSession(t, dbPath, "p", "m")
	require.NoError(t, err)

	// The parse's own read-only open can create or touch the -wal
	// sibling, so the expected composite comes from post-parse disk
	// state - the same state the next sync's skip check will stat. The
	// -shm index is deliberately not part of the composite.
	var wantSize int64
	for _, p := range []string{dbPath, walPath} {
		fi, statErr := os.Stat(p)
		if statErr != nil {
			continue
		}
		wantSize += fi.Size()
	}
	require.Greater(t, wantSize, mainInfo.Size(),
		"setup: WAL sidecar must contribute to the composite")
	assert.Equal(t, wantSize, sess.File.Size,
		"file size must include the WAL sidecar")
	assert.Equal(t, walTime.UnixNano(), sess.File.Mtime,
		"file mtime must reflect the newest sidecar")
}

// TestAntigravityFileInfoIncludesBrainArtifacts pins brain artifacts
// into the IDE composite fingerprint: the provider parse renders
// brain/<id>/*.md (+ .metadata.json) as messages, so a brain-only
// add/edit/delete must change the effective file info or skip checks
// keep stale brain messages.
func TestAntigravityFileInfoIncludesBrainArtifacts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "13131313-2424-3535-4646-575757575757"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")
	mustWrite(t, dbPath, []byte("db"))

	brainDir := filepath.Join(root, "brain", id)
	mustMkdir(t, brainDir)
	mdPath := filepath.Join(brainDir, "task.md")
	metaPath := filepath.Join(brainDir, "task.md.metadata.json")
	strayPath := filepath.Join(brainDir, "scratch.txt")
	mustWrite(t, mdPath, []byte("plan body"))
	mustWrite(t, metaPath, []byte(`{"summary":"s"}`))
	// Files the parser never reads must not affect the fingerprint.
	mustWrite(t, strayPath, []byte("xxxxxxxx"))

	early := time.Unix(1779000000, 0)
	late := time.Unix(1779000300, 0)
	require.NoError(t, os.Chtimes(dbPath, early, early))
	require.NoError(t, os.Chtimes(mdPath, early, early))
	require.NoError(t, os.Chtimes(metaPath, late, late))
	require.NoError(t, os.Chtimes(strayPath, early, early))

	info, err := AntigravityFileInfo(dbPath)
	require.NoError(t, err)
	wantSize := int64(
		len("db") + len("plan body") + len(`{"summary":"s"}`),
	)
	assert.Equal(t, wantSize, info.Size(),
		"brain artifacts must contribute to the composite size")
	assert.Equal(t, late.UnixNano(), info.ModTime().UnixNano(),
		"newest brain file must drive the composite mtime")
}

func TestAntigravityTokenUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999999"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	createAntigravityStepTables(t, db)

	// Create gen_metadata table
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	// Create user prompt step (idx=0) and assistant reply step (idx=1)
	userPayload := agTestUserStep(1779000000, "user question text goes here and is long")
	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")

	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, userPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, ?)`, asstPayload)

	// Create gen_metadata entry for the assistant step (idx=1)
	genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)

	// 1. Verify model and message token counts
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "test-gemini-3.5", msgs[1].Model)
	assert.Equal(t, 2400, msgs[1].ContextTokens)
	assert.Equal(t, 180, msgs[1].OutputTokens)
	assert.True(t, msgs[1].HasContextTokens)
	assert.True(t, msgs[1].HasOutputTokens)

	// 2. Verify usage events
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "generation", usageEvents[0].Source)
	assert.Equal(t, "test-gemini-3.5", usageEvents[0].Model)
	assert.Equal(t, 2400, usageEvents[0].InputTokens)
	assert.Equal(t, 180, usageEvents[0].OutputTokens)
	assert.Equal(t, 0, usageEvents[0].ReasoningTokens, "reasoning not available in gen_metadata")

	// 3. Verify session rollup
	assert.Equal(t, 180, sess.TotalOutputTokens)
	assert.Equal(t, 2400, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

func TestAntigravityCLIGenerationMetadataMapsToPlannerStepAndExecutorModel(t *testing.T) {
	tests := []struct {
		name            string
		generationModel string
		modelField      int
		executorModel   string
		wantModel       string
		wantEffort      string
	}{
		{
			name:            "base slug records executor effort separately",
			generationModel: "gemini-3.7-flash",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "gemini-3.7-flash-high",
			wantModel:       "gemini-3.7-flash",
			wantEffort:      "high",
		},
		{
			name:            "experimental serving variant normalizes to base slug with executor effort",
			generationModel: "gemini-3.7-flash-exp-b",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "gemini-3.7-flash-high",
			wantModel:       "gemini-3.7-flash",
			wantEffort:      "high",
		},
		{
			name:            "different executor base is ignored",
			generationModel: "claude-sonnet-4-6",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "gemini-3.7-flash-high",
			wantModel:       "claude-sonnet-4-6",
			wantEffort:      "",
		},
		{
			name:            "display label effort stays authoritative over executor effort",
			generationModel: "Gemini 3.7 Flash (High)",
			modelField:      agChatModelMetadataModelDisplayNameField,
			executorModel:   "gemini-3.7-flash-medium",
			wantModel:       "gemini-3.7-flash",
			wantEffort:      "high",
		},
		{
			name:            "empty executor splits generation effort suffix",
			generationModel: "gemini-3.7-flash-high",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "",
			wantModel:       "gemini-3.7-flash",
			wantEffort:      "high",
		},
		{
			name:            "mismatched executor preserves experimental generation model",
			generationModel: "gemini-3.7-flash-exp-b",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "claude-sonnet-4-6",
			wantModel:       "gemini-3.7-flash-exp-b",
			wantEffort:      "",
		},
		{
			name:            "conflicting generation effort stays authoritative over executor",
			generationModel: "gemini-3.7-flash-low",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "gemini-3.7-flash-high",
			wantModel:       "gemini-3.7-flash",
			wantEffort:      "low",
		},
		{
			name:            "generic exp model is preserved rather than treated as serving alias",
			generationModel: "gemini-2.0-flash-exp",
			modelField:      agChatModelMetadataResponseModelField,
			executorModel:   "gemini-2.0-flash-high",
			wantModel:       "gemini-2.0-flash-exp",
			wantEffort:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			id := "55555555-6666-7777-8888-cccccccccccc"
			mustMkdir(t, filepath.Join(root, "conversations"))
			dbPath := filepath.Join(root, "conversations", id+".db")

			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			defer db.Close()

			createAntigravityStepTables(t, db)
			testkit.MustExec(t, db, `CREATE TABLE gen_metadata (
				idx integer, data blob, size integer, PRIMARY KEY (idx))`)
			testkit.MustExec(t, db, `CREATE TABLE executor_metadata (
				idx integer, data blob, size integer, PRIMARY KEY (idx))`)

			testkit.MustExec(t, db,
				`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`,
				agTestUserStep(1779000000, "user question text goes here and is long"))
			testkit.MustExec(t, db,
				`INSERT INTO steps (idx, step_type, step_payload) VALUES (3, 15, ?)`,
				agTestPlannerStep(1779000100, "assistant response body goes here and is long", ""))

			genData := createAntigravityMockGenMetadataForSteps(
				t, 2400, 180, 0, tt.generationModel, tt.modelField, 3,
			)
			testkit.MustExec(t, db,
				`INSERT INTO gen_metadata (idx, data, size) VALUES (7, ?, ?)`,
				genData, len(genData))
			executorData := createAntigravityMockExecutorMetadata(
				3, tt.executorModel,
			)
			testkit.MustExec(t, db,
				`INSERT INTO executor_metadata (idx, data, size) VALUES (0, ?, ?)`,
				executorData, len(executorData))

			_, msgs, usageEvents, _, err := parseAntigravityCLITestSessionWithStatus(
				t, dbPath, "test-project", "test-machine",
			)
			require.NoError(t, err)
			require.Len(t, msgs, 2)
			assert.Equal(t, tt.wantModel, msgs[1].Model)
			assert.Equal(t, tt.wantEffort, msgs[1].ReasoningEffort)
			assert.Equal(t, 2400, msgs[1].ContextTokens)
			assert.Equal(t, 180, msgs[1].OutputTokens)

			require.Len(t, usageEvents, 1)
			assert.Equal(t, tt.wantModel, usageEvents[0].Model)
			assert.Equal(t, 2400, usageEvents[0].InputTokens)
			assert.Equal(t, 180, usageEvents[0].OutputTokens)
			occurredAt, err := time.Parse(
				time.RFC3339Nano, usageEvents[0].OccurredAt,
			)
			require.NoError(t, err)
			assert.Equal(t, int64(1779000100), occurredAt.Unix())
		})
	}
}

func TestResolveAntigravityModel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		displayName   string
		responseModel string
		executorModel string
		wantModel     string
		wantEffort    string
	}{
		{
			name:          "Gemini 4 Neon High with matching response_model and executor",
			displayName:   "Gemini 4 Neon (High)",
			responseModel: "gemini-4-neon",
			executorModel: "gemini-4-neon-high",
			wantModel:     "gemini-4-neon",
			wantEffort:    "high",
		},
		{
			name:          "Gemini 4 Neon Low with matching response_model and executor",
			displayName:   "Gemini 4 Neon (Low)",
			responseModel: "gemini-4-neon",
			executorModel: "gemini-4-neon-low",
			wantModel:     "gemini-4-neon",
			wantEffort:    "low",
		},
		{
			name:          "Gemini 4 Neon High without response_model",
			displayName:   "Gemini 4 Neon (High)",
			executorModel: "gemini-4-neon-high",
			wantModel:     "gemini-4-neon",
			wantEffort:    "high",
		},
		{
			name:          "Gemini 4 Neon without parens uses matching executor effort",
			displayName:   "Gemini 4 Neon",
			responseModel: "gemini-4-neon",
			executorModel: "gemini-4-neon-medium",
			wantModel:     "gemini-4-neon",
			wantEffort:    "medium",
		},
		{
			name:          "Gemini Neon High adopts versioned gemini-4-neon response_model",
			displayName:   "Gemini Neon (High)",
			responseModel: "gemini-4-neon",
			executorModel: "gemini-4-neon-high",
			wantModel:     "gemini-4-neon",
			wantEffort:    "high",
		},
		{
			name:          "Gemini Carbon Medium adopts versioned gemini-4-carbon response_model",
			displayName:   "Gemini Carbon (Medium)",
			responseModel: "gemini-4-carbon",
			executorModel: "gemini-4-carbon-medium",
			wantModel:     "gemini-4-carbon",
			wantEffort:    "medium",
		},
		{
			name:          "Gemini Hydrogen High adopts versioned gemini-4-hydrogen response_model",
			displayName:   "Gemini Hydrogen (High)",
			responseModel: "gemini-4-hydrogen",
			executorModel: "gemini-4-hydrogen-high",
			wantModel:     "gemini-4-hydrogen",
			wantEffort:    "high",
		},
		{
			name:          "Gemini Helium High preserves gemini-helium response_model",
			displayName:   "Gemini Helium (High)",
			responseModel: "gemini-helium",
			executorModel: "gemini-helium-high",
			wantModel:     "gemini-helium",
			wantEffort:    "high",
		},
		{
			name:          "versionless Gemini Neon without parens adopts versioned response_model and executor effort",
			displayName:   "Gemini Neon",
			responseModel: "gemini-4-neon",
			executorModel: "gemini-4-neon-high",
			wantModel:     "gemini-4-neon",
			wantEffort:    "high",
		},
		{
			name:          "versionless display name adopts future generation response_model",
			displayName:   "Gemini Neon (High)",
			responseModel: "gemini-5-neon",
			executorModel: "gemini-5-neon-high",
			wantModel:     "gemini-5-neon",
			wantEffort:    "high",
		},
		{
			name:          "versionless display name rejects internal serving alias with extra suffix",
			displayName:   "Gemini Flash (High)",
			responseModel: "gemini-3-flash-a",
			executorModel: "gemini-3-flash-agent",
			wantModel:     "gemini-flash",
			wantEffort:    "high",
		},
		{
			name:          "versionless display name rejects canary suffix response_model",
			displayName:   "Gemini Neon (High)",
			responseModel: "gemini-4-neon-exp-b",
			wantModel:     "gemini-neon",
			wantEffort:    "high",
		},
		{
			name:          "Gemini 3.5 Flash High ignores internal serving response_model",
			displayName:   "Gemini 3.5 Flash (High)",
			responseModel: "gemini-3-flash-a",
			executorModel: "gemini-3-flash-agent",
			wantModel:     "gemini-3.5-flash",
			wantEffort:    "high",
		},
		{
			name:          "Gemini 3.5 Flash High ignores gemini-default response_model",
			displayName:   "Gemini 3.5 Flash (High)",
			responseModel: "gemini-default",
			executorModel: "gemini-3-flash-agent",
			wantModel:     "gemini-3.5-flash",
			wantEffort:    "high",
		},
		{
			name:          "Claude display label adopts canonical hyphenated response_model",
			displayName:   "Claude Opus 4.6 (Thinking)",
			responseModel: "claude-opus-4-6",
			wantModel:     "claude-opus-4-6",
			wantEffort:    "thinking",
		},
		{
			name:          "non-effort parenthesized suffix adopts matching response_model",
			displayName:   "Gemini 3 Pro (Preview)",
			responseModel: "gemini-3-pro-preview",
			wantModel:     "gemini-3-pro-preview",
			wantEffort:    "",
		},
		{
			name:        "non-effort parenthesized suffix preserved when response_model absent",
			displayName: "Gemini 3 Pro (Preview)",
			wantModel:   "Gemini 3 Pro (Preview)",
			wantEffort:  "",
		},
		{
			name:          "sidecar display name without field 21 normalizes cleanly",
			responseModel: "Gemini 4 Neon (Minimal)",
			wantModel:     "gemini-4-neon",
			wantEffort:    "minimal",
		},
		{
			name:          "placeholder model preserved verbatim",
			responseModel: "MODEL_PLACEHOLDER_M20",
			wantModel:     "MODEL_PLACEHOLDER_M20",
			wantEffort:    "",
		},
		{
			name:        "letterless base before parens is not stripped",
			displayName: "123 (High)",
			wantModel:   "123 (High)",
			wantEffort:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotModel, gotEffort := resolveAntigravityModel(
				tt.displayName, tt.responseModel, tt.executorModel,
			)
			assert.Equal(t, tt.wantModel, gotModel)
			assert.Equal(t, tt.wantEffort, gotEffort)
		})
	}
}

func TestExtractAntigravityStepIndicesDistinguishesAbsentAndMalformed(t *testing.T) {
	tests := []struct {
		name        string
		data        []byte
		wantIndices []int
		wantPresent bool
		wantValid   bool
	}{
		{
			name: "absent uses legacy mapping",
			data: parsertest.EncodePB([]testkit.ProtoField{{
				Num:   agChatModelMetadataResponseModelField,
				Wire:  parser.PbWireBytes,
				Bytes: []byte("gemini-3.7-flash"),
			}}),
			wantValid: true,
		},
		{
			name: "packed indices",
			data: parsertest.EncodePB([]testkit.ProtoField{{
				Num:  agCortexStepGeneratorMetadataStepIndicesField,
				Wire: parser.PbWireBytes,
				Bytes: append(
					testkit.EncodeVarint(148), testkit.EncodeVarint(149)...,
				),
			}}),
			wantIndices: []int{148, 149},
			wantPresent: true,
			wantValid:   true,
		},
		{
			name: "malformed packed indices",
			data: parsertest.EncodePB([]testkit.ProtoField{{
				Num:   agCortexStepGeneratorMetadataStepIndicesField,
				Wire:  parser.PbWireBytes,
				Bytes: []byte{0x80},
			}}),
			wantPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indices, present, valid := extractAntigravityStepIndices(tt.data)
			assert.Equal(t, tt.wantIndices, indices)
			assert.Equal(t, tt.wantPresent, present)
			assert.Equal(t, tt.wantValid, valid)
		})
	}
}

// TestAntigravityTokenUsageCachedTokens verifies the gen_metadata path
// when cache-read tokens are present. ContextTokens is the full context
// window (uncached input + cache-read), InputTokens carries just the
// uncached portion, and CacheReadInputTokens carries the cache-read
// count. HasContextTokens must be true when context > 0.
func TestAntigravityTokenUsageCachedTokens(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-aaaaaaaaaaaa"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	userPayload := agTestUserStep(1779000000, "user question text goes here and is long")
	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, userPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, ?)`, asstPayload)

	// uncachedInput=2200, totalOutput=180, cacheRead=200
	genData := createAntigravityMockGenMetadata(t, 2200, 180, 200, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)

	// Message token counts: context = uncached + cache-read.
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, 2400, msgs[1].ContextTokens, "ContextTokens = uncached + cache-read = 2200 + 200")
	assert.Equal(t, 180, msgs[1].OutputTokens)
	assert.True(t, msgs[1].HasContextTokens, "HasContextTokens true when context > 0")
	assert.True(t, msgs[1].HasOutputTokens)

	// Usage event: InputTokens is the uncached portion, CacheReadInputTokens the rest.
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "generation", usageEvents[0].Source)
	assert.Equal(t, 2200, usageEvents[0].InputTokens, "InputTokens = uncached input")
	assert.Equal(t, 200, usageEvents[0].CacheReadInputTokens)
	assert.Equal(t, 180, usageEvents[0].OutputTokens)
	assert.Equal(t, 0, usageEvents[0].ReasoningTokens, "reasoning not available in gen_metadata")

	// Session rollup: PeakContextTokens is the peak context (uncached + cache-read).
	assert.Equal(t, 180, sess.TotalOutputTokens)
	assert.Equal(t, 2400, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

// TestAntigravityTokenUsageCachedTokensAllInputs verifies the edge case
// where input == cached (so uncached = 0). HasContextTokens must still be
// true because cached > 0, and InputTokens (uncached) should be 0.
func TestAntigravityTokenUsageCachedTokensAllInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-bbbbbbbbbbbb"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	userPayload := agTestUserStep(1779000000, "user question text goes here and is long")
	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, userPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, ?)`, asstPayload)

	// uncachedInput=50, totalOutput=100, cacheRead=200
	// Nearly all input tokens served from cache (50 uncached out of 250 total context).
	genData := createAntigravityMockGenMetadata(t, 50, 100, 200, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, 250, msgs[1].ContextTokens, "ContextTokens = uncached + cache-read = 50 + 200")
	assert.Equal(t, 100, msgs[1].OutputTokens)
	assert.True(t, msgs[1].HasContextTokens, "HasContextTokens true when context > 0")
	assert.True(t, msgs[1].HasOutputTokens)

	require.Len(t, usageEvents, 1)
	assert.Equal(t, 50, usageEvents[0].InputTokens, "InputTokens = uncached input = 50")
	assert.Equal(t, 200, usageEvents[0].CacheReadInputTokens)
	assert.Equal(t, 100, usageEvents[0].OutputTokens)
	assert.Equal(t, 0, usageEvents[0].ReasoningTokens)

	assert.Equal(t, 100, sess.TotalOutputTokens)
	assert.Equal(t, 250, sess.PeakContextTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

// TestAntigravityTokenUsageMixedDecode covers a session where one
// gen_metadata row belongs to a decoded step and another to a step the
// decoder cannot render. Session totals must include both, not just
// the tokens reachable through decoded messages.
func TestAntigravityTokenUsageMixedDecode(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999997"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	userPayload := agTestUserStep(1779000000, "user question text goes here and is long")
	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, userPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, ?)`, asstPayload)
	// Undecodable step with its own gen_metadata usage.
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (2, 99, ?)`, []byte{0xff, 0xff, 0xff})

	genDecoded := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genDecoded, len(genDecoded))
	genUndecoded := createAntigravityMockGenMetadata(t, 3000, 220, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (2, ?, ?)`, genUndecoded, len(genUndecoded))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)
	require.Len(t, msgs, 2, "undecodable step contributes no message")
	require.Len(t, usageEvents, 2, "both gen rows emit usage events")

	assert.Equal(t, 400, sess.TotalOutputTokens, "totals must include undecoded gen usage")
	assert.Equal(t, 3000, sess.PeakContextTokens, "peak must include undecoded gen usage")
	assert.True(t, sess.HasTotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
}

// TestAntigravityCLITokenUsageMixedDecode is the CLI-path variant: the
// DB decode wins (no sidecar), one gen row maps to a decoded step and
// one to an undecodable step.
func TestAntigravityCLITokenUsageMixedDecode(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "ffffffff-0000-1111-2222-333333333333"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 15, ?)`, asstPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 99, ?)`, []byte{0xff, 0xff, 0xff})

	genDecoded := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, genDecoded, len(genDecoded))
	genUndecoded := createAntigravityMockGenMetadata(t, 3000, 220, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genUndecoded, len(genUndecoded))
	require.NoError(t, db.Close())

	sess, msgs, usageEvents, _, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	require.Len(t, usageEvents, 2, "both gen rows emit usage events")

	assert.Equal(t, 400, sess.TotalOutputTokens, "totals must include undecoded gen usage")
	assert.Equal(t, 3000, sess.PeakContextTokens, "peak must include undecoded gen usage")
}

// TestAntigravityZeroMessageKeepsUsageEvents covers a DB whose only
// step is undecodable but carries gen_metadata usage: the parse yields
// no messages, yet the usage events (and the totals derived from
// them) must still be returned so daily usage analytics see them.
func TestAntigravityZeroMessageKeepsUsageEvents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999996"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 99, ?)`, []byte{0xff, 0xff, 0xff})
	genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, genData, len(genData))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)
	assert.Empty(t, msgs)
	require.Len(t, usageEvents, 1, "usage events must survive zero-message parses")
	assert.Equal(t, "test-gemini-3.5", usageEvents[0].Model)
	assert.Equal(t, 180, sess.TotalOutputTokens)
	assert.Equal(t, 2400, sess.PeakContextTokens)
}

// TestAntigravityCLIZeroMessageKeepsUsageEvents is the CLI variant: an
// undecodable .db with gen_metadata, no sidecar, and no history still
// returns its usage events alongside the retry-flagged session.
func TestAntigravityCLIZeroMessageKeepsUsageEvents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "00000000-1111-2222-3333-444444444444"
	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 99, ?)`, []byte{0xff, 0xff, 0xff})
	genData := createAntigravityMockGenMetadata(t, 3000, 220, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, genData, len(genData))
	require.NoError(t, db.Close())

	sess, msgs, usageEvents, status, err := parseAntigravityCLITestSessionWithStatus(t,
		dbPath, "", "test-machine",
	)
	require.NoError(t, err)
	assert.True(t, status.NeedsRetry, "undecodable rows stay retryable")
	assert.Empty(t, msgs)
	require.Len(t, usageEvents, 1, "usage events must survive zero-message parses")
	assert.Equal(t, 220, usageEvents[0].OutputTokens)
	assert.Equal(t, 220, sess.TotalOutputTokens)
	assert.Equal(t, 3000, sess.PeakContextTokens)
}

// undecodableAntigravityGenMetadata builds a gen_metadata blob whose token
// block is rejected by the heuristic (field 2 exceeds the plausibility cap),
// so it decodes into no usage event even though the row is present.
func undecodableAntigravityGenMetadata() []byte {
	return parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 679261000}, // implausible input
		{Num: 3, Wire: parser.PbWireVarint, Varint: 100},
	})
}

// TestAntigravityGenMetadataWithoutUsageFlag exercises the IDE parser's
// GenMetadataWithoutUsage flag: it is set only when the steps DB carried
// gen_metadata rows that decoded into zero usage events. An absent or empty
// gen_metadata table, or rows that decode into usage, leave it false.
func TestAntigravityGenMetadataWithoutUsageFlag(t *testing.T) {
	decodableStep := func(t *testing.T, db *sql.DB) {
		t.Helper()
		asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here and is long", "")
		testkit.MustExec(t, db,
			`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 15, ?)`,
			asstPayload)
	}
	tests := []struct {
		name     string
		setupDB  func(t *testing.T, db *sql.DB)
		wantFlag bool
	}{
		{
			name: "no gen_metadata table",
			setupDB: func(t *testing.T, db *sql.DB) {
				t.Helper()

				createAntigravityStepTables(t, db)
				decodableStep(t, db)
			},
			wantFlag: false,
		},
		{
			name: "empty gen_metadata table",
			setupDB: func(t *testing.T, db *sql.DB) {
				t.Helper()

				createAntigravityStepTables(t, db)
				testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
				decodableStep(t, db)
			},
			wantFlag: false,
		},
		{
			name: "gen_metadata rows decode to usage",
			setupDB: func(t *testing.T, db *sql.DB) {
				t.Helper()

				createAntigravityStepTables(t, db)
				testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
				decodableStep(t, db)
				genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
				testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, genData, len(genData))
			},
			wantFlag: false,
		},
		{
			name: "gen_metadata rows all undecodable",
			setupDB: func(t *testing.T, db *sql.DB) {
				t.Helper()

				createAntigravityStepTables(t, db)
				testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
				decodableStep(t, db)
				blob := undecodableAntigravityGenMetadata()
				testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, blob, len(blob))
			},
			wantFlag: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			id := "55555555-6666-7777-8888-abababababab"
			mustMkdir(t, filepath.Join(root, "conversations"))
			dbPath := filepath.Join(root, "conversations", id+".db")
			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			tt.setupDB(t, db)
			require.NoError(t, db.Close())

			sess, _, usageEvents, err := parseAntigravityTestSession(t,
				dbPath, "test-project", "test-machine")
			require.NoError(t, err)
			assert.Equal(t, tt.wantFlag, sess.GenMetadataWithoutUsage)
			if tt.wantFlag {
				assert.Empty(t, usageEvents,
					"flag implies zero decoded usage events")
			}
		})
	}
}

// TestAntigravityCLIGenMetadataWithoutUsageFlag covers the CLI parser's
// critical timing: the flag is computed from the FINAL usageEvents, after the
// trajectory-sidecar gap-fill. A session whose gen_metadata failed to decode
// but whose sidecar supplied usage is NOT flagged; a session with neither
// source of usage is.
func TestAntigravityCLIGenMetadataWithoutUsageFlag(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, root, id, dbPath string)
		wantFlag bool
		wantUsed bool // usage events expected on the parse result
	}{
		{
			name: "undecodable gen_metadata rescued by sidecar usage",
			setup: func(t *testing.T, root, id, dbPath string) {
				t.Helper()

				db, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				createAntigravityStepTables(t, db)
				testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
				for i := range 2 {
					testkit.MustExec(t, db,
						`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
						i, 99, []byte{0xff, 0xff, 0xff})
				}
				blob := undecodableAntigravityGenMetadata()
				testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, blob, len(blob))
				require.NoError(t, db.Close())
				// Covering sidecar carries generatorMetadata usage that fills
				// the gap left by the undecodable gen_metadata.
				genJSON := `[{
					"stepIndices": [1],
					"chatModel": {
						"model": "MODEL_PLACEHOLDER_M20",
						"usage": {"inputTokens": "1500", "outputTokens": "77"}
					}
				}]`
				writeAntigravityTestSidecarWithGenMetadata(t, root, id, 2, genJSON)
			},
			wantFlag: false,
			wantUsed: true,
		},
		{
			name: "undecodable gen_metadata and no sidecar usage",
			setup: func(t *testing.T, root, id, dbPath string) {
				t.Helper()

				db, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				createAntigravityStepTables(t, db)
				testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
				testkit.MustExec(t, db,
					`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 99, ?)`,
					[]byte{0xff, 0xff, 0xff})
				blob := undecodableAntigravityGenMetadata()
				testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, ?)`, blob, len(blob))
				require.NoError(t, db.Close())
				// No sidecar written: nothing fills the usage gap.
			},
			wantFlag: true,
			wantUsed: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			id := "00000000-1111-2222-3333-cdcdcdcdcdcd"
			mustMkdir(t, filepath.Join(root, "conversations"))
			dbPath := filepath.Join(root, "conversations", id+".db")
			tt.setup(t, root, id, dbPath)

			sess, _, usageEvents, _, err := parseAntigravityCLITestSessionWithStatus(t,
				dbPath, "", "test-machine")
			require.NoError(t, err)
			assert.Equal(t, tt.wantFlag, sess.GenMetadataWithoutUsage)
			if tt.wantUsed {
				assert.NotEmpty(t, usageEvents,
					"sidecar gap-fill should supply usage events")
			} else {
				assert.Empty(t, usageEvents,
					"flag implies zero decoded usage events")
			}
		})
	}
}

func TestAntigravityTokenUsageDynamicField(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "55555555-6666-7777-8888-999999999998"

	mustMkdir(t, filepath.Join(root, "conversations"))
	dbPath := filepath.Join(root, "conversations", id+".db")

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	createAntigravityStepTables(t, db)

	// Create gen_metadata table
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)

	// Create user prompt step (idx=0) and assistant reply step (idx=1)
	userPayload := agTestUserStep(1779000000, "user question text goes here and is long")
	asstPayload := agTestPlannerStep(1779000100, "assistant response body goes here", "")

	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, userPayload)
	testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, ?)`, asstPayload)

	// Create gen_metadata entry with a dynamic model field number: 1187 (for MODEL_PLACEHOLDER_M187)
	genData := createAntigravityMockGenMetadataWithField(t, 1187, 5000, 400, 0, "Test Gemini 3.5 Flash")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "test-project", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, "test-gemini-3.5-flash", msgs[1].Model)
	assert.Equal(t, 5000, msgs[1].ContextTokens)
	assert.Equal(t, 400, msgs[1].OutputTokens)

	require.Len(t, usageEvents, 1)
	assert.Equal(t, "test-gemini-3.5-flash", usageEvents[0].Model)
	assert.Equal(t, 5000, usageEvents[0].InputTokens)
	assert.Equal(t, 400, usageEvents[0].OutputTokens)
	assert.Equal(t, 0, usageEvents[0].ReasoningTokens, "reasoning not available in gen_metadata")

	assert.Equal(t, 400, sess.TotalOutputTokens)
	assert.Equal(t, 5000, sess.PeakContextTokens)
}

func createAntigravityMockGenMetadata(t *testing.T, uncachedInput, totalOutput, cacheRead int, model string) []byte {
	t.Helper()

	return createAntigravityMockGenMetadataWithField(t, 1020, uncachedInput, totalOutput, cacheRead, model)
}

func createAntigravityMockGenMetadataWithField(t *testing.T, fieldNum int, uncachedInput, totalOutput, cacheRead int, model string) []byte {
	t.Helper()

	return createAntigravityMockGenMetadataData(
		t, fieldNum, uncachedInput, totalOutput, cacheRead,
		model, agChatModelMetadataModelDisplayNameField,
	)
}

func createAntigravityMockGenMetadataForSteps(
	t *testing.T,
	uncachedInput, totalOutput, cacheRead int,
	model string,
	modelField int,
	stepIndices ...int,
) []byte {
	t.Helper()
	usageFields := []testkit.ProtoField{
		{Num: agModelUsageStatsModelField, Wire: parser.PbWireVarint, Varint: 1020},
		{
			Num:    agModelUsageStatsInputTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(uncachedInput),
		},
		{
			Num:    agModelUsageStatsOutputTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(totalOutput),
		},
	}
	if cacheRead > 0 {
		usageFields = append(usageFields, testkit.ProtoField{
			Num:    agModelUsageStatsCacheReadTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(cacheRead),
		})
	}
	chatModelFields := []testkit.ProtoField{{
		Num:   agChatModelMetadataUsageField,
		Wire:  parser.PbWireBytes,
		Bytes: parsertest.EncodePB(usageFields),
	}}
	if model != "" {
		chatModelFields = append(chatModelFields, testkit.ProtoField{
			Num: modelField, Wire: parser.PbWireBytes, Bytes: []byte(model),
		})
	}

	var packedStepIndices []byte
	for _, idx := range stepIndices {
		packedStepIndices = append(
			packedStepIndices, testkit.EncodeVarint(uint64(idx))...,
		)
	}
	// Put plausible model and usage decoys outside chat_model and before the
	// real metadata. The current-schema decoder must follow the descriptor path
	// instead of accepting the first recursively matching field numbers.
	decoyUsage := parsertest.EncodePB([]testkit.ProtoField{
		{Num: agModelUsageStatsModelField, Wire: parser.PbWireVarint, Varint: 1020},
		{Num: agModelUsageStatsInputTokensField, Wire: parser.PbWireVarint, Varint: 1},
		{Num: agModelUsageStatsOutputTokensField, Wire: parser.PbWireVarint, Varint: 1},
	})
	legacyDecoyWrapper := parsertest.EncodePB([]testkit.ProtoField{{
		Num: 2, Wire: parser.PbWireBytes, Bytes: decoyUsage,
	}})
	return parsertest.EncodePB([]testkit.ProtoField{
		{
			Num:   agChatModelMetadataModelDisplayNameField,
			Wire:  parser.PbWireBytes,
			Bytes: []byte("wrong top-level model"),
		},
		{Num: 17, Wire: parser.PbWireBytes, Bytes: legacyDecoyWrapper},
		{
			Num:   agCortexStepGeneratorMetadataChatModelField,
			Wire:  parser.PbWireBytes,
			Bytes: parsertest.EncodePB(chatModelFields),
		},
		{
			Num:   agCortexStepGeneratorMetadataStepIndicesField,
			Wire:  parser.PbWireBytes,
			Bytes: packedStepIndices,
		},
	})
}

func createAntigravityMockGenMetadataData(
	t *testing.T,
	fieldNum, uncachedInput, totalOutput, cacheRead int,
	model string,
	modelField int,
) []byte {
	t.Helper()
	// Older records use unknown wrappers around a ModelUsageStats payload.
	usageFields := []testkit.ProtoField{
		{
			Num:    agModelUsageStatsModelField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(fieldNum),
		},
		{
			Num:    agModelUsageStatsInputTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(uncachedInput),
		},
		{
			Num:    agModelUsageStatsOutputTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(totalOutput),
		},
	}
	if cacheRead > 0 {
		usageFields = append(usageFields, testkit.ProtoField{
			Num:    agModelUsageStatsCacheReadTokensField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(cacheRead),
		})
	}
	usageInner := parsertest.EncodePB(usageFields)
	f17Inner := parsertest.EncodePB([]testkit.ProtoField{{
		Num: 2, Wire: parser.PbWireBytes, Bytes: usageInner,
	}})

	topFields := []testkit.ProtoField{{
		Num: 17, Wire: parser.PbWireBytes, Bytes: f17Inner,
	}}
	if model != "" {
		topFields = append(topFields, testkit.ProtoField{
			Num: modelField, Wire: parser.PbWireBytes, Bytes: []byte(model),
		})
	}
	return parsertest.EncodePB(topFields)
}

func createAntigravityMockExecutorMetadata(
	lastStepIndex int, modelName string,
) []byte {
	plannerConfig := parsertest.EncodePB([]testkit.ProtoField{{
		Num:   agCascadePlannerConfigModelNameField,
		Wire:  parser.PbWireBytes,
		Bytes: []byte(modelName),
	}})
	cascadeConfig := parsertest.EncodePB([]testkit.ProtoField{{
		Num:   agCascadeConfigPlannerConfigField,
		Wire:  parser.PbWireBytes,
		Bytes: plannerConfig,
	}})
	return parsertest.EncodePB([]testkit.ProtoField{
		{
			Num:    agExecutorMetadataLastStepIndexField,
			Wire:   parser.PbWireVarint,
			Varint: uint64(lastStepIndex),
		},
		{
			Num:   agExecutorMetadataCascadeConfigField,
			Wire:  parser.PbWireBytes,
			Bytes: cascadeConfig,
		},
	})
}

// TestExtractTokenUsageFalsePositiveGuards verifies that decoy blocks
// satisfying the field1 model-kind range are rejected when the expected
// token fields are missing or implausible, so the walk continues to the
// real token block instead of stopping early with junk values.
func TestExtractTokenUsageFalsePositiveGuards(t *testing.T) {
	realToken := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1187},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 5529},  // uncached input
		{Num: 3, Wire: parser.PbWireVarint, Varint: 72},    // total output
		{Num: 5, Wire: parser.PbWireVarint, Varint: 38885}, // cache-read
	})
	tests := []struct {
		name  string
		decoy []testkit.ProtoField
	}{
		{
			name: "decoy without output field",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 1234},
			},
		},
		{
			name: "decoy with implausible input",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 679261000},
				{Num: 3, Wire: parser.PbWireVarint, Varint: 100},
			},
		},
		{
			name: "decoy with implausible output",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 1234},
				{Num: 3, Wire: parser.PbWireVarint, Varint: 679261000},
			},
		},
		{
			name: "decoy with wrong-typed output",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 1234},
				{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte("not a varint")},
			},
		},
		{
			name: "decoy with implausible cache-read",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 1234},
				{Num: 3, Wire: parser.PbWireVarint, Varint: 100},
				{Num: 5, Wire: parser.PbWireVarint, Varint: 679261000},
			},
		},
		{
			// Input and output are each within the cap, but their
			// combined footprint exceeds the plausibility threshold,
			// rejecting blocks that individually pass per-field checks.
			name: "decoy with input+output above cap",
			decoy: []testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
				{Num: 2, Wire: parser.PbWireVarint, Varint: 1_999_999},
				{Num: 3, Wire: parser.PbWireVarint, Varint: 1_999_999},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Decoy first in DFS order so acceptance would
			// shadow the real block.
			data := parsertest.EncodePB([]testkit.ProtoField{
				{Num: 1, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB(tt.decoy)},
				{Num: 2, Wire: parser.PbWireBytes, Bytes: realToken},
			})
			block, ok := extractTokenUsage(data)
			require.True(t, ok, "real token block should be found")
			assert.Equal(t, 5529, block.UncachedInput, "uncached input tokens")
			assert.Equal(t, 72, block.TotalOutput, "total output tokens")
			assert.Equal(t, 38885, block.CacheRead, "cache-read tokens")
		})
	}
}

// TestExtractModelNameRejectsNonPrintable verifies that field 21/19
// payloads that are valid UTF-8 but not human-readable text (nested
// protobuf messages whose low bytes pass utf8.Valid) are rejected
// instead of being persisted as the model name. The fragment bytes are
// the exact gen_metadata field-21 payload observed in production
// sessions, which leaked into messages.model with an embedded NUL byte
// and broke `pg push` (PG rejects NUL with SQLSTATE 22021).
func TestExtractModelNameRejectsNonPrintable(t *testing.T) {
	t.Parallel()
	// hex 080020022A0201024001: a nested message (field 1 varint,
	// field 4 varint, field 5 bytes, field 8 varint), all bytes
	// < 0x80 so utf8.Valid accepts it.
	protoFragment := []byte{
		0x08, 0x00, 0x20, 0x02, 0x2A, 0x02,
		0x01, 0x02, 0x40, 0x01,
	}
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{
			name: "real protobuf fragment in field 21",
			data: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 21, Wire: parser.PbWireBytes, Bytes: protoFragment},
			}),
			want: "",
		},
		{
			name: "fragment in field 21 falls back to field 19",
			data: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 21, Wire: parser.PbWireBytes, Bytes: protoFragment},
				{Num: 19, Wire: parser.PbWireBytes, Bytes: []byte("gemini-3-pro")},
			}),
			want: "gemini-3-pro",
		},
		{
			name: "fragment at top level falls through to nested model",
			data: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 21, Wire: parser.PbWireBytes, Bytes: protoFragment},
				{Num: 2, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
					{Num: 21, Wire: parser.PbWireBytes, Bytes: []byte("gemini-3-flash")},
				})},
			}),
			want: "gemini-3-flash",
		},
		{
			name: "digits-only value is rejected",
			data: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 21, Wire: parser.PbWireBytes, Bytes: []byte("12345678")},
			}),
			want: "",
		},
		{
			name: "plain model name still accepted",
			data: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 21, Wire: parser.PbWireBytes, Bytes: []byte("Test Gemini 3.5")},
			}),
			want: "Test Gemini 3.5",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, extractModelName(tt.data))
		})
	}
}

// TestExtractTokenUsageNoCacheReadField verifies a real token block is
// accepted when field 5 (cache-read) is absent: proto3 omits zero-valued
// fields, and a fresh session with no cache hits legitimately has
// f5=0, which is omitted from the wire.
func TestExtractTokenUsageNoCacheReadField(t *testing.T) {
	t.Parallel()
	block := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1187},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 5529}, // uncached input
		{Num: 3, Wire: parser.PbWireVarint, Varint: 72},   // total output
	})
	data := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: block},
	})
	result, ok := extractTokenUsage(data)
	require.True(t, ok, "token block without cache-read should be accepted")
	assert.Equal(t, 5529, result.UncachedInput, "uncached input tokens")
	assert.Equal(t, 72, result.TotalOutput, "total output tokens")
	assert.Equal(t, 0, result.CacheRead, "cache-read defaults to 0 when absent")
}

// TestTokenBlockFromIgnoresField4 verifies that a protobuf block
// where field 4 is present (always 0/absent in real blocks) is still
// accepted as long as all required fields are valid. Field 4 carries
// no semantics and is tolerated but ignored.
func TestTokenBlockFromIgnoresField4(t *testing.T) {
	t.Parallel()
	block := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 500},
		{Num: 3, Wire: parser.PbWireVarint, Varint: 100},
		{Num: 4, Wire: parser.PbWireVarint, Varint: 0}, // f4 is tolerated
	})
	data := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: block},
	})
	result, ok := extractTokenUsage(data)
	assert.True(t, ok, "block with f4=0 should be accepted")
	assert.Equal(t, 500, result.UncachedInput)
	assert.Equal(t, 100, result.TotalOutput)
	assert.Equal(t, 0, result.CacheRead)
}

// TestExtractTokenUsageLargeValueFalsePositive is a regression test for the
// case where a nested message has field1 ∈ [1000, 5000) but field2 holds an
// implausibly large value (e.g. a nanosecond-latency counter). The real token
// block should be returned instead of the decoy.
func TestExtractTokenUsageLargeValueFalsePositive(t *testing.T) {
	t.Parallel()
	// Decoy block: field1=1371 (in range), field2=679261000 (implausibly large)
	decoy := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1371},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 679261000},
	})
	// A wrapper that embeds the decoy nested under field 8, matching the real
	// session layout where the false-positive lives at [1].[9].[8].
	innerWrapper := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 8, Wire: parser.PbWireBytes, Bytes: decoy},
	})
	outerWrapper := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 9, Wire: parser.PbWireBytes, Bytes: innerWrapper},
	})

	// Real token block with remapped field semantics:
	// f2=5529 (uncached input), f3=72 (total output), f5=38885 (cache-read).
	realToken := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireVarint, Varint: 1187},
		{Num: 2, Wire: parser.PbWireVarint, Varint: 5529},
		{Num: 3, Wire: parser.PbWireVarint, Varint: 72},
		{Num: 5, Wire: parser.PbWireVarint, Varint: 38885},
	})
	realWrapper := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 4, Wire: parser.PbWireBytes, Bytes: realToken},
	})

	// Top-level: field1 contains the real token block, field1 also has
	// the decoy-containing wrapper. The decoy appears first in DFS order
	// to validate that it is correctly skipped.
	data := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: outerWrapper}, // decoy path first
		{Num: 2, Wire: parser.PbWireBytes, Bytes: realWrapper},  // real token block second
	})

	block, ok := extractTokenUsage(data)
	require.True(t, ok, "extractTokenUsage should find a token block")
	assert.Equal(t, 5529, block.UncachedInput, "uncached input tokens")
	assert.Equal(t, 72, block.TotalOutput, "total output tokens")
	assert.Equal(t, 38885, block.CacheRead, "cache-read tokens")
}

func TestAntigravityCLITranscriptFidelity(t *testing.T) {
	t.Run("covering sidecar is full", func(t *testing.T) {
		root := t.TempDir()
		id := "11111111-2222-3333-4444-555555555555"
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		createAntigravityUndecodableDB(t, dbPath, 2)
		writeAntigravityTestSidecar(t, root, id, 2)

		sess, _, _, status, err := parseAntigravityCLITestSessionWithStatus(
			t, dbPath, "", "test-machine",
		)
		require.NoError(t, err)
		assert.False(t, status.NeedsRetry)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
	})

	t.Run("decoded db with lagging sidecar is full", func(t *testing.T) {
		root := t.TempDir()
		id := "22222222-3333-4444-5555-666666666666"
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		createAntigravityTestDB(t, dbPath)          // 2 raw steps
		writeAntigravityTestSidecar(t, root, id, 1) // lags -> db decode wins
		mustWrite(t, filepath.Join(root, "history.jsonl"),
			[]byte(`{"display":"history prompt","timestamp":1779000000000,`+
				`"workspace":"/tmp/db-proj","conversationId":"`+id+`"}`))

		sess, _, _, status, err := parseAntigravityCLITestSessionWithStatus(
			t, dbPath, "", "test-machine",
		)
		require.NoError(t, err)
		assert.False(t, status.NeedsRetry)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
	})

	t.Run("partial sidecar over undecodable db is summary", func(t *testing.T) {
		root := t.TempDir()
		id := "33333333-4444-5555-6666-777777777777"
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		createAntigravityUndecodableDB(t, dbPath, 3)
		writeAntigravityTestSidecar(t, root, id, 2) // partial

		sess, _, _, status, err := parseAntigravityCLITestSessionWithStatus(
			t, dbPath, "", "test-machine",
		)
		require.NoError(t, err)
		assert.True(t, status.NeedsRetry)
		assert.Equal(t, parser.TranscriptFidelitySummary, sess.TranscriptFidelity)
	})

	t.Run("legacy .pb sidecar is full", func(t *testing.T) {
		root := t.TempDir()
		id := "44444444-5555-6666-7777-888888888888"
		mustMkdir(t, filepath.Join(root, "conversations"))
		pbPath := filepath.Join(root, "conversations", id+".pb")
		mustWrite(t, pbPath, []byte("pb-stub"))
		writeAntigravityTestSidecar(t, root, id, 2)

		sess, _, err := parseAntigravityCLITestSession(t, pbPath, "", "test-machine")
		require.NoError(t, err)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
	})

	t.Run("history+brain only is summary", func(t *testing.T) {
		root := t.TempDir()
		id := "55555555-6666-7777-8888-999999999999"
		mustMkdir(t, filepath.Join(root, "conversations"))
		pbPath := filepath.Join(root, "conversations", id+".pb")
		mustWrite(t, pbPath, []byte("pb-stub")) // no sidecar, no key
		mustWrite(t, filepath.Join(root, "history.jsonl"),
			[]byte(`{"display":"hi","timestamp":1779000000000,`+
				`"workspace":"/tmp/p","conversationId":"`+id+`"}`))

		sess, _, err := parseAntigravityCLITestSession(t, pbPath, "", "test-machine")
		require.NoError(t, err)
		assert.Equal(t, parser.TranscriptFidelitySummary, sess.TranscriptFidelity)
	})
}

// ---- IDE trajectory sidecar (agy-reader) ----------------------
//
// A covering sidecar supplies the transcript when SQLite yields no messages.

func TestAntigravityIDEDBWinsWithCoveringSidecar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "1a1a1a1a-2b2b-3c3c-4d4d-5e5e5e5e5e5e"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps
	writeAntigravityTestSidecar(t, root, id, 2)

	sess, msgs, _, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Equal(t, "assistant reply content body", msgs[1].Content)
	assert.Equal(t, msgs[0].Content, sess.FirstMessage)
	assert.Empty(t, sess.TranscriptFidelity)
}

func TestAntigravityIDEDecodesDBWhenSidecarMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "2a2a2a2a-3b3b-4c4c-5d5d-6e6e6e6e6e6e"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps, no sidecar

	sess, msgs, _, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Contains(t, msgs[1].Content, "assistant reply content body")
	// Fidelity unchanged from prior IDE behavior: empty (treated as full).
	assert.Empty(t, sess.TranscriptFidelity)
}

func TestAntigravityIDEKeepsDBDecodeWhenSidecarLags(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "3a3a3a3a-4b4b-5c5c-6d6d-7e7e7e7e7e7e"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps
	// Sidecar covers only 1 of 2 steps: a live session agy-reader has
	// not caught up with yet. The DB decode must win.
	writeAntigravityTestSidecar(t, root, id, 1)

	sess, msgs, _, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Contains(t, msgs[1].Content, "assistant reply content body")
	assert.Empty(t, sess.TranscriptFidelity)
}

func TestAntigravityIDEMalformedSidecarFallsBack(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "4a4a4a4a-5b5b-6c6c-7d7d-8e8e8e8e8e8e"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps
	mustWrite(t,
		filepath.Join(root, "conversations", id+".trajectory.json"),
		[]byte(`{not valid json`))

	sess, msgs, _, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Contains(t, msgs[1].Content, "assistant reply content body")
	assert.Empty(t, sess.TranscriptFidelity)
}

func TestAntigravityIDESidecarFallbackKeepsGenMetadataUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "5a5a5a5a-6b6b-7c7c-8d8d-9e9e9e9e9e9e"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityUndecodableDB(t, dbPath, 2)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	testkit.MustExec(t, db, `CREATE TABLE gen_metadata (idx integer, data blob, size integer, PRIMARY KEY (idx))`)
	genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
	testkit.MustExec(t, db, `INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`, genData, len(genData))
	require.NoError(t, db.Close())

	// Covering sidecar with DIFFERENT generatorMetadata usage; the .db
	// gen_metadata event must still win so the generation is counted once.
	genJSON := `[{
		"stepIndices": [1],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M20",
			"usage": {"inputTokens": "9999", "outputTokens": "888"}
		}
	}]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 2, genJSON)

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	// Sidecar transcript wins.
	require.Len(t, msgs, 2)
	assert.Equal(t, "sidecar prompt", msgs[0].Content)
	assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)

	// Exactly one usage event, from the .db gen_metadata (not the sidecar).
	require.Len(t, usageEvents, 1)
	assert.Equal(t, "generation", usageEvents[0].Source)
	assert.Equal(t, 2400, usageEvents[0].InputTokens)
	assert.Equal(t, 180, usageEvents[0].OutputTokens)
	assert.Equal(t, sess.ID, usageEvents[0].SessionID)
}

// TestAntigravityIDEWithoutGenMetadataGetsSidecarUsage verifies the
// gap-fill: when the .db has no gen_metadata, a covering sidecar's
// generatorMetadata supplies usage events (source "sidecar").
func TestAntigravityIDEWithoutGenMetadataGetsSidecarUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "6a6a6a6a-7b7b-8c8c-9d9d-aeaeaeaeaeae"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps, no gen_metadata table

	genJSON := `[{
		"stepIndices": [1],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M20",
			"usage": {
				"inputTokens": "1500",
				"outputTokens": "77",
				"thinkingOutputTokens": "20",
				"cacheReadTokens": "300"
			}
		}
	}]`
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 2, genJSON)

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Empty(t, sess.TranscriptFidelity)

	require.Len(t, usageEvents, 1)
	assert.Equal(t, "sidecar", usageEvents[0].Source)
	assert.Equal(t, "MODEL_PLACEHOLDER_M20", usageEvents[0].Model)
	assert.Equal(t, 1500, usageEvents[0].InputTokens)
	assert.Equal(t, 77, usageEvents[0].OutputTokens)
	assert.Equal(t, 20, usageEvents[0].ReasoningTokens)
	assert.Equal(t, 300, usageEvents[0].CacheReadInputTokens)
	assert.Equal(t, sess.ID, usageEvents[0].SessionID)
}

// TestAntigravityIDENonCoveringSidecarUsageRejected verifies that a
// lagging sidecar loses both the transcript and its usage: the usage
// gap-fill is gated on the same coverage check as the transcript.
func TestAntigravityIDENonCoveringSidecarUsageRejected(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "7a7a7a7a-8b8b-9c9c-adad-bebebebebebe"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	createAntigravityTestDB(t, dbPath) // 2 raw steps, no gen_metadata table

	genJSON := `[{
		"stepIndices": [1],
		"chatModel": {
			"model": "MODEL_PLACEHOLDER_M20",
			"usage": {"inputTokens": "1500", "outputTokens": "77"}
		}
	}]`
	// Sidecar covers only 1 of 2 raw steps.
	writeAntigravityTestSidecarWithGenMetadata(t, root, id, 1, genJSON)

	sess, msgs, usageEvents, err := parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.NoError(t, err)

	// DB transcript wins; sidecar usage rejected like its transcript.
	require.Len(t, msgs, 2)
	assert.Equal(t, "user prompt text goes here", msgs[0].Content)
	assert.Empty(t, sess.TranscriptFidelity)
	assert.Empty(t, usageEvents,
		"non-covering sidecar usage must be rejected like its transcript")
}

// TestAntigravityIDEUnreadableStepsWithoutSidecarStillFails verifies the
// step-load error is still surfaced when no sidecar can rescue the
// session, preserving prior behavior.
func TestAntigravityIDEUnreadableStepsWithoutSidecarStillFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "9a9a9a9a-abab-bcbc-cdcd-dededededede"
	mustMkdir(t, filepath.Join(root, "conversations"))

	dbPath := filepath.Join(root, "conversations", id+".db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	testkit.MustExec(t, db, `CREATE TABLE trajectory_meta (
		trajectory_id text, PRIMARY KEY (trajectory_id))`)
	require.NoError(t, db.Close())

	_, _, _, err = parseAntigravityTestSession(t, dbPath, "", "test-machine")
	require.Error(t, err,
		"unreadable steps without a rescuing sidecar must fail the parse")
	assert.Contains(t, err.Error(), "steps")
}

// TestAntigravityIDEUnreadableStepsFailsClosed verifies that a
// step-load failure always surfaces the error, no matter what other
// data exists -- including a covering displayable sidecar: coverage is
// unprovable without the DB's step count, and the sync engine
// unconditionally full-replaces stored Antigravity messages on any
// successful parse, so persisting sidecar, usage-only, or brain-only
// content would clobber a previously stored full transcript whenever
// the steps query fails transiently.
func TestAntigravityIDEUnreadableStepsFailsClosed(t *testing.T) {
	makeNoStepsDB := func(t *testing.T, root, id string) string {
		t.Helper()
		mustMkdir(t, filepath.Join(root, "conversations"))
		dbPath := filepath.Join(root, "conversations", id+".db")
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		testkit.MustExec(t, db, `CREATE TABLE trajectory_meta (
			trajectory_id text, PRIMARY KEY (trajectory_id))`)
		require.NoError(t, db.Close())
		return dbPath
	}

	t.Run("covering displayable sidecar does not rescue", func(t *testing.T) {
		root := t.TempDir()
		id := "8a8a8a8a-9b9b-acac-bdbd-cececececece"
		dbPath := makeNoStepsDB(t, root, id)
		// A displayable sidecar that would win over a readable DB. With
		// the steps query failing, coverage is unprovable (the sidecar
		// may lag a live session) and this provider force-replaces on
		// success, so a rescue could overwrite a previously complete
		// stored transcript. The parse must fail instead.
		writeAntigravityTestSidecar(t, root, id, 2)

		sess, msgs, usageEvents, err := parseAntigravityTestSession(
			t, dbPath, "", "test-machine",
		)
		require.Error(t, err,
			"a covering displayable sidecar must not rescue an unreadable DB")
		assert.Contains(t, err.Error(), "steps")
		assert.Nil(t, sess)
		assert.Empty(t, msgs)
		assert.Empty(t, usageEvents)
	})

	t.Run("usage-only sidecar does not persist a degraded row", func(t *testing.T) {
		root := t.TempDir()
		id := "1b1b1b1b-2c2c-3d3d-4e4e-5f5f5f5f5f5f"
		dbPath := makeNoStepsDB(t, root, id)
		// Sidecar with zero steps: no displayable transcript, only
		// generatorMetadata usage. It must NOT rescue the parse.
		genJSON := `[{
			"stepIndices": [1],
			"chatModel": {
				"model": "MODEL_PLACEHOLDER_M20",
				"usage": {"inputTokens": "1500", "outputTokens": "77"}
			}
		}]`
		writeAntigravityTestSidecarWithGenMetadata(t, root, id, 0, genJSON)

		sess, msgs, usageEvents, err := parseAntigravityTestSession(
			t, dbPath, "", "test-machine",
		)
		require.Error(t, err,
			"usage-only sidecar must not persist a degraded row")
		assert.Contains(t, err.Error(), "steps")
		assert.Nil(t, sess)
		assert.Empty(t, msgs)
		assert.Empty(t, usageEvents)
	})

	t.Run("brain artifacts do not persist a degraded row", func(t *testing.T) {
		root := t.TempDir()
		id := "3b3b3b3b-4c4c-5d5d-6e6e-7f7f7f7f7f7f"
		dbPath := makeNoStepsDB(t, root, id)
		mustMkdir(t, filepath.Join(root, "brain", id))
		mustWrite(t, filepath.Join(root, "brain", id, "plan.md"),
			[]byte("# Recovered plan"))

		sess, msgs, usageEvents, err := parseAntigravityTestSession(
			t, dbPath, "", "test-machine",
		)
		require.Error(t, err,
			"brain-only data must not persist a degraded row")
		assert.Contains(t, err.Error(), "steps")
		assert.Nil(t, sess)
		assert.Empty(t, msgs)
		assert.Empty(t, usageEvents)
	})

	t.Run("gen_metadata usage does not persist a degraded row", func(t *testing.T) {
		root := t.TempDir()
		id := "4b4b4b4b-5c5c-6d6d-7e7e-8f8f8f8f8f8f"
		dbPath := makeNoStepsDB(t, root, id)
		// Readable gen_metadata with decodable usage, no sidecar: the
		// usage alone must not persist a degraded row either.
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		testkit.MustExec(t, db, `CREATE TABLE gen_metadata (
			idx integer, data blob, size integer, PRIMARY KEY (idx))`)
		genData := createAntigravityMockGenMetadata(t, 2400, 180, 0, "Test Gemini 3.5")
		testkit.MustExec(t, db,
			`INSERT INTO gen_metadata (idx, data, size) VALUES (1, ?, ?)`,
			genData, len(genData))
		require.NoError(t, db.Close())

		sess, msgs, usageEvents, err := parseAntigravityTestSession(
			t, dbPath, "", "test-machine",
		)
		require.Error(t, err,
			"gen_metadata usage alone must not persist a degraded row")
		assert.Contains(t, err.Error(), "steps")
		assert.Nil(t, sess)
		assert.Empty(t, msgs)
		assert.Empty(t, usageEvents)
	})
}

func TestDecodeAntigravityStepStructuredUserInput(t *testing.T) {
	t.Parallel()
	expansion := []byte("A longer skill expansion with enough text to be selected")
	for _, n := range []int{2, 1, 27} {
		expansion = parsertest.EncodePB([]testkit.ProtoField{{Num: n, Wire: parser.PbWireBytes, Bytes: expansion}})
	}
	item := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("比较这两个游戏 /grill-me")}, {Num: 2, Wire: parser.PbWireBytes, Bytes: expansion}})
	items := []testkit.ProtoField{{Num: 3, Wire: parser.PbWireBytes, Bytes: item}}
	payload := parsertest.EncodePB([]testkit.ProtoField{{Num: 19, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB(items)}})
	msg, ok := decodeAntigravityStep(0, 14, payload)
	require.True(t, ok)
	assert.Equal(t, "比较这两个游戏 /grill-me", msg.Content)
}

func TestAntigravityFirstMessage(t *testing.T) {
	t.Parallel()
	const prefix = "<t3_code_instructions>Instructions</t3_code_instructions> <user_request>"
	const complete = prefix + "Request</user_request>"
	const note = "[T3 Code: the agent in T3 thread \"example\" sent this message, not the user.]"
	const pasted = "<user_request>Request</user_request><t3_code_instructions>Instructions</t3_code_instructions> Explain this"
	const suffix = "\n\n<t3_code_instructions>Follow <user_request> literally.</t3_code_instructions>"
	for _, tc := range []struct{ name, content, want string }{
		{"request first", "<user_request>\nShow the refund total\n</user_request>" + suffix, "Show the refund total"},
		{"wrapped request first", "<USER_REQUEST>\n<user_request>\nExplain </user_request> here\n</user_request>" + suffix + "\n</USER_REQUEST>", "Explain </user_request> here"},
		{"request alone", "<user_request>Request</user_request>", "<user_request>Request</user_request>"},
		{"Windows newlines", prefix + "\r\nFirst\r\nSecond\r\n</user_request>", "First Second"},
		{"quoted closing tag", prefix + "Explain </user_request> here</user_request><runtime_info>context</runtime_info>", "Explain </user_request> here"},
		{"quoted envelope", "Explain " + complete, "Explain " + complete},
		{"sender note", prefix + note + "\r\n\r\n  Request</user_request>", "Request"},
		{"sender note only", prefix + note + "\r\n  </user_request>", note},
		{"instructions then request and prose", complete + " Explain this", complete + " Explain this"},
		{"request then instructions and prose", pasted, pasted},
		{"app context before wrapped request", agTestT3Context + "<external_ide>file</external_ide>" + complete, "Request"},
		{"app context before plain request", agTestT3Context + "Request", "Request"},
		{"app context alone", agTestT3Context, agTestT3Context},
		{"incomplete", prefix + "Request", prefix + "Request"},
		{"blank", prefix + "  </user_request>", prefix + "  </user_request>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, antigravityFirstMessage(tc.content))
		})
	}
}
