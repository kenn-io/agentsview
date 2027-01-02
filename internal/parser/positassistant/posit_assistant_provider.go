package positassistant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Posit Assistant (posit-dev/assistant) persists one directory per
// conversation under <root>/<workspaceId>/<conversationId>/, holding a
// conversation.json V3 message tree, an append-only lm-messages.jsonl
// transcript of Vercel AI SDK ModelMessages, and a ui-messages.jsonl render
// log. Subagent runs nest under <conversationDir>/subagents/<subagentId>/
// with the same layout. Workspace metadata (the project folder path) lives in
// <root>/<workspaceId>/workspace.json.
const (
	positAssistantConversationFile = "conversation.json"
	positAssistantLMMessagesFile   = "lm-messages.jsonl"
	positAssistantUIMessagesFile   = "ui-messages.jsonl"
	positAssistantUsageEventsFile  = "usage-events.jsonl"
	positAssistantWorkspaceFile    = "workspace.json"
	positAssistantSubagentsDir     = "subagents"
	positAssistantIDPrefix         = "posit-assistant:"
	// positAssistantUsageSourcePrefix prefixes the usage-event Source with
	// the sidecar line's kind (keepalive, classifier). Every sidecar line
	// records one provider request, so db.UsageSourceIsRequestScoped
	// matches this prefix.
	positAssistantUsageSourcePrefix = "posit-assistant-"
)

// positAssistantSummaryTagRe strips the assistant's inline bookkeeping tags
// (<MESSAGESUMMARY> and <CONVERSATIONSUMMARY>) from displayed message text so
// they do not pollute transcripts or full-text search.
var positAssistantSummaryTagRe = regexp.MustCompile(
	`(?s)<(MESSAGESUMMARY|CONVERSATIONSUMMARY)>.*?</(MESSAGESUMMARY|CONVERSATIONSUMMARY)>`,
)

var _ parser.Provider = (*positAssistantProvider)(nil)

type positAssistantProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return positAssistantProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f positAssistantProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f positAssistantProviderFactory) Capabilities() parser.Capabilities {
	return positAssistantProviderCapabilities()
}

func (f positAssistantProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &positAssistantProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    positAssistantProviderCapabilities(),
		Config:  cfg,
		sources: newPositAssistantSourceSet(cfg.Roots),
	}
}

type positAssistantProvider struct {
	parser.ProviderBase
	sources positAssistantSourceSet
}

