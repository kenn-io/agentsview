package sessionmaterialize

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/shellquote"
)

func materializePi(ctx context.Context, cfg config.Config, session *db.Session, cwd string) (Result, error) {
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return Result{}, err
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return Result{}, errors.New("cwd must be an existing directory")
	}
	host, raw := parser.StripHostPrefix(session.ID)
	id, ok := strings.CutPrefix(raw, "pi:")
	if !ok || (id == "" || strings.ContainsAny(id, "~\x00")) {
		return Result{}, errors.New("invalid native Pi session identity")
	}
	source, err := storedSource(session, host)
	if err != nil {
		return Result{}, err
	}
	if strings.HasPrefix(source, "archive://") || (host != "" && strings.HasPrefix(source, host+":archive://")) {
		return Result{}, errors.New("pi keeps no retained or attached captures")
	}
	var name string
	var data []byte
	if host != "" {
		if !slices.ContainsFunc(cfg.RemoteHosts, func(r config.RemoteHost) bool { return r.Host == host }) {
			return Result{}, errors.New("session host is not configured")
		}
		remote, ok := strings.CutPrefix(source, host+":")
		if !ok || remote == "" {
			return Result{}, errors.New("mirror source host does not match session identity")
		}
		root := remotesync.MirrorDir(cfg.DataDir, host)
		name, err = remotesync.SafeRemappedRemotePath(root, remote)
		if err != nil {
			return Result{}, err
		}
		lock, err := remotesync.AcquireMirrorLock(ctx, root)
		if err != nil {
			return Result{}, err
		}
		data, err = readPiFile(ctx, root, name, id)
		if closeErr := lock.Close(); err != nil || closeErr != nil {
			return Result{}, fmt.Errorf("reading native Pi transcript: %w", errors.Join(err, closeErr))
		}
	} else {
		name, data, err = findPiSource(ctx, cfg, session, source, id)
		source = name
	}
	if err != nil {
		return Result{}, fmt.Errorf("reading native Pi transcript: %w", err)
	}
	if data == nil {
		return Result{}, errors.New("reading native Pi transcript: empty transcript")
	}
	if len(data) == 0 {
		return Result{}, errors.New("reading native Pi transcript: empty transcript")
	}
	data, err = relocatePiHeader(data, id, filepath.Base(name), cwd)
	if err != nil {
		return Result{}, err
	}
	basename := filepath.Base(name)
	if !strings.HasSuffix(basename, "_"+id+".jsonl") {
		if strings.Trim(id, ".") != id || !filepath.IsLocal(id+".jsonl") {
			return Result{}, errors.New("native Pi session identity cannot be used as a filename")
		}
		basename = id + ".jsonl"
	}
	dest, err := piDestination(ctx, cwd, basename)
	if err != nil {
		return Result{}, err
	}
	command := piResumeCommand(cwd, dest, runtime.GOOS == "windows")
	changed, err := publishFiles(ctx, []installFile{{dest, data}})
	if errors.Is(err, errDestinationDiffers) {
		// A resumed copy grows as Pi appends to it; it is never overwritten,
		// but the user can keep resuming it when it is still this session.
		if existing, _, readErr := readFile(ctx, dest, maxSourceBytes); readErr == nil && len(existing) != 0 {
			if _, idErr := relocatePiHeader(existing, id, basename, ""); idErr == nil {
				return Result{}, fmt.Errorf("%w; it holds this session, resume it with: %s", err, command)
			}
		}
	}
	if err != nil {
		return Result{}, err
	}
	status := "unchanged"
	if changed {
		status = "installed"
	}
	return Result{Source: source, Paths: []string{dest}, Cwd: cwd, Command: command, Status: status}, nil
}

func piResumeCommand(cwd, path string, windows bool) string {
	if windows {
		return "Set-Location -LiteralPath " + shellquote.PowerShell(cwd) + "; if ($?) { pi --session " + shellquote.PowerShell(path) + " }"
	}
	return "cd " + shellquote.POSIX(cwd) + " && pi --session " + shellquote.POSIX(path)
}

