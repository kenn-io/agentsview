package parser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
)

func fxSessionIDValid(id string) bool {
	if len(id) == 0 || len(id) > 255 || id == "." || id == ".." || strings.EqualFold(id, "v2") {
		return false
	}
	for _, c := range []byte(id) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func newFxProviderFactory(def AgentDef) ProviderFactory {
	caps := Capabilities{
		Source: jsonlFileProviderSourceCapabilities(),
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Relationships:        CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			AggregateUsageEvents: CapabilitySupported,
			Model:                CapabilitySupported,
		},
	}
	caps.Source.ForceReplaceOnParse = CapabilitySupported
	caps.Sync.FingerprintHashRequiredForFreshness = true
	return fxProviderFactory{NewSourceSetFactory(def, caps, func(cfg ProviderConfig) SourceSet {
		return NewDirectoryJSONLSourceSet(AgentFx, cfg.Roots,
			WithDescendPath(func(root, path string) bool {
				return filepath.Dir(path) == filepath.Clean(root) && fxSessionIDValid(filepath.Base(path))
			}),
			WithIncludePath(func(_, path string) bool {
				return filepath.Base(path) == "events.jsonl"
			}),
			WithLookupIDValid(fxSessionIDValid),
			WithSessionIDFromPath(func(_, path string) string { return filepath.Base(filepath.Dir(path)) }),
			WithProjectHint(func(_, _ string) string { return "" }),
			WithCompanionFiles(fxCompanionFiles),
			WithJSONLContentExcluded(func(ctx context.Context, path string, matches func(string) bool) (bool, error) {
				dir := filepath.Join(filepath.Dir(path), "tool-results")
				entries, err := os.ReadDir(dir)
				if os.IsNotExist(err) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				possible := false
				for _, entry := range entries {
					if !entry.IsDir() && matches(filepath.Join(dir, entry.Name())) {
						possible = true
						break
					}
				}
				if !possible {
					return false, nil
				}
				paths, err := fxArtifactPaths(ctx, path)
				if err != nil {
					return false, err
				}
				for _, candidate := range paths {
					if matches(candidate) {
						return true, nil
					}
				}
				return false, nil
			}),
			WithOptionalCompanion(func(path string) bool {
				return filepath.Base(path) == "usage-v2.json" || filepath.Base(path) == "tool-results"
			}, "tool-results"),
			WithCompanionTranscript(fxCompanionTranscript),
			WithParseFile(fxParseFile),
			WithForceReplace(),
			WithContentHashing(),
		)
	})}
}

type fxProviderFactory struct {
	ProviderFactory
}

func (f fxProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	return &fxSessionProvider{f.ProviderFactory.NewProvider(cfg).(*SourceSetProvider)}
}

type fxSessionProvider struct {
	*SourceSetProvider
}

func (p *fxSessionProvider) ParseSourceSize(ctx context.Context, source SourceRef) (int64, error) {
	path, ok, err := p.sources.(DirectoryJSONLSourceSet).pathFromSource(ctx, source)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("fx source path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil || info == nil {
		return 0, err
	}
	size := info.Size()
	for _, companion := range fxCompanionFiles(path) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		info, err := os.Lstat(companion)
		if filepath.Base(companion) != "tool-results" {
			info, err = os.Stat(companion)
		}
		if err != nil || info == nil {
			continue
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		} else if info.Mode().Type() == os.ModeDir && filepath.Base(companion) == "tool-results" {
			refs, err := fxArtifactRefs(ctx, path)
			if err != nil {
				return 0, err
			}
			for _, ref := range refs {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				info, err := os.Lstat(filepath.Join(companion, ref.name))
				if err == nil && info != nil && info.Mode().IsRegular() {
					size += min(info.Size(), int64(maxPersistedToolResultSize))
				}
			}
		}
	}
	return size, nil
}

func fxCompanionFiles(path string) []string {
	dir := filepath.Dir(path)
	return []string{filepath.Join(dir, "session.json"), filepath.Join(dir, "usage-v2.json"), filepath.Join(dir, "subagent", "owner.json"), filepath.Join(dir, "tool-results")}
}

func fxCompanionTranscript(path string) (string, bool) {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "tool-results" {
		return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
	}
	switch filepath.Base(path) {
	case "tool-results":
		return filepath.Join(dir, "events.jsonl"), true
	case "session.json", "usage-v2.json":
		return filepath.Join(dir, "events.jsonl"), true
	case "owner.json":
		if filepath.Base(dir) == "subagent" {
			return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
		}
	}
	return "", false
}

func fxParseFile(ctx context.Context, path string, req ParseRequest) ([]ParseResult, []string, error) {
	session, messages, err := parseFxSession(ctx, path, req.Machine)
	if err != nil || session == nil {
		return nil, nil, err
	}
	session.File.Hash = req.Fingerprint.Hash
	return []ParseResult{{Session: *session, Messages: messages, UsageEvents: session.UsageEvents}}, nil, nil
}

func fxArtifactPaths(ctx context.Context, path string) ([]string, error) {
	refs, err := fxArtifactRefs(ctx, path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, ref := range refs {
		if ref.used {
			paths = append(paths, filepath.Join(filepath.Dir(path), "tool-results", ref.name))
		}
	}
	return paths, nil
}

type fxArtifactRef struct {
	name string
	used bool
}

func fxArtifactRefs(ctx context.Context, path string) ([]fxArtifactRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(reader)
	var refs []fxArtifactRef
	for {
		line, ok := reader.nextBytes()
		if !ok {
			break
		}
		result := gjson.GetBytes(line, "event.tool_result")
		ref := result.Get("artifact_ref").Str
		preview := result.Get("preview")
		if fxArtifactRefValid(ref) {
			refs = append(refs, fxArtifactRef{name: ref, used: result.Get("stored_bytes").Int() > int64(len(preview.Str))})
		}
	}
	return refs, reader.Err()
}
