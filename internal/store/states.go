// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/state"
)

// ErrStateNotFound means the named logical state does not exist or is not
// active. Callers must not distinguish the two cases.
var ErrStateNotFound = errors.New("state not found")

// ErrStateIntegrity means a committed version cannot be trusted: its record,
// file, ciphertext, length, or digest is missing or wrong. Callers must return
// no bytes and must not fall back to older history.
var ErrStateIntegrity = errors.New("state integrity check failed")

// Integrity failure classes. Each wraps ErrStateIntegrity so a caller can
// classify a failure without changing errors.Is(err, ErrStateIntegrity). The
// class message is the exact failure text, so wrapping the class and the
// sentinel keeps the historical error message unchanged.
var (
	ErrStateIntegrityFileMissing    = errors.New("state file is missing")
	ErrStateIntegrityFileUnreadable = errors.New("state file cannot be read")
	ErrStateIntegrityGroupKey       = errors.New("group key cannot be unwrapped")
	ErrStateIntegrityDecrypt        = errors.New("state file cannot be decrypted")
	ErrStateIntegrityLength         = errors.New("state length does not match metadata")
	ErrStateIntegrityDigest         = errors.New("state digest does not match metadata")
)

// IntegrityCandidate identifies one active logical state with a current
// version. The scan verifies exactly these versions.
type IntegrityCandidate struct {
	StateID   string
	GroupID   string
	Name      string
	VersionID string
}

// Integrity failure classes reported by VerifyAllVersions. A check that
// succeeds has an empty class.
const (
	IntegrityClassMissing    = "missing"
	IntegrityClassUnreadable = "unreadable"
	IntegrityClassDecrypt    = "decrypt"
	IntegrityClassLength     = "length"
	IntegrityClassDigest     = "digest"
)

// VersionCheck is one version's full-history verification result. Class is
// empty when the version decrypted and matched its recorded length and digest;
// otherwise it names the failure without exposing bytes, ciphertext, keys, or
// digests.
type VersionCheck struct {
	VersionID string
	StateID   string
	GroupID   string
	Class     string
}

// verifyPageSize bounds how many state_versions rows VerifyAllVersions holds at
// once. The check never mutates a row or file.
const verifyPageSize = 500

// VerifyAllVersions reads, decrypts, and verifies every stored state version:
// current, non-current, tombstoned, and retained history. A version whose
// logical state or group is missing is itself a failure. It changes no metadata
// and no file.
func (s *Store) VerifyAllVersions(ctx context.Context) ([]VersionCheck, error) {
	checks := []VersionCheck{}

	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return checks, err
		}

		records, err := s.app.FindRecordsByFilter("state_versions", "", "id", verifyPageSize, offset)
		if err != nil {
			return nil, fmt.Errorf("store: list state versions: %w", err)
		}

		for _, record := range records {
			checks = append(checks, s.verifyVersion(record))
		}

		if len(records) < verifyPageSize {
			return checks, nil
		}

		offset += len(records)
	}
}

// verifyVersion loads one version's logical state and group, then decrypts and
// checks the stored file. A missing state or group is a missing-class failure,
// not a skipped row.
func (s *Store) verifyVersion(versionRecord *core.Record) VersionCheck {
	check := VersionCheck{
		VersionID: versionRecord.Id,
		StateID:   versionRecord.GetString("logical_state"),
	}

	stateRecord, err := s.app.FindRecordById("logical_states", check.StateID)
	if err != nil {
		check.Class = IntegrityClassMissing

		return check
	}

	check.GroupID = stateRecord.GetString("group")

	groupRecord, err := s.app.FindRecordById("groups", check.GroupID)
	if err != nil {
		check.Class = IntegrityClassMissing

		return check
	}

	if _, err := s.decryptVersion(s.app, groupRecord, versionRecord); err != nil {
		check.Class = IntegrityClass(err)
	}

	return check
}

