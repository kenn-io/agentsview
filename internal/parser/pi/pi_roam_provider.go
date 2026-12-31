package pi

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Pi Roam keeps one SQLite database per session under
// <root>/<pi name>/workers/<session id>/store.sqlite. The sibling
// <root>/<pi name>/server/store.sqlite also holds credentials, so this provider
// never opens it and leaves it out of the watch plan.
func NewPiRoamProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSingleFileProviderFactory(
		def,
		piRoamProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SingleFileSourceSet {
			return sourceset.NewSingleFileSourceSet(
				def.Type,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(piRoamDiscoverEach),
				sourceset.WithFileWatchRoots(piRoamWatchRoots),
				sourceset.WithFileChangedPathClassifier(piRoamClassifyPath),
				sourceset.WithFileLookup(piRoamFindFile),
				sourceset.WithFileFingerprint(piRoamFingerprint),
				sourceset.WithFileParse(piRoamParseFile),
			)
		},
	)
}

func piRoamDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	return parser.StreamDirectoryEntries(ctx, root, func(pi os.DirEntry) error {
		if !pi.IsDir() {
			return nil
		}
		workers := filepath.Join(root, pi.Name(), "workers")
		return parser.StreamDirectoryEntries(ctx, workers, func(session os.DirEntry) error {
			path := filepath.Join(workers, session.Name(), piRoamDBName)
			if match, ok := piRoamClassifyPath(root, path, false); ok {
				return yield(match)
			}
			return nil
		})
	})
}

func piRoamWatchRoots(roots []string) []parser.WatchRoot {
	var out []parser.WatchRoot
	for _, root := range roots {
		// Scheduled sync picks up a Pi made after the watch starts.
		workers, _ := fs.Glob(os.DirFS(root), "*/workers")
		for _, rel := range workers {
			dir := filepath.Join(root, rel)
			out = append(out, parser.WatchRoot{
				Path:         dir,
				Recursive:    true,
				IncludeGlobs: []string{piRoamDBName, piRoamDBName + "-wal"},
				DebounceKey:  "pi-roam:workers:" + dir,
			})
		}
	}
	return out
}

// piRoamClassifyPath maps a session store or its WAL to the store. It ignores a
// WAL without frames, which reading a closed store creates.
func piRoamClassifyPath(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
	if strings.HasSuffix(path, "-wal") && !parser.SqliteWALHasFrames(path) {
		return sourceset.SingleFileMatch{}, false
	}
	path = strings.TrimSuffix(path, "-wal")
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 4 || parts[1] != "workers" ||
		!parser.IsValidSessionID(parts[2]) || parts[3] != piRoamDBName {
		return sourceset.SingleFileMatch{}, false
	}
	return sourceset.SingleFileMatch{Path: path}, allowMissing || parser.IsRegularFile(path)
}

// piRoamFindFile finds the store of a session ID. A subagent's ID is its
// store's ID and "-<conversation>".
func piRoamFindFile(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
	if !parser.IsValidSessionID(rawID) {
		return sourceset.SingleFileMatch{}, false
	}
	storeIDs := []string{rawID}
	if i := strings.LastIndexByte(rawID, '-'); i > 0 {
		storeIDs = append(storeIDs, rawID[:i])
	}
	for _, id := range storeIDs {
		matches, _ := fs.Glob(os.DirFS(root), "*/workers/"+id+"/"+piRoamDBName)
		if len(matches) > 0 {
			return sourceset.SingleFileMatch{Path: filepath.Join(root, matches[0])}, true
		}
	}
	return sourceset.SingleFileMatch{}, false
}

func piRoamFingerprint(_ context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	mtime, err := parser.SqliteDBCompositeMtime(src.Path, parser.SqliteDBJournalSuffixes)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	size := info.Size()
	// A WAL append can share its timestamp with the write before it, so the
	// WAL's size counts too.
	if wal, err := os.Stat(src.Path + "-wal"); err == nil && parser.SQLiteWALInfoHasFrames(wal) {
		size += wal.Size()
	}
	return parser.SourceFingerprint{Size: size, MTimeNS: mtime}, nil
}

func piRoamParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	results, err := parsePiRoamStore(ctx, src.Path, req.Machine)
	for i := range results {
		results[i].Session.File = parser.FileInfo{
			Path:  src.Path,
			Size:  req.Fingerprint.Size,
			Mtime: req.Fingerprint.MTimeNS,
		}
	}
	return results, nil, err
}

func piRoamProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.CompositeFingerprint = parser.CapabilityUnsupported
	source.StreamingDiscovery = parser.CapabilitySupported
	source.MultiSessionSource = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
