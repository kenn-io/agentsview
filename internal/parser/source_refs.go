package parser

import (
	"path/filepath"
	"sort"
)

func AddJSONLSource(
	source SourceRef,
	sources *[]SourceRef,
	seen map[string]struct{},
) bool {
	key := string(source.Provider) + "\x00" + source.Key
	if _, ok := seen[key]; ok {
		return false
	}
	seen[key] = struct{}{}
	*sources = append(*sources, source)
	return true
}

func SortJSONLSources(sources []SourceRef) {
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].DisplayPath != sources[j].DisplayPath {
			return sources[i].DisplayPath < sources[j].DisplayPath
		}
		return sources[i].Key < sources[j].Key
	})
}

func SamePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

// PathUnderRoot reports whether candidate is root itself or nested under it.
func PathUnderRoot(root, candidate string) bool {
	_, ok := RelUnder(filepath.Clean(root), filepath.Clean(candidate))
	return ok
}
