package parser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/stringutil"
)

// AntigravitySummariesDBName is the per-root store where Antigravity keeps
// conversation titles, apart from each conversation's transcript.
const AntigravitySummariesDBName = "conversation_summaries.db"

// maxAntigravityAnnotationBytes caps how much of an annotations/<uuid>.pbtxt
// sidecar is read when extracting a title. Real files are a few dozen bytes.
const maxAntigravityAnnotationBytes = 64 << 10

const antigravityTitleQuery = "SELECT conversation_id, title FROM conversation_summaries"

// AntigravityAnnotationsState captures lightweight change markers for a root's
// annotations directory so unchanged roots skip rescanning every .pbtxt file.
type AntigravityAnnotationsState struct {
	Exists   bool  `json:"Exists"`
	MtimeSec int64 `json:"MtimeSec"`
	MtimeNS  int64 `json:"MtimeNS"`
}

// AntigravityTitleState is the change-marker state of one root's two title
// inputs. A zero Summary means conversation_summaries.db was absent.
type AntigravityTitleState struct {
	Summary     SQLiteContainerState        `json:"summary"`
	Annotations AntigravityAnnotationsState `json:"annotations"`
}

// StatAntigravityAnnotationsState returns the directory stat markers for
// <root>/annotations.
func StatAntigravityAnnotationsState(root string) AntigravityAnnotationsState {
	info, err := os.Stat(filepath.Join(root, "annotations"))
	if err != nil || !info.IsDir() {
		return AntigravityAnnotationsState{}
	}
	mt := info.ModTime()
	return AntigravityAnnotationsState{
		Exists:   true,
		MtimeSec: mt.Unix(),
		MtimeNS:  int64(mt.Nanosecond()),
	}
}

// Matching markers can hide writes, so cached titles expire.
func AntigravityStoreTitles(ctx context.Context, path string) (map[string]string, SQLiteContainerState, error) {
	return sqliteStoreTitles(ctx, path, "conversation_summaries", "conversation_id", antigravityTitleQuery)
}

// AntigravityResolvedTitles resolves conversation titles for one Antigravity
// root with precedence:
//  1. conversation_summaries.db non-empty title,
//  2. annotations/<uuid>.pbtxt title.
//
// An unreadable primary store returns err so callers preserve archived titles.
// Annotation read failures are reported in fallbackErr. Titles that were read
// still apply, but a blank summary entry is dropped when its own annotation
// file, or the whole annotations directory, could not be read, so a read error
// never wipes a previously imported title.
func AntigravityResolvedTitles(
	ctx context.Context, storePath string,
) (titles map[string]string, state SQLiteContainerState, fallbackErr, err error) {
	storeTitles, state, err := AntigravityStoreTitles(ctx, storePath)
	if err != nil {
		return nil, state, nil, err
	}
	titles = maps.Clone(storeTitles)
	scan := readAntigravityAnnotationTitles(ctx, filepath.Dir(storePath))
	if err := ctx.Err(); err != nil {
		return nil, state, nil, err
	}
	titles = mergeFallbackTitles(titles, scan.titles)
	if scan.dirErr != nil {
		maps.DeleteFunc(titles, func(_, title string) bool { return title == "" })
		return titles, state, scan.dirErr, nil
	}
	for id := range scan.failed {
		if title, ok := titles[id]; ok && title == "" {
			delete(titles, id)
		}
	}
	return titles, state, scan.fileErr, nil
}

// AntigravityResolvedTitlesFor resolves titles for the given conversation IDs
// with the same precedence and clearing rules as AntigravityResolvedTitles,
// reading only those IDs' annotation files. An ID with no title signal is
// absent from the result.
func AntigravityResolvedTitlesFor(
	ctx context.Context, storePath string, ids []string,
) (titles map[string]string, fallbackErr, err error) {
	storeTitles, _, err := AntigravityStoreTitles(ctx, storePath)
	if err != nil {
		return nil, nil, err
	}
	root := filepath.Dir(storePath)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		summaryTitle, hasSummary := storeTitles[id]
		title, present, readErr := resolveAntigravityTitle(root, id, summaryTitle, hasSummary)
		if readErr != nil {
			fallbackErr = errors.Join(fallbackErr, readErr)
			continue
		}
		if !present {
			continue
		}
		if titles == nil {
			titles = make(map[string]string, len(ids))
		}
		titles[id] = title
	}
	return titles, fallbackErr, nil
}

