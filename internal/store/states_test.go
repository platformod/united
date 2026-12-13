// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

const fixtureStateName = "prod"

// TestReadStateReturnsCurrent proves the read path returns the current version's
// exact plaintext and its metadata.
func TestReadStateReturnsCurrent(t *testing.T) {
	f := newFixture(t)

	plaintext := []byte(`{"serial":7,"terraform_version":"1.9.0"}`)
	stateID, versionID := seedState(t, f, fixtureStateName, plaintext, "active")

	body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
	if err != nil {
		t.Fatalf("ReadState() error = %v", err)
	}

	if !bytes.Equal(body, plaintext) {
		t.Errorf("ReadState() body = %q, want %q", body, plaintext)
	}

	if version.ID != versionID {
		t.Errorf("version ID = %q, want %q", version.ID, versionID)
	}

	if version.StateID != stateID {
		t.Errorf("version state ID = %q, want %q", version.StateID, stateID)
	}

	if version.PlaintextBytes != int64(len(plaintext)) {
		t.Errorf("version plaintext bytes = %d, want %d", version.PlaintextBytes, len(plaintext))
	}

	if version.SHA256 != sha256Hex(plaintext) {
		t.Error("version SHA-256 does not match the stored plaintext digest")
	}

	if version.FileName == "" {
		t.Error("version file name is empty")
	}

	if version.NonCurrentAt != nil {
		t.Errorf("version non-current at = %v, want nil for the current version", version.NonCurrentAt)
	}
}

// TestReadStateRejectsTombstoned proves every non-active lifecycle status is
// indistinguishable from a missing state.
func TestReadStateRejectsTombstoned(t *testing.T) {
	for _, status := range []string{"empty", "tombstoned", "purged"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)

			plaintext := []byte(`{"serial":1}`)
			stateID, _ := seedState(t, f, fixtureStateName, plaintext, "active")
			setStateStatus(t, f, stateID, status)

			body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
			if !errors.Is(err, store.ErrStateNotFound) {
				t.Fatalf("ReadState() error = %v, want %v", err, store.ErrStateNotFound)
			}

			if body != nil {
				t.Error("ReadState() returned bytes for a non-active state")
			}

			if version != (store.Version{}) {
				t.Error("ReadState() returned version metadata for a non-active state")
			}
		})
	}
}

// TestReadStateRejectsMissingState proves an absent logical state is not found.
func TestReadStateRejectsMissingState(t *testing.T) {
	f := newFixture(t)

	body, _, err := f.store.ReadState(context.Background(), f.group.ID, "absent")
	if !errors.Is(err, store.ErrStateNotFound) {
		t.Fatalf("ReadState() error = %v, want %v", err, store.ErrStateNotFound)
	}

	if body != nil {
		t.Error("ReadState() returned bytes for a missing state")
	}
}

// tamperFunc damages one committed version in place.
type tamperFunc func(t *testing.T, f *fixture, versionID string)

// stateTamperCases returns each way a committed version can be untrustworthy.
func stateTamperCases() []struct {
	name   string
	tamper tamperFunc
} {
	return []struct {
		name   string
		tamper tamperFunc
	}{
		{
			name: "missing file",
			tamper: func(t *testing.T, f *fixture, versionID string) {
				t.Helper()
				deleteStateFile(t, f, versionID)
			},
		},
		{
			name: "corrupt ciphertext",
			tamper: func(t *testing.T, f *fixture, versionID string) {
				t.Helper()
				writeStateFile(t, f, versionID, []byte("not-a-valid-envelope"))
			},
		},
		{
			name: "digest mismatch",
			tamper: func(t *testing.T, f *fixture, versionID string) {
				t.Helper()
				record := mustRecord(t, f, "state_versions", versionID)
				record.Set("sha256", strings.Repeat("0", 64))
				saveRecord(t, f, record)
			},
		},
		{
			name: "length mismatch",
			tamper: func(t *testing.T, f *fixture, versionID string) {
				t.Helper()
				record := mustRecord(t, f, "state_versions", versionID)
				record.Set("plaintext_bytes", record.GetInt64("plaintext_bytes")+1)
				saveRecord(t, f, record)
			},
		},
	}
}

