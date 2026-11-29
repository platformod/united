// SPDX-License-Identifier: MPL-2.0

// Package config loads and validates United's environment configuration.
// It is part of the PocketBase-free domain core.
package config

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/sethvargo/go-envconfig/v2"
)

const (
	masterKeyLen       = 32
	pbEncryptionKeyLen = 32
	maxStateSizeLimit  = 512 << 20
	minLockLease       = 5 * time.Minute
	maxLockLease       = 24 * time.Hour
)

// Mode selects the configuration requirements for how the process runs.
type Mode int

const (
	// ModeServe requires the secrets needed to serve Terraform requests.
	ModeServe Mode = iota
	// ModeCommand allows secrets to be absent because offline commands receive
	// them through flags.
	ModeCommand
)

// Config is the validated runtime configuration.
type Config struct {
	MasterKey           []byte
	MasterKeyGeneration int
	PBEncryptionKey     string
	MaxStateSize        int64
	DataDir             string
	ListenAddr          string
	TelemetryEnabled    bool
	LogLevel            slog.Level
	LockLeaseDuration   time.Duration
	Actor               string
}

// rawConfig is the environment-facing shape of Config. MasterKey uses
// envconfig.Base64Bytes so the environment value is decoded rather than
// assigned as raw base64 text.
type rawConfig struct {
	MasterKey           envconfig.Base64Bytes `env:"UNITED_MASTER_KEY"`
	MasterKeyGeneration int                   `env:"UNITED_MASTER_KEY_GENERATION,default=1"`
	PBEncryptionKey     string                `env:"UNITED_PB_ENCRYPTION"`
	MaxStateSize        int64                 `env:"UNITED_MAX_STATE_SIZE,default=15000000"`
	LockLeaseDuration   string                `env:"UNITED_LOCK_LEASE_DURATION,default=35m"`
	TelemetryEnabled    bool                  `env:"TELEMETRY_ENABLED,default=false"`
	LogLevel            string                `env:"LOG_LEVEL,default=info"`
	DataDir             string                `env:"UNITED_DATA_DIR,default=./pb_data"`
	ListenAddr          string                `env:"UNITED_LISTEN_ADDR,default=0.0.0.0:8090"`
	Actor               string                `env:"UNITED_ACTOR"`
}

// nonEmptyLookuper treats an environment variable that is set but empty as
// absent, so defaults apply and optional secrets stay nil.
type nonEmptyLookuper struct{ envconfig.Lookuper }

func (l nonEmptyLookuper) Lookup(key string) (string, bool) {
	value, ok := l.Lookuper.Lookup(key)
	if !ok || value == "" {
		return "", false
	}

	return value, true
}

// nameDecodeErrors validates typed values with the same parsers envconfig uses
// so a malformed value reports the environment variable instead of the Go
// field name.
func nameDecodeErrors(ctx context.Context, key, _, _, value string) (string, bool, error) {
	switch key {
	case "UNITED_MASTER_KEY":
		var decoded envconfig.Base64Bytes
		if err := decoded.EnvDecode(ctx, value); err != nil {
			return value, false, fmt.Errorf("%s: %w", key, err)
		}
	case "UNITED_MASTER_KEY_GENERATION":
		if _, err := strconv.ParseInt(value, 0, strconv.IntSize); err != nil {
			return value, false, fmt.Errorf("%s: %w", key, err)
		}
	case "UNITED_MAX_STATE_SIZE":
		if _, err := strconv.ParseInt(value, 0, 64); err != nil {
			return value, false, fmt.Errorf("%s: %w", key, err)
		}
	case "TELEMETRY_ENABLED":
		if _, err := strconv.ParseBool(value); err != nil {
			return value, false, fmt.Errorf("%s: %w", key, err)
		}
	}

	return value, false, nil
}

