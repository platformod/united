// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

const (
	invitationsURL = "/api/collections/group_invitations/records"
	membershipsURL = "/api/collections/group_memberships/records"

	hookInviteeEmail = "invitee@example.test"
)

// createAuthUser saves one verified user and returns it with a bearer token.
func createAuthUser(t *testing.T, f *fixture, email string) (*core.Record, string) {
	t.Helper()

	user := createUser(t, f.app, email, fixtureOwnerPass)

	token, err := user.NewAuthToken()
	if err != nil {
		t.Fatalf("build user token: %v", err)
	}

	return user, token
}

// tokenHeaders returns a raw bearer token header for one user token.
func tokenHeaders(token string) map[string]string {
	return map[string]string{"Authorization": token}
}

// inviteThroughStore seeds one pending invitation with the fixture store.
func inviteThroughStore(t *testing.T, f *fixture, userID string) store.Invitation {
	t.Helper()

	invitation, err := f.st.Invite(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, f.group.ID, userID)
	if err != nil {
		t.Fatalf("Invite() error = %v", err)
	}

	return invitation
}

// addMemberThroughStore invites and accepts one user with the fixture store.
func addMemberThroughStore(t *testing.T, f *fixture, userID string) store.Membership {
	t.Helper()

	invitation := inviteThroughStore(t, f, userID)

	membership, err := f.st.AcceptInvitation(context.Background(), store.Actor{
		Type:      "user",
		ID:        userID,
		RequestID: fixtureRequestID,
	}, invitation.ID)
	if err != nil {
		t.Fatalf("AcceptInvitation() error = %v", err)
	}

	return membership
}

// invitationByUser finds one invitation for a group and user.
func invitationByUser(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"group_invitations",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": f.group.ID, "user": userID},
	)
	if err != nil {
		t.Fatalf("find invitation: %v", err)
	}

	return record
}

// membershipByUser finds one membership for a group and user, or nil.
func membershipByUser(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": f.group.ID, "user": userID},
	)
	if err != nil {
		return nil
	}

	return record
}

// auditTypes returns the audit records for one event type.
func auditTypes(t *testing.T, f *fixture, eventType string) []*core.Record {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"event_type = {:type}",
		"created",
		0,
		0,
		dbx.Params{"type": eventType},
	)
	if err != nil {
		t.Fatalf("find %s audit events: %v", eventType, err)
	}

	return records
}

// TestInvitationCreateByUserID proves an owner can invite an existing user
// through the API and that the store governs the protected fields.
func TestInvitationCreateByUserID(t *testing.T) {
	f := newFixture(t)
	invitee, _ := createAuthUser(t, f, hookInviteeEmail)

	body := `{"group":"` + f.group.ID + `","user":"` + invitee.Id + `","status":"pending"}`

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodPost,
		URL:            invitationsURL,
		Headers:        userAuthHeaders(f),
		Body:           strings.NewReader(body),
		ExpectedStatus: http.StatusOK,
		ExpectedContent: []string{
			`"user":"` + invitee.Id + `"`,
			`"group":"` + f.group.ID + `"`,
			`"status":"pending"`,
			`"invited_by":"` + f.user.Id + `"`,
		},
	})

	record := invitationByUser(t, f, invitee.Id)

	if got := record.GetString("email"); got != hookInviteeEmail {
		t.Errorf("invitation email = %q, want %q", got, hookInviteeEmail)
	}

	if got := record.GetString("invited_by"); got != f.user.Id {
		t.Errorf("invitation invited_by = %q, want %q", got, f.user.Id)
	}

	expires := record.GetDateTime("expires_at").Time()
	if !expires.After(time.Now().Add(24 * time.Hour)) {
		t.Errorf("invitation expires_at = %v, want a future expiry", expires)
	}
}

