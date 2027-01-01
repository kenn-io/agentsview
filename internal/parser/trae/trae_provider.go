package trae

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parser/vscode"
	"go.kenn.io/agentsview/internal/parser/windsurf"
)

const (
	traeStateDBName = "state.vscdb"
	traeStorageKey  = "memento/icube-ai-agent-storage"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewMultiSessionProviderFactory(def, traeProviderCapabilities(), func(cfg parser.ProviderConfig) sourceset.MultiSessionContainerSourceSet {
		return sourceset.NewMultiSessionContainerSourceSet(parser.AgentTrae, cfg.Roots,
			sourceset.WithContainerDiscovery(traeDiscoverContainers),
			sourceset.WithStreamingSourceDiscovery(traeDiscoverEach),
			sourceset.WithWatchRoots(traeWatchRoots),
			sourceset.WithChangedPathClassifier(traeClassifyPath),
			sourceset.WithMemberLookup(traeFindMember),
			sourceset.WithContextFingerprint(traeFingerprintSource),
			sourceset.WithContainerParseOutcome(traeParseContainerOutcome),
			sourceset.WithContextMemberParse(traeParseMember),
			sourceset.WithMemberPresence(traeMemberPresent),
			sourceset.WithBatchMemberPresence(traeBatchMemberPresent),
		)
	})
}

type traeDB struct{ path, project string }

func traeDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
) error {
	workspace := filepath.Join(filepath.Clean(root), "workspaceStorage")
	if err := parser.StreamDirectoryEntries(ctx, workspace, func(entry os.DirEntry) error {
		if !entry.IsDir() {
			return nil
		}
		path := filepath.Join(workspace, entry.Name(), traeStateDBName)
		regular, err := parser.StreamingRegularFileCandidate(path)
		if err != nil {
			return err
		}
		if !regular {
			return nil
		}
		return yield(traeMatch(path, ""))
	}); err != nil {
		return err
	}
	global := filepath.Join(filepath.Clean(root), "globalStorage", traeStateDBName)
	regular, err := parser.StreamingRegularFileCandidate(global)
	if err != nil {
		return err
	}
	if !regular {
		return nil
	}
	return yield(traeMatch(global, ""))
}

func traeDiscoverContainers(root string) []string {
	dbs := traeDBs(root)
	paths := make([]string, 0, len(dbs))
	for _, db := range dbs {
		paths = append(paths, db.path)
	}
	return paths
}

func traeDBs(root string) []traeDB {
	var dbs []traeDB
	workspace := filepath.Join(filepath.Clean(root), "workspaceStorage")
	if entries, err := os.ReadDir(workspace); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			path := filepath.Join(workspace, entry.Name(), traeStateDBName)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				dbs = append(dbs, traeDB{path, traeWorkspaceProject(path)})
			}
		}
	}
	global := filepath.Join(filepath.Clean(root), "globalStorage", traeStateDBName)
	if info, err := os.Stat(global); err == nil && !info.IsDir() {
		dbs = append(dbs, traeDB{global, "unknown"})
	}
	sort.Slice(dbs, func(i, j int) bool { return dbs[i].path < dbs[j].path })
	return dbs
}

func traeWorkspaceProject(path string) string {
	project := vscode.WorkspaceManifestReader(filepath.Dir(path))
	if project == "" {
		return "unknown"
	}
	return project
}

func traeWatchRoots(configured []string) []parser.WatchRoot {
	var roots []parser.WatchRoot
	for _, root := range configured {
		for _, subdir := range []string{"workspaceStorage", "globalStorage"} {
			path := filepath.Join(filepath.Clean(root), subdir)
			roots = append(roots, parser.WatchRoot{Path: path, Recursive: subdir == "workspaceStorage", IncludeGlobs: []string{traeStateDBName, traeStateDBName + "-wal", "workspace.json"}, DebounceKey: string(parser.AgentTrae) + ":" + subdir + ":" + path})
		}
	}
	return roots
}

func traeClassifyPath(root, path string, allowMissing bool) (sourceset.MultiSessionMatch, bool) {
	path = filepath.Clean(path)
	if dbPath, id, ok := splitTraeVirtualPath(path); ok && traeDBBelongsToRoot(root, dbPath, !allowMissing) {
		return traeMatch(dbPath, id), true
	}
	if traeDBBelongsToRoot(root, path, !allowMissing) {
		return traeMatch(path, ""), true
	}
	if allowMissing {
		if dbPath, ok := traeDBPathForEvent(root, path); ok {
			return traeMatch(dbPath, ""), true
		}
	}
	return sourceset.MultiSessionMatch{}, false
}

