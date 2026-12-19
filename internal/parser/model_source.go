package parser

import "errors"

// ValidateModelSource checks provenance against the row that carries it.
func ValidateModelSource(role, model, source string) error {
	if source == "" {
		return nil
	}
	if role != string(RoleAssistant) || model == "" || (source != ModelSourceEntry && source != ModelSourceTurn && source != ModelSourceInherited) {
		return errors.New("invalid model_source")
	}
	return nil
}
