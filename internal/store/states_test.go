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

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/crypto"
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
// the query predicate.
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
		if !errors.Is(err, store.ErrStateNotFound) {
			t.Errorf("ReadState(%q) error = %v, want %v", crafted, err, store.ErrStateNotFound)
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
