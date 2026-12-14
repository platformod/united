// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/httpapi"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	lifecycleOwnerEmail   = "lifecycle-owner@example.test"
	lifecycleMemberEmail  = "lifecycle-member@example.test"
	lifecycleInviteeEmail = "lifecycle-invitee@example.test"
)

// lifecycleClock is a mutable state.Clock so one fixture can cross the
// retention boundary.
type lifecycleClock struct {
	now time.Time
}

// Now returns the pinned instant.
func (c *lifecycleClock) Now() time.Time {
	return c.now
}

// Set moves the clock to t.
func (c *lifecycleClock) Set(t time.Time) {
	c.now = t
}

// lifecycleFixture is one active group with an owner, a member, and its first
// credential.
type lifecycleFixture struct {
	app          *pbtests.TestApp
	deps         *wire.Deps
	store        *store.Store
	clock        *lifecycleClock
	group        store.Group
	ownerID      string
	memberID     string
	username     string
	password     string
	credentialID string
}

// newLifecycleFixture builds a migrated app with a fresh active group.
func newLifecycleFixture(t *testing.T) *lifecycleFixture {
	t.Helper()

	app, deps := integration.NewApp(t)
	owner := createUser(t, app, lifecycleOwnerEmail)
	member := createUser(t, app, lifecycleMemberEmail)

	clock := &lifecycleClock{now: time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)}
	st := store.New(app, deps.Config, deps.Logger, clock)

	group, password, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        owner.Id,
		RequestID: fixtureRequestID,
	}, fixtureGroupName)
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	memberships, err := app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		t.Fatalf("find group_memberships collection: %v", err)
	}

	membership := core.NewRecord(memberships)
	membership.Set("group", group.ID)
	membership.Set("user", member.Id)
	membership.Set("role", "member")

	if err := app.Save(membership); err != nil {
		t.Fatalf("save member membership: %v", err)
	}

	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		t.Fatalf("find fixture credential: %v", err)
	}

	return &lifecycleFixture{
		app:          app,
		deps:         deps,
		store:        st,
		clock:        clock,
		group:        group,
		ownerID:      owner.Id,
		memberID:     member.Id,
		username:     credential.GetString("username"),
		password:     password,
		credentialID: credential.Id,
	}
}

// lifecycleOwnerActor returns the fixture owner's audit actor.
func lifecycleOwnerActor(f *lifecycleFixture) store.Actor {
	return store.Actor{Type: "user", ID: f.ownerID, RequestID: fixtureRequestID}
}

// lifecycleMemberActor returns the plain member's audit actor.
func lifecycleMemberActor(f *lifecycleFixture) store.Actor {
	return store.Actor{Type: "user", ID: f.memberID, RequestID: fixtureRequestID}
}

// lifecycleSuperuserActor returns a trusted superuser audit actor.
func lifecycleSuperuserActor() store.Actor {
	return store.Actor{Type: "superuser", ID: "superuser-lifecycle", RequestID: fixtureRequestID}
}

// lifecycleGroup reloads the fixture group record.
func lifecycleGroup(t *testing.T, f *lifecycleFixture, groupID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("groups", groupID)
	if err != nil {
		t.Fatalf("find group %q: %v", groupID, err)
	}

	return record
}

// assertGroupStatus fails unless the stored group status equals want.
func assertGroupStatus(t *testing.T, f *lifecycleFixture, groupID, want string) {
	t.Helper()

	if got := lifecycleGroup(t, f, groupID).GetString("status"); got != want {
		t.Errorf("group status = %q, want %q", got, want)
	}
}

// lifecycleAudits returns the audit events of one type for one group.
func lifecycleAudits(t *testing.T, f *lifecycleFixture, groupID, eventType string) []*core.Record {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"group_id = {:group} && event_type = {:type}",
		"created,id",
		0,
		0,
		dbx.Params{"group": groupID, "type": eventType},
	)
	if err != nil {
		t.Fatalf("find %s audit events: %v", eventType, err)
	}

	return records
}