func (p *positAssistantProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *positAssistantProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *positAssistantProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *positAssistantProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *positAssistantProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *positAssistantProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *positAssistantProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("posit-assistant source path unavailable")
	}
	if req.Source.ProjectHint != "" {
		src.Project = req.Source.ProjectHint
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, events, err := parsePositAssistantConversation(ctx, src, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: events,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

type positAssistantSource struct {
	Root    string
	Path    string // conversation.json path
	Project string
	Cwd     string
}

type positAssistantSourceSet struct {
	roots []string
}

func newPositAssistantSourceSet(roots []string) positAssistantSourceSet {
	return positAssistantSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s positAssistantSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		workspaces, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, workspace := range workspaces {
			if !workspace.IsDir() {
				continue
			}
			wsDir := filepath.Join(root, workspace.Name())
			project, cwd := positAssistantWorkspaceProject(wsDir)
			entries, err := os.ReadDir(wsDir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				s.collectConversationSources(
					root,
					filepath.Join(wsDir, entry.Name()),
					project,
					cwd,
					&sources,
					seen,
				)
			}
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s positAssistantSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := parser.StreamDirectoryEntries(ctx, root, func(workspace os.DirEntry) error {
			if !workspace.IsDir() {
				return nil
			}
			wsDir := filepath.Join(root, workspace.Name())
			project, cwd := positAssistantWorkspaceProject(wsDir)
			return parser.StreamDirectoryEntries(ctx, wsDir, func(entry os.DirEntry) error {
				if entry.IsDir() {
					return s.yieldConversationSources(ctx, root, filepath.Join(wsDir, entry.Name()), project, cwd, yield)
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s positAssistantSourceSet) yieldConversationSources(
	ctx context.Context, root, convDir, project, cwd string,
	yield func(parser.SourceRef) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !parser.IsValidSessionID(filepath.Base(convDir)) {
		return nil
	}
	convPath := filepath.Join(convDir, positAssistantConversationFile)
	if parser.IsRegularFile(convPath) {
		if err := yield(s.newSourceRef(root, convPath, project, cwd)); err != nil {
			return err
		}
	}
	return parser.StreamDirectoryEntries(ctx, filepath.Join(convDir, positAssistantSubagentsDir), func(sub os.DirEntry) error {
		if sub.IsDir() {
			return s.yieldConversationSources(ctx, root, filepath.Join(convDir, positAssistantSubagentsDir, sub.Name()), project, cwd, yield)
		}
		return nil
	})
}

// collectConversationSources adds convDir as a source when it holds a
// conversation.json, then recurses into its subagents/ directory, so nested
// subagent conversations become their own sessions.
func (s positAssistantSourceSet) collectConversationSources(
	root, convDir, project, cwd string,
	sources *[]parser.SourceRef,
	seen map[string]struct{},
) {
	if !parser.IsValidSessionID(filepath.Base(convDir)) {
		return
	}
	convPath := filepath.Join(convDir, positAssistantConversationFile)
	if parser.IsRegularFile(convPath) {
		parser.AddJSONLSource(s.newSourceRef(root, convPath, project, cwd), sources, seen)
	}
	subEntries, err := os.ReadDir(filepath.Join(convDir, positAssistantSubagentsDir))
	if err != nil {
		return
	}
	for _, sub := range subEntries {
		if !sub.IsDir() {
			continue
		}
		s.collectConversationSources(
			root,
			filepath.Join(convDir, positAssistantSubagentsDir, sub.Name()),
			project,
			cwd,
			sources,
			seen,
		)
	}
}

func (s positAssistantSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentPositAssistant) + ":workspaces:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s positAssistantSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		sources := s.sourcesForWorkspaceManifest(root, req.Path)
		if len(sources) > 0 {
			return sources, nil
		}
		source, ok := s.sourceRefForChangedPath(root, req.Path)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s positAssistantSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceRef(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := s.findSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

// findSourceFile locates a conversation.json by conversation ID (prefix
// already stripped), checking direct workspace children first and then
// nested subagent directories.
func (s positAssistantSourceSet) findSourceFile(root, rawID string) string {
	if !parser.IsValidSessionID(rawID) {
		return ""
	}
	workspaces, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, workspace := range workspaces {
		if !workspace.IsDir() {
			continue
		}
		wsDir := filepath.Join(root, workspace.Name())
		direct := filepath.Join(wsDir, rawID, positAssistantConversationFile)
		if parser.IsRegularFile(direct) {
			return direct
		}
		entries, err := os.ReadDir(wsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			path := positAssistantFindInSubagents(
				filepath.Join(wsDir, entry.Name()), rawID,
			)
			if path != "" {
				return path
			}
		}
	}
	return ""
}

func positAssistantFindInSubagents(convDir, rawID string) string {
	entries, err := os.ReadDir(filepath.Join(convDir, positAssistantSubagentsDir))
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		subDir := filepath.Join(convDir, positAssistantSubagentsDir, entry.Name())
		if entry.Name() == rawID {
			convPath := filepath.Join(subDir, positAssistantConversationFile)
			if parser.IsRegularFile(convPath) {
				return convPath
			}
		}
		if path := positAssistantFindInSubagents(subDir, rawID); path != "" {
			return path
		}
	}
	return ""
}

func (s positAssistantSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("posit-assistant source path unavailable")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", src.Path,
		)
	}
	fingerprint := parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path),
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
	lmPath := filepath.Join(filepath.Dir(src.Path), positAssistantLMMessagesFile)
	if lmInfo, err := os.Stat(lmPath); err == nil {
		fingerprint.Size += lmInfo.Size()
		if mtime := lmInfo.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
			fingerprint.MTimeNS = mtime
		}
	}
	uePath := filepath.Join(filepath.Dir(src.Path), positAssistantUsageEventsFile)
	if ueInfo, err := os.Stat(uePath); err == nil {
		fingerprint.Size += ueInfo.Size()
		if mtime := ueInfo.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
			fingerprint.MTimeNS = mtime
		}
	}
	wsPath := s.workspaceManifestForSource(src)
	if wsPath != "" {
		if wsInfo, err := os.Stat(wsPath); err == nil {
			fingerprint.Size += wsInfo.Size()
			if mtime := wsInfo.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
				fingerprint.MTimeNS = mtime
			}
		}
	}
	fingerprint.Hash, err = positAssistantSourceHash(ctx, src.Path, lmPath, uePath, wsPath)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return fingerprint, nil
}

// workspaceManifestForSource returns the workspace.json path governing a
// conversation source, or "" when the workspace has no manifest.
func (s positAssistantSourceSet) workspaceManifestForSource(
	src positAssistantSource,
) string {
	rel, ok := parser.RelUnder(filepath.Clean(src.Root), filepath.Clean(src.Path))
	if !ok {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 3 {
		return ""
	}
	manifest := filepath.Join(src.Root, parts[0], positAssistantWorkspaceFile)
	if !parser.IsRegularFile(manifest) {
		return ""
	}
	return manifest
}

// positAssistantSourceHash combines the conversation tree, transcript,
// usage-event sidecar, and workspace manifest hashes. The manifest is
// included because it supplies the session's project and cwd, so editing or
// creating it must invalidate the skip cache and freshness checks, not just
// re-emit sources. The sidecar is included because idle sessions receive
// keepalive appends with no transcript change.
func positAssistantSourceHash(ctx context.Context, convPath, lmPath, uePath, wsPath string) (string, error) {
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, convPath)
	if err != nil {
		return "", err
	}
	combined := "conversation\x00" + hash
	composite := false
	if parser.IsRegularFile(lmPath) {
		lmHash, err := sourceset.HashJSONLSourceFileContext(ctx, lmPath)
		if err != nil {
			return "", err
		}
		combined += "\x00lm\x00" + lmHash
		composite = true
	}
	if parser.IsRegularFile(uePath) {
		ueHash, err := sourceset.HashJSONLSourceFileContext(ctx, uePath)
		if err != nil {
			return "", err
		}
		combined += "\x00usage\x00" + ueHash
		composite = true
	}
	if wsPath != "" && parser.IsRegularFile(wsPath) {
		wsHash, err := sourceset.HashJSONLSourceFileContext(ctx, wsPath)
		if err != nil {
			return "", err
		}
		combined += "\x00workspace\x00" + wsHash
		composite = true
	}
	if !composite {
		return hash, nil
	}
	h := sha256.New()
	_, _ = h.Write([]byte(combined))
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s positAssistantSourceSet) sourceFromRef(
	source parser.SourceRef,
) (positAssistantSource, bool) {
	switch src := source.Opaque.(type) {
	case positAssistantSource:
		if src.Path != "" {
			return src, true
		}
	case *positAssistantSource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath, source.FingerprintKey, source.Key,
	} {
		if candidate == "" {
			continue
		}
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				return ref.Opaque.(positAssistantSource), true
			}
		}
	}
	return positAssistantSource{}, false
}

