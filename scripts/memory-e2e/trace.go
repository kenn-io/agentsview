package main

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// tracedSyscalls are the calls through which a process can take bytes out of
// a file: plain reads, vector reads, in-kernel copies, and read mappings.
const tracedSyscalls = "read,pread64,readv,preadv,preadv2,mmap,sendfile,copy_file_range,splice"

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

// protectedPaths lists every transcript directory the indexer reads under
// archive, from each file-based agent's default directories, plus the
// build's database files. Paths are resolved through symlinks so they match
// the kernel paths strace prints.
func protectedPaths(archive, dataDir string) []string {
	var out []string
	for _, def := range parser.Registry {
		if !def.FileBased {
			continue
		}
		for _, rel := range def.DefaultDirs {
			out = append(out, resolvePath(filepath.Join(archive, rel)))
		}
	}
	data := resolvePath(dataDir)
	for _, name := range []string{"sessions.db", "sessions.db-wal", "sessions.db-shm"} {
		out = append(out, filepath.Join(data, name))
	}
	return out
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

// directRead reports whether a traced process other than AgentsView consumed
// bytes from a protected path. The error covers only an unreadable log.
func directRead(log io.Reader, protected []string) (bool, error) {
	pending := map[string]string{}
	scanner := bufio.NewScanner(log)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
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
		if comm == ownProcessName {
			continue
		}
		if path, ok := consumedPath(call); ok && isProtected(path, protected) {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// consumedPath returns the path of the input descriptor of a completed call
// that took bytes from it.
func consumedPath(call string) (string, bool) {
	name, rest, ok := strings.Cut(call, "(")
	if !ok {
		return "", false
	}
	args, result, ok := strings.CutLast(rest, ") = ")
	if !ok {
		return "", false
	}
	ret, _, _ := strings.Cut(result, " ")
	switch name {
	case "read", "pread64", "readv", "preadv", "preadv2", "splice", "copy_file_range":
	case "sendfile":
		_, second, found := strings.Cut(args, ">, ")
		if !found {
			return "", false
		}
		args = second
	case "mmap":
		fields := strings.SplitN(args, ", ", 5)
		if len(fields) < 5 || !strings.Contains(fields[2], "PROT_READ") ||
			!strings.HasPrefix(ret, "0x") {
			return "", false
		}
		args = fields[4]
	default:
		return "", false
	}
	if name != "mmap" {
		if n, err := strconv.ParseInt(ret, 10, 64); err != nil || n <= 0 {
			return "", false
		}
	}
	fd := fdArgPattern.FindStringSubmatch(args)
	if fd == nil {
		return "", false
	}
	return strings.TrimSuffix(fd[1], " (deleted)"), true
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
