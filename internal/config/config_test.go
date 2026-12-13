// SPDX-License-Identifier: MPL-2.0

package config_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/platformod/united/internal/config"
)

const (
	testPBEncryptionKey = "0123456789abcdef0123456789abcdef"
	testMasterKeyB64    = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
)

// allEnvVars lists every setting Load reads. Every test unsets all of them so
// an ambient shell value can never change the result.
var allEnvVars = []string{
	"UNITED_MASTER_KEY",
	"UNITED_MASTER_KEY_GENERATION",
	"UNITED_PB_ENCRYPTION",
	"UNITED_MAX_STATE_SIZE",
	"UNITED_LOCK_LEASE_DURATION",
	"TELEMETRY_ENABLED",
	"LOG_LEVEL",
	"UNITED_DATA_DIR",
	"UNITED_LISTEN_ADDR",
	"UNITED_ACTOR",
}

// setEnv unsets every setting and then applies overrides, so an omitted
// setting exercises its default tag. The ambient values are restored after the
// test.
func setEnv(t *testing.T, overrides map[string]string) {
	t.Helper()

	for _, name := range allEnvVars {
		if value, ok := os.LookupEnv(name); ok {
			t.Cleanup(func() { _ = os.Setenv(name, value) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(name) })
		}

		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}

	for name, value := range overrides {
		if err := os.Setenv(name, value); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
}

// serveEnv returns the overrides needed for a valid serve-mode configuration.
func serveEnv(overrides map[string]string) map[string]string {
	env := map[string]string{
		"UNITED_MASTER_KEY":    testMasterKeyB64,
		"UNITED_PB_ENCRYPTION": testPBEncryptionKey,
	}

	for name, value := range overrides {
		env[name] = value
	}

	return env
}

func assertDefaults(t *testing.T, cfg *config.Config) {
	t.Helper()

	if got, want := cfg.MaxStateSize, int64(15_000_000); got != want {
		t.Errorf("MaxStateSize = %d, want %d", got, want)
	}

	if got, want := cfg.LockLeaseDuration, 35*time.Minute; got != want {
		t.Errorf("LockLeaseDuration = %s, want %s", got, want)
	}

	if got, want := cfg.TelemetryEnabled, false; got != want {
		t.Errorf("TelemetryEnabled = %t, want %t", got, want)
	}

	if got, want := cfg.LogLevel, slog.LevelInfo; got != want {
		t.Errorf("LogLevel = %s, want %s", got, want)
	}

	if got, want := cfg.DataDir, "./pb_data"; got != want {
		t.Errorf("DataDir = %q, want %q", got, want)
	}

	if got, want := cfg.ListenAddr, "0.0.0.0:8090"; got != want {
		t.Errorf("ListenAddr = %q, want %q", got, want)
	}

	if got, want := cfg.MasterKeyGeneration, 1; got != want {
		t.Errorf("MasterKeyGeneration = %d, want %d", got, want)
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, serveEnv(nil))

	cfg, err := config.Load(context.Background(), config.ModeServe)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	assertDefaults(t, cfg)

	wantKey, err := base64.StdEncoding.DecodeString(testMasterKeyB64)
	if err != nil {
		t.Fatalf("decode test key: %v", err)
	}

	if !bytes.Equal(cfg.MasterKey, wantKey) {
		t.Errorf("MasterKey = %x, want %x", cfg.MasterKey, wantKey)
	}

	if got, want := cfg.PBEncryptionKey, testPBEncryptionKey; got != want {
		t.Errorf("PBEncryptionKey = %q, want %q", got, want)
	}

	if got, want := cfg.Actor, ""; got != want {
		t.Errorf("Actor = %q, want %q", got, want)
	}
}

func TestServeRequiresMasterKey(t *testing.T) {
	setEnv(t, serveEnv(map[string]string{"UNITED_MASTER_KEY": ""}))

	cfg, err := config.Load(context.Background(), config.ModeServe)
	if err == nil {
		t.Fatalf("Load() = %+v, want error", cfg)
	}

	if !strings.Contains(err.Error(), "UNITED_MASTER_KEY") {
		t.Errorf("error %q does not name UNITED_MASTER_KEY", err)
	}
}

func TestServeRequiresPBEncryption(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "unset", key: "", wantErr: true},
		{name: "too short", key: strings.Repeat("a", 31), wantErr: true},
		{name: "too long", key: strings.Repeat("a", 33), wantErr: true},
		{name: "valid", key: strings.Repeat("a", 32), wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{"UNITED_PB_ENCRYPTION": tt.key}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Load() = %+v, want error", cfg)
				}

				if !strings.Contains(err.Error(), "UNITED_PB_ENCRYPTION") {
					t.Errorf("error %q does not name UNITED_PB_ENCRYPTION", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
		})
	}
}

func TestCommandAllowsMissingMasterKey(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		pbKey   string
		wantKey bool
	}{
		{name: "both unset", key: "", pbKey: "", wantKey: false},
		{name: "encryption set", key: "", pbKey: testPBEncryptionKey, wantKey: false},
		{name: "key set", key: testMasterKeyB64, pbKey: "", wantKey: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := map[string]string{}
			if tt.key != "" {
				overrides["UNITED_MASTER_KEY"] = tt.key
			}

			if tt.pbKey != "" {
				overrides["UNITED_PB_ENCRYPTION"] = tt.pbKey
			}

			setEnv(t, overrides)

			cfg, err := config.Load(context.Background(), config.ModeCommand)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			assertDefaults(t, cfg)

			if tt.wantKey {
				if len(cfg.MasterKey) == 0 {
					t.Error("MasterKey is empty, want decoded key")
				}
			} else if cfg.MasterKey != nil {
				t.Errorf("MasterKey = %x, want nil", cfg.MasterKey)
			}
		})
	}
}

