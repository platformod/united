// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/store"
)

const (
	usersURL     = "/api/collections/users/records"
	authPassURL  = "/api/collections/users/auth-with-password"
	authRefresh  = "/api/collections/users/auth-refresh"
	coOwnerEmail = "co-owner@example.test"
	guestEmail   = "guest@example.test"
	guestPass    = "guest-password-1234567890"
)

// addOwnerMembership adds an owner membership directly for a fixture group.
func addOwnerMembership(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		t.Fatalf("find group_memberships collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", f.group.ID)
	record.Set("user", userID)
	record.Set("role", "owner")

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save owner membership: %v", err)
	}

	return record
}

// setGroupStatusFor sets one group's status directly.
func setGroupStatusFor(t *testing.T, f *fixture, groupID, status string) {
	t.Helper()

	record, err := f.app.FindRecordById("groups", groupID)
	if err != nil {
		t.Fatalf("find group %q: %v", groupID, err)
	}

	record.Set("status", status)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save group status %q: %v", status, err)
	}
}

// disableUserDirectly flips the disabled flag without rotating the token key.
func disableUserDirectly(t *testing.T, f *fixture, userID string, disabled bool) {
	t.Helper()

	record, err := f.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find user %q: %v", userID, err)
	}

	record.Set("disabled", disabled)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save disabled=%t: %v", disabled, err)
	}
}

// findUserByID loads one user record.
func findUserByID(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find user %q: %v", userID, err)
	}

	return record
}

// addActiveCoOwner seeds a second enabled owner so the fixture owner is not the
// final owner.
func addActiveCoOwner(t *testing.T, f *fixture) *core.Record {
	t.Helper()

	co := createUser(t, f.app, coOwnerEmail, fixtureOwnerPass)

	return addOwnerMembership(t, f, co.Id)
}

// ownerActor returns the fixture owner's store actor.
func ownerActor(f *fixture) store.Actor {
	return store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID}
}

// loginScenario builds a password login scenario for the fixture owner.
func loginScenario(status int) pbtests.ApiScenario {
	scenario := pbtests.ApiScenario{
		Method:         http.MethodPost,
		URL:            authPassURL,
		Body:           strings.NewReader(`{"identity":"` + fixtureOwnerEmail + `","password":"` + fixtureOwnerPass + `"}`),
		ExpectedStatus: status,
	}

	if status == http.StatusOK {
		scenario.ExpectedContent = []string{`"token"`}
	} else {
		scenario.ExpectedContent = []string{`"status":` + strconv.Itoa(status)}
	}

	return scenario
}

