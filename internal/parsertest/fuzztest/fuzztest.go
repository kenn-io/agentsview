package fuzztest

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// Provider fuzz harness.
//
// Session files are untrusted input (SECURITY.md): a crafted or corrupted
// transcript must not crash the sync, hang it, or make it allocate far more
// than the file holds. Every registered provider gets a FuzzProvider<Name>
// target. Each one writes the fuzz input where the provider expects its
// native file, then runs the same Discover, Fingerprint, and Parse calls the
// sync engine makes. The targets assert invariants that hold for every
// provider:
//
//   - no panic;
//   - each input finishes within providerFuzzDeadline;
//   - the output of all sessions parsed from one input stays within
//     providerFuzzMaxAmplification times the input size, plus
//     providerFuzzOutputSlack;
//   - every parsed session has an ID and belongs to the provider's agent.
//
// TestProviderFuzzSeedsReachParser in each package checks its seeds against a
// hand-picked literal from its transcript, so a target whose layout the
// provider ignores fails instead of fuzzing nothing.
//
// Plain `go test` runs the seeds plus any regression inputs committed under
// testdata/fuzz/<Target>/. `go test -run '^$' -fuzz '^<Target>$'` explores
// from there; .github/workflows/fuzz.yml does that weekly for every target.
// Inputs land in os.TempDir. Database targets build a SQLite store per
// input, so put temp files on tmpfs when fuzzing locally; on a disk each
// input waits on syncs. On Linux, use TMPDIR=/dev/shm GOTMPDIR=/tmp: the
// second keeps the test binary off /dev/shm, which is often noexec.

const (
	// providerFuzzDeadline bounds one input's Discover, Fingerprint, and
	// Parse. Inputs parse in milliseconds on an idle machine, but SQLite
	// targets have taken ten seconds on a saturated one; a provider that
	// needs a minute is looping, not working.
	providerFuzzDeadline = 60 * time.Second
	// providerFuzzMaxAmplification bounds parsed output bytes per input
	// byte. Parsers copy text out of the transcript and add short labels,
	// so honest output stays well under this.
	providerFuzzMaxAmplification = 16
	// providerFuzzOutputSlack covers fixed text a parser adds no matter
	// how small the input is, such as titles and tool-call renderings.
	providerFuzzOutputSlack = 64 << 10
)

// Seed is one fixture under testdata and a literal the parsed
// output must contain when the fixture is parsed unchanged.
type Seed struct {
	File string
	Want string
}

// Target describes how to feed one provider.
type Target struct {
	Agent      parser.AgentType
	NewFactory func(parser.AgentDef) parser.ProviderFactory
	// path is where the fuzz input lands, relative to the provider root.
	Path string
	// companions are fixed files written beside the input, relative to
	// the provider root, for formats that need more than one file.
	Companions map[string]string
	// place overrides path for formats that embed the input in another
	// container, such as a SQLite row. It writes everything under root.
	Place func(t *testing.T, root string, data []byte)
	Seeds []Seed
}

// Run is the body of every FuzzProvider<Name> target.
func Run(f *testing.F, target Target) {
	f.Helper()
	isolateProviderFuzzHome(f)
	for _, seed := range target.Seeds {
		data, err := os.ReadFile(filepath.Join("..", "testdata", seed.File))
		require.NoError(f, err, "read seed %s", seed.File)
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		results := parseProviderFuzzInput(t, target, data)
		total := 0
		for _, result := range results {
			assert.NotEmpty(t, result.Session.ID, "parsed session has no ID")
			assert.Equal(t, target.Agent, result.Session.Agent,
				"session %q has the wrong agent", result.Session.ID)
			total += parsedOutputBytes(reflect.ValueOf(result), 0)
		}
		// Sum across sessions: a parser that copies one large field into
		// many sessions amplifies the input as much as one huge session.
		limit := providerFuzzMaxAmplification*len(data) + providerFuzzOutputSlack
		assert.LessOrEqual(t, total, limit,
			"%d sessions hold %d bytes, over %dx the %d-byte input",
			len(results), total, providerFuzzMaxAmplification, len(data))
	})
}

// providerFuzzEnv is the part of *testing.T and *testing.F that home
// isolation needs.
type providerFuzzEnv interface {
	TempDir() string
	Setenv(key, value string)
}

// isolateProviderFuzzHome points home-relative lookups at an empty
// directory so a provider never reads the developer's real sessions.
func isolateProviderFuzzHome(tb providerFuzzEnv) {
	home := tb.TempDir()
	tb.Setenv("HOME", home)
	tb.Setenv("USERPROFILE", home)
	tb.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	tb.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	tb.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	tb.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	tb.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	tb.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
}

// placeProviderFuzzInput writes data and the target's companions under a
// fresh root and returns the root.
func placeProviderFuzzInput(t *testing.T, target Target, data []byte) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range target.Companions {
		WriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), []byte(content))
	}
	if target.Place != nil {
		target.Place(t, root, data)
		return root
	}
	require.NotEmpty(t, target.Path, "%s target needs a path or place func", target.Agent)
	WriteFile(t, filepath.Join(root, filepath.FromSlash(target.Path)), data)
	return root
}

func WriteFile(tb testing.TB, path string, data []byte) {
	tb.Helper()
	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(tb, os.WriteFile(path, data, 0o644))
}

