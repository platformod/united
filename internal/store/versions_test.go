// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/filesystem/blob"

	"github.com/platformod/united/internal/store"
)

// fixtureNow is the instant the fixture clock is pinned to. It must match the
// clock built by newFixture.
var fixtureNow = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

// publishActor returns the Terraform credential actor for a fixture.
func publishActor(f *fixture) store.Actor {
	return store.Actor{
		Type:      "terraform_credential",
		ID:        f.credentialID,
		RequestID: fixtureRequestID,
	}
}

// seedEmptyLogicalState reserves a name with an empty logical state, as LOCK
// does in Task 2.4.
func seedEmptyLogicalState(t *testing.T, f *fixture, name string) string {
	t.Helper()

	states, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(states)
	record.Set("group", f.group.ID)
	record.Set("name", name)
	record.Set("status", "empty")

	saveRecord(t, f, record)

	return record.Id
}

// seedLiveLease stores a lease on a logical state.
func seedLiveLease(t *testing.T, f *fixture, stateID, lockID string, acquiredAt, expiresAt time.Time) {
	t.Helper()

	record := mustRecord(t, f, "logical_states", stateID)
	record.Set("lock_id", lockID)
	record.Set("lock_acquired_at", acquiredAt)
	record.Set("lock_expires_at", expiresAt)

	saveRecord(t, f, record)
}

// logicalState returns the logical state with the fixture group and name.
func logicalState(t *testing.T, f *fixture, name string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": f.group.ID, "name": name},
	)
	if err != nil {
		t.Fatalf("find logical state %q: %v", name, err)
	}

	return record
}

// stateVersionCount returns the number of state_versions rows for a state.
func stateVersionCount(t *testing.T, f *fixture, stateID string) int {
	t.Helper()

	records, err := f.app.FindAllRecords("state_versions")
	if err != nil {
		t.Fatalf("find state versions: %v", err)
	}

	count := 0

	for _, record := range records {
		if record.GetString("logical_state") == stateID {
			count++
		}
	}

	return count
}

// auditEventsOfType returns every audit event with one event type.
func auditEventsOfType(t *testing.T, f *fixture, eventType string) []*core.Record {
	t.Helper()

	records, err := f.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	matches := make([]*core.Record, 0, len(records))

	for _, record := range records {
		if record.GetString("event_type") == eventType {
			matches = append(matches, record)
		}
	}

	return matches
}

// auditDetails decodes one audit event's details payload.
func auditDetails(t *testing.T, record *core.Record) map[string]any {
	t.Helper()

	var details map[string]any

	if err := json.Unmarshal([]byte(record.GetString("details")), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	return details
}

// publishFixtureState publishes body against the fixture state.
func publishFixtureState(t *testing.T, f *fixture, body []byte, lockID string) store.Version {
	t.Helper()

	version, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		body,
		lockID,
		publishActor(f),
	)
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	return version
}

// assertVersionMetadata checks the version fields a publication returns.
func assertVersionMetadata(t *testing.T, version store.Version, plaintext []byte) {
	t.Helper()

	if version.ID == "" {
		t.Fatal("Publish() version ID is empty")
	}

	if version.PlaintextBytes != int64(len(plaintext)) {
		t.Errorf("version plaintext bytes = %d, want %d", version.PlaintextBytes, len(plaintext))
	}

	if version.SHA256 != sha256Hex(plaintext) {
		t.Error("version SHA-256 does not match the published bytes")
	}

	if version.FileName == "" {
		t.Error("version file name is empty")
	}

	if version.NonCurrentAt != nil {
		t.Errorf("version non-current at = %v, want nil for the first version", version.NonCurrentAt)
	}
}

// assertActivePointer checks the state status, current version, and count.
func assertActivePointer(t *testing.T, f *fixture, versionID string, wantCount int) {
	t.Helper()

	stateRecord := logicalState(t, f, fixtureStateName)

	if got := stateRecord.GetString("status"); got != "active" {
		t.Errorf("state status = %q, want %q", got, "active")
	}

	if got := stateRecord.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want %q", got, versionID)
	}

	if count := stateVersionCount(t, f, stateRecord.Id); count != wantCount {
		t.Errorf("state version count = %d, want %d", count, wantCount)
	}
}