// disabledPatch builds the deactivation request used by the final-owner tests.
func disabledPatch(f *fixture) pbtests.ApiScenario {
	return pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             usersURL + "/" + f.user.Id,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"disabled":true}`),
		ExpectedStatus:  http.StatusConflict,
		ExpectedContent: []string{`"status":409`},
	}
}

// TestDeactivateBarsAuthentication proves a password login fails with 401 after
// deactivation.
func TestDeactivateBarsAuthentication(t *testing.T) {
	f := newFixture(t)
	addActiveCoOwner(t, f)

	if err := f.st.DeactivateUser(context.Background(), ownerActor(f), f.user.Id); err != nil {
		t.Fatalf("DeactivateUser() error = %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             authPassURL,
		Body:            strings.NewReader(`{"identity":"` + fixtureOwnerEmail + `","password":"` + fixtureOwnerPass + `"}`),
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
	})
}

// TestDeactivateRevokesSessions proves a token minted before deactivation fails
// on its next use with 401.
func TestDeactivateRevokesSessions(t *testing.T) {
	f := newFixture(t)
	addActiveCoOwner(t, f)

	if err := f.st.DeactivateUser(context.Background(), ownerActor(f), f.user.Id); err != nil {
		t.Fatalf("DeactivateUser() error = %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             authRefresh,
		Headers:         userAuthHeaders(f),
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
	})
}

// TestDisabledLoginDoesNotEnumerate proves a disabled account yields a custom
// 401 only for its correct password; a wrong password is indistinguishable from
// an unknown user.
func TestDisabledLoginDoesNotEnumerate(t *testing.T) {
	login := func(f *fixture, identity, password string, status int) []byte {
		t.Helper()

		res := runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             authPassURL,
			Body:            strings.NewReader(`{"identity":"` + identity + `","password":"` + password + `"}`),
			ExpectedStatus:  status,
			ExpectedContent: []string{`"status":` + strconv.Itoa(status)},
		})

		return readBody(t, res)
	}

	t.Run("correct password is 401", func(t *testing.T) {
		f := newFixture(t)
		addActiveCoOwner(t, f)

		if err := f.st.DeactivateUser(context.Background(), ownerActor(f), f.user.Id); err != nil {
			t.Fatalf("DeactivateUser() error = %v", err)
		}

		login(f, fixtureOwnerEmail, fixtureOwnerPass, http.StatusUnauthorized)
	})

	t.Run("wrong password matches an unknown user", func(t *testing.T) {
		disabled := newFixture(t)
		addActiveCoOwner(t, disabled)

		if err := disabled.st.DeactivateUser(
			context.Background(),
			ownerActor(disabled),
			disabled.user.Id,
		); err != nil {
			t.Fatalf("DeactivateUser() error = %v", err)
		}

		disabledBody := login(disabled, fixtureOwnerEmail, "wrong-password-1234567890", http.StatusBadRequest)
		unknownBody := login(newFixture(t), "nobody@example.test", "wrong-password-1234567890", http.StatusBadRequest)

		if !bytes.Equal(disabledBody, unknownBody) {
			t.Errorf(
				"disabled body = %s, unknown body = %s; want identical responses",
				disabledBody,
				unknownBody,
			)
		}
	})
}

// TestFinalOwnerCannotDeactivate proves the last active owner cannot deactivate
// while the group is active or pending retirement, and a disabled co-owner does
// not count.
func TestFinalOwnerCannotDeactivate(t *testing.T) {
	t.Run("active group", func(t *testing.T) {
		f := newFixture(t)
		runScenario(t, f, disabledPatch(f))
	})

	t.Run("pending retirement", func(t *testing.T) {
		f := newFixture(t)
		setGroupStatusFor(t, f, f.group.ID, "pending_retirement")
		runScenario(t, f, disabledPatch(f))
	})

	t.Run("disabled co-owner does not count", func(t *testing.T) {
		f := newFixture(t)

		co := createUser(t, f.app, coOwnerEmail, fixtureOwnerPass)
		addOwnerMembership(t, f, co.Id)
		disableUserDirectly(t, f, co.Id, true)

		runScenario(t, f, disabledPatch(f))

		if findUserByID(t, f, f.user.Id).GetBool("disabled") {
			t.Error("the final owner was deactivated")
		}
	})
}

// TestFinalOwnerCannotDelete proves the last active owner cannot delete their
// account while the group is active or pending retirement.
func TestFinalOwnerCannotDelete(t *testing.T) {
	remove := func(t *testing.T, f *fixture) {
		t.Helper()

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodDelete,
			URL:             usersURL + "/" + f.user.Id,
			Headers:         userAuthHeaders(f),
			ExpectedStatus:  http.StatusConflict,
			ExpectedContent: []string{`"status":409`},
		})
	}

	t.Run("active group", func(t *testing.T) {
		f := newFixture(t)
		remove(t, f)

		if _, err := f.app.FindRecordById("users", f.user.Id); err != nil {
			t.Fatalf("final owner was deleted: %v", err)
		}
	})

	t.Run("pending retirement", func(t *testing.T) {
		f := newFixture(t)
		setGroupStatusFor(t, f, f.group.ID, "pending_retirement")
		remove(t, f)
	})
}

// TestFinalOwnerAllowedWhileGroupSuspended proves the same operations succeed
// once the group is suspended, because exceptional recovery exists.
func TestFinalOwnerAllowedWhileGroupSuspended(t *testing.T) {
	t.Run("deactivate", func(t *testing.T) {
		f := newFixture(t)
		setGroupStatusFor(t, f, f.group.ID, "suspended")

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + f.user.Id,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"disabled":true}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"disabled":true`},
		})

		if !findUserByID(t, f, f.user.Id).GetBool("disabled") {
			t.Error("user disabled = false, want true")
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := newFixture(t)
		setGroupStatusFor(t, f, f.group.ID, "suspended")

		runScenario(t, f, pbtests.ApiScenario{
			Method:         http.MethodDelete,
			URL:            usersURL + "/" + f.user.Id,
			Headers:        userAuthHeaders(f),
			ExpectedStatus: http.StatusNoContent,
		})

		if _, err := f.app.FindRecordById("users", f.user.Id); err == nil {
			t.Error("user record still exists after delete")
		}
	})
}

