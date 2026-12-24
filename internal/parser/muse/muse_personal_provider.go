package muse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func NewMusePersonalProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return musePersonalProviderFactory{sourceset.NewSourceSetFactory(def, musePersonalProviderCapabilities(), func(cfg parser.ProviderConfig) sourceset.SourceSet {
		return musePersonalSourceSet{sourceset.NewSingleFileSourceSet(def.Type, cfg.Roots,
			sourceset.WithStreamingFileDiscovery(musePersonalDiscoverEach),
			sourceset.WithFileWatchRoots(func(roots []string) []parser.WatchRoot {
				var out []parser.WatchRoot
				for _, root := range roots {
					out = append(out, parser.WatchRoot{Path: root, Recursive: true, MaxDepth: 2, IncludeGlobs: []string{"*.jsonl", "sessions.json"}, DebounceKey: "muse-personal:" + root})
				}
				return out
			}),
			sourceset.WithFileChangedPathClassifier(musePersonalClassifyPath),
			sourceset.WithFileLookup(func(ctx context.Context, root, id string) (sourceset.SingleFileMatch, bool) {
				match, _ := musePersonalFindFile(ctx, root, id)
				return match, match.Path != ""
			}),
			sourceset.WithFileFingerprint(musePersonalFingerprintSource),
			sourceset.WithFileParse(musePersonalFileParser),
		)}
	})}
}

type musePersonalSourceSet struct{ sourceset.SingleFileSourceSet }

// MusePersonalSessionFileShape recognizes only transcript/index paths relative
// to a configured agents root. Remote transport uses it to validate stale files.
func MusePersonalSessionFileShape(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) == 3 && strings.HasPrefix(parts[0], "agent-") && musePersonalUUID(strings.TrimPrefix(parts[0], "agent-")) && parts[1] == "sessions" && (parts[2] == "sessions.json" || strings.HasSuffix(parts[2], ".jsonl") && musePersonalUUID(strings.TrimSuffix(parts[2], ".jsonl")))
}

func musePersonalClassifyPath(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
	match, ok, _ := musePersonalInspectPath(root, path, allowMissing)
	return match, ok
}

// Keep uncertain reads separate from positively foreign or absent paths. Raw
// reconciliation must not infer deletion from an unfinished rewrite or I/O error.
func musePersonalInspectPath(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool, error) {
	root, path = filepath.Clean(root), filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok || !MusePersonalSessionFileShape(rel) || filepath.Base(path) == "sessions.json" {
		return sourceset.SingleFileMatch{}, false, nil
	}
	for _, candidate := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path), path} {
		info, err := os.Lstat(candidate)
		if os.IsNotExist(err) {
			if allowMissing {
				continue
			}
			return sourceset.SingleFileMatch{}, false, nil
		}
		if err != nil {
			return sourceset.SingleFileMatch{}, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || candidate == path && !info.Mode().IsRegular() || candidate != path && !info.IsDir() {
			return sourceset.SingleFileMatch{}, false, nil
		}
	}
	if !allowMissing {
		f, err := os.Open(path)
		if os.IsNotExist(err) {
			return sourceset.SingleFileMatch{}, false, nil
		}
		if err != nil {
			return sourceset.SingleFileMatch{}, false, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return sourceset.SingleFileMatch{}, false, err
		}
		if !info.Mode().IsRegular() {
			return sourceset.SingleFileMatch{}, false, nil
		}
		if _, err = musePersonalReadHeader(f, path); err != nil {
			if errors.Is(err, errMusePersonalInvalidHeader) {
				return sourceset.SingleFileMatch{}, false, nil
			}
			return sourceset.SingleFileMatch{}, false, err
		}
	}
	return sourceset.SingleFileMatch{Path: path}, true, nil
}

