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
	"strings"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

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
	if titles == nil && len(scan.titles) > 0 {
		titles = make(map[string]string, len(scan.titles))
	}
	// Annotation titles are never blank; they fill only blank or missing summaries.
	for id, title := range scan.titles {
		if titles[id] == "" {
			titles[id] = title
		}
	}
	// Without a listing, no blank entry is known to lack an annotation title.
	maps.DeleteFunc(titles, func(id, title string) bool {
		_, failed := scan.failed[id]
		return title == "" && (scan.dirErr != nil || failed)
	})
	return titles, state, errors.Join(scan.dirErr, scan.fileErr), nil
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
		title, present, readErr := resolveAntigravityTitle(root, id, summaryTitle, hasSummary, false)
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

// AntigravityTitleStoreOwner reports whether store is the
// conversation_summaries.db of root or of an instance beneath root.
func AntigravityTitleStoreOwner(agent AgentType, root, store string) bool {
	spec := antigravityContainerSpec
	if agent == AgentAntigravityCLI {
		spec = antigravityCLIContainerSpec
	} else if agent != AgentAntigravity {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanStore := filepath.Clean(store)
	if filepath.Base(cleanStore) != AntigravitySummariesDBName {
		return false
	}
	if samePath(filepath.Dir(cleanStore), cleanRoot) {
		return true
	}
	instanceRoot, ok := spec.InstanceRootForPath(cleanRoot, cleanStore)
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
	if AntigravityTitleStoreOwner(agent, configuredRoot, store) {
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
func applyAntigravityTitle(ctx context.Context, sess *ParsedSession, msgs []ParsedMessage, root, id string) {
	titles, _, err := AntigravityStoreTitles(ctx, filepath.Join(root, AntigravitySummariesDBName))
	if err != nil {
		return
	}
	summaryTitle, hasSummary := titles[id]
	t3 := false
	for _, m := range msgs {
		if isAntigravityUserTurn(m) && m.Content != "" {
			t3 = m.SourceSubtype == SourceSubtypeAcceptedPlan
			break
		}
	}
	title, present, err := resolveAntigravityTitle(root, id, summaryTitle, hasSummary, t3)
	if err != nil || !present {
		return
	}
	sess.SessionName = title
	sess.SessionNamePresent = true
}

// AntigravityT3Title applies the same fallback during title-only syncs, when
// only the archive knows whether the opening request came through T3 Code.
func AntigravityT3Title(root, id, title string) (string, error) {
	if title == "" {
		return "", nil
	}
	resolved, _, err := resolveAntigravityTitle(root, id, title, true, true)
	return resolved, err
}

func antigravityTitle(title string, t3 bool) string {
	if t3 && strings.Contains(title, "T3 Code") {
		return ""
	}
	return title
}

// resolveAntigravityTitle applies the title precedence for one conversation.
// present is false when nothing says what the title is. A blank result clears
// the stored name, so it is returned for a rejected title or a summary row
// with no usable annotation.
func resolveAntigravityTitle(root, id, summaryTitle string, hasSummary, t3 bool) (title string, present bool, err error) {
	if summaryTitle = antigravityTitle(summaryTitle, t3); summaryTitle != "" {
		return summaryTitle, true, nil
	}
	annTitle, annOK, err := readAntigravityAnnotationTitle(
		filepath.Join(root, "annotations", id+".pbtxt"),
	)
	if err != nil {
		return "", false, err
	}
	if annOK {
		return antigravityTitle(annTitle, t3), true, nil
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
		// An unread file says nothing about the title, so it must not clear
		// a stored name.
		return "", false, fmt.Errorf("%s is larger than %d bytes", path, maxAntigravityAnnotationBytes)
	}
	title, ok, err := parseAntigravityAnnotationTitle(string(data))
	if err != nil {
		// A malformed file, such as one read mid-rewrite, says nothing about
		// the title, so it must not clear a stored name.
		return "", false, fmt.Errorf("parse %s: %w", path, err)
	}
	return title, ok, nil
}

// antigravityAnnotationDescriptor describes the one annotation field AgentsView
// reads. Unmarshaling discards every other field, including nested messages
// that have their own title field. proto2 syntax lets escaped invalid bytes such
// as \377 through to SanitizeUTF8; raw invalid bytes are cleaned before parsing.
var antigravityAnnotationDescriptor = func() protoreflect.MessageDescriptor {
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:    new("agentsview/antigravity_annotation.proto"),
		Package: new("agentsview.antigravity"),
		Syntax:  new("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: new("Annotation"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   new("title"),
				Number: new(int32(1)),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			}},
		}},
	}, nil)
	if err != nil {
		panic(fmt.Sprintf("antigravity annotation descriptor: %v", err))
	}
	return file.Messages().Get(0)
}()

// parseAntigravityAnnotationTitle extracts the top-level title field from a
// protobuf text format annotation file. It strips raw invalid UTF-8 first,
// which the text parser rejects, and returns an error for a malformed file.
func parseAntigravityAnnotationTitle(text string) (string, bool, error) {
	msg := dynamicpb.NewMessage(antigravityAnnotationDescriptor)
	clean := stringutil.SanitizeUTF8(text)
	if err := (prototext.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(clean), msg); err != nil {
		return "", false, err
	}
	title := antigravityAnnotationDescriptor.Fields().ByName("title")
	cleaned := strings.TrimSpace(stringutil.SanitizeUTF8(msg.Get(title).String()))
	return cleaned, cleaned != "", nil
}