// TestReactivationSuperuserOnly proves a user cannot reactivate themselves, a
// superuser can, and the reactivated user signs in again.
func TestReactivationSuperuserOnly(t *testing.T) {
	t.Run("self is denied", func(t *testing.T) {
		f := newFixture(t)
		disableUserDirectly(t, f, f.user.Id, true)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + f.user.Id,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"disabled":false}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})
	})

	t.Run("superuser reactivates", func(t *testing.T) {
		f := newFixture(t)
		disableUserDirectly(t, f, f.user.Id, true)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + f.user.Id,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"disabled":false}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"disabled":false`},
		})

		if findUserByID(t, f, f.user.Id).GetBool("disabled") {
			t.Error("superuser reactivation left the user disabled")
		}
	})

	t.Run("signs in after reactivation", func(t *testing.T) {
		f := newFixture(t)
		disableUserDirectly(t, f, f.user.Id, true)

		if err := f.st.ActivateUser(
			context.Background(),
			store.Actor{Type: "superuser", ID: f.superuser.Id, RequestID: fixtureRequestID},
			f.user.Id,
		); err != nil {
			t.Fatalf("ActivateUser() error = %v", err)
		}

		runScenario(t, f, loginScenario(http.StatusOK))
	})
}

// TestSelfUpdateFieldAllowlist proves the self-update allowlist and the
// other-user rejection.
//
//nolint:funlen // Each allowlisted field and rejection reads as one case.
func TestSelfUpdateFieldAllowlist(t *testing.T) {
	//nolint:govet // The table entries are independent subtests.
	cases := []struct {
		name      string
		body      string
		status    int
		contains  string
		unchanged bool
	}{
		{name: "name", body: `{"name":"Ada"}`, status: http.StatusOK, contains: `"name":"Ada"`},
		{
			name:     "email",
			body:     `{"email":"ada@example.test"}`,
			status:   http.StatusOK,
			contains: `"email":"ada@example.test"`,
		},
		{name: "password", body: `{"password":"` + guestPass + `"}`, status: http.StatusOK, contains: `"id":"`},
		{name: "disabled true", body: `{"disabled":true}`, status: http.StatusOK, contains: `"disabled":true`},
		{
			name:      "verified",
			body:      `{"verified":true}`,
			status:    http.StatusBadRequest,
			contains:  `"status":400`,
			unchanged: true,
		},
		{
			name:      "tokenKey",
			body:      `{"tokenKey":"forged"}`,
			status:    http.StatusBadRequest,
			contains:  `"status":400`,
			unchanged: true,
		},
		{
			name:      "emailVisibility",
			body:      `{"emailVisibility":true}`,
			status:    http.StatusBadRequest,
			contains:  `"status":400`,
			unchanged: true,
		},
		{
			name:      "relation",
			body:      `{"groups":"forged"}`,
			status:    http.StatusBadRequest,
			contains:  `"status":400`,
			unchanged: true,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			target, token := createAuthUser(t, f, "self-update@example.test")
			before := findUserByID(t, f, target.Id).FieldsData()

			scenario := pbtests.ApiScenario{
				Method:         http.MethodPatch,
				URL:            usersURL + "/" + target.Id,
				Headers:        tokenHeaders(token),
				Body:           strings.NewReader(test.body),
				ExpectedStatus: test.status,
			}
			if test.contains != "" {
				scenario.ExpectedContent = []string{test.contains}
			}

			runScenario(t, f, scenario)

			if test.name == "password" {
				if !findUserByID(t, f, target.Id).ValidatePassword(guestPass) {
					t.Error("the password change did not apply")
				}
			}

			if test.unchanged {
				after := findUserByID(t, f, target.Id).FieldsData()
				if !reflect.DeepEqual(before, after) {
					t.Errorf("rejected update changed the record: before %v, after %v", before, after)
				}
			}
		})
	}

	t.Run("disabled false by user", func(t *testing.T) {
		f := newFixture(t)
		target, token := createAuthUser(t, f, "self-update@example.test")
		disableUserDirectly(t, f, target.Id, true)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + target.Id,
			Headers:         tokenHeaders(token),
			Body:            strings.NewReader(`{"disabled":false}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})
	})

	t.Run("another user", func(t *testing.T) {
		f := newFixture(t)
		_, token := createAuthUser(t, f, "self-update@example.test")
		before := findUserByID(t, f, f.user.Id).FieldsData()

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + f.user.Id,
			Headers:         tokenHeaders(token),
			Body:            strings.NewReader(`{"name":"Evil"}`),
			ExpectedStatus:  http.StatusNotFound,
			ExpectedContent: []string{`"status":404`},
		})

		after := findUserByID(t, f, f.user.Id).FieldsData()
		if !reflect.DeepEqual(before, after) {
			t.Error("another user's record was changed")
		}
	})

	t.Run("superuser verifies", func(t *testing.T) {
		f := newFixture(t)
		target, _ := createAuthUser(t, f, "unverified@example.test")

		target.SetVerified(false)

		if err := f.app.Save(target); err != nil {
			t.Fatalf("unverify target: %v", err)
		}

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             usersURL + "/" + target.Id,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"verified":true}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"verified":true`},
		})

		if !findUserByID(t, f, target.Id).Verified() {
			t.Error("superuser verification did not apply")
		}
	})
}

