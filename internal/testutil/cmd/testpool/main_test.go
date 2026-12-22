package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runFixture runs testpool on a module whose one package holds source.
func runFixture(t *testing.T, source string) ([]event, error) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fixture\n\ngo 1.27\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture_test.go"), []byte(source), 0o600))
	t.Chdir(dir)
	o, err := parseOptions([]string{"-p", "2", "-shuffle", "7", "-timeout", "1m", "."})
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	runErr := run(t.Context(), o, &stdout, &stderr)
	var events []event
	for line := range strings.Lines(stdout.String()) {
		var e event
		require.NoError(t, json.Unmarshal([]byte(line), &e), line)
		events = append(events, e)
	}
	return events, runErr
}

func actions(events []event, test string) []string {
	var found []string
	for _, e := range events {
		if e.Test == test && e.Action != "output" {
			found = append(found, e.Action)
		}
	}
	return found
}

func TestPoolRunsEveryTestInSeparateBatches(t *testing.T) {
	var source strings.Builder
	source.WriteString("package fixture\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc FuzzSeeds(f *testing.F) { f.Add(1); f.Fuzz(func(*testing.T, int) {}) }\n")
	names := []string{"FuzzSeeds"}
	for suffix := range strings.SplitSeq("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "") {
		names = append(names, "Test"+suffix)
		source.WriteString("\nfunc Test" + suffix + "(t *testing.T) {\n\tif len(os.Args) == 0 || os.Args[len(os.Args)-1][0] != '-' {\n\t\tt.Fatal(os.Args)\n\t}\n\tt.Setenv(\"FIXTURE\", t.Name())\n}\n")
	}
	events, err := runFixture(t, source.String())
	require.NoError(t, err)
	for _, name := range names {
		assert.Equal(t, []string{"run", "pass"}, actions(events, name), name)
	}
	assert.Equal(t, []string{"start", "pass"}, actions(events, ""))
	assert.Equal(t, "pass", events[len(events)-1].Action)
}

func TestPoolReportsFailures(t *testing.T) {
	for name, body := range map[string]string{
		"failed test":           `t.Error("broken")`,
		"panic":                 `panic("broken")`,
		"exit before finishing": `os.Exit(0)`,
	} {
		t.Run(name, func(t *testing.T) {
			events, err := runFixture(t, "package fixture\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nvar _ = os.Exit\n\nfunc TestBroken(t *testing.T) { "+body+" }\n\nfunc TestFine(t *testing.T) {}\n")
			require.Error(t, err)
			assert.Equal(t, []string{"run", "pass"}, actions(events, "TestFine"))
			assert.Equal(t, []string{"start", "fail"}, actions(events, ""))
		})
	}
}
