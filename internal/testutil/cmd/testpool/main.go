// Command testpool runs the tests of Go packages in a pool of processes and
// writes one go test JSON event stream, for use with gotestsum --raw-command.
//
// Tests that call t.Setenv or replace package variables cannot use t.Parallel,
// so go test runs them one at a time. testpool builds each package's test
// binary once, splits its tests into batches, and runs several batches at once.
// Each batch is its own process, so tests that change process state stay apart.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
)

// batchesPerWorker keeps batches small enough that one slow test does not hold
// back the tests that share its batch, and that a batch's names fit in a
// Windows command line.
const batchesPerWorker = 8

type options struct {
	run, skip *regexp.Regexp
	race      bool
	tags      string
	timeout   time.Duration
	workers   int
	shuffle   uint64
	packages  []string
}

// event holds the fields of a go test JSON event that testpool reads or writes.
// Events from the tests are forwarded unchanged. See go doc test2json.
type event struct {
	Time    time.Time `json:"Time"`
	Action  string    `json:"Action"`
	Package string    `json:"Package"`
	Test    string    `json:"Test,omitzero"`
	Elapsed float64   `json:"Elapsed,omitzero"`
	Output  string    `json:"Output,omitzero"`
}

type testPackage struct {
	ImportPath string
	Dir        string
	binary     string

	started time.Time
	pending int
	failed  bool
}

type batch struct {
	pkg   *testPackage
	tests []string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	o, err := parseOptions(os.Args[1:])
	if err == nil {
		err = run(ctx, o, os.Stdout, os.Stderr)
	}
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testpool:", err)
		os.Exit(1)
	}
}

func parseOptions(args []string) (options, error) {
	o := options{}
	flags := flag.NewFlagSet("testpool", flag.ContinueOnError)
	flags.Func("run", "Run top-level tests matching this regexp", func(pattern string) error {
		var err error
		o.run, err = regexp.Compile(pattern)
		return err
	})
	flags.Func("skip", "Skip top-level tests matching this regexp", func(pattern string) error {
		var err error
		o.skip, err = regexp.Compile(pattern)
		return err
	})
	flags.BoolVar(&o.race, "race", false, "Build the tests with the race detector")
	flags.StringVar(&o.tags, "tags", "", "Go build tags")
	flags.DurationVar(&o.timeout, "timeout", 20*time.Minute, "Time limit for each batch of tests")
	flags.IntVar(&o.workers, "p", runtime.GOMAXPROCS(0), "Number of test processes to run at once")
	flags.Uint64Var(&o.shuffle, "shuffle", rand.Uint64N(1<<62), "Seed for the test order")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	o.packages = flags.Args()
	if len(o.packages) == 0 {
		return o, errors.New("name at least one package")
	}
	if o.workers < 1 {
		return o, errors.New("-p must be positive")
	}
	return o, nil
}

func run(ctx context.Context, o options, stdout, stderr io.Writer) error {
	// Like go test, build where GOTMPDIR says: TMPDIR may not allow executables.
	work, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "testpool-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	env, err := testEnv(ctx)
	if err != nil {
		return err
	}
	packages, err := build(ctx, o, work, stderr)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "testpool: -shuffle=%d\n", o.shuffle)

	perPackage := make([][]batch, len(packages))
	for i, pkg := range packages {
		tests, err := listTests(ctx, o, pkg, env)
		if err != nil {
			return err
		}
		split := splitTests(tests, o.workers*batchesPerWorker, o.shuffle)
		pkg.pending = len(split)
		for _, names := range split {
			perPackage[i] = append(perPackage[i], batch{pkg: pkg, tests: names})
		}
	}

	out := &stream{writer: stdout}
	queue := make(chan batch)
	var workers sync.WaitGroup
	for range o.workers {
		workers.Go(func() {
			for b := range queue {
				out.finish(b.pkg, runBatch(ctx, o, b, env, out))
			}
		})
	}
	for _, b := range interleave(perPackage) {
		queue <- b
	}
	close(queue)
	workers.Wait()
	if out.err != nil {
		return out.err
	}
	for _, pkg := range packages {
		if pkg.failed {
			return errors.New("tests failed")
		}
	}
	return ctx.Err()
}

// testEnv matches the environment go test gives a test binary: the go command
// in PATH is the one that built the tests.
func testEnv(ctx context.Context) ([]string, error) {
	goroot, err := consolewindow.CommandContext(ctx, "go", "env", "GOROOT").Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOROOT: %w", err)
	}
	bin := filepath.Join(strings.TrimSpace(string(goroot)), "bin")
	return append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), nil
}

