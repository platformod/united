// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const groupCreationRequestID = "req-group-creation"

// newGroupCreationApp returns an empty migrated app with no groups, the store
// bound to it, and the id of the owner user.
func newGroupCreationApp(t *testing.T) (*pbtests.TestApp, *wire.Deps, *store.Store, string) {
	t.Helper()

	app, deps := integration.NewApp(t)
	owner := createUser(t, app, "creator@example.test")

	clock := fixedClock{now: time.Date(2026, time.December, 2, 9, 0, 0, 0, time.UTC)}
	st := store.New(app, deps.Config, deps.Logger, clock)

	return app, deps, st, owner.Id
}

// createTestGroup creates one group through the store and returns it.
func createTestGroup(t *testing.T, st *store.Store, ownerID, name string) (store.Group, string) {
	t.Helper()

	group, secret, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        ownerID,
		RequestID: groupCreationRequestID,
	}, name)
	if err != nil {
		t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	return group, secret
}

// TestCreateGroupTransaction proves one call creates the group, the creator's
// owner membership, the wrapped data key, the credential, and exactly one
// group_created audit row, and that a failure rolls all of it back.
//
//nolint:cyclop,funlen // The assertions read as one linear transaction proof.
func TestCreateGroupTransaction(t *testing.T) {
	app, _, st, ownerID := newGroupCreationApp(t)

	group, secret := createTestGroup(t, st, ownerID, "transaction")

	if secret == "" {
		t.Fatal("CreateGroup() returned an empty secret")
	}

	groupRecord, err := app.FindRecordById("groups", group.ID)
	if err != nil {
		t.Fatalf("find created group: %v", err)
	}

	if got := groupRecord.GetString("name"); got != "transaction" {
		t.Errorf("group name = %q, want %q", got, "transaction")
	}

	assertGroupRecordStatus(t, groupRecord, "active", 30)

	if groupRecord.GetString("wrapped_key") == "" {
		t.Error("group wrapped_key is empty")
	}

	membership, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": group.ID, "user": ownerID},
	)
	if err != nil {
		t.Fatalf("find owner membership: %v", err)
	}

	if got := membership.GetString("role"); got != "owner" {
		t.Errorf("membership role = %q, want %q", got, "owner")
	}

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find credential: %v", err)
	}

	if !credential.GetBool("enabled") {
		t.Error("credential enabled = false, want true")
	}

	audits, err := app.FindAllRecords(
		"audit_events",
		dbx.NewExp("subject_id = {:id}", dbx.Params{"id": group.ID}),
	)
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(audits) != 1 {
		t.Fatalf("audit event count = %d, want 1", len(audits))
	}

	if got := audits[0].GetString("event_type"); got != "group_created" {
		t.Errorf("audit event type = %q, want %q", got, "group_created")
	}

	t.Run("rollback", func(t *testing.T) {
		app, _, st, ownerID := newGroupCreationApp(t)

		st.TestFailNextAudit()

		if _, _, err := st.CreateGroup(context.Background(), store.Actor{
			Type: "user",
			ID:   ownerID,
		}, "rollback"); err == nil {
			t.Fatal("CreateGroup() error = nil, want the injected audit failure")
		}

		for _, collection := range []string{
			"groups",
			"group_memberships",
			"terraform_credentials",
			"audit_events",
		} {
			records, err := app.FindAllRecords(collection)
			if err != nil {
				t.Fatalf("find %s: %v", collection, err)
			}

			if len(records) != 0 {
				t.Errorf("%s row count = %d, want 0 after rollback", collection, len(records))
			}
		}
	})
}

// TestCreateGroupAudit proves the audit row records the actor, request, group,
// and the non-secret credential username.
//
//nolint:cyclop,funlen // The field table is one linear assertion block.
func TestCreateGroupAudit(t *testing.T) {
	app, _, st, ownerID := newGroupCreationApp(t)

	group, secret := createTestGroup(t, st, ownerID, "audited")

	records, err := app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("audit event count = %d, want 1", len(records))
	}

	record := records[0]

	fields := []struct {
		name string
		got  string
		want string
	}{
		{"event_type", record.GetString("event_type"), "group_created"},
		{"actor_type", record.GetString("actor_type"), "user"},
		{"actor_id", record.GetString("actor_id"), ownerID},
		{"subject_type", record.GetString("subject_type"), "group"},
		{"subject_id", record.GetString("subject_id"), group.ID},
		{"group_id", record.GetString("group_id"), group.ID},
		{"request_id", record.GetString("request_id"), groupCreationRequestID},
	}

	for _, field := range fields {
		if field.got != field.want {
			t.Errorf("audit %s = %q, want %q", field.name, field.got, field.want)
		}
	}

	var details map[string]any

	raw := record.GetString("details")
	if err := json.Unmarshal([]byte(raw), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	if got, ok := details["group_name"].(string); !ok || got != "audited" {
		t.Errorf("audit details group_name = %v, want %q", details["group_name"], "audited")
	}

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find credential: %v", err)
	}

	if got, ok := details["credential_username"].(string); !ok || got != credential.GetString("username") {
		t.Errorf("audit details credential_username = %v, want the created username", details["credential_username"])
	}

	if strings.Contains(raw, secret) {
		t.Fatal("audit details contain the plaintext credential secret")
	}
}

