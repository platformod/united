// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	fixtureGroupName    = "platform"
	fixtureRequestID    = "req-fixture-1"
	fixtureOwnerEmail   = "owner@example.test"
	fixtureOwnerPass    = "owner-password-fixture-1234567890"
	bcryptWorkMinWindow = 10 * time.Millisecond
)

// fixedClock is a state.Clock pinned to one instant.
type fixedClock struct {
	now time.Time
}

// Now returns the pinned instant.
func (c fixedClock) Now() time.Time {
	return c.now
}

// fixture is one group created through CreateGroup, plus the app that holds it.
type fixture struct {
	app          *pbtests.TestApp
	deps         *wire.Deps
	store        *store.Store
	ownerID      string
	group        store.Group
	credentialID string
	username     string
	password     string
}

// newFixture builds a harness app, seeds an owner user, and creates one group
// with its owner membership, credential, and audit event.
func newFixture(t *testing.T) *fixture {
	t.Helper()

	app, deps := integration.NewApp(t)
	owner := createUser(t, app, fixtureOwnerEmail)

	clock := fixedClock{now: time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)}
	s := store.New(app, deps.Config, deps.Logger, clock)

	group, password, err := s.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        owner.Id,
		RequestID: fixtureRequestID,
	}, fixtureGroupName)
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find fixture credential: %v", err)
	}

	return &fixture{
		app:          app,
		deps:         deps,
		store:        s,
		ownerID:      owner.Id,
		group:        group,
		credentialID: credential.Id,
		username:     credential.GetString("username"),
		password:     password,
	}
}

// createUser saves one verified user and returns its record.
func createUser(t *testing.T, app core.App, email string) *core.Record {
	t.Helper()

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(fixtureOwnerPass)
	record.Set("verified", true)

	if err := app.Save(record); err != nil {
		t.Fatalf("save fixture user: %v", err)
	}

	return record
}

func TestVerifyCredentialSuccess(t *testing.T) {
	f := newFixture(t)

	credential, err := f.store.VerifyCredential(context.Background(), f.username, f.password)
	if err != nil {
		t.Fatalf("VerifyCredential() error = %v", err)
	}

	if credential.ID != f.credentialID {
		t.Errorf("credential ID = %q, want %q", credential.ID, f.credentialID)
	}

	if credential.GroupID != f.group.ID {
		t.Errorf("credential group ID = %q, want %q", credential.GroupID, f.group.ID)
	}

	if credential.Username != f.username {
		t.Errorf("credential username = %q, want %q", credential.Username, f.username)
	}

	if !credential.Enabled {
		t.Error("credential Enabled = false, want true")
	}

	if credential.GroupStatus != "active" {
		t.Errorf("credential group status = %q, want %q", credential.GroupStatus, "active")
	}
}

func TestVerifyCredentialUnknownUser(t *testing.T) {
	f := newFixture(t)

	credential, err := f.store.VerifyCredential(context.Background(), "missing-user", f.password)
	if !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential() error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if credential != (store.Credential{}) {
		t.Errorf("VerifyCredential() returned a credential for an unknown user")
	}
}

func TestVerifyCredentialWrongPassword(t *testing.T) {
	f := newFixture(t)

	start := time.Now()
	credential, err := f.store.VerifyCredential(
		context.Background(),
		f.username,
		"definitely-the-wrong-password-1234567890",
	)
	elapsed := time.Since(start)

	if !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential() error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if credential != (store.Credential{}) {
		t.Error("VerifyCredential() returned a credential for a wrong password")
	}

	if elapsed < bcryptWorkMinWindow {
		t.Errorf("wrong-password check took %v, want at least %v of bcrypt work", elapsed, bcryptWorkMinWindow)
	}
}

func TestVerifyCredentialDisabled(t *testing.T) {
	f := newFixture(t)

	record, err := f.app.FindRecordById("terraform_credentials", f.credentialID)
	if err != nil {
		t.Fatalf("find credential: %v", err)
	}

	record.Set("enabled", false)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("disable credential: %v", err)
	}

	credential, err := f.store.VerifyCredential(context.Background(), f.username, f.password)
	if !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential() error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if credential != (store.Credential{}) {
		t.Error("VerifyCredential() returned a credential for a disabled credential")
	}
}

func TestVerifyCredentialSuspendedGroup(t *testing.T) {
	for _, status := range []string{"suspended", "pending_retirement"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)

			record, err := f.app.FindRecordById("groups", f.group.ID)
			if err != nil {
				t.Fatalf("find group: %v", err)
			}

			record.Set("status", status)

			if err := f.app.Save(record); err != nil {
				t.Fatalf("set group status: %v", err)
			}

			credential, err := f.store.VerifyCredential(context.Background(), f.username, f.password)
			if err != nil {
				t.Fatalf("VerifyCredential() error = %v, want nil", err)
			}

			if credential.GroupStatus != status {
				t.Errorf("credential group status = %q, want %q", credential.GroupStatus, status)
			}

			if !credential.Enabled {
				t.Error("credential Enabled = false, want true")
			}
		})
	}
}