func musePersonalDiscoverEach(ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error) error {
	if parser.IsS3URI(root) {
		return nil
	}
	var incomplete error
	err := parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "agent-") || !musePersonalUUID(strings.TrimPrefix(entry.Name(), "agent-")) {
			return nil
		}
		dir := filepath.Join(root, entry.Name(), "sessions")
		err := musePersonalScanSessions(ctx, root, dir, func(match sourceset.SingleFileMatch) error {
			if err := yield(match); err != nil {
				return parser.DiscoveryYieldError{Cause: err}
			}
			return nil
		})
		if err != nil {
			if _, ok := parser.DiscoveryYieldCause(err); ok {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if cause, ok := parser.DiscoveryYieldCause(err); ok {
			return cause
		}
		incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryError(
			parser.AgentMusePersonal, "read agents directory "+root, err,
		))
	}
	return incomplete
}

func musePersonalScanSessions(ctx context.Context, root, dir string, yield func(sourceset.SingleFileMatch) error) error {
	safe, err := musePersonalSessionsDir(root, dir)
	if err != nil {
		return parser.IncompleteDiscoveryError(
			parser.AgentMusePersonal, "inspect sessions directory "+dir, err,
		)
	}
	if !safe {
		return nil
	}
	var incomplete error
	err = parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		match, ok, err := musePersonalInspectPath(root, filepath.Join(dir, entry.Name()), false)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryError(
				parser.AgentMusePersonal, "inspect transcript "+filepath.Join(dir, entry.Name()), err,
			))
			return nil
		}
		if ok {
			if err := yield(match); err != nil {
				return parser.DiscoveryYieldError{Cause: err}
			}
		}
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if cause, ok := parser.DiscoveryYieldCause(err); ok {
			return parser.DiscoveryYieldError{Cause: cause}
		}
		incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryError(
			parser.AgentMusePersonal, "read sessions directory "+dir, err,
		))
	}
	return incomplete
}

func musePersonalFindFile(ctx context.Context, root, id string) (sourceset.SingleFileMatch, error) {
	if !musePersonalUUID(id) {
		return sourceset.SingleFileMatch{}, nil
	}
	var found sourceset.SingleFileMatch
	err := musePersonalDiscoverEach(ctx, root, func(match sourceset.SingleFileMatch) error {
		if strings.TrimSuffix(filepath.Base(match.Path), ".jsonl") == id {
			found = match
		}
		return nil
	})
	return found, err
}

func musePersonalFingerprintSource(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
	_, ok, err := musePersonalInspectPath(src.Root, src.Path, false)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if !ok {
		return parser.SourceFingerprint{}, errors.New("invalid Muse Personal source")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fp := parser.SourceFingerprint{Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}
	h := sha256.New()
	if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "transcript", src.Path, info); err != nil {
		return parser.SourceFingerprint{}, err
	}
	f, err := os.Open(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	header, err := musePersonalReadHeader(f, src.Path)
	_ = f.Close()
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	updates, err := musePersonalIndexUpdates(ctx, src.Path, header)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	// Empty and unusable indexes share a stable absence marker. Shared file
	// stats and unrelated bytes never invalidate this session's projection.
	_, _ = h.Write([]byte("index-updates:"))
	for _, updated := range updates {
		_, _ = h.Write([]byte(updated.UTC().Format(time.RFC3339Nano) + "\n"))
	}
	fp.Hash = hex.EncodeToString(h.Sum(nil))
	return fp, nil
}

func musePersonalFileParser(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
	_, ok, err := musePersonalInspectPath(src.Root, src.Path, false)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, errors.New("invalid Muse Personal source")
	}
	sess, msgs, err := parseMusePersonalSession(ctx, src.Path, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	sess.File.Size = req.Fingerprint.Size
	sess.File.Mtime = req.Fingerprint.MTimeNS
	sess.File.Hash = req.Fingerprint.Hash
	return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil, nil
}

func (s musePersonalSourceSet) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if req.Fingerprint.Hash == "" {
		fp, err := s.Fingerprint(ctx, req.Source)
		if errors.Is(err, errMusePersonalIncompleteHeader) {
			return parser.ParseOutcome{ResultSetComplete: false}, nil
		}
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		req.Fingerprint = fp
	}
	out, err := s.SingleFileSourceSet.Parse(ctx, req)
	if errors.Is(err, errMusePersonalIncompleteHeader) {
		return parser.ParseOutcome{ResultSetComplete: false}, nil
	}
	if err != nil {
		return out, err
	}
	for _, r := range out.Results {
		if r.Result.Session.IsTruncated {
			return parser.ParseOutcome{ResultSetComplete: false}, nil
		}
	}
	out.ForceReplace = len(out.Results) > 0
	return out, nil
}

func musePersonalProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.CompositeFingerprint = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.MultiFileStatHash = parser.CapabilitySupported
	return parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeFiles, Append: parser.RawCaptureAppendMany}, Source: source, Content: parser.ContentCapabilities{FirstMessage: parser.CapabilitySupported, Relationships: parser.CapabilitySupported, Subagents: parser.CapabilitySupported, Thinking: parser.CapabilitySupported, ToolCalls: parser.CapabilitySupported, ToolResults: parser.CapabilitySupported, ToolResultEvents: parser.CapabilitySupported, MalformedLineCount: parser.CapabilitySupported, TruncationStatus: parser.CapabilitySupported}, Sync: parser.ProviderSyncSemantics{FingerprintHashRequiredForFreshness: true, PartialDiscovery: true, BatchFingerprintCache: true}}
}

func (s musePersonalSourceSet) sourceRef(root string, match sourceset.SingleFileMatch) parser.SourceRef {
	ref := s.SingleFileSourceSet.SourceRef(root, match)
	ref.Key = "muse-personal:" + strings.TrimSuffix(filepath.Base(match.Path), ".jsonl")
	return ref
}

func (s musePersonalSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	err := s.DiscoverEach(ctx, func(source parser.SourceRef) error {
		parser.AddJSONLSource(source, &sources, seen)
		return nil
	})
	parser.SortJSONLSources(sources)
	return sources, err
}

func (s musePersonalSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) (resultErr error) {
	seen, err := parser.NewDiscoveryDiskMapForContext(ctx)
	if err != nil {
		return parser.IncompleteDiscoveryError(parser.AgentMusePersonal, "track session identities", err)
	}
	defer func() { resultErr = errors.Join(resultErr, seen.Close()) }()
	var incomplete error
	for i, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return err
		}
		err := musePersonalDiscoverEach(ctx, root, func(match sourceset.SingleFileMatch) error {
			for _, earlier := range s.Roots[:i] {
				if _, ok := musePersonalClassifyPath(earlier, match.Path, false); ok {
					return nil
				}
			}
			source := s.sourceRef(root, match)
			inserted, err := seen.PutIfAbsent(ctx, source.Key, match.Path)
			if err != nil {
				return err
			}
			if !inserted {
				incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryError(parser.AgentMusePersonal, "duplicate session identity", fmt.Errorf("duplicate source %s", source.Key)))
				return nil
			}
			if err := yield(source); err != nil {
				return parser.DiscoveryYieldError{Cause: err}
			}
			return nil
		})
		if err != nil {
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return cause
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
	}
	return incomplete
}

func (s musePersonalSourceSet) FindSource(ctx context.Context, req parser.FindSourceRequest) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	if req.RawSessionID != "" && !musePersonalUUID(req.RawSessionID) {
		return parser.SourceRef{}, false, nil
	}
	for _, hint := range []string{req.StoredFilePath, req.FingerprintKey} {
		if req.RawSessionID != "" && strings.TrimSuffix(filepath.Base(hint), ".jsonl") != req.RawSessionID {
			continue
		}
		for _, root := range s.Roots {
			if match, ok := musePersonalClassifyPath(root, hint, false); ok {
				return s.sourceRef(root, match), true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	var incomplete error
	for _, root := range s.Roots {
		found, err := musePersonalFindFile(ctx, root, req.RawSessionID)
		if ctx.Err() != nil {
			return parser.SourceRef{}, false, ctx.Err()
		}
		if found.Path != "" {
			return s.sourceRef(root, found), true, nil
		}
		if err != nil {
			incomplete = errors.Join(incomplete, err)
		}
	}
	return parser.SourceRef{}, false, incomplete
}

func musePersonalSessionsDir(root, dir string) (bool, error) {
	rel, ok := parser.RelUnder(root, dir)
	if !ok {
		return false, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "agent-") || !musePersonalUUID(strings.TrimPrefix(parts[0], "agent-")) || parts[1] != "sessions" {
		return false, nil
	}
	for _, path := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, nil
		}
	}
	return true, nil
}