func build(ctx context.Context, o options, work string, stderr io.Writer) ([]*testPackage, error) {
	flags := []string{"-tags", o.tags}
	if o.race {
		flags = append(flags, "-race")
	}
	list := consolewindow.CommandContext(ctx, "go", append(append([]string{"list", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}{{len .XTestGoFiles}}\t{{join .Match \"\\t\"}}"}, flags...), o.packages...)...)
	list.Stderr = stderr
	listed, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	// go test leaves debug data out of the binaries it runs, but not with -c.
	args := append([]string{"test", "-c", "-ldflags=-s -w", "-o", work + string(filepath.Separator)}, flags...)
	compile := consolewindow.CommandContext(ctx, "go", append(args, o.packages...)...)
	compile.Stdout, compile.Stderr = stderr, stderr
	if err := compile.Run(); err != nil {
		return nil, fmt.Errorf("go test -c: %w", err)
	}
	var packages []*testPackage
	for line := range strings.Lines(string(listed)) {
		fields := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
		importPath, dir := fields[0], fields[1]
		named := slices.ContainsFunc(fields[3:], func(arg string) bool { return !strings.Contains(arg, "...") })
		if fields[2] == "00" && !named {
			continue // a pattern also matches packages that hold only test fixtures
		}
		name := filepath.Base(filepath.FromSlash(importPath)) + ".test"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		pkg := &testPackage{ImportPath: importPath, Dir: dir, binary: filepath.Join(work, name)}
		if _, err := os.Stat(pkg.binary); err != nil {
			return nil, fmt.Errorf("%s has no tests: %w", importPath, err)
		}
		packages = append(packages, pkg)
	}
	return packages, nil
}

var topLevelTest = regexp.MustCompile(`^(Test|Example|Fuzz)`)

func listTests(ctx context.Context, o options, pkg *testPackage, env []string) ([]string, error) {
	cmd := consolewindow.CommandContext(ctx, pkg.binary, "-test.list="+topLevelTest.String())
	cmd.Dir, cmd.Env = pkg.Dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list tests in %s: %w\n%s", pkg.ImportPath, err, stderr.String())
	}
	var tests []string
	for line := range strings.Lines(string(output)) {
		name := strings.TrimSpace(line)
		if !topLevelTest.MatchString(name) {
			continue
		}
		tests = append(tests, name)
	}
	if len(tests) == 0 {
		return nil, fmt.Errorf("%s lists no tests", pkg.ImportPath)
	}
	return slices.DeleteFunc(tests, func(name string) bool {
		return (o.run != nil && !o.run.MatchString(name)) || (o.skip != nil && o.skip.MatchString(name))
	}), nil
}

// splitTests deals the tests into at most count batches in seeded random order,
// so tests that depend on their neighbors fail in some run.
func splitTests(tests []string, count int, seed uint64) [][]string {
	order := slices.Clone(tests)
	random := rand.New(rand.NewPCG(seed, 0))
	random.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	batches := make([][]string, min(count, len(order)))
	for i, name := range order {
		batches[i%len(batches)] = append(batches[i%len(batches)], name)
	}
	return batches
}

// interleave takes one batch from each package in turn, so batches that compute
// run beside batches that wait.
func interleave(perPackage [][]batch) []batch {
	var order []batch
	for i := 0; ; i++ {
		taken := false
		for _, batches := range perPackage {
			if i < len(batches) {
				order = append(order, batches[i])
				taken = true
			}
		}
		if !taken {
			return order
		}
	}
}

// runBatch runs one batch and reports whether every test in it ran and passed.
func runBatch(ctx context.Context, o options, b batch, env []string, out *stream) error {
	// The binary's arguments use the -flag=value form, as go test's do, because
	// tests that read os.Args would take a separate value as an argument.
	cmd := consolewindow.CommandContext(
		ctx, "go", "tool", "test2json", "-t", "-p", b.pkg.ImportPath, b.pkg.binary,
		"-test.v=test2json", "-test.paniconexit0", "-test.timeout="+o.timeout.String(),
		fmt.Sprintf("-test.shuffle=%d", o.shuffle),
		"-test.run=^("+strings.Join(b.tests, "|")+")$",
	)
	cmd.Dir, cmd.Env = b.pkg.Dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ran := map[string]bool{}
	readErr := out.copy(pipe, b.pkg, ran)
	if readErr != nil {
		// Drain the pipe so the process can exit.
		_, _ = io.Copy(io.Discard, pipe)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w\n%s", err, stderr.String())
	}
	if readErr != nil {
		return readErr
	}
	for _, name := range b.tests {
		if !ran[name] {
			return fmt.Errorf("%s did not run", name)
		}
	}
	return nil
}

// stream merges the batches' events into one stream in which each package
// starts once and ends once.
type stream struct {
	mu     sync.Mutex
	writer io.Writer
	err    error
}

func (s *stream) write(e event) {
	line, err := json.Marshal(e)
	if err != nil {
		s.err = err
		return
	}
	s.writeLine(append(line, '\n'))
}

func (s *stream) writeLine(line []byte) {
	if s.err == nil {
		_, s.err = s.writer.Write(line)
	}
}

// copy forwards test events and records the top-level tests that finished.
func (s *stream) copy(events io.Reader, pkg *testPackage, ran map[string]bool) error {
	reader := bufio.NewReader(events)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var e event
			if err := json.Unmarshal(line, &e); err != nil {
				return fmt.Errorf("read test event: %w", err)
			}
			s.forward(line, e, pkg, ran)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *stream) forward(line []byte, e event, pkg *testPackage, ran map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch e.Action {
	case "start":
		if !pkg.started.IsZero() {
			return
		}
		pkg.started = time.Now()
	case "pass", "fail", "skip":
		if e.Test == "" {
			// finish reports the package result after its last batch.
			return
		}
		ran[e.Test] = true
	}
	s.writeLine(line)
}

func (s *stream) finish(pkg *testPackage, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		pkg.failed = true
		s.write(event{Time: time.Now(), Action: "output", Package: pkg.ImportPath, Output: "testpool: " + err.Error() + "\n"})
	}
	pkg.pending--
	if pkg.pending > 0 {
		return
	}
	action := "pass"
	if pkg.failed {
		action = "fail"
	}
	s.write(event{Time: time.Now(), Action: action, Package: pkg.ImportPath, Elapsed: time.Since(pkg.started).Seconds()})
}
