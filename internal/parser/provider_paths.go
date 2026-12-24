package parser

import (
	"path/filepath"

	"go.kenn.io/agentsview/internal/pathutil"
)

// ResolveProviderRoot runs during configuration loading. Providers own the
// layout of files outside their transcript roots.
func ResolveProviderRoot(agent AgentType, path string) (string, string, error) {
	root, err := pathutil.ResolveAbsolute(path)
	if err != nil {
		return "", "", err
	}
	if def, ok := AgentByType(agent); ok && def.MetadataDirFunc != nil {
		dir, err := def.MetadataDirFunc(path)
		return root, dir, err
	}
	return root, "", nil
}

// codexMetadataDir returns the Codex home that holds a sessions root.
func codexMetadataDir(path string) (string, error) {
	return pathutil.ResolveAbsolute(filepath.Dir(path))
}

// hermesMetadataDir records a Hermes root's configured spelling.
// Configuration resolves symlinks before providers see a root, so raw sync
// marks a linked profiles container from its recorded spelling and gives every
// other role its own selector string. Local sync ignores the spelling and keeps
// the resolved root.
func hermesMetadataDir(path string) (string, error) {
	return absoluteHermesPath(path), nil
}

// cursorMetadataDir returns the sibling .cursor/chats directory for a local
// .cursor/projects root. Remote, rewritten and unrelated roots yield "".
func cursorMetadataDir(path string) (string, error) {
	root, err := pathutil.ResolveAbsolute(path)
	if err != nil {
		return "", err
	}
	key, err := pathutil.LocalComparisonKey(root)
	if err != nil {
		return "", err
	}
	if filepath.Base(key) != "projects" || filepath.Base(filepath.Dir(key)) != ".cursor" {
		return "", nil
	}
	return pathutil.ResolveAbsolute(filepath.Join(filepath.Dir(root), "chats"))
}

func cloneMetadataDirs(dirs map[string][]string) map[string][]string {
	if dirs == nil {
		return nil
	}
	copied := make(map[string][]string, len(dirs))
	for root, list := range dirs {
		copied[root] = append([]string(nil), list...)
	}
	return copied
}

type configuredProviderFactory struct {
	ProviderFactory
	metadata map[string][]string
}

// ConfigureProviderFactory binds resolved metadata to every instance, including
// lightweight instances used for fingerprints and temporary watch scopes.
func ConfigureProviderFactory(factory ProviderFactory, metadata map[string][]string) ProviderFactory {
	if len(metadata) == 0 {
		return factory
	}
	return configuredProviderFactory{factory, cloneMetadataDirs(metadata)}
}

func (f configuredProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg.MetadataDirs = f.metadata
	return f.ProviderFactory.NewProvider(cfg)
}