// lifecycleAuditDetails decodes one audit event's details.
func lifecycleAuditDetails(t *testing.T, record *core.Record) map[string]any {
	t.Helper()

	var details map[string]any
	if err := json.Unmarshal([]byte(record.GetString("details")), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	return details
}

// detailsString returns one string detail.
func detailsString(t *testing.T, details map[string]any, key string) string {
	t.Helper()

	value, ok := details[key].(string)
	if !ok {
		t.Fatalf("audit detail %q = %#v, want a string", key, details[key])
	}

	return value
}

// detailsInt returns one integer-valued number detail.
func detailsInt(t *testing.T, details map[string]any, key string) int {
	t.Helper()

	value, ok := details[key].(float64)
	if !ok {
		t.Fatalf("audit detail %q = %#v, want a number", key, details[key])
	}

	return int(value)
}

// TestSuspendReactivates proves only a superuser suspends or reactivates, and
// that each transition writes exactly one audit event.
//
//nolint:cyclop,funlen // The suspend and reactivate proofs read as one linear list.
func TestSuspendReactivates(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	if err := f.store.SuspendGroup(ctx, lifecycleOwnerActor(f), f.group.ID); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("owner SuspendGroup() error = %v, want %v", err, store.ErrForbidden)
	}

	assertGroupStatus(t, f, f.group.ID, "active")

	if err := f.store.SuspendGroup(ctx, lifecycleSuperuserActor(), f.group.ID); err != nil {
		t.Fatalf("superuser SuspendGroup() error = %v", err)
	}

	assertGroupStatus(t, f, f.group.ID, "suspended")

	suspended := lifecycleAudits(t, f, f.group.ID, "group_suspended")
	if len(suspended) != 1 {
		t.Fatalf("group_suspended events = %d, want 1", len(suspended))
	}

	details := lifecycleAuditDetails(t, suspended[0])
	if got := detailsString(t, details, "from"); got != "active" {
		t.Errorf("group_suspended from = %q, want %q", got, "active")
	}

	if got := detailsString(t, details, "to"); got != "suspended" {
		t.Errorf("group_suspended to = %q, want %q", got, "suspended")
	}

	if got := suspended[0].GetString("actor_type"); got != "superuser" {
		t.Errorf("group_suspended actor_type = %q, want %q", got, "superuser")
	}

	if err := f.store.SuspendGroup(ctx, lifecycleSuperuserActor(), f.group.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("repeated SuspendGroup() error = %v, want %v", err, store.ErrConflict)
	}

	if got := len(lifecycleAudits(t, f, f.group.ID, "group_suspended")); got != 1 {
		t.Errorf("group_suspended events after a conflict = %d, want 1", got)
	}

	if err := f.store.ReactivateGroup(ctx, lifecycleOwnerActor(f), f.group.ID); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("owner ReactivateGroup() error = %v, want %v", err, store.ErrForbidden)
	}

	if err := f.store.ReactivateGroup(ctx, lifecycleSuperuserActor(), f.group.ID); err != nil {
		t.Fatalf("superuser ReactivateGroup() error = %v", err)
	}

	assertGroupStatus(t, f, f.group.ID, "active")

	reactivated := lifecycleAudits(t, f, f.group.ID, "group_reactivated")
	if len(reactivated) != 1 {
		t.Fatalf("group_reactivated events = %d, want 1", len(reactivated))
	}

	details = lifecycleAuditDetails(t, reactivated[0])
	if got := detailsString(t, details, "from"); got != "suspended" {
		t.Errorf("group_reactivated from = %q, want %q", got, "suspended")
	}

	if got := detailsString(t, details, "to"); got != "active" {
		t.Errorf("group_reactivated to = %q, want %q", got, "active")
	}
}

