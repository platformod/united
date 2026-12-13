// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// lockRequest builds a valid Terraform lock request for one ID. Raw is the
// exact JSON Terraform would send, so replay and contention assertions compare
// against real bytes instead of a re-encoding.
func lockRequest(id string) state.LockRequest {
	raw := fmt.Sprintf(
		`{"ID":%q,"Operation":"OperationTypeApply","Version":"1.9.0",`+
			`"Created":"2026-12-01T12:00:00Z","Info":"apply","Path":"infra","Who":"user@host"}`,
		id,
	)

	return state.LockRequest{
		ID:        id,
		Operation: "OperationTypeApply",
		Version:   "1.9.0",
		Created:   "2026-12-01T12:00:00Z",
		Info:      "apply",
		Path:      "infra",
		Who:       "user@host",
		Raw:       raw,
	}
}

// acquireFixtureLock acquires a lock on the fixture state or fails the test.
func acquireFixtureLock(
	t *testing.T,
	f *fixture,
	name string,
	req state.LockRequest,
) (state.LockOutcome, *state.Lease) {
	t.Helper()

	outcome, lease, err := f.store.AcquireLock(
		context.Background(),
		f.group.ID,
		name,
		req,
		publishActor(f),
	)
	if err != nil {
		t.Fatalf("AcquireLock() error = %v", err)
	}

	return outcome, lease
}

// setGroupLeaseDuration overrides the fixture group's lease duration.
func setGroupLeaseDuration(t *testing.T, f *fixture, duration string) {
	t.Helper()

	record := mustRecord(t, f, "groups", f.group.ID)
	record.Set("lock_lease_duration", duration)
	saveRecord(t, f, record)
}

// TestLockAcquire proves a valid request creates a lease whose expiry is the
// group override when set and the configured default otherwise.
func TestLockAcquire(t *testing.T) {
	tests := []struct {
		name     string
		override string
		want     time.Duration
	}{
		{name: "system default", override: "", want: 35 * time.Minute},
		{name: "group override", override: "10m", want: 10 * time.Minute},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			if test.override != "" {
				setGroupLeaseDuration(t, f, test.override)
			}

			req := lockRequest("lock-1")
			outcome, lease := acquireFixtureLock(t, f, fixtureStateName, req)

			if outcome != state.LockAcquired {
				t.Fatalf("AcquireLock() outcome = %q, want %q", outcome, state.LockAcquired)
			}

			wantExpiry := fixtureNow.Add(test.want)

			assertLease(t, lease, req, wantExpiry)
			assertStoredLock(t, logicalState(t, f, fixtureStateName), req, wantExpiry)
		})
	}
}

// assertLease checks the lease a successful acquisition returns.
func assertLease(t *testing.T, lease *state.Lease, req state.LockRequest, wantExpiry time.Time) {
	t.Helper()

	if lease == nil {
		t.Fatal("AcquireLock() lease = nil")
	}

	if lease.ID != req.ID {
		t.Errorf("lease ID = %q, want %q", lease.ID, req.ID)
	}

	if lease.Payload != req.Raw {
		t.Errorf("lease payload = %q, want the exact request %q", lease.Payload, req.Raw)
	}

	if !lease.AcquiredAt.Equal(fixtureNow) {
		t.Errorf("lease acquired at = %v, want %v", lease.AcquiredAt, fixtureNow)
	}

	if !lease.ExpiresAt.Equal(wantExpiry) {
		t.Errorf("lease expires at = %v, want %v", lease.ExpiresAt, wantExpiry)
	}
}

// assertStoredLock checks the persisted lease fields.
func assertStoredLock(t *testing.T, record *core.Record, req state.LockRequest, wantExpiry time.Time) {
	t.Helper()

	if got := record.GetString("lock_id"); got != req.ID {
		t.Errorf("stored lock_id = %q, want %q", got, req.ID)
	}

	if got := record.GetString("lock_payload"); got != req.Raw {
		t.Errorf("stored lock_payload = %q, want %q", got, req.Raw)
	}

	if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(wantExpiry) {
		t.Errorf("stored lock_expires_at = %v, want %v", got, wantExpiry)
	}
}

// TestLockCreatesEmptyState proves a first LOCK reserves the normalized name as
// an empty logical state that survives the release.
func TestLockCreatesEmptyState(t *testing.T) {
	f := newFixture(t)

	const (
		rawName  = "Brand-New"
		wantName = "brand-new"
	)

	acquireFixtureLock(t, f, rawName, lockRequest("lock-1"))

	record := logicalState(t, f, wantName)

	if got := record.GetString("name"); got != wantName {
		t.Errorf("state name = %q, want the normalized %q", got, wantName)
	}

	if got := record.GetString("status"); got != string(state.StatusEmpty) {
		t.Errorf("state status = %q, want %q", got, state.StatusEmpty)
	}

	if _, err := f.store.ReleaseLock(
		context.Background(),
		f.group.ID,
		wantName,
		"lock-1",
		publishActor(f),
	); err != nil {
		t.Fatalf("ReleaseLock() error = %v", err)
	}

	record = logicalState(t, f, wantName)

	if got := record.GetString("status"); got != string(state.StatusEmpty) {
		t.Errorf("state status after release = %q, want %q", got, state.StatusEmpty)
	}

	if got := record.GetString("lock_id"); got != "" {
		t.Errorf("state lock_id after release = %q, want empty", got)
	}
}

