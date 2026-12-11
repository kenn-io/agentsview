package extract

import "go.kenn.io/agentsview/internal/config"

// Recipe is what [recall.extract] sends the model: the resolved prompt
// profile, prompts, and request shape.
type Recipe struct {
	Profile string
	Prompts map[PromptRole]string
	Request RequestShape
}

// ResolveRecipe resolves cfg's prompt profile, prompt overrides, and request
// overrides. Daemon startup and Settings saves share it, so a save cannot
// accept a recipe the next start rejects.
func ResolveRecipe(cfg config.RecallExtractConfig) (Recipe, error) {
	profile, err := ResolveProfile(cfg.Prompts.Profile, cfg.Model)
	if err != nil {
		return Recipe{}, err
	}
	var overrides map[PromptRole]string
	if cfg.Prompts.Dir != "" {
		overrides, err = LoadPromptOverrides(cfg.Prompts.Dir)
		if err != nil {
			return Recipe{}, err
		}
	}
	request := profile.Request
	if cfg.Request.Temperature != nil {
		request.Temperature = *cfg.Request.Temperature
	}
	if cfg.MaxTokens > 0 {
		request.MaxTokens = cfg.MaxTokens
	}
	if len(cfg.Request.ExtraBody) > 0 {
		request.ExtraBody = cfg.Request.ExtraBody
	}
	if err := (&Client{Request: request}).ValidateRequestShape(); err != nil {
		return Recipe{}, err
	}
	return Recipe{
		Profile: profile.Name,
		Prompts: PromptsFor(profile, overrides),
		Request: request,
	}, nil
}