func (s positAssistantSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	source, ok := s.validatedSourceRef(root, path)
	if !ok || !parser.IsRegularFile(source.DisplayPath) {
		return parser.SourceRef{}, false
	}
	return source, true
}

func (s positAssistantSourceSet) sourceRefForChangedPath(
	root, path string,
) (parser.SourceRef, bool) {
	switch filepath.Base(filepath.Clean(path)) {
	case positAssistantConversationFile,
		positAssistantLMMessagesFile,
		positAssistantUsageEventsFile:
	default:
		return parser.SourceRef{}, false
	}
	convPath := filepath.Join(
		filepath.Dir(filepath.Clean(path)), positAssistantConversationFile,
	)
	// Classify structurally, without requiring conversation.json to exist:
	// a removed lm-messages.jsonl must still map to its surviving conversation
	// source so the session reparses. When the conversation.json itself is
	// deleted, the engine drops the source and the stored session stays
	// archived, matching the persistent-archive policy shared by all
	// file-based providers.
	return s.validatedSourceRef(root, convPath)
}

// validatedSourceRef builds a SourceRef for a conversation.json path when the
// path is structurally inside a conversation directory under root:
// <workspaceId>/<conversationId>(/subagents/<id>)*/conversation.json. It does
// not require the file to exist.
func (s positAssistantSourceSet) validatedSourceRef(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 3 ||
		parts[len(parts)-1] != positAssistantConversationFile ||
		!positAssistantConversationDirParts(parts[:len(parts)-1]) {
		return parser.SourceRef{}, false
	}
	project, cwd := positAssistantWorkspaceProject(filepath.Join(root, parts[0]))
	return s.newSourceRef(root, path, project, cwd), true
}

