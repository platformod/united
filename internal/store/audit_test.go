// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/tests/integration"
)

const (
	auditOwnerEmail     = "audit-owner@example.test"
	auditMemberEmail    = "audit-member@example.test"
	auditSuperuserEmail = "audit-superuser@example.test"
	auditRequestID      = "req-audit-catalog"
)

// auditCatalogEventTypes is the binding catalog from #420 and the plan. It is
// repeated here so the test fails when the implementation drops or renames a
// type instead of trusting the implementation's own table.
var auditCatalogEventTypes = []string{
	"group_created",
	"group_suspended",
	"group_reactivated",
	"group_retirement_requested",
	"group_retirement_cancelled",
	"group_retention_changed",
	"group_lease_override_changed",
	"invitation_created",
	"invitation_accepted",
	"invitation_revoked",
	"membership_removed",
	"membership_role_changed",
	"credential_rotated",
	"credential_disabled",
	"credential_enabled",
	"logical_state_created",
	"state_version_published",
	"state_tombstoned",
	"state_restored",
	"state_restoration_target_removed",
	"group_purged",
	"master_key_rekeyed",
	"group_key_repaired",
	"owner_recovered",
	"user_deactivated",
	"user_reactivated",
	"user_password_changed",
	"user_verified_changed",
	"user_mfa_changed",
	"user_deleted",
}

// auditCatalogSampleDetails is one valid details payload per event type. A nil
// value means the event carries no details.
var auditCatalogSampleDetails = map[string]map[string]any{
	"group_created": {"group_name": "platform", "credential_username": "tf-abc123"},
	"group_suspended": {
		"from": "active",
		"to":   "suspended",
	},
	"group_reactivated": {
		"from": "suspended",
		"to":   "active",
	},
	"group_retirement_requested": {"from": "active", "retention_days": 30},
	"group_retirement_cancelled": {"from_status": "pending_retirement", "to": "active"},
	"group_retention_changed":    {"from": 30, "to": 10},
	"group_lease_override_changed": {
		"from": "",
		"to":   "10m",
	},
	"invitation_created":      {"user_id": "user-1"},
	"invitation_accepted":     nil,
	"invitation_revoked":      nil,
	"membership_removed":      {"user_id": "user-1"},
	"membership_role_changed": {"from": "member", "to": "owner"},
	"credential_rotated":      nil,
	"credential_disabled":     nil,
	"credential_enabled":      nil,
	"logical_state_created":   {"state_name": "prod"},
	"state_version_published": {"version_id": "version-1", "plaintext_bytes": 42},
	"state_tombstoned":        {"state_name": "prod"},
	"state_restored":          {"state_name": "prod"},
	"state_restoration_target_removed": {
		"state_name": "prod",
		"version_id": "version-1",
	},
	"group_purged":          {"credential_username": "tf-abc123"},
	"master_key_rekeyed":    {"from_generation": 1, "to_generation": 2, "host": "united-1"},
	"group_key_repaired":    {"host": "united-1"},
	"owner_recovered":       {"user_id": "user-1"},
	"user_deactivated":      nil,
	"user_reactivated":      nil,
	"user_password_changed": nil,
	"user_verified_changed": {"from": true, "to": false},
	"user_mfa_changed":      nil,
	"user_deleted":          nil,
}

// auditProducerEventTypes is every event type a producer in this slice writes.
var auditProducerEventTypes = []string{
	"group_created",
	"group_suspended",
	"group_reactivated",
	"group_retirement_requested",
	"group_retirement_cancelled",
	"group_retention_changed",
	"group_lease_override_changed",
	"invitation_created",
	"invitation_accepted",
	"invitation_revoked",
	"membership_role_changed",
	"membership_removed",
	"credential_rotated",
	"credential_disabled",
	"credential_enabled",
	"logical_state_created",
	"state_version_published",
	"state_tombstoned",
	"state_restored",
	"user_verified_changed",
}