// TestExceptionalOwnerRecovery proves a superuser promotes an existing member
// and adds an existing user as owner while the group is suspended, that the
// audit event is owner_recovered, and that an active group is denied.
//
//nolint:funlen // The promote, add, and denied paths read as one recovery story.
func TestExceptionalOwnerRecovery(t *testing.T) {
	t.Run("promote existing member", func(t *testing.T) {
		f := newFixture(t)

		member, _ := createAuthUser(t, f, "recover-member@example.test")
		membership := addMemberThroughStore(t, f, member.Id)

		setGroupStatusFor(t, f, f.group.ID, "suspended")

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             membershipsURL + "/" + membership.ID,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"role":"owner"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"role":"owner"`},
		})

		if got := membershipByUser(t, f, member.Id).GetString("role"); got != "owner" {
			t.Errorf("promoted role = %q, want owner", got)
		}

		if events := auditTypes(t, f, "owner_recovered"); len(events) != 1 {
			t.Errorf("owner_recovered events = %d, want 1", len(events))
		}

		if events := auditTypes(t, f, "membership_role_changed"); len(events) != 0 {
			t.Errorf("membership_role_changed events = %d, want 0", len(events))
		}
	})

	t.Run("add existing user", func(t *testing.T) {
		f := newFixture(t)

		added, _ := createAuthUser(t, f, "recover-added@example.test")

		setGroupStatusFor(t, f, f.group.ID, "suspended")

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             membershipsURL,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"group":"` + f.group.ID + `","user":"` + added.Id + `","role":"owner"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"role":"owner"`},
		})

		recovered := membershipByUser(t, f, added.Id)
		if recovered == nil || recovered.GetString("role") != "owner" {
			t.Fatal("the existing user was not added as owner")
		}

		events := auditTypes(t, f, "owner_recovered")
		if len(events) != 1 {
			t.Fatalf("owner_recovered events = %d, want 1", len(events))
		}

		if !strings.Contains(events[0].GetString("details"), added.Id) {
			t.Error("owner_recovered details do not name the recovered user")
		}
	})

	t.Run("active group is denied", func(t *testing.T) {
		f := newFixture(t)

		added, _ := createAuthUser(t, f, "recover-added@example.test")

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             membershipsURL,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"group":"` + f.group.ID + `","user":"` + added.Id + `","role":"owner"}`),
			ExpectedStatus:  http.StatusConflict,
			ExpectedContent: []string{`"status":409`},
		})

		if err := f.st.RecoverOwner(
			context.Background(),
			store.Actor{Type: "superuser", ID: f.superuser.Id, RequestID: fixtureRequestID},
			f.group.ID,
			added.Id,
		); !errors.Is(err, store.ErrConflict) {
			t.Errorf("RecoverOwner(active) error = %v, want %v", err, store.ErrConflict)
		}
	})
}

// TestRegistrationOpenAfterSlice3 proves anonymous registration returns 200,
// creates an unverified enabled user, and grants no group.
func TestRegistrationOpenAfterSlice3(t *testing.T) {
	f := newFixture(t)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             usersURL,
		Body:            registrationBody(guestEmail),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"verified":false`},
	})

	guest, err := f.app.FindAuthRecordByEmail("users", guestEmail)
	if err != nil {
		t.Fatalf("find registered user: %v", err)
	}

	if guest.GetBool("disabled") {
		t.Error("registered user disabled = true, want false")
	}

	if guest.Verified() {
		t.Error("registered user verified = true, want false")
	}
}