// IntegrityClass maps an integrity error to its public failure class. Anything
// unrecognized means a missing record, group, or file.
func IntegrityClass(err error) string {
	switch {
	case errors.Is(err, ErrStateIntegrityFileMissing):
		return IntegrityClassMissing
	case errors.Is(err, ErrStateIntegrityFileUnreadable):
		return IntegrityClassUnreadable
	case errors.Is(err, ErrStateIntegrityDecrypt),
		errors.Is(err, ErrStateIntegrityGroupKey):
		return IntegrityClassDecrypt
	case errors.Is(err, ErrStateIntegrityLength):
		return IntegrityClassLength
	case errors.Is(err, ErrStateIntegrityDigest):
		return IntegrityClassDigest
	default:
		return IntegrityClassMissing
	}
}

// IntegrityCandidates returns one page of active logical states that have a
// current version, oldest first. A state without a current version, a
// tombstoned state, and a purged state are never candidates.
func (s *Store) IntegrityCandidates(ctx context.Context, offset, limit int) ([]IntegrityCandidate, error) {
	records, err := s.app.FindRecordsByFilter(
		"logical_states",
		`status = {:status} && current_version != ""`,
		"created,id",
		limit,
		offset,
		dbx.Params{"status": string(state.StatusActive)},
	)
	if err != nil {
		return nil, fmt.Errorf("store: list integrity candidates: %w", err)
	}

	candidates := make([]IntegrityCandidate, 0, len(records))

	for _, record := range records {
		candidates = append(candidates, IntegrityCandidate{
			StateID:   record.Id,
			GroupID:   record.GetString("group"),
			Name:      record.GetString("name"),
			VersionID: record.GetString("current_version"),
		})
	}

	return candidates, nil
}

// CountIntegrityCandidates returns how many active logical states have a
// current version. It mirrors IntegrityCandidates' filter.
func (s *Store) CountIntegrityCandidates(ctx context.Context) (int, error) {
	total, err := s.app.CountRecords("logical_states", dbx.NewExp(
		"status = {:status} AND current_version != ''",
		dbx.Params{"status": string(state.StatusActive)},
	))
	if err != nil {
		return 0, fmt.Errorf("store: count integrity candidates: %w", err)
	}

	return int(total), nil
}

// ErrLockMismatch means the request did not present the lock ID that owns a
// live lease, or it presented an ID when no live lease exists.
var ErrLockMismatch = errors.New("lock id does not authorize this write")

// ErrStateTombstoned means the logical state has been deleted and retains its
// versions only for retention.
var ErrStateTombstoned = errors.New("state is tombstoned")

// ErrStatePurged means the logical state has been permanently removed.
var ErrStatePurged = errors.New("state is purged")

// ErrStateNotTombstoned means a restore targeted a state that is still empty or
// active. Only a tombstoned state can be restored.
var ErrStateNotTombstoned = errors.New("state is not tombstoned")

// ErrStateTooLarge means the plaintext body exceeds the configured state size.
var ErrStateTooLarge = errors.New("state exceeds the maximum size")

// ErrEmptyStateDoc means the publication body is empty. R24 makes a zero-byte
// state document unsupported, so the writer rejects it instead of storing it.
var ErrEmptyStateDoc = errors.New("state document is empty")

// ErrGroupUnavailable means the group is no longer active and cannot accept
// writes even if the request authenticated before the change.
var ErrGroupUnavailable = errors.New("group is unavailable")

// Version is the metadata of one stored state version.
type Version struct {
	ID             string
	StateID        string
	FileName       string
	PlaintextBytes int64
	SHA256         string
	NonCurrentAt   *time.Time
}

