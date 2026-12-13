// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/state"
)

const (
	// stateVersionFileName is the stored name of every encrypted envelope.
	// Each version has its own record directory, so the name cannot collide.
	stateVersionFileName = "state.json"
	// auditLogicalStateCreated records the first write to a new lineage.
	auditLogicalStateCreated = "logical_state_created"
	// auditStateVersionPublished records a write that supersedes a version.
	auditStateVersionPublished = "state_version_published"
)

// Publish encrypts and stores body as the named state's new current version. It
// requires the exact lock ID when a lease is live and never writes a version to
// a tombstoned or purged state.
//
// The group status, state status, and lock authority are all rechecked inside
// the transaction so a lifecycle change between authentication and the write is
// observed. Encryption and the PocketBase file write happen inside the
// transaction; a crash between them and commit leaves an unreferenced object
// that the orphan cleanup path removes.
func (s *Store) Publish(
	ctx context.Context,
	groupID, name string,
	body []byte,
	lockID string,
	actor Actor,
) (Version, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return Version{}, fmt.Errorf("store: publish state: %w", err)
	}

	if len(body) == 0 {
		return Version{}, ErrEmptyStateDoc
	}

	if int64(len(body)) > s.cfg.MaxStateSize {
		return Version{}, ErrStateTooLarge
	}

	digest := sha256.Sum256(body)
	digestHex := hex.EncodeToString(digest[:])
	plaintextBytes := int64(len(body))

	var published Version

	err = s.app.RunInTransaction(func(txApp core.App) error {
		version, err := s.publish(txApp, groupID, normalized, body, lockID, actor, digestHex, plaintextBytes)
		published = version

		return err
	})
	if err != nil {
		return Version{}, err
	}

	return published, nil
}

// publish performs the publication steps inside one transaction.
func (s *Store) publish(
	app core.App,
	groupID, name string,
	body []byte,
	lockID string,
	actor Actor,
	digest string,
	plaintextBytes int64,
) (Version, error) {
	now := s.clock.Now()

	groupRecord, stateRecord, created, err := publicationTargets(app, groupID, name, lockID, now)
	if err != nil {
		return Version{}, err
	}

	versionRecord, err := s.encryptAndSaveVersion(
		app,
		groupRecord,
		stateRecord.Id,
		body,
		plaintextBytes,
		digest,
	)
	if err != nil {
		return Version{}, err
	}

	if s.testAfterVersionSave != nil {
		s.testAfterVersionSave()
	}

	if err := activateVersion(app, stateRecord, groupRecord, versionRecord.Id, now, s.cfg.LockLeaseDuration); err != nil {
		return Version{}, err
	}

	eventType := auditStateVersionPublished
	if created {
		eventType = auditLogicalStateCreated
	}

	if err := s.writeAudit(app, auditEvent{
		Type:        eventType,
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateRecord.Id,
		GroupID:     groupID,
		Details: map[string]any{
			"version_id":      versionRecord.Id,
			"plaintext_bytes": plaintextBytes,
		},
	}); err != nil {
		return Version{}, err
	}

	return versionFromRecord(versionRecord), nil
}

// publicationTargets rechecks the group, state, and lock, creating an empty
// logical state when the name is new. The boolean reports whether this call
// created the lineage.
func publicationTargets(
	app core.App,
	groupID, name, lockID string,
	now time.Time,
) (*core.Record, *core.Record, bool, error) {
	groupRecord, err := activeGroupForWrite(app, groupID)
	if err != nil {
		return nil, nil, false, err
	}

	stateRecord, created, err := stateForWrite(app, groupID, name)
	if err != nil {
		return nil, nil, false, err
	}

	if err := checkLockAuthority(stateRecord, lockID, now); err != nil {
		return nil, nil, false, err
	}

	return groupRecord, stateRecord, created, nil
}

// encryptAndSaveVersion unwraps the group key, encrypts the body, and saves the
// version record with its encrypted file.
func (s *Store) encryptAndSaveVersion(
	app core.App,
	groupRecord *core.Record,
	stateID string,
	body []byte,
	plaintextBytes int64,
	digest string,
) (*core.Record, error) {
	groupKey, err := crypto.UnwrapGroupKey(groupRecord.GetString("wrapped_key"), s.cfg.MasterKey)
	if err != nil {
		return nil, fmt.Errorf("%w: group key cannot be unwrapped", ErrStateIntegrity)
	}

	envelope, err := crypto.EncryptState(body, groupKey)
	if err != nil {
		return nil, fmt.Errorf("store: encrypt state: %w", err)
	}

	return createVersionRecord(app, stateID, envelope, plaintextBytes, digest)
}