// TestReadStateFailsClosedOnTamper proves a damaged committed version returns no
// bytes and never falls back to older history.
func TestReadStateFailsClosedOnTamper(t *testing.T) {
	for _, test := range stateTamperCases() {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			plaintext := []byte(`{"serial":2,"marker":"current"}`)
			stateID, versionID := seedState(t, f, fixtureStateName, plaintext, "active")

			// A healthy older version must not be used as a fallback.
			seedHistoryVersion(t, f, stateID, []byte(`{"serial":1,"marker":"older"}`))

			test.tamper(t, f, versionID)

			body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
			if !errors.Is(err, store.ErrStateIntegrity) {
				t.Fatalf("ReadState() error = %v, want %v", err, store.ErrStateIntegrity)
			}

			if body != nil {
				t.Error("ReadState() returned bytes after an integrity failure")
			}

			if version != (store.Version{}) {
				t.Error("ReadState() returned version metadata after an integrity failure")
			}
		})
	}
}

// TestReadStateRejectsFilterInjection proves a crafted state name cannot change
// the query predicate. The name validator rejects every crafted value before a
// filter is built, so injection is impossible rather than merely ineffective.
func TestReadStateRejectsFilterInjection(t *testing.T) {
	f := newFixture(t)

	plaintext := []byte(`{"serial":3,"marker":"prod"}`)
	seedState(t, f, fixtureStateName, plaintext, "active")

	for _, crafted := range []string{
		`prod" || 1=1`,
		`prod" || id != ""`,
		`prod" || name != ""`,
	} {
		body, version, err := f.store.ReadState(context.Background(), f.group.ID, crafted)
		if !errors.Is(err, state.ErrInvalidName) {
			t.Errorf("ReadState(%q) error = %v, want %v", crafted, err, state.ErrInvalidName)
		}

		if body != nil {
			t.Errorf("ReadState(%q) matched a record through filter injection", crafted)
		}

		if version != (store.Version{}) {
			t.Errorf("ReadState(%q) returned metadata through filter injection", crafted)
		}
	}

	// The real name still resolves, proving the injected values did not corrupt
	// the stored state.
	body, _, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
	if err != nil {
		t.Fatalf("ReadState() with the real name error = %v", err)
	}

	if !bytes.Equal(body, plaintext) {
		t.Error("ReadState() with the real name returned different bytes")
	}
}

// TestReadVersionReturnsTombstonedHistory proves owners can still read a
// version after its state is tombstoned.
func TestReadVersionReturnsTombstonedHistory(t *testing.T) {
	f := newFixture(t)

	plaintext := []byte(`{"serial":4,"marker":"history"}`)
	stateID, versionID := seedState(t, f, fixtureStateName, plaintext, "active")
	setStateStatus(t, f, stateID, "tombstoned")

	body, version, err := f.store.ReadVersion(context.Background(), f.group.ID, fixtureStateName, versionID)
	if err != nil {
		t.Fatalf("ReadVersion() error = %v", err)
	}

	if !bytes.Equal(body, plaintext) {
		t.Errorf("ReadVersion() body = %q, want %q", body, plaintext)
	}

	if version.ID != versionID {
		t.Errorf("ReadVersion() version ID = %q, want %q", version.ID, versionID)
	}
}

// TestReadVersionRejectsForeignState proves a version ID cannot be read through
// a different state name.
func TestReadVersionRejectsForeignState(t *testing.T) {
	f := newFixture(t)

	seedState(t, f, fixtureStateName, []byte(`{"serial":5}`), "active")
	_, foreignVersionID := seedState(t, f, "other", []byte(`{"serial":6}`), "active")

	body, version, err := f.store.ReadVersion(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		foreignVersionID,
	)
	if !errors.Is(err, store.ErrStateNotFound) {
		t.Fatalf("ReadVersion() error = %v, want %v", err, store.ErrStateNotFound)
	}

	if body != nil {
		t.Error("ReadVersion() returned bytes for a version owned by another state")
	}

	if version != (store.Version{}) {
		t.Error("ReadVersion() returned metadata for a version owned by another state")
	}
}

// seedState creates one logical state and its current encrypted version. It
// returns both record IDs.
func seedState(t *testing.T, f *fixture, name string, plaintext []byte, status string) (stateID, versionID string) {
	t.Helper()

	groupKey := fixtureGroupKey(t, f)
	envelope := encryptState(t, plaintext, groupKey)

	states, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(states)
	record.Set("group", f.group.ID)
	record.Set("name", name)
	record.Set("status", status)

	saveRecord(t, f, record)

	versionID = seedVersion(t, f, record.Id, envelope, int64(len(plaintext)), sha256Hex(plaintext))

	record.Set("current_version", versionID)
	saveRecord(t, f, record)

	return record.Id, versionID
}

