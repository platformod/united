// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// addGroupMember creates a plain member in the fixture group and returns the
// user ID.
func addGroupMember(t *testing.T, f *fixture, email string) string {
	t.Helper()

	user := createUser(t, f.app, email)
	addMember(t, f, user.Id)

	return user.Id
}

// TestAdminTombstoneWritesTombstone proves an owner tombstone keeps the current
// pointer as the restoration target, clears the lease fields, and audits once.
func TestAdminTombstoneWritesTombstone(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want %q", got, state.StatusTombstoned)
	}

	if got := record.GetDateTime("tombstoned_at").Time(); !got.Equal(fixtureNow) {
		t.Errorf("tombstoned_at = %v, want %v", got, fixtureNow)
	}

	if got := record.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want the retained %q", got, versionID)
	}

	assertLockFieldsEmpty(t, record)
	assertEventCount(t, f, "state_tombstoned", 1)
}

// TestAdminTombstoneRepeatIsNoOp proves an already tombstoned or purged state
// takes no write and no audit event.
func TestAdminTombstoneRepeatIsNoOp(t *testing.T) {
	tests := []struct {
		name   string
		status string
	}{
		{name: "tombstoned", status: string(state.StatusTombstoned)},
		{name: "purged", status: string(state.StatusPurged)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
			setStateStatus(t, f, stateID, test.status)

			if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
				t.Fatalf("AdminTombstone() error = %v", err)
			}

			polluted := mustRecord(t, f, "logical_states", stateID)

			if got := polluted.GetString("status"); got != test.status {
				t.Errorf("state status = %q, want the unchanged %q", got, test.status)
			}

			if got := polluted.GetDateTime("tombstoned_at"); !got.IsZero() {
				t.Errorf("tombstoned_at = %v, want empty", got.Time())
			}

			assertEventCount(t, f, "state_tombstoned", 0)
		})
	}
}

// TestAdminTombstoneBlockedByLiveLease proves the owner control plane cannot
// override a live lease and changes nothing.
func TestAdminTombstoneBlockedByLiveLease(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))
	seedLeasePayload(t, f, stateID, `{"ID":"the-live-lock","Operation":"OperationTypeApply"}`)

	err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID)
	if !errors.Is(err, store.ErrLockMismatch) {
		t.Fatalf("AdminTombstone() error = %v, want %v", err, store.ErrLockMismatch)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusActive) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusActive)
	}

	if got := record.GetString("lock_id"); got != "the-live-lock" {
		t.Errorf("lock_id = %q, want the unchanged %q", got, "the-live-lock")
	}

	if got := mustRecord(t, f, "state_versions", versionID).GetDateTime("non_current_at"); !got.IsZero() {
		t.Errorf("version non_current_at = %v, want empty", got.Time())
	}

	assertEventCount(t, f, "state_tombstoned", 0)
}

// TestAdminTombstoneRequiresOwner proves a member cannot tombstone while a
// superuser is trusted.
func TestAdminTombstoneRequiresOwner(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	memberID := addGroupMember(t, f, "member@example.test")

	err := f.store.AdminTombstone(context.Background(), store.Actor{
		Type:      "user",
		ID:        memberID,
		RequestID: fixtureRequestID,
	}, stateID)
	if !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("AdminTombstone() by a member error = %v, want %v", err, store.ErrForbidden)
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != string(state.StatusActive) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusActive)
	}

	if err := f.store.AdminTombstone(context.Background(), store.Actor{
		Type: "superuser",
		ID:   "superuser-fixture",
	}, stateID); err != nil {
		t.Fatalf("AdminTombstone() by a superuser error = %v", err)
	}
}

// TestAdminTombstoneGroupStatus proves administration stays available while a
// group is pending retirement and is refused once it is suspended.
func TestAdminTombstoneGroupStatus(t *testing.T) {
	t.Run("pending retirement", func(t *testing.T) {
		f := newFixture(t)

		stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
		setGroupStatus(t, f, "pending_retirement")

		if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
			t.Fatalf("AdminTombstone() error = %v", err)
		}
	})

	t.Run("suspended", func(t *testing.T) {
		f := newFixture(t)

		stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
		setGroupStatus(t, f, "suspended")

		err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID)
		if !errors.Is(err, store.ErrForbidden) {
			t.Fatalf("AdminTombstone() error = %v, want %v", err, store.ErrForbidden)
		}

		if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != string(state.StatusActive) {
			t.Errorf("state status = %q, want the unchanged %q", got, state.StatusActive)
		}
	})
}