// ReadState returns the exact plaintext of the named state's current version.
// It requires an active state and fails closed when the committed version is
// missing, undecryptable, the wrong length, or the wrong digest.
//
// The group and name come from the route and are untrusted, so both are bound
// through dbx.Params and never interpolated into the filter.
func (s *Store) ReadState(ctx context.Context, groupID, name string) ([]byte, Version, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return nil, Version{}, fmt.Errorf("store: read state: %w", err)
	}

	stateRecord, err := findState(s.app, groupID, normalized)
	if err != nil {
		return nil, Version{}, err
	}

	if stateRecord.GetString("status") != string(state.StatusActive) {
		return nil, Version{}, ErrStateNotFound
	}

	versionID := stateRecord.GetString("current_version")
	if versionID == "" {
		return nil, Version{}, fmt.Errorf("%w: active state has no current version", ErrStateIntegrity)
	}

	body, version, err := s.readVersion(stateRecord, versionID)
	if errors.Is(err, ErrStateNotFound) {
		// An active state's committed pointer must resolve. A dangling pointer is
		// corruption, not a missing state.
		return nil, Version{}, fmt.Errorf("%w: current version record is missing", ErrStateIntegrity)
	}

	return body, version, err
}

// ReadVersion returns the exact plaintext of one version that belongs to the
// named state. It does not require the state to be active, so owners can still
// download tombstoned history.
func (s *Store) ReadVersion(ctx context.Context, groupID, name, versionID string) ([]byte, Version, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return nil, Version{}, fmt.Errorf("store: read version: %w", err)
	}

	stateRecord, err := findState(s.app, groupID, normalized)
	if err != nil {
		return nil, Version{}, err
	}

	return s.readVersion(stateRecord, versionID)
}

// Tombstone marks the named logical state deleted while keeping its versions for
// retention. Deleting an absent, already tombstoned, or purged state is a
// successful no-op that writes nothing.
//
// A live lease requires its exact ID. A stale ID is accepted when no lease is
// live, because there is nothing left to authorize. The group status, state
// status, and lock authority are rechecked inside one transaction, and the
// audit event is part of it, so a failed audit write rolls the whole transition
// back.
func (s *Store) Tombstone(ctx context.Context, groupID, name, lockID string, actor Actor) error {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return fmt.Errorf("store: tombstone state: %w", err)
	}

	err = s.app.RunInTransaction(func(txApp core.App) error {
		return s.tombstone(txApp, groupID, normalized, lockID, actor)
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "state tombstoned", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// tombstone performs the delete decision inside one transaction.
func (s *Store) tombstone(app core.App, groupID, name, lockID string, actor Actor) error {
	if _, err := activeGroupForWrite(app, groupID); err != nil {
		return err
	}

	stateRecord, err := findState(app, groupID, name)
	if err != nil {
		if errors.Is(err, ErrStateNotFound) {
			return nil
		}

		return err
	}

	switch state.Status(stateRecord.GetString("status")) {
	case state.StatusTombstoned, state.StatusPurged:
		// A repeat delete must not move tombstoned_at or write another event.
		return nil
	case state.StatusEmpty, state.StatusActive:
	default:
		return fmt.Errorf("%w: state has an unknown status", ErrStateIntegrity)
	}

	now := s.clock.Now()

	if err := checkTombstoneLock(stateRecord, lockID, now); err != nil {
		return err
	}

	return s.applyTombstone(app, groupID, stateRecord, name, now, actor)
}

// applyTombstone supersedes the current version, marks the state tombstoned,
// clears the lease, saves, and audits. Both the Terraform delete path and the
// owner control plane share it, so their stored result is identical.
func (s *Store) applyTombstone(
	app core.App,
	groupID string,
	stateRecord *core.Record,
	name string,
	now time.Time,
	actor Actor,
) error {
	if err := supersedeCurrentVersion(app, stateRecord, now); err != nil {
		return err
	}

	stateRecord.Set("status", string(state.StatusTombstoned))
	stateRecord.Set("tombstoned_at", now)
	stateRecord.Set("lock_id", "")
	stateRecord.Set("lock_payload", "")
	stateRecord.Set("lock_acquired_at", "")
	stateRecord.Set("lock_expires_at", "")

	if err := app.Save(stateRecord); err != nil {
		return fmt.Errorf("store: save tombstoned state: %w", err)
	}

	return s.writeAudit(app, auditStateTombstoned(actor, groupID, stateRecord.Id, name))
}

// checkTombstoneLock enforces the delete lock contract. A live lease requires
// its exact ID; without a live lease any ID, including a stale one, succeeds.
func checkTombstoneLock(stateRecord *core.Record, lockID string, now time.Time) error {
	expires := stateRecord.GetDateTime("lock_expires_at")
	if expires.IsZero() || !now.Before(expires.Time()) {
		return nil
	}

	if lockID == "" || lockID != stateRecord.GetString("lock_id") {
		return ErrLockMismatch
	}

	return nil
}

// findState loads the logical state that matches the group and name. app may be
// a transaction app; callers must pass the scope they are allowed to read.
func findState(app core.App, groupID, name string) (*core.Record, error) {
	record, err := app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": groupID, "name": name},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrStateNotFound
		}

		return nil, fmt.Errorf("store: find state: %w", err)
	}

	return record, nil
}