// assertNonCurrent checks one version's non_current_at presence.
func assertNonCurrent(t *testing.T, f *fixture, versionID string, wantSet bool) {
	t.Helper()

	record := mustRecord(t, f, "state_versions", versionID)
	gotSet := !record.GetDateTime("non_current_at").IsZero()

	if gotSet != wantSet {
		t.Errorf("version %q non_current_at set = %t, want %t", versionID, gotSet, wantSet)
	}
}

// assertReadState checks the current plaintext and version ID.
func assertReadState(t *testing.T, f *fixture, want []byte, wantVersionID string) {
	t.Helper()

	body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
	if err != nil {
		t.Fatalf("ReadState() error = %v", err)
	}

	if !bytes.Equal(body, want) {
		t.Errorf("ReadState() body = %q, want %q", body, want)
	}

	if version.ID != wantVersionID {
		t.Errorf("ReadState() version ID = %q, want %q", version.ID, wantVersionID)
	}
}

// assertEventCount returns the events of one type and checks the count.
func assertEventCount(t *testing.T, f *fixture, eventType string, want int) []*core.Record {
	t.Helper()

	events := auditEventsOfType(t, f, eventType)
	if len(events) != want {
		t.Fatalf("%s event count = %d, want %d", eventType, len(events), want)
	}

	return events
}

// assertEventDetails checks a publication event's details and proves the
// payload carries no digest.
func assertEventDetails(t *testing.T, record *core.Record, versionID string, plaintextBytes int64, digest string) {
	t.Helper()

	details := auditDetails(t, record)

	if got, ok := details["version_id"].(string); !ok || got != versionID {
		t.Errorf("audit details version_id = %v, want %q", details["version_id"], versionID)
	}

	if got, ok := details["plaintext_bytes"].(float64); !ok || int64(got) != plaintextBytes {
		t.Errorf("audit details plaintext_bytes = %v, want %d", details["plaintext_bytes"], plaintextBytes)
	}

	assertNoDigestInDetails(t, record, digest)
}

// TestPublishCreatesVersion proves a first unlocked write creates the logical
// state, one encrypted version, and one logical_state_created event.
func TestPublishCreatesVersion(t *testing.T) {
	f := newFixture(t)

	plaintext := []byte(`{"serial":1,"terraform_version":"1.9.0"}`)
	version := publishFixtureState(t, f, plaintext, "")

	assertVersionMetadata(t, version, plaintext)
	assertActivePointer(t, f, version.ID, 1)
	assertReadState(t, f, plaintext, version.ID)

	created := assertEventCount(t, f, "logical_state_created", 1)
	assertEventDetails(t, created[0], version.ID, int64(len(plaintext)), version.SHA256)
	assertEventCount(t, f, "state_version_published", 0)
}

// TestPublishSupersedesCurrent proves a second write creates a new version,
// marks the prior version non-current, and updates the current pointer.
func TestPublishSupersedesCurrent(t *testing.T) {
	f := newFixture(t)

	firstBody := []byte(`{"serial":1}`)
	first := publishFixtureState(t, f, firstBody, "")

	secondBody := []byte(`{"serial":2}`)
	second := publishFixtureState(t, f, secondBody, "")

	if second.ID == first.ID {
		t.Fatal("second Publish() returned the same version ID as the first")
	}

	assertActivePointer(t, f, second.ID, 2)
	assertNonCurrent(t, f, first.ID, true)
	assertNonCurrent(t, f, second.ID, false)
	assertReadState(t, f, secondBody, second.ID)

	assertEventCount(t, f, "logical_state_created", 1)

	published := assertEventCount(t, f, "state_version_published", 1)
	assertEventDetails(t, published[0], second.ID, int64(len(secondBody)), second.SHA256)
}

// fixtureRead is one ReadState result captured by the linearizability test.
type fixtureRead struct {
	body    []byte
	version store.Version
	err     error
}

// publishResult is one Publish result captured by the linearizability test.
type publishResult struct {
	version store.Version
	err     error
}

// readFixtureState reads the fixture state without failing the test.
func readFixtureState(f *fixture) fixtureRead {
	body, version, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)

	return fixtureRead{body: body, version: version, err: err}
}