// TestRestoreVersionedTombstone proves restoration makes the retained former
// current version current again without creating a version or changing bytes.
func TestRestoreVersionedTombstone(t *testing.T) {
	f := newFixture(t)

	firstBody := []byte(`{"serial":1}`)
	first := publishFixtureState(t, f, firstBody, "")

	secondBody := []byte(`{"serial":2}`)
	second := publishFixtureState(t, f, secondBody, "")

	stateID := logicalState(t, f, fixtureStateName).Id

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	if got := mustRecord(t, f, "state_versions", second.ID).GetDateTime("non_current_at"); got.IsZero() {
		t.Fatal("tombstone did not mark the retained version non-current")
	}

	if err := f.store.RestoreState(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("RestoreState() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusActive) {
		t.Errorf("state status = %q, want %q", got, state.StatusActive)
	}

	if got := record.GetString("current_version"); got != second.ID {
		t.Errorf("state current_version = %q, want the retained %q", got, second.ID)
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want empty", got.Time())
	}

	assertNonCurrent(t, f, second.ID, false)
	assertNonCurrent(t, f, first.ID, true)

	if count := stateVersionCount(t, f, stateID); count != 2 {
		t.Errorf("state version count = %d, want the unchanged 2", count)
	}

	assertRestoredCurrent(t, f, secondBody, second.ID)
}

// assertRestoredCurrent proves the restored state serves the retained plaintext.
func assertRestoredCurrent(t *testing.T, f *fixture, wantBody []byte, wantVersionID string) {
	t.Helper()

	body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
	if err != nil {
		t.Fatalf("ReadState() after restore error = %v", err)
	}

	if string(body) != string(wantBody) {
		t.Errorf("ReadState() body = %q, want %q", body, wantBody)
	}

	if version.ID != wantVersionID {
		t.Errorf("ReadState() version ID = %q, want %q", version.ID, wantVersionID)
	}
}

// TestRestoreEmptyTombstone proves an empty tombstone returns to empty.
func TestRestoreEmptyTombstone(t *testing.T) {
	f := newFixture(t)

	stateID := seedEmptyLogicalState(t, f, fixtureStateName)

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	if err := f.store.RestoreState(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("RestoreState() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusEmpty) {
		t.Errorf("state status = %q, want %q", got, state.StatusEmpty)
	}

	if got := record.GetString("current_version"); got != "" {
		t.Errorf("state current_version = %q, want empty", got)
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want empty", got.Time())
	}

	if count := stateVersionCount(t, f, stateID); count != 0 {
		t.Errorf("state version count = %d, want 0", count)
	}
}

// TestRestoreNeverPromotesOlderVersion proves a missing retained pointer fails
// closed and never selects an older version.
func TestRestoreNeverPromotesOlderVersion(t *testing.T) {
	f := newFixture(t)

	firstBody := []byte(`{"serial":1,"marker":"older"}`)
	first := publishFixtureState(t, f, firstBody, "")

	secondBody := []byte(`{"serial":2,"marker":"retained"}`)
	second := publishFixtureState(t, f, secondBody, "")

	stateID := logicalState(t, f, fixtureStateName).Id

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	// Simulate cleanup removing the retained pointer version. PocketBase clears
	// the dangling relation, so the tombstone keeps its history but loses the
	// pointer: a restore must not fall back to the older version.
	if err := f.app.Delete(mustRecord(t, f, "state_versions", second.ID)); err != nil {
		t.Fatalf("delete retained version: %v", err)
	}

	err := f.store.RestoreState(context.Background(), ownerActor(f), stateID)
	if !errors.Is(err, store.ErrStateIntegrity) {
		t.Fatalf("RestoreState() error = %v, want %v", err, store.ErrStateIntegrity)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusTombstoned)
	}

	if got := record.GetString("current_version"); got != "" {
		t.Errorf("state current_version = %q, want the cleared dangling pointer", got)
	}

	assertNonCurrent(t, f, first.ID, true)

	if _, _, err := f.store.ReadState(
		context.Background(),
		f.group.ID,
		fixtureStateName,
	); !errors.Is(err, store.ErrStateNotFound) {
		t.Errorf("ReadState() error = %v, want %v after a failed restore", err, store.ErrStateNotFound)
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}

	assertEventCount(t, f, "state_restored", 0)
}

// TestRestoreFailsOnTamper proves a tampered retained file fails closed with no
// metadata change and no audit event.
func TestRestoreFailsOnTamper(t *testing.T) {
	f := newFixture(t)

	publishFixtureState(t, f, []byte(`{"serial":1}`), "")
	second := publishFixtureState(t, f, []byte(`{"serial":2}`), "")

	stateID := logicalState(t, f, fixtureStateName).Id

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	before := mustRecord(t, f, "state_versions", second.ID).GetDateTime("non_current_at").Time()

	writeStateFile(t, f, second.ID, []byte("not-a-valid-envelope"))

	err := f.store.RestoreState(context.Background(), ownerActor(f), stateID)
	if !errors.Is(err, store.ErrStateIntegrity) {
		t.Fatalf("RestoreState() error = %v, want %v", err, store.ErrStateIntegrity)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	if got := record.GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusTombstoned)
	}

	after := mustRecord(t, f, "state_versions", second.ID).GetDateTime("non_current_at").Time()
	if !after.Equal(before) {
		t.Errorf("version non_current_at = %v, want the unchanged %v", after, before)
	}

	assertEventCount(t, f, "state_restored", 0)
}