// TestAuditCatalogComplete proves the catalog contains every #420 event type
// with a schema_version 1 validator, and that every current producer writes a
// catalogued type with valid details and an actor/subject.
//
//nolint:cyclop,funlen,gocognit // The catalog table and the producer sweep read as one proof.
func TestAuditCatalogComplete(t *testing.T) {
	got := store.AuditEventTypesForTest()
	slices.Sort(got)

	want := slices.Clone(auditCatalogEventTypes)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Fatalf("audit catalog = %v, want %v", got, want)
	}

	if version := store.AuditSchemaVersionForTest(); version != 1 {
		t.Fatalf("audit schema version = %d, want 1", version)
	}

	for _, eventType := range auditCatalogEventTypes {
		if err := store.ValidateAuditDetailsForTest(eventType, auditCatalogSampleDetails[eventType]); err != nil {
			t.Errorf("catalogued details for %q error = %v, want nil", eventType, err)
		}
	}

	assertEveryCatalogTypeStores(t)

	f := newAuditProducerFixture(t)
	exerciseAuditProducers(t, f)

	records, err := f.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	seen := make(map[string]bool, len(records))

	var (
		reservedLineages int
		writtenLineages  int
		removedUsers     int
		removedSelf      int
	)

	for _, record := range records {
		eventType := record.GetString("event_type")
		seen[eventType] = true

		if gotVersion := record.GetInt("schema_version"); gotVersion != 1 {
			t.Errorf("%s schema_version = %d, want 1", eventType, gotVersion)
		}

		for _, field := range []string{"actor_type", "actor_id", "subject_type", "subject_id", "request_id"} {
			if record.GetString(field) == "" {
				t.Errorf("%s %s is empty", eventType, field)
			}
		}

		details := decodeAuditDetails(t, record)
		if err := store.ValidateAuditDetailsForTest(eventType, details); err != nil {
			t.Errorf("%s producer details error = %v", eventType, err)
		}

		if eventType == "logical_state_created" {
			if _, ok := details["state_name"]; ok {
				reservedLineages++
			}

			if _, ok := details["version_id"]; ok {
				writtenLineages++
			}
		}

		if eventType == "membership_removed" {
			if _, ok := details["self"]; ok {
				removedSelf++
			}

			if _, ok := details["user_id"]; ok {
				removedUsers++
			}
		}
	}

	if reservedLineages != 1 || writtenLineages != 1 {
		t.Errorf(
			"logical_state_created shapes = %d reserved, %d written, want 1 each",
			reservedLineages,
			writtenLineages,
		)
	}

	if removedUsers != 1 || removedSelf != 1 {
		t.Errorf(
			"membership_removed shapes = %d user_id, %d self, want 1 each",
			removedUsers,
			removedSelf,
		)
	}

	for _, eventType := range auditProducerEventTypes {
		if !seen[eventType] {
			t.Errorf("no producer wrote a %q audit event", eventType)
		}
	}
}

// TestAuditDetailsValidated proves the writer rejects an unknown event type,
// an unknown key, a missing required key, a wrong value type, and both
// membership_removed shapes at once without writing a row, and that the two
// logical_state_created shapes are accepted.
//
//nolint:funlen // The rejection table and the accepted shapes read as one proof.
func TestAuditDetailsValidated(t *testing.T) {
	app, _ := integration.NewApp(t)

	count := func() int {
		t.Helper()

		total, err := app.CountRecords("audit_events")
		if err != nil {
			t.Fatalf("count audit events: %v", err)
		}

		return int(total)
	}

	rejected := []struct {
		name      string
		eventType string
		details   map[string]any
		want      error
	}{
		{
			name:      "unknown event type",
			eventType: "not_catalogued",
			details:   map[string]any{},
			want:      store.ErrUnknownAuditEvent,
		},
		{
			name:      "unknown detail key",
			eventType: "group_created",
			details: map[string]any{
				"group_name":          "platform",
				"credential_username": "tf-abc123",
				"password":            "secret",
			},
			want: store.ErrInvalidAuditDetails,
		},
		{
			name:      "missing required key",
			eventType: "group_created",
			details:   map[string]any{"group_name": "platform"},
			want:      store.ErrInvalidAuditDetails,
		},
		{
			name:      "wrong value type",
			eventType: "group_created",
			details: map[string]any{
				"group_name":          42,
				"credential_username": "tf-abc123",
			},
			want: store.ErrInvalidAuditDetails,
		},
		{
			name:      "both membership_removed shapes",
			eventType: "membership_removed",
			details:   map[string]any{"user_id": "user-1", "self": true},
			want:      store.ErrInvalidAuditDetails,
		},
	}

	for _, test := range rejected {
		t.Run(test.name, func(t *testing.T) {
			before := count()

			err := store.WriteAuditForTest(app, test.eventType, test.details)
			if !errors.Is(err, test.want) {
				t.Fatalf("WriteAuditForTest() error = %v, want %v", err, test.want)
			}

			if after := count(); after != before {
				t.Errorf("audit rows = %d, want the unchanged %d", after, before)
			}
		})
	}

	accepted := []struct {
		name    string
		details map[string]any
	}{
		{name: "lock-reserved lineage", details: map[string]any{"state_name": "prod"}},
		{
			name:    "first write",
			details: map[string]any{"version_id": "version-1", "plaintext_bytes": 42},
		},
	}

	for _, test := range accepted {
		t.Run(test.name, func(t *testing.T) {
			if err := store.WriteAuditForTest(app, "logical_state_created", test.details); err != nil {
				t.Fatalf("WriteAuditForTest() error = %v, want nil", err)
			}
		})
	}

	if total := count(); total != len(accepted) {
		t.Errorf("audit rows = %d, want %d", total, len(accepted))
	}
}