// TestGuestRegistrationCreatesNoGroup proves registration adds no group,
// membership, or invitation.
func TestGuestRegistrationCreatesNoGroup(t *testing.T) {
	f := newFixture(t)

	groupsBefore, err := f.app.CountRecords("groups")
	if err != nil {
		t.Fatalf("count groups: %v", err)
	}

	membershipsBefore, err := f.app.CountRecords("group_memberships")
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             usersURL,
		Body:            registrationBody(guestEmail),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"verified":false`},
	})

	groupsAfter, err := f.app.CountRecords("groups")
	if err != nil {
		t.Fatalf("count groups: %v", err)
	}

	membershipsAfter, err := f.app.CountRecords("group_memberships")
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}

	if groupsAfter != groupsBefore {
		t.Errorf("groups = %d, want the unchanged %d", groupsAfter, groupsBefore)
	}

	if membershipsAfter != membershipsBefore {
		t.Errorf("memberships = %d, want the unchanged %d", membershipsAfter, membershipsBefore)
	}

	guest, err := f.app.FindAuthRecordByEmail("users", guestEmail)
	if err != nil {
		t.Fatalf("find registered user: %v", err)
	}

	if _, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"user = {:user}",
		dbx.Params{"user": guest.Id},
	); err == nil {
		t.Error("guest registration created a membership")
	}

	if _, err := f.app.FindFirstRecordByFilter(
		"group_invitations",
		"user = {:user}",
		dbx.Params{"user": guest.Id},
	); err == nil {
		t.Error("guest registration created an invitation")
	}
}

// TestRegistrationEmailUsesConfiguredSender proves the verification email uses
// the configured Meta sender, never the placeholder address.
func TestRegistrationEmailUsesConfiguredSender(t *testing.T) {
	f := newFixture(t)

	const senderAddress = "united@example.test"

	settings := f.app.Settings()
	settings.Meta.SenderName = "United"
	settings.Meta.SenderAddress = senderAddress

	if err := f.app.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             usersURL,
		Body:            registrationBody(guestEmail),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"verified":false`},
	})

	if got := f.app.TestMailer.TotalSend(); got == 0 {
		t.Fatal("registration sent no verification email")
	}

	message := f.app.TestMailer.LastMessage()

	if message.From.Address == "no-reply@example.com" {
		t.Fatal("verification email used the placeholder sender")
	}

	if message.From.Address != senderAddress {
		t.Errorf("sender address = %q, want %q", message.From.Address, senderAddress)
	}

	if len(message.To) == 0 || message.To[0].Address != guestEmail {
		t.Errorf("recipient = %v, want %q", message.To, guestEmail)
	}
}

// registrationBody builds one generic registration request body.
func registrationBody(email string) *strings.Reader {
	return strings.NewReader(
		`{"email":"` + email + `","password":"` + guestPass + `","passwordConfirm":"` + guestPass + `"}`,
	)
}
