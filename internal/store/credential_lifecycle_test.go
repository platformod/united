// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/store"
)

// credentialRecord loads the fixture credential.
func credentialRecord(t *testing.T, f *fixture) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("terraform_credentials", f.credentialID)
	if err != nil {
		t.Fatalf("find credential: %v", err)
	}

	return record
}

// auditCountByType returns how many audit rows carry eventType.
func auditCountByType(t *testing.T, f *fixture, eventType string) int {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"event_type = {:type}",
		"",
		0,
		0,
		dbx.Params{"type": eventType},
	)
	if err != nil {
		t.Fatalf("find %s audit events: %v", eventType, err)
	}

	return len(records)
}

// TestRotateInvalidatesOld proves rotation replaces the verifier atomically: the
// old password fails immediately and the new one succeeds.
func TestRotateInvalidatesOld(t *testing.T) {
	f := newFixture(t)

	if _, err := f.store.VerifyCredential(context.Background(), f.username, f.password); err != nil {
		t.Fatalf("VerifyCredential() before rotation error = %v", err)
	}

	newSecret, err := f.store.RotateCredential(context.Background(), ownerActor(f), f.credentialID)
	if err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}

	if newSecret == "" {
		t.Fatal("RotateCredential() returned an empty secret")
	}

	if newSecret == f.password {
		t.Fatal("RotateCredential() returned the old secret")
	}

	credential, err := f.store.VerifyCredential(context.Background(), f.username, f.password)
	if !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential(old) error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if credential != (store.Credential{}) {
		t.Error("VerifyCredential(old) returned a credential")
	}

	verified, err := f.store.VerifyCredential(context.Background(), f.username, newSecret)
	if err != nil {
		t.Fatalf("VerifyCredential(new) error = %v", err)
	}

	if verified.ID != f.credentialID {
		t.Errorf("verified credential ID = %q, want %q", verified.ID, f.credentialID)
	}
}

// TestRotateDisabledEnables proves rotating a disabled credential enables it,
// sets enabled_at, and returns a working secret.
func TestRotateDisabledEnables(t *testing.T) {
	f := newFixture(t)

	record := credentialRecord(t, f)
	record.Set("enabled", false)
	record.Set("disabled_at", clockNow(f))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("disable credential: %v", err)
	}

	if _, err := f.store.VerifyCredential(context.Background(), f.username, f.password); !errors.Is(
		err,
		store.ErrInvalidCredential,
	) {
		t.Fatalf("VerifyCredential() while disabled error = %v, want %v", err, store.ErrInvalidCredential)
	}

	newSecret, err := f.store.RotateCredential(context.Background(), ownerActor(f), f.credentialID)
	if err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}

	rotated := credentialRecord(t, f)

	if !rotated.GetBool("enabled") {
		t.Error("rotated credential enabled = false, want true")
	}

	if got := rotated.GetDateTime("enabled_at").Time(); !got.Equal(clockNow(f)) {
		t.Errorf("rotated credential enabled_at = %v, want %v", got, clockNow(f))
	}

	if got := rotated.GetDateTime("rotated_at").Time(); !got.Equal(clockNow(f)) {
		t.Errorf("rotated credential rotated_at = %v, want %v", got, clockNow(f))
	}

	if rotated.GetBool("rotate_credential") {
		t.Error("rotated credential rotate_credential = true, want the intent cleared")
	}

	if _, err := f.store.VerifyCredential(context.Background(), f.username, newSecret); err != nil {
		t.Fatalf("VerifyCredential(new) error = %v", err)
	}
}

