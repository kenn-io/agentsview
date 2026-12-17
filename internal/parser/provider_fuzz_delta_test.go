package parser

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzProviderDelta fuzzes the untrusted input the Delta provider really
// decodes: the JSONL transcript replay that `delta thread watch` streams. The
// store itself is a CRDT the Go code never parses; membership and summary
// projections come from fixed stand-in responses so discovery and freshness
// resolve, and the fuzz input lands in the watch replay of the one thread.
func init() {
	registerProviderFuzzTarget(providerFuzzTarget{
		agent: AgentDelta,
		place: placeDeltaFuzzInput,
		seeds: []providerFuzzSeed{
			{file: "delta/watch_messages.jsonl", want: "split the work"},
			{file: "delta/watch_tool_call.jsonl", want: "worker"},
		},
	})
}

func FuzzProviderDelta(f *testing.F) { fuzzProvider(f, AgentDelta) }

func placeDeltaFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake delta CLI is a POSIX shell script")
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(root, deltaCurrentUserFile), []byte("user_fuzz\n"), 0o644,
	))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "user_fuzz"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "user_fuzz", deltaStoreDBName), []byte("store"), 0o644,
	))
	fixtures := filepath.Join(root, "fixtures")
	require.NoError(t, os.MkdirAll(fixtures, 0o755))
	for name, body := range map[string]string{
		"list.json":      `[{"id":"t1","name":"Fuzz thread","created_at_utc":"2026-12-16 10:00:00 UTC"}]`,
		"show-t1.json":   `[{"id":"t1","name":"Fuzz thread","messages":[{"number":1,"role":"user","created_at_utc":"2026-12-16T10:00:01.000Z","start_byte":0,"end_byte":3}]}]`,
		"tree.json":      `{"root_id":"t1","root_name":"Fuzz thread","threads":[],"next_cursor":null}`,
		"watch-t1.jsonl": string(data),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(fixtures, name), []byte(body), 0o644))
	}
	script := filepath.Join(root, "delta")
	const body = `#!/bin/sh
set -e
dir="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)/fixtures"
if [ "$1" = "--database-dir" ]; then
	shift 2
fi
if [ "$1" != "thread" ]; then
	exit 2
fi
shift
id=""
prev=""
for arg in "$@"; do
	if [ "$prev" = "--" ]; then id="$arg"; fi
	prev="$arg"
done
case "$1" in
list) cat "$dir/list.json" ;;
search) printf '{"hits":[]}' ;;
tree) cat "$dir/tree.json" ;;
show) cat "$dir/show-$id.json" ;;
watch)
	cat "$dir/watch-$id.jsonl"
	printf '\n{"type":"live"}\n'
	;;
*) exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	t.Setenv(DeltaCLIEnvVar, script)
}