// TestAuditAppendOnly proves no non-superuser principal can update or delete an
// audit row through the REST API and leaves the row unchanged. A superuser can
// change or delete it: append-only is a United code property, not a rule
// against a trusted operator (ADR 0002).
//
//nolint:funlen // Each principal needs its own app because one app serves one scenario.
func TestAuditAppendOnly(t *testing.T) {
	forbidden := []string{`"status":403`}

	t.Run("member update is forbidden", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             auditViewURL(f),
			Headers:         f.memberHeaders(),
			Body:            strings.NewReader(`{"group_id":"edited"}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: forbidden,
		})

		assertAuditGroupID(t, f, f.groupID)
	})

	t.Run("member delete is forbidden", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodDelete,
			URL:             auditViewURL(f),
			Headers:         f.memberHeaders(),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: forbidden,
		})

		assertAuditGroupID(t, f, f.groupID)
	})

	t.Run("owner update is forbidden", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             auditViewURL(f),
			Headers:         f.ownerHeaders(),
			Body:            strings.NewReader(`{"group_id":"edited"}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: forbidden,
		})

		assertAuditGroupID(t, f, f.groupID)
	})

	t.Run("owner delete is forbidden", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodDelete,
			URL:             auditViewURL(f),
			Headers:         f.ownerHeaders(),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: forbidden,
		})

		assertAuditGroupID(t, f, f.groupID)
	})

	t.Run("superuser update succeeds", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             auditViewURL(f),
			Headers:         f.superuserHeaders(),
			Body:            strings.NewReader(`{"group_id":"edited"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"group_id":"edited"`},
		})

		assertAuditGroupID(t, f, "edited")
	})

	t.Run("superuser delete succeeds", func(t *testing.T) {
		f := newAuditHTTPFixture(t)

		auditRunScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodDelete,
			URL:             auditViewURL(f),
			Headers:         f.superuserHeaders(),
			ExpectedStatus:  http.StatusNoContent,
			ExpectedContent: []string{},
		})

		if _, err := f.app.FindRecordById("audit_events", f.eventID); err == nil {
			t.Fatal("audit row still exists after a superuser delete")
		}
	})
}

// TestAuditSuperuserOnly proves only a superuser can list or view audit rows.
// Anonymous, member, and owner principals get PocketBase's framework denial.
//
//nolint:funlen // The principal and method matrix reads as one table.
func TestAuditSuperuserOnly(t *testing.T) {
	listURL := "/api/collections/audit_events/records"

	cases := []struct {
		name    string
		view    bool
		headers func(*auditHTTPFixture) map[string]string
		status  int
		content func(*auditHTTPFixture) []string
	}{
		{
			name:   "anonymous list",
			status: http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:   "anonymous view",
			view:   true,
			status: http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:    "member list",
			headers: (*auditHTTPFixture).memberHeaders,
			status:  http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:    "member view",
			view:    true,
			headers: (*auditHTTPFixture).memberHeaders,
			status:  http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:    "owner list",
			headers: (*auditHTTPFixture).ownerHeaders,
			status:  http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:    "owner view",
			view:    true,
			headers: (*auditHTTPFixture).ownerHeaders,
			status:  http.StatusForbidden,
			content: func(*auditHTTPFixture) []string {
				return []string{`"status":403`}
			},
		},
		{
			name:    "superuser list",
			headers: (*auditHTTPFixture).superuserHeaders,
			status:  http.StatusOK,
			content: func(*auditHTTPFixture) []string {
				return []string{`"event_type":"group_created"`}
			},
		},
		{
			name:    "superuser view",
			view:    true,
			headers: (*auditHTTPFixture).superuserHeaders,
			status:  http.StatusOK,
			content: func(f *auditHTTPFixture) []string {
				return []string{`"id":"` + f.eventID + `"`}
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newAuditHTTPFixture(t)

			url := listURL
			if test.view {
				url = auditViewURL(f)
			}

			var headers map[string]string
			if test.headers != nil {
				headers = test.headers(f)
			}

			auditRunScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodGet,
				URL:             url,
				Headers:         headers,
				ExpectedStatus:  test.status,
				ExpectedContent: test.content(f),
			})
		})
	}
}