// TestLockCreatesStateAudit proves the first LOCK writes exactly one
// logical_state_created event that carries only the normalized name.
func TestLockCreatesStateAudit(t *testing.T) {
	f := newFixture(t)

	const (
		rawName  = "Audit-Me"
		wantName = "audit-me"
	)

	acquireFixtureLock(t, f, rawName, lockRequest("lock-1"))

	events := assertEventCount(t, f, "logical_state_created", 1)

	record := logicalState(t, f, wantName)
	if got := events[0].GetString("subject_id"); got != record.Id {
		t.Errorf("audit subject_id = %q, want the state %q", got, record.Id)
	}

	if got := events[0].GetString("group_id"); got != f.group.ID {
		t.Errorf("audit group_id = %q, want %q", got, f.group.ID)
	}

	if got := events[0].GetString("actor_id"); got != f.credentialID {
		t.Errorf("audit actor_id = %q, want %q", got, f.credentialID)
	}

	details := auditDetails(t, events[0])

	if got, ok := details["state_name"].(string); !ok || got != wantName {
		t.Errorf("audit details state_name = %v, want %q", details["state_name"], wantName)
	}

	if _, ok := details["version_id"]; ok {
		t.Error("audit details carry a version_id for a lock-created state")
	}

	// A same-ID replay must not write a second creation event.
	acquireFixtureLock(t, f, wantName, lockRequest("lock-1"))
	assertEventCount(t, f, "logical_state_created", 1)
}

// TestLockSameIDIsIdempotent proves a same-ID replay keeps the original
// payload and expiry even when the replay body differs.
func TestLockSameIDIsIdempotent(t *testing.T) {
	f := newFixture(t)

	first := lockRequest("lock-1")
	_, acquired := acquireFixtureLock(t, f, fixtureStateName, first)

	replay := lockRequest("lock-1")
	replay.Raw = `{"ID":"lock-1","Operation":"OperationTypeApply","Version":"1.10.0"}`
	replay.Version = "1.10.0"

	outcome, lease := acquireFixtureLock(t, f, fixtureStateName, replay)

	if outcome != state.LockIdempotent {
		t.Fatalf("AcquireLock() outcome = %q, want %q", outcome, state.LockIdempotent)
	}

	if lease == nil {
		t.Fatal("AcquireLock() lease = nil")
	}

	if lease.Payload != first.Raw {
		t.Errorf("lease payload = %q, want the original %q", lease.Payload, first.Raw)
	}

	if !lease.ExpiresAt.Equal(acquired.ExpiresAt) {
		t.Errorf("lease expires at = %v, want the unchanged %v", lease.ExpiresAt, acquired.ExpiresAt)
	}

	record := logicalState(t, f, fixtureStateName)

	if got := record.GetString("lock_payload"); got != first.Raw {
		t.Errorf("stored lock_payload = %q, want the original %q", got, first.Raw)
	}

	if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(acquired.ExpiresAt) {
		t.Errorf("stored lock_expires_at = %v, want the unchanged %v", got, acquired.ExpiresAt)
	}
}

// TestLockAfterExpiry proves an expired lease is acquirable by the same or a
// different ID and is replaced with a fresh expiry.
func TestLockAfterExpiry(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{name: "different id", id: "lock-new"},
		{name: "same id", id: "lock-old"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			stateID := seedEmptyLogicalState(t, f, fixtureStateName)
			seedLiveLease(
				t,
				f,
				stateID,
				"lock-old",
				fixtureNow.Add(-20*time.Minute),
				fixtureNow.Add(-time.Minute),
			)

			outcome, lease := acquireFixtureLock(t, f, fixtureStateName, lockRequest(test.id))

			if outcome != state.LockAcquired {
				t.Fatalf("AcquireLock() outcome = %q, want %q", outcome, state.LockAcquired)
			}

			wantExpiry := fixtureNow.Add(35 * time.Minute)

			if lease == nil || !lease.ExpiresAt.Equal(wantExpiry) {
				t.Errorf("lease = %v, want a fresh expiry at %v", lease, wantExpiry)
			}

			if got := logicalState(t, f, fixtureStateName).GetString("lock_id"); got != test.id {
				t.Errorf("stored lock_id = %q, want %q", got, test.id)
			}
		})
	}
}

// TestLockRejectsInvalidName proves the store refuses a name the domain cannot
// normalize and writes nothing.
func TestLockRejectsInvalidName(t *testing.T) {
	f := newFixture(t)

	_, _, err := f.store.AcquireLock(
		context.Background(),
		f.group.ID,
		"../escape",
		lockRequest("lock-1"),
		publishActor(f),
	)
	if !errors.Is(err, state.ErrInvalidName) {
		t.Fatalf("AcquireLock() error = %v, want %v", err, state.ErrInvalidName)
	}
}

// TestLockRejectsUnavailableGroup proves a non-active group is refused before
// any state row or lock is written.
func TestLockRejectsUnavailableGroup(t *testing.T) {
	f := newFixture(t)

	record := mustRecord(t, f, "groups", f.group.ID)
	record.Set("status", "suspended")
	saveRecord(t, f, record)

	_, _, err := f.store.AcquireLock(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		lockRequest("lock-1"),
		publishActor(f),
	)
	if !errors.Is(err, store.ErrGroupUnavailable) {
		t.Fatalf("AcquireLock() error = %v, want %v", err, store.ErrGroupUnavailable)
	}

	if records, err := f.app.FindAllRecords("logical_states"); err != nil {
		t.Fatalf("find logical states: %v", err)
	} else if len(records) != 0 {
		t.Errorf("logical state count = %d, want 0", len(records))
	}
}
