// SPDX-License-Identifier: MPL-2.0

// Command united runs the embedded PocketBase Terraform HTTP backend.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/pocketbase/pocketbase"
	pbcmd "github.com/pocketbase/pocketbase/cmd"
	"github.com/pocketbase/pocketbase/plugins/migratecmd"
	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/offline"
	"github.com/platformod/united/internal/telemetry"
	"github.com/platformod/united/internal/wire"
)

// encryptionEnv names the environment variable that holds PocketBase's
// settings encryption key. It is paired with UNITED_PB_ENCRYPTION in config.
const encryptionEnv = "UNITED_PB_ENCRYPTION"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "united: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	// Command mode only needs the data directory and listen address. Secrets
	// are loaded by the serve command so offline commands never start OTel.
	base, err := config.Load(ctx, config.ModeCommand)
	if err != nil {
		return err
	}

	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:       base.DataDir,
		DefaultEncryptionEnv: encryptionEnv,
	})

	serve := pbcmd.NewServeCommand(app, false)
	serve.PreRunE = func(*cobra.Command, []string) error {
		cfg, err := config.Load(ctx, config.ModeServe)
		if err != nil {
			return err
		}

		shutdown, otelHandler, err := telemetry.Setup(ctx, telemetry.SetupConfig{
			Enabled:     cfg.TelemetryEnabled,
			ServiceName: "united",
		})
		if err != nil {
			return err
		}

		logger := telemetry.NewLogger(cfg.LogLevel, cfg.TelemetryEnabled, otelHandler)

		return wire.Register(app, wire.Deps{Config: cfg, Logger: logger, Shutdown: shutdown})
	}

	if flag := serve.PersistentFlags().Lookup("http"); flag != nil {
		flag.DefValue = base.ListenAddr

		if err := flag.Value.Set(base.ListenAddr); err != nil {
			return fmt.Errorf("set --http default: %w", err)
		}
	}

	app.RootCmd.AddCommand(serve)
	app.RootCmd.AddCommand(pbcmd.NewSuperuserCommand(app))
	app.RootCmd.AddCommand(newDevSeedCommand(app))
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{Automigrate: false})

	// Offline commands apply migrations and pass the key gate themselves, so
	// they are registered before Execute bootstraps the app.
	offline.Register(app.RootCmd, offline.Deps{App: app})

	return app.Execute()
}
