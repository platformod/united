// SPDX-License-Identifier: MPL-2.0

// Package offline implements United's offline maintenance commands. An offline
// command runs against the data directory of a stopped server: it applies every
// migration, passes the startup key gate, and then runs its body. Offline
// commands never start the HTTP server and never initialize telemetry, so they
// write plain lines to stdout instead of structured log records.
package offline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/wire"
)

const (
	// actorEnv names the environment variable that supplies the audit actor
	// when --actor is absent.
	actorEnv = "UNITED_ACTOR"

	// actorFlag is the flag name shared by every offline command.
	actorFlag = "actor"
)

// Deps carries the offline command dependencies. Config and Logger are
// optional: a nil Config means each command loads the serve configuration, and
// Logger is reserved for operational events, never user-facing output.
type Deps struct {
	Config *config.Config
	Logger *slog.Logger
	App    core.App
}

// Register adds the rekey, verify, and cleanup subcommands to root. It must run
// before app.Execute(), which bootstraps the app; a command never calls
// Bootstrap again because a second call re-fires every OnBootstrap hook.
func Register(root *cobra.Command, deps Deps) {
	root.AddCommand(
		newRekeyCommand(deps),
		newVerifyCommand(deps),
		newCleanupCommand(deps),
	)
}

// bodyFunc is a command body. It runs after the shared prologue resolved the
// configuration, applied migrations, and passed the key gate.
type bodyFunc func(ctx context.Context, cfg *config.Config, actor string, out, errOut io.Writer) error

// newCommand builds an offline subcommand with the shared --actor flag and the
// shared prologue. writesAudit marks a command that records audit events and
// therefore requires an actor.
func newCommand(deps Deps, use, short string, writesAudit bool, body bodyFunc) *cobra.Command {
	var actor string

	cmd := &cobra.Command{
		Use:           use,
		Short:         short,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, deps, actor, writesAudit, body)
		},
	}

	// The flag is persistent so every offline command inherits the same audit
	// actor contract, including the subcommands later slices add.
	cmd.PersistentFlags().StringVar(&actor, actorFlag, "",
		"audit actor recorded on written events (defaults to "+actorEnv+")")

	return cmd
}

// run performs the ordered offline prologue and then calls body.
func run(cmd *cobra.Command, deps Deps, actorFlagValue string, writesAudit bool, body bodyFunc) error {
	if deps.App == nil {
		return errors.New("offline: app is required")
	}

	if !deps.App.IsBootstrapped() {
		return errors.New("offline: app is not bootstrapped; run the command through the app launcher")
	}

	cfg, err := prepare(cmd.Context(), deps)
	if err != nil {
		return err
	}

	actor := resolveActor(cfg, actorFlagValue)
	if writesAudit && actor == "" {
		msg := fmt.Sprintf("missing audit actor: pass --%s or set %s", actorFlag, actorEnv)

		fmt.Fprintln(cmd.ErrOrStderr(), msg)

		return errors.New(msg)
	}

	return body(cmd.Context(), cfg, actor, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

// prepare resolves the configuration, applies every migration, and passes the
// startup key gate. It mirrors the serve order so an offline command sees
// exactly the database serve would see.
func prepare(ctx context.Context, deps Deps) (*config.Config, error) {
	cfg := deps.Config
	if cfg == nil {
		loaded, err := config.Load(ctx, config.ModeServe)
		if err != nil {
			return nil, err
		}

		cfg = loaded
	}

	if err := deps.App.RunAllMigrations(); err != nil {
		return nil, fmt.Errorf("offline: apply migrations: %w", err)
	}

	if err := wire.KeyGate(deps.App, cfg); err != nil {
		return nil, fmt.Errorf("offline: %w", err)
	}

	return cfg, nil
}

// resolveActor returns the audit actor from the flag, then the configuration,
// then the environment. An empty result means the command has no actor.
func resolveActor(cfg *config.Config, flagValue string) string {
	if flagValue != "" {
		return flagValue
	}

	if cfg != nil && cfg.Actor != "" {
		return cfg.Actor
	}

	return os.Getenv(actorEnv)
}