// TestRestoreAudit proves an owner tombstone and its restore each write exactly
// one event with the actor and the state subject and no secret material.
func TestRestoreAudit(t *testing.T) {
	f := newFixture(t)

	publishFixtureState(t, f, []byte(`{"serial":1}`), "")
	stateID := logicalState(t, f, fixtureStateName).Id

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	tombstoned := assertEventCount(t, f, "state_tombstoned", 1)
	assertStateAdminAuditEvent(t, f, tombstoned[0], stateID)

	if err := f.store.RestoreState(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("RestoreState() error = %v", err)
	}

	restored := assertEventCount(t, f, "state_restored", 1)
	assertStateAdminAuditEvent(t, f, restored[0], stateID)
}

// assertStateAdminAuditEvent checks the actor, subject, group, and the minimal
// details payload of a state administration event.
func assertStateAdminAuditEvent(t *testing.T, f *fixture, event *core.Record, stateID string) {
	t.Helper()

	identity := map[string]string{
		"actor_type":   "user",
		"actor_id":     f.ownerID,
		"request_id":   fixtureRequestID,
		"subject_type": "logical_state",
		"subject_id":   stateID,
		"group_id":     f.group.ID,
	}

	for field, want := range identity {
		if got := event.GetString(field); got != want {
			t.Errorf("audit %s = %q, want %q", field, got, want)
		}
	}

	details := auditDetails(t, event)
	if len(details) != 1 {
		t.Errorf("audit details = %v, want only state_name", details)
	}

	if got, ok := details["state_name"].(string); !ok || got != fixtureStateName {
		t.Errorf("audit details state_name = %v, want %q", details["state_name"], fixtureStateName)
	}

	detailsJSON := strings.ToLower(event.GetString("details"))
	for _, forbidden := range []string{"lock", "sha256", "file", "operationtypeapply", "ciphertext"} {
		if strings.Contains(detailsJSON, forbidden) {
			t.Errorf("audit details contain %q: %s", forbidden, detailsJSON)
		}
	}
}

// TestRestoreRequiresOwner proves a member cannot restore a tombstone.
func TestRestoreRequiresOwner(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	memberID := addGroupMember(t, f, "member@example.test")

	err := f.store.RestoreState(context.Background(), store.Actor{Type: "user", ID: memberID}, stateID)
	if !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("RestoreState() by a member error = %v, want %v", err, store.ErrForbidden)
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusTombstoned)
	}
}

// TestRestoreRejectsSuspendedGroup proves a suspended group cannot restore.
func TestRestoreRejectsSuspendedGroup(t *testing.T) {
	f := newFixture(t)

	stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	setGroupStatus(t, f, "suspended")

	err := f.store.RestoreState(context.Background(), ownerActor(f), stateID)
	if !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("RestoreState() error = %v, want %v", err, store.ErrForbidden)
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want the unchanged %q", got, state.StatusTombstoned)
	}
}

// TestRestoreRejectsPurgedAndLiveStates proves only a tombstoned state can be
// restored.
func TestRestoreRejectsPurgedAndLiveStates(t *testing.T) {
	tests := []struct {
		name   string
		status string
		want   error
	}{
		{name: "purged", status: string(state.StatusPurged), want: store.ErrStatePurged},
		{name: "active", status: string(state.StatusActive), want: store.ErrStateNotTombstoned},
		{name: "empty", status: string(state.StatusEmpty), want: store.ErrStateNotTombstoned},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			stateID, _ := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
			setStateStatus(t, f, stateID, test.status)

			err := f.store.RestoreState(context.Background(), ownerActor(f), stateID)
			if !errors.Is(err, test.want) {
				t.Fatalf("RestoreState() error = %v, want %v", err, test.want)
			}

			if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != test.status {
				t.Errorf("state status = %q, want the unchanged %q", got, test.status)
			}

			assertEventCount(t, f, "state_restored", 0)
		})
	}
}

// TestAdminTombstoneMissingState proves an unknown state ID is not found.
func TestAdminTombstoneMissingState(t *testing.T) {
	f := newFixture(t)

	err := f.store.AdminTombstone(context.Background(), ownerActor(f), "missing-state-id")
	if !errors.Is(err, store.ErrStateNotFound) {
		t.Fatalf("AdminTombstone() error = %v, want %v", err, store.ErrStateNotFound)
	}
}

// TestRestoreRollsBackOnAuditFailure proves the version and state updates are
// atomic with the audit event.
func TestRestoreRollsBackOnAuditFailure(t *testing.T) {
	f := newFixture(t)

	publishFixtureState(t, f, []byte(`{"serial":1}`), "")
	second := publishFixtureState(t, f, []byte(`{"serial":2}`), "")
	stateID := logicalState(t, f, fixtureStateName).Id

	if err := f.store.AdminTombstone(context.Background(), ownerActor(f), stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	f.store.TestFailNextAudit()

	if err := f.store.RestoreState(context.Background(), ownerActor(f), stateID); err == nil {
		t.Fatal("RestoreState() error = nil, want the injected audit failure")
	}

	if got := mustRecord(t, f, "logical_states", stateID).GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want the rolled-back %q", got, state.StatusTombstoned)
	}

	assertNonCurrent(t, f, second.ID, true)
	assertEventCount(t, f, "state_restored", 0)
}