// TestRetirementFreezesDataPlane proves a retirement request freezes the
// Terraform data plane while leaving administration available.
func TestRetirementFreezesDataPlane(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	handler := httpapi.New(httpapi.Deps{
		App:      f.app,
		Verifier: f.store,
		States:   f.store,
		Locks:    f.store,
		Access:   f.store,
		Clock:    f.clock,
		Logger:   f.deps.Logger,
		Config:   f.deps.Config,
	})

	if status := stateResponseStatus(t, handler, f, "prod"); status == http.StatusForbidden {
		t.Fatal("GET /state returned 403 before the retirement request")
	}

	if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
		t.Fatalf("RequestRetirement() error = %v", err)
	}

	assertGroupStatus(t, f, f.group.ID, "pending_retirement")

	group := lifecycleGroup(t, f, f.group.ID)
	if got := group.GetString("retirement_from_status"); got != "active" {
		t.Errorf("retirement_from_status = %q, want %q", got, "active")
	}

	if got := group.GetDateTime("retirement_requested_at").Time(); !got.Equal(f.clock.Now()) {
		t.Errorf("retirement_requested_at = %v, want %v", got, f.clock.Now())
	}

	if status := stateResponseStatus(t, handler, f, "prod"); status != http.StatusForbidden {
		t.Errorf("GET /state status = %d, want %d while pending retirement", status, http.StatusForbidden)
	}

	invitee := createUser(t, f.app, lifecycleInviteeEmail)

	if _, err := f.store.Invite(ctx, lifecycleOwnerActor(f), f.group.ID, invitee.Id); err != nil {
		t.Errorf("Invite() during pending retirement error = %v, want administration to stay available", err)
	}

	if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 10); err != nil {
		t.Errorf("SetRetentionDays() during pending retirement error = %v", err)
	}
}

// stateResponseStatus sends one Basic Auth GET to the state route.
func stateResponseStatus(t *testing.T, handler http.Handler, f *lifecycleFixture, name string) int {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, "/state/"+f.group.ID+"/"+name, nil)
	request.SetBasicAuth(f.username, f.password)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder.Code
}

// TestRetirementCancel proves cancellation restores the previous status, is
// owner-only while ineligible, and audits once.
//
//nolint:cyclop,funlen,gocognit // The subtests read as one linear cancellation proof.
func TestRetirementCancel(t *testing.T) {
	t.Run("owner cancels while ineligible", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		if err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID); err != nil {
			t.Fatalf("CancelRetirement() error = %v", err)
		}

		assertGroupStatus(t, f, f.group.ID, "active")

		group := lifecycleGroup(t, f, f.group.ID)
		if !group.GetDateTime("retirement_requested_at").IsZero() {
			t.Error("retirement_requested_at is set after cancellation")
		}

		if got := group.GetString("retirement_from_status"); got != "" {
			t.Errorf("retirement_from_status = %q, want an empty value after cancellation", got)
		}

		cancelled := lifecycleAudits(t, f, f.group.ID, "group_retirement_cancelled")
		if len(cancelled) != 1 {
			t.Fatalf("group_retirement_cancelled events = %d, want 1", len(cancelled))
		}

		details := lifecycleAuditDetails(t, cancelled[0])
		if got := detailsString(t, details, "from_status"); got != "pending_retirement" {
			t.Errorf("cancelled from_status = %q, want %q", got, "pending_retirement")
		}

		if got := detailsString(t, details, "to"); got != "active" {
			t.Errorf("cancelled to = %q, want %q", got, "active")
		}
	})

	t.Run("owner cancel while eligible is 409 and superuser succeeds", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		f.clock.Set(f.clock.Now().AddDate(0, 0, 30))

		err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID)
		if !errors.Is(err, store.ErrRetirementEligible) {
			t.Fatalf("eligible owner CancelRetirement() error = %v, want %v", err, store.ErrRetirementEligible)
		}

		assertGroupStatus(t, f, f.group.ID, "pending_retirement")

		if len(lifecycleAudits(t, f, f.group.ID, "group_retirement_cancelled")) != 0 {
			t.Error("a rejected owner cancellation wrote an audit event")
		}

		if err := f.store.CancelRetirement(ctx, lifecycleSuperuserActor(), f.group.ID); err != nil {
			t.Fatalf("superuser CancelRetirement() error = %v", err)
		}

		assertGroupStatus(t, f, f.group.ID, "active")
	})

	t.Run("suspended group request requires a superuser", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.SuspendGroup(ctx, lifecycleSuperuserActor(), f.group.ID); err != nil {
			t.Fatalf("SuspendGroup() error = %v", err)
		}

		err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true)
		if !errors.Is(err, store.ErrForbidden) {
			t.Fatalf("owner RequestRetirement() on suspended group error = %v, want %v", err, store.ErrForbidden)
		}

		if err := f.store.RequestRetirement(ctx, lifecycleSuperuserActor(), f.group.ID, true); err != nil {
			t.Fatalf("superuser RequestRetirement() on suspended group error = %v", err)
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetString("retirement_from_status"); got != "suspended" {
			t.Errorf("retirement_from_status = %q, want %q", got, "suspended")
		}

		if err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID); err != nil {
			t.Fatalf("owner CancelRetirement() error = %v", err)
		}

		assertGroupStatus(t, f, f.group.ID, "suspended")
	})

	t.Run("missing confirmation is rejected", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, false)
		if !errors.Is(err, store.ErrConfirmationRequired) {
			t.Fatalf("unconfirmed RequestRetirement() error = %v, want %v", err, store.ErrConfirmationRequired)
		}

		assertGroupStatus(t, f, f.group.ID, "active")

		if len(lifecycleAudits(t, f, f.group.ID, "group_retirement_requested")) != 0 {
			t.Error("an unconfirmed request wrote an audit event")
		}
	})

	t.Run("repeated request is a conflict without a reset or audit", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		requestedAt := lifecycleGroup(t, f, f.group.ID).GetDateTime("retirement_requested_at").Time()

		f.clock.Set(f.clock.Now().Add(time.Hour))

		err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("repeated RequestRetirement() error = %v, want %v", err, store.ErrConflict)
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetDateTime("retirement_requested_at").Time(); !got.Equal(requestedAt) {
			t.Errorf("retirement_requested_at = %v after a conflict, want %v", got, requestedAt)
		}

		if got := len(lifecycleAudits(t, f, f.group.ID, "group_retirement_requested")); got != 1 {
			t.Errorf("group_retirement_requested events = %d, want 1", got)
		}
	})
}