// parseProviderFuzzInput places data, then discovers and parses every
// source the provider finds. Parse errors are expected for malformed input
// and are not failures; panics and hangs are.
func parseProviderFuzzInput(t *testing.T, target Target, data []byte) []parser.ParseResult {
	t.Helper()
	root := placeProviderFuzzInput(t, target, data)
	def, ok := parser.AgentByType(target.Agent)
	require.True(t, ok, "no agent %s", target.Agent)
	provider := target.NewFactory(def).NewProvider(parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "fuzz",
	})

	// Fuzzed cwd values are absolute paths on the host. Project discovery
	// would probe them for Git metadata and sibling repos, which reads
	// outside the fixture and makes timing depend on the machine.
	ctx, cancel := context.WithCancel(parser.WithoutFilesystemProjectDiscovery(t.Context()))
	defer cancel()
	type parsed struct {
		results []parser.ParseResult
		panic   any
		stack   []byte
	}
	done := make(chan parsed, 1)
	go func() {
		var out parsed
		defer func() {
			if out.panic = recover(); out.panic != nil {
				out.stack = debug.Stack()
			}
			done <- out
		}()
		out.results = discoverAndParse(ctx, provider)
	}()
	timer := time.NewTimer(providerFuzzDeadline)
	defer timer.Stop()
	select {
	case out := <-done:
		require.Nil(t, out.panic, "%s provider panicked:\n%s", target.Agent, out.stack)
		return out.results
	case <-timer.C:
		require.FailNow(t, "provider did not finish",
			"%s provider did not finish within %s", target.Agent, providerFuzzDeadline)
		return nil
	}
}

func discoverAndParse(ctx context.Context, provider parser.Provider) []parser.ParseResult {
	sources, err := provider.Discover(ctx)
	if err != nil {
		return nil
	}
	var results []parser.ParseResult
	for _, source := range sources {
		fingerprint, err := provider.Fingerprint(ctx, source)
		if err != nil {
			continue
		}
		outcome, err := provider.Parse(ctx, parser.ParseRequest{
			Source:      source,
			Fingerprint: fingerprint,
			Machine:     "fuzz",
			ForceParse:  true,
		})
		if err != nil {
			continue
		}
		for _, result := range outcome.Results {
			results = append(results, result.Result)
		}
	}
	return results
}

// parsedOutputBytes totals the variable-length data in a parse result:
// every string and byte slice, wherever it sits. Walking the value keeps
// new fields counted without updating a list.
func parsedOutputBytes(v reflect.Value, depth int) int {
	if depth > 32 || v.Type() == reflect.TypeFor[time.Time]() {
		// A time.Time points at its shared *Location, whose zone names
		// are not parser output.
		return 0
	}
	switch v.Kind() {
	case reflect.String:
		return v.Len()
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Len()
		}
		n := 0
		for i := range v.Len() {
			n += parsedOutputBytes(v.Index(i), depth+1)
		}
		return n
	case reflect.Array:
		n := 0
		for i := range v.Len() {
			n += parsedOutputBytes(v.Index(i), depth+1)
		}
		return n
	case reflect.Map:
		n := 0
		iter := v.MapRange()
		for iter.Next() {
			n += parsedOutputBytes(iter.Key(), depth+1)
			n += parsedOutputBytes(iter.Value(), depth+1)
		}
		return n
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return parsedOutputBytes(v.Elem(), depth+1)
	case reflect.Struct:
		n := 0
		for _, field := range v.Fields() {
			n += parsedOutputBytes(field, depth+1)
		}
		return n
	default:
		return 0
	}
}

// parsedResultText joins the text a reviewer would look for in a seed.
func parsedResultText(results []parser.ParseResult) string {
	var b strings.Builder
	for _, result := range results {
		b.WriteString(result.Session.FirstMessage)
		b.WriteByte('\n')
		for _, msg := range result.Messages {
			b.WriteString(msg.Content)
			b.WriteByte('\n')
			b.WriteString(msg.ThinkingText)
			b.WriteByte('\n')
			for _, call := range msg.ToolCalls {
				b.WriteString(call.InputJSON)
				b.WriteByte('\n')
			}
			for _, res := range msg.ToolResults {
				b.WriteString(res.ContentRaw)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// CheckSeeds parses each seed fixture unchanged and requires the
// literal it names, so every target starts from input the provider really
// parses.
func CheckSeeds(t *testing.T, targets ...Target) {
	t.Helper()
	isolateProviderFuzzHome(t)
	for _, target := range targets {
		for _, seed := range target.Seeds {
			t.Run(string(target.Agent)+"/"+seed.File, func(t *testing.T) {
				require.NotEmpty(t, seed.Want, "seed needs a literal to look for")
				data, err := os.ReadFile(filepath.Join("..", "testdata", seed.File))
				require.NoError(t, err)
				results := parseProviderFuzzInput(t, target, data)
				require.NotEmpty(t, results, "seed produced no sessions")
				assert.Contains(t, parsedResultText(results), seed.Want)
			})
		}
	}
}

const SessionID = "0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10"

// OpenDB creates a SQLite database at path with schema applied.
// The caller closes it before the provider reads the file.
func OpenDB(t *testing.T, path, schema string) *sql.DB {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db := OpenSQLiteFile(t, path)
	_, err := db.ExecContext(t.Context(), schema)
	require.NoError(t, err)
	return db
}

// OpenSQLiteFile opens a scratch database without a journal or
// fsync. Placement runs once per fuzz input, and synced writes made each
// placement take seconds.
func OpenSQLiteFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3",
		"file:"+parser.SqliteURIPath(path)+"?_journal_mode=OFF&_synchronous=OFF")
	require.NoError(t, err)
	return db
}
