package fx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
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

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	caps := parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
	caps.Source.ForceReplaceOnParse = parser.CapabilitySupported
	caps.Sync.FingerprintHashRequiredForFreshness = true
	return fxProviderFactory{sourceset.NewSourceSetFactory(def, caps, func(cfg parser.ProviderConfig) sourceset.SourceSet {
		return sourceset.NewJSONLSourceSet(parser.AgentFx, cfg.Roots,
			sourceset.WithRecursive(),
			sourceset.WithDescendPath(func(root, path string) bool {
				return (filepath.Dir(path) == filepath.Clean(root) && (filepath.Base(path) == "v2" || fxSessionIDValid(filepath.Base(path)))) ||
					(filepath.Dir(path) == filepath.Join(root, "v2") && fxSessionIDValid(filepath.Base(path)))
			}),
			sourceset.WithIncludePath(func(root, path string) bool {
				if filepath.Dir(filepath.Dir(path)) == filepath.Join(root, "v2") {
					return fxSessionIDValid(filepath.Base(filepath.Dir(path))) && filepath.Base(path) == "log.jsonl"
				}
				if filepath.Dir(filepath.Dir(path)) != filepath.Clean(root) || !fxSessionIDValid(filepath.Base(filepath.Dir(path))) || filepath.Base(path) != "events.jsonl" {
					return false
				}
				_, err := os.Stat(filepath.Join(root, "v2", filepath.Base(filepath.Dir(path)), "log.jsonl"))
				return os.IsNotExist(err)
			}),
			sourceset.WithLookupIDValid(fxSessionIDValid),
			sourceset.WithRawSessionIDSourceFiles(fxSourceFiles),
			sourceset.WithSessionIDFromPath(func(_, path string) string { return filepath.Base(filepath.Dir(path)) }),
			sourceset.WithProjectHint(func(_, _ string) string { return "" }),
			sourceset.WithCompanionFiles(fxCompanionFiles),
			sourceset.WithOptionalCompanion(func(path string) bool {
				return filepath.Base(path) == "usage-v2.json" || filepath.Base(path) == "tool-results" || filepath.Base(path) == "blobs"
			}, "tool-results", "blobs"),
			sourceset.WithCompanionTranscript(fxCompanionTranscript),
			sourceset.WithParseFile(fxParseFile),
			sourceset.WithForceReplace(),
			sourceset.WithContentHashing(),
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
	parser.ProviderFactory
}

func (f fxProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &fxSessionProvider{f.ProviderFactory.NewProvider(cfg).(*sourceset.SourceSetProvider)}
}

type fxSessionProvider struct {
	*sourceset.SourceSetProvider
}

func (p *fxSessionProvider) ParseSourceSize(ctx context.Context, source parser.SourceRef) (int64, error) {
	path, ok, err := p.Sources.(sourceset.JSONLSourceSet).PathFromSource(ctx, source)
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
			reader := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
			defer parser.ReleaseLineReader(reader)
			for {
				line, ok := reader.NextBytes()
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
					size += min(info.Size(), int64(parser.MaxPersistedToolResultSize))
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
	if filepath.Base(dir) == "tool-results" {
		return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
	}
	switch filepath.Base(path) {
	case "blobs":
		return filepath.Join(dir, "log.jsonl"), true
	case "usage-v2.json":
		v2 := filepath.Join(filepath.Dir(dir), "v2", filepath.Base(dir), "log.jsonl")
		if _, err := os.Stat(v2); err == nil {
			return v2, true
		}
		return filepath.Join(dir, "events.jsonl"), true
	case "tool-results":
		return filepath.Join(dir, "events.jsonl"), true
	case "session.json":
		return filepath.Join(dir, "events.jsonl"), true
	case "owner.json":
		if filepath.Base(dir) == "subagent" {
			return filepath.Join(filepath.Dir(dir), "events.jsonl"), true
		}
	}
	return "", false
}

func fxParseFile(ctx context.Context, path string, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
	parse := parseFxSession
	if filepath.Base(path) == "log.jsonl" {
		parse = parseFxV2Session
	}
	session, messages, err := parse(ctx, path, req.Machine)
	if err != nil || session == nil {
		return nil, nil, err
	}
	session.File.Hash = req.Fingerprint.Hash
	return []parser.ParseResult{{Session: *session, Messages: messages, UsageEvents: session.UsageEvents}}, nil, nil
}