// TestRetirementEligible proves the cutoff boundary and the dynamic effect of
// retention changes.
//
//nolint:cyclop,funlen // The boundary subtests read as one linear eligibility proof.
func TestRetirementEligible(t *testing.T) {
	t.Run("boundary before at and after the cutoff", func(t *testing.T) {
		requested := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

		if store.RetirementEligibleAt(requested, 30, requested.AddDate(0, 0, 30).Add(-time.Second)) {
			t.Error("retirement is eligible one second before the cutoff")
		}

		if !store.RetirementEligibleAt(requested, 30, requested.AddDate(0, 0, 30)) {
			t.Error("retirement is ineligible at the cutoff")
		}

		if !store.RetirementEligibleAt(requested, 30, requested.AddDate(0, 0, 30).Add(time.Second)) {
			t.Error("retirement is ineligible one second after the cutoff")
		}
	})

	t.Run("owner cancels before the cutoff", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		f.clock.Set(f.clock.Now().AddDate(0, 0, 30).Add(-time.Second))

		if err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID); err != nil {
			t.Fatalf("CancelRetirement() before the cutoff error = %v", err)
		}
	})

	t.Run("owner cancel at the cutoff is eligible", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		f.clock.Set(f.clock.Now().AddDate(0, 0, 30))

		err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID)
		if !errors.Is(err, store.ErrRetirementEligible) {
			t.Fatalf("CancelRetirement() at the cutoff error = %v, want %v", err, store.ErrRetirementEligible)
		}
	})

	t.Run("reducing retention makes an ineligible group eligible", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		f.clock.Set(f.clock.Now().AddDate(0, 0, 10))

		if err := f.store.SetRetentionDays(ctx, lifecycleSuperuserActor(), f.group.ID, 9); err != nil {
			t.Fatalf("SetRetentionDays() error = %v", err)
		}

		err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID)
		if !errors.Is(err, store.ErrRetirementEligible) {
			t.Fatalf("CancelRetirement() after reducing retention error = %v, want %v", err, store.ErrRetirementEligible)
		}
	})

	t.Run("extending retention makes an eligible group ineligible", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 10); err != nil {
			t.Fatalf("SetRetentionDays() error = %v", err)
		}

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		f.clock.Set(f.clock.Now().AddDate(0, 0, 10))

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 31); err != nil {
			t.Fatalf("SetRetentionDays() error = %v", err)
		}

		if err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID); err != nil {
			t.Fatalf("CancelRetirement() after extending retention error = %v", err)
		}
	})
}

