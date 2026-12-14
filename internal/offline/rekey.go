// SPDX-License-Identifier: MPL-2.0

package offline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/store"
)

// newRekeyCommand returns the rekey subcommand. With --group it repairs one
// group's wrapped data key; otherwise it rekeys every group under a new master
// key. Both paths re-encrypt in one transaction and audit through the store.
func newRekeyCommand(deps Deps) *cobra.Command {
	var oldKey, newKey, group string

	cmd := newCommand(deps, "rekey",
		"Re-wrap group data keys and re-encrypt the sentinel under a new master key",
		true,
		func(ctx context.Context, cfg *config.Config, actor string, out, _ io.Writer) error {
			if oldKey == "" || newKey == "" {
				return errors.New("rekey: --old-key and --new-key are required")
			}

			oldMaster, err := crypto.ParseMasterKey(oldKey)
			if err != nil {
				return fmt.Errorf("rekey: --old-key: %w", err)
			}

			newMaster, err := crypto.ParseMasterKey(newKey)
			if err != nil {
				return fmt.Errorf("rekey: --new-key: %w", err)
			}

			if bytes.Equal(oldMaster, newMaster) {
				return errors.New("rekey: --old-key and --new-key must differ")
			}

			st := store.New(deps.App, cfg, deps.Logger, nil)
			rekeyActor := store.Actor{Type: "offline_operator", ID: actor}

			if group != "" {
				if err := st.RepairGroupKey(ctx, rekeyActor, group, oldMaster, newMaster); err != nil {
					return fmt.Errorf("rekey: %w", err)
				}

				fmt.Fprintf(out, "repaired group %s\n", group)

				return nil
			}

			count, fromGeneration, toGeneration, err := st.RekeyAll(ctx, rekeyActor, oldMaster, newMaster)
			if err != nil {
				return fmt.Errorf("rekey: %w", err)
			}

			fmt.Fprintf(out, "rekeyed %d groups: generation %d -> %d\n",
				count, fromGeneration, toGeneration)

			return nil
		})

	cmd.Flags().StringVar(&oldKey, "old-key", "", "current master key (standard base64, 32 bytes)")
	cmd.Flags().StringVar(&newKey, "new-key", "", "replacement master key (standard base64, 32 bytes)")
	cmd.Flags().StringVar(&group, "group", "", "repair one existing group by id instead of rekeying all groups")

	return cmd
}
