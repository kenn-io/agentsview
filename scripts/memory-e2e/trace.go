package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// tracedSyscalls are the calls through which a process can take bytes out of
// a file: plain reads, vector reads, in-kernel copies, and read mappings;
// plus io_uring setup, which the trace refuses so file reads fall back to
// calls strace shows, and io_uring submissions, to catch a ring that slipped
// through.
const tracedSyscalls = "read,pread64,readv,preadv,preadv2,mmap,sendfile,copy_file_range,splice,io_uring_setup,io_uring_enter"

// ownProcessName is the process name of the build under test, which the
// scratch bin directory gives every build, so its reads are AgentsView's own.
const ownProcessName = "agentsview"

// traceArgs wraps argv in strace so every descendant's file reads land in
// log with resolved paths, thread names, and no file contents. It fails
// every io_uring_setup with ENOSYS, so libuv and tokio read files with
// ordinary calls.
func traceArgs(log string, argv []string) []string {
	return append([]string{
		"strace", "-f", "--seccomp-bpf", "-qq", "-Y", "-yy", "-s0",
		"-o", log, "-e", "trace=" + tracedSyscalls,
		"-e", "inject=io_uring_setup:error=ENOSYS", "--",
	}, argv...)
}

// protectedPaths lists the files a direct read would take session data
// from: the whole archive, which holds only session data, every source file
// and session database the build indexed, as its sessions.db records them,
// every transcript it found but skipped or failed to parse, their SQLite
// sidecars, and the build's own database. The archive covers the files a
// provider reads beside a transcript without a list of them per provider; the
// indexed paths and the targets of the archive's symlinks cover what a link
// leads out of it. A database written by a newer AgentsView is an error,
// since its paths may decode differently. Paths are resolved through symlinks
// so they match the kernel paths strace prints. An index with no session file
// is an error, since every run would then look read-free.
func protectedPaths(ctx context.Context, dbPath, archive string) ([]string, error) {
	conn, err := parser.OpenSQLiteReadOnly(dbPath, 0)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var userVersion int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return nil, fmt.Errorf("memory-e2e compare: read database version: %w", err)
	}
	if version, _ := db.DecodeUserVersion(userVersion); version > db.CurrentDataVersion() {
		return nil, fmt.Errorf("memory-e2e compare: the build wrote data version %d, newer than this checkout's %d; run compare from a checkout at least as new as each --build",
			version, db.CurrentDataVersion())
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT file_path, 0 FROM sessions WHERE COALESCE(file_path, '') != ''
		UNION ALL
		SELECT file_path, 0 FROM claude_subagent_sources
		UNION ALL
		SELECT file_path, 1 FROM skipped_files
		UNION ALL
		SELECT cache_key, 1 FROM source_failures`)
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
		var stored string
		var isKey bool
		if err := rows.Scan(&stored, &isKey); err != nil {
			return nil, err
		}
		if isKey {
			stored = skipKeyPath(stored)
		}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			add(sourceFile(stored) + suffix)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("memory-e2e compare: the build indexed no session files from --archive")
	}
	out = append(out, resolvePath(archive))
	links, err := archiveLinkTargets(archive)
	if err != nil {
		return nil, err
	}
	out = append(out, links...)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		out = append(out, filepath.Join(resolvePath(filepath.Dir(dbPath)), filepath.Base(dbPath)+suffix))
	}
	return out, nil
}

// archiveLinkTargets returns where each symlink in the archive leads, so a
// read through a link out of the archive, indexed or not, counts as a direct
// read. A link to a missing target is skipped.
func archiveLinkTargets(archive string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(archive, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if target, err := filepath.EvalSymlinks(path); err == nil {
				out = append(out, target)
			}
		}
		return nil
	})
	return out, err
}

// sourceFile maps one stored source path to the file it reads: the path
// itself when it is a file, else the container of a virtual source such as
// a database row (<db>#<id>). Checking the literal path first keeps a '#' in a
// real directory or file name intact.
func sourceFile(stored string) string {
	if _, err := os.Stat(stored); err != nil {
		if container, _, ok := parser.ParseVirtualSourcePath(stored); ok {
			return container
		}
	}
	return stored
}

// skipKeyPath returns the path of a skip or failure cache key,
// <path>?agent=<agent> with an optional ?suffix.
func skipKeyPath(key string) string {
	path, _, _ := strings.Cut(key, db.ProviderAgentSkipMarker)
	return path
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
// parse, or an io_uring submission, whose file reads strace can't show.
// traceArgs refuses io_uring_setup, so a submission means that failed.
func directRead(log io.Reader, protected []string) (bool, error) {
	set := newPathSet(protected)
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
		if comm == ownProcessName || strings.HasPrefix(call, "+++ ") || strings.HasPrefix(call, "--- ") {
			continue
		}
		path, err := consumedPath(call)
		switch {
		case errors.Is(err, errUringSubmit):
			return false, fmt.Errorf("%s submitted io_uring entries, whose file reads strace can't show", comm)
		case err != nil:
			if set.mentioned(call) {
				return false, fmt.Errorf("unparsed line for a protected path: %s", call)
			}
		case path != "" && set.has(path):
			return true, nil
		}
	}
	return false, scanner.Err()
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

// pathSet holds protected paths for lookup by a path or its parents.
type pathSet map[string]bool

func newPathSet(paths []string) pathSet {
	set := make(pathSet, len(paths))
	for _, path := range paths {
		set[path] = true
	}
	return set
}

// has reports whether path is in the set or lies under a directory in it.
func (s pathSet) has(path string) bool {
	for {
		if s[path] {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

var pathArgPattern = regexp.MustCompile(`<([^<>]*)>`)

// mentioned reports whether any descriptor path in a traced call is in the
// set.
func (s pathSet) mentioned(call string) bool {
	for _, match := range pathArgPattern.FindAllStringSubmatch(call, -1) {
		if s.has(strings.TrimSuffix(match[1], " (deleted)")) {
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