// TestRetentionBounds proves the 1-365 range, the default, and actor rules.
func TestRetentionBounds(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	if got := lifecycleGroup(t, f, f.group.ID).GetInt("retention_days"); got != 30 {
		t.Errorf("default retention_days = %d, want 30", got)
	}

	for _, days := range []int{0, 366, -1} {
		err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, days)
		if !errors.Is(err, store.ErrInvalidRetention) {
			t.Errorf("SetRetentionDays(%d) error = %v, want %v", days, err, store.ErrInvalidRetention)
		}
	}

	if got := lifecycleGroup(t, f, f.group.ID).GetInt("retention_days"); got != 30 {
		t.Errorf("retention_days = %d after rejected changes, want 30", got)
	}

	for _, days := range []int{1, 365} {
		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, days); err != nil {
			t.Errorf("SetRetentionDays(%d) error = %v", days, err)
		}

		if got := lifecycleGroup(t, f, f.group.ID).GetInt("retention_days"); got != days {
			t.Errorf("retention_days = %d, want %d", got, days)
		}
	}

	if err := f.store.SetRetentionDays(ctx, lifecycleMemberActor(f), f.group.ID, 10); !errors.Is(err, store.ErrForbidden) {
		t.Errorf("member SetRetentionDays() error = %v, want %v", err, store.ErrForbidden)
	}

	if err := f.store.SetRetentionDays(ctx, lifecycleSuperuserActor(), f.group.ID, 20); err != nil {
		t.Errorf("superuser SetRetentionDays() error = %v", err)
	}
}

// TestRetentionAudit proves every retention change writes one event with its
// from and to values.
//
//nolint:cyclop,funlen // The two change proofs read as one linear audit proof.
func TestRetentionAudit(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 10); err != nil {
		t.Fatalf("SetRetentionDays(10) error = %v", err)
	}

	events := lifecycleAudits(t, f, f.group.ID, "group_retention_changed")
	if len(events) != 1 {
		t.Fatalf("group_retention_changed events = %d, want 1", len(events))
	}

	details := lifecycleAuditDetails(t, events[0])
	if got := detailsInt(t, details, "from"); got != 30 {
		t.Errorf("retention from = %d, want 30", got)
	}

	if got := detailsInt(t, details, "to"); got != 10 {
		t.Errorf("retention to = %d, want 10", got)
	}

	if got := events[0].GetString("actor_id"); got != f.ownerID {
		t.Errorf("retention actor_id = %q, want %q", got, f.ownerID)
	}

	// A same-value request changes nothing and audits nothing.
	if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 10); err != nil {
		t.Fatalf("same-value SetRetentionDays() error = %v", err)
	}

	if got := len(lifecycleAudits(t, f, f.group.ID, "group_retention_changed")); got != 1 {
		t.Errorf("group_retention_changed events after a no-op = %d, want 1", got)
	}

	if err := f.store.SetRetentionDays(ctx, lifecycleSuperuserActor(), f.group.ID, 60); err != nil {
		t.Fatalf("SetRetentionDays(60) error = %v", err)
	}

	events = lifecycleAudits(t, f, f.group.ID, "group_retention_changed")
	if len(events) != 2 {
		t.Fatalf("group_retention_changed events = %d, want 2", len(events))
	}

	// Both changes can share one created timestamp, so find the second event by
	// its target value rather than by position.
	var second *core.Record

	for _, event := range events {
		if lifecycleAuditDetails(t, event)["to"] == float64(60) {
			second = event

			break
		}
	}

	if second == nil {
		t.Fatal("no group_retention_changed event records a change to 60")
	}

	details = lifecycleAuditDetails(t, second)
	if got := detailsInt(t, details, "from"); got != 10 {
		t.Errorf("second retention from = %d, want 10", got)
	}

	if got := detailsInt(t, details, "to"); got != 60 {
		t.Errorf("second retention to = %d, want 60", got)
	}
}

