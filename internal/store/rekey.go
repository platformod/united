// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/crypto"
)

// ErrGroupKeyMissing means a group has no wrapped data key to repair.
var ErrGroupKeyMissing = errors.New("group wrapped key is missing")

// RekeyAll re-wraps every group data key from oldMaster to newMaster, advances
// the master key generation, re-encrypts the key sentinel, and appends one
// master_key_rekeyed event in a single transaction. A failure rolls back every
// change, including the audit event. State documents are never rewritten
// because the group data key itself is unchanged.
func (s *Store) RekeyAll(
	ctx context.Context,
	actor Actor,
	oldMaster, newMaster []byte,
) (groups int, fromGeneration, toGeneration int, err error) {
	err = s.app.RunInTransaction(func(txApp core.App) error {
		settings, from, err := rekeySettings(txApp, oldMaster)
		if err != nil {
			return err
		}

		fromGeneration = from

		groups, err = rewrapGroups(txApp, oldMaster, newMaster)
		if err != nil {
			return err
		}

		toGeneration = fromGeneration + 1

		if err := saveRekeySettings(txApp, settings, newMaster, toGeneration); err != nil {
			return err
		}

		return s.writeAudit(txApp, auditMasterKeyRekeyed(actor, fromGeneration, toGeneration, auditHost()))
	})
	if err != nil {
		return 0, 0, 0, err
	}

	return groups, fromGeneration, toGeneration, nil
}

// rekeySettings loads system_settings, verifies the stored sentinel against the
// old master key, and returns the current generation.
func rekeySettings(app core.App, oldMaster []byte) (*core.Record, int, error) {
	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, errors.New("store: rekey: system settings are missing")
		}

		return nil, 0, fmt.Errorf("store: load system settings: %w", err)
	}

	sentinel := settings.GetString("key_sentinel")
	if sentinel == "" {
		return nil, 0, errors.New("store: rekey: key sentinel is missing")
	}

	if err := crypto.CheckSentinel(oldMaster, sentinel); err != nil {
		return nil, 0, fmt.Errorf("store: rekey: %w", err)
	}

	return settings, settings.GetInt("master_key_generation"), nil
}

// rewrapGroups unwraps every group data key with the old master key and saves
// it wrapped with the new one. It returns the number of groups re-wrapped.
func rewrapGroups(app core.App, oldMaster, newMaster []byte) (int, error) {
	records, err := app.FindAllRecords("groups")
	if err != nil {
		return 0, fmt.Errorf("store: list groups to rekey: %w", err)
	}

	groups := 0

	for _, group := range records {
		wrapped := group.GetString("wrapped_key")
		if wrapped == "" {
			continue
		}

		groupKey, err := crypto.UnwrapGroupKey(wrapped, oldMaster)
		if err != nil {
			return 0, fmt.Errorf("store: rekey group %q: %w", group.Id, err)
		}

		rewrapped, err := crypto.WrapGroupKey(groupKey, newMaster)
		if err != nil {
			return 0, fmt.Errorf("store: rekey group %q: %w", group.Id, err)
		}

		group.Set("wrapped_key", rewrapped)

		if err := app.Save(group); err != nil {
			return 0, fmt.Errorf("store: save rekeyed group %q: %w", group.Id, err)
		}

		groups++
	}

	return groups, nil
}

// saveRekeySettings re-encrypts the sentinel under the new master key and
// records the advanced generation.
func saveRekeySettings(
	app core.App,
	settings *core.Record,
	newMaster []byte,
	toGeneration int,
) error {
	newSentinel, err := crypto.NewSentinel(newMaster)
	if err != nil {
		return fmt.Errorf("store: rekey sentinel: %w", err)
	}

	settings.Set("master_key_generation", toGeneration)
	settings.Set("key_sentinel", newSentinel)

	if err := app.Save(settings); err != nil {
		return fmt.Errorf("store: save rekeyed settings: %w", err)
	}

	return nil
}

// RepairGroupKey re-wraps one existing group's data key from oldMaster to
// newMaster. It does not advance the generation and appends one
// group_key_repaired event. A missing group, a missing wrapped key, or a
// decryption failure changes nothing.
func (s *Store) RepairGroupKey(
	ctx context.Context,
	actor Actor,
	groupID string,
	oldMaster, newMaster []byte,
) error {
	return s.app.RunInTransaction(func(txApp core.App) error {
		group, err := txApp.FindRecordById("groups", groupID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGroupNotFound
			}

			return fmt.Errorf("store: find group to repair: %w", err)
		}

		wrapped := group.GetString("wrapped_key")
		if wrapped == "" {
			return ErrGroupKeyMissing
		}

		groupKey, err := crypto.UnwrapGroupKey(wrapped, oldMaster)
		if err != nil {
			return fmt.Errorf("store: repair group %q: %w", group.Id, err)
		}

		rewrapped, err := crypto.WrapGroupKey(groupKey, newMaster)
		if err != nil {
			return fmt.Errorf("store: repair group %q: %w", group.Id, err)
		}

		group.Set("wrapped_key", rewrapped)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save repaired group %q: %w", group.Id, err)
		}

		return s.writeAudit(txApp, auditGroupKeyRepaired(actor, group.Id, auditHost()))
	})
}

// auditHost returns the operator host recorded on offline audit events. A
// missing hostname is not a reason to fail the operation.
func auditHost() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}

	return host
}