// positAssistantConversationDirParts reports whether parts form a
// conversation directory path relative to a configured root:
// <workspaceId>/<conversationId> followed by zero or more
// subagents/<subagentId> pairs.
func positAssistantConversationDirParts(parts []string) bool {
	if len(parts) < 2 ||
		!parser.IsValidSessionID(parts[0]) ||
		!parser.IsValidSessionID(parts[1]) {
		return false
	}
	for i := 2; i < len(parts); i += 2 {
		if parts[i] != positAssistantSubagentsDir ||
			i+1 >= len(parts) ||
			!parser.IsValidSessionID(parts[i+1]) {
			return false
		}
	}
	return true
}

func (s positAssistantSourceSet) sourcesForWorkspaceManifest(
	root, path string,
) []parser.SourceRef {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[1] != positAssistantWorkspaceFile {
		return nil
	}
	wsDir := filepath.Join(root, parts[0])
	project, cwd := positAssistantWorkspaceProject(wsDir)
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		return nil
	}
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		s.collectConversationSources(
			root, filepath.Join(wsDir, entry.Name()), project, cwd, &sources, seen,
		)
	}
	parser.SortJSONLSources(sources)
	return sources
}

func (s positAssistantSourceSet) newSourceRef(
	root, path, project, cwd string,
) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentPositAssistant,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: positAssistantSource{
			Root:    root,
			Path:    path,
			Project: project,
			Cwd:     cwd,
		},
	}
}

// positAssistantWorkspaceProject reads a workspace.json manifest and returns
// the project display name (folder basename) and the workspace folder path.
func positAssistantWorkspaceProject(wsDir string) (string, string) {
	data, err := os.ReadFile(filepath.Join(wsDir, positAssistantWorkspaceFile))
	if err != nil {
		return "unknown", ""
	}
	var manifest struct {
		Path string `json:"path"`
	}
	if err := jsonutil.Unmarshal(data, &manifest); err != nil || manifest.Path == "" {
		return "unknown", ""
	}
	return filepath.Base(manifest.Path), manifest.Path
}

// positAssistantConversation mirrors the V3 conversation.json tree written by
// Posit Assistant's ConversationManagerDisk.
type positAssistantConversation struct {
	SchemaVersion string `json:"schemaVersion"`
	Root          struct {
		ID        jsonutil.StrictString `json:"id"`
		Title     string                `json:"title"`
		Summary   string                `json:"summary"`
		Timestamp int64                 `json:"timestamp"`
		Metadata  struct {
			Kind         string                `json:"kind"`
			ParentTreeID jsonutil.StrictString `json:"parentTreeId"`
			Task         string                `json:"task"`
			// GitBranch is recorded by Posit Assistant releases that persist
			// the workspace's checked-out branch; absent in older files.
			GitBranch string `json:"gitBranch"`
		} `json:"metadata"`
	} `json:"root"`
	Messages []positAssistantTreeNode `json:"messages"`
}

type positAssistantTreeNode struct {
	ID           jsonutil.StrictString `json:"id"`
	ParentID     jsonutil.StrictString `json:"parentId"`
	IsActive     bool                  `json:"isActive"`
	LMMessageIDs []int                 `json:"lmMessageIds"`
	Timestamp    int64                 `json:"timestamp"`
}