// assertEveryCatalogTypeStores writes one row for every catalogued event type
// and checks the shared envelope fields.
func assertEveryCatalogTypeStores(t *testing.T) {
	t.Helper()

	app, _ := integration.NewApp(t)

	for _, eventType := range auditCatalogEventTypes {
		if err := store.WriteAuditForTest(app, eventType, auditCatalogSampleDetails[eventType]); err != nil {
			t.Fatalf("WriteAuditForTest(%q) error = %v", eventType, err)
		}
	}

	rows, err := app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(rows) != len(auditCatalogEventTypes) {
		t.Fatalf("audit rows = %d, want %d", len(rows), len(auditCatalogEventTypes))
	}

	for _, row := range rows {
		if got := row.GetInt("schema_version"); got != 1 {
			t.Errorf("%s schema_version = %d, want 1", row.GetString("event_type"), got)
		}

		for _, field := range []string{"actor_type", "actor_id", "subject_type", "subject_id", "request_id"} {
			if row.GetString(field) == "" {
				t.Errorf("%s %s is empty", row.GetString("event_type"), field)
			}
		}
	}
}

// auditProducerFixture is one active group with every membership and credential
// a producer needs.
type auditProducerFixture struct {
	app          *pbtests.TestApp
	store        *store.Store
	group        store.Group
	ownerID      string
	inviteeID    string
	inviteeMail  string
	leaverID     string
	revokedID    string
	credentialID string
}

// newAuditProducerFixture builds the fixture without writing any audit row that
// the sweep does not produce through the public store methods.
func newAuditProducerFixture(t *testing.T) *auditProducerFixture {
	t.Helper()

	app, deps := integration.NewApp(t)

	owner := createUser(t, app, auditOwnerEmail)
	invitee := createUser(t, app, "audit-invitee@example.test")
	revoked := createUser(t, app, "audit-revoked@example.test")
	leaver := createUser(t, app, "audit-leaver@example.test")

	st := store.New(app, deps.Config, deps.Logger, fixedClock{
		now: time.Date(2026, time.December, 3, 9, 0, 0, 0, time.UTC),
	})

	group, _, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        owner.Id,
		RequestID: auditRequestID,
	}, "audited")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	addAuditMembership(t, app, group.ID, leaver.Id)

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find fixture credential: %v", err)
	}

	return &auditProducerFixture{
		app:          app,
		store:        st,
		group:        group,
		ownerID:      owner.Id,
		inviteeID:    invitee.Id,
		inviteeMail:  invitee.Email(),
		leaverID:     leaver.Id,
		revokedID:    revoked.Id,
		credentialID: credential.Id,
	}
}

