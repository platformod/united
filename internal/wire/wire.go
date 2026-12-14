// SPDX-License-Identifier: MPL-2.0

// Package wire is United's composition root. It binds PocketBase hooks to the
// application's key gate, routes, jobs, and telemetry shutdown.
package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/hooks"
	"github.com/platformod/united/internal/httpapi"
	"github.com/platformod/united/internal/jobs"
	_ "github.com/platformod/united/internal/migrations" // register domain migrations
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/telemetry"
)

const shutdownTimeout = 5 * time.Second

var (
	// errSettingsMissing means the migrations did not seed system_settings.
	errSettingsMissing = errors.New("system settings are missing")
	// errSentinelMissing means group keys exist without a sentinel to verify them.
	errSentinelMissing = errors.New("key sentinel is missing while group keys exist")
	// errGenerationMismatch means the configured and stored generations differ.
	errGenerationMismatch = errors.New("master key generation mismatch")
	// errSentinelMismatch means the master key does not decrypt the stored sentinel.
	errSentinelMismatch = errors.New("master key sentinel mismatch")
)

// Deps carries the runtime dependencies that the serve command builds.
type Deps struct {
	Config *config.Config

	// Logger is the operational logger built by the serve command. Slice 1
	// does not emit events yet; the startup catalog entries and request
	// logging that use it arrive with the Slice 2 routes and hooks.
	Logger *slog.Logger

	// Clock supplies time to the store and HTTP layer. A nil value uses the UTC
	// system clock.
	Clock state.Clock

	Shutdown telemetry.Shutdown
}

// Register binds the key gate, routes, and jobs to the app. It never binds
// OnBootstrap because application migrations have not run at that point.
func Register(app core.App, deps Deps) error {
	if deps.Config == nil {
		return errors.New("wire: config is required")
	}

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := KeyGate(se.App, deps.Config); err != nil {
			return err
		}

		clock := deps.Clock
		if clock == nil {
			clock = systemClock{}
		}

		st := store.New(se.App, deps.Config, deps.Logger, clock)

		hooks.Register(se.App, st, deps.Logger)

		httpapi.Register(se, httpapi.Deps{
			Verifier: st,
			States:   st,
			Locks:    st,
			Access:   st,
			Clock:    clock,
			Logger:   deps.Logger,
			Config:   deps.Config,
		})

		jobs.Register(se.App, jobs.Deps{
			App:    se.App,
			Logger: deps.Logger,
			Clock:  clock,
			Config: deps.Config,
		})

		return se.Next()
	})

	app.OnTerminate().BindFunc(func(te *core.TerminateEvent) error {
		// Cancel scheduled work first so an in-flight job stops before the
		// telemetry flush below.
		jobs.Shutdown()

		return te.Next()
	})

	app.OnTerminate().BindFunc(func(te *core.TerminateEvent) error {
		// Let the remaining terminate chain run first so its log records reach
		// the OTel pipeline, then flush. Join both errors: a chain failure must
		// not suppress the flush.
		nextErr := te.Next()

		if deps.Shutdown == nil {
			return nextErr
		}

		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		return errors.Join(nextErr, deps.Shutdown(ctx))
	})

	return nil
}

// systemClock is the production Clock used when Deps.Clock is nil.
type systemClock struct{}

// Now returns the current time in UTC.
func (systemClock) Now() time.Time {
	return time.Now().UTC()
}

// KeyGate refuses to run when the stored master key identity does not match the
// configured one. Serve calls it from OnServe, and offline tooling calls it
// after applying migrations. It never includes the key or the sentinel in an
// error.
func KeyGate(app core.App, cfg *config.Config) error {
	return keyGate(app, cfg)
}

// keyGate refuses to start when the stored master key identity does not match
// the configured one. It never includes the key or the sentinel in an error.
func keyGate(app core.App, cfg *config.Config) error {
	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errSettingsMissing
		}

		return fmt.Errorf("wire: load system settings: %w", err)
	}

	sentinel := settings.GetString("key_sentinel")
	if sentinel == "" {
		return initializeSentinel(app, settings, cfg)
	}

	return verifySentinel(settings, cfg, sentinel)
}

// initializeSentinel records the configured generation and a new sentinel on a
// database that has never held group keys.
func initializeSentinel(app core.App, settings *core.Record, cfg *config.Config) error {
	wrapped, err := hasWrappedGroupKey(app)
	if err != nil {
		return err
	}

	if wrapped {
		return errSentinelMissing
	}

	sentinel, err := crypto.NewSentinel(cfg.MasterKey)
	if err != nil {
		return err
	}

	settings.Set("master_key_generation", cfg.MasterKeyGeneration)
	settings.Set("key_sentinel", sentinel)

	if err := app.Save(settings); err != nil {
		return fmt.Errorf("wire: save key sentinel: %w", err)
	}

	return nil
}

// verifySentinel checks the stored generation and sentinel against the config.
func verifySentinel(settings *core.Record, cfg *config.Config, sentinel string) error {
	generation := settings.GetInt("master_key_generation")
	if generation != cfg.MasterKeyGeneration {
		return fmt.Errorf(
			"%w: configured %d, stored %d",
			errGenerationMismatch,
			cfg.MasterKeyGeneration,
			generation,
		)
	}

	if err := crypto.CheckSentinel(cfg.MasterKey, sentinel); err != nil {
		return fmt.Errorf("%w: %w", errSentinelMismatch, err)
	}

	return nil
}

// hasWrappedGroupKey reports whether any group already holds a wrapped data key.
func hasWrappedGroupKey(app core.App) (bool, error) {
	groups, err := app.FindAllRecords("groups")
	if err != nil {
		return false, fmt.Errorf("wire: list groups: %w", err)
	}

	for _, group := range groups {
		if group.GetString("wrapped_key") != "" {
			return true, nil
		}
	}

	return false, nil
}