// readWhilePaused starts a read while the publication transaction is paused and
// requires it to complete before the timeout.
func readWhilePaused(t *testing.T, f *fixture) fixtureRead {
	t.Helper()

	read := make(chan fixtureRead, 1)

	go func() {
		read <- readFixtureState(f)
	}()

	select {
	case result := <-read:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent ReadState did not return while Publish was paused")

		return fixtureRead{}
	}
}

// runPausedPublication pauses a publication after its version save, reads the
// state concurrently, then releases the publication and returns both results.
func runPausedPublication(t *testing.T, f *fixture, body []byte) (fixtureRead, publishResult) {
	t.Helper()

	reached := make(chan struct{})
	release := make(chan struct{})

	f.store.TestAfterVersionSave(func() {
		close(reached)
		<-release
	})

	t.Cleanup(func() {
		f.store.TestAfterVersionSave(nil)
	})

	published := make(chan publishResult, 1)

	go func() {
		version, publishErr := f.store.Publish(
			context.Background(),
			f.group.ID,
			fixtureStateName,
			body,
			"",
			publishActor(f),
		)
		published <- publishResult{version: version, err: publishErr}
	}()

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Publish() never reached the after-save seam")
	}

	concurrent := readWhilePaused(t, f)

	close(release)

	return concurrent, <-published
}

// requireRead fails the test unless a captured read matches the expected body
// and version.
func requireRead(t *testing.T, read fixtureRead, want []byte, wantVersionID, phase string) {
	t.Helper()

	if read.err != nil {
		t.Fatalf("%s ReadState() error = %v", phase, read.err)
	}

	if !bytes.Equal(read.body, want) {
		t.Errorf("%s ReadState() body = %q, want %q", phase, read.body, want)
	}

	if read.version.ID != wantVersionID {
		t.Errorf("%s ReadState() version ID = %q, want %q", phase, read.version.ID, wantVersionID)
	}
}

// TestPublishIsLinearizable proves a reader that runs while the version exists
// inside the transaction but before commit still sees the old version, and a
// reader after the commit sees the new one.
func TestPublishIsLinearizable(t *testing.T) {
	f := newFixture(t)

	oldBody := []byte(`{"serial":1,"marker":"old"}`)
	_, oldVersionID := seedState(t, f, fixtureStateName, oldBody, "active")

	requireRead(t, readFixtureState(f), oldBody, oldVersionID, "pre-publish")

	newBody := []byte(`{"serial":2,"marker":"new"}`)

	concurrent, result := runPausedPublication(t, f, newBody)
	if result.err != nil {
		t.Fatalf("Publish() error = %v", result.err)
	}

	requireRead(t, concurrent, oldBody, oldVersionID, "concurrent")
	requireRead(t, readFixtureState(f), newBody, result.version.ID, "post-publish")
}

// TestPublishRequiresLockIDWhenLive proves a live lease demands the exact lock
// ID and that a rejected write changes nothing.
func TestPublishRequiresLockIDWhenLive(t *testing.T) {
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

			stateID := seedEmptyLogicalState(t, f, fixtureStateName)
			seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))

			_, err := f.store.Publish(
				context.Background(),
				f.group.ID,
				fixtureStateName,
				[]byte(`{"serial":1}`),
				test.lockID,
				publishActor(f),
			)
			if !errors.Is(err, store.ErrLockMismatch) {
				t.Fatalf("Publish() error = %v, want %v", err, store.ErrLockMismatch)
			}

			if count := stateVersionCount(t, f, stateID); count != 0 {
				t.Errorf("state version count = %d, want 0", count)
			}

			if got := logicalState(t, f, fixtureStateName).GetString("status"); got != "empty" {
				t.Errorf("state status = %q, want %q", got, "empty")
			}

			if created := auditEventsOfType(t, f, "logical_state_created"); len(created) != 0 {
				t.Errorf("logical_state_created event count = %d, want 0", len(created))
			}
		})
	}
}