func parsePositAssistantConversation(
	ctx context.Context,
	src positAssistantSource,
	machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	info, err := os.Stat(src.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	data, err := os.ReadFile(src.Path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read %s: %w", src.Path, err)
	}
	if len(data) == 0 {
		return nil, nil, nil, nil
	}
	var conv positAssistantConversation
	if err := jsonutil.Unmarshal(data, &conv); err != nil {
		return nil, nil, nil, fmt.Errorf("unmarshal %s: %w", src.Path, err)
	}

	convDir := filepath.Dir(src.Path)
	lmMessages, malformed, err := readPositAssistantLMMessages(
		ctx, filepath.Join(convDir, positAssistantLMMessagesFile),
	)
	if err != nil {
		return nil, nil, nil, err
	}

	var messages []parser.ParsedMessage
	firstMessage := ""
	nodeOrdinals := make(map[string]int)
	for _, node := range conv.Messages {
		if !node.IsActive {
			continue
		}
		nodeTime := positAssistantTime(node.Timestamp)
		for _, lmID := range node.LMMessageIDs {
			lm, ok := lmMessages[lmID]
			if !ok {
				malformed++
				continue
			}
			msg, ok, err := positAssistantMessageFromLM(lm, nodeTime, len(messages))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("parse %s: %w", src.Path, err)
			}
			if !ok {
				continue
			}
			if firstMessage == "" && msg.Role == parser.RoleUser && msg.Content != "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(msg.Content, "\n", " "), 300,
				)
			}
			if _, ok := nodeOrdinals[string(node.ID)]; !ok {
				nodeOrdinals[string(node.ID)] = msg.Ordinal
			}
			messages = append(messages, msg)
		}
	}
	if firstMessage == "" {
		firstMessage = parser.Truncate(strings.ReplaceAll(
			parser.FirstNonEmptyJSONLString(
				conv.Root.Metadata.Task, conv.Root.Summary,
			), "\n", " ",
		), 300)
	}

	startedAt := positAssistantTime(conv.Root.Timestamp)
	endedAt := startedAt
	userCount := 0
	for _, msg := range messages {
		if startedAt.IsZero() ||
			(!msg.Timestamp.IsZero() && msg.Timestamp.Before(startedAt)) {
			startedAt = msg.Timestamp
		}
		if msg.Timestamp.After(endedAt) {
			endedAt = msg.Timestamp
		}
		if msg.Role == parser.RoleUser && msg.Content != "" {
			userCount++
		}
	}

	sessionID := positAssistantIDPrefix + filepath.Base(convDir)
	events, eventMalformed, err := readPositAssistantUsageEvents(
		ctx, filepath.Join(convDir, positAssistantUsageEventsFile),
		sessionID, nodeOrdinals, endedAt,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	malformed += eventMalformed
	if len(messages) == 0 && len(events) == 0 {
		return nil, nil, nil, nil
	}
	for _, event := range events {
		eventTime, err := time.Parse(time.RFC3339Nano, event.OccurredAt)
		if err == nil && eventTime.After(endedAt) {
			endedAt = eventTime
		}
	}

	sess := &parser.ParsedSession{
		ID:               sessionID,
		Project:          src.Project,
		Machine:          machine,
		Agent:            parser.AgentPositAssistant,
		Cwd:              src.Cwd,
		GitBranch:        conv.Root.Metadata.GitBranch,
		SessionName:      conv.Root.Title,
		FirstMessage:     firstMessage,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		MalformedLines:   malformed,
		File: parser.FileInfo{
			Path:  src.Path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	if conv.Root.Metadata.Kind == "subagent" && conv.Root.Metadata.ParentTreeID != "" {
		sess.ParentSessionID = positAssistantIDPrefix + string(conv.Root.Metadata.ParentTreeID)
		sess.RelationshipType = parser.RelSubagent
	}
	// Sidecar events are supplementary to per-message usage, so session
	// token totals stay message-derived; the events reach cost accounting
	// through the usage_events table.
	parser.AccumulateMessageTokenUsage(sess, messages)
	return sess, messages, events, nil
}

// readPositAssistantLMMessages loads lm-messages.jsonl into a map keyed by
// the numeric message ID that conversation.json tree nodes reference. A
// missing transcript yields an empty map so the tree still parses.
func readPositAssistantLMMessages(
	ctx context.Context, path string,
) (map[int]gjson.Result, int, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[int]gjson.Result{}, 0, nil
		}
		return nil, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lines := make(map[int]gjson.Result)
	malformed := 0
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			malformed++
			continue
		}
		parsed := gjson.Parse(line)
		id := parsed.Get("id")
		message := parsed.Get("message")
		if !id.Exists() || !message.Exists() {
			malformed++
			continue
		}
		lines[int(id.Int())] = message
	}
	if err := lr.Err(); err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", path, err)
	}
	return lines, malformed + lr.SkippedLines(), nil
}

