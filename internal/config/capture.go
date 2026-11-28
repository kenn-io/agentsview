package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/BurntSushi/toml"

	"go.kenn.io/agentsview/internal/pathutil"
)

const maxCaptureConfigBytes = 2 << 20

// CaptureConfig is the intentionally narrow configuration surface used by
// one-shot automation. It contains no archive, server, transport, credential,
// daemon, or runtime-record settings.
type CaptureConfig struct {
	CustomModelPricing map[string]CustomModelRate
	// HostedRawMode mirrors [raw_sync] hosted, with the environment override
	// taking precedence, so one-shot capture can refuse local derivation.
	HostedRawMode bool
}

// LoadCapture reads only custom pricing and the hosted raw setting from the
// normal read-only config location. It does not construct a Config or resolve
// any archive backend.
func LoadCapture() (CaptureConfig, error) {
	cfg, err := loadCaptureFile()
	if err != nil {
		return CaptureConfig{}, err
	}
	if v := os.Getenv("AGENTSVIEW_RAW_SYNC_HOSTED"); v != "" {
		if cfg.HostedRawMode, err = strconv.ParseBool(v); err != nil {
			return CaptureConfig{}, errors.New("AGENTSVIEW_RAW_SYNC_HOSTED must be a boolean")
		}
	}
	return cfg, nil
}

func loadCaptureFile() (CaptureConfig, error) {
	dataDir := dataDirFromEnv()
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return CaptureConfig{}, fmt.Errorf("determining home directory: %w", err)
		}
		dataDir = filepath.Join(home, ".agentsview")
	}
	dataDir, err := pathutil.ExpandHome(dataDir)
	if err != nil {
		return CaptureConfig{}, fmt.Errorf("locating capture pricing config: %w", err)
	}
	data, found, err := readCaptureConfig(filepath.Join(dataDir, "config.toml"))
	if err != nil {
		return CaptureConfig{}, err
	}
	if !found {
		data, found, err = readCaptureConfig(filepath.Join(dataDir, "config.json"))
		if err != nil {
			return CaptureConfig{}, err
		}
		if !found {
			return CaptureConfig{}, nil
		}
		converted, convertErr := legacyJSONToTOML(data)
		if convertErr != nil {
			return CaptureConfig{}, convertErr
		}
		data = []byte(converted)
	}
	return decodeCaptureConfig(string(data))
}

func decodeCaptureConfig(data string) (CaptureConfig, error) {
	customModelPricing, err := decodeCustomModelPricing(data)
	if err != nil {
		return CaptureConfig{}, err
	}
	var file struct {
		RawSync RawSyncConfig `toml:"raw_sync"`
	}
	if _, err := toml.Decode(data, &file); err != nil {
		return CaptureConfig{}, fmt.Errorf("parsing config: %w", err)
	}
	return CaptureConfig{
		CustomModelPricing: customModelPricing, HostedRawMode: file.RawSync.Hosted,
	}, nil
}

func readCaptureConfig(path string) ([]byte, bool, error) {
	file, err := os.Open(path)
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