// TestLeaseOverrideBounds proves the 5m-24h range, the empty override, and that
// an existing lease keeps its expiry.
//
//nolint:cyclop,funlen // The accepted and rejected range proofs read as one linear list.
func TestLeaseOverrideBounds(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, ""); err != nil {
		t.Errorf(`SetLeaseOverride("") error = %v`, err)
	}

	for _, duration := range []string{"5m", "24h"} {
		if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, duration); err != nil {
			t.Errorf("SetLeaseOverride(%q) error = %v", duration, err)
		}

		if got := lifecycleGroup(t, f, f.group.ID).GetString("lock_lease_duration"); got != duration {
			t.Errorf("lock_lease_duration = %q, want %q", got, duration)
		}
	}

	for _, duration := range []string{"4m59s", "24h1s", "banana"} {
		err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, duration)
		if !errors.Is(err, store.ErrInvalidLeaseOverride) {
			t.Errorf("SetLeaseOverride(%q) error = %v, want %v", duration, err, store.ErrInvalidLeaseOverride)
		}
	}

	err := f.store.SetLeaseOverride(ctx, lifecycleMemberActor(f), f.group.ID, "10m")
	if !errors.Is(err, store.ErrForbidden) {
		t.Errorf("member SetLeaseOverride() error = %v, want %v", err, store.ErrForbidden)
	}

	lockRequest := state.LockRequest{
		ID:        "lock-lifecycle",
		Operation: "OperationTypeApply",
		Version:   "1.9.0",
		Created:   f.clock.Now().UTC().Format(time.RFC3339),
		Info:      "apply",
		Path:      "infra",
		Who:       "user@host",
		Raw:       `{"ID":"lock-lifecycle"}`,
	}

	outcome, lease, err := f.store.AcquireLock(ctx, f.group.ID, "locked", lockRequest, lifecycleOwnerActor(f))
	if err != nil {
		t.Fatalf("AcquireLock() error = %v", err)
	}

	if outcome != state.LockAcquired {
		t.Fatalf("AcquireLock() outcome = %q, want %q", outcome, state.LockAcquired)
	}

	if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, "24h"); err != nil {
		t.Fatalf("SetLeaseOverride(24h) error = %v", err)
	}

	record, err := f.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": f.group.ID, "name": "locked"},
	)
	if err != nil {
		t.Fatalf("find locked state: %v", err)
	}

	if got := record.GetDateTime("lock_expires_at").Time(); !got.Equal(lease.ExpiresAt) {
		t.Errorf("lock_expires_at = %v after a lease override, want the original %v", got, lease.ExpiresAt)
	}
}

// TestLeaseOverrideAudit proves a lease override writes one event with its from
// and to values.
func TestLeaseOverrideAudit(t *testing.T) {
	f := newLifecycleFixture(t)
	ctx := context.Background()

	if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, "10m"); err != nil {
		t.Fatalf("SetLeaseOverride(10m) error = %v", err)
	}

	events := lifecycleAudits(t, f, f.group.ID, "group_lease_override_changed")
	if len(events) != 1 {
		t.Fatalf("group_lease_override_changed events = %d, want 1", len(events))
	}

	details := lifecycleAuditDetails(t, auditByDetail(t, events, "to", "10m"))
	if got := detailsString(t, details, "from"); got != "" {
		t.Errorf("lease from = %q, want an empty value", got)
	}

	if got := detailsString(t, details, "to"); got != "10m" {
		t.Errorf("lease to = %q, want %q", got, "10m")
	}

	if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, ""); err != nil {
		t.Fatalf(`SetLeaseOverride("") error = %v`, err)
	}

	events = lifecycleAudits(t, f, f.group.ID, "group_lease_override_changed")
	if len(events) != 2 {
		t.Fatalf("group_lease_override_changed events = %d, want 2", len(events))
	}

	details = lifecycleAuditDetails(t, auditByDetail(t, events, "to", ""))
	if got := detailsString(t, details, "from"); got != "10m" {
		t.Errorf("second lease from = %q, want %q", got, "10m")
	}

	if got := detailsString(t, details, "to"); got != "" {
		t.Errorf("second lease to = %q, want an empty value", got)
	}
}

// auditByDetail returns the event whose string detail key equals want. Both
// changes can share one created timestamp, so position is not reliable.
func auditByDetail(t *testing.T, events []*core.Record, key, want string) *core.Record {
	t.Helper()

	for _, event := range events {
		if lifecycleAuditDetails(t, event)[key] == want {
			return event
		}
	}

	t.Fatalf("no audit event has detail %q = %q", key, want)

	return nil
}