// readPositAssistantUsageEvents loads the usage-events.jsonl sidecar, where
// Posit Assistant records auxiliary per-request usage — cache-keepalive pings
// and classifier calls — that never appears in the lm-messages transcript.
// The sidecar is supplementary to the per-message usage, so events are
// emitted only from sidecar lines (never derived from message aggregates),
// keeping the additive messages-plus-usage-events cost queries free of
// double counting. A missing sidecar yields no events.
func readPositAssistantUsageEvents(
	ctx context.Context, path, sessionID string,
	nodeOrdinals map[string]int,
	fallbackTime time.Time,
) ([]parser.ParsedUsageEvent, int, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var events []parser.ParsedUsageEvent
	malformed := 0
	lineNo := 0
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		lineNo++
		if !gjson.Valid(line) {
			malformed++
			continue
		}
		parsed := gjson.Parse(line)
		kind := parsed.Get("kind").Str
		if parsed.Get("type").Str != "usage" || kind == "" {
			malformed++
			continue
		}
		event, err := positAssistantUsageEvent(
			parsed, kind, sessionID, lineNo, nodeOrdinals, fallbackTime,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("parse %s: %w", path, err)
		}
		events = append(events, event)
	}
	if err := lr.Err(); err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", path, err)
	}
	return events, malformed + lr.SkippedLines(), nil
}

// positAssistantUsageEvent converts one sidecar line into a request-scoped
// usage event. Token buckets get the same family normalization as message
// usage. Sidecar lines carry no identifiers, and the file is re-read whole on
// each parse, so the dedup key is synthesized from the session, the line's
// position in the append-only file, and its billing fields.
func positAssistantStrictString(res gjson.Result) (string, error) {
	if !res.Exists() || res.Type == gjson.Null || res.Type != gjson.String {
		return "", nil
	}
	var strict jsonutil.StrictString
	if err := jsonutil.Unmarshal([]byte(res.Raw), &strict); err != nil {
		return "", err
	}
	return string(strict), nil
}

func positAssistantUsageEvent(
	parsed gjson.Result,
	kind, sessionID string,
	lineNo int,
	nodeOrdinals map[string]int,
	fallbackTime time.Time,
) (parser.ParsedUsageEvent, error) {
	model := parsed.Get("modelId").Str
	input := int(parsed.Get("inputTokens").Int())
	output := int(parsed.Get("outputTokens").Int())
	cacheRead := int(parsed.Get("cacheReadTokens").Int())
	cacheWrite := int(parsed.Get("cacheWriteTokens").Int())
	if positAssistantFoldsCacheWriteIntoInput(model) {
		input += cacheWrite
		cacheWrite = 0
	}
	timestamp := parsed.Get("timestamp").Int()
	event := parser.ParsedUsageEvent{
		SessionID:                sessionID,
		Source:                   positAssistantUsageSourcePrefix + kind,
		Model:                    model,
		ProviderID:               parsed.Get("providerId").Str,
		InputTokens:              input,
		OutputTokens:             output,
		CacheCreationInputTokens: cacheWrite,
		CacheReadInputTokens:     cacheRead,
		OccurredAt: parser.TimeString(
			positAssistantTime(timestamp), fallbackTime,
		),
		DedupKey: strings.Join([]string{
			"session:" + sessionID,
			"line=" + strconv.Itoa(lineNo),
			"kind=" + kind,
			"timestamp=" + strconv.FormatInt(timestamp, 10),
			"model=" + model,
			"input_tokens=" + strconv.Itoa(input),
			"output_tokens=" + strconv.Itoa(output),
			"cache_read_tokens=" + strconv.Itoa(cacheRead),
			"cache_write_tokens=" + strconv.Itoa(cacheWrite),
			"provider_id=" + parsed.Get("providerId").Str,
		}, "|"),
	}
	anchorID, err := positAssistantStrictString(parsed.Get("anchorMessageId"))
	if err != nil {
		return parser.ParsedUsageEvent{}, err
	}
	if ordinal, ok := nodeOrdinals[anchorID]; ok {
		event.MessageOrdinal = &ordinal
	}
	return event, nil
}