func traeMatch(dbPath, id string) sourceset.MultiSessionMatch {
	project := "unknown"
	if filepath.Base(filepath.Dir(dbPath)) != "globalStorage" {
		project = traeWorkspaceProject(dbPath)
	}
	path := dbPath
	if id != "" {
		path = traeVirtualPath(dbPath, id)
	}
	return sourceset.MultiSessionMatch{Path: path, Container: dbPath, MemberID: id, ProjectHint: project}
}

func traeFindMember(ctx context.Context, root, rawID string) (sourceset.MultiSessionMatch, bool) {
	for _, db := range traeDBs(root) {
		snapshot, err := traeLoadSessionSnapshot(ctx, db.path)
		if err != nil {
			continue
		}
		if _, ok := snapshot.ids[rawID]; ok {
			return traeMatch(db.path, rawID), true
		}
	}
	return sourceset.MultiSessionMatch{}, false
}

func traeFingerprintSource(ctx context.Context, src sourceset.MultiSessionSource) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{}, nil
		}
		return parser.SourceFingerprint{}, err
	}
	manifest := ""
	if filepath.Base(filepath.Dir(src.Container)) != "globalStorage" {
		manifest = windsurf.WindsurfWorkspaceManifestPath(src.Container)
	}
	combined := parser.AntigravityCLICombinedFileInfo(info, src.Container+"-wal", manifest)
	hash, err := traeSourceHash(ctx, src.Container, manifest)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{Size: combined.Size(), MTimeNS: combined.ModTime().UnixNano(), Hash: hash}, nil
}