// TestPublishRejectsStaleLockID proves a lock ID presented without a live lease
// is rejected instead of being treated as unlocked.
func TestPublishRejectsStaleLockID(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")

	_, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":2}`),
		"stale-lock",
		publishActor(f),
	)
	if !errors.Is(err, store.ErrLockMismatch) {
		t.Fatalf("Publish() error = %v, want %v", err, store.ErrLockMismatch)
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}

	if got := logicalState(t, f, fixtureStateName).GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want %q", got, versionID)
	}
}

// TestPublishRejectsTombstonedState proves a write to a tombstoned state is
// refused without changing the record.
func TestPublishRejectsTombstonedState(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	setStateStatus(t, f, stateID, "tombstoned")

	_, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":2}`),
		"",
		publishActor(f),
	)
	if !errors.Is(err, store.ErrStateTombstoned) {
		t.Fatalf("Publish() error = %v, want %v", err, store.ErrStateTombstoned)
	}

	record := logicalState(t, f, fixtureStateName)

	if got := record.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	if got := record.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want %q", got, versionID)
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}

	if events := auditEventsOfType(t, f, "state_version_published"); len(events) != 0 {
		t.Errorf("state_version_published event count = %d, want 0", len(events))
	}
}

// TestPublishRejectsPurgedState proves a write to a purged state is refused
// without changing the record.
func TestPublishRejectsPurgedState(t *testing.T) {
	f := newFixture(t)

	stateID, versionID := seedState(t, f, fixtureStateName, []byte(`{"serial":1}`), "active")
	setStateStatus(t, f, stateID, "purged")

	_, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":2}`),
		"",
		publishActor(f),
	)
	if !errors.Is(err, store.ErrStatePurged) {
		t.Fatalf("Publish() error = %v, want %v", err, store.ErrStatePurged)
	}

	record := logicalState(t, f, fixtureStateName)

	if got := record.GetString("status"); got != "purged" {
		t.Errorf("state status = %q, want %q", got, "purged")
	}

	if got := record.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want %q", got, versionID)
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}
}

// TestPublishRejectsEmptyStateDoc proves R24: an empty body is rejected before
// any logical state, version row, audit event, or file is created.
func TestPublishRejectsEmptyStateDoc(t *testing.T) {
	f := newFixture(t)

	_, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		nil,
		"",
		publishActor(f),
	)
	if !errors.Is(err, store.ErrEmptyStateDoc) {
		t.Fatalf("Publish() error = %v, want %v", err, store.ErrEmptyStateDoc)
	}

	assertNoPublicationRows(t, f)
	assertEventCount(t, f, "logical_state_created", 0)
	assertEventCount(t, f, "state_version_published", 0)
	assertNoStateFiles(t, f)
}

// TestPublishExtendsLease proves a successful write extends a live lease to
// now plus the effective duration.
func TestPublishExtendsLease(t *testing.T) {
	f := newFixture(t)

	stateID := seedEmptyLogicalState(t, f, fixtureStateName)
	seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))

	if _, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":1}`),
		"the-live-lock",
		publishActor(f),
	); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	record := mustRecord(t, f, "logical_states", stateID)

	want := fixtureNow.Add(35 * time.Minute)
	if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(want) {
		t.Errorf("lock_expires_at = %v, want %v", got, want)
	}

	if got := record.GetString("lock_id"); got != "the-live-lock" {
		t.Errorf("lock_id = %q, want %q", got, "the-live-lock")
	}
}

// TestPublishNeverShortensLease proves a write keeps a longer live expiry and
// never revives an expired lease.
func TestPublishNeverShortensLease(t *testing.T) {
	t.Run("longer expiry is kept", func(t *testing.T) {
		f := newFixture(t)

		stateID := seedEmptyLogicalState(t, f, fixtureStateName)
		longExpiry := fixtureNow.Add(2 * time.Hour)
		seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, longExpiry)

		if _, err := f.store.Publish(
			context.Background(),
			f.group.ID,
			fixtureStateName,
			[]byte(`{"serial":1}`),
			"the-live-lock",
			publishActor(f),
		); err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		record := mustRecord(t, f, "logical_states", stateID)
		if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(longExpiry) {
			t.Errorf("lock_expires_at = %v, want the unchanged %v", got, longExpiry)
		}
	})

	t.Run("expired lease is not revived", func(t *testing.T) {
		f := newFixture(t)

		stateID := seedEmptyLogicalState(t, f, fixtureStateName)
		expired := fixtureNow.Add(-time.Minute)
		seedLiveLease(t, f, stateID, "the-old-lock", fixtureNow.Add(-10*time.Minute), expired)

		if _, err := f.store.Publish(
			context.Background(),
			f.group.ID,
			fixtureStateName,
			[]byte(`{"serial":1}`),
			"",
			publishActor(f),
		); err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		record := mustRecord(t, f, "logical_states", stateID)
		if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(expired) {
			t.Errorf("lock_expires_at = %v, want the unchanged expired %v", got, expired)
		}
	})
}

