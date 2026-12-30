package config

import (
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/glmocr"
)

type ImageTextConfig struct {
	Enabled  bool   `json:"enabled" toml:"enabled"`
	Paused   bool   `json:"paused,omitempty" toml:"paused,omitempty"`
	Local    bool   `json:"local,omitempty" toml:"local"`
	Endpoint string `json:"endpoint" toml:"endpoint"`
}

func (c ImageTextConfig) Policy() (glmocr.Policy, error) {
	normalize, err := document.NewNormalizePolicy(1_000_000)
	if err != nil {
		return glmocr.Policy{}, err
	}
	return glmocr.NewPolicy(glmocr.PolicyConfig{Endpoint: c.Endpoint, NormalizePolicy: normalize, MaxDocumentBytes: glmocr.MaxDocumentBytes, MaxResponseBytes: glmocr.MaxResponseBytes, MaxUnits: glmocr.MaxUnits})
}

func (c ImageTextConfig) Validate() error {
	if c.Local {
		if c.Endpoint != "" {
			return errors.New("image_text: local cannot be combined with endpoint")
		}
		return nil
	}
	if !c.Enabled && c.Endpoint == "" {
		return nil
	}
	_, err := c.Policy()
	if err != nil {
		return fmt.Errorf("image_text: %w", err)
	}
	return nil
}

func (c ImageTextConfig) TurnedOn() ImageTextConfig {
	c.Enabled = true
	c.Local = c.Endpoint == ""
	return c
}

func (c *Config) SaveImageText(turnOn, paused bool) (ImageTextConfig, error) {
	if err := c.migrateJSONToTOML(); err != nil {
		return ImageTextConfig{}, err
	}
	var next ImageTextConfig
	err := c.withConfigLock(func() error {
		saved, err := From(c.Env()).LoadReadOnlyAt(c.DataDir)
		if err != nil {
			return err
		}
		next = saved.ImageText
		if turnOn {
			next = next.TurnedOn()
		}
		next.Paused = paused
		if err := next.Validate(); err != nil {
			return err
		}
		return c.editConfig(func(doc map[string]any) error {
			table, err := configTable(doc, "image_text")
			if err != nil {
				return err
			}
			if turnOn {
				setConfigKey(table, "enabled", true)
				if next.Local {
					setConfigKey(table, "local", true)
				}
			}
			setConfigKey(table, "paused", paused)
			return nil
		})
	})
	return next, err
}