// seedHistoryVersion appends an older, valid version without making it current.
func seedHistoryVersion(t *testing.T, f *fixture, stateID string, plaintext []byte) string {
	t.Helper()

	envelope := encryptState(t, plaintext, fixtureGroupKey(t, f))

	return seedVersion(t, f, stateID, envelope, int64(len(plaintext)), sha256Hex(plaintext))
}

// seedVersion stores one version record with its encrypted file.
func seedVersion(t *testing.T, f *fixture, stateID, envelope string, plaintextBytes int64, digest string) string {
	t.Helper()

	versions, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	file, err := filesystem.NewFileFromBytes([]byte(envelope), "state.json")
	if err != nil {
		t.Fatalf("build state version file: %v", err)
	}

	record := core.NewRecord(versions)
	record.Set("logical_state", stateID)
	record.Set("file", file)
	record.Set("plaintext_bytes", plaintextBytes)
	record.Set("sha256", digest)

	saveRecord(t, f, record)

	return record.Id
}

// fixtureGroupKey unwraps the fixture group's data key with the master key.
func fixtureGroupKey(t *testing.T, f *fixture) string {
	t.Helper()

	group := mustRecord(t, f, "groups", f.group.ID)

	groupKey, err := crypto.UnwrapGroupKey(group.GetString("wrapped_key"), f.deps.Config.MasterKey)
	if err != nil {
		t.Fatalf("unwrap fixture group key: %v", err)
	}

	return groupKey
}

// encryptState returns the base64 envelope for plaintext.
func encryptState(t *testing.T, plaintext []byte, groupKey string) string {
	t.Helper()

	envelope, err := crypto.EncryptState(plaintext, groupKey)
	if err != nil {
		t.Fatalf("encrypt fixture state: %v", err)
	}

	return envelope
}

// sha256Hex returns the lowercase hex SHA-256 of plaintext.
func sha256Hex(plaintext []byte) string {
	digest := sha256.Sum256(plaintext)

	return hex.EncodeToString(digest[:])
}

// mustRecord loads a record or fails the test.
func mustRecord(t *testing.T, f *fixture, collection, id string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById(collection, id)
	if err != nil {
		t.Fatalf("find %s record %q: %v", collection, id, err)
	}

	return record
}

// saveRecord saves a record or fails the test.
func saveRecord(t *testing.T, f *fixture, record *core.Record) {
	t.Helper()

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save %s record: %v", record.Collection().Name, err)
	}
}

// setStateStatus updates one logical state's lifecycle status.
func setStateStatus(t *testing.T, f *fixture, stateID, status string) {
	t.Helper()

	record := mustRecord(t, f, "logical_states", stateID)
	record.Set("status", status)
	saveRecord(t, f, record)
}

// stateFileKey returns the filesystem key of a version's encrypted file.
func stateFileKey(t *testing.T, f *fixture, versionID string) string {
	t.Helper()

	record := mustRecord(t, f, "state_versions", versionID)

	return record.BaseFilesPath() + "/" + record.GetString("file")
}

// deleteStateFile removes the encrypted file from the filesystem.
func deleteStateFile(t *testing.T, f *fixture, versionID string) {
	t.Helper()

	fsys := openFilesystem(t, f)
	defer fsys.Close()

	if err := fsys.Delete(stateFileKey(t, f, versionID)); err != nil {
		t.Fatalf("delete state file: %v", err)
	}
}

// writeStateFile replaces the encrypted file with arbitrary bytes.
func writeStateFile(t *testing.T, f *fixture, versionID string, data []byte) {
	t.Helper()

	fsys := openFilesystem(t, f)
	defer fsys.Close()

	if err := fsys.Upload(data, stateFileKey(t, f, versionID)); err != nil {
		t.Fatalf("replace state file: %v", err)
	}
}

// openFilesystem opens the app filesystem and fails the test on error.
func openFilesystem(t *testing.T, f *fixture) *filesystem.System {
	t.Helper()

	fsys, err := f.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}

	return fsys
}

// tombstoneFixtureState deletes the fixture state with one lock ID.
func tombstoneFixtureState(t *testing.T, f *fixture, lockID string) error {
	t.Helper()

	return f.store.Tombstone(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		lockID,
		publishActor(f),
	)
}

