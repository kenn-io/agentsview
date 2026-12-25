package trigram

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackerExactnessAgainstFTS5(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	w, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "trigram.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })

	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE test_raw_tri USING fts5(content, content='', contentless_delete=1, tokenize='trigram', detail='none')`,
		`CREATE VIRTUAL TABLE test_pack_tri USING fts5(content, content='', contentless_delete=1, tokenize='trigram', detail='none')`,
		`CREATE VIRTUAL TABLE test_raw_vocab USING fts5vocab(test_raw_tri, instance)`,
		`CREATE VIRTUAL TABLE test_pack_vocab USING fts5vocab(test_pack_tri, instance)`,
	} {
		_, err := w.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}

	cases := []struct {
		name           string
		input          string
		expectShrunk   bool
		expectEmptyOut bool
	}{
		{
			name:         "ascii mixed case repetition",
			input:        strings.Repeat("Hello World! HELLO world! Deploy-Window 2026\n", 400),
			expectShrunk: true,
		},
		{
			name:         "pure eulerian cycle",
			input:        strings.Repeat("abcabc", 2000),
			expectShrunk: true,
		},
		{
			name:         "disconnected cycles plus open trails",
			input:        strings.Repeat("xyzxyz ", 500) + strings.Repeat("123123 ", 500) + "unique-tail-end",
			expectShrunk: true,
		},
		{
			name:         "unicode cjk accents and special folds",
			input:        strings.Repeat("Über alles über alles café Café 中文搜索测试 日本語テスト 🚀🎉🔥 ſearch İSTANBUL Kelvin\n", 200),
			expectShrunk: true,
		},
		{
			name:         "embedded nul bytes",
			input:        strings.Repeat("before\x00rare-needle\x00mid\x00after\n", 500),
			expectShrunk: true,
		},
		{
			name:         "invalid utf8 bytes",
			input:        strings.Repeat("prefix foo\xffbar baz\xfequx suffix\n", 500),
			expectShrunk: true,
		},
		{
			// SQLite reads a stray continuation byte as its own code point
			// (0x80-0xBF), an overlong pair as one U+FFFD, and a lead byte
			// cut off by NUL as U+FFFD followed by a separate stray byte.
			name:         "utf8 sequences go and sqlite decode differently",
			input:        strings.Repeat("ab\x80cd \xc1\x81xy \xc3\x00\xa9z \xe2\x82\xac\x80\x80q\n", 500),
			expectShrunk: true,
		},
		{
			name:         "input containing sentinel bytes",
			input:        strings.Repeat("alpha\x01beta\x01\x01gamma\n", 500),
			expectShrunk: true,
		},
		{
			name:           "all nul bytes",
			input:          strings.Repeat("\x00", 10000),
			expectShrunk:   true,
			expectEmptyOut: true,
		},
	}

	// Reuse one packer across every case to verify state resets cleanly between documents.
	pk := NewPacker()
	for i, tc := range cases {
		rowid := int64(i + 1)
		packed := pk.Pack(tc.input)
		if tc.expectShrunk {
			assert.Less(t, len(packed), len(tc.input), tc.name)
		}
		if tc.expectEmptyOut {
			assert.Empty(t, packed, tc.name)
		}
		_, err := w.ExecContext(ctx, `INSERT INTO test_raw_tri(rowid, content) VALUES(?, ?)`, rowid, tc.input)
		require.NoError(t, err, tc.name)
		if len(packed) >= 3 {
			_, err = w.ExecContext(ctx, `INSERT INTO test_pack_tri(rowid, content) VALUES(?, ?)`, rowid, packed)
			require.NoError(t, err, tc.name)
		}
	}

	var missing int
	require.NoError(t, w.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT DISTINCT term, doc FROM test_raw_vocab
			EXCEPT
			SELECT DISTINCT term, doc FROM test_pack_vocab
		)`).Scan(&missing))
	assert.Zero(t, missing, "packed index must not drop any trigram present in raw text")

	var extraNonSentinel int
	require.NoError(t, w.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT DISTINCT term, doc FROM test_pack_vocab WHERE instr(term, char(1)) = 0
			EXCEPT
			SELECT DISTINCT term, doc FROM test_raw_vocab
		)`).Scan(&extraNonSentinel))
	assert.Zero(t, extraNonSentinel, "packed index must not introduce non-sentinel false trigrams")

	_, err = w.ExecContext(ctx, `INSERT INTO test_pack_tri(test_pack_tri) VALUES('integrity-check')`)
	require.NoError(t, err)
}