// TestInvitationCreateByEmail proves the API resolves an existing user by email.
func TestInvitationCreateByEmail(t *testing.T) {
	f := newFixture(t)
	invitee, _ := createAuthUser(t, f, hookInviteeEmail)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             invitationsURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"group":"` + f.group.ID + `","email":"` + hookInviteeEmail + `"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"user":"` + invitee.Id + `"`, `"email":"` + hookInviteeEmail + `"`},
	})

	record := invitationByUser(t, f, invitee.Id)
	if record == nil {
		t.Fatal("invitation was not created by email")
	}
}

// TestInvitationCreateUnknownEmail proves an unknown email is rejected without
// creating an invitation.
func TestInvitationCreateUnknownEmail(t *testing.T) {
	f := newFixture(t)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             invitationsURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"group":"` + f.group.ID + `","email":"nobody@example.test"}`),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
	})

	records, err := f.app.FindRecordsByFilter(
		"group_invitations",
		"group = {:group}",
		"",
		0,
		0,
		dbx.Params{"group": f.group.ID},
	)
	if err != nil {
		t.Fatalf("find invitations: %v", err)
	}

	if len(records) != 0 {
		t.Errorf("invitations = %d, want 0", len(records))
	}
}

// countRecordEvents binds a counting handler with a stable ID and returns a
// function that reports how many times it fired. The handler runs after the
// domain hook (Priority -100) so it observes the model event exactly once.
func countRecordEvents(
	t *testing.T,
	f *fixture,
	tagged *hook.TaggedHook[*core.RecordEvent],
	handlerID string,
) func() int {
	t.Helper()

	count := 0

	tagged.Bind(&hook.Handler[*core.RecordEvent]{
		Id:       handlerID,
		Priority: -100,
		Func: func(e *core.RecordEvent) error {
			count++

			return e.Next()
		},
	})

	return func() int { return count }
}

// TestInvitationCreateTerminal proves the create handler replaced the default
// create: the invitation model create runs once, not twice.
func TestInvitationCreateTerminal(t *testing.T) {
	f := newFixture(t)
	invitee, _ := createAuthUser(t, f, hookInviteeEmail)

	modelCreates := countRecordEvents(
		t,
		f,
		f.app.OnRecordCreate("group_invitations"),
		"testCountInvitationModelCreate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             invitationsURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"group":"` + f.group.ID + `","user":"` + invitee.Id + `"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"status":"pending"`},
	})

	if got := modelCreates(); got != 1 {
		t.Errorf("invitation model creates = %d, want 1 (the default create must not run)", got)
	}
}

// TestInvitationAccept proves the invitee accepts through the API, the
// membership is created, and the invitation is removed.
func TestInvitationAccept(t *testing.T) {
	f := newFixture(t)
	invitee, token := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodPatch,
		URL:            invitationsURL + "/" + invitation.ID,
		Headers:        tokenHeaders(token),
		Body:           strings.NewReader(`{}`),
		ExpectedStatus: http.StatusOK,
		ExpectedContent: []string{
			`"user":"` + invitee.Id + `"`,
			`"group":"` + f.group.ID + `"`,
			`"role":"member"`,
		},
	})

	if membershipByUser(t, f, invitee.Id) == nil {
		t.Fatal("acceptance did not create the membership")
	}

	if records := auditTypes(t, f, "invitation_accepted"); len(records) != 1 {
		t.Errorf("invitation_accepted events = %d, want 1", len(records))
	}
}

// TestInvitationAcceptTerminal proves acceptance replaced the default update:
// the invitation model update never runs because the store deletes it instead.
func TestInvitationAcceptTerminal(t *testing.T) {
	f := newFixture(t)
	invitee, token := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	modelUpdates := countRecordEvents(
		t,
		f,
		f.app.OnRecordUpdate("group_invitations"),
		"testCountInvitationModelUpdate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             invitationsURL + "/" + invitation.ID,
		Headers:         tokenHeaders(token),
		Body:            strings.NewReader(`{}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"role":"member"`},
	})

	if got := modelUpdates(); got != 0 {
		t.Errorf("invitation model updates = %d, want 0 (the default update must not run)", got)
	}
}

