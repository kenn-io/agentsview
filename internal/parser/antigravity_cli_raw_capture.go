package parser

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func (p *antigravityCLIProvider) antigravityRawSource(source SourceRef) SourceRef {
	source.Key = source.DisplayPath
	source.FingerprintKey = source.DisplayPath
	for _, root := range p.sources.roots {
		if rawCapturePathWithin(root, source.DisplayPath) {
			source.ConfiguredRoot = root
			break
		}
	}
	return source
}

func (p *antigravityCLIProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error) (bool, error) {
	return p.discoverRawCaptureSourcesEach(ctx, yield, RawCaptureMaxEntries)
}

func (p *antigravityCLIProvider) discoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error, maxEntries int) (bool, error) {
	var omissions error
	err := p.sources.DiscoverEach(withRawCaptureStreamingTraversal(ctx), func(source SourceRef) error {
		src, ok := source.Opaque.(antigravityCLISource)
		if !ok {
			return invalidRawCapturePlan("Antigravity source unavailable")
		}
		if filepath.Base(filepath.Dir(src.Path)) == "conversations" && strings.HasSuffix(src.Path, ".pb") {
			dbPath := strings.TrimSuffix(src.Path, ".pb") + ".db"
			if info, err := os.Stat(dbPath); err == nil {
				if info.Mode().IsRegular() {
					dbSource := source
					dbSource.DisplayPath = dbPath
					dbSrc := src
					dbSrc.Path = dbPath
					dbSource.Opaque = dbSrc
					dbSource = p.antigravityRawSource(dbSource)
					if plan, err := p.planRawCapture(ctx, dbSource, maxEntries); err == nil {
						for _, entry := range plan.Entries {
							if entry.LocalPath == dbPath {
								return nil
							}
						}
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		source = p.antigravityRawSource(source)
		if _, err := p.planRawCapture(ctx, source, maxEntries); err != nil {
			if _, ok := errors.AsType[rawCaptureOmittedSourceError](err); !ok {
				return err
			}
			log.Printf("antigravity-cli: raw capture skipped %s: %s", src.Path, err)
			omissions = errors.Join(omissions, err)
			return nil
		}
		return yield(source)
	})
	if omissions != nil {
		err = errors.Join(err, incompleteDiscoveryError(AgentAntigravityCLI, "plan conversations", omissions))
	}
	return err == nil, err
}

func (p *antigravityCLIProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	return p.planRawCapture(ctx, source, RawCaptureMaxEntries)
}

func (p *antigravityCLIProvider) planRawCapture(ctx context.Context, source SourceRef, maxEntries int) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(antigravityCLISource)
	if !ok || source.Provider != AgentAntigravityCLI || source.Key != src.Path {
		return RawCapturePlan{}, invalidRawCapturePlan("Antigravity source unavailable")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return RawCapturePlan{}, err
	}
	if !info.Mode().IsRegular() {
		return RawCapturePlan{}, invalidRawCapturePlan("conversation is not a regular file")
	}
	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	plan := RawCapturePlan{ConfiguredRoot: source.ConfiguredRoot, CaptureRoot: root, SourceKey: source.Key}
	id := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(src.Path), ".db"), ".pb")
	paths := append([]string{src.Path}, antigravityCLICompanionPaths(src.Path)...)
	// Each capture backs up the shared summaries database before checking for changes, so large stores cost time on every audit pass.
	paths = append(paths, filepath.Join(src.Root, "annotations", id+".pbtxt"), filepath.Join(src.Root, "cache", "last_conversations.json"), filepath.Join(src.Root, AntigravitySummariesDBName))
	seen := map[string]bool{}
	for _, local := range paths {
		if err := ctx.Err(); err != nil {
			return RawCapturePlan{}, err
		}
		if strings.HasSuffix(local, "-wal") || strings.HasSuffix(local, "-shm") || seen[local] {
			continue
		}
		seen[local] = true
		info, err := os.Stat(local)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return RawCapturePlan{}, err
		}
		resolved, err := filepath.EvalSymlinks(local)
		if err != nil {
			return RawCapturePlan{}, err
		}
		if !rawCapturePathWithin(root, resolved) {
			return RawCapturePlan{}, rawCaptureOmittedSourceError{local + " leaves the instance root"}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if len(plan.Entries) == maxEntries {
			return RawCapturePlan{}, rawCaptureOmittedSourceError{fmt.Sprintf("conversation exceeds %d manifest entries", maxEntries)}
		}
		relative, err := filepath.Rel(src.Root, local)
		if err != nil {
			return RawCapturePlan{}, err
		}
		relative = filepath.ToSlash(relative)
		plan.Entries = append(plan.Entries, RawCaptureEntry{Path: relative, LocalPath: local, Appendable: relative == "history.jsonl"})
		if strings.HasSuffix(local, ".db") {
			plan.SnapshotPaths = append(plan.SnapshotPaths, relative)
		}
	}
	return plan, nil
}

func (p *antigravityCLIProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Shared file changes are left to the bounded audit to avoid recapturing
	// every conversation on each prompt. Stale copies converge over successive
	// audit passes.
	if filepath.Base(req.Path) == "history.jsonl" || filepath.Base(req.Path) == "last_conversations.json" || strings.HasPrefix(filepath.Base(req.Path), AntigravitySummariesDBName) {
		return nil, ErrRawCaptureDeferred
	}
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 && filepath.Base(filepath.Dir(req.Path)) == "annotations" {
		id := strings.TrimSuffix(filepath.Base(req.Path), ".pbtxt")
		if IsValidSessionID(id) {
			req.Path = filepath.Join(filepath.Dir(filepath.Dir(req.Path)), "brain", id, "task.md")
			sources, err = p.sources.SourcesForChangedPath(ctx, req)
		}
	}
	for i := range sources {
		sources[i] = p.antigravityRawSource(sources[i])
	}
	return sources, err
}

func (p *antigravityCLIProvider) RawSnapshotSessions(ctx context.Context, source SourceRef) ([]SourceRef, error) {
	src, ok := source.Opaque.(antigravityCLISource)
	if !ok {
		return nil, invalidRawCapturePlan("Antigravity source unavailable")
	}
	sources, err := p.sources.Discover(ctx)
	if err != nil {
		return nil, err
	}
	for _, candidate := range sources {
		if samePath(candidate.DisplayPath, src.Path) {
			return []SourceRef{candidate}, nil
		}
	}
	return nil, nil
}

var (
	_ StreamingRawCaptureSourceProvider = (*antigravityCLIProvider)(nil)
	_ RawCaptureProvider                = (*antigravityCLIProvider)(nil)
	_ RawCaptureSourceProvider          = (*antigravityCLIProvider)(nil)
	_ RawSnapshotSessionProvider        = (*antigravityCLIProvider)(nil)
)

// antigravityRawEntryPath returns the capture-relative path of the plan entry
// for the source, which stays correct when the capture root is a symlink.
func antigravityRawEntryPath(plan RawCapturePlan) (string, error) {
	source, err := filepath.EvalSymlinks(plan.SourceKey)
	if err != nil {
		return "", err
	}
	for _, entry := range plan.Entries {
		if entry.LocalPath == plan.SourceKey || entry.LocalPath == source {
			return filepath.FromSlash(entry.Path), nil
		}
	}
	return "", invalidRawCapturePlan("source missing from capture entries")
}

// DeriveRawCaptureEntries carries the locally readable preview without its key.
func (p *antigravityCLIProvider) DeriveRawCaptureEntries(ctx context.Context, plan RawCapturePlan, dir string) ([]RawCaptureEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !HasAntigravityKey() || !strings.HasSuffix(plan.SourceKey, ".pb") {
		return nil, nil
	}
	path := plan.SourceKey
	before, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	strs, ok := antigravityCLIPreviewStrings(path)
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, ErrRawCaptureSourceChanged
	}
	if !ok {
		return nil, nil
	}
	relative, err := antigravityRawEntryPath(plan)
	if err != nil {
		return nil, err
	}
	relative = strings.TrimSuffix(relative, ".pb") + ".preview.json"
	target := filepath.Join(dir, relative)
	if !rawCapturePathWithin(dir, target) {
		return nil, invalidRawCapturePlan("preview escapes derived root")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, err
	}
	data, err := json.Marshal(antigravityCLIPreview{Version: antigravityCLIPreviewVersion, Strings: strs})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return nil, err
	}
	if err := os.Chtimes(target, before.ModTime(), before.ModTime()); err != nil {
		return nil, err
	}
	return []RawCaptureEntry{{Path: filepath.ToSlash(relative), LocalPath: target}}, nil
}