func (s musePersonalSourceSet) SourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.Roots {
		if req.WatchRoot != "" && !parser.SamePath(root, req.WatchRoot) && !parser.PathUnderRoot(root, req.WatchRoot) {
			continue
		}
		if filepath.Base(req.Path) == "sessions.json" {
			dir := filepath.Dir(req.Path)
			safe, err := musePersonalSessionsDir(root, dir)
			if err != nil {
				return nil, err
			}
			if !safe {
				continue
			}
			var out []parser.SourceRef
			err = musePersonalScanSessions(ctx, root, dir, func(match sourceset.SingleFileMatch) error { out = append(out, s.sourceRef(root, match)); return nil })
			return out, err
		}
		if match, ok := musePersonalClassifyPath(root, req.Path, sourceset.JSONLMissingPathFallbackAllowed(req)); ok {
			return []parser.SourceRef{s.sourceRef(root, match)}, nil
		}
	}
	return nil, nil
}

func (s musePersonalSourceSet) ComputeMultiFileStatHash(path string) uint64 {
	// The engine caches a rootless probe provider for this optional interface.
	// Validate the path's own bounded layout rather than configured s.roots.
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	if _, ok := musePersonalClassifyPath(root, path, false); !ok {
		return 0
	}
	index := filepath.Join(filepath.Dir(path), "sessions.json")
	if info, err := os.Lstat(index); err == nil && !info.Mode().IsRegular() {
		return 0
	}
	return parser.FileStatTupleDigest(0xD5, path, index)
}

type musePersonalProviderFactory struct{ parser.ProviderFactory }

func (f musePersonalProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &musePersonalProvider{f.ProviderFactory.NewProvider(cfg).(*sourceset.SourceSetProvider)}
}

type musePersonalProvider struct{ *sourceset.SourceSetProvider }

var _ parser.StreamingRawCaptureSourceProvider = (*musePersonalProvider)(nil)

func (p *musePersonalProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(parser.SourceRef) error) (bool, error) {
	err := p.DiscoverEach(parser.WithRawCaptureStreamingTraversal(ctx), yield)
	return err == nil, err
}

func (p *musePersonalProvider) PlanRawCapture(ctx context.Context, source parser.SourceRef) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(sourceset.SingleFileSource)
	if !ok || src.Root == "" || parser.IsS3URI(src.Root) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Muse Personal source is not a local discovered transcript")
	}
	if _, ok := musePersonalClassifyPath(src.Root, src.Path, false); !ok {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Muse Personal source is outside its configured layout")
	}
	expectedKey := "muse-personal:" + strings.TrimSuffix(filepath.Base(src.Path), ".jsonl")
	if source.Key != expectedKey {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Muse Personal source identity does not match its transcript")
	}
	plan := parser.RawCapturePlan{ConfiguredRoot: src.Root, CaptureRoot: src.Root, SourceKey: source.Key}
	for _, path := range []string{src.Path, filepath.Join(filepath.Dir(src.Path), "sessions.json")} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) && path != src.Path {
			continue
		}
		if err != nil {
			return parser.RawCapturePlan{}, err
		}
		if !info.Mode().IsRegular() {
			// Parsing ignores an index that is not a regular file, so capture
			// keeps the transcript without it.
			if path != src.Path {
				continue
			}
			return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("Muse Personal capture input is not a regular file")
		}
		rel, err := filepath.Rel(src.Root, path)
		if err != nil {
			return parser.RawCapturePlan{}, err
		}
		plan.Entries = append(plan.Entries, parser.RawCaptureEntry{Path: filepath.ToSlash(rel), LocalPath: path, Appendable: path == src.Path})
	}
	return plan, nil
}