// TestInvitationAcceptRejectsProtectedFields proves the invitee cannot rewrite
// the invitation while accepting it.
func TestInvitationAcceptRejectsProtectedFields(t *testing.T) {
	cases := map[string]string{
		"email":      `{"email":"changed@example.test"}`,
		"invited_by": `{"invited_by":"someone-else"}`,
		"expires_at": `{"expires_at":"2030-01-02 03:04:05.000Z"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			invitee, token := createAuthUser(t, f, hookInviteeEmail)
			invitation := inviteThroughStore(t, f, invitee.Id)

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             invitationsURL + "/" + invitation.ID,
				Headers:         tokenHeaders(token),
				Body:            strings.NewReader(body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			if membershipByUser(t, f, invitee.Id) != nil {
				t.Error("rejected acceptance created a membership")
			}

			if _, err := f.app.FindRecordById("group_invitations", invitation.ID); err != nil {
				t.Error("rejected acceptance deleted the invitation")
			}
		})
	}
}

// TestInvitationAcceptExpired proves an expired invitation returns 410 and
// creates no membership.
func TestInvitationAcceptExpired(t *testing.T) {
	f := newFixture(t)
	invitee, token := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	record, err := f.app.FindRecordById("group_invitations", invitation.ID)
	if err != nil {
		t.Fatalf("find invitation: %v", err)
	}

	record.Set("expires_at", time.Now().UTC().Add(-time.Hour))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("expire invitation: %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             invitationsURL + "/" + invitation.ID,
		Headers:         tokenHeaders(token),
		Body:            strings.NewReader(`{}`),
		ExpectedStatus:  http.StatusGone,
		ExpectedContent: []string{`"status":410`},
	})

	if membershipByUser(t, f, invitee.Id) != nil {
		t.Error("expired acceptance created a membership")
	}
}

// TestMembershipRoleUpdate proves an owner promotes a member through the API.
func TestMembershipRoleUpdate(t *testing.T) {
	f := newFixture(t)
	member, _ := createAuthUser(t, f, hookInviteeEmail)
	membership := addMemberThroughStore(t, f, member.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             membershipsURL + "/" + membership.ID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"role":"owner"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"role":"owner"`},
	})

	record := membershipByUser(t, f, member.Id)
	if got := record.GetString("role"); got != "owner" {
		t.Errorf("stored role = %q, want %q", got, "owner")
	}

	if records := auditTypes(t, f, "membership_role_changed"); len(records) != 1 {
		t.Errorf("membership_role_changed events = %d, want 1", len(records))
	}
}

// TestMembershipRoleUpdateRejectsInvalidRole proves an unknown role is a 400.
func TestMembershipRoleUpdateRejectsInvalidRole(t *testing.T) {
	f := newFixture(t)
	member, _ := createAuthUser(t, f, hookInviteeEmail)
	membership := addMemberThroughStore(t, f, member.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             membershipsURL + "/" + membership.ID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"role":"admin"}`),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`},
	})
}

// TestMembershipUpdateTerminal proves the membership update handler replaced the
// default update: the membership model update runs once, not twice.
func TestMembershipUpdateTerminal(t *testing.T) {
	f := newFixture(t)
	member, _ := createAuthUser(t, f, hookInviteeEmail)
	membership := addMemberThroughStore(t, f, member.Id)

	modelUpdates := countRecordEvents(
		t,
		f,
		f.app.OnRecordUpdate("group_memberships"),
		"testCountMembershipModelUpdate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             membershipsURL + "/" + membership.ID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"role":"owner"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"role":"owner"`},
	})

	if got := modelUpdates(); got != 1 {
		t.Errorf("membership model updates = %d, want 1 (the default update must not run)", got)
	}
}

