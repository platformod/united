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
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/wire"
)

const (
	// actorEnv names the environment variable that supplies the audit actor
	// when --actor is absent.
	actorEnv = "UNITED_ACTOR"

	// actorFlag is the flag name shared by every offline command.
	actorFlag = "actor"
)

// ErrNotImplemented reports that a command's prologue succeeded but its body
// still needs an implementation. The rekey and cleanup bodies return it until
// the re-encryption and reconciliation work lands.
var ErrNotImplemented = errors.New("not implemented yet")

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

// newRekeyCommand returns the rekey subcommand. The body validates its inputs,
// then reports that the master key rotation is not implemented yet.
func newRekeyCommand(deps Deps) *cobra.Command {
	var oldKey, newKey, group string

	cmd := newCommand(deps, "rekey",
		"Re-wrap group data keys and re-encrypt state under a new master key",
		true,
		func(_ context.Context, _ *config.Config, _ string, out, _ io.Writer) error {
			if oldKey == "" || newKey == "" {
				return errors.New("rekey: --old-key and --new-key are required")
			}

			if _, err := crypto.ParseMasterKey(oldKey); err != nil {
				return fmt.Errorf("rekey: --old-key: %w", err)
			}

			if _, err := crypto.ParseMasterKey(newKey); err != nil {
				return fmt.Errorf("rekey: --new-key: %w", err)
			}

			fmt.Fprintln(out, "rekey: not implemented yet")

			return ErrNotImplemented
		})

	cmd.Flags().StringVar(&oldKey, "old-key", "", "current master key (standard base64, 32 bytes)")
	cmd.Flags().StringVar(&newKey, "new-key", "", "replacement master key (standard base64, 32 bytes)")
	cmd.Flags().StringVar(&group, "group", "", "limit the rekey to one group name")

	return cmd
}

// newVerifyCommand returns the verify subcommand. The body reports the stored
// counts and defers the integrity scan until it exists.
func newVerifyCommand(deps Deps) *cobra.Command {
	return newCommand(deps, "verify",
		"Check that stored state versions decrypt and match their digests",
		false,
		func(_ context.Context, _ *config.Config, _ string, out, _ io.Writer) error {
			return runVerify(deps.App, out)
		})
}

// runVerify reports the stored state and version counts. With no versions there
// is nothing to verify; with versions it refuses to claim a successful check
// until the integrity scan is implemented.
func runVerify(app core.App, out io.Writer) error {
	states, err := app.CountRecords("logical_states")
	if err != nil {
		return fmt.Errorf("verify: count logical states: %w", err)
	}

	versions, err := app.CountRecords("state_versions")
	if err != nil {
		return fmt.Errorf("verify: count state versions: %w", err)
	}

	fmt.Fprintf(out, "logical states: %d\n", states)
	fmt.Fprintf(out, "state versions: %d\n", versions)

	if versions == 0 {
		fmt.Fprintln(out, "no state versions to verify")

		return nil
	}

	fmt.Fprintln(out, "verify: integrity checks are not implemented yet")

	return ErrNotImplemented
}

// newCleanupCommand returns the cleanup subcommand. The body validates its
// flags, then reports that the reconciliation is not implemented yet.
func newCleanupCommand(deps Deps) *cobra.Command {
	var orphans, force bool

	cmd := newCommand(deps, "cleanup",
		"Reconcile stored state files with their database records",
		true,
		func(_ context.Context, _ *config.Config, _ string, out, _ io.Writer) error {
			if !orphans && !force {
				return errors.New("cleanup: pass --orphans to reconcile orphaned state files")
			}

			fmt.Fprintln(out, "cleanup: not implemented yet")

			return ErrNotImplemented
		})

	cmd.Flags().BoolVar(&orphans, "orphans", false,
		"reconcile state versions whose stored file is missing or unreferenced")
	cmd.Flags().BoolVar(&force, "force", false, "skip the confirmation prompt for a destructive cleanup")

	return cmd
}