func mergeFallbackTitles(dst, fallback map[string]string) map[string]string {
	if len(fallback) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]string, len(fallback))
	}
	for id, title := range fallback {
		if title != "" && dst[id] == "" {
			dst[id] = title
		}
	}
	return dst
}

// AntigravitySessionRoot returns the Antigravity root that owns a stored
// conversation database or brain transcript path, even after it was deleted.
func AntigravitySessionRoot(path string) (string, bool) {
	path = filepath.Clean(path)
	if root, _, ok := antigravityBrainTranscriptConversation(path); ok {
		return root, true
	}
	root := filepath.Dir(filepath.Dir(path))
	if _, _, ok := antigravityConversationDBForPath(root, path); ok {
		return root, true
	}
	return "", false
}

// AntigravityCLISessionRoot returns the Antigravity CLI root that owns a
// stored conversation path, even after it was deleted.
func AntigravityCLISessionRoot(path string) (string, bool) {
	path = filepath.Clean(path)
	root := filepath.Dir(filepath.Dir(path))
	if _, ok := antigravityCLISessionIDForPath(root, path); ok {
		return root, true
	}
	return "", false
}

// AntigravityCLITitleStoreOwner reports whether store is the
// conversation_summaries.db of root or of an instance beneath root.
func AntigravityCLITitleStoreOwner(root, store string) bool {
	cleanRoot := filepath.Clean(root)
	cleanStore := filepath.Clean(store)
	if filepath.Base(cleanStore) != AntigravitySummariesDBName {
		return false
	}
	if samePath(filepath.Dir(cleanStore), cleanRoot) {
		return true
	}
	instanceRoot, ok := antigravityCLIContainerSpec.InstanceRootForPath(cleanRoot, cleanStore)
	return ok && samePath(filepath.Dir(cleanStore), instanceRoot)
}

// AntigravityAnnotationTitleStore maps an annotations/<uuid>.pbtxt path beneath
// configuredRoot to the owning root's conversation_summaries.db path, used as
// the native-title cache key, and the annotation's conversation ID.
func AntigravityAnnotationTitleStore(agent AgentType, configuredRoot, path string) (store, id string, ok bool) {
	cleanPath := filepath.Clean(path)
	annDir := filepath.Dir(cleanPath)
	if filepath.Base(annDir) != "annotations" {
		return "", "", false
	}
	leafRoot := filepath.Dir(annDir)
	id, ok = antigravityAnnotationID(leafRoot, cleanPath)
	if !ok {
		return "", "", false
	}
	store = filepath.Join(leafRoot, AntigravitySummariesDBName)
	if agent == AgentAntigravity && samePath(leafRoot, filepath.Clean(configuredRoot)) {
		return store, id, true
	}
	if agent == AgentAntigravityCLI && AntigravityCLITitleStoreOwner(configuredRoot, store) {
		return store, id, true
	}
	return "", "", false
}

// AntigravityAnnotationIsTitleOnly reports whether a change to an annotation
// file can affect only the session's title. CLI annotations always are. An IDE
// annotation also feeds the parse of conversations/<uuid>.db, so it is
// title-only only when that database is absent, as for brain-only sessions.
func AntigravityAnnotationIsTitleOnly(agent AgentType, store, id string) bool {
	if agent == AgentAntigravityCLI {
		return true
	}
	return agent == AgentAntigravity &&
		!IsRegularFile(filepath.Join(filepath.Dir(store), "conversations", id+".db"))
}

// applyAntigravityTitle sets the session's title from its root's summary store,
// falling back to annotations/<uuid>.pbtxt. An unreadable store, an unreadable
// annotation, or a missing entry leaves no title signal, so the stored name
// survives the write.
func applyAntigravityTitle(ctx context.Context, sess *ParsedSession, root, id string) {
	titles, _, err := AntigravityStoreTitles(ctx, filepath.Join(root, AntigravitySummariesDBName))
	if err != nil {
		return
	}
	summaryTitle, hasSummary := titles[id]
	title, present, err := resolveAntigravityTitle(root, id, summaryTitle, hasSummary)
	if err != nil || !present {
		return
	}
	sess.SessionName = title
	sess.SessionNamePresent = true
}