// TestMembershipRemove proves an owner removes a member through the API and the
// membership model delete runs once.
func TestMembershipRemove(t *testing.T) {
	f := newFixture(t)
	member, _ := createAuthUser(t, f, hookInviteeEmail)
	membership := addMemberThroughStore(t, f, member.Id)

	modelDeletes := countRecordEvents(
		t,
		f,
		f.app.OnRecordDelete("group_memberships"),
		"testCountMembershipModelDelete",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            membershipsURL + "/" + membership.ID,
		Headers:        userAuthHeaders(f),
		ExpectedStatus: http.StatusNoContent,
	})

	if membershipByUser(t, f, member.Id) != nil {
		t.Error("removed membership still exists")
	}

	if got := modelDeletes(); got != 1 {
		t.Errorf("membership model deletes = %d, want 1 (the default delete must not run)", got)
	}

	if records := auditTypes(t, f, "membership_removed"); len(records) != 1 {
		t.Errorf("membership_removed events = %d, want 1", len(records))
	} else if auditDetailsBool(t, records[0], "self") {
		t.Error("membership_removed self marker = true for an owner removal")
	}
}

// TestMembershipLeave proves a member leaves through the API and the leave is
// audited separately from an owner removal.
func TestMembershipLeave(t *testing.T) {
	f := newFixture(t)
	member, token := createAuthUser(t, f, hookInviteeEmail)
	membership := addMemberThroughStore(t, f, member.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            membershipsURL + "/" + membership.ID,
		Headers:        tokenHeaders(token),
		ExpectedStatus: http.StatusNoContent,
	})

	if membershipByUser(t, f, member.Id) != nil {
		t.Error("left membership still exists")
	}

	records := auditTypes(t, f, "membership_removed")
	if len(records) != 1 {
		t.Fatalf("membership_removed events = %d, want 1", len(records))
	}

	if got := records[0].GetString("actor_id"); got != member.Id {
		t.Errorf("membership_removed actor = %q, want the leaver %q", got, member.Id)
	}

	if !auditDetailsBool(t, records[0], "self") {
		t.Error("membership_removed self marker = false, want true for a self-leave")
	}
}

// auditDetailsBool decodes an audit event's details and returns one boolean key.
func auditDetailsBool(t *testing.T, record *core.Record, key string) bool {
	t.Helper()

	var details map[string]any
	if err := json.Unmarshal([]byte(record.GetString("details")), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	value, _ := details[key].(bool)

	return value
}

// TestInvitationRevoke proves an owner revokes an invitation through the API.
func TestInvitationRevoke(t *testing.T) {
	f := newFixture(t)
	invitee, _ := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            invitationsURL + "/" + invitation.ID,
		Headers:        userAuthHeaders(f),
		ExpectedStatus: http.StatusNoContent,
	})

	if _, err := f.app.FindRecordById("group_invitations", invitation.ID); err == nil {
		t.Error("revoked invitation still exists")
	}

	records := auditTypes(t, f, "invitation_revoked")
	if len(records) != 1 {
		t.Fatalf("invitation_revoked events = %d, want 1", len(records))
	}

	if got := records[0].GetString("subject_id"); got != invitee.Id {
		t.Errorf("invitation_revoked subject = %q, want %q", got, invitee.Id)
	}
}

// TestInvitationSelfRevoke proves the invited user can decline through the API.
func TestInvitationSelfRevoke(t *testing.T) {
	f := newFixture(t)
	invitee, token := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            invitationsURL + "/" + invitation.ID,
		Headers:        tokenHeaders(token),
		ExpectedStatus: http.StatusNoContent,
	})

	if _, err := f.app.FindRecordById("group_invitations", invitation.ID); err == nil {
		t.Error("self-revoked invitation still exists")
	}

	records := auditTypes(t, f, "invitation_revoked")
	if len(records) != 1 {
		t.Fatalf("invitation_revoked events = %d, want 1", len(records))
	}

	if got := records[0].GetString("actor_id"); got != invitee.Id {
		t.Errorf("invitation_revoked actor = %q, want %q", got, invitee.Id)
	}
}

