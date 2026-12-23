package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIRecoveryUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
		hint string
	}{
		{"unknown flag", []string{"session", "list", "--bogus"}, 64, "agentsview session list --help"},
		{"missing id", []string{"session", "get"}, 64, "agentsview session get --help"},
		{"bad value", []string{"session", "list", "--limit", "abc"}, 65, "agentsview session list --help"},
		{"unknown nested command", []string{"session", "lisst"}, 64, "did you mean list?"},
		{"unknown root command", []string{"sessionn"}, 64, "did you mean session?"},
		{"missing required flag", []string{"import", "fixture.json"}, 64, "agentsview import --help"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, tc.code, reportCLIError(err, &stderr))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "fatal:")
			assert.Contains(t, stderr.String(), "\nhint:")
			assert.Contains(t, stderr.String(), tc.hint)
		})
	}
}

func TestCLIArgumentDiagnostics(t *testing.T) {
	isolateDirectCLISources(t)
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	for _, tc := range []struct {
		args    string
		code    int
		message string
	}{
		{"session search x --date 13/45", 65, "--date"},
		{"session search x --date-from 13/45", 65, "--date-from"},
		{"session search x --date-to 13/45", 65, "--date-to"},
		{"session search x --active-since 13/45", 65, "--active-since"},
		{"secrets list --date-from 13/45", 65, "--date-from"},
		{"secrets scan --date-to 13/45", 65, "--date-to"},
		{"session compactions --active-since 13/45", 65, "--active-since"},
		{"why --json", 64, "exactly one"},
		{"why a.go --commit abc1234 --json", 64, "exactly one"},
		{"export sessions --limit -1 --json", 65, "--limit"},
		{"export conversations changes --limit -1", 65, "--limit"},
		{"export hour 2026-13-01T00", 65, "invalid reporting hour"},
		{"export day 2026-13-01", 65, "invalid reporting date"},
		{"export digest --from bad --to 2026-01-01", 65, "--from"},
		{"export digest", 64, "--from and --to"},
		{"export digest --from 2026-01-02 --to 2026-01-01", 64, "must not be after"},
		{"export digest --from 2026-01-01 --to 2026-02-01", 65, "maximum is 31"},
		{"export day 2026-01-01 --schema-version 99", 65, "unsupported reporting schema"},
		{"export hour 2026-01-01-00 --schema-version 5 --bucket bad", 65, "invalid reporting bucket"},
		{"export conversations changes --checkpoint a --cursor b", 64, "mutually exclusive"},
		{"export conversations changes --repositories", 64, "--tool-summaries"},
		{"export conversations session example --repositories", 64, "--tool-summaries"},
		{"export conversations message example msg --database-id db", 64, "--revision"},
		{"export conversations message example msg --database-id db --revision rev --max-bytes 1", 65, "--max-bytes"},
		{"export conversations session example --max-bytes 1", 65, "--max-bytes"},
		{"export conversations session example --json", 64, "unknown flag"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(strings.Fields(tc.args), &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, tc.code, reportCLIError(err, &stderr))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), tc.message)
			if strings.HasSuffix(tc.args, "--json") {
				var diagnostic map[string]string
				require.NoError(t, json.Unmarshal(stderr.Bytes(), &diagnostic))
				assert.Equal(t, map[int]string{64: "usage", 65: "validation"}[tc.code], diagnostic["error"])
				assert.NotEmpty(t, diagnostic["hint"])
			}
		})
	}
}

func TestCLIRecoveryJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := executeCLIWithLegacyFlagCompat([]string{"session", "list", "--bogus", "--json"}, &stdout, &stderr)
	require.Error(t, err)
	reportCLIError(err, &stderr)
	assert.Empty(t, stdout.String())
	var diagnostic struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	}
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &diagnostic))
	assert.Equal(t, "usage", diagnostic.Error)
	assert.Contains(t, diagnostic.Message, "unknown flag")
	assert.Contains(t, diagnostic.Hint, "agentsview session list --help")
}

func TestCLIRecoveryValidationBeforeTransport(t *testing.T) {
	isolateDirectCLISources(t)
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	registerTestRuntime(t, dataDir, ts.URL, false)
	for _, args := range [][]string{{"session", "list"}, {"stats"}} {
		var stdout, stderr bytes.Buffer
		_ = executeCLIWithLegacyFlagCompat(args, &stdout, &stderr)
		assert.NotZero(t, requests.Load(), "fixture runtime must receive a valid %s request", strings.Join(args, " "))
		requests.Store(0)
	}
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"session", "list", "--sort", "bogus"}, "sort"},
		{[]string{"session", "list", "--since", "garbage"}, "since"},
		{[]string{"stats", "--since", "garbage"}, "since"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, 65, reportCLIError(err, &stderr))
			assert.Contains(t, err.Error(), tc.message)
			assert.Contains(t, stderr.String(), "\nhint:")
			assert.Empty(t, stdout.String())
			assert.Zero(t, requests.Load(), "invalid input must be rejected before any transport request")
		})
	}
}