// positAssistantMessageFromLM converts one Vercel AI SDK ModelMessage into a
// ParsedMessage. Returns false for roles that carry no transcript content.
func positAssistantMessageFromLM(
	message gjson.Result,
	nodeTime time.Time,
	ordinal int,
) (parser.ParsedMessage, bool, error) {
	role := message.Get("role").Str
	content := message.Get("content")
	positai := message.Get("providerOptions.providerMetadata.positai")

	timestamp := nodeTime
	if ms := positai.Get("timestamp").Int(); ms > 0 {
		timestamp = positAssistantTime(ms)
	}

	msg := parser.ParsedMessage{
		Ordinal:   ordinal,
		Timestamp: timestamp,
	}
	switch role {
	case "user":
		msg.Role = parser.RoleUser
		msg.Content = positAssistantTextContent(content)
	case "system":
		msg.Role = parser.RoleSystem
		msg.IsSystem = true
		msg.Content = positAssistantTextContent(content)
	case "assistant":
		msg.Role = parser.RoleAssistant
		if err := positAssistantFillAssistant(&msg, content, positai); err != nil {
			return parser.ParsedMessage{}, false, err
		}
	case "tool":
		msg.Role = parser.RoleTool
		toolResults, err := positAssistantToolResults(content)
		if err != nil {
			return parser.ParsedMessage{}, false, err
		}
		msg.ToolResults = toolResults
		if len(msg.ToolResults) == 0 {
			return parser.ParsedMessage{}, false, nil
		}
	default:
		return parser.ParsedMessage{}, false, nil
	}
	msg.ContentLength = len(msg.Content)
	return msg, true, nil
}