func traeParseContainerOutcome(ctx context.Context,
	src sourceset.MultiSessionSource,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if _, err := os.Stat(src.Container); err != nil {
		if os.IsNotExist(err) {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat trae container %s: %w", src.Container, err)
	}
	snapshot, err := traeLoadSessionSnapshot(ctx, src.Container)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	state := classifyTraeLayout(src.Root, snapshot)
	if state == traeLayoutUnsupported {
		return sourceset.UnsupportedMultiSessionOutcome(), nil
	}
	if !snapshot.authoritative {
		return parser.ParseOutcome{
			ResultSetComplete: false,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	results := make([]parser.ParseResultOutcome, 0, len(snapshot.records))
	for _, record := range snapshot.records {
		result, err := traeParseRecord(src, record, req)
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		if result != nil {
			results = append(results, parser.ParseResultOutcome{
				Result:      *result,
				DataVersion: parser.DataVersionCurrent,
			})
		}
	}
	complete := traeSnapshotComplete(src.Root, snapshot)
	if len(results) == 0 {
		return parser.ParseOutcome{
			ResultSetComplete: complete,
			ForceReplace:      complete,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	return parser.ParseOutcome{
		Results:           results,
		ResultSetComplete: complete,
		ForceReplace:      true,
	}, nil
}

func traeParseMember(ctx context.Context,
	src sourceset.MultiSessionSource,
	req parser.ParseRequest,
) (*parser.ParseResult, error) {
	snapshot, err := traeLoadSessionSnapshot(ctx, src.Container)
	if err != nil {
		return nil, err
	}
	if !snapshot.authoritative {
		return nil, fmt.Errorf("trae storage in %s is not an explicit session list", src.Container)
	}
	record, ok := snapshot.record(strings.TrimPrefix(src.MemberID, "trae:"))
	if !ok && !traeSnapshotComplete(src.Root, snapshot) {
		return nil, fmt.Errorf("trae storage in %s has unreadable session entries", src.Container)
	}
	if !ok {
		return nil, nil
	}
	result, err := traeParseRecord(src, record, req)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func traeParseRecord(src sourceset.MultiSessionSource, record traeSessionRecord, req parser.ParseRequest) (*parser.ParseResult, error) {
	sess, msgs := parseTraeSessionRecord(
		record.Session,
		req.Source.ProjectHint,
		req.Machine,
		traeVirtualPath(src.Container, record.SessionID),
	)
	if sess == nil {
		return nil, nil
	}
	sess.File.Hash = traeRecordHash(record.Hash, req.Source.ProjectHint)
	return &parser.ParseResult{Session: *sess, Messages: msgs}, nil
}

func traeMemberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" {
		return parser.IsRegularFile(src.Container)
	}
	if !parser.IsRegularFile(src.Container) {
		return false
	}
	snapshot, err := traeLoadSessionSnapshot(ctx, src.Container)
	if err != nil {
		return true
	}
	if !snapshot.authoritative || !traeSnapshotComplete(src.Root, snapshot) {
		return true
	}
	_, ok := snapshot.ids[strings.TrimPrefix(src.MemberID, "trae:")]
	return ok
}

func traeBatchMemberPresent(ctx context.Context,
	container sourceset.MultiSessionSource,
	members []sourceset.MultiSessionSource,
) map[string]bool {
	present := make(map[string]bool, len(members))
	snapshot, err := traeLoadSessionSnapshot(ctx, container.Container)
	if err != nil || !snapshot.authoritative ||
		!traeSnapshotComplete(container.Root, snapshot) {
		for _, member := range members {
			present[member.Path] = true
		}
		return present
	}
	for _, member := range members {
		_, ok := snapshot.ids[strings.TrimPrefix(member.MemberID, "trae:")]
		present[member.Path] = ok
	}
	return present
}

func traeDBPathForEvent(root, path string) (string, bool) {
	for _, subdir := range []string{"workspaceStorage", "globalStorage"} {
		watch := filepath.Join(filepath.Clean(root), subdir)
		rel, ok := parser.RelUnder(watch, filepath.Clean(path))
		if !ok {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if subdir == "workspaceStorage" && len(parts) == 2 && (parts[1] == traeStateDBName || parts[1] == traeStateDBName+"-wal" || parts[1] == "workspace.json") {
			return filepath.Join(watch, parts[0], traeStateDBName), true
		}
		if subdir == "globalStorage" && len(parts) == 1 && (parts[0] == traeStateDBName || parts[0] == traeStateDBName+"-wal") {
			return filepath.Join(watch, traeStateDBName), true
		}
	}
	return "", false
}

func traeDBBelongsToRoot(root, path string, requireRegular bool) bool {
	for _, subdir := range []string{"workspaceStorage", "globalStorage"} {
		rel, ok := parser.RelUnder(filepath.Join(filepath.Clean(root), subdir), filepath.Clean(path))
		if !ok {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		valid := (subdir == "globalStorage" && len(parts) == 1 && parts[0] == traeStateDBName) || (subdir == "workspaceStorage" && len(parts) == 2 && parts[1] == traeStateDBName)
		if valid {
			return !requireRegular || parser.IsRegularFile(path)
		}
	}
	return false
}

type traeSessionRecord struct {
	SessionID string
	Session   traeSession
	Hash      string
}

type traeSessionSnapshot struct {
	records       []traeSessionRecord
	ids           map[string]struct{}
	authoritative bool
	complete      bool
	malformed     bool
	// messageless records a listed session with no messages: a legacy draft
	// that never got one, or a stub whose transcript the encrypted layout
	// keeps elsewhere.
	messageless bool
}

// traeSnapshotComplete reports whether the snapshot read every session its
// container lists. A session without messages is a legacy draft with nothing
// to read. Next to the encrypted store it is a stub for a transcript kept
// there, so the container stays incomplete and keeps its archived members.
// The store check ignores directory names, which only gate the
// unsupported-layout warning, so a custom root keeps the same protection.
func traeSnapshotComplete(root string, snapshot traeSessionSnapshot) bool {
	return snapshot.complete &&
		(!snapshot.messageless || !traeEncryptedStoreBeside(root))
}

func (s traeSessionSnapshot) record(id string) (traeSessionRecord, bool) {
	for _, record := range s.records {
		if record.SessionID == id {
			return record, true
		}
	}
	return traeSessionRecord{}, false
}

var traeLoadSessionSnapshot = loadTraeSessionSnapshot

func loadTraeSessionSnapshot(ctx context.Context, path string) (traeSessionSnapshot, error) {
	value, err := readTraeValue(ctx, path)
	if err != nil {
		return traeSessionSnapshot{}, err
	}
	return decodeTraeSessionSnapshot(value)
}

func decodeTraeSessionSnapshot(value string) (traeSessionSnapshot, error) {
	snapshot := traeSessionSnapshot{
		ids:      map[string]struct{}{},
		complete: true,
	}
	if value == "" {
		snapshot.complete = false
		return snapshot, nil
	}
	var store map[string]jsontext.Value
	if err := json.Unmarshal([]byte(value), &store, jsontext.AllowInvalidUTF8(true)); err != nil {
		return traeSessionSnapshot{}, err
	}
	rawList, ok := store["list"]
	if !ok || !traeExplicitList(rawList) {
		snapshot.complete = false
		return snapshot, nil
	}
	snapshot.authoritative = true
	var list []jsontext.Value
	if err := json.Unmarshal(rawList, &list, jsontext.AllowInvalidUTF8(true)); err != nil {
		return traeSessionSnapshot{}, err
	}
	snapshot.records = make([]traeSessionRecord, 0, len(list))
	seen := map[string]struct{}{}
	for _, raw := range list {
		var session traeSession
		if err := json.Unmarshal(raw, &session, jsontext.AllowInvalidUTF8(true)); err != nil {
			snapshot.complete = false
			snapshot.malformed = true
			continue
		}
		id := strings.TrimSpace(session.SessionID)
		if id == "" {
			snapshot.complete = false
			snapshot.malformed = true
			continue
		}
		if len(session.Messages) == 0 {
			snapshot.messageless = true
			continue
		}
		if !traeSessionProducesMessages(session) {
			snapshot.complete = false
			snapshot.malformed = true
			continue
		}
		if _, ok := seen[id]; ok {
			snapshot.complete = false
			snapshot.malformed = true
			continue
		}
		seen[id] = struct{}{}
		snapshot.ids[id] = struct{}{}
		snapshot.records = append(snapshot.records, traeSessionRecord{
			SessionID: id,
			Session:   session,
			Hash:      traeRecordHash(string(raw), ""),
		})
	}
	sort.Slice(snapshot.records, func(i, j int) bool { return snapshot.records[i].SessionID < snapshot.records[j].SessionID })
	return snapshot, nil
}

func traeExplicitList(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func traeSessionIDHint(raw jsontext.Value) string {
	var hint struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &hint, jsontext.AllowInvalidUTF8(true)); err != nil {
		return ""
	}
	return strings.TrimSpace(hint.SessionID)
}

func traeSessionProducesMessages(session traeSession) bool {
	for _, msg := range session.Messages {
		role := parser.RoleType(strings.ToLower(strings.TrimSpace(msg.Role)))
		if role != parser.RoleUser && role != parser.RoleAssistant {
			continue
		}
		content := strings.TrimSpace(msg.Content)
		if content == "" && role == parser.RoleAssistant {
			content = traeAssistantFallback(msg.AgentTaskContent)
		}
		if content != "" {
			return true
		}
	}
	return false
}

func traeSelectRawRecord(ctx context.Context, path, id string) (jsontext.Value, bool, error) {
	value, err := readTraeValue(ctx, path)
	if err != nil {
		return nil, false, err
	}
	var store map[string]jsontext.Value
	if err := json.Unmarshal([]byte(value), &store, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, false, err
	}
	rawList, ok := store["list"]
	if !ok || !traeExplicitList(rawList) {
		return nil, false, nil
	}
	var list []jsontext.Value
	if err := json.Unmarshal(rawList, &list, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, false, err
	}
	for _, raw := range list {
		if traeSessionIDHint(raw) == strings.TrimPrefix(id, "trae:") {
			return raw, true, nil
		}
	}
	return nil, false, nil
}

func readTraeValue(ctx context.Context, path string) (string, error) {
	db, err := windsurf.OpenWindsurfDB(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var value string
	err = db.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key = ?`, traeStorageKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read trae chat data: %w", err)
	}
	return value, nil
}

type traeSession struct {
	SessionID string        `json:"sessionId"`
	CreatedAt traeTime      `json:"createdAt"`
	UpdatedAt traeTime      `json:"updatedAt"`
	Model     string        `json:"model,omitempty"`
	Messages  []traeMessage `json:"messages"`
}
type traeMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	AgentTaskContent jsontext.Value `json:"agentTaskContent,omitempty"`
	Timestamp        traeTime       `json:"timestamp"`
	Model            string         `json:"model,omitempty"`
	TurnIndex        int            `json:"turnIndex"`
}
type traeTime struct{ time.Time }

func (t *traeTime) UnmarshalJSON(data []byte) error {
	var n float64
	if json.Unmarshal(data, &n, jsontext.AllowInvalidUTF8(true)) == nil && n != 0 {
		if n < 1e11 {
			n *= 1000
		}
		t.Time = time.UnixMilli(int64(n))
		return nil
	}
	var s string
	if json.Unmarshal(data, &s, jsontext.AllowInvalidUTF8(true)) == nil && s != "" {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return err
		}
		t.Time = v
	}
	return nil
}

func parseTraeSessionRecord(selected traeSession, project, machine, virtualPath string) (*parser.ParsedSession, []parser.ParsedMessage) {
	var messages []parser.ParsedMessage
	first := ""
	started := selected.CreatedAt.Time
	if started.IsZero() {
		started = selected.UpdatedAt.Time
	}
	for _, msg := range selected.Messages {
		role := parser.RoleType(strings.ToLower(strings.TrimSpace(msg.Role)))
		if role != parser.RoleUser && role != parser.RoleAssistant {
			continue
		}
		content := strings.TrimSpace(msg.Content)
		if content == "" && role == parser.RoleAssistant {
			content = traeAssistantFallback(msg.AgentTaskContent)
		}
		if content == "" {
			continue
		}
		stamp := msg.Timestamp.Time
		if stamp.IsZero() {
			stamp = started
		}
		if first == "" && role == parser.RoleUser {
			first = parser.Truncate(strings.ReplaceAll(content, "\n", " "), 300)
		}
		model := msg.Model
		if model == "" {
			model = selected.Model
		}
		messages = append(messages, parser.ParsedMessage{Ordinal: len(messages), Role: role, Content: content, Timestamp: stamp, ContentLength: len(content), Model: model})
	}
	if len(messages) == 0 {
		return nil, nil
	}
	ended := selected.UpdatedAt.Time
	if ended.IsZero() {
		ended = messages[len(messages)-1].Timestamp
	}
	sess := &parser.ParsedSession{ID: "trae:" + strings.TrimPrefix(selected.SessionID, "trae:"), Project: project, Machine: machine, Agent: parser.AgentTrae, SourceSessionID: selected.SessionID, FirstMessage: first, StartedAt: started, EndedAt: ended, MessageCount: len(messages), File: parser.FileInfo{Path: virtualPath}}
	if started.IsZero() {
		sess.StartedAt = messages[0].Timestamp
	}
	return sess, messages
}

func traeAssistantFallback(raw jsontext.Value) string {
	var text string
	if json.Unmarshal(raw, &text, jsontext.AllowInvalidUTF8(true)) == nil {
		return text
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj, jsontext.AllowInvalidUTF8(true)) != nil {
		return ""
	}
	for _, key := range []string{"content", "text", "proposal"} {
		if value, ok := obj[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	if guideline, ok := obj["guideline"].(map[string]any); ok {
		if items, ok := guideline["planItems"].([]any); ok {
			var parts []string
			for _, item := range items {
				if m, ok := item.(map[string]any); ok {
					if v, ok := m["content"].(string); ok {
						parts = append(parts, v)
					}
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func traeVirtualPath(path, id string) string                  { return path + "#" + id }
func SplitTraeVirtualPath(path string) (string, string, bool) { return splitTraeVirtualPath(path) }
func splitTraeVirtualPath(path string) (string, string, bool) {
	return parser.ParseVirtualSourcePathForBase(path, traeStateDBName)
}

func WriteTraeSessionJSON(ctx context.Context, w io.Writer, path, id string) error {
	record, ok, err := traeSelectRawRecord(ctx, path, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("trae session %s not found in %s: %w", id, path, os.ErrNotExist)
	}
	_, err = w.Write(record)
	return err
}

func traeSourceHash(ctx context.Context, path, manifest string) (string, error) {
	h := sha256.New()
	value, err := readTraeValue(ctx, path)
	if err != nil {
		return "", err
	}
	_, _ = h.Write([]byte(traeStorageKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))
	_, _ = h.Write([]byte{0})
	if manifest != "" && parser.IsRegularFile(manifest) {
		hash, err := sourceset.HashJSONLSourceFileContext(ctx, manifest)
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(hash))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func traeRecordHash(raw, projectHint string) string {
	sum := sha256.New()
	_, _ = sum.Write([]byte(raw))
	if projectHint != "" {
		_, _ = sum.Write([]byte{0})
		_, _ = sum.Write([]byte(projectHint))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func traeProviderCapabilities() parser.Capabilities {
	caps := windsurf.WindsurfProviderCapabilities()
	caps.Source = sourceset.MultiSessionContainerSourceCapabilities(parser.CapabilitySupported, parser.CapabilitySupported)
	caps.Source.PersistentArchive = parser.CapabilitySupported
	caps.Source.CompositeFingerprint = parser.CapabilitySupported
	caps.Content.AggregateUsageEvents = parser.CapabilityUnsupported
	caps.Content.ToolCalls = parser.CapabilityUnsupported
	caps.Content.ToolResults = parser.CapabilityUnsupported
	caps.Content.Thinking = parser.CapabilityUnsupported
	caps.Sync = parser.ProviderSyncSemantics{
		UnchangedResults: parser.UnchangedResultMTimeAndHash,
	}
	return caps
}
