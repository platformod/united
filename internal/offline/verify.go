// SPDX-License-Identifier: MPL-2.0

package offline

import (
	"context"
	"fmt"
	"io"

	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/store"
)

// newVerifyCommand returns the verify subcommand. It checks every retained
// state version, including non-current and tombstoned history, and never
// mutates a row or a file.
func newVerifyCommand(deps Deps) *cobra.Command {
	return newCommand(deps, "verify",
		"Check that stored state versions decrypt and match their digests",
		false,
		func(ctx context.Context, cfg *config.Config, _ string, out, _ io.Writer) error {
			return runVerify(ctx, deps.App, cfg, out)
		})
}

// runVerify decrypts and checks every stored version. It prints one line per
// failure, then a summary, and returns an error when any version failed so the
// process exits non-zero. It never prints bytes, ciphertext, keys, or digests.
func runVerify(ctx context.Context, app core.App, cfg *config.Config, out io.Writer) error {
	st := store.New(app, cfg, nil, nil)

	checks, err := st.VerifyAllVersions(ctx)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}

	if len(checks) == 0 {
		fmt.Fprintln(out, "no state versions to verify")

		return nil
	}

	failed := 0

	for _, check := range checks {
		if check.Class == "" {
			continue
		}

		failed++

		fmt.Fprintf(out, "version %s state %s group %s failed: %s\n",
			check.VersionID, check.StateID, check.GroupID, check.Class)
	}

	fmt.Fprintf(out, "verified %d versions: %d failed\n", len(checks), failed)

	if failed > 0 {
		return fmt.Errorf("verify: %d state versions failed", failed)
	}

	return nil
}