// positAssistantTextContent extracts display text from a ModelMessage content
// value, which is either a plain string or an array of typed parts.
func positAssistantTextContent(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.Str
	}
	var parts []string
	for _, part := range content.Array() {
		if part.Get("type").Str == "text" {
			if text := part.Get("text").Str; text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func positAssistantFillAssistant(
	msg *parser.ParsedMessage,
	content, positai gjson.Result,
) error {
	var textParts, thinkingParts []string
	if content.Type == gjson.String {
		textParts = append(textParts, content.Str)
	}
	for _, part := range content.Array() {
		switch part.Get("type").Str {
		case "text":
			if text := part.Get("text").Str; text != "" {
				textParts = append(textParts, text)
			}
		case "reasoning":
			if text := part.Get("text").Str; text != "" {
				thinkingParts = append(thinkingParts, text)
			}
		case "tool-call":
			tc, ok, err := positAssistantToolCall(part)
			if err != nil {
				return err
			}
			if ok {
				msg.ToolCalls = append(msg.ToolCalls, tc)
			}
		}
	}
	msg.Content = strings.TrimSpace(
		positAssistantSummaryTagRe.ReplaceAllString(
			strings.Join(textParts, "\n"), "",
		),
	)
	msg.ThinkingText = strings.Join(thinkingParts, "\n\n")
	msg.HasThinking = len(thinkingParts) > 0
	msg.HasToolUse = len(msg.ToolCalls) > 0
	msg.Model = positai.Get("modelId").Str
	msg.ProviderID = positai.Get("providerId").Str
	// Posit Assistant stamps the thinking effort it requested on each
	// assistant message. Keep the value as written, including "off".
	msg.ReasoningEffort = positai.Get("thinkingEffort").Str
	positAssistantFillTokenUsage(msg, positai.Get("usage"))
	return nil
}

func positAssistantToolCall(part gjson.Result) (parser.ParsedToolCall, bool, error) {
	name := part.Get("toolName").Str
	if name == "" {
		return parser.ParsedToolCall{}, false, nil
	}
	toolCallID, err := positAssistantStrictString(part.Get("toolCallId"))
	if err != nil {
		return parser.ParsedToolCall{}, false, err
	}
	input := part.Get("input")
	inputJSON := jsonutil.SanitizeRawJSON(jsontext.Value(input.Raw))
	tc := parser.ParsedToolCall{
		ToolUseID: toolCallID,
		ToolName:  name,
		Category:  parser.NormalizeToolCategory(name),
		InputJSON: inputJSON,
	}
	switch tc.Category {
	case "Read", "Edit", "Write":
		tc.FilePath = parser.ResolveFilePathFromJSON(inputJSON)
	}
	if name == "skill" {
		tc.SkillName = parser.FirstNonEmptyJSONLString(
			input.Get("skill").Str, input.Get("name").Str,
		)
	}
	return tc, true, nil
}

func positAssistantToolResults(content gjson.Result) ([]parser.ParsedToolResult, error) {
	var results []parser.ParsedToolResult
	for _, part := range content.Array() {
		if part.Get("type").Str != "tool-result" {
			continue
		}
		toolCallID, err := positAssistantStrictString(part.Get("toolCallId"))
		if err != nil {
			return nil, err
		}
		output := part.Get("output")
		results = append(results, parser.ParsedToolResult{
			ToolUseID:     toolCallID,
			ContentLength: len(output.Get("value").Str),
			ContentRaw:    jsonutil.SanitizeRawJSON(jsontext.Value(output.Raw)),
		})
	}
	return results, nil
}

// positAssistantFoldsCacheWriteIntoInput reports whether Posit Assistant's
// cacheWriteTokens bucket is the inferred uncached prompt remainder for the
// model family, rather than a separately billed cache creation. Missing and
// unrecognized model identities fail closed and preserve the producer's
// original bucket labels.
func positAssistantFoldsCacheWriteIntoInput(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = model[slash+1:]
	}
	return strings.HasPrefix(model, "glm-") ||
		strings.HasPrefix(model, "gemma-") ||
		strings.HasPrefix(model, "kimi-")
}

// positAssistantFillTokenUsage maps positai usage metadata onto the message.
// ContextTokens counts the full prompt context (fresh input plus cache reads
// and persisted cache writes), matching the Claude parser's attribution. For
// known auto-cached non-Anthropic families, the persisted cache-write bucket
// is folded into uncached input before TokenUsage is re-emitted with
// Claude-style snake_case keys for downstream presence and cost consumers.
func positAssistantFillTokenUsage(msg *parser.ParsedMessage, usage gjson.Result) {
	if !usage.Exists() {
		return
	}
	tokenUsage := make(map[string]int, 4)
	input, output, cacheRead, cacheWrite := 0, 0, 0, 0

	inputField := usage.Get("inputTokens")
	if inputField.Exists() {
		input = int(inputField.Int())
		tokenUsage["input_tokens"] = input
	}
	outputField := usage.Get("outputTokens")
	if outputField.Exists() {
		output = int(outputField.Int())
		tokenUsage["output_tokens"] = output
	}
	cacheReadField := usage.Get("cacheReadTokens")
	if cacheReadField.Exists() {
		cacheRead = int(cacheReadField.Int())
		tokenUsage["cache_read_input_tokens"] = cacheRead
	}
	cacheWriteField := usage.Get("cacheWriteTokens")
	if cacheWriteField.Exists() {
		cacheWrite = int(cacheWriteField.Int())
		if positAssistantFoldsCacheWriteIntoInput(msg.Model) {
			tokenUsage["input_tokens"] = input + cacheWrite
		} else {
			tokenUsage["cache_creation_input_tokens"] = cacheWrite
		}
	}
	if len(tokenUsage) == 0 {
		return
	}

	msg.HasContextTokens = inputField.Exists() ||
		cacheReadField.Exists() ||
		cacheWriteField.Exists()
	msg.HasOutputTokens = outputField.Exists()
	msg.TokenPresenceKnown = true
	msg.ContextTokens = input + cacheRead + cacheWrite
	msg.OutputTokens = output

	tokenUsageJSON, err := jsonutil.Marshal(tokenUsage, json.Deterministic(true))
	if err == nil {
		msg.TokenUsage = tokenUsageJSON
	}
}

func positAssistantTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func positAssistantProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
