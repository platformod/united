// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/store"
)

const credentialsURL = "/api/collections/terraform_credentials/records"

// credentialByGroup loads the credential that belongs to one group.
func credentialByGroup(t *testing.T, f *fixture, groupID string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": groupID},
	)
	if err != nil {
		t.Fatalf("find credential for group %q: %v", groupID, err)
	}

	return record
}

// disableThroughStore disables one credential through the real store.
func disableThroughStore(t *testing.T, f *fixture, credentialID string) {
	t.Helper()

	if err := f.st.SetCredentialEnabled(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, credentialID, false); err != nil {
		t.Fatalf("SetCredentialEnabled(false) error = %v", err)
	}
}

// credentialPatchReader is a PATCH JSON body for one credential.
func credentialPatchReader(body string) *strings.Reader {
	return strings.NewReader(body)
}

// storedPasswordHash reads the credential's password column from SQLite.
func storedPasswordHash(t *testing.T, f *fixture, credentialID string) string {
	t.Helper()

	var stored string

	err := f.app.DB().
		NewQuery("SELECT password FROM terraform_credentials WHERE id = {:id}").
		Bind(dbx.Params{"id": credentialID}).
		Row(&stored)
	if err != nil {
		t.Fatalf("read stored credential password: %v", err)
	}

	return stored
}

// TestRotateReturnsSecretOnce proves the API rotate returns the new secret
// exactly once in the response header, that it authenticates, and that the body,
// database, and audit trail never carry it.
func TestRotateReturnsSecretOnce(t *testing.T) {
	f := newFixture(t)

	group, oldSecret := createGroupThroughStore(t, f, "api-rotation")
	credential := credentialByGroup(t, f, group.ID)

	res := runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"rotate_credential":true}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"id":"` + credential.Id + `"`},
		// Neither the hash, the intent, nor the secret reaches the body.
		NotExpectedContent: []string{"rotate_credential", "password"},
	})

	secrets := res.Header.Values(credentialHeader)
	if len(secrets) != 1 {
		t.Fatalf("%s header count = %d, want exactly 1", credentialHeader, len(secrets))
	}

	newSecret := secrets[0]
	if newSecret == "" {
		t.Fatalf("%s header is empty", credentialHeader)
	}

	assertCredentialSecretShape(t, newSecret)

	if newSecret == oldSecret {
		t.Fatal("rotation returned the old secret")
	}

	if body := readBody(t, res); bytes.Contains(body, []byte(newSecret)) {
		t.Fatal("response body contains the rotated secret")
	}

	assertSecretNotStoredOrAudited(t, f, credential.Id, newSecret)

	if _, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		oldSecret,
	); !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential(old) error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if _, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		newSecret,
	); err != nil {
		t.Fatalf("VerifyCredential(new) error = %v", err)
	}
}

// assertSecretNotStoredOrAudited proves the secret reached neither a stored
// column nor an audit event.
func assertSecretNotStoredOrAudited(t *testing.T, f *fixture, credentialID, secret string) {
	t.Helper()

	if stored := storedPasswordHash(t, f, credentialID); strings.Contains(stored, secret) {
		t.Fatal("stored password column contains the plaintext secret")
	}

	records, err := f.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	for _, record := range records {
		if strings.Contains(record.GetString("details"), secret) {
			t.Fatal("an audit event contains the rotated secret")
		}
	}
}

// TestCredentialRotateTerminal proves the governed rotate handler replaced the
// default update: the credential model update runs once, not twice.
func TestCredentialRotateTerminal(t *testing.T) {
	f := newFixture(t)

	credential := credentialByGroup(t, f, f.group.ID)

	modelUpdates := countRecordEvents(
		t,
		f,
		f.app.OnRecordUpdate("terraform_credentials"),
		"testCountCredentialModelUpdate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"rotate_credential":true}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"id":"` + credential.Id + `"`},
	})

	if got := modelUpdates(); got != 1 {
		t.Errorf("credential model updates = %d, want 1 (the default update must not run)", got)
	}
}