func TestLoadRejectsMalformedMasterKey(t *testing.T) {
	setEnv(t, serveEnv(map[string]string{"UNITED_MASTER_KEY": "not-base64!!!"}))

	cfg, err := config.Load(context.Background(), config.ModeServe)
	if err == nil {
		t.Fatalf("Load() = %+v, want error", cfg)
	}
}

func TestLoadRejectsWrongLengthMasterKey(t *testing.T) {
	tests := []struct {
		name  string
		bytes int
	}{
		{name: "31 bytes", bytes: 31},
		{name: "33 bytes", bytes: 33},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x01}, tt.bytes))
			setEnv(t, serveEnv(map[string]string{"UNITED_MASTER_KEY": key}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if err == nil {
				t.Fatalf("Load() = %+v, want error", cfg)
			}

			if !strings.Contains(err.Error(), "UNITED_MASTER_KEY") {
				t.Errorf("error %q does not name UNITED_MASTER_KEY", err)
			}
		})
	}
}

func TestLoadRejectsZeroGeneration(t *testing.T) {
	for _, generation := range []string{"0", "-1"} {
		t.Run(generation, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{"UNITED_MASTER_KEY_GENERATION": generation}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if err == nil {
				t.Fatalf("Load() = %+v, want error", cfg)
			}

			if !strings.Contains(err.Error(), "UNITED_MASTER_KEY_GENERATION") {
				t.Errorf("error %q does not name UNITED_MASTER_KEY_GENERATION", err)
			}
		})
	}
}

func TestLoadRejectsMalformedTypedValues(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "generation", key: "UNITED_MASTER_KEY_GENERATION", value: "ten"},
		{name: "max state size", key: "UNITED_MAX_STATE_SIZE", value: "abc"},
		{name: "telemetry", key: "TELEMETRY_ENABLED", value: "banana"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{tt.key: tt.value}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if err == nil {
				t.Fatalf("Load() = %+v, want error", cfg)
			}
		})
	}
}

func TestLoadRejectsBadPBEncryption(t *testing.T) {
	for _, key := range []string{strings.Repeat("a", 31), strings.Repeat("a", 33)} {
		t.Run(key, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{"UNITED_PB_ENCRYPTION": key}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if err == nil {
				t.Fatalf("Load() = %+v, want error", cfg)
			}

			if !strings.Contains(err.Error(), "UNITED_PB_ENCRYPTION") {
				t.Errorf("error %q does not name UNITED_PB_ENCRYPTION", err)
			}
		})
	}
}

func TestLoadRejectsBadMaxStateSize(t *testing.T) {
	tests := []struct {
		name    string
		size    string
		wantErr bool
	}{
		{name: "zero", size: "0", wantErr: true},
		{name: "negative", size: "-1", wantErr: true},
		{name: "above ceiling", size: "536870913", wantErr: true},
		{name: "at ceiling", size: "536870912", wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{"UNITED_MAX_STATE_SIZE": tt.size}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Load() = %+v, want error", cfg)
				}

				if !strings.Contains(err.Error(), "UNITED_MAX_STATE_SIZE") {
					t.Errorf("error %q does not name UNITED_MAX_STATE_SIZE", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			if got, want := cfg.MaxStateSize, int64(536870912); got != want {
				t.Errorf("MaxStateSize = %d, want %d", got, want)
			}
		})
	}
}

func TestLoadRejectsBadLockLease(t *testing.T) {
	tests := []struct {
		name     string
		lease    string
		wantErr  bool
		wantName bool
		want     time.Duration
	}{
		{name: "just below minimum", lease: "4m59s", wantErr: true, wantName: true},
		{name: "just above maximum", lease: "24h1s", wantErr: true, wantName: true},
		{name: "not a duration", lease: "banana", wantErr: true},
		{name: "minimum", lease: "5m", wantErr: false, want: 5 * time.Minute},
		{name: "maximum", lease: "24h", wantErr: false, want: 24 * time.Hour},
		{name: "unset", lease: "", wantErr: false, want: 35 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := map[string]string{}
			if tt.lease != "" {
				overrides["UNITED_LOCK_LEASE_DURATION"] = tt.lease
			}

			setEnv(t, serveEnv(overrides))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Load() = %+v, want error", cfg)
				}

				if tt.wantName && !strings.Contains(err.Error(), "UNITED_LOCK_LEASE_DURATION") {
					t.Errorf("error %q does not name UNITED_LOCK_LEASE_DURATION", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			if got := cfg.LockLeaseDuration; got != tt.want {
				t.Errorf("LockLeaseDuration = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestLoadRejectsBadLogLevel(t *testing.T) {
	tests := []struct {
		name    string
		level   string
		wantErr bool
		want    slog.Level
	}{
		{name: "unknown", level: "verbose", wantErr: true},
		{name: "debug", level: "debug", wantErr: false, want: slog.LevelDebug},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, serveEnv(map[string]string{"LOG_LEVEL": tt.level}))

			cfg, err := config.Load(context.Background(), config.ModeServe)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Load() = %+v, want error", cfg)
				}

				if !strings.Contains(err.Error(), "LOG_LEVEL") {
					t.Errorf("error %q does not name LOG_LEVEL", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			if got := cfg.LogLevel; got != tt.want {
				t.Errorf("LogLevel = %s, want %s", got, tt.want)
			}
		})
	}
}