// seedLeasePayload stores a lock payload on a state that already holds a lease.
func seedLeasePayload(t *testing.T, f *fixture, stateID, payload string) {
	t.Helper()

	record := mustRecord(t, f, "logical_states", stateID)
	record.Set("lock_payload", payload)
	saveRecord(t, f, record)
}

// auditEventCount returns the number of audit events of any type.
func auditEventCount(t *testing.T, f *fixture) int {
	t.Helper()

	records, err := f.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	return len(records)
}

// assertLockFieldsEmpty proves a delete cleared every lease field.
func assertLockFieldsEmpty(t *testing.T, record *core.Record) {
	t.Helper()

	if got := record.GetString("lock_id"); got != "" {
		t.Errorf("lock_id = %q, want empty", got)
	}

	if got := record.GetString("lock_payload"); got != "" {
		t.Errorf("lock_payload = %q, want empty", got)
	}

	if got := record.GetDateTime("lock_acquired_at"); !got.IsZero() {
		t.Errorf("lock_acquired_at = %v, want empty", got.Time())
	}

	if got := record.GetDateTime("lock_expires_at"); !got.IsZero() {
		t.Errorf("lock_expires_at = %v, want empty", got.Time())
	}
}

// TestDeleteTombstonesState proves a delete moves an active state to
// tombstoned, marks the current version non-current, and keeps the current
// version pointer as the restoration target.
func TestDeleteTombstonesState(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	if err := tombstoneFixtureState(t, f, ""); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	if got := record.GetDateTime("tombstoned_at").Time(); !got.Equal(fixtureNow) {
		t.Errorf("tombstoned_at = %v, want %v", got, fixtureNow)
	}

	if got := record.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want the retained %q", got, versionID)
	}

	version := mustRecord(t, f, "state_versions", versionID)
	if got := version.GetDateTime("non_current_at").Time(); !got.Equal(fixtureNow) {
		t.Errorf("version non_current_at = %v, want %v", got, fixtureNow)
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}
}

// TestDeleteClearsMatchingLease proves a delete authorized by the live lock ID
// clears all four lock fields.
func TestDeleteClearsMatchingLease(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))
	seedLeasePayload(t, f, stateID, `{"ID":"the-live-lock","Operation":"OperationTypeApply"}`)

	if err := tombstoneFixtureState(t, f, "the-live-lock"); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	assertLockFieldsEmpty(t, record)
}

// TestDeleteRequiresLockIDWhenLive proves a live lease demands the exact ID and
// that a rejected delete changes nothing.
func TestDeleteRequiresLockIDWhenLive(t *testing.T) {
	tests := []struct {
		name   string
		lockID string
	}{
		{name: "missing", lockID: ""},
		{name: "mismatched", lockID: "a-different-lock"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
			seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))

			err := tombstoneFixtureState(t, f, test.lockID)
			if !errors.Is(err, store.ErrLockMismatch) {
				t.Fatalf("Tombstone() error = %v, want %v", err, store.ErrLockMismatch)
			}

			record := mustRecord(t, f, "logical_states", stateID)

			if got := record.GetString("status"); got != "active" {
				t.Errorf("state status = %q, want the unchanged %q", got, "active")
			}

			if got := record.GetString("lock_id"); got != "the-live-lock" {
				t.Errorf("lock_id = %q, want the unchanged %q", got, "the-live-lock")
			}

			if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
				t.Errorf("tombstoned_at = %v, want empty", got.Time())
			}

			version := mustRecord(t, f, "state_versions", versionID)
			if got := version.GetDateTime("non_current_at"); !got.IsZero() {
				t.Errorf("version non_current_at = %v, want empty", got.Time())
			}

			assertEventCount(t, f, "state_tombstoned", 0)
		})
	}
}

// TestDeleteWithoutLiveLeaseIsIdempotent proves a state with no lease can be
// deleted repeatedly with a successful outcome.
func TestDeleteWithoutLiveLeaseIsIdempotent(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	for attempt := range 2 {
		if err := tombstoneFixtureState(t, f, ""); err != nil {
			t.Fatalf("Tombstone() attempt %d error = %v", attempt+1, err)
		}
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}
}