func findPiSource(ctx context.Context, cfg config.Config, session *db.Session, stored, id string) (string, []byte, error) {
	name, _, err := findLocalSource(ctx, cfg, session, parser.AgentPi, stored, func(name string) (bool, error) {
		return piHeaderMatches(ctx, name, id)
	})
	if err != nil {
		return "", nil, err
	}
	// Pi discovery follows a transcript symlink wherever it points, so a local
	// read is confined to the resolved transcript's folder; mirrors keep
	// their root as the boundary.
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", nil, err
	}
	data, err := readPiFile(ctx, filepath.Dir(resolved), name, id)
	return name, data, err
}

// maxPiHeaderBytes bounds how much of each search candidate is read to find
// its session header; Pi writes the header as a short first line.
const maxPiHeaderBytes = 1 << 20

// piHeaderMatches reports whether a search candidate's header names session
// id, reading only its first maxPiHeaderBytes. The selected file is read in
// full afterwards, which reports its size and I/O errors.
func piHeaderMatches(ctx context.Context, name, id string) (bool, error) {
	if !strings.HasSuffix(name, ".jsonl") {
		return false, nil
	}
	f, err := os.Open(name)
	if err != nil {
		// Unreadable candidates cannot be this session; only cancellation stops the search.
		return false, ctx.Err()
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, maxPiHeaderBytes))
	if err != nil {
		return false, ctx.Err()
	}
	_, err = relocatePiHeader(head, id, filepath.Base(name), "")
	return err == nil, nil
}

func readPiFile(ctx context.Context, root, name, id string) ([]byte, error) {
	if !within(root, name) || !strings.HasSuffix(name, ".jsonl") {
		return nil, errors.New("pi source outside configured root")
	}
	data, before, err := readFile(ctx, name, maxSourceBytes)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty Pi session transcript")
	}
	if _, err := relocatePiHeader(data, id, filepath.Base(name), ""); err != nil {
		return nil, err
	}
	after, err := os.Stat(name)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return nil, errors.New("pi source changed while reading; retry when idle")
	}
	return data, nil
}

type piHeaderEdit struct {
	start, end int
	text       []byte
}

// relocatePiHeader checks that data's header belongs to native session id.
// With a cwd it rewrites only the header's cwd value and an id that is
// missing, empty, or not a string, keeping every other byte.
func relocatePiHeader(data []byte, id, basename, cwd string) ([]byte, error) {
	if data == nil {
		return nil, errors.New("invalid Pi session header")
	}
	// Discovery and parsing skip whitespace-only lines before the header.
	offset := 0
	var line []byte
	for {
		next, _, found := bytes.Cut(data[offset:], []byte{'\n'})
		if len(bytes.TrimSpace(next)) != 0 {
			line = next
			break
		}
		if !found {
			return nil, errors.New("invalid Pi session header")
		}
		offset += len(next) + 1
	}
	opts := []jsontext.Options{jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)}
	if !jsontext.Value(line).IsValid(opts...) {
		return nil, errors.New("invalid Pi session header")
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(line), opts...)
	if tok, err := decoder.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, errors.New("invalid Pi session header")
	}
	var typ, headerID string
	cwdStart, cwdEnd, cwds := -1, -1, 0
	idStart, idEnd, ids := -1, -1, 0
	for decoder.PeekKind() != '}' {
		key, err := decoder.ReadToken()
		if err != nil {
			return nil, err
		}
		name := key.String() // ReadValue voids key.
		value, err := decoder.ReadValue()
		if err != nil {
			return nil, err
		}
		end := int(decoder.InputOffset())
		switch name {
		case "type":
			typ = ""
			_ = json.Unmarshal(value, &typ, opts[1])
		case "cwd":
			cwds++
			cwdStart, cwdEnd = end-len(value), end
		case "id":
			ids++
			idStart, idEnd = end-len(value), end
			// Like the parser, a non-string id leaves the filename identity.
			headerID = ""
			_ = json.Unmarshal(value, &headerID, opts[1])
		}
	}
	if typ != "session" {
		return nil, errors.New("invalid Pi session header")
	}
	if ids > 1 {
		return nil, errors.New("pi session header has more than one id")
	}
	if (headerID != "" && headerID != id) || (headerID == "" && strings.TrimSuffix(basename, ".jsonl") != id) {
		return nil, errors.New("pi session identity differs")
	}
	if cwd == "" {
		return data, nil
	}
	if cwds != 1 {
		return nil, errors.New("pi session header requires one cwd")
	}
	encodedCwd, err := json.Marshal(cwd)
	if err != nil {
		return nil, err
	}
	edits := []piHeaderEdit{{cwdStart, cwdEnd, encodedCwd}}
	if headerID == "" {
		encodedID, err := json.Marshal(id)
		if err != nil {
			return nil, err
		}
		if idStart < 0 {
			edits = append(edits, piHeaderEdit{cwdEnd, cwdEnd, slices.Concat([]byte(`,"id":`), encodedID)})
		} else {
			edits = append(edits, piHeaderEdit{idStart, idEnd, encodedID})
		}
	}
	slices.SortFunc(edits, func(a, b piHeaderEdit) int { return a.start - b.start })
	result := make([]byte, 0, len(data)+len(encodedCwd)+len(id)+8)
	pos := 0
	for _, edit := range edits {
		result = append(result, data[pos:offset+edit.start]...)
		result = append(result, edit.text...)
		pos = offset + edit.end
	}
	return append(result, data[pos:]...), nil
}

