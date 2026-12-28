package sessionwrite

import (
	"maps"
	"slices"

	"go.kenn.io/agentsview/internal/parser"
)

func ProviderFactoryMap(
	factories []parser.ProviderFactory,
) map[parser.AgentType]parser.ProviderFactory {
	out := make(map[parser.AgentType]parser.ProviderFactory, len(factories))
	for _, factory := range factories {
		def := factory.Definition()
		out[def.Type] = factory
	}
	return out
}

// SourceConfig is the part of EngineConfig that selects which providers an
// engine runs and which session roots they discover from. A running engine
// can replace it with ReconfigureSources.
type SourceConfig struct {
	AgentDirs        map[parser.AgentType][]string
	SourceMachines   map[parser.AgentType]map[string]string
	ProviderMetadata map[parser.AgentType]map[string][]string
	DisabledAgents   []parser.AgentType
	// SourceIdentities maps a source machine key to the project identity
	// file that machine exported for its sessions.
	SourceIdentities map[string]string
}

// SourceSet is one immutable snapshot of the configured provider set.
// Readers take it once per operation through Engine.sources, so a concurrent
// reconfiguration never exposes a mix of old roots and new providers.
type SourceSet struct {
	AgentDirs      map[parser.AgentType][]string
	SourceMachines map[parser.AgentType]map[string]string
	// SourceIdentityFiles maps a source machine key to its identities file.
	SourceIdentityFiles map[string]string
	// PreserveAgents lists the disabled providers whose archived sessions
	// discovery must leave untouched.
	PreserveAgents    []parser.AgentType
	ProviderFactories map[parser.AgentType]parser.ProviderFactory
	// ProviderStatHashers caches the optional MultiFileStatHasher
	// implementations keyed by AgentType, built by type-asserting each
	// constructed provider; nil entries indicate the provider does not
	// implement MultiFileStatHasher (single-file agents and providers without
	// a multi-file layout take the existing stat-only composite path).
	ProviderStatHashers map[parser.AgentType]parser.MultiFileStatHasher
}

// NewSourceSet builds the snapshot for cfg from the unconfigured providers in base.
func NewSourceSet(
	base []parser.ProviderFactory, cfg SourceConfig,
) *SourceSet {
	dirs := make(map[parser.AgentType][]string, len(cfg.AgentDirs))
	for k, v := range cfg.AgentDirs {
		dirs[k] = append([]string(nil), v...)
	}
	sourceMachines := make(
		map[parser.AgentType]map[string]string, len(cfg.SourceMachines),
	)
	for agent, roots := range cfg.SourceMachines {
		sourceMachines[agent] = maps.Clone(roots)
	}
	disabledAgents := append([]parser.AgentType(nil), cfg.DisabledAgents...)
	factories := make([]parser.ProviderFactory, 0, len(base))
	for _, factory := range base {
		agent := factory.Definition().Type
		if slices.Contains(disabledAgents, agent) {
			continue
		}
		factories = append(factories, parser.ConfigureProviderFactory(
			factory, cfg.ProviderMetadata[agent],
		))
	}
	factoryMap := ProviderFactoryMap(factories)
	return &SourceSet{
		AgentDirs:           dirs,
		SourceMachines:      sourceMachines,
		SourceIdentityFiles: maps.Clone(cfg.SourceIdentities),
		PreserveAgents:      disabledAgents,
		ProviderFactories:   factoryMap,
		ProviderStatHashers: buildProviderStatHashers(factoryMap),
	}
}

// emptySourceSet is the empty snapshot seen by an engine that was never
// given sources.
var emptySourceSet = &SourceSet{}

// Sources returns the current source snapshot. Take it once per operation.
func (w *Writer) Sources() *SourceSet {
	if sources := w.SourceSet.Load(); sources != nil {
		return sources
	}
	return emptySourceSet
}