// exerciseAuditProducers drives every producer in this slice once.
//
//nolint:cyclop,funlen // The producer sweep reads as one linear list.
func exerciseAuditProducers(t *testing.T, f *auditProducerFixture) {
	t.Helper()

	ctx := context.Background()
	owner := store.Actor{Type: "user", ID: f.ownerID, RequestID: auditRequestID}
	superuser := store.Actor{Type: "superuser", ID: "superuser-audit", RequestID: auditRequestID}
	leaver := store.Actor{Type: "user", ID: f.leaverID, RequestID: auditRequestID}

	if err := f.store.SuspendGroup(ctx, superuser, f.group.ID); err != nil {
		t.Fatalf("SuspendGroup() error = %v", err)
	}

	if err := f.store.ReactivateGroup(ctx, superuser, f.group.ID); err != nil {
		t.Fatalf("ReactivateGroup() error = %v", err)
	}

	if err := f.store.RequestRetirement(ctx, owner, f.group.ID, true); err != nil {
		t.Fatalf("RequestRetirement() error = %v", err)
	}

	if err := f.store.CancelRetirement(ctx, owner, f.group.ID); err != nil {
		t.Fatalf("CancelRetirement() error = %v", err)
	}

	if err := f.store.SetRetentionDays(ctx, owner, f.group.ID, 10); err != nil {
		t.Fatalf("SetRetentionDays() error = %v", err)
	}

	if err := f.store.SetLeaseOverride(ctx, owner, f.group.ID, "10m"); err != nil {
		t.Fatalf("SetLeaseOverride() error = %v", err)
	}

	if err := f.store.SetUserVerified(ctx, superuser, f.leaverID, false); err != nil {
		t.Fatalf("SetUserVerified() error = %v", err)
	}

	invitation, err := f.store.Invite(ctx, owner, f.group.ID, f.inviteeID)
	if err != nil {
		t.Fatalf("Invite() error = %v", err)
	}

	if _, err := f.store.AcceptInvitation(ctx, store.Actor{
		Type:      "user",
		ID:        f.inviteeID,
		RequestID: auditRequestID,
	}, invitation.ID); err != nil {
		t.Fatalf("AcceptInvitation() error = %v", err)
	}

	revoked, err := f.store.Invite(ctx, owner, f.group.ID, f.revokedID)
	if err != nil {
		t.Fatalf("Invite() error = %v", err)
	}

	if err := f.store.RevokeInvitation(ctx, owner, revoked.ID); err != nil {
		t.Fatalf("RevokeInvitation() error = %v", err)
	}

	membership := auditMembership(t, f.app, f.group.ID, f.inviteeID)

	if err := f.store.SetMemberRole(ctx, owner, membership.Id, "owner"); err != nil {
		t.Fatalf("SetMemberRole(owner) error = %v", err)
	}

	if err := f.store.SetMemberRole(ctx, owner, membership.Id, "member"); err != nil {
		t.Fatalf("SetMemberRole(member) error = %v", err)
	}

	if err := f.store.RemoveMember(ctx, owner, membership.Id); err != nil {
		t.Fatalf("RemoveMember() error = %v", err)
	}

	if err := f.store.LeaveGroup(ctx, leaver, f.group.ID); err != nil {
		t.Fatalf("LeaveGroup() error = %v", err)
	}

	if _, err := f.store.RotateCredential(ctx, owner, f.credentialID); err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}

	if err := f.store.SetCredentialEnabled(ctx, owner, f.credentialID, false); err != nil {
		t.Fatalf("SetCredentialEnabled(false) error = %v", err)
	}

	if err := f.store.SetCredentialEnabled(ctx, owner, f.credentialID, true); err != nil {
		t.Fatalf("SetCredentialEnabled(true) error = %v", err)
	}

	if _, err := f.store.Publish(ctx, f.group.ID, "audited", []byte(`{"serial":1}`), "", owner); err != nil {
		t.Fatalf("Publish(first) error = %v", err)
	}

	if _, err := f.store.Publish(ctx, f.group.ID, "audited", []byte(`{"serial":2}`), "", owner); err != nil {
		t.Fatalf("Publish(second) error = %v", err)
	}

	if _, _, err := f.store.AcquireLock(ctx, f.group.ID, "reserved", lockRequest("audit-lock"), owner); err != nil {
		t.Fatalf("AcquireLock() error = %v", err)
	}

	if err := f.store.Tombstone(ctx, f.group.ID, "audited", "", owner); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	state := auditStateRecord(t, f.app, f.group.ID, "audited")

	if err := f.store.RestoreState(ctx, owner, state.Id); err != nil {
		t.Fatalf("RestoreState() error = %v", err)
	}
}

// auditHTTPFixture is a served-ready app with one audit row, an owner, a
// member, and a superuser.
type auditHTTPFixture struct {
	app            *pbtests.TestApp
	eventID        string
	groupID        string
	ownerToken     string
	memberToken    string
	superuserToken string
}

// newAuditHTTPFixture seeds the key sentinel, creates one group through the
// store, and mints a token for each principal.
func newAuditHTTPFixture(t *testing.T) *auditHTTPFixture {
	t.Helper()

	app, deps := integration.NewApp(t)
	seedAuditSentinel(t, app, deps.Config)

	owner := createUser(t, app, auditOwnerEmail)
	member := createUser(t, app, auditMemberEmail)

	st := store.New(app, deps.Config, deps.Logger, fixedClock{
		now: time.Date(2026, time.December, 4, 9, 0, 0, 0, time.UTC),
	})

	group, _, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        owner.Id,
		RequestID: auditRequestID,
	}, "audit-http")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	addAuditMembership(t, app, group.ID, member.Id)

	event, err := app.FindFirstRecordByFilter(
		"audit_events",
		"event_type = 'group_created'",
	)
	if err != nil {
		t.Fatalf("find group_created audit row: %v", err)
	}

	superuser := createAuditSuperuser(t, app)

	return &auditHTTPFixture{
		app:            app,
		eventID:        event.Id,
		groupID:        group.ID,
		ownerToken:     auditToken(t, owner),
		memberToken:    auditToken(t, member),
		superuserToken: auditToken(t, superuser),
	}
}

