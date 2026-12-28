package evener

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

const evenerTranscriptSuffix = ".transcript.jsonl"

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return evenerProviderFactory{sourceset.NewSourceSetFactory(def, evenerProviderCapabilities(), func(cfg parser.ProviderConfig) sourceset.SourceSet {
		return evenerSourceSet{SingleFileSourceSet: sourceset.NewSingleFileSourceSet(def.Type, cfg.Roots,
			sourceset.WithStreamingFileDiscovery(evenerDiscoverEach),
			sourceset.WithFileWatchRoots(evenerWatchRoots),
			sourceset.WithFileChangedPathClassifier(evenerClassifyPath),
			sourceset.WithFileLookup(evenerFindFile),
			sourceset.WithFileFingerprint(evenerFingerprintSource),
			sourceset.WithFileParse(evenerParseFile),
		), remote: cfg.PathRewriter != nil}
	})}
}

type evenerSourceSet struct {
	sourceset.SingleFileSourceSet
	remote bool
}

func (s evenerSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return parser.CollectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s evenerSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for index, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		if parser.IsS3URI(root) {
			continue
		}
		err := evenerDiscoverEach(ctx, root, func(match sourceset.SingleFileMatch) error {
			// Compare configured roots rather than retaining every discovered source.
			for _, earlier := range s.Roots[:index] {
				if _, ok := evenerClassifyPath(earlier, match.Path, false); ok {
					return nil
				}
			}
			return yield(s.SourceRef(root, match))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s evenerSourceSet) SourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	sources, err := s.SingleFileSourceSet.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if s.remote && (strings.HasSuffix(req.Path, evenerTranscriptSuffix) || strings.HasSuffix(req.Path, ".meta.json")) {
		// Remote delta imports have no periodic reconciliation to revisit
		// children when a parent transcript or its metadata changes. Returning
		// no exact sources requests the existing provider-local fallback.
		return nil, nil
	}
	return sources, nil
}

func evenerDiscoverEach(ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error) error {
	// Visit only session directories, with bounded batches even for flat archives.
	scanSessions := func(dir string) error {
		return parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), evenerTranscriptSuffix) {
				return nil
			}
			if match, ok := evenerClassifyPath(root, filepath.Join(dir, entry.Name()), false); ok {
				if err := yield(match); err != nil {
					return parser.DiscoveryYieldError{Cause: err}
				}
			}
			return nil
		})
	}
	dir := filepath.Join(root, "sessions")
	if filepath.Base(root) == "sessions" {
		dir = root
	}
	if err := scanSessions(dir); err != nil {
		if cause, ok := parser.DiscoveryYieldCause(err); ok {
			return cause
		}
		if !os.IsNotExist(err) || errors.Is(err, parser.ErrStreamingDirectoryChanged) {
			return err
		}
	}
	err := parser.StreamDirectoryEntries(ctx, filepath.Join(root, "projects"), func(project os.DirEntry) error {
		if !project.IsDir() {
			return nil
		}
		err := scanSessions(filepath.Join(root, "projects", project.Name(), "sessions"))
		if _, ok := parser.DiscoveryYieldCause(err); ok {
			return err
		}
		if os.IsNotExist(err) && !errors.Is(err, parser.ErrStreamingDirectoryChanged) {
			return nil
		}
		return err
	})
	if cause, ok := parser.DiscoveryYieldCause(err); ok {
		return cause
	}
	if os.IsNotExist(err) && !errors.Is(err, parser.ErrStreamingDirectoryChanged) {
		return nil
	}
	return err
}

func evenerWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{Path: root, Recursive: true, IncludeGlobs: []string{"*.transcript.jsonl", "*.meta.json"}, DebounceKey: "evener:" + root})
	}
	return out
}

func evenerMetadataPath(path string) string {
	return strings.TrimSuffix(path, evenerTranscriptSuffix) + ".meta.json"
}

func EvenerSafeID(id string) bool {
	return parser.IsSafeSinglePathComponent(id) && !strings.ContainsAny(id, "\\:\x00")
}

