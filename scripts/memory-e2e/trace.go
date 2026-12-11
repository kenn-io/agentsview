package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
)

// tracedSyscalls are the calls through which a process can take bytes out of
// a file: plain reads, vector reads, in-kernel copies, and read mappings;
// io_uring submissions, whose reads strace can't show; and clones, which tie
// a thread to its process.
const tracedSyscalls = "read,pread64,readv,preadv,preadv2,mmap,sendfile,copy_file_range,splice,io_uring_enter,clone,clone3"

// ownProcessName is the process name of the build under test, which the
// scratch bin directory gives every build, so its reads are AgentsView's own.
const ownProcessName = "agentsview"

// traceArgs wraps argv in strace so every descendant's file reads land in
// log with resolved paths, thread names, and no file contents.
func traceArgs(log string, argv []string) []string {
	return append([]string{
		"strace", "-f", "--seccomp-bpf", "-qq", "-Y", "-yy", "-s0",
		"-o", log, "-e", "trace=" + tracedSyscalls, "--",
	}, argv...)
}

// protectedPaths lists the files a direct read would take session data
// from: every source file and session database the build indexed, as its
// sessions.db records them, the transcript companions each provider reads
// beside them, their SQLite sidecars, and the build's own database. Paths
// are resolved through symlinks so they match the kernel paths strace
// prints. An index with no session file is an error, since every run would
// then look read-free.
func protectedPaths(ctx context.Context, dbPath string) ([]string, error) {
	conn, err := sql.Open("sqlite3", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `
		SELECT agent, file_path FROM sessions WHERE COALESCE(file_path, '') != ''
		UNION ALL
		SELECT ?, file_path FROM claude_subagent_sources`, string(parser.AgentClaude))
	if err != nil {
		return nil, fmt.Errorf("memory-e2e compare: read indexed sources: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return
		}
		if path = resolvePath(path); !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	for rows.Next() {
		var agent, stored string
		if err := rows.Scan(&agent, &stored); err != nil {
			return nil, err
		}
		for _, path := range sourceFiles(parser.AgentType(agent), stored) {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				add(path + suffix)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("memory-e2e compare: the build indexed no session files from --archive")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		out = append(out, filepath.Join(resolvePath(filepath.Dir(dbPath)), filepath.Base(dbPath)+suffix))
	}
	return out, nil
}

// sourceFiles maps one stored source path to the files it reads: the path
// itself when it is a file, else the container of a virtual source such as
// a database row (<db>#<id>), plus the provider's transcript companions.
// Checking the literal path first keeps a '#' in a real directory or file
// name intact.
func sourceFiles(agent parser.AgentType, stored string) []string {
	if _, err := os.Stat(stored); err != nil {
		if container, _, ok := parser.ParseVirtualSourcePath(stored); ok {
			return []string{container}
		}
	}
	return append([]string{stored}, parser.SourceCompanionPaths(agent, stored)...)
}

func resolvePath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

var (
	traceLinePattern = regexp.MustCompile(`^(\d+)<(.*?)> (.*)$`)
	resumedPattern   = regexp.MustCompile(`^<\.\.\. (\w+) resumed>(.*)$`)
	fdArgPattern     = regexp.MustCompile(`^-?\d+<(.*?)>(?:, |\)|$)`)
)

// errUnparsed marks a traced call whose arguments or result can't be read.
var errUnparsed = errors.New("unparsed call")

// directRead reports whether a traced process other than AgentsView took
// bytes from a protected path. It returns an error when the log can't show
// that: an unreadable log, a line naming a protected path that doesn't
// parse, or a process that submitted io_uring entries and read no file with
// an ordinary read call afterward, so its file reads may go through the ring.
// Node submits a few io_uring entries at startup (libuv batches epoll
// changes) while its file reads still show as read calls.
func directRead(log io.Reader, protected []string) (bool, error) {
	pending := map[string]string{}
	threadOf := map[string]string{}
	firstSubmit := map[string]int{}
	submitter := map[string]string{}
	lastRead := map[string]int{}
	scanner := bufio.NewScanner(log)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for line := 1; scanner.Scan(); line++ {
		match := traceLinePattern.FindStringSubmatch(scanner.Text())
		if match == nil {
			continue
		}
		pid, comm, call := match[1], match[2], match[3]
		if head, ok := strings.CutSuffix(call, " <unfinished ...>"); ok {
			pending[pid] = head
			continue
		}
		if resumed := resumedPattern.FindStringSubmatch(call); resumed != nil {
			head, ok := pending[pid]
			delete(pending, pid)
			if !ok || !strings.HasPrefix(head, resumed[1]+"(") {
				continue
			}
			call = head + resumed[2]
		}
		if comm == ownProcessName || strings.HasPrefix(call, "+++ ") || strings.HasPrefix(call, "--- ") {
			continue
		}
		if strings.HasPrefix(call, "clone") {
			if child := cloneChild(call); child != "" && strings.Contains(call, "CLONE_THREAD") {
				threadOf[child] = pid
			}
			continue
		}
		path, err := consumedPath(call)
		switch {
		case errors.Is(err, errUringSubmit):
			if _, ok := firstSubmit[pid]; !ok {
				firstSubmit[pid], submitter[pid] = line, comm
			}
		case err != nil:
			if mentionsProtected(call, protected) {
				return false, fmt.Errorf("unparsed line for a protected path: %s", call)
			}
		case path != "" && isProtected(path, protected):
			return true, nil
		case isFileRead(call, path):
			lastRead[pid] = line
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	process := func(tid string) string {
		for seen := 0; threadOf[tid] != "" && seen < len(threadOf); seen++ {
			tid = threadOf[tid]
		}
		return tid
	}
	readUntil := map[string]int{}
	for tid, line := range lastRead {
		readUntil[process(tid)] = max(readUntil[process(tid)], line)
	}
	for tid, line := range firstSubmit {
		if readUntil[process(tid)] < line {
			return false, fmt.Errorf("%s submitted io_uring entries and read no file with read calls afterward", submitter[tid])
		}
	}
	return false, nil
}

// isFileRead reports whether a call that took bytes from path was an
// ordinary read of a file, rather than a mapping or a kernel pseudo-file.
func isFileRead(call, path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(call, "mmap(") &&
		!strings.HasPrefix(path, "/proc/") && !strings.HasPrefix(path, "/sys/") && !strings.HasPrefix(path, "/dev/")
}

// cloneChild returns the thread or process ID a completed clone returned.
func cloneChild(call string) string {
	_, result, ok := strings.CutLast(call, ") = ")
	if !ok {
		return ""
	}
	end := strings.IndexFunc(result, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(result)
	}
	return result[:end]
}

var errUringSubmit = errors.New("io_uring submission")

// consumedPath returns the path of the input descriptor of a completed call
// that took bytes from it, or "" when the call took none.
func consumedPath(call string) (string, error) {
	name, rest, ok := strings.Cut(call, "(")
	if !ok {
		return "", errUnparsed
	}
	args, result, ok := strings.CutLast(rest, ") = ")
	if !ok {
		return "", errUnparsed
	}
	ret, _, _ := strings.Cut(result, " ")
	switch name {
	case "read", "pread64", "readv", "preadv", "preadv2", "splice", "copy_file_range":
	case "io_uring_enter":
		if n, err := strconv.ParseInt(ret, 10, 64); err == nil && n > 0 {
			return "", errUringSubmit
		}
		return "", nil
	case "sendfile":
		_, second, found := strings.Cut(args, ">, ")
		if !found {
			return "", errUnparsed
		}
		args = second
	case "mmap":
		fields := strings.SplitN(args, ", ", 5)
		if len(fields) < 5 {
			return "", errUnparsed
		}
		if !strings.Contains(fields[2], "PROT_READ") || !strings.HasPrefix(ret, "0x") {
			return "", nil
		}
		args = fields[4]
	default:
		return "", errUnparsed
	}
	if name != "mmap" {
		n, err := strconv.ParseInt(ret, 10, 64)
		if err != nil {
			return "", errUnparsed
		}
		if n <= 0 {
			return "", nil
		}
	}
	fd := fdArgPattern.FindStringSubmatch(args)
	if fd == nil {
		if strings.HasPrefix(args, "-1,") {
			return "", nil
		}
		return "", errUnparsed
	}
	return strings.TrimSuffix(fd[1], " (deleted)"), nil
}

func mentionsProtected(call string, protected []string) bool {
	for _, path := range protected {
		if strings.Contains(call, path) {
			return true
		}
	}
	return false
}

func isProtected(path string, protected []string) bool {
	for _, root := range protected {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// readTraceLog classifies one run's strace log. A missing or empty log means
// the run was not traced.
func readTraceLog(path string, protected []string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() == 0 {
		return false, errors.New("empty strace log")
	}
	return directRead(file, protected)
}