// TestCredentialPatchRejectsDirectFields proves a direct password, username, or
// group write is a 400 and changes nothing.
func TestCredentialPatchRejectsDirectFields(t *testing.T) {
	cases := []struct {
		name    string
		headers func(*fixture) map[string]string
		body    func(*fixture) string
	}{
		{
			name:    "password",
			headers: authHeaders,
			body:    func(*fixture) string { return `{"password":"direct-password-fixture-123456"}` },
		},
		{
			name:    "username",
			headers: userAuthHeaders,
			body:    func(*fixture) string { return `{"username":"tf-forged"}` },
		},
		{
			name:    "group",
			headers: userAuthHeaders,
			body: func(f *fixture) string {
				other, _ := createGroupThroughStore(t, f, "other-group")

				return `{"group":"` + other.ID + `"}`
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			credential := credentialByGroup(t, f, f.group.ID)
			beforeHash := storedPasswordHash(t, f, credential.Id)
			beforeUsername := credential.GetString("username")
			beforeGroup := credential.GetString("group")

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             credentialsURL + "/" + credential.Id,
				Headers:         test.headers(f),
				Body:            credentialPatchReader(test.body(f)),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertDirectPatchChangedNothing(t, f, credential, beforeHash, beforeUsername, beforeGroup)
		})
	}
}

// assertDirectPatchChangedNothing proves a rejected direct write left the
// credential untouched and audited nothing.
func assertDirectPatchChangedNothing(
	t *testing.T,
	f *fixture,
	credential *core.Record,
	beforeHash, beforeUsername, beforeGroup string,
) {
	t.Helper()

	persisted := loadRecord(t, f, "terraform_credentials", credential.Id)

	if got := storedPasswordHash(t, f, credential.Id); got != beforeHash {
		t.Error("a rejected direct write changed the stored password hash")
	}

	if got := persisted.GetString("username"); got != beforeUsername {
		t.Errorf("username = %q, want the unchanged %q", got, beforeUsername)
	}

	if got := persisted.GetString("group"); got != beforeGroup {
		t.Errorf("group = %q, want the unchanged %q", got, beforeGroup)
	}

	if records := auditTypes(t, f, "credential_rotated"); len(records) != 0 {
		t.Errorf("credential_rotated events = %d, want 0", len(records))
	}
}

// TestCredentialPatchRejectsTwoIntents proves an ambiguous update that asks for
// a rotation and a state change is a 400 and changes nothing.
func TestCredentialPatchRejectsTwoIntents(t *testing.T) {
	f := newFixture(t)

	credential := credentialByGroup(t, f, f.group.ID)
	beforeHash := storedPasswordHash(t, f, credential.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"rotate_credential":true,"enabled":false}`),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`},
	})

	persisted := loadRecord(t, f, "terraform_credentials", credential.Id)

	if !persisted.GetBool("enabled") {
		t.Error("a rejected two-intent update disabled the credential")
	}

	if got := storedPasswordHash(t, f, credential.Id); got != beforeHash {
		t.Error("a rejected two-intent update rotated the password")
	}

	if records := auditTypes(t, f, "credential_rotated"); len(records) != 0 {
		t.Errorf("credential_rotated events = %d, want 0", len(records))
	}
}

// TestCredentialPatchRejectsNoIntent proves an empty or false-only update is a
// 400 instead of a silent no-op.
func TestCredentialPatchRejectsNoIntent(t *testing.T) {
	for name, body := range map[string]string{
		"empty":        `{}`,
		"rotate false": `{"rotate_credential":false}`,
		"enable no-op": `{"enabled":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)

			credential := credentialByGroup(t, f, f.group.ID)

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             credentialsURL + "/" + credential.Id,
				Headers:         userAuthHeaders(f),
				Body:            credentialPatchReader(body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			if records := auditTypes(t, f, "credential_rotated"); len(records) != 0 {
				t.Errorf("credential_rotated events = %d, want 0", len(records))
			}
		})
	}
}

// TestRotateWithoutEnabledKeepsEnabled proves an absent enabled field is not
// mistaken for false: a rotate-only status keeps the credential enabled.
func TestRotateWithoutEnabledKeepsEnabled(t *testing.T) {
	f := newFixture(t)

	group, oldSecret := createGroupThroughStore(t, f, "rotate-only")
	credential := credentialByGroup(t, f, group.ID)

	res := runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"rotate_credential":true}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"enabled":true`},
		// The old secret never appears; the body carries no password.
		NotExpectedContent: []string{oldSecret, "password"},
	})

	secrets := res.Header.Values(credentialHeader)
	if len(secrets) != 1 {
		t.Fatalf("%s header count = %d, want exactly 1", credentialHeader, len(secrets))
	}

	persisted := loadRecord(t, f, "terraform_credentials", credential.Id)

	if !persisted.GetBool("enabled") {
		t.Error("rotate-only update left the credential disabled")
	}

	if !persisted.GetDateTime("disabled_at").IsZero() {
		t.Error("rotate-only update set disabled_at")
	}

	if _, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		secrets[0],
	); err != nil {
		t.Fatalf("VerifyCredential(new) error = %v", err)
	}
}

