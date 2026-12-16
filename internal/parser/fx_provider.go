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
		return NewJSONLSourceSet(AgentFx, cfg.Roots,
			WithRecursive(),
			WithDescendPath(func(root, path string) bool {
				return (filepath.Dir(path) == filepath.Clean(root) && (filepath.Base(path) == "v2" || fxSessionIDValid(filepath.Base(path)))) ||
					(filepath.Dir(path) == filepath.Join(root, "v2") && !strings.HasPrefix(filepath.Base(path), ".") && fxSessionIDValid(filepath.Base(path)))
			}),
			WithIncludePath(func(root, path string) bool {
				if filepath.Dir(filepath.Dir(path)) == filepath.Join(root, "v2") {
					return !strings.HasPrefix(filepath.Base(filepath.Dir(path)), ".") && fxSessionIDValid(filepath.Base(filepath.Dir(path))) && filepath.Base(path) == "log.jsonl"
				}
				if filepath.Dir(filepath.Dir(path)) != filepath.Clean(root) || !fxSessionIDValid(filepath.Base(filepath.Dir(path))) || filepath.Base(path) != "events.jsonl" {
					return false
				}
				_, err := os.Stat(filepath.Join(root, "v2", filepath.Base(filepath.Dir(path)), "log.jsonl"))
				return os.IsNotExist(err)
			}),
			WithLookupIDValid(fxSessionIDValid),
			WithRawSessionIDSourceFiles(fxSourceFiles),
			WithSessionIDFromPath(func(_, path string) string { return filepath.Base(filepath.Dir(path)) }),
			WithProjectHint(func(_, _ string) string { return "" }),
			WithCompanionFiles(fxCompanionFiles),
			WithOptionalCompanion(func(path string) bool {
				return filepath.Base(path) == "usage-v2.json" || filepath.Base(path) == "tool-results" || filepath.Base(path) == "blobs"
			}, "tool-results", "blobs"),
			WithCompanionTranscript(fxCompanionTranscript),
			WithParseFile(fxParseFile),
			WithForceReplace(),
			WithContentHashing(),
		)
	})}
}

// fxSourceFiles lists the two files an ID can name, v2 first, so lookup never
// walks other sessions.
func fxSourceFiles(roots []string, id string) []string {
	var paths []string
	for _, root := range roots {
		paths = append(paths, filepath.Join(root, "v2", id, "log.jsonl"), filepath.Join(root, id, "events.jsonl"))
	}
	return paths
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
	path, ok, err := p.sources.(JSONLSourceSet).pathFromSource(ctx, source)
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
	if filepath.Base(path) == "log.jsonl" {
		return fxV2SourceSize(ctx, path, size)
	}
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
			f, err := os.Open(path)
			if err != nil {
				return 0, err
			}
			defer f.Close()
			reader := newLineReaderContext(ctx, f, maxLineSize)
			defer releaseLineReader(reader)
			for {
				line, ok := reader.nextBytes()
				if !ok {
					break
				}
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				ref := gjson.GetBytes(line, "event.tool_result.artifact_ref").Str
				if !fxArtifactRefValid(ref) {
					continue
				}
				info, err := os.Lstat(filepath.Join(companion, ref))
				if err == nil && info != nil && info.Mode().IsRegular() {
					size += min(info.Size(), int64(maxPersistedToolResultSize))
				}
			}
			if err := reader.Err(); err != nil {
				return 0, err
			}
		}
	}
	return size, nil
}

func fxCompanionFiles(path string) []string {
	if filepath.Base(path) == "log.jsonl" {
		dir := filepath.Dir(path)
		return []string{filepath.Join(dir, "blobs"), filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir), "usage-v2.json")}
	}
	dir := filepath.Dir(path)
	return []string{filepath.Join(dir, "session.json"), filepath.Join(dir, "usage-v2.json"), filepath.Join(dir, "subagent", "owner.json"), filepath.Join(dir, "tool-results")}
}

func fxCompanionTranscript(path string) (string, bool) {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "blobs" {
		return filepath.Join(filepath.Dir(dir), "log.jsonl"), true
	}
	if filepath.Base(path) == "blobs" {
		return filepath.Join(dir, "log.jsonl"), true
	}
	if filepath.Base(dir) == "tool-results" {
		return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
	}
	switch filepath.Base(path) {
	case "tool-results":
		return filepath.Join(dir, "events.jsonl"), true
	case "usage-v2.json":
		return fxUsageTranscript(dir), true
	case "session.json":
		return filepath.Join(dir, "events.jsonl"), true
	case "owner.json":
		if filepath.Base(dir) == "subagent" {
			return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
		}
	}
	return "", false
}

func fxUsageTranscript(dir string) string {
	v2 := filepath.Join(filepath.Dir(dir), "v2", filepath.Base(dir), "log.jsonl")
	if _, err := os.Stat(v2); err == nil {
		return v2
	}
	return filepath.Join(dir, "events.jsonl")
}

func fxParseFile(ctx context.Context, path string, req ParseRequest) ([]ParseResult, []string, error) {
	parse := parseFxSession
	if filepath.Base(path) == "log.jsonl" {
		parse = parseFxV2Session
	}
	session, messages, err := parse(ctx, path, req.Machine)
	if err != nil || session == nil {
		return nil, nil, err
	}
	session.File.Hash = req.Fingerprint.Hash
	return []ParseResult{{Session: *session, Messages: messages, UsageEvents: session.UsageEvents}}, nil, nil
}