// lifecycleAuditTotal returns every audit row for one group.
func lifecycleAuditTotal(t *testing.T, f *lifecycleFixture, groupID string) int {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"group_id = {:group}",
		"",
		0,
		0,
		dbx.Params{"group": groupID},
	)
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	return len(records)
}

// TestGroupLifecycleAuditFailuresRollBack proves an audit failure rolls back
// the whole transition, including retention and lease changes.
//
//nolint:cyclop,funlen,gocognit // Each transition needs its own fixture and audit count.
func TestGroupLifecycleAuditFailuresRollBack(t *testing.T) {
	t.Run("suspend", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()
		before := lifecycleAuditTotal(t, f, f.group.ID)

		f.store.TestFailNextAudit()

		if err := f.store.SuspendGroup(ctx, lifecycleSuperuserActor(), f.group.ID); err == nil {
			t.Fatal("SuspendGroup() error = nil, want the injected audit failure")
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetString("status"); got != "active" {
			t.Errorf("group status = %q after a rolled-back suspend, want %q", got, "active")
		}

		if group.GetBool("confirm_destructive") {
			t.Error("confirm_destructive is set after a rolled-back suspend")
		}

		if got := lifecycleAuditTotal(t, f, f.group.ID); got != before {
			t.Errorf("audit rows = %d after a rolled-back suspend, want %d", got, before)
		}
	})

	t.Run("retirement request", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()
		before := lifecycleAuditTotal(t, f, f.group.ID)

		f.store.TestFailNextAudit()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err == nil {
			t.Fatal("RequestRetirement() error = nil, want the injected audit failure")
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetString("status"); got != "active" {
			t.Errorf("group status = %q after a rolled-back request, want %q", got, "active")
		}

		if got := group.GetDateTime("retirement_requested_at"); !got.IsZero() {
			t.Errorf("retirement_requested_at = %v after a rolled-back request, want zero", got)
		}

		if got := group.GetString("retirement_from_status"); got != "" {
			t.Errorf("retirement_from_status = %q after a rolled-back request, want empty", got)
		}

		if group.GetBool("confirm_destructive") {
			t.Error("confirm_destructive is set after a rolled-back request")
		}

		if got := lifecycleAuditTotal(t, f, f.group.ID); got != before {
			t.Errorf("audit rows = %d after a rolled-back request, want %d", got, before)
		}
	})

	t.Run("retirement cancel", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		requestedAt := lifecycleGroup(t, f, f.group.ID).GetDateTime("retirement_requested_at").Time()
		before := lifecycleAuditTotal(t, f, f.group.ID)

		f.store.TestFailNextAudit()

		if err := f.store.CancelRetirement(ctx, lifecycleOwnerActor(f), f.group.ID); err == nil {
			t.Fatal("CancelRetirement() error = nil, want the injected audit failure")
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetString("status"); got != "pending_retirement" {
			t.Errorf("group status = %q after a rolled-back cancel, want %q", got, "pending_retirement")
		}

		if got := group.GetDateTime("retirement_requested_at").Time(); !got.Equal(requestedAt) {
			t.Errorf("retirement_requested_at = %v after a rolled-back cancel, want %v", got, requestedAt)
		}

		if got := len(lifecycleAudits(t, f, f.group.ID, "group_retirement_cancelled")); got != 0 {
			t.Errorf("group_retirement_cancelled events = %d, want 0", got)
		}

		if got := lifecycleAuditTotal(t, f, f.group.ID); got != before {
			t.Errorf("audit rows = %d after a rolled-back cancel, want %d", got, before)
		}
	})

	t.Run("retention", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()
		before := lifecycleAuditTotal(t, f, f.group.ID)

		f.store.TestFailNextAudit()

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 10); err == nil {
			t.Fatal("SetRetentionDays() error = nil, want the injected audit failure")
		}

		if got := lifecycleGroup(t, f, f.group.ID).GetInt("retention_days"); got != 30 {
			t.Errorf("retention_days = %d after a rolled-back change, want 30", got)
		}

		if got := lifecycleAuditTotal(t, f, f.group.ID); got != before {
			t.Errorf("audit rows = %d after a rolled-back retention change, want %d", got, before)
		}
	})

	t.Run("lease override", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()
		before := lifecycleAuditTotal(t, f, f.group.ID)

		f.store.TestFailNextAudit()

		if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, "10m"); err == nil {
			t.Fatal("SetLeaseOverride() error = nil, want the injected audit failure")
		}

		if got := lifecycleGroup(t, f, f.group.ID).GetString("lock_lease_duration"); got != "" {
			t.Errorf("lock_lease_duration = %q after a rolled-back change, want empty", got)
		}

		if got := lifecycleAuditTotal(t, f, f.group.ID); got != before {
			t.Errorf("audit rows = %d after a rolled-back lease change, want %d", got, before)
		}
	})
}

