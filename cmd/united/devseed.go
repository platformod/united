// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
)

const (
	// devSeedEnv gates the command so it can never run in production.
	devSeedEnv = "DEV"
	// devSeedEnvValue is the only accepted value of devSeedEnv.
	devSeedEnvValue = "true"
	// devSeedEmail identifies the operator user that owns the seeded group.
	devSeedEmail = "dev@united.local"
	// devSeedGroup is the default group name the harness targets.
	devSeedGroup = "dev"
	// devSeedPasswordBytes is the random password stored on the operator user.
	// The user never signs in; the value is not printed.
	devSeedPasswordBytes = 32
)

// newDevSeedCommand returns the hidden development fixture command. It requires
// DEV=true, applies migrations, runs the startup key gate, and creates one group
// with its owner membership and Terraform credential.
func newDevSeedCommand(app *pocketbase.PocketBase) *cobra.Command {
	var group string

	cmd := &cobra.Command{
		Use:          "dev-seed",
		Short:        "Create a development group and Terraform credential",
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDevSeed(cmd.Context(), cmd.OutOrStdout(), app, group)
		},
	}

	cmd.Flags().StringVar(&group, "group", devSeedGroup,
		"group name to create (defaults to "+devSeedGroup+")")

	return cmd
}

// runDevSeed performs the seed. It prints only the group ID and the one-time
// credential; the master key, PB encryption key, wrapped key, and password hash
// never leave the process.
func runDevSeed(ctx context.Context, out io.Writer, app *pocketbase.PocketBase, groupName string) error {
	if os.Getenv(devSeedEnv) != devSeedEnvValue {
		return fmt.Errorf("dev-seed requires %s=%s", devSeedEnv, devSeedEnvValue)
	}

	cfg, err := config.Load(ctx, config.ModeServe)
	if err != nil {
		return err
	}

	if err := app.RunAllMigrations(); err != nil {
		return fmt.Errorf("dev-seed: apply migrations: %w", err)
	}

	if err := wire.KeyGate(app, cfg); err != nil {
		return fmt.Errorf("dev-seed: %w", err)
	}

	user, err := ensureDevSeedUser(app)
	if err != nil {
		return err
	}

	group, password, err := store.New(app, cfg, nil, nil).CreateGroup(
		ctx,
		store.Actor{Type: "user", ID: user.Id},
		groupName,
	)
	if err != nil {
		return fmt.Errorf("dev-seed: %w", err)
	}

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		return fmt.Errorf("dev-seed: find credential: %w", err)
	}

	fmt.Fprintf(out, "UNITED_GROUP_ID=%s\n", group.ID)
	fmt.Fprintf(out, "UNITED_USERNAME=%s\n", credential.GetString("username"))
	fmt.Fprintf(out, "UNITED_PASSWORD=%s\n", password)

	return nil
}

// ensureDevSeedUser returns the fixed operator user, creating it when absent.
func ensureDevSeedUser(app core.App) (*core.Record, error) {
	user, err := app.FindAuthRecordByEmail("users", devSeedEmail)
	if err == nil {
		return user, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("dev-seed: find operator user: %w", err)
	}

	collection, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, fmt.Errorf("dev-seed: find users collection: %w", err)
	}

	password, err := randomDevSeedPassword()
	if err != nil {
		return nil, err
	}

	user = core.NewRecord(collection)
	user.SetEmail(devSeedEmail)
	user.SetPassword(password)
	user.Set("verified", true)

	if err := app.Save(user); err != nil {
		return nil, fmt.Errorf("dev-seed: save operator user: %w", err)
	}

	return user, nil
}

// randomDevSeedPassword returns an unprinted random password for the operator
// user so the fixture never carries a shared credential.
func randomDevSeedPassword() (string, error) {
	buf := make([]byte, devSeedPasswordBytes)

	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("dev-seed: read random bytes: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(buf), nil
}
