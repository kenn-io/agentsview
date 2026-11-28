package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeGhStub drops a shell script named "gh" into dir that picks its canned
// response based on whether the args mention `created:` (opened query) or
// `merged:` (merged query). Returns the stub's directory so callers can
// prepend it to PATH. Tests are skipped cleanly on Windows (no /bin/sh) and
// when `sh` isn't on PATH.
func writeGhStub(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock unsupported on windows")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("sh not available on PATH: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "gh")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o755), "write gh stub")
	// On some filesystems WriteFile's mode is masked; ensure +x explicitly.
	require.NoError(t, os.Chmod(path, 0o755), "chmod gh stub")
	return dir
}

// prependPath puts dir at the front of PATH for the duration of the test.
func prependPath(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestAggregatePRs_CountsBothQueries(t *testing.T) {
	stub := `#!/bin/sh
case "$*" in
    *created:*) echo '[{"state":"OPEN"},{"state":"MERGED"},{"state":"OPEN"}]' ;;
    *merged:*)  echo '[{"state":"MERGED"},{"state":"MERGED"}]' ;;
    *)          echo '[]' ;;
esac
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	got, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"fake-token",
	)
	require.NoError(t, err, "AggregatePRs")
	require.NotNil(t, got, "AggregatePRs returned nil result with non-empty token")
	want := PRResult{Opened: 3, Merged: 2}
	assert.Equal(t, want, *got, "AggregatePRs")
}

func TestAggregatePRs_EmptyTokenShortCircuits(t *testing.T) {
	// Install a stub that would fail if invoked, to prove we never exec it.
	stub := `#!/bin/sh
echo "stub must not run" >&2
exit 97
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	got, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"",
	)
	require.NoError(t, err, "AggregatePRs (empty token)")
	assert.Nil(t, got, "AggregatePRs (empty token)")
}

func TestAggregatePRs_ExecFailurePropagates(t *testing.T) {
	stub := `#!/bin/sh
echo "boom" >&2
exit 1
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	_, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"fake-token",
	)
	require.Error(t, err, "AggregatePRs expected error from failing gh")
}

func TestAggregatePRs_EmptyArrayCountsZero(t *testing.T) {
	stub := `#!/bin/sh
echo '[]'
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	got, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"fake-token",
	)
	require.NoError(t, err, "AggregatePRs")
	require.NotNil(t, got, "AggregatePRs returned nil with non-empty token")
	want := PRResult{Opened: 0, Merged: 0}
	assert.Equal(t, want, *got, "AggregatePRs")
}

func TestAggregatePRs_BadJSONIsError(t *testing.T) {
	stub := `#!/bin/sh
echo 'not json at all'
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	_, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"fake-token",
	)
	require.Error(t, err, "AggregatePRs expected parse error")
}

func TestAggregatePRs_InjectsGHTokenIntoEnv(t *testing.T) {
	// Stub writes GH_TOKEN to a side-channel file so we can verify it was
	// injected into the exec environment (and not leaked via argv, which
	// this test doesn't check directly but the implementation doesn't
	// construct argv with the token).
	sideChannel := filepath.Join(t.TempDir(), "token.txt")
	stub := `#!/bin/sh
printf '%s' "$GH_TOKEN" > ` + sideChannel + `
echo '[]'
`
	dir := writeGhStub(t, stub)
	prependPath(t, dir)

	_, err := AggregatePRs(
		t.Context(),
		t.TempDir(),
		"2026-01-01", "2026-02-01",
		"injected-token-123",
	)
	require.NoError(t, err, "AggregatePRs")
	got, err := os.ReadFile(sideChannel)
	require.NoError(t, err, "read side channel")
	assert.Equal(t, "injected-token-123", string(got), "GH_TOKEN in env")
}

func TestHeadBranchPRsFork(t *testing.T) {
	dir := writeGhStub(t, `#!/bin/sh
case "$*" in
 *"--slurp"*) echo "unknown flag: --slurp" >&2; exit 1 ;;
 *"--hostname github.com"*) ;;
 *) echo "missing hostname" >&2; exit 1 ;;
esac
case "$*" in
 *"/issues/"*) printf '%s\n%s\n' '[{"event":"reopened","created_at":"2026-03-01T00:00:00Z"}]' '[{"event":"closed","created_at":"2026-02-01T00:00:00Z"}]' ;;
 *repos/example/fork/pulls*) printf '%s\n%s\n' '[{"html_url":"https://github.com/example/fork/pull/1","number":1,"created_at":"2026-01-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/fork"}}}]' '[{"html_url":"https://github.com/example/fork/pull/9","number":9,"created_at":"2026-01-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/other"}}}]' ;;
 *repos/upstream/project/pulls*) printf '%s\n%s\n' '[]' '[{"html_url":"https://github.com/upstream/project/pull/2","number":2,"created_at":"2026-01-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/fork"}}}]' ;;
 *) echo '{"full_name":"example/fork","parent":{"full_name":"upstream/project"}}' ;;