func TestCLIRecoveryFlagConflicts(t *testing.T) {
	isolateDirectCLISources(t)
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"session", "list", "--server", "http://localhost:1", "--pg"}, "--server and --pg are mutually exclusive"},
		{[]string{"session", "list", "--since", "7d", "--active-since", "2026-01-01T00:00:00Z"}, "--since and --active-since are mutually exclusive"},
		{[]string{"session", "messages", "codex:fixture", "--before", "3"}, "--before/--after require --around"},
		{[]string{"session", "search", "pattern", "--regex", "--fts"}, "--regex, --fts, --semantic and --hybrid are mutually exclusive"},
		{[]string{"session", "search", "pattern", "--scope", "top"}, "--scope requires --semantic or --hybrid"},
		{[]string{"session", "watch", "codex:fixture", "--json"}, "streams NDJSON; --format/--json not supported"},
		{[]string{"session", "export", "codex:fixture", "--pg"}, "session export: local-only command; --pg not supported"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, 64, reportCLIError(err, &stderr))
			assert.Contains(t, err.Error(), tc.message)
			assert.Empty(t, stdout.String())
		})
	}
}

func TestCLIRecoveryConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		process bool
		json    bool
	}{
		{name: "session list", args: []string{"session", "list"}},
		{name: "projects JSON", args: []string{"projects", "--json"}, process: true, json: true},
		{name: "token-use", args: []string{"token-use", "codex:fixture"}, process: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := legacyRecoveryEnv(t)
			writeTestConfig(t, dataDir, "invalid = [")
			var stdout, stderr string
			var code int
			if tc.process {
				code, stdout, stderr = legacyRecoveryProcess(t, tc.args...)
			} else {
				var stdoutBuf, stderrBuf bytes.Buffer
				err := executeCLIWithLegacyFlagCompat(tc.args, &stdoutBuf, &stderrBuf)
				require.Error(t, err)
				code, stdout, stderr = reportCLIError(err, &stderrBuf), stdoutBuf.String(), stderrBuf.String()
			}
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "config.toml")
			assert.Contains(t, stderr, "TOML")
			if tc.json {
				var diagnostic map[string]string
				require.NoError(t, json.Unmarshal([]byte(stderr), &diagnostic), stderr)
				assert.Contains(t, diagnostic["hint"], "TOML")
			} else {
				assert.Contains(t, stderr, "\nhint:")
			}
		})
	}
}

func TestCLIRecoveryInvalidFormatRetainsJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		hint string
	}{
		{"session list", []string{"session", "list", "--format=json", "--format=bogus"}, "agentsview session list --help"},
		{"export sessions", []string{"export", "sessions", "--format=json", "--format=bogus"}, "agentsview export sessions --help"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, 65, reportCLIError(err, &stderr))
			assert.Empty(t, stdout.String())
			var diagnostic struct {
				Error   string `json:"error"`
				Message string `json:"message"`
				Hint    string `json:"hint"`
			}
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &diagnostic))
			assert.Equal(t, "validation", diagnostic.Error)
			assert.Contains(t, diagnostic.Message, "--format")
			assert.Contains(t, diagnostic.Hint, tc.hint)
		})
	}
}

func TestCLIInvalidSessionFilters(t *testing.T) {
	for _, args := range [][]string{
		{"secrets", "list", "--confidence", "defnite"},
		{"session", "list", "--outcome", "success"},
		{"session", "list", "--outcome", ","},
		{"session", "list", "--health-grade", " "},
		{"session", "list", "--outcome", "completed,failure"},
		{"session", "list", "--health-grade", "A,Z"},
		{"session", "list", "--date", "2026-12-41"},
		{"export", "sessions", "--outcome", "failure"},
		{"export", "sessions", "--outcome", ","},
		{"export", "sessions", "--health-grade", " "},
		{"export", "sessions", "--health-grade", "Z"},
		{"export", "sessions", "--date", "2026-12-41"},
		{"export", "sessions", "--date-from", "12/01/2026"},
		{"export", "sessions", "--date-to", "2026-02-29"},
		{"export", "sessions", "--active-since", "yesterday"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, 65, reportCLIError(err, &stderr))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), args[2])
		})
	}
}

func TestCLIPruneBeforeDiagnosticHint(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)

	for _, tc := range []struct {
		args  []string
		fatal string
	}{
		{[]string{"session", "prune", "--before", "30d", "--yes"}, `fatal: invalid --before "30d"`},
		{[]string{"prune", "--before", "30d", "--yes"}, `fatal: invalid --before "30d"`},
		{[]string{"session", "prune", "--before", "6/1/2025", "--dry-run"}, `fatal: invalid --before "6/1/2025"`},
		{[]string{"session", "prune", "--before", "2026-02-29"}, `fatal: invalid --before "2026-02-29"`},
		{[]string{"session", "prune", "--before", "", "--project", "scratch", "--yes"}, `fatal: invalid --before ""`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Equal(t, 65, reportCLIError(err, &stderr))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), tc.fatal)
			assert.Contains(t, stderr.String(), "hint: use a valid calendar date as YYYY-MM-DD")
			assert.NoFileExists(t, filepath.Join(dataDir, "sessions.db"))
		})
	}
}
