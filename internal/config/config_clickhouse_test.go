package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFile_ClickHouseConfig(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		envURL string
		want   ClickHouseConfig
	}{
		{
			"NoConfig",
			map[string]any{},
			"",
			ClickHouseConfig{},
		},
		{
			"FromConfigFile",
			map[string]any{
				"clickhouse": map[string]any{
					"url":          "clickhouse://localhost:9000/agentsview",
					"machine_name": "laptop",
				},
			},
			"",
			ClickHouseConfig{
				URL:         "clickhouse://localhost:9000/agentsview",
				MachineName: "laptop",
			},
		},
		{
			"EnvOverridesConfig",
			map[string]any{
				"clickhouse": map[string]any{
					"url": "clickhouse://from-config",
				},
			},
			"clickhouse://from-env",
			ClickHouseConfig{
				URL: "clickhouse://from-env",
			},
		},
		{
			"PushVectorsOptOut",
			map[string]any{
				"clickhouse": map[string]any{
					"url":          "clickhouse://from-config",
					"push_vectors": false,
				},
			},
			"",
			ClickHouseConfig{
				URL:         "clickhouse://from-config",
				PushVectors: new(false),
			},
		},
		{
			"EnvURLMergesFileFields",
			map[string]any{
				"clickhouse": map[string]any{
					"url":          "clickhouse://from-config",
					"machine_name": "laptop",
				},
			},
			"clickhouse://from-env",
			ClickHouseConfig{
				URL:         "clickhouse://from-env",
				MachineName: "laptop",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteTOML(t, tt.config)
			if tt.envURL != "" {
				t.Setenv("AGENTSVIEW_CLICKHOUSE_URL", tt.envURL)
			}

			cfg := f.LoadMinimal(t)

			resolved, err := cfg.ResolveClickHouse()
			require.NoError(t, err)

			assert.Equal(t, tt.want.URL, resolved.URL)
			if tt.want.MachineName == "" {
				assert.NotEmpty(t, resolved.MachineName)
			} else {
				assert.Equal(t, tt.want.MachineName, resolved.MachineName)
			}
			assert.Equal(t, "agentsview", resolved.Database)
			assert.Equal(t, tt.want.PushVectorsEnabled(), resolved.PushVectorsEnabled())
		})
	}
}

func TestResolveClickHouseTarget_NamedTargets(t *testing.T) {
	cfg := Config{
		DefaultClickHouse: "work",
		ClickHouseTargets: map[string]ClickHouseConfig{
			"work": {
				URL:         "clickhouse://work",
				MachineName: "workbox",
			},
			"archive": {
				URL:         "clickhouse://archive",
				MachineName: "archivebox",
			},
		},
		clickHouseEnvOverrides: clickHouseEnvOverrides{
			URL:         "clickhouse://env-default",
			MachineName: "envbox",
		},
	}

	defaultTarget, err := cfg.ResolveClickHouse()
	require.NoError(t, err)
	assert.Equal(t, "clickhouse://env-default", defaultTarget.URL)
	assert.Equal(t, "envbox", defaultTarget.MachineName)

	archiveTarget, err := cfg.ResolveClickHouseTarget("archive")
	require.NoError(t, err)
	assert.Equal(t, "clickhouse://archive", archiveTarget.URL)
	assert.Equal(t, "archivebox", archiveTarget.MachineName)
	assert.Equal(t, "agentsview", archiveTarget.Database)
}

func TestResolveClickHouse_UsesURLPathDatabase(t *testing.T) {
	cfg := Config{
		ClickHouse: ClickHouseConfig{
			URL: "clickhouse://localhost:9000/mirror_from_url",
		},
	}
	resolved, err := cfg.ResolveClickHouse()
	require.NoError(t, err)
	assert.Equal(t, "mirror_from_url", resolved.Database)

	cfg.ClickHouse.Database = "explicit_db"
	resolved, err = cfg.ResolveClickHouse()
	require.NoError(t, err)
	assert.Equal(t, "explicit_db", resolved.Database)
}

