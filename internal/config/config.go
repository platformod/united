// SPDX-License-Identifier: MPL-2.0

// Package config loads and validates United's environment configuration.
// It is part of the PocketBase-free domain core.
package config

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/sethvargo/go-envconfig/v2"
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

// rawConfig is the environment-facing shape of Config. Validation runs over
// this struct, and the tag-name function below reports the env var name.
type rawConfig struct {
	MasterKey           envconfig.Base64Bytes `env:"UNITED_MASTER_KEY"                       validate:"omitempty,len=32"`
	MasterKeyGeneration int                   `env:"UNITED_MASTER_KEY_GENERATION,default=1"  validate:"gte=1"`
	PBEncryptionKey     string                `env:"UNITED_PB_ENCRYPTION"                    validate:"omitempty,len=32"`
	MaxStateSize        int64                 `env:"UNITED_MAX_STATE_SIZE,default=15000000"  validate:"gte=1,lte=536870912"`                 //nolint:lll // Struct tags stay on one line.
	LockLeaseDuration   time.Duration         `env:"UNITED_LOCK_LEASE_DURATION,default=35m"  validate:"gte=300000000000,lte=86400000000000"` //nolint:lll // Struct tags stay on one line.
	TelemetryEnabled    bool                  `env:"TELEMETRY_ENABLED,default=false"`
	LogLevel            string                `env:"LOG_LEVEL,default=info"                  validate:"required,oneof=debug info warn error"` //nolint:lll // Struct tags stay on one line.
	DataDir             string                `env:"UNITED_DATA_DIR,default=./pb_data"       validate:"required"`
	ListenAddr          string                `env:"UNITED_LISTEN_ADDR,default=0.0.0.0:8090" validate:"required"`
	Actor               string                `env:"UNITED_ACTOR"`
}

// serveSecrets applies the requirements that only exist in serve mode.
type serveSecrets struct {
	MasterKey       []byte `env:"UNITED_MASTER_KEY"    validate:"required,len=32"`
	PBEncryptionKey string `env:"UNITED_PB_ENCRYPTION" validate:"required,len=32"`
}

var validate = newValidator()

// newValidator builds a validator that names fields by their env var rather
// than their Go field name.
func newValidator() *validator.Validate {
	v := validator.New()
	v.RegisterTagNameFunc(func(field reflect.StructField) string {
		name, _, _ := strings.Cut(field.Tag.Get("env"), ",")
		if name == "" {
			return field.Name
		}

		return name
	})

	return v
}

// Load reads the environment and returns a validated configuration. All
// errors are bootstrap errors that name the setting at fault.
func Load(ctx context.Context, mode Mode) (*Config, error) {
	var raw rawConfig

	if err := envconfig.Process(ctx, &raw); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	if err := validate.Struct(raw); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	if err := checkMode(raw, mode); err != nil {
		return nil, err
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(raw.LogLevel)); err != nil {
		return nil, fmt.Errorf("LOG_LEVEL: %w", err)
	}

	return &Config{
		MasterKey:           copyKey(raw.MasterKey),
		MasterKeyGeneration: raw.MasterKeyGeneration,
		PBEncryptionKey:     raw.PBEncryptionKey,
		MaxStateSize:        raw.MaxStateSize,
		DataDir:             raw.DataDir,
		ListenAddr:          raw.ListenAddr,
		TelemetryEnabled:    raw.TelemetryEnabled,
		LogLevel:            level,
		LockLeaseDuration:   raw.LockLeaseDuration,
		Actor:               raw.Actor,
	}, nil
}

// checkMode validates the settings whose requirements depend on the mode.
func checkMode(raw rawConfig, mode Mode) error {
	switch mode {
	case ModeServe:
		secrets := serveSecrets{
			MasterKey:       []byte(raw.MasterKey),
			PBEncryptionKey: raw.PBEncryptionKey,
		}
		if err := validate.Struct(secrets); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	case ModeCommand:
	default:
		return fmt.Errorf("config: unknown mode %d", mode)
	}

	return nil
}

// copyKey returns a copy of the decoded key, or nil when the key is absent.
func copyKey(key []byte) []byte {
	if len(key) == 0 {
		return nil
	}

	return append([]byte(nil), key...)
}