func TestVerifyCredentialUnknownUserDoesBcryptWork(t *testing.T) {
	f := newFixture(t)

	start := time.Now()
	_, err := f.store.VerifyCredential(context.Background(), "missing-user", f.password)
	elapsed := time.Since(start)

	if !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential() error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if elapsed < bcryptWorkMinWindow {
		t.Errorf("unknown-user check took %v, want at least %v so it matches password checks", elapsed, bcryptWorkMinWindow)
	}
}

func TestVerifyCredentialRejectsFilterInjection(t *testing.T) {
	f := newFixture(t)

	for _, username := range []string{
		`" || 1=1`,
		f.username + `" || 1=1`,
		`" || id != ""`,
	} {
		credential, err := f.store.VerifyCredential(context.Background(), username, f.password)
		if !errors.Is(err, store.ErrInvalidCredential) {
			t.Errorf("VerifyCredential(%q) error = %v, want %v", username, err, store.ErrInvalidCredential)
		}

		if credential != (store.Credential{}) {
			t.Errorf("VerifyCredential(%q) matched a record through filter injection", username)
		}
	}

	// The real username still works, proving the injected filters did not
	// corrupt the stored record.
	if _, err := f.store.VerifyCredential(context.Background(), f.username, f.password); err != nil {
		t.Fatalf("VerifyCredential() with the real username error = %v", err)
	}
}

func TestCreateGroupFixture(t *testing.T) {
	f := newFixture(t)

	assertGroupShape(t, f)
	assertGroupKey(t, f)
	assertOwnerMembership(t, f)
	assertCredentialSecret(t, f)
	assertStoredCredential(t, f)
	assertGroupNameRules(t, f)
}

// assertGroupShape checks the fields CreateGroup returns.
func assertGroupShape(t *testing.T, f *fixture) {
	t.Helper()

	if f.group.Name != fixtureGroupName {
		t.Errorf("group name = %q, want %q", f.group.Name, fixtureGroupName)
	}

	if f.group.Status != "active" {
		t.Errorf("group status = %q, want %q", f.group.Status, "active")
	}

	if f.group.RetentionDays != 30 {
		t.Errorf("group retention days = %d, want 30", f.group.RetentionDays)
	}

	if f.group.LockLeaseDuration != "" {
		t.Errorf("group lock lease duration = %q, want empty", f.group.LockLeaseDuration)
	}

	if f.group.RetirementRequestedAt != nil {
		t.Errorf("group retirement requested at = %v, want nil", f.group.RetirementRequestedAt)
	}
}

// assertGroupKey checks the wrapped key decrypts with the master key.
func assertGroupKey(t *testing.T, f *fixture) {
	t.Helper()

	groupRecord, err := f.app.FindRecordById("groups", f.group.ID)
	if err != nil {
		t.Fatalf("find group record: %v", err)
	}

	wrapped := groupRecord.GetString("wrapped_key")
	if wrapped == "" {
		t.Fatal("group wrapped_key is empty")
	}

	groupKey, err := crypto.UnwrapGroupKey(wrapped, f.deps.Config.MasterKey)
	if err != nil {
		t.Fatalf("unwrap group key: %v", err)
	}

	if len(groupKey) != 32 {
		t.Errorf("unwrapped group key length = %d, want 32", len(groupKey))
	}
}

// assertOwnerMembership checks the creator is the group's owner.
func assertOwnerMembership(t *testing.T, f *fixture) {
	t.Helper()

	membership, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": f.group.ID, "user": f.ownerID},
	)
	if err != nil {
		t.Fatalf("find owner membership: %v", err)
	}

	if got := membership.GetString("role"); got != "owner" {
		t.Errorf("membership role = %q, want %q", got, "owner")
	}
}

// assertCredentialSecret checks the one-time secret's shape.
func assertCredentialSecret(t *testing.T, f *fixture) {
	t.Helper()

	// The secret is one-time: 32 random bytes as unpadded base64url.
	if strings.ContainsAny(f.password, "=") {
		t.Error("credential password is padded base64url, want unpadded")
	}

	decoded, err := base64.RawURLEncoding.DecodeString(f.password)
	if err != nil {
		t.Fatalf("credential password is not base64url: %v", err)
	}

	if len(decoded) != 32 {
		t.Errorf("credential password decodes to %d bytes, want 32", len(decoded))
	}

	if len(f.password) < 32 || len(f.password) > 71 {
		t.Errorf("credential password length = %d, want between 32 and 71", len(f.password))
	}
}