esac
`)
	prependPath(t, dir)
	t.Setenv("GH_HOST", "example.org")
	got, err := HeadBranchPRs(t.Context(), "github.com", "example/fork", "feature", "token", []time.Time{time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "upstream/project", got[1].Repository)
	for _, tt := range []struct {
		at   string
		want bool
	}{{"2026-01-15T00:00:00Z", true}, {"2026-02-15T00:00:00Z", false}, {"2026-03-15T00:00:00Z", true}} {
		at, err := time.Parse(time.RFC3339, tt.at)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got[0].OpenAt(at))
	}
}

func TestHeadBranchPRs404Retries(t *testing.T) {
	for _, stage := range []string{"repo", "pulls", "events"} {
		t.Run(stage, func(t *testing.T) {
			dir := writeGhStub(t, `#!/bin/sh
case "$*" in
 *"/issues/"*) case "$FAIL_STAGE" in events) echo 'HTTP 404: Not Found' >&2; exit 1 ;; *) echo '[]' ;; esac ;;
 *"/pulls"*) case "$FAIL_STAGE" in pulls) echo 'HTTP 404: Not Found' >&2; exit 1 ;; *) echo '[{"html_url":"https://github.com/example/project/pull/1","number":1,"created_at":"2026-01-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/project"}}}]' ;; esac ;;
 *) case "$FAIL_STAGE" in repo) echo 'HTTP 404: Not Found' >&2; exit 1 ;; *) echo '{"full_name":"example/project"}' ;; esac ;;
esac
`)
			prependPath(t, dir)
			t.Setenv("FAIL_STAGE", stage)
			_, err := HeadBranchPRs(t.Context(), "github.com", "example/project", "feature", "token", []time.Time{time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)})
			require.ErrorContains(t, err, "HTTP 404")
		})
	}
}

func TestHeadBranchPRsRejectsEmptyResponse(t *testing.T) {
	dir := writeGhStub(t, "#!/bin/sh\nexit 0\n")
	prependPath(t, dir)
	_, err := HeadBranchPRs(t.Context(), "github.com", "example/project", "feature", "token", []time.Time{time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)})
	require.Error(t, err)
}

func TestHeadBranchPRsSkipsUnrelatedTimelines(t *testing.T) {
	var prs []string
	for i := 1; i <= 100; i++ {
		prs = append(prs, fmt.Sprintf(`{"html_url":"https://github.com/example/project/pull/%d","number":%d,"created_at":"2025-01-01T00:00:00Z","state":"closed","closed_at":"2025-06-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/project"}}}`, i, i))
	}
	prs = append(prs, `{"html_url":"https://github.com/example/project/pull/101","number":101,"created_at":"2025-01-01T00:00:00Z","state":"open","closed_at":null,"head":{"ref":"feature","repo":{"full_name":"example/project"}}}`)
	pulls := filepath.Join(t.TempDir(), "pulls.json")
	log := filepath.Join(t.TempDir(), "events")
	require.NoError(t, os.WriteFile(pulls, []byte("["+strings.Join(prs, ",")+"]"), 0o600))
	dir := writeGhStub(t, `#!/bin/sh
case "$*" in
 *"/issues/"*) printf x >> "$EVENT_LOG"; echo '[{"event":"closed","created_at":"2026-02-01T00:00:00Z"},{"event":"reopened","created_at":"2026-03-01T00:00:00Z"}]' ;;
 *"/pulls"*) cat "$PULLS_FILE" ;;
 *) echo '{"full_name":"example/project"}' ;;
esac
`)
	prependPath(t, dir)
	t.Setenv("EVENT_LOG", log)
	t.Setenv("PULLS_FILE", pulls)
	calls := []time.Time{time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)}
	got, err := HeadBranchPRs(t.Context(), "github.com", "example/project", "feature", "token", calls)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 101, got[0].Number)
	assert.True(t, got[0].OpenAt(calls[0]))
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, "x", string(data))
}

func TestDecodePages(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		want        [][]int
		wantError   bool
	}{
		{"pages", "[1,2]\n[3]", [][]int{{1, 2}, {3}}, false},
		{"empty page", "[]", [][]int{{}}, false},
		{"empty response", "", nil, true},
		{"null page", "null", nil, true},
		{"malformed later page", "[1]\n[", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got [][]int
			err := decodePages([]byte(tt.input), &got)
			if tt.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