func piDestination(ctx context.Context, cwd, basename string) (string, error) {
	if basename == "." || basename == "" || filepath.Base(basename) != basename {
		return "", errors.New("invalid Pi source filename")
	}
	agentDir, err := piResolveDir(cwd, cmp.Or(os.Getenv("PI_CODING_AGENT_DIR"), filepath.Join("~", ".pi", "agent")))
	if err != nil {
		return "", err
	}
	dir := os.Getenv("PI_CODING_AGENT_SESSION_DIR")
	if dir == "" {
		if dir, err = piSettingsSessionDir(ctx, agentDir, cwd); err != nil {
			return "", err
		}
	}
	if dir != "" {
		if dir, err = piResolveDir(cwd, dir); err != nil {
			return "", err
		}
		return filepath.Join(dir, basename), nil
	}
	encoded := cwd
	if strings.HasPrefix(encoded, "/") || strings.HasPrefix(encoded, `\`) {
		encoded = encoded[1:]
	}
	encoded = strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(encoded)
	component := "--" + encoded + "--"
	if len(component) > 255 {
		// Filesystems cap a name at 255 bytes; Pi's all-sessions list still finds it.
		hash := sha256.Sum256([]byte(cwd))
		component = fmt.Sprintf("--%x--", hash[:16])
	}
	return filepath.Join(agentDir, "sessions", component, basename), nil
}

// piSettingsSessionDir returns Pi's sessionDir setting; project settings
// override global ones, as Pi merges them.
func piSettingsSessionDir(ctx context.Context, agentDir, cwd string) (string, error) {
	var configured string
	for _, name := range []string{filepath.Join(agentDir, "settings.json"), filepath.Join(cwd, ".pi", "settings.json")} {
		data, _, err := readFile(ctx, name, 8<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read Pi settings: %w", err)
		}
		var settings map[string]jsontext.Value
		if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &settings, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)); err != nil {
			continue // Pi ignores unreadable settings files.
		}
		if value, ok := settings["sessionDir"]; ok {
			configured = ""
			if err := json.Unmarshal(value, &configured, jsontext.AllowInvalidUTF8(true)); err != nil {
				return "", errors.New("native Pi settings sessionDir must be a string")
			}
		}
	}
	return configured, nil
}

// piResolveDir resolves a Pi directory as Pi does when launched in cwd.
func piResolveDir(cwd, dir string) (string, error) {
	expanded, err := pathutil.ExpandHome(dir)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(cwd, expanded)
	}
	return filepath.Clean(expanded), nil
}