// activateVersion supersedes the prior version, moves the current pointer,
// marks the state active, and extends a live lease in the same save.
func activateVersion(
	app core.App,
	stateRecord, groupRecord *core.Record,
	versionID string,
	now time.Time,
	fallback time.Duration,
) error {
	if err := supersedeCurrentVersion(app, stateRecord, now); err != nil {
		return err
	}

	stateRecord.Set("current_version", versionID)
	stateRecord.Set("status", string(state.StatusActive))
	extendLiveLease(stateRecord, groupRecord, now, fallback)

	if err := app.Save(stateRecord); err != nil {
		return fmt.Errorf("store: save state: %w", err)
	}

	return nil
}

// activeGroupForWrite rechecks that the group still accepts writes.
func activeGroupForWrite(app core.App, groupID string) (*core.Record, error) {
	record, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGroupUnavailable
		}

		return nil, fmt.Errorf("store: find group: %w", err)
	}

	if record.GetString("status") != groupStatusActive {
		return nil, ErrGroupUnavailable
	}

	return record, nil
}

// stateForWrite loads the logical state, rejecting tombstoned and purged
// lineages, or creates an empty one when the name is new. The boolean reports
// whether this call created the lineage.
func stateForWrite(app core.App, groupID, name string) (*core.Record, bool, error) {
	record, err := findState(app, groupID, name)
	if err == nil {
		switch state.Status(record.GetString("status")) {
		case state.StatusEmpty, state.StatusActive:
			return record, false, nil
		case state.StatusTombstoned:
			return nil, false, ErrStateTombstoned
		case state.StatusPurged:
			return nil, false, ErrStatePurged
		default:
			return nil, false, fmt.Errorf("%w: state has an unknown status", ErrStateIntegrity)
		}
	}

	if !errors.Is(err, ErrStateNotFound) {
		return nil, false, err
	}

	collection, err := app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		return nil, false, fmt.Errorf("store: find logical_states collection: %w", err)
	}

	record = core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("name", name)
	record.Set("status", string(state.StatusEmpty))

	if err := app.Save(record); err != nil {
		return nil, false, fmt.Errorf("store: create state: %w", err)
	}

	return record, true, nil
}

// checkLockAuthority enforces the Terraform lock ID contract. A live lease
// requires its exact ID. An ID presented without a live lease is stale and is
// rejected rather than treated as unlocked.
func checkLockAuthority(stateRecord *core.Record, lockID string, now time.Time) error {
	expires := stateRecord.GetDateTime("lock_expires_at")

	if !expires.IsZero() && now.Before(expires.Time()) {
		if lockID == "" || lockID != stateRecord.GetString("lock_id") {
			return ErrLockMismatch
		}

		return nil
	}

	if lockID != "" {
		return ErrLockMismatch
	}

	return nil
}

// createVersionRecord writes the encrypted file during Save. The record save is
// inside the caller's transaction, so the row is atomic with the pointer update
// while the file itself is not.
func createVersionRecord(
	app core.App,
	stateID, envelope string,
	plaintextBytes int64,
	digest string,
) (*core.Record, error) {
	collection, err := app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		return nil, fmt.Errorf("store: find state_versions collection: %w", err)
	}

	file, err := filesystem.NewFileFromBytes([]byte(envelope), stateVersionFileName)
	if err != nil {
		return nil, fmt.Errorf("store: build state file: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("logical_state", stateID)
	record.Set("file", file)
	record.Set("plaintext_bytes", plaintextBytes)
	record.Set("sha256", digest)

	if err := app.Save(record); err != nil {
		return nil, fmt.Errorf("store: save state version: %w", err)
	}

	return record, nil
}

// supersedeCurrentVersion marks the state's prior current version non-current.
// It keeps an existing non_current_at so retention is measured from the first
// time the version stopped being current.
func supersedeCurrentVersion(app core.App, stateRecord *core.Record, now time.Time) error {
	priorID := stateRecord.GetString("current_version")
	if priorID == "" {
		return nil
	}

	prior, err := app.FindRecordById("state_versions", priorID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: current version record is missing", ErrStateIntegrity)
		}

		return fmt.Errorf("store: find current version: %w", err)
	}

	if !prior.GetDateTime("non_current_at").IsZero() {
		return nil
	}

	prior.Set("non_current_at", now)

	if err := app.Save(prior); err != nil {
		return fmt.Errorf("store: supersede current version: %w", err)
	}

	return nil
}

// extendLiveLease sets the lease expiry to the later of its current value and
// now plus the effective duration. It never creates, revives, shortens, or
// clears a lease.
func extendLiveLease(
	stateRecord, groupRecord *core.Record,
	now time.Time,
	fallback time.Duration,
) {
	expires := stateRecord.GetDateTime("lock_expires_at")
	if expires.IsZero() || !now.Before(expires.Time()) {
		return
	}

	effective := fallback

	if raw := groupRecord.GetString("lock_lease_duration"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			effective = parsed
		}
	}

	extended := now.Add(effective)
	if extended.After(expires.Time()) {
		stateRecord.Set("lock_expires_at", extended)
	}
}