// assertStoredCredential checks the record is enabled and stores only a
// bcrypt hash.
func assertStoredCredential(t *testing.T, f *fixture) {
	t.Helper()

	credentialRecord, err := f.app.FindRecordById("terraform_credentials", f.credentialID)
	if err != nil {
		t.Fatalf("find credential record: %v", err)
	}

	if !credentialRecord.GetBool("enabled") {
		t.Error("credential enabled = false, want true")
	}

	if got := credentialRecord.GetString("group"); got != f.group.ID {
		t.Errorf("credential group = %q, want %q", got, f.group.ID)
	}

	hash := credentialRecord.GetString("password:hash")
	if !strings.HasPrefix(hash, "$2") || !strings.Contains(hash, "$10$") {
		t.Error("credential password hash is not bcrypt with cost 10")
	}

	// The plaintext must never be persisted. Compare the stored column, not the
	// in-memory record, so the assertion covers what reached SQLite.
	var stored string

	err = f.app.DB().
		NewQuery("SELECT password FROM terraform_credentials WHERE id = {:id}").
		Bind(dbx.Params{"id": f.credentialID}).
		Row(&stored)
	if err != nil {
		t.Fatalf("read stored credential password: %v", err)
	}

	if stored != hash {
		t.Error("stored credential password is not the bcrypt hash")
	}

	if strings.Contains(stored, f.password) {
		t.Fatal("stored credential password contains the plaintext secret")
	}
}

// assertGroupNameRules checks normalization and the duplicate guard.
func assertGroupNameRules(t *testing.T, f *fixture) {
	t.Helper()

	_, _, err := f.store.CreateGroup(context.Background(), store.Actor{
		Type: "user",
		ID:   f.ownerID,
	}, strings.ToUpper(fixtureGroupName))
	if !errors.Is(err, store.ErrGroupNameTaken) {
		t.Errorf("duplicate CreateGroup() error = %v, want %v", err, store.ErrGroupNameTaken)
	}

	_, _, err = f.store.CreateGroup(context.Background(), store.Actor{
		Type: "user",
		ID:   f.ownerID,
	}, "not a valid name")
	if !errors.Is(err, state.ErrInvalidName) {
		t.Errorf("invalid-name CreateGroup() error = %v, want %v", err, state.ErrInvalidName)
	}
}

func TestCreateGroupFixtureAudits(t *testing.T) {
	f := newFixture(t)

	records, err := f.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("audit event count = %d, want 1", len(records))
	}

	assertAuditIdentity(t, records[0], f)
	assertAuditDetails(t, records[0], f)
}

// assertAuditIdentity checks the audit event's identity columns.
func assertAuditIdentity(t *testing.T, record *core.Record, f *fixture) {
	t.Helper()

	fields := []struct {
		name string
		got  string
		want string
	}{
		{"event_type", record.GetString("event_type"), "group_created"},
		{"actor_type", record.GetString("actor_type"), "user"},
		{"actor_id", record.GetString("actor_id"), f.ownerID},
		{"subject_type", record.GetString("subject_type"), "group"},
		{"subject_id", record.GetString("subject_id"), f.group.ID},
		{"group_id", record.GetString("group_id"), f.group.ID},
		{"request_id", record.GetString("request_id"), fixtureRequestID},
	}

	for _, field := range fields {
		if field.got != field.want {
			t.Errorf("audit %s = %q, want %q", field.name, field.got, field.want)
		}
	}

	if got := record.GetInt("schema_version"); got != 1 {
		t.Errorf("audit schema_version = %d, want 1", got)
	}
}

// assertAuditDetails checks the payload names the group and username but never
// the secret.
func assertAuditDetails(t *testing.T, record *core.Record, f *fixture) {
	t.Helper()

	var details map[string]any

	raw := record.GetString("details")
	if err := json.Unmarshal([]byte(raw), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	if got, ok := details["group_name"].(string); !ok || got != fixtureGroupName {
		t.Errorf("audit details group_name = %v, want %q", details["group_name"], fixtureGroupName)
	}

	if got, ok := details["credential_username"].(string); !ok || got != f.username {
		t.Errorf("audit details credential_username = %v, want the created username", details["credential_username"])
	}

	if strings.Contains(raw, f.password) {
		t.Fatal("audit details contain the plaintext credential password")
	}
}

// TestCreateGroupFixtureUsesRandomSecrets proves two groups never share a
// username or a secret.
func TestCreateGroupFixtureUsesRandomSecrets(t *testing.T) {
	f := newFixture(t)

	_, password, err := f.store.CreateGroup(context.Background(), store.Actor{
		Type: "user",
		ID:   f.ownerID,
	}, "second-group")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	if password == f.password {
		t.Fatal("two groups received the same plaintext secret")
	}

	records, err := f.app.FindAllRecords("terraform_credentials")
	if err != nil {
		t.Fatalf("find credentials: %v", err)
	}

	if len(records) != 2 {
		t.Fatalf("credential count = %d, want 2", len(records))
	}

	if records[0].GetString("username") == records[1].GetString("username") {
		t.Fatal("two groups received the same credential username")
	}
}
