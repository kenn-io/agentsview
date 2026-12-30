package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runFixture runs testpool on a module whose one package holds source.
func runFixture(t *testing.T, source string) ([]event, error) {
	t.Helper()
	return runPackages(t, map[string]string{".": source})
}

// runPackages runs testpool on a module with one package for each directory.
func runPackages(t *testing.T, sources map[string]string, flags ...string) ([]event, error) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fixture\n\ngo 1.27\n"), 0o600))
	args := []string{"-p", "2", "-shuffle", "7", "-timeout", "1m"}
	args = append(args, flags...)
	for name, source := range sources {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, name), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name, "fixture_test.go"), []byte(source), 0o600))
		args = append(args, "./"+name)
	}
	t.Chdir(dir)
	o, err := parseOptions(args)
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

func TestPoolFiltersTopLevelTests(t *testing.T) {
	events, err := runPackages(t, map[string]string{
		"usage": `package fixture
import "testing"
func TestUsage(t *testing.T) { t.Run("detail", func(t *testing.T) {}) }
`,
		"slow": `package fixture
import "testing"
func TestUsageSlow(t *testing.T) {}
`,
		"other": `package fixture
import "testing"
func TestOther(t *testing.T) {}
`,
	}, "-run", "^TestUsage", "-skip", "Slow$")
	require.NoError(t, err)
	assert.Equal(t, []string{"run", "pass"}, actions(events, "TestUsage/detail"))
	assert.Empty(t, actions(events, "TestUsageSlow"))
	assert.Empty(t, actions(events, "TestOther"))
}

func TestPoolRejectsEmptyTestList(t *testing.T) {
	_, err := runPackages(t, map[string]string{".": "package fixture\n"}, "-run", "^TestUsage")
	require.ErrorContains(t, err, "lists no tests")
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

// The two tests finish only if each sees the other's process while both run.
func TestPoolRunsBatchesAtTheSameTime(t *testing.T) {
	t.Setenv("RENDEZVOUS", t.TempDir())
	events, err := runFixture(t, `package fixture

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func meet(t *testing.T, self, other string) {
	dir := os.Getenv("RENDEZVOUS")
	if err := os.Mkdir(filepath.Join(dir, self+strconv.Itoa(os.Getpid())), 0o700); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		found, _ := filepath.Glob(filepath.Join(dir, other+"*"))
		if len(found) == 1 {
			if filepath.Base(found[0]) == other+strconv.Itoa(os.Getpid()) {
				t.Fatal("both tests ran in one process")
			}
			return
		}
	}
	t.Fatal(other + " did not run at the same time")
}

func TestLeft(t *testing.T)  { meet(t, "left", "right") }
func TestRight(t *testing.T) { meet(t, "right", "left") }
`)
	require.NoError(t, err)
	assert.Equal(t, []string{"run", "pass"}, actions(events, "TestLeft"))
	assert.Equal(t, []string{"run", "pass"}, actions(events, "TestRight"))
}

func TestPoolFailsWhenABatchSkipsItsTests(t *testing.T) {
	events, err := runFixture(t, `package fixture

import (
	"flag"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if flag.Lookup("test.list").Value.String() == "" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestNeverRuns(t *testing.T) {}
`)
	require.Error(t, err)
	assert.Equal(t, "fail", events[len(events)-1].Action)
	assert.Contains(t, events[len(events)-2].Output, "TestNeverRuns did not run")
}

func TestPoolReportsWhyListingFailed(t *testing.T) {
	_, err := runFixture(t, "package fixture\n\nimport \"testing\"\n\nfunc init() { panic(\"broken init\") }\n\nfunc TestFine(t *testing.T) {}\n")
	require.ErrorContains(t, err, "broken init")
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

func TestPoolKeepsPackagesApart(t *testing.T) {
	const source = "package fixture\n\nimport \"testing\"\n\nfunc TestShared(t *testing.T) { %s }\n\nfunc TestOther(t *testing.T) {}\n"
	events, err := runPackages(t, map[string]string{
		"good": fmt.Sprintf(source, ""),
		"bad":  fmt.Sprintf(source, `t.Error("broken")`),
	})
	require.Error(t, err)
	byPackage := map[string][]event{}
	for _, e := range events {
		byPackage[e.Package] = append(byPackage[e.Package], e)
	}
	require.Len(t, byPackage, 2)
	for name, result := range map[string]string{"good": "pass", "bad": "fail"} {
		own := byPackage["example.com/fixture/"+name]
		assert.Equal(t, []string{"start", result}, actions(own, ""), name)
		assert.Equal(t, []string{"run", result}, actions(own, "TestShared"), name)
		assert.Equal(t, []string{"run", "pass"}, actions(own, "TestOther"), name)
	}
}

func TestPoolPatternSkipsPackagesWithoutTests(t *testing.T) {
	dir := t.TempDir()
	for path, source := range map[string]string{
		"go.mod":                "module example.com/fixture\n\ngo 1.27\n",
		"tests/fixture_test.go": "package tests\n\nimport \"testing\"\n\nfunc TestFine(t *testing.T) {}\n",
		"helpers/helpers.go":    "package helpers\n",
	} {
		file := filepath.Join(dir, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(source), 0o644))
	}
	t.Chdir(dir)
	pool, err := parseOptions([]string{"-p", "1", "./..."})
	require.NoError(t, err)
	var out, stderr bytes.Buffer
	require.NoError(t, run(t.Context(), pool, &out, &stderr), stderr.String())
	assert.Contains(t, out.String(), "TestFine")
	assert.NotContains(t, out.String(), "helpers")

	pool.packages = []string{"./tests", "./.../helpers"}
	require.NoError(t, run(t.Context(), pool, &out, &stderr), stderr.String())

	for _, named := range [][]string{{"./helpers"}, {"./tests/...", "./helpers"}} {
		pool.packages = named
		require.ErrorContains(t, run(t.Context(), pool, &out, &stderr), "has no tests", "%v", named)
	}
}

func TestInterleaveAlternatesPackages(t *testing.T) {
	t.Parallel()
	slow, fast := &testPackage{ImportPath: "slow"}, &testPackage{ImportPath: "fast"}
	order := interleave([][]batch{
		{{pkg: slow, tests: []string{"1"}}, {pkg: slow, tests: []string{"2"}}, {pkg: slow, tests: []string{"3"}}},
		{{pkg: fast, tests: []string{"1"}}},
	})
	var got []string
	for _, b := range order {
		got = append(got, b.pkg.ImportPath+b.tests[0])
	}
	assert.Equal(t, []string{"slow1", "fast1", "slow2", "slow3"}, got)
}

func TestParseOptionsChoosesWorkers(t *testing.T) {
	previous := runtime.GOMAXPROCS(3)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		// More processes than CPUs made CI slower and tests miss their deadlines.
		{"default", nil, 3},
		{"race", []string{"-race"}, 3},
		{"explicit", []string{"-p", "5"}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parseOptions(append(tc.args, "./a"))
			require.NoError(t, err)
			assert.Equal(t, tc.want, o.workers)
		})
	}
	for _, invalid := range []string{"0", "-1"} {
		_, err := parseOptions([]string{"-p", invalid, "./a"})
		require.Error(t, err)
	}
}