func evenerClassifyPath(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
	root, path = filepath.Clean(root), filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	if stem, ok := strings.CutSuffix(path, ".meta.json"); ok {
		path = stem + evenerTranscriptSuffix
		rel = strings.TrimSuffix(rel, ".meta.json") + evenerTranscriptSuffix
	}
	id, ok := strings.CutSuffix(filepath.Base(path), evenerTranscriptSuffix)
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	if !EvenerSafeID(id) {
		return sourceset.SingleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	valid := len(parts) == 4 && parts[0] == "projects" && parts[2] == "sessions" ||
		len(parts) == 2 && parts[0] == "sessions" || len(parts) == 1 && filepath.Base(root) == "sessions"
	if !valid || (!allowMissing && !parser.IsRegularFile(path)) {
		return sourceset.SingleFileMatch{}, false
	}
	// A valid lexical layout must not follow a symlink into another source root.
	resolvedRoot, rootErr := filepath.EvalSymlinks(root)
	resolvedDir, dirErr := filepath.EvalSymlinks(filepath.Dir(path))
	if rootErr == nil && dirErr == nil && resolvedRoot != resolvedDir && !parser.PathUnderRoot(resolvedRoot, resolvedDir) {
		return sourceset.SingleFileMatch{}, false
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return sourceset.SingleFileMatch{}, false
	}
	return sourceset.SingleFileMatch{Path: path}, true
}

func evenerFindFile(ctx context.Context, root, id string) (sourceset.SingleFileMatch, bool) {
	if !EvenerSafeID(id) {
		return sourceset.SingleFileMatch{}, false
	}
	var found sourceset.SingleFileMatch
	// The lookup reads directory names only; it never parses unrelated sessions.
	_ = evenerDiscoverEach(ctx, root, func(match sourceset.SingleFileMatch) error {
		if strings.TrimSuffix(filepath.Base(match.Path), evenerTranscriptSuffix) == id {
			found = match
		}
		return nil
	})
	return found, found.Path != ""
}

func (s evenerSourceSet) FindSource(ctx context.Context, req parser.FindSourceRequest) (parser.SourceRef, bool, error) {
	if req.RawSessionID != "" && !EvenerSafeID(req.RawSessionID) {
		return parser.SourceRef{}, false, nil
	}
	// Stored paths are hints, not permission to return another session's file.
	for _, hint := range []*string{&req.StoredFilePath, &req.FingerprintKey} {
		if *hint != "" && req.RawSessionID != "" && strings.TrimSuffix(filepath.Base(*hint), evenerTranscriptSuffix) != req.RawSessionID {
			*hint = ""
		}
	}
	return s.SingleFileSourceSet.FindSource(ctx, req)
}

func (s evenerSourceSet) ComputeMultiFileStatHash(path string) uint64 {
	meta := evenerMetadataPath(path)
	if info, err := os.Lstat(meta); err == nil && !info.Mode().IsRegular() {
		return 0
	}
	parent, err := evenerParentTranscriptPath(path)
	if err != nil {
		return 0
	}
	parentMeta := ""
	if parent != "" {
		parentMeta = evenerMetadataPath(parent)
		info, err := os.Lstat(parentMeta)
		if err != nil && !os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
			return 0
		}
	}
	if evenerParentFileInfo(parent) == nil {
		parent = ""
	}
	return parser.FileStatTupleDigest(0xE7, path, meta, parent, parentMeta)
}

// evenerParentFileInfo excludes symlinks before either freshness path reads
// an optional parent; unverifiable parents leave the child's history intact.
func evenerParentFileInfo(path string) os.FileInfo {
	if path == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return info
}

func evenerFingerprintSource(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
	info, err := os.Lstat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if !info.Mode().IsRegular() {
		return parser.SourceFingerprint{}, errors.New("evener transcript is not a regular file")
	}
	// The warm stat-digest gate uses the primary transcript's mtime. Metadata
	// freshness is represented by the per-file digest and required content hash.
	fp := parser.SourceFingerprint{Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}
	h := sha256.New()
	if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "transcript", src.Path, info); err != nil {
		return parser.SourceFingerprint{}, err
	}
	meta := evenerMetadataPath(src.Path)
	mi, err := os.Lstat(meta)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return parser.SourceFingerprint{}, err
	default:
		if !mi.Mode().IsRegular() {
			return parser.SourceFingerprint{}, errors.New("evener metadata is not a regular file")
		}
		fp.Size += mi.Size()
		if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "metadata", meta, mi); err != nil {
			return parser.SourceFingerprint{}, err
		}
	}
	// Fork prefix validation reads one immediate parent. Its arrival, removal,
	// or rewrite must invalidate the child without counting parent bytes as
	// part of the child raw source.
	parent, err := evenerParentTranscriptPath(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if parent != "" {
		for _, dependency := range []struct{ label, path string }{
			{"parent", parent},
			{"parent_metadata", evenerMetadataPath(parent)},
		} {
			info, err := os.Lstat(dependency.path)
			switch {
			case os.IsNotExist(err):
				_, _ = fmt.Fprintf(h, "%s:missing\n", dependency.label)
			case err != nil || !info.Mode().IsRegular():
				_, _ = fmt.Fprintf(h, "%s:unavailable\n", dependency.label)
			default:
				if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, dependency.label, dependency.path, info); err != nil {
					// Missing metadata permits parent import; inaccessible
					// metadata does not. Keep their freshness markers distinct.
					_, _ = fmt.Fprintf(h, "%s:unavailable\n", dependency.label)
				}
			}
		}
	}
	fp.Hash = hex.EncodeToString(h.Sum(nil))
	return fp, nil
}