// TestDeleteStaleIDWithoutLeaseSucceeds proves an ID presented without a live
// lease does not block a delete. A stale ID is not an authorization claim when
// there is nothing to authorize.
func TestDeleteStaleIDWithoutLeaseSucceeds(t *testing.T) {
	tests := []struct {
		name  string
		lease func(t *testing.T, f *fixture, stateID string)
	}{
		{name: "no lease", lease: func(*testing.T, *fixture, string) {}},
		{name: "expired lease", lease: func(t *testing.T, f *fixture, stateID string) {
			t.Helper()
			seedLiveLease(
				t,
				f,
				stateID,
				"the-old-lock",
				fixtureNow.Add(-10*time.Minute),
				fixtureNow.Add(-time.Minute),
			)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
			test.lease(t, f, stateID)

			if err := tombstoneFixtureState(t, f, "stale-lock"); err != nil {
				t.Fatalf("Tombstone() error = %v", err)
			}

			record := mustRecord(t, f, "logical_states", stateID)

			if got := record.GetString("status"); got != "tombstoned" {
				t.Errorf("state status = %q, want %q", got, "tombstoned")
			}

			assertLockFieldsEmpty(t, record)
		})
	}
}

// TestDeleteNeverCreatedIsNoOp proves DELETE on a never-created path is a
// successful no-op that writes no state row and no audit event.
func TestDeleteNeverCreatedIsNoOp(t *testing.T) {
	f := newFixture(t)

	// Creating the fixture group writes its own audit event; the delete must
	// add none.
	auditBefore := auditEventCount(t, f)

	err := f.store.Tombstone(context.Background(), f.group.ID, "never-created", "", publishActor(f))
	if err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	states, err := f.app.FindAllRecords("logical_states")
	if err != nil {
		t.Fatalf("find logical states: %v", err)
	}

	if len(states) != 0 {
		t.Errorf("logical state count = %d, want 0", len(states))
	}

	if count := auditEventCount(t, f); count != auditBefore {
		t.Errorf("audit event count = %d, want the unchanged %d", count, auditBefore)
	}
}

// TestDeleteRepeatIsNoOp proves a repeat DELETE leaves the tombstone timestamps,
// the version's non_current_at, the current pointer, and the audit count
// unchanged.
func TestDeleteRepeatIsNoOp(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	if err := tombstoneFixtureState(t, f, ""); err != nil {
		t.Fatalf("first Tombstone() error = %v", err)
	}

	first := mustRecord(t, f, "logical_states", stateID)
	firstTombstonedAt := first.GetDateTime("tombstoned_at").Time()
	firstNonCurrentAt := mustRecord(t, f, "state_versions", versionID).GetDateTime("non_current_at").Time()

	if err := tombstoneFixtureState(t, f, ""); err != nil {
		t.Fatalf("repeat Tombstone() error = %v", err)
	}

	second := mustRecord(t, f, "logical_states", stateID)

	if got := second.GetDateTime("tombstoned_at").Time(); !got.Equal(firstTombstonedAt) {
		t.Errorf("tombstoned_at = %v, want the unchanged %v", got, firstTombstonedAt)
	}

	if got := second.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want the unchanged %q", got, versionID)
	}

	secondNonCurrentAt := mustRecord(t, f, "state_versions", versionID).GetDateTime("non_current_at").Time()
	if !secondNonCurrentAt.Equal(firstNonCurrentAt) {
		t.Errorf("version non_current_at = %v, want the unchanged %v", secondNonCurrentAt, firstNonCurrentAt)
	}

	assertEventCount(t, f, "state_tombstoned", 1)
}

// TestDeletePurgedReturns200 proves R4: deleting an already purged state is a
// successful no-op.
func TestDeletePurgedReturns200(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	setStateStatus(t, f, stateID, "purged")

	if err := tombstoneFixtureState(t, f, ""); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != "purged" {
		t.Errorf("state status = %q, want the unchanged %q", got, "purged")
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want empty", got.Time())
	}

	assertEventCount(t, f, "state_tombstoned", 0)
}

// TestDeleteWritesAuditEvent proves a delete writes exactly one
// state_tombstoned event with the actor, the state as subject, and the
// normalized state name.
func TestDeleteWritesAuditEvent(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	// The route may present an uppercase name; the audit payload records the
	// normalized name that was stored.
	if err := f.store.Tombstone(
		context.Background(),
		f.group.ID,
		strings.ToUpper(fixtureStateName),
		"",
		publishActor(f),
	); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	events := assertEventCount(t, f, "state_tombstoned", 1)
	assertTombstoneAuditEvent(t, f, events[0], stateID)

	// The tombstoned event must be the only lifecycle event for the delete.
	assertEventCount(t, f, "state_version_published", 0)
}