// resolveAntigravityTitle applies the title precedence for one conversation.
// present is false when nothing says what the title is. A blank result clears
// the stored name, so it is returned only when the summary row exists and the
// annotations directory provably holds no title for the conversation.
func resolveAntigravityTitle(root, id, summaryTitle string, hasSummary bool) (title string, present bool, err error) {
	if summaryTitle != "" {
		return summaryTitle, true, nil
	}
	annTitle, annOK, err := readAntigravityAnnotationTitle(
		filepath.Join(root, "annotations", id+".pbtxt"),
	)
	if err != nil {
		return "", false, err
	}
	if annOK {
		return annTitle, true, nil
	}
	if !hasSummary {
		return "", false, nil
	}
	// A missing file proves nothing when the directory cannot be listed: Lstat
	// through an unlistable directory, or through a regular file on Windows,
	// reports the file as absent.
	if err := checkAntigravityAnnotationsDir(root); err != nil {
		return "", false, err
	}
	return "", true, nil
}

// checkAntigravityAnnotationsDir returns nil when <root>/annotations is absent
// or is a directory that can be listed.
func checkAntigravityAnnotationsDir(root string) error {
	dir, err := openAntigravityAnnotationsDir(root)
	if err != nil || dir == nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// openAntigravityAnnotationsDir opens <root>/annotations, returning nil and no
// error when it does not exist and an error when it is not a directory.
func openAntigravityAnnotationsDir(root string) (*os.File, error) {
	path := filepath.Join(root, "annotations")
	dir, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil {
		dir.Close()
		return nil, err
	}
	if !info.IsDir() {
		dir.Close()
		return nil, fmt.Errorf("%s is not a directory", path)
	}
	return dir, nil
}

// PreservesStoredSessionName reports whether a parse carries no title signal
// for an agent whose titles live outside the transcript.
func PreservesStoredSessionName(sess ParsedSession) bool {
	return (sess.Agent == AgentCodex ||
		sess.Agent == AgentAntigravity ||
		sess.Agent == AgentAntigravityCLI ||
		sess.Agent == AgentQoder) && !sess.SessionNamePresent
}

// antigravityAnnotationScan is the result of reading every annotation title
// in one root.
type antigravityAnnotationScan struct {
	titles map[string]string
	// failed holds the IDs whose annotation file could not be read.
	failed  map[string]struct{}
	fileErr error
	// dirErr is set when annotations/ exists but could not be listed, so no
	// ID is known to lack a title.
	dirErr error
}

func readAntigravityAnnotationTitles(ctx context.Context, root string) antigravityAnnotationScan {
	var scan antigravityAnnotationScan
	dir, err := openAntigravityAnnotationsDir(root)
	if err != nil {
		scan.dirErr = err
		return scan
	}
	if dir == nil {
		return scan
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		scan.dirErr = err
		return scan
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return scan
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".pbtxt") {
			continue
		}
		id := strings.TrimSuffix(name, ".pbtxt")
		if !IsValidSessionID(id) {
			continue
		}
		title, ok, readErr := readAntigravityAnnotationTitle(filepath.Join(root, "annotations", name))
		if readErr != nil {
			if scan.failed == nil {
				scan.failed = make(map[string]struct{})
			}
			scan.failed[id] = struct{}{}
			scan.fileErr = errors.Join(scan.fileErr, readErr)
			continue
		}
		if !ok {
			continue
		}
		if scan.titles == nil {
			scan.titles = make(map[string]string)
		}
		scan.titles[id] = title
	}
	return scan
}

func readAntigravityAnnotationTitle(path string) (string, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAntigravityAnnotationBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) > maxAntigravityAnnotationBytes {
		return "", false, nil
	}
	title, ok := parseAntigravityAnnotationTitle(string(data))
	return title, ok, nil
}