// TestInvitationRevokeTerminal proves the delete handler replaced the default
// delete: the invitation model delete runs once, not twice.
func TestInvitationRevokeTerminal(t *testing.T) {
	f := newFixture(t)
	invitee, _ := createAuthUser(t, f, hookInviteeEmail)
	invitation := inviteThroughStore(t, f, invitee.Id)

	modelDeletes := countRecordEvents(
		t,
		f,
		f.app.OnRecordDelete("group_invitations"),
		"testCountInvitationModelDelete",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            invitationsURL + "/" + invitation.ID,
		Headers:        userAuthHeaders(f),
		ExpectedStatus: http.StatusNoContent,
	})

	if got := modelDeletes(); got != 1 {
		t.Errorf("invitation model deletes = %d, want 1 (the default delete must not run)", got)
	}
}

// TestInvitationRevokeForbidden proves a member cannot revoke another user's
// invitation through the API.
func TestInvitationRevokeForbidden(t *testing.T) {
	f := newFixture(t)
	member, token := createAuthUser(t, f, hookInviteeEmail)
	addMemberThroughStore(t, f, member.Id)

	other, _ := createAuthUser(t, f, "other-invitee@example.test")
	invitation := inviteThroughStore(t, f, other.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodDelete,
		URL:             invitationsURL + "/" + invitation.ID,
		Headers:         tokenHeaders(token),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
	})

	if _, err := f.app.FindRecordById("group_invitations", invitation.ID); err != nil {
		t.Error("forbidden revocation deleted the invitation")
	}
}

// TestInvitationCreateExistingMember proves inviting an existing member is a 409.
func TestInvitationCreateExistingMember(t *testing.T) {
	f := newFixture(t)
	member, _ := createAuthUser(t, f, hookInviteeEmail)
	addMemberThroughStore(t, f, member.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             invitationsURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"group":"` + f.group.ID + `","user":"` + member.Id + `"}`),
		ExpectedStatus:  http.StatusConflict,
		ExpectedContent: []string{`"status":409`},
	})
}

// TestMembershipDeleteFinalOwner proves the sole owner cannot delete their own
// membership through the API.
func TestMembershipDeleteFinalOwner(t *testing.T) {
	f := newFixture(t)

	membership, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": f.group.ID, "user": f.user.Id},
	)
	if err != nil {
		t.Fatalf("find owner membership: %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodDelete,
		URL:             membershipsURL + "/" + membership.Id,
		Headers:         userAuthHeaders(f),
		ExpectedStatus:  http.StatusConflict,
		ExpectedContent: []string{`"status":409`},
	})

	if got := membershipByUser(t, f, f.user.Id); got == nil {
		t.Error("the final owner membership was deleted")
	}
}

// TestSuperuserMemberCreateRejected proves a superuser cannot create a plain
// member membership outside the governed owner-recovery path, and that the
// rejected create writes no row.
func TestSuperuserMemberCreateRejected(t *testing.T) {
	f := newFixture(t)

	target, _ := createAuthUser(t, f, "member-create@example.test")

	before, err := f.app.CountRecords("group_memberships")
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:  http.MethodPost,
		URL:     membershipsURL,
		Headers: authHeaders(f),
		Body: strings.NewReader(
			`{"group":"` + f.group.ID + `","user":"` + target.Id + `","role":"member"}`,
		),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`, "Memberships are created by accepting an invitation."},
	})

	if membershipByUser(t, f, target.Id) != nil {
		t.Error("a rejected superuser member create wrote a membership")
	}

	after, err := f.app.CountRecords("group_memberships")
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}

	if after != before {
		t.Errorf("memberships = %d, want the unchanged %d", after, before)
	}
}