// TestCreateGroupSecretNotPersisted proves the one-time secret reaches neither
// the credential row nor the audit payload in SQLite.
func TestCreateGroupSecretNotPersisted(t *testing.T) {
	app, _, st, ownerID := newGroupCreationApp(t)

	group, secret := createTestGroup(t, st, ownerID, "not-persisted")

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find credential: %v", err)
	}

	var storedPassword, storedUsername string

	err = app.DB().
		NewQuery("SELECT password, username FROM terraform_credentials WHERE id = {:id}").
		Bind(dbx.Params{"id": credential.Id}).
		Row(&storedPassword, &storedUsername)
	if err != nil {
		t.Fatalf("read raw credential row: %v", err)
	}

	storedRow := fmt.Sprintf("password=%s username=%s", storedPassword, storedUsername)
	if strings.Contains(storedRow, secret) {
		t.Fatal("raw credential row contains the plaintext secret")
	}

	if !strings.HasPrefix(storedPassword, "$2") {
		t.Error("raw credential password is not a bcrypt hash")
	}

	audits, err := app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(audits) != 1 {
		t.Fatalf("audit event count = %d, want 1", len(audits))
	}

	if strings.Contains(audits[0].GetString("details"), secret) {
		t.Fatal("raw audit details contain the plaintext secret")
	}
}

// TestCreateGroupWrappedKey proves the stored wrapped key unwraps under the
// master key and decrypts a version encrypted with the group key.
func TestCreateGroupWrappedKey(t *testing.T) {
	app, deps, st, ownerID := newGroupCreationApp(t)

	group, _ := createTestGroup(t, st, ownerID, "keyed")

	record, err := app.FindRecordById("groups", group.ID)
	if err != nil {
		t.Fatalf("find created group: %v", err)
	}

	wrapped := record.GetString("wrapped_key")
	if wrapped == "" {
		t.Fatal("group wrapped_key is empty")
	}

	groupKey, err := crypto.UnwrapGroupKey(wrapped, deps.Config.MasterKey)
	if err != nil {
		t.Fatalf("UnwrapGroupKey() error = %v", err)
	}

	if len(groupKey) != 32 {
		t.Fatalf("unwrapped group key length = %d, want 32", len(groupKey))
	}

	plaintext := []byte(`{"serial":42}`)

	ciphertext, err := crypto.EncryptState(plaintext, groupKey)
	if err != nil {
		t.Fatalf("EncryptState() error = %v", err)
	}

	decrypted, err := crypto.DecryptState(ciphertext, groupKey)
	if err != nil {
		t.Fatalf("DecryptState() error = %v", err)
	}

	if string(decrypted) != string(plaintext) {
		t.Errorf("DecryptState() = %q, want %q", decrypted, plaintext)
	}
}

// TestCreateGroupNameBounds proves the store rejects an overlong name with the
// sentinel the hook maps to 400, and still rejects malformed names.
func TestCreateGroupNameBounds(t *testing.T) {
	app, _, st, ownerID := newGroupCreationApp(t)

	longName := strings.Repeat("a", 101)

	_, _, err := st.CreateGroup(context.Background(), store.Actor{Type: "user", ID: ownerID}, longName)
	if !errors.Is(err, store.ErrInvalidGroupName) {
		t.Fatalf("CreateGroup(101 chars) error = %v, want %v", err, store.ErrInvalidGroupName)
	}

	_, _, err = st.CreateGroup(context.Background(), store.Actor{Type: "user", ID: ownerID}, "not a valid name")
	if !errors.Is(err, store.ErrInvalidGroupName) {
		t.Fatalf("CreateGroup(malformed) error = %v, want %v", err, store.ErrInvalidGroupName)
	}

	records, err := app.FindAllRecords("groups")
	if err != nil {
		t.Fatalf("find groups: %v", err)
	}

	if len(records) != 0 {
		t.Errorf("group count = %d, want 0 after rejected names", len(records))
	}
}

// assertGroupRecordStatus keeps the active/default assertions readable in
// table-driven checks.
func assertGroupRecordStatus(t *testing.T, record *core.Record, status string, retention int) {
	t.Helper()

	if got := record.GetString("status"); got != status {
		t.Errorf("group status = %q, want %q", got, status)
	}

	if got := record.GetInt("retention_days"); got != retention {
		t.Errorf("group retention days = %d, want %d", got, retention)
	}
}
