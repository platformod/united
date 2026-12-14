// SPDX-License-Identifier: MPL-2.0

package offline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/jobs"
)

// newCleanupCommand returns the cleanup subcommand. Orphan reconciliation is
// the only cleanup mode; --force disables the mass-deletion brake and is valid
// only together with --orphans. The run writes no security audit event.
func newCleanupCommand(deps Deps) *cobra.Command {
	var orphans, force bool

	cmd := newCommand(deps, "cleanup",
		"Reconcile stored state files with their database records",
		false,
		func(ctx context.Context, cfg *config.Config, _ string, out, _ io.Writer) error {
			if !orphans {
				if force {
					return errors.New("cleanup: --force requires --orphans")
				}

				return errors.New("cleanup: pass --orphans to reconcile orphaned state files")
			}

			summary, err := jobs.RunOrphanReconciliationOnce(ctx, jobs.Deps{
				App:    deps.App,
				Logger: cleanupLogger(deps),
				Config: cfg,
			}, force)
			if err != nil {
				return fmt.Errorf("cleanup: %w", err)
			}

			fmt.Fprintf(out,
				"orphans: listed=%d candidates=%d deleted=%d skipped=%d failed=%d braked=%t\n",
				summary.Listed, summary.Candidates, summary.Deleted,
				summary.Skipped, summary.Failed, summary.Braked)

			return nil
		})

	cmd.Flags().BoolVar(&orphans, "orphans", false,
		"reconcile state versions whose stored file is missing or unreferenced")
	cmd.Flags().BoolVar(&force, "force", false,
		"delete orphaned files even when the mass-deletion brake would stop the scan")

	return cmd
}

// cleanupLogger keeps an offline cleanup quiet by default. A caller that
// supplies a logger still receives the job's operational events.
func cleanupLogger(deps Deps) *slog.Logger {
	if deps.Logger != nil {
		return deps.Logger
	}

	return slog.New(slog.DiscardHandler)
}