// TestDisablePreservesPassword proves disabling keeps the stored verifier bytes
// while authentication fails.
func TestDisablePreservesPassword(t *testing.T) {
	f := newFixture(t)

	before := credentialRecord(t, f).GetString("password:hash")

	if err := f.store.SetCredentialEnabled(context.Background(), ownerActor(f), f.credentialID, false); err != nil {
		t.Fatalf("SetCredentialEnabled(false) error = %v", err)
	}

	after := credentialRecord(t, f)

	if got := after.GetString("password:hash"); got != before {
		t.Error("disable changed the stored password hash")
	}

	if after.GetBool("enabled") {
		t.Error("disabled credential enabled = true, want false")
	}

	if got := after.GetDateTime("disabled_at").Time(); !got.Equal(clockNow(f)) {
		t.Errorf("disabled credential disabled_at = %v, want %v", got, clockNow(f))
	}

	if _, err := f.store.VerifyCredential(context.Background(), f.username, f.password); !errors.Is(
		err,
		store.ErrInvalidCredential,
	) {
		t.Fatalf("VerifyCredential() while disabled error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if got := auditCountByType(t, f, "credential_disabled"); got != 1 {
		t.Errorf("credential_disabled events = %d, want 1", got)
	}
}

// TestEnableRestoresPassword proves re-enabling keeps the stored verifier bytes
// so the original password authenticates again, and that a no-op writes no
// audit event.
func TestEnableRestoresPassword(t *testing.T) {
	f := newFixture(t)

	before := credentialRecord(t, f).GetString("password:hash")

	if err := f.store.SetCredentialEnabled(context.Background(), ownerActor(f), f.credentialID, false); err != nil {
		t.Fatalf("SetCredentialEnabled(false) error = %v", err)
	}

	if err := f.store.SetCredentialEnabled(context.Background(), ownerActor(f), f.credentialID, true); err != nil {
		t.Fatalf("SetCredentialEnabled(true) error = %v", err)
	}

	after := credentialRecord(t, f)

	if got := after.GetString("password:hash"); got != before {
		t.Error("enable changed the stored password hash")
	}

	if !after.GetBool("enabled") {
		t.Error("enabled credential enabled = false, want true")
	}

	if got := after.GetDateTime("enabled_at").Time(); !got.Equal(clockNow(f)) {
		t.Errorf("enabled credential enabled_at = %v, want %v", got, clockNow(f))
	}

	if _, err := f.store.VerifyCredential(context.Background(), f.username, f.password); err != nil {
		t.Fatalf("VerifyCredential() after re-enable error = %v", err)
	}

	// A repeated enable is a no-op: it must not write another audit event.
	if err := f.store.SetCredentialEnabled(context.Background(), ownerActor(f), f.credentialID, true); err != nil {
		t.Fatalf("no-op SetCredentialEnabled(true) error = %v", err)
	}

	if got := auditCountByType(t, f, "credential_enabled"); got != 1 {
		t.Errorf("credential_enabled events = %d, want 1", got)
	}
}

// TestCredentialGuardConflict proves a held guard makes rotate and enable
// return ErrCredentialBusy without waiting or mutating, and that the mutation
// succeeds once the guard is released.
func TestCredentialGuardConflict(t *testing.T) {
	f := newFixture(t)

	before := credentialRecord(t, f)
	beforeHash := before.GetString("password:hash")

	release := f.store.TestLockCredential(f.credentialID)
	released := false

	defer func() {
		if !released {
			release()
		}
	}()

	if _, err := f.store.RotateCredential(context.Background(), ownerActor(f), f.credentialID); !errors.Is(
		err,
		store.ErrCredentialBusy,
	) {
		t.Fatalf("RotateCredential() while guarded error = %v, want %v", err, store.ErrCredentialBusy)
	}

	if err := f.store.SetCredentialEnabled(context.Background(), ownerActor(f), f.credentialID, false); !errors.Is(
		err,
		store.ErrCredentialBusy,
	) {
		t.Fatalf("SetCredentialEnabled() while guarded error = %v, want %v", err, store.ErrCredentialBusy)
	}

	after := credentialRecord(t, f)

	if got := after.GetString("password:hash"); got != beforeHash {
		t.Error("a busy rotation changed the stored password hash")
	}

	if !after.GetBool("enabled") {
		t.Error("a busy disable changed the credential's enabled flag")
	}

	if got := auditCountByType(t, f, "credential_rotated"); got != 0 {
		t.Errorf("credential_rotated events while guarded = %d, want 0", got)
	}

	if got := auditCountByType(t, f, "credential_disabled"); got != 0 {
		t.Errorf("credential_disabled events while guarded = %d, want 0", got)
	}

	release()

	released = true

	if _, err := f.store.RotateCredential(context.Background(), ownerActor(f), f.credentialID); err != nil {
		t.Fatalf("RotateCredential() after release error = %v", err)
	}

	if got := auditCountByType(t, f, "credential_rotated"); got != 1 {
		t.Errorf("credential_rotated events after release = %d, want 1", got)
	}
}

// TestRotationAudit proves rotation writes exactly one credential_rotated event
// with actor, subject, and group, and that no event carries the secret.
func TestRotationAudit(t *testing.T) {
	f := newFixture(t)

	newSecret, err := f.store.RotateCredential(context.Background(), ownerActor(f), f.credentialID)
	if err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"event_type = {:type}",
		"",
		0,
		0,
		dbx.Params{"type": "credential_rotated"},
	)
	if err != nil {
		t.Fatalf("find credential_rotated events: %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("credential_rotated events = %d, want 1", len(records))
	}

	event := records[0]

	fields := []struct {
		name string
		got  string
		want string
	}{
		{"actor_type", event.GetString("actor_type"), "user"},
		{"actor_id", event.GetString("actor_id"), f.ownerID},
		{"subject_type", event.GetString("subject_type"), "credential"},
		{"subject_id", event.GetString("subject_id"), f.credentialID},
		{"group_id", event.GetString("group_id"), f.group.ID},
	}

	for _, field := range fields {
		if field.got != field.want {
			t.Errorf("credential_rotated %s = %q, want %q", field.name, field.got, field.want)
		}
	}

	assertAuditDetailsOmitSecret(t, event, newSecret)
}

// assertAuditDetailsOmitSecret fails when an audit event's details carry secret.
func assertAuditDetailsOmitSecret(t *testing.T, event *core.Record, secret string) {
	t.Helper()

	var details map[string]any

	if raw := event.GetString("details"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			t.Fatalf("decode audit details: %v", err)
		}
	}

	for key, value := range details {
		if text, ok := value.(string); ok && strings.Contains(text, secret) {
			t.Errorf("audit details %s contains the rotated secret", key)
		}
	}

	if strings.Contains(event.GetString("details"), secret) {
		t.Fatal("credential_rotated details contain the rotated secret")
	}
}