func TestResolveClickHouseTargets_DefaultFirst(t *testing.T) {
	cfg := Config{
		DefaultClickHouse: "work",
		ClickHouseTargets: map[string]ClickHouseConfig{
			"archive": {URL: "clickhouse://archive"},
			"work":    {URL: "clickhouse://work"},
		},
	}

	targets, err := cfg.ResolveClickHouseTargets()
	require.NoError(t, err)
	require.Len(t, targets, 2)
	assert.Equal(t, "work", targets[0].Name)
	assert.True(t, targets[0].IsDefault)
	assert.Equal(t, "archive", targets[1].Name)
	assert.False(t, targets[1].IsDefault)
}

func TestResolveClickHouseTargets_OneNamedTargetWithoutDefault(t *testing.T) {
	cfg := Config{
		ClickHouseTargets: map[string]ClickHouseConfig{
			"work": {URL: "clickhouse://work"},
		},
	}

	targets, err := cfg.ResolveClickHouseTargets()
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, "work", targets[0].Name)
	assert.True(t, targets[0].IsDefault)
}

func TestResolveClickHouseTargets_MultipleNamedTargetsRequireDefault(t *testing.T) {
	cfg := Config{
		ClickHouseTargets: map[string]ClickHouseConfig{
			"work":    {URL: "clickhouse://work"},
			"archive": {URL: "clickhouse://archive"},
		},
	}

	_, err := cfg.ResolveClickHouseTargets()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default_clickhouse is required")
}

func TestLoadMinimal_DefersNamedClickHouseValidationForNonClickHouseCommands(t *testing.T) {
	dir := setupTestEnv(t)
	path := filepath.Join(dir, configFileName)
	data := []byte(`
default_clickhouse = "missing"

[clickhouse.work]
url = "clickhouse://work"
`)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	_, err = cfg.ResolveClickHouse()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `default_clickhouse "missing" does not match any named [clickhouse.NAME] target`)
}

func TestLoadFile_ClickHouseMixedLegacyAndNamedTargetsFails(t *testing.T) {
	dir := setupTestEnv(t)
	path := filepath.Join(dir, configFileName)
	data := []byte(`
[clickhouse]
url = "clickhouse://legacy"

[clickhouse.archive]
url = "clickhouse://archive"
`)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	_, err := LoadMinimal()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot mix legacy [clickhouse] fields with named [clickhouse.NAME] targets")
}

