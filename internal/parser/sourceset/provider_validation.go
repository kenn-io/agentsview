package sourceset

import (
	"fmt"

	"go.kenn.io/agentsview/internal/parser"
)

// ValidateProviderMigrationModes checks that provider factories and the
// migration manifest move in lockstep during the staged facade migration.
func ValidateProviderMigrationModes(
	factories []parser.ProviderFactory,
	modes map[parser.AgentType]parser.ProviderMigrationMode,
) error {
	seen := make(map[parser.AgentType]bool, len(factories))
	for _, factory := range factories {
		def := factory.Definition()
		seen[def.Type] = true

		mode, ok := modes[def.Type]
		if !ok {
			return fmt.Errorf("%s: missing provider migration mode", def.Type)
		}
		if err := validateProviderMigrationMode(factory, mode); err != nil {
			return err
		}
	}

	for agent := range modes {
		if !seen[agent] {
			return fmt.Errorf("%s: provider migration mode has no factory", agent)
		}
	}
	return nil
}

func validateProviderMigrationMode(
	factory parser.ProviderFactory,
	mode parser.ProviderMigrationMode,
) error {
	def := factory.Definition()
	switch mode {
	case parser.ProviderMigrationProviderAuthoritative:
		caps := factory.Capabilities().Source
		if caps.DiscoverSources != parser.CapabilitySupported {
			return fmt.Errorf(
				"%s: %s requires provider source discovery",
				def.Type, mode,
			)
		}
		if caps.FindSource != parser.CapabilitySupported {
			return fmt.Errorf(
				"%s: %s requires provider source lookup",
				def.Type, mode,
			)
		}
		if caps.StreamingDiscovery == parser.CapabilitySupported {
			provider := factory.NewProvider(parser.ProviderConfig{})
			if sourceSetProvider, ok := provider.(*SourceSetProvider); ok {
				if _, ok := sourceSetProvider.Sources.(parser.StreamingDiscoverer); !ok {
					return fmt.Errorf(
						"%s: streaming discovery capability requires underlying source set StreamingDiscoverer",
						def.Type,
					)
				}
			}
			if _, ok := provider.(parser.StreamingDiscoverer); !ok {
				return fmt.Errorf(
					"%s: streaming discovery capability requires StreamingDiscoverer",
					def.Type,
				)
			}
			if caps.SharedContainerSource == parser.CapabilitySupported {
				if sourceSetProvider, ok := provider.(*SourceSetProvider); ok {
					if _, ok := sourceSetProvider.Sources.(parser.ReconciliationSourceResolver); !ok {
						return fmt.Errorf(
							"%s: shared-container streaming requires underlying source set exact reconciliation rehydration",
							def.Type,
						)
					}
				}
				if _, ok := provider.(parser.ReconciliationSourceResolver); !ok {
					return fmt.Errorf(
						"%s: shared-container streaming requires exact reconciliation rehydration",
						def.Type,
					)
				}
			}
		}
		if caps.S3Discovery == parser.CapabilitySupported {
			provider := factory.NewProvider(parser.ProviderConfig{})
			if _, ok := provider.(parser.S3Provider); !ok {
				return fmt.Errorf(
					"%s: S3 discovery capability requires S3Provider",
					def.Type,
				)
			}
		}
	case parser.ProviderMigrationImportOnly:
		if !parser.IsImportOnlyAgentType(def.Type) {
			return fmt.Errorf(
				"%s: %s is only valid for import-only providers",
				def.Type,
				parser.ProviderMigrationImportOnly,
			)
		}
	default:
		return fmt.Errorf("%s: invalid provider migration mode %q", def.Type, mode)
	}
	return nil
}