// parseAntigravityAnnotationTitle extracts a top-level `title:"..."` string
// field from a protobuf text format annotation file.
func parseAntigravityAnnotationTitle(text string) (string, bool) {
	i := 0
	depth := 0
	n := len(text)
	for i < n {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == ';':
			i++
		case c == '#':
			for i < n && text[i] != '\n' {
				i++
			}
		case c == '{' || c == '<':
			depth++
			i++
		case c == '}' || c == '>':
			if depth > 0 {
				depth--
			}
			i++
		case c == '"' || c == '\'':
			_, next, ok := parseProtoTextString(text, i)
			if !ok {
				return "", false
			}
			i = next
		case isProtoIdentStart(c):
			start := i
			for i < n && isProtoIdentChar(text[i]) {
				i++
			}
			ident := text[start:i]
			if depth != 0 || ident != "title" {
				continue
			}
			j := skipProtoTextSpace(text, i)
			if j >= n || text[j] != ':' {
				continue
			}
			j = skipProtoTextSpace(text, j+1)
			if j >= n || (text[j] != '"' && text[j] != '\'') {
				continue
			}
			var combined strings.Builder
			for j < n && (text[j] == '"' || text[j] == '\'') {
				part, next, ok := parseProtoTextString(text, j)
				if !ok {
					return "", false
				}
				combined.WriteString(part)
				j = skipProtoTextSpace(text, next)
			}
			cleaned := strings.TrimSpace(stringutil.SanitizeUTF8(combined.String()))
			if cleaned == "" {
				return "", false
			}
			return cleaned, true
		default:
			i++
		}
	}
	return "", false
}

func skipProtoTextSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		default:
			return i
		}
	}
	return i
}

func isProtoIdentStart(b byte) bool {
	return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func isProtoIdentChar(b byte) bool {
	return isProtoIdentStart(b) || b >= '0' && b <= '9'
}

// parseProtoTextString parses a single- or double-quoted protobuf text format
// string literal starting at s[start], returning the decoded value and the
// index immediately after the closing quote.
func parseProtoTextString(s string, start int) (string, int, bool) {
	if start >= len(s) {
		return "", start, false
	}
	quote := s[start]
	if quote != '"' && quote != '\'' {
		return "", start, false
	}
	var out []byte
	i := start + 1
	for i < len(s) {
		c := s[i]
		if c == quote {
			return string(out), i + 1, true
		}
		if c == '\n' || c == '\r' {
			return "", start, false
		}
		if c != '\\' {
			out = append(out, c)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", start, false
		}
		switch esc := s[i]; esc {
		case 'a':
			out = append(out, '\a')
			i++
		case 'b':
			out = append(out, '\b')
			i++
		case 'f':
			out = append(out, '\f')
			i++
		case 'n':
			out = append(out, '\n')
			i++
		case 'r':
			out = append(out, '\r')
			i++
		case 't':
			out = append(out, '\t')
			i++
		case 'v':
			out = append(out, '\v')
			i++
		case '\\', '\'', '"', '?':
			out = append(out, esc)
			i++
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(esc - '0')
			i++
			for digits := 1; digits < 3 && i < len(s) && s[i] >= '0' && s[i] <= '7'; digits++ {
				val = val*8 + int(s[i]-'0')
				i++
			}
			out = append(out, byte(val))
		case 'x', 'X':
			i++
			hexStart := i
			for digits := 0; digits < 2 && i < len(s) && isHexDigit(s[i]); digits++ {
				i++
			}
			if i == hexStart {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[hexStart:i], 16, 8)
			if err != nil {
				return "", start, false
			}
			out = append(out, byte(v))
		case 'u':
			if i+5 > len(s) {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
			if err != nil {
				return "", start, false
			}
			r := rune(v)
			i += 5
			if utf16.IsSurrogate(r) && i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' {
				if low, err := strconv.ParseUint(s[i+2:i+6], 16, 32); err == nil {
					if combined := utf16.DecodeRune(r, rune(low)); combined != utf8.RuneError {
						r = combined
						i += 6
					}
				}
			}
			out = utf8.AppendRune(out, r)
		case 'U':
			if i+9 > len(s) {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[i+1:i+9], 16, 32)
			if err != nil || v > utf8.MaxRune {
				return "", start, false
			}
			out = utf8.AppendRune(out, rune(v))
			i += 9
		default:
			return "", start, false
		}
	}
	return "", start, false
}

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}
