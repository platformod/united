// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/state"
)

const (
	// groupStatusActive is the status of a newly created group.
	groupStatusActive = "active"
	// defaultRetentionDays matches the plan's default state retention.
	defaultRetentionDays = 30
	// credentialSecretBytes is the size of the one-time Terraform password.
	credentialSecretBytes = 32
	// credentialUsernameBytes is the random suffix length of a username.
	credentialUsernameBytes = 16
	// credentialUsernamePrefix marks a generated Terraform username.
	credentialUsernamePrefix = "tf-"
	// groupNameMax matches the groups.name schema maximum in characters.
	groupNameMax = 100
)

// ErrGroupNameTaken means a group already uses the normalized name.
var ErrGroupNameTaken = errors.New("group name already taken")

// ErrInvalidGroupName means a group name is empty, malformed, or longer than
// the schema allows. The API hook maps it to 400.
var ErrInvalidGroupName = errors.New("invalid group name")

// Group is a United group as returned by CreateGroup.
type Group struct {
	ID                    string
	Name                  string
	Status                string
	RetentionDays         int
	LockLeaseDuration     string
	RetirementRequestedAt *time.Time
}

// CreateGroup creates a group, its wrapped data key, the actor's owner
// membership, its first Terraform credential, and the group_created audit
// event in one transaction. It returns the credential's one-time plaintext
// password; the password is never stored or logged in clear.
func (s *Store) CreateGroup(ctx context.Context, actor Actor, name string) (Group, string, error) {
	normalized, err := normalizeGroupName(name)
	if err != nil {
		return Group{}, "", err
	}

	var (
		group    Group
		username string
		secret   string
	)

	err = s.app.RunInTransaction(func(txApp core.App) error {
		if err := ensureGroupNameFree(txApp, normalized); err != nil {
			return err
		}

		wrappedKey, err := newWrappedGroupKey(s.cfg.MasterKey)
		if err != nil {
			return err
		}

		group, err = createGroupRecord(txApp, normalized, wrappedKey)
		if err != nil {
			return err
		}

		// A superuser is not a users record, so it cannot hold an owner
		// membership. Superusers already bypass group rules and manage the
		// group directly.
		if actor.Type == "user" {
			if err := createOwnerMembership(txApp, group.ID, actor.ID); err != nil {
				return err
			}
		}

		username, secret, err = createGroupCredential(txApp, group.ID, s.clock.Now())
		if err != nil {
			return err
		}

		return s.writeAudit(txApp, auditEvent{
			Type:        "group_created",
			Actor:       actor,
			SubjectType: "group",
			SubjectID:   group.ID,
			GroupID:     group.ID,
			Details: map[string]any{
				"group_name":          normalized,
				"credential_username": username,
			},
		})
	})
	if err != nil {
		return Group{}, "", err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group created", "group_id", group.ID, "actor_id", actor.ID)
	}

	return group, secret, nil
}

// normalizeGroupName validates and normalizes a group name. It rejects a
// malformed name with state.ErrInvalidName and an overlong name with
// ErrInvalidGroupName; both wrap ErrInvalidGroupName so the API can map a
// single sentinel to 400.
func normalizeGroupName(name string) (string, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return "", fmt.Errorf("store: create group: %w", errors.Join(ErrInvalidGroupName, err))
	}

	// The groups.name field caps names at groupNameMax characters. Reject an
	// overlong name before opening the transaction so the API returns 400
	// instead of a schema failure.
	if len(normalized) > groupNameMax {
		return "", fmt.Errorf("store: create group: %w", ErrInvalidGroupName)
	}

	return normalized, nil
}

// newWrappedGroupKey generates a group data key and wraps it with the master
// key. The plaintext key never leaves the transaction.
func newWrappedGroupKey(master []byte) (string, error) {
	groupKey, err := crypto.NewGroupKey()
	if err != nil {
		return "", fmt.Errorf("store: create group key: %w", err)
	}

	wrapped, err := crypto.WrapGroupKey(groupKey, master)
	if err != nil {
		return "", fmt.Errorf("store: wrap group key: %w", err)
	}

	return wrapped, nil
}

// ensureGroupNameFree rejects a normalized name that already exists. The
// groups table has no unique index on name, so this query is the guard.
func ensureGroupNameFree(app core.App, name string) error {
	_, err := app.FindFirstRecordByFilter("groups", "name = {:name}", dbx.Params{"name": name})
	if err == nil {
		return fmt.Errorf("store: create group: %w", ErrGroupNameTaken)
	}

	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	return fmt.Errorf("store: check group name: %w", err)
}

// createGroupRecord inserts an active group with default retention and an
// empty lease override.
func createGroupRecord(app core.App, name, wrappedKey string) (Group, error) {
	collection, err := app.FindCollectionByNameOrId("groups")
	if err != nil {
		return Group{}, fmt.Errorf("store: find groups collection: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("name", name)
	record.Set("status", groupStatusActive)
	record.Set("retention_days", defaultRetentionDays)
	record.Set("lock_lease_duration", "")
	record.Set("wrapped_key", wrappedKey)

	if err := app.Save(record); err != nil {
		return Group{}, fmt.Errorf("store: save group: %w", err)
	}

	return Group{
		ID:                record.Id,
		Name:              record.GetString("name"),
		Status:            record.GetString("status"),
		RetentionDays:     record.GetInt("retention_days"),
		LockLeaseDuration: record.GetString("lock_lease_duration"),
	}, nil
}

// createOwnerMembership adds the creator as the group's first owner.
func createOwnerMembership(app core.App, groupID, userID string) error {
	collection, err := app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		return fmt.Errorf("store: find group_memberships collection: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("user", userID)
	record.Set("group", groupID)
	record.Set("role", "owner")

	if err := app.Save(record); err != nil {
		return fmt.Errorf("store: save group membership: %w", err)
	}

	return nil
}

// createGroupCredential adds an enabled credential with a random username and
// a random 32-byte secret. It returns the username and the one-time plaintext
// secret.
func createGroupCredential(app core.App, groupID string, now time.Time) (string, string, error) {
	suffix, err := randomToken(credentialUsernameBytes)
	if err != nil {
		return "", "", err
	}

	secret, err := randomToken(credentialSecretBytes)
	if err != nil {
		return "", "", err
	}

	collection, err := app.FindCollectionByNameOrId("terraform_credentials")
	if err != nil {
		return "", "", fmt.Errorf("store: find terraform_credentials collection: %w", err)
	}

	username := credentialUsernamePrefix + suffix

	record := core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("username", username)
	record.SetPassword(secret)
	record.Set("enabled", true)
	record.Set("issued_at", now)

	if err := app.Save(record); err != nil {
		return "", "", fmt.Errorf("store: save credential: %w", err)
	}

	return username, secret, nil
}