// assertTombstoneAuditEvent checks the event fields and payload a delete writes.
func assertTombstoneAuditEvent(t *testing.T, f *fixture, event *core.Record, stateID string) {
	t.Helper()

	if got := event.GetString("actor_type"); got != "terraform_credential" {
		t.Errorf("audit actor_type = %q, want %q", got, "terraform_credential")
	}

	if got := event.GetString("actor_id"); got != f.credentialID {
		t.Errorf("audit actor_id = %q, want %q", got, f.credentialID)
	}

	if got := event.GetString("request_id"); got != fixtureRequestID {
		t.Errorf("audit request_id = %q, want %q", got, fixtureRequestID)
	}

	if got := event.GetString("subject_type"); got != "logical_state" {
		t.Errorf("audit subject_type = %q, want %q", got, "logical_state")
	}

	if got := event.GetString("subject_id"); got != stateID {
		t.Errorf("audit subject_id = %q, want %q", got, stateID)
	}

	if got := event.GetString("group_id"); got != f.group.ID {
		t.Errorf("audit group_id = %q, want %q", got, f.group.ID)
	}

	details := auditDetails(t, event)

	if got, ok := details["state_name"].(string); !ok || got != fixtureStateName {
		t.Errorf("audit details state_name = %v, want %q", details["state_name"], fixtureStateName)
	}

	if detailsJSON := event.GetString("details"); strings.Contains(detailsJSON, "lock") {
		t.Errorf("audit details contain lock material: %s", detailsJSON)
	}
}

// TestDeleteEmptyCreatesTombstone proves LOCK's empty logical state becomes an
// empty tombstone with its audit event instead of a no-op.
func TestDeleteEmptyCreatesTombstone(t *testing.T) {
	f := newFixture(t)

	outcome, lease := acquireFixtureLock(t, f, fixtureStateName, lockRequest("the-live-lock"))
	if outcome != state.LockAcquired || lease == nil {
		t.Fatalf("AcquireLock() outcome = %q, lease = %v, want an acquired lease", outcome, lease)
	}

	stateID := logicalState(t, f, fixtureStateName).Id

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != "empty" {
		t.Fatalf("state status after LOCK = %q, want %q", got, "empty")
	}

	if err := tombstoneFixtureState(t, f, "the-live-lock"); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	if got := record.GetDateTime("tombstoned_at").Time(); !got.Equal(fixtureNow) {
		t.Errorf("tombstoned_at = %v, want %v", got, fixtureNow)
	}

	if got := record.GetString("current_version"); got != "" {
		t.Errorf("state current_version = %q, want empty", got)
	}

	assertLockFieldsEmpty(t, record)
	assertEventCount(t, f, "state_tombstoned", 1)
}

// TestDeleteRejectsUnavailableGroup proves a non-active group is refused before
// any tombstone is written.
func TestDeleteRejectsUnavailableGroup(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	group := mustRecord(t, f, "groups", f.group.ID)
	group.Set("status", "suspended")
	saveRecord(t, f, group)

	err := tombstoneFixtureState(t, f, "")
	if !errors.Is(err, store.ErrGroupUnavailable) {
		t.Fatalf("Tombstone() error = %v, want %v", err, store.ErrGroupUnavailable)
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != "active" {
		t.Errorf("state status = %q, want the unchanged %q", got, "active")
	}

	assertEventCount(t, f, "state_tombstoned", 0)
}

// TestDeleteRollsBackOnAuditFailure proves a failed audit write rolls back the
// tombstone, the cleared lease, and the version's non_current_at together.
func TestDeleteRollsBackOnAuditFailure(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))

	f.store.TestFailNextAudit()

	err := tombstoneFixtureState(t, f, "the-live-lock")
	if err == nil {
		t.Fatal("Tombstone() error = nil, want the injected audit failure")
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != "active" {
		t.Errorf("state status = %q, want the rolled-back %q", got, "active")
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want the rolled-back empty value", got.Time())
	}

	if got := record.GetString("lock_id"); got != "the-live-lock" {
		t.Errorf("lock_id = %q, want the rolled-back %q", got, "the-live-lock")
	}

	if got := mustRecord(t, f, "state_versions", versionID).GetDateTime("non_current_at"); !got.IsZero() {
		t.Errorf("version non_current_at = %v, want the rolled-back empty value", got.Time())
	}

	assertEventCount(t, f, "state_tombstoned", 0)
}
