package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/pathutil"
)

const maxCaptureConfigBytes = 2 << 20

// CaptureConfig is the intentionally narrow configuration surface used by
// one-shot automation. It contains no archive, server, transport, credential,
// daemon, or runtime-record settings.
type CaptureConfig struct {
	CustomModelPricing map[string]CustomModelRate
}

// LoadCapture reads only custom pricing from the normal read-only config
// location. It does not construct a Config or resolve any archive backend.
func (l Loader) LoadCapture() (CaptureConfig, error) {
	data, found, err := readCaptureConfigData(l.env)
	if err != nil || !found {
		return CaptureConfig{}, err
	}
	customModelPricing, err := decodeCustomModelPricing(string(data))
	if err != nil {
		return CaptureConfig{}, err
	}
	return CaptureConfig{CustomModelPricing: customModelPricing}, nil
}

func readCaptureConfigData(env environ.Env) ([]byte, bool, error) {
	dataDir := dataDirFromEnv(env)
	if dataDir == "" {
		home, err := env.HomeDir()
		if err != nil {
			return nil, false, fmt.Errorf("determining home directory: %w", err)
		}
		dataDir = filepath.Join(home, ".agentsview")
	}
	dataDir, err := pathutil.ExpandHomeIn(env, dataDir)
	if err != nil {
		return nil, false, fmt.Errorf("locating capture pricing config: %w", err)
	}
	data, found, err := readCaptureConfig(filepath.Join(dataDir, "config.toml"))
	if err != nil {
		return nil, false, err
	}
	if !found {
		data, found, err = readCaptureConfig(filepath.Join(dataDir, "config.json"))
		if err != nil {
			return nil, false, err
		}
		if !found {
			return nil, false, nil
		}
		converted, convertErr := legacyJSONToTOML(data)
		if convertErr != nil {
			return nil, false, convertErr
		}
		data = []byte(converted)
	}
	return data, true, nil
}

func readCaptureConfig(path string) ([]byte, bool, error) {
	file, err := openSharedFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("opening capture pricing config: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("checking capture pricing config: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxCaptureConfigBytes {
		return nil, false, errors.New("capture pricing config is not a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCaptureConfigBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("reading capture pricing config: %w", err)
	}
	if len(data) > maxCaptureConfigBytes {
		return nil, false, errors.New("capture pricing config exceeds byte limit")
	}
	return data, true, nil
}