// TestPublishAfterLockEmitsVersionEvent proves a first write to a lineage that
// LOCK created empty emits only state_version_published.
func TestPublishAfterLockEmitsVersionEvent(t *testing.T) {
	f := newFixture(t)

	stateID := seedEmptyLogicalState(t, f, fixtureStateName)
	seedLiveLease(t, f, stateID, "the-live-lock", fixtureNow, fixtureNow.Add(10*time.Minute))

	version, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":1}`),
		"the-live-lock",
		publishActor(f),
	)
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	if created := auditEventsOfType(t, f, "logical_state_created"); len(created) != 0 {
		t.Errorf("logical_state_created event count = %d, want 0", len(created))
	}

	published := auditEventsOfType(t, f, "state_version_published")
	if len(published) != 1 {
		t.Fatalf("state_version_published event count = %d, want 1", len(published))
	}

	details := auditDetails(t, published[0])

	if got, ok := details["version_id"].(string); !ok || got != version.ID {
		t.Errorf("audit details version_id = %v, want %q", details["version_id"], version.ID)
	}

	if got := logicalState(t, f, fixtureStateName).GetString("status"); got != "active" {
		t.Errorf("state status = %q, want %q", got, "active")
	}
}

// TestPublishRollsBackOnAuditFailure proves a failed audit write rolls back the
// version row and the current pointer.
func TestPublishRollsBackOnAuditFailure(t *testing.T) {
	f := newFixture(t)

	oldBody := []byte(`{"serial":1}`)
	stateID, versionID := seedState(t, f, fixtureStateName, oldBody, "active")

	f.store.TestFailNextAudit()

	_, err := f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":2}`),
		"",
		publishActor(f),
	)
	if err == nil {
		t.Fatal("Publish() error = nil, want the injected audit failure")
	}

	if count := stateVersionCount(t, f, stateID); count != 1 {
		t.Errorf("state version count = %d, want 1", count)
	}

	record := logicalState(t, f, fixtureStateName)
	if got := record.GetString("current_version"); got != versionID {
		t.Errorf("state current_version = %q, want the unchanged %q", got, versionID)
	}

	prior := mustRecord(t, f, "state_versions", versionID)
	if !prior.GetDateTime("non_current_at").IsZero() {
		t.Error("prior version non_current_at is set after a rolled-back publication")
	}

	if events := auditEventsOfType(t, f, "state_version_published"); len(events) != 0 {
		t.Errorf("state_version_published event count = %d, want 0", len(events))
	}

	body, _, err := f.store.ReadState(context.Background(), f.group.ID, fixtureStateName)
	if err != nil {
		t.Fatalf("ReadState() error = %v", err)
	}

	if !bytes.Equal(body, oldBody) {
		t.Errorf("ReadState() body = %q, want the unchanged %q", body, oldBody)
	}
}