// readVersion loads, decrypts, and verifies one version that must belong to
// stateRecord.
func (s *Store) readVersion(stateRecord *core.Record, versionID string) ([]byte, Version, error) {
	versionRecord, err := s.app.FindRecordById("state_versions", versionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, Version{}, ErrStateNotFound
		}

		return nil, Version{}, fmt.Errorf("store: find state version: %w", err)
	}

	// The version ID comes from a route or a pointer, so confirm ownership before
	// decrypting. A version from another state is indistinguishable from a
	// missing one.
	if versionRecord.GetString("logical_state") != stateRecord.Id {
		return nil, Version{}, ErrStateNotFound
	}

	groupRecord, err := s.app.FindRecordById("groups", stateRecord.GetString("group"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, Version{}, fmt.Errorf("%w: state group is missing", ErrStateIntegrity)
		}

		return nil, Version{}, fmt.Errorf("store: find state group: %w", err)
	}

	body, err := s.decryptVersion(s.app, groupRecord, versionRecord)
	if err != nil {
		return nil, Version{}, err
	}

	return body, versionFromRecord(versionRecord), nil
}

// decryptVersion reads the encrypted file, decrypts it with the group data key,
// and verifies the recorded length and SHA-256. Every failure is a fail-closed
// integrity error that carries no bytes. app must be the caller's transaction
// app when decryptVersion runs inside one.
func (s *Store) decryptVersion(
	app core.App,
	groupRecord, versionRecord *core.Record,
) ([]byte, error) {
	groupKey, err := crypto.UnwrapGroupKey(groupRecord.GetString("wrapped_key"), s.cfg.MasterKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityGroupKey)
	}

	fsys, err := app.NewFilesystem()
	if err != nil {
		return nil, fmt.Errorf("store: open filesystem: %w", err)
	}
	defer func() {
		_ = fsys.Close()
	}()

	fileKey := versionRecord.BaseFilesPath() + "/" + versionRecord.GetString("file")

	reader, err := fsys.GetReader(fileKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityFileMissing)
	}
	defer func() {
		_ = reader.Close()
	}()

	envelope, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityFileUnreadable)
	}

	plaintext, err := crypto.DecryptState(string(envelope), groupKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityDecrypt)
	}

	if int64(len(plaintext)) != versionRecord.GetInt64("plaintext_bytes") {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityLength)
	}

	digest := sha256.Sum256(plaintext)
	if hex.EncodeToString(digest[:]) != versionRecord.GetString("sha256") {
		return nil, fmt.Errorf("%w: %w", ErrStateIntegrity, ErrStateIntegrityDigest)
	}

	return plaintext, nil
}

// versionFromRecord converts a state_versions record into its public metadata.
func versionFromRecord(record *core.Record) Version {
	version := Version{
		ID:             record.Id,
		StateID:        record.GetString("logical_state"),
		FileName:       record.GetString("file"),
		PlaintextBytes: record.GetInt64("plaintext_bytes"),
		SHA256:         record.GetString("sha256"),
	}

	if nonCurrent := record.GetDateTime("non_current_at"); !nonCurrent.IsZero() {
		instant := nonCurrent.Time()
		version.NonCurrentAt = &instant
	}

	return version
}