// TestRetentionAndLeaseStatusGate proves #416: an owner may change retention and
// lease settings while a group is active or pending retirement, but a suspended
// group accepts only a superuser.
//
//nolint:cyclop,funlen,gocognit // The three status subtests read as one permission table.
func TestRetentionAndLeaseStatusGate(t *testing.T) {
	t.Run("owner allowed while active", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 12); err != nil {
			t.Fatalf("active owner SetRetentionDays() error = %v", err)
		}

		if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, "10m"); err != nil {
			t.Fatalf("active owner SetLeaseOverride() error = %v", err)
		}
	})

	t.Run("owner allowed while pending retirement", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.RequestRetirement(ctx, lifecycleOwnerActor(f), f.group.ID, true); err != nil {
			t.Fatalf("RequestRetirement() error = %v", err)
		}

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 12); err != nil {
			t.Fatalf("pending owner SetRetentionDays() error = %v", err)
		}

		if err := f.store.SetLeaseOverride(ctx, lifecycleOwnerActor(f), f.group.ID, "10m"); err != nil {
			t.Fatalf("pending owner SetLeaseOverride() error = %v", err)
		}
	})

	t.Run("owner denied while suspended", func(t *testing.T) {
		f := newLifecycleFixture(t)
		ctx := context.Background()

		if err := f.store.SuspendGroup(ctx, lifecycleSuperuserActor(), f.group.ID); err != nil {
			t.Fatalf("SuspendGroup() error = %v", err)
		}

		if err := f.store.SetRetentionDays(ctx, lifecycleOwnerActor(f), f.group.ID, 12); !errors.Is(err, store.ErrForbidden) {
			t.Errorf("suspended owner SetRetentionDays() error = %v, want %v", err, store.ErrForbidden)
		}

		if err := f.store.SetLeaseOverride(
			ctx,
			lifecycleOwnerActor(f),
			f.group.ID,
			"10m",
		); !errors.Is(err, store.ErrForbidden) {
			t.Errorf("suspended owner SetLeaseOverride() error = %v, want %v", err, store.ErrForbidden)
		}

		group := lifecycleGroup(t, f, f.group.ID)
		if got := group.GetInt("retention_days"); got != 30 {
			t.Errorf("retention_days = %d after denied changes, want 30", got)
		}

		if got := group.GetString("lock_lease_duration"); got != "" {
			t.Errorf("lock_lease_duration = %q after denied changes, want empty", got)
		}

		if got := len(lifecycleAudits(t, f, f.group.ID, "group_retention_changed")); got != 0 {
			t.Errorf("group_retention_changed events = %d, want 0 for a denied change", got)
		}

		if got := len(lifecycleAudits(t, f, f.group.ID, "group_lease_override_changed")); got != 0 {
			t.Errorf("group_lease_override_changed events = %d, want 0 for a denied change", got)
		}

		if err := f.store.SetRetentionDays(ctx, lifecycleSuperuserActor(), f.group.ID, 20); err != nil {
			t.Errorf("suspended superuser SetRetentionDays() error = %v", err)
		}

		if err := f.store.SetLeaseOverride(ctx, lifecycleSuperuserActor(), f.group.ID, "12m"); err != nil {
			t.Errorf("suspended superuser SetLeaseOverride() error = %v", err)
		}

		group = lifecycleGroup(t, f, f.group.ID)
		if got := group.GetInt("retention_days"); got != 20 {
			t.Errorf("retention_days = %d, want 20 after a superuser change", got)
		}

		if got := group.GetString("lock_lease_duration"); got != "12m" {
			t.Errorf("lock_lease_duration = %q, want 12m after a superuser change", got)
		}
	})
}