func evenerParseFile(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseEvenerSession(ctx, src.Path, req.Machine)
	if err != nil || sess == nil {
		return nil, nil, err
	}
	// A full provider parse owns the source title, including metadata removal.
	sess.SessionNamePresent = true
	if req.Fingerprint.Hash != "" {
		sess.File.Size = req.Fingerprint.Size
		sess.File.Mtime = req.Fingerprint.MTimeNS
		sess.File.Hash = req.Fingerprint.Hash
	}
	return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil, nil
}

func (s evenerSourceSet) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if req.Fingerprint.Hash == "" {
		fingerprint, err := s.Fingerprint(ctx, req.Source)
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		req.Fingerprint = fingerprint
	}
	out, err := s.SingleFileSourceSet.Parse(ctx, req)
	if err != nil {
		return out, err
	}
	for _, result := range out.Results {
		if result.Result.Session.IsTruncated {
			// A writer may have replaced the file with a shorter unfinished
			// transcript. Do not replace archived history until it is framed.
			return parser.ParseOutcome{ResultSetComplete: false}, nil
		}
	}
	out.ForceReplace = len(out.Results) > 0
	return out, nil
}

func evenerProviderCapabilities() parser.Capabilities {
	caps := sourceset.JSONLFileProviderSourceCapabilities()
	caps.CompositeFingerprint = parser.CapabilitySupported
	caps.ForceReplaceOnParse = parser.CapabilitySupported
	caps.MultiFileStatHash = parser.CapabilitySupported
	return parser.Capabilities{
		RawCapture: parser.RawCaptureCapabilities{
			Support: parser.CapabilitySupported,
			Shape:   parser.RawCaptureShapeFiles,
			Append:  parser.RawCaptureAppendMany,
		},
		Source: caps,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{FingerprintHashRequiredForFreshness: true},
	}
}

// The provider adapter exposes physical companions to the existing raw capture
// pipeline. The source set remains responsible for normalized session parsing.
type evenerProviderFactory struct{ parser.ProviderFactory }

func (f evenerProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &evenerProvider{f.ProviderFactory.NewProvider(cfg).(*sourceset.SourceSetProvider)}
}

type evenerProvider struct{ *sourceset.SourceSetProvider }

var _ parser.StreamingRawCaptureSourceProvider = (*evenerProvider)(nil)

func (p *evenerProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(parser.SourceRef) error) (bool, error) {
	err := p.DiscoverEach(parser.WithRawCaptureStreamingTraversal(ctx), yield)
	return err == nil, err
}

func (p *evenerProvider) PlanRawCapture(ctx context.Context, source parser.SourceRef) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(sourceset.SingleFileSource)
	if !ok || src.Root == "" || src.Path == "" || parser.IsS3URI(src.Root) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("evener source is not a local discovered transcript")
	}
	if _, ok := evenerClassifyPath(src.Root, src.Path, false); !ok {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("evener source is outside its configured layout")
	}
	captureRoot := src.Root
	if filepath.Base(captureRoot) == "sessions" {
		// Retain the sessions directory in custody so discovery recognizes
		// the layout after materialization under an arbitrary worker root.
		captureRoot = filepath.Dir(captureRoot)
	}
	plan := parser.RawCapturePlan{ConfiguredRoot: src.Root, CaptureRoot: captureRoot, SourceKey: source.Key}
	paths := []string{src.Path, evenerMetadataPath(src.Path)}
	// Parsing verifies copied fork history against one immediate parent and
	// its metadata. Preserve those inputs without following the parent's forks.
	// Invalid child metadata is still captured; parsing reports its error.
	if parent, err := evenerParentTranscriptPath(src.Path); err == nil && evenerParentFileInfo(parent) != nil {
		parentMeta := evenerMetadataPath(parent)
		info, err := os.Lstat(parentMeta)
		if os.IsNotExist(err) || err == nil && info.Mode().IsRegular() {
			paths = append(paths, parent, parentMeta)
		}
	}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) && path != src.Path {
			continue
		}
		if err != nil {
			return parser.RawCapturePlan{}, err
		}
		if !info.Mode().IsRegular() {
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("evener capture source is not a regular file")
		}
		rel, err := filepath.Rel(captureRoot, path)
		if err != nil {
			return parser.RawCapturePlan{}, err
		}
		plan.Entries = append(plan.Entries, parser.RawCaptureEntry{
			Path: filepath.ToSlash(rel), LocalPath: path,
			Appendable: strings.HasSuffix(path, evenerTranscriptSuffix),
		})
	}
	return plan, nil
}