// Load reads the environment and returns a validated configuration. All
// errors are bootstrap errors that name the setting at fault.
func Load(ctx context.Context, mode Mode) (*Config, error) {
	raw, err := readRaw(ctx)
	if err != nil {
		return nil, err
	}

	cfg, err := newConfig(raw)
	if err != nil {
		return nil, err
	}

	if err := checkMode(cfg, raw.PBEncryptionKey, mode); err != nil {
		return nil, err
	}

	lease, err := parseLease(raw.LockLeaseDuration)
	if err != nil {
		return nil, err
	}

	cfg.LockLeaseDuration = lease

	if err := cfg.LogLevel.UnmarshalText([]byte(raw.LogLevel)); err != nil {
		return nil, fmt.Errorf("LOG_LEVEL: %w", err)
	}

	return cfg, nil
}

func readRaw(ctx context.Context) (rawConfig, error) {
	var raw rawConfig

	err := envconfig.Process(ctx, &envconfig.Config{
		Target:   &raw,
		Lookuper: nonEmptyLookuper{envconfig.OsLookuper()},
		Mutators: []envconfig.Mutator{envconfig.MutatorFunc(nameDecodeErrors)},
	})
	if err != nil {
		return rawConfig{}, fmt.Errorf("config: %w", err)
	}

	return raw, nil
}

func newConfig(raw rawConfig) (*Config, error) {
	key, err := decodeMasterKey(raw.MasterKey)
	if err != nil {
		return nil, err
	}

	if raw.MasterKeyGeneration < 1 {
		return nil, fmt.Errorf(
			"UNITED_MASTER_KEY_GENERATION must be at least 1, got %d",
			raw.MasterKeyGeneration,
		)
	}

	if raw.MaxStateSize < 1 || raw.MaxStateSize > maxStateSizeLimit {
		return nil, fmt.Errorf(
			"UNITED_MAX_STATE_SIZE must be between 1 and %d bytes, got %d",
			maxStateSizeLimit, raw.MaxStateSize,
		)
	}

	if raw.PBEncryptionKey != "" && len(raw.PBEncryptionKey) != pbEncryptionKeyLen {
		return nil, fmt.Errorf(
			"UNITED_PB_ENCRYPTION must be exactly %d characters, got %d",
			pbEncryptionKeyLen, len(raw.PBEncryptionKey),
		)
	}

	return &Config{
		MasterKey:           key,
		MasterKeyGeneration: raw.MasterKeyGeneration,
		PBEncryptionKey:     raw.PBEncryptionKey,
		MaxStateSize:        raw.MaxStateSize,
		DataDir:             raw.DataDir,
		ListenAddr:          raw.ListenAddr,
		TelemetryEnabled:    raw.TelemetryEnabled,
		Actor:               raw.Actor,
	}, nil
}

func decodeMasterKey(encoded envconfig.Base64Bytes) ([]byte, error) {
	if len(encoded) == 0 {
		return nil, nil
	}

	if len(encoded) != masterKeyLen {
		return nil, fmt.Errorf(
			"UNITED_MASTER_KEY must decode to exactly %d bytes, got %d",
			masterKeyLen, len(encoded),
		)
	}

	return append([]byte(nil), encoded...), nil
}

func checkMode(cfg *Config, pbEncryptionKey string, mode Mode) error {
	switch mode {
	case ModeServe:
		if len(cfg.MasterKey) == 0 {
			return fmt.Errorf("UNITED_MASTER_KEY is required in serve mode")
		}

		if pbEncryptionKey == "" {
			return fmt.Errorf(
				"UNITED_PB_ENCRYPTION is required in serve mode and must be exactly %d characters",
				pbEncryptionKeyLen,
			)
		}
	case ModeCommand:
	default:
		return fmt.Errorf("config: unknown mode %d", mode)
	}

	return nil
}

func parseLease(value string) (time.Duration, error) {
	lease, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("UNITED_LOCK_LEASE_DURATION: %w", err)
	}

	if lease < minLockLease || lease > maxLockLease {
		return 0, fmt.Errorf(
			"UNITED_LOCK_LEASE_DURATION must be between %s and %s, got %s",
			minLockLease, maxLockLease, lease,
		)
	}

	return lease, nil
}