// auditViewURL returns the fixture's audit-record view URL.
func auditViewURL(f *auditHTTPFixture) string {
	return "/api/collections/audit_events/records/" + f.eventID
}

// ownerHeaders returns the fixture owner's raw bearer header.
func (f *auditHTTPFixture) ownerHeaders() map[string]string {
	return map[string]string{"Authorization": f.ownerToken}
}

// memberHeaders returns the fixture member's raw bearer header.
func (f *auditHTTPFixture) memberHeaders() map[string]string {
	return map[string]string{"Authorization": f.memberToken}
}

// superuserHeaders returns the fixture superuser's raw bearer header.
func (f *auditHTTPFixture) superuserHeaders() map[string]string {
	return map[string]string{"Authorization": f.superuserToken}
}

// auditRunScenario runs one response-only scenario against the fixture app.
func auditRunScenario(t *testing.T, f *auditHTTPFixture, scenario pbtests.ApiScenario) {
	t.Helper()

	scenario.TestAppFactory = func(testing.TB) *pbtests.TestApp { return f.app }
	scenario.DisableTestAppCleanup = true
	scenario.Test(t)
}

// seedAuditSentinel writes the sentinel the serve key gate expects.
func seedAuditSentinel(t *testing.T, app core.App, cfg *config.Config) {
	t.Helper()

	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("find system_settings record: %v", err)
	}

	sentinel, err := crypto.NewSentinel(cfg.MasterKey)
	if err != nil {
		t.Fatalf("build key sentinel: %v", err)
	}

	settings.Set("master_key_generation", cfg.MasterKeyGeneration)
	settings.Set("key_sentinel", sentinel)

	if err := app.Save(settings); err != nil {
		t.Fatalf("save key sentinel: %v", err)
	}
}

// createAuditSuperuser saves one _superusers record.
func createAuditSuperuser(t *testing.T, app core.App) *core.Record {
	t.Helper()

	superusers, err := app.FindCollectionByNameOrId("_superusers")
	if err != nil {
		t.Fatalf("find _superusers collection: %v", err)
	}

	record := core.NewRecord(superusers)
	record.SetEmail(auditSuperuserEmail)
	record.SetPassword("audit-superuser-password-fixture-123")

	if err := app.Save(record); err != nil {
		t.Fatalf("save audit superuser: %v", err)
	}

	return record
}

// auditToken returns the record's raw auth token.
func auditToken(t *testing.T, record *core.Record) string {
	t.Helper()

	token, err := record.NewAuthToken()
	if err != nil {
		t.Fatalf("build auth token: %v", err)
	}

	return token
}

// addAuditMembership adds one plain member membership directly.
func addAuditMembership(t *testing.T, app core.App, groupID, userID string) {
	t.Helper()

	collection, err := app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		t.Fatalf("find group_memberships collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("user", userID)
	record.Set("role", "member")

	if err := app.Save(record); err != nil {
		t.Fatalf("save membership: %v", err)
	}
}

// auditMembership loads one group membership.
func auditMembership(t *testing.T, app core.App, groupID, userID string) *core.Record {
	t.Helper()

	record, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil {
		t.Fatalf("find membership: %v", err)
	}

	return record
}

// auditStateRecord loads one logical state.
func auditStateRecord(t *testing.T, app core.App, groupID, name string) *core.Record {
	t.Helper()

	record, err := app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": groupID, "name": name},
	)
	if err != nil {
		t.Fatalf("find logical state: %v", err)
	}

	return record
}

// decodeAuditDetails decodes one stored details payload.
func decodeAuditDetails(t *testing.T, record *core.Record) map[string]any {
	t.Helper()

	details := map[string]any{}
	if raw := record.GetString("details"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			t.Fatalf("decode audit details: %v", err)
		}
	}

	return details
}

// assertAuditGroupID fails unless the audit row still holds want.
func assertAuditGroupID(t *testing.T, f *auditHTTPFixture, want string) {
	t.Helper()

	record, err := f.app.FindRecordById("audit_events", f.eventID)
	if err != nil {
		t.Fatalf("find audit row: %v", err)
	}

	if got := record.GetString("group_id"); got != want {
		t.Errorf("audit group_id = %q, want %q", got, want)
	}
}