func TestLoadFile_ClickHouseNamedTargetValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "reserved all target",
			toml: `
[clickhouse.all]
url = "clickhouse://all"
`,
			wantErr: `named ClickHouse target "all" is reserved`,
		},
		{
			name: "reserved local target",
			toml: `
[clickhouse.local]
url = "clickhouse://local"
`,
			wantErr: `named ClickHouse target "local" is reserved`,
		},
		{
			name: "named target must be table",
			toml: `
[clickhouse]
archive = "clickhouse://archive"
`,
			wantErr: `[clickhouse].archive must be a named target table`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			path := filepath.Join(dir, configFileName)
			require.NoError(t, os.WriteFile(path, []byte(tt.toml), 0o600))

			_, err := LoadMinimal()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestResolveClickHouse_DatabaseDefault(t *testing.T) {
	cfg := Config{ClickHouse: ClickHouseConfig{URL: "clickhouse://localhost:9000"}}
	resolved, err := cfg.ResolveClickHouse()
	require.NoError(t, err)
	assert.Equal(t, "agentsview", resolved.Database)
}

func TestResolveClickHouse_EnvOverrideOnlyOnDefault(t *testing.T) {
	dir := setupTestEnv(t)
	path := filepath.Join(dir, configFileName)
	data := []byte(`
default_clickhouse = "work"

[clickhouse.work]
url = "clickhouse://work"
database = "workdb"

[clickhouse.archive]
url = "clickhouse://archive"
database = "archivedb"
`)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	t.Setenv("AGENTSVIEW_CLICKHOUSE_URL", "clickhouse://from-env")
	t.Setenv("AGENTSVIEW_CLICKHOUSE_DATABASE", "envdb")

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	work, err := cfg.ResolveClickHouseTarget("work")
	require.NoError(t, err)
	assert.Equal(t, "clickhouse://from-env", work.URL)
	assert.Equal(t, "envdb", work.Database)

	archive, err := cfg.ResolveClickHouseTarget("archive")
	require.NoError(t, err)
	assert.Equal(t, "clickhouse://archive", archive.URL)
	assert.Equal(t, "archivedb", archive.Database)
}

func TestResolveClickHouse_PushBatchSize(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		target  string
		want    *int
		wantErr string
	}{
		{
			name:   "unset",
			config: map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h"}},
		},
		{
			name: "legacy block",
			config: map[string]any{"clickhouse": map[string]any{
				"url": "clickhouse://h", "push_batch_size": 1000,
			}},
			want: new(1000),
		},
		{
			name: "named target",
			config: map[string]any{"clickhouse": map[string]any{
				"work": map[string]any{"url": "clickhouse://h", "push_batch_size": 500},
			}},
			target: "work",
			want:   new(500),
		},
		{
			name: "zero in legacy block",
			config: map[string]any{"clickhouse": map[string]any{
				"url": "clickhouse://h", "push_batch_size": 0,
			}},
			wantErr: "[clickhouse] push_batch_size must be at least 1, got 0; remove the key to use the default",
		},
		{
			name: "negative in named target",
			config: map[string]any{"clickhouse": map[string]any{
				"work": map[string]any{"url": "clickhouse://h", "push_batch_size": -5},
			}},
			target:  "work",
			wantErr: "[clickhouse.work] push_batch_size must be at least 1, got -5; remove the key to use the default",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteTOML(t, tt.config)
			cfg := f.LoadMinimal(t)

			resolved, err := cfg.ResolveClickHouseTarget(tt.target)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, resolved.PushBatchSize)
		})
	}
}