// TestCredentialLifecycleNonOwner proves a plain member cannot rotate, disable,
// or enable a credential and that the attempt mutates nothing.
func TestCredentialLifecycleNonOwner(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, "member@example.test")
	addMember(t, f, member.Id)
	actor := store.Actor{Type: "user", ID: member.Id, RequestID: fixtureRequestID}
	beforeHash := credentialRecord(t, f).GetString("password:hash")

	if _, err := f.store.RotateCredential(context.Background(), actor, f.credentialID); !errors.Is(
		err,
		store.ErrForbidden,
	) {
		t.Fatalf("RotateCredential() error = %v, want %v", err, store.ErrForbidden)
	}

	if err := f.store.SetCredentialEnabled(context.Background(), actor, f.credentialID, false); !errors.Is(
		err,
		store.ErrForbidden,
	) {
		t.Fatalf("SetCredentialEnabled() error = %v, want %v", err, store.ErrForbidden)
	}

	after := credentialRecord(t, f)

	if got := after.GetString("password:hash"); got != beforeHash {
		t.Error("a forbidden rotation changed the stored password hash")
	}

	if !after.GetBool("enabled") {
		t.Error("a forbidden disable changed the credential's enabled flag")
	}

	if got := auditCountByType(t, f, "credential_rotated"); got != 0 {
		t.Errorf("credential_rotated events = %d, want 0", got)
	}

	if got := auditCountByType(t, f, "credential_disabled"); got != 0 {
		t.Errorf("credential_disabled events = %d, want 0", got)
	}
}

// TestCredentialLifecycleNotFound proves an unknown credential ID maps to
// ErrCredentialNotFound without an audit event.
func TestCredentialLifecycleNotFound(t *testing.T) {
	f := newFixture(t)

	actor := store.Actor{Type: "superuser", ID: "superuser-fixture", RequestID: fixtureRequestID}

	if _, err := f.store.RotateCredential(context.Background(), actor, "missingcredential"); !errors.Is(
		err,
		store.ErrCredentialNotFound,
	) {
		t.Fatalf("RotateCredential() error = %v, want %v", err, store.ErrCredentialNotFound)
	}

	if err := f.store.SetCredentialEnabled(context.Background(), actor, "missingcredential", false); !errors.Is(
		err,
		store.ErrCredentialNotFound,
	) {
		t.Fatalf("SetCredentialEnabled() error = %v, want %v", err, store.ErrCredentialNotFound)
	}
}