// TestCredentialDisableAndEnableAPI proves the API disables and re-enables a
// credential, preserving the password across the transition.
func TestCredentialDisableAndEnableAPI(t *testing.T) {
	t.Run("disable", testCredentialDisableAPI)
	t.Run("enable", testCredentialEnableAPI)
}

// testCredentialDisableAPI disables a credential through the API.
func testCredentialDisableAPI(t *testing.T) {
	t.Helper()

	f := newFixture(t)

	group, secret := createGroupThroughStore(t, f, "api-disable")
	credential := credentialByGroup(t, f, group.ID)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"enabled":false}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"enabled":false`},
	})

	persisted := loadRecord(t, f, "terraform_credentials", credential.Id)

	if persisted.GetBool("enabled") {
		t.Error("disabled credential enabled = true, want false")
	}

	if persisted.GetDateTime("disabled_at").IsZero() {
		t.Error("disabled credential disabled_at is empty")
	}

	if _, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		secret,
	); !errors.Is(err, store.ErrInvalidCredential) {
		t.Fatalf("VerifyCredential() while disabled error = %v, want %v", err, store.ErrInvalidCredential)
	}

	if records := auditTypes(t, f, "credential_disabled"); len(records) != 1 {
		t.Errorf("credential_disabled events = %d, want 1", len(records))
	}
}

// testCredentialEnableAPI re-enables a disabled credential through the API.
func testCredentialEnableAPI(t *testing.T) {
	t.Helper()

	f := newFixture(t)

	group, secret := createGroupThroughStore(t, f, "api-enable")
	credential := credentialByGroup(t, f, group.ID)

	disableThroughStore(t, f, credential.Id)

	beforeHash := storedPasswordHash(t, f, credential.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         userAuthHeaders(f),
		Body:            credentialPatchReader(`{"enabled":true}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"enabled":true`},
	})

	persisted := loadRecord(t, f, "terraform_credentials", credential.Id)

	if !persisted.GetBool("enabled") {
		t.Error("re-enabled credential enabled = false, want true")
	}

	if got := storedPasswordHash(t, f, credential.Id); got != beforeHash {
		t.Error("re-enabling changed the stored password hash")
	}

	if _, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		secret,
	); err != nil {
		t.Fatalf("VerifyCredential() after re-enable error = %v", err)
	}

	if records := auditTypes(t, f, "credential_enabled"); len(records) != 1 {
		t.Errorf("credential_enabled events = %d, want 1", len(records))
	}
}

// TestCredentialNonOwnerForbiddenAPI proves a plain member cannot rotate or
// disable a credential through the API.
func TestCredentialNonOwnerForbiddenAPI(t *testing.T) {
	f := newFixture(t)

	member, token := createAuthUser(t, f, hookInviteeEmail)
	addMemberThroughStore(t, f, member.Id)

	credential := credentialByGroup(t, f, f.group.ID)
	beforeHash := storedPasswordHash(t, f, credential.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             credentialsURL + "/" + credential.Id,
		Headers:         tokenHeaders(token),
		Body:            credentialPatchReader(`{"rotate_credential":true}`),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
	})

	if got := storedPasswordHash(t, f, credential.Id); got != beforeHash {
		t.Error("a non-owner request rotated the credential")
	}

	if records := auditTypes(t, f, "credential_rotated"); len(records) != 0 {
		t.Errorf("credential_rotated events = %d, want 0", len(records))
	}
}