func TestResolveClickHouse_TuningSettings(t *testing.T) {
	t.Run("toml legacy and named targets", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteTOML(t, map[string]any{
			"default_clickhouse": "work",
			"clickhouse": map[string]any{
				"work": map[string]any{
					"url":                             "clickhouse://h",
					"max_open_conns":                  24,
					"max_threads":                     0,
					"activity_pairing_max_slices":     6,
					"activity_pairing_slice_sessions": 512,
					"activity_session_memo_mib":       1024,
				},
			},
		})
		cfg := f.LoadMinimal(t)
		resolved, err := cfg.ResolveClickHouseTarget("work")
		require.NoError(t, err)
		assert.Equal(t, new(24), resolved.MaxOpenConns)
		assert.Equal(t, new(0), resolved.MaxThreads)
		assert.Equal(t, new(6), resolved.ActivityPairingMaxSlices)
		assert.Equal(t, new(512), resolved.ActivityPairingSliceSessions)
		assert.Equal(t, new(1024), resolved.ActivitySessionMemoMiB)
	})

	t.Run("env overrides apply only to default target", func(t *testing.T) {
		t.Setenv("AGENTSVIEW_CLICKHOUSE_MAX_OPEN_CONNS", "32")
		t.Setenv("AGENTSVIEW_CLICKHOUSE_MAX_THREADS", "0")
		t.Setenv("AGENTSVIEW_CLICKHOUSE_ACTIVITY_PAIRING_MAX_SLICES", "12")
		t.Setenv("AGENTSVIEW_CLICKHOUSE_ACTIVITY_PAIRING_SLICE_SESSIONS", "256")
		t.Setenv("AGENTSVIEW_CLICKHOUSE_ACTIVITY_SESSION_MEMO_MIB", "512")

		f := newConfigFixture(t)
		f.WriteTOML(t, map[string]any{
			"default_clickhouse": "work",
			"clickhouse": map[string]any{
				"work": map[string]any{
					"url":                         "clickhouse://work",
					"max_open_conns":              16,
					"activity_pairing_max_slices": 4,
				},
				"archive": map[string]any{
					"url":                         "clickhouse://archive",
					"max_open_conns":              10,
					"activity_pairing_max_slices": 2,
				},
			},
		})
		cfg := f.LoadMinimal(t)

		work, err := cfg.ResolveClickHouseTarget("work")
		require.NoError(t, err)
		assert.Equal(t, new(32), work.MaxOpenConns)
		assert.Equal(t, new(0), work.MaxThreads)
		assert.Equal(t, new(12), work.ActivityPairingMaxSlices)
		assert.Equal(t, new(256), work.ActivityPairingSliceSessions)
		assert.Equal(t, new(512), work.ActivitySessionMemoMiB)

		archive, err := cfg.ResolveClickHouseTarget("archive")
		require.NoError(t, err)
		assert.Equal(t, new(10), archive.MaxOpenConns)
		assert.Nil(t, archive.MaxThreads)
		assert.Equal(t, new(2), archive.ActivityPairingMaxSlices)
		assert.Nil(t, archive.ActivityPairingSliceSessions)
		assert.Nil(t, archive.ActivitySessionMemoMiB)
	})

	t.Run("validation rejects out-of-range and non-integer values", func(t *testing.T) {
		cases := []struct {
			name    string
			toml    map[string]any
			envKey  string
			envVal  string
			wantErr string
		}{
			{
				name:    "max_open_conns zero",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h", "max_open_conns": 0}},
				wantErr: "[clickhouse] max_open_conns must be at least 1, got 0; remove the key to use the default",
			},
			{
				name:    "max_threads negative",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h", "max_threads": -1}},
				wantErr: "[clickhouse] max_threads must be at least 0, got -1; remove the key to use the default",
			},
			{
				name:    "activity_pairing_max_slices zero",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h", "activity_pairing_max_slices": 0}},
				wantErr: "[clickhouse] activity_pairing_max_slices must be at least 1, got 0; remove the key to use the default",
			},
			{
				name:    "activity_pairing_slice_sessions zero",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h", "activity_pairing_slice_sessions": 0}},
				wantErr: "[clickhouse] activity_pairing_slice_sessions must be at least 1, got 0; remove the key to use the default",
			},
			{
				name:    "activity_session_memo_mib zero",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h", "activity_session_memo_mib": 0}},
				wantErr: "[clickhouse] activity_session_memo_mib must be at least 1, got 0; remove the key to use the default",
			},
			{
				name:    "env non-integer",
				toml:    map[string]any{"clickhouse": map[string]any{"url": "clickhouse://h"}},
				envKey:  "AGENTSVIEW_CLICKHOUSE_ACTIVITY_PAIRING_MAX_SLICES",
				envVal:  "many",
				wantErr: `invalid AGENTSVIEW_CLICKHOUSE_ACTIVITY_PAIRING_MAX_SLICES="many": must be an integer`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.envKey != "" {
					t.Setenv(tc.envKey, tc.envVal)
				}
				f := newConfigFixture(t)
				f.WriteTOML(t, tc.toml)
				cfg := f.LoadMinimal(t)
				_, err := cfg.ResolveClickHouse()
				require.EqualError(t, err, tc.wantErr)
			})
		}
	})

	t.Run("tuning keys cannot be used as named target names", func(t *testing.T) {
		for _, key := range []string{
			"max_open_conns",
			"max_threads",
			"activity_pairing_max_slices",
			"activity_pairing_slice_sessions",
			"activity_session_memo_mib",
		} {
			f := newConfigFixture(t)
			f.WriteTOML(t, map[string]any{
				"clickhouse": map[string]any{
					key: map[string]any{"url": "clickhouse://h"},
				},
			})
			_, err := LoadMinimal()
			require.Error(t, err, "key %q must not be accepted as a target name", key)
		}
	})
}