// TestPublishRollbackLeavesReconcilableOrphan proves a publication that stops
// after the version save and before commit leaves exactly one discoverable and
// removable file under the state_versions collection prefix, unreferenced by
// any version row.
//
// The seam panics instead of returning an audit error. PocketBase v0.40.3
// deletes an uploaded file when the transaction callback returns an error,
// through the record's after-create-error interceptor, so an audit error leaves
// no orphan. A crash between the file write and commit is the real orphan
// window; the panic reproduces it.
func TestPublishRollbackLeavesReconcilableOrphan(t *testing.T) {
	f := newFixture(t)

	collection, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	fsys, err := f.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}
	defer fsys.Close()

	before, err := fsys.List(collection.BaseFilesPath())
	if err != nil {
		t.Fatalf("list state version files before publish: %v", err)
	}

	f.store.TestAfterVersionSave(func() {
		panic("simulated crash between the file write and commit")
	})

	t.Cleanup(func() {
		f.store.TestAfterVersionSave(nil)
	})

	publishUntilCrash(t, f)
	assertNoPublicationRows(t, f)

	after, err := fsys.List(collection.BaseFilesPath())
	if err != nil {
		t.Fatalf("list state version files after publish: %v", err)
	}

	orphans := fileKeysAfter(t, before, after)
	if len(orphans) != 1 {
		t.Fatalf("orphan file count = %d, want 1 (%v)", len(orphans), orphans)
	}

	assertNoVersionReference(t, f, orphans[0])
	assertFileRemoved(t, fsys, orphans[0])
}

// publishUntilCrash runs Publish and requires the after-save seam to panic.
func publishUntilCrash(t *testing.T, f *fixture) {
	t.Helper()

	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("Publish() did not crash at the after-save seam")
		}
	}()

	_, _ = f.store.Publish(
		context.Background(),
		f.group.ID,
		fixtureStateName,
		[]byte(`{"serial":1}`),
		"",
		publishActor(f),
	)
}

// assertNoPublicationRows checks that the rolled-back write left no rows.
func assertNoPublicationRows(t *testing.T, f *fixture) {
	t.Helper()

	states, err := f.app.FindAllRecords("logical_states")
	if err != nil {
		t.Fatalf("find logical states: %v", err)
	}

	if len(states) != 0 {
		t.Errorf("logical state count = %d, want 0 after rollback", len(states))
	}

	versions, err := f.app.FindAllRecords("state_versions")
	if err != nil {
		t.Fatalf("find state versions: %v", err)
	}

	if len(versions) != 0 {
		t.Errorf("state version count = %d, want 0 after rollback", len(versions))
	}
}

// assertNoVersionReference proves no version row points at fileKey.
func assertNoVersionReference(t *testing.T, f *fixture, fileKey string) {
	t.Helper()

	records, err := f.app.FindAllRecords("state_versions")
	if err != nil {
		t.Fatalf("find state versions: %v", err)
	}

	for _, record := range records {
		if record.BaseFilesPath()+"/"+record.GetString("file") == fileKey {
			t.Fatal("an orphan file is still referenced by a state_versions row")
		}
	}
}

// assertNoStateFiles proves no object exists under the state_versions prefix.
func assertNoStateFiles(t *testing.T, f *fixture) {
	t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	fsys, err := f.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}
	defer fsys.Close()

	files, err := fsys.List(collection.BaseFilesPath())
	if err != nil {
		t.Fatalf("list state version files: %v", err)
	}

	if len(files) != 0 {
		t.Errorf("state version file count = %d, want 0", len(files))
	}
}

// assertFileRemoved deletes fileKey and proves it is gone.
func assertFileRemoved(t *testing.T, fsys *filesystem.System, fileKey string) {
	t.Helper()

	if err := fsys.Delete(fileKey); err != nil {
		t.Fatalf("delete orphan file: %v", err)
	}

	exists, err := fsys.Exists(fileKey)
	if err != nil {
		t.Fatalf("check orphan file: %v", err)
	}

	if exists {
		t.Error("orphan file still exists after deletion")
	}
}

// fileKeysAfter returns the keys that appear in after but not in before.
func fileKeysAfter(t *testing.T, before, after []*blob.ListObject) []string {
	t.Helper()

	seen := make(map[string]struct{}, len(before))
	for _, object := range before {
		seen[object.Key] = struct{}{}
	}

	var added []string

	for _, object := range after {
		if _, ok := seen[object.Key]; !ok {
			added = append(added, object.Key)
		}
	}

	return added
}

// assertNoDigestInDetails proves an audit payload never carries a digest.
func assertNoDigestInDetails(t *testing.T, record *core.Record, digest string) {
	t.Helper()

	if strings.Contains(record.GetString("details"), digest) {
		t.Fatal("audit details contain the state digest")
	}
}
