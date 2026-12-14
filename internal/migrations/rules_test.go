// SPDX-License-Identifier: MPL-2.0

package migrations_test

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

// The rule expressions stored by 202611210002_rules.go. They are duplicated
// here on purpose: an edit to the migration that widens access must fail this
// test instead of silently passing.
const (
	documentedMemberTemplate = `@collection.group_memberships:m.user ?= @request.auth.id` +
		` && @collection.group_memberships:m.group ?= %s`
	documentedOwnerTemplate = `@collection.group_memberships:o.user ?= @request.auth.id` +
		` && @collection.group_memberships:o.group ?= %s` +
		` && @collection.group_memberships:o.role ?= "owner"`
	documentedSelfRule = `id = @request.auth.id`
	documentedAuthRule = `@request.auth.id != ""`

	// fixturePasswordHash is a valid bcrypt hash of "123456". Test users never
	// authenticate with a password; the raw hash satisfies the required field
	// without paying bcrypt cost for every seeded principal.
	fixturePasswordHash = "$2a$10$.5Elh8fgxypNUWhpUUr/xOa2sZm0VIaE0qWuGGl9otUfobb46T1Pq" //nolint:gosec // Not a secret.
)

// principalRole identifies one of the principals the matrix exercises.
type principalRole int

const (
	principalAnonymous principalRole = iota
	principalNonMember
	principalMember
	principalMemberBoth
	principalOwner
	principalCrossOwner
	principalSuperuser
)

// allPrincipals is the matrix's principal order.
var allPrincipals = []principalRole{
	principalAnonymous,
	principalNonMember,
	principalMember,
	principalMemberBoth,
	principalOwner,
	principalCrossOwner,
	principalSuperuser,
}

func (p principalRole) String() string {
	switch p {
	case principalAnonymous:
		return "anonymous"
	case principalNonMember:
		return "verified-non-member"
	case principalMember:
		return "member"
	case principalMemberBoth:
		return "member-of-both"
	case principalOwner:
		return "owner"
	case principalCrossOwner:
		return "owner-a-member-b"
	case principalSuperuser:
		return "superuser"
	}

	return "unknown"
}

// action identifies one of the five record API operations.
type action string

const (
	actionList   action = "list"
	actionView   action = "view"
	actionCreate action = "create"
	actionUpdate action = "update"
	actionDelete action = "delete"
)

func (a action) requestEvent() string {
	switch a {
	case actionList:
		return "OnRecordsListRequest"
	case actionView:
		return "OnRecordViewRequest"
	case actionCreate:
		return "OnRecordCreateRequest"
	case actionUpdate:
		return "OnRecordUpdateRequest"
	case actionDelete:
		return "OnRecordDeleteRequest"
	}

	return ""
}

// rulesFixture holds one seeded template app and the records the matrix needs.
//
// PocketBase's test router binds its UI extension routes to OnServe on every
// ApiScenario, so one app can serve only one request. Each scenario therefore
// runs against a fresh clone of the seeded template.
type rulesFixture struct {
	t *testing.T

	template *pbtests.TestApp
	deps     *wire.Deps

	groupA *core.Record
	groupB *core.Record

	users  map[principalRole]*core.Record
	tokens map[principalRole]string

	membershipOwnerA  *core.Record
	membershipMemberA *core.Record
	membershipBothA   *core.Record
	membershipBothB   *core.Record

	membershipCrossOwnerA *core.Record
	membershipCrossOwnerB *core.Record
}

// newRulesFixture builds a seeded template with two groups, a user in both, a
// verified non-member, a member, an owner, an owner of A who is a member of B,
// and a superuser.
func newRulesFixture(t *testing.T) *rulesFixture {
	t.Helper()

	app, deps := integration.NewApp(t)

	// Initialize the key sentinel before any group holds a wrapped key, exactly
	// as serve mode does. The sentinel is cloned into every scenario app.
	if err := wire.KeyGate(app, deps.Config); err != nil {
		t.Fatalf("wire.KeyGate() error = %v", err)
	}

	fx := &rulesFixture{
		t:        t,
		template: app,
		deps:     deps,
		users:    make(map[principalRole]*core.Record),
		tokens:   make(map[principalRole]string),
	}

	fx.groupA = fx.saveGroup("matrix-a")
	fx.groupB = fx.saveGroup("matrix-b")

	fx.users[principalNonMember] = fx.saveUser("non-member@example.com")
	fx.users[principalMember] = fx.saveUser("member@example.com")
	fx.users[principalMemberBoth] = fx.saveUser("member-both@example.com")
	fx.users[principalOwner] = fx.saveUser("owner@example.com")
	fx.users[principalCrossOwner] = fx.saveUser("owner-a-member-b@example.com")

	fx.membershipOwnerA = fx.saveMembership(fx.users[principalOwner], fx.groupA, "owner")
	fx.membershipMemberA = fx.saveMembership(fx.users[principalMember], fx.groupA, "member")
	fx.membershipBothA = fx.saveMembership(fx.users[principalMemberBoth], fx.groupA, "member")
	fx.membershipBothB = fx.saveMembership(fx.users[principalMemberBoth], fx.groupB, "member")
	fx.membershipCrossOwnerA = fx.saveMembership(fx.users[principalCrossOwner], fx.groupA, "owner")
	fx.membershipCrossOwnerB = fx.saveMembership(fx.users[principalCrossOwner], fx.groupB, "member")

	for _, p := range []principalRole{
		principalNonMember,
		principalMember,
		principalMemberBoth,
		principalOwner,
		principalCrossOwner,
	} {
		fx.tokens[p] = fx.authToken(fx.users[p])
	}

	superuser := fx.saveSuperuser("root@example.com")
	fx.users[principalSuperuser] = superuser
	fx.tokens[principalSuperuser] = fx.authToken(superuser)

	return fx
}

// newApp clones the seeded template into an isolated app for one scenario and
// rebinds the composition root so /api and the key gate behave as in serve.
func (fx *rulesFixture) newApp(t *testing.T) *pbtests.TestApp {
	t.Helper()

	// Fold the template's write-ahead log into the main database so the clone
	// is a consistent snapshot. Seed writes have finished at this point.
	if _, err := fx.template.DB().NewQuery("PRAGMA wal_checkpoint(TRUNCATE)").Execute(); err != nil {
		t.Fatalf("wal_checkpoint error = %v", err)
	}

	app, err := pbtests.NewTestApp(fx.template.DataDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)

	if err := wire.Register(app, *fx.deps); err != nil {
		t.Fatalf("wire.Register() error = %v", err)
	}

	// Hidden fields are stripped from non-superuser API requests. Group
	// creation supplies its wrapped data key from the server-side creation
	// flow, so this fixture hook provides it; the create rule itself still
	// decides the request.
	app.OnRecordCreateRequest("groups").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id: "testRulesGroupsWrappedKey",
		Func: func(e *core.RecordRequestEvent) error {
			if e.Record.GetString("wrapped_key") == "" {
				e.Record.Set("wrapped_key", "fixture-wrapped-key")
			}

			return e.Next()
		},
	})

	return app
}

func (fx *rulesFixture) mustSave(record *core.Record) *core.Record {
	fx.t.Helper()

	if err := fx.template.Save(record); err != nil {
		fx.t.Fatalf("save %s: %v", record.Collection().Name, err)
	}

	return record
}

func (fx *rulesFixture) collection(name string) *core.Collection {
	fx.t.Helper()

	collection, err := fx.template.FindCollectionByNameOrId(name)
	if err != nil {
		fx.t.Fatalf("FindCollectionByNameOrId(%q) error = %v", name, err)
	}

	return collection
}

func (fx *rulesFixture) saveGroup(name string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("groups"))
	record.Set("name", name)
	record.Set("status", "active")
	record.Set("wrapped_key", "fixture-wrapped-key")

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveUser(email string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("users"))
	record.SetEmail(email)
	record.SetVerified(true)
	record.SetIfFieldExists("password", fixturePasswordHash)

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveSuperuser(email string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection(core.CollectionNameSuperusers))
	record.SetEmail(email)
	record.SetIfFieldExists("password", fixturePasswordHash)

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveMembership(user, group *core.Record, role string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("group_memberships"))
	record.Set("user", user.Id)
	record.Set("group", group.Id)
	record.Set("role", role)

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveInvitation(group, user *core.Record) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("group_invitations"))
	record.Set("group", group.Id)
	record.Set("user", user.Id)
	record.Set("email", user.Email())
	record.Set("invited_by", fx.users[principalOwner].Id)
	record.Set("status", "pending")
	record.Set("expires_at", time.Now().UTC().Add(24*time.Hour))

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveCredential(group *core.Record, username string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("terraform_credentials"))
	record.Set("group", group.Id)
	record.Set("username", username)
	record.Set("password", strings.Repeat("c", 32))
	record.Set("enabled", true)
	record.Set("issued_at", time.Now().UTC())

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveState(group *core.Record, name string) *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("logical_states"))
	record.Set("group", group.Id)
	record.Set("name", name)
	record.Set("status", "empty")

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveVersion(state *core.Record) *core.Record {
	fx.t.Helper()

	file, err := filesystem.NewFileFromBytes([]byte("{}"), "state.json")
	if err != nil {
		fx.t.Fatalf("filesystem.NewFileFromBytes() error = %v", err)
	}

	record := core.NewRecord(fx.collection("state_versions"))
	record.Set("logical_state", state.Id)
	record.Set("file", file)
	record.Set("plaintext_bytes", 2)
	record.Set("sha256", strings.Repeat("a", 64))

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveAuditEvent() *core.Record {
	fx.t.Helper()

	record := core.NewRecord(fx.collection("audit_events"))
	record.Set("event_type", "matrix.event")
	record.Set("schema_version", 1)
	record.Set("actor_type", "system")
	record.Set("actor_id", "system")
	record.Set("subject_type", "matrix")
	record.Set("subject_id", "matrix")

	return fx.mustSave(record)
}

func (fx *rulesFixture) saveRetiredGroup(groupID, username string) *core.Record {
	fx.t.Helper()

	now := time.Now().UTC()
	record := core.NewRecord(fx.collection("retired_groups"))
	record.Set("group_id", groupID)
	record.Set("credential_username", username)
	record.Set("created", now)
	record.Set("retirement_requested_at", now)
	record.Set("purged_at", now)

	return fx.mustSave(record)
}

func (fx *rulesFixture) authToken(record *core.Record) string {
	fx.t.Helper()

	token, err := record.NewAuthToken()
	if err != nil {
		fx.t.Fatalf("NewAuthToken() error = %v", err)
	}

	return token
}

// expected describes one API scenario outcome.
type expected struct {
	status      int
	contains    []string
	notContains []string
	events      map[string]int
}

func quotedID(id string) string {
	return `"id":"` + id + `"`
}

func allow(action action, ids ...string) expected {
	e := expected{
		status: http.StatusOK,
		events: map[string]int{action.requestEvent(): 1},
	}
	for _, id := range ids {
		e.contains = append(e.contains, quotedID(id))
	}

	if len(e.contains) == 0 {
		e.contains = []string{`"collectionId"`}
	}

	return e
}

func allowList(ids ...string) expected {
	e := expected{
		status:   http.StatusOK,
		contains: []string{`"collectionId"`},
		events:   map[string]int{"OnRecordsListRequest": 1},
	}
	for _, id := range ids {
		e.contains = append(e.contains, quotedID(id))
	}

	return e
}

func listWithout(ids ...string) expected {
	e := expected{status: http.StatusOK}
	for _, id := range ids {
		e.notContains = append(e.notContains, quotedID(id))
	}

	return e
}

// allowListWithout allows the list but proves the excluded records stay hidden.
func allowListWithout(present string, absent ...string) expected {
	e := allowList(present)
	for _, id := range absent {
		e.notContains = append(e.notContains, quotedID(id))
	}

	return e
}

func allowDelete() expected {
	return expected{
		status: http.StatusNoContent,
		events: map[string]int{"OnRecordDeleteRequest": 1},
	}
}

func denied(status int) expected {
	return expected{
		status:   status,
		contains: []string{fmt.Sprintf(`"status":%d`, status)},
	}
}

func viewDenied() expected   { return denied(http.StatusNotFound) }
func updateDenied() expected { return denied(http.StatusNotFound) }
func createDenied() expected { return denied(http.StatusBadRequest) }
func forbidden() expected    { return denied(http.StatusForbidden) }

func jsonBody(body string) func() (io.Reader, string) {
	return func() (io.Reader, string) {
		return strings.NewReader(body), "application/json"
	}
}

func emptyBody() func() (io.Reader, string) {
	return jsonBody("{}")
}

// credentialRotation is a permitted governed credential update body.
func credentialRotation() func() (io.Reader, string) {
	return jsonBody(`{"rotate_credential":true}`)
}

func multipartVersion(stateID string) func() (io.Reader, string) {
	return func() (io.Reader, string) {
		var buf bytes.Buffer

		writer := multipart.NewWriter(&buf)
		_ = writer.WriteField("logical_state", stateID)
		_ = writer.WriteField("plaintext_bytes", "2")
		_ = writer.WriteField("sha256", strings.Repeat("a", 64))

		part, err := writer.CreateFormFile("file", "state.json")
		if err == nil {
			_, _ = part.Write([]byte("{}"))
		}

		_ = writer.Close()

		return &buf, writer.FormDataContentType()
	}
}

// ruleCase is one cell of the matrix.
type ruleCase struct {
	action action
	who    principalRole
	target string
	body   func() (io.Reader, string)
	want   expected
}

// runCases executes one collection's matrix against the fixture app.
func (fx *rulesFixture) runCases(collection string, cases []ruleCase) {
	fx.t.Helper()

	for _, tc := range cases {
		name := fmt.Sprintf("%s/%s", tc.action, tc.who)

		path := fmt.Sprintf("/api/collections/%s/records", collection)

		method := http.MethodGet

		switch tc.action {
		case actionList:
			// GET the collection.
		case actionView:
			path += "/" + tc.target
		case actionCreate:
			method = http.MethodPost
		case actionUpdate:
			method = http.MethodPatch
			path += "/" + tc.target
		case actionDelete:
			method = http.MethodDelete
			path += "/" + tc.target
		}

		fx.runOne(fx.t, name, tc, method, path)
	}
}

// governedRequestHandlerIDs are the stable IDs of the Task 3.3 terminal request
// handlers for invitations and memberships, plus the governed credential and
// state-administration update handlers. This matrix proves the collection rules
// underneath the API, so each scenario unbinds them before the request.
// The IDs are duplicated on purpose, like the rule expressions above: renaming
// a handler in internal/hooks must fail this test instead of silently changing
// what it exercises.
var governedRequestHandlerIDs = struct {
	createInvitation string
	acceptInvitation string
	deleteInvitation string
	createMembership string
	updateMembership string
	deleteMembership string
	updateGroup      string
	updateUser       string
	deleteUser       string
	updateCredential string
	updateState      string
}{
	createInvitation: "unitedCreateInvitationRequest",
	acceptInvitation: "unitedAcceptInvitationRequest",
	deleteInvitation: "unitedDeleteInvitationRequest",
	createMembership: "unitedCreateMembershipRequest",
	updateMembership: "unitedUpdateMembershipRequest",
	deleteMembership: "unitedDeleteMembershipRequest",
	updateGroup:      "unitedUpdateGroupRequest",
	updateUser:       "unitedUpdateUserRequest",
	deleteUser:       "unitedDeleteUserRequest",
	updateCredential: "unitedUpdateCredentialRequest",
	updateState:      "unitedAdminStateUpdateRequest",
}

func (fx *rulesFixture) runOne(t *testing.T, name string, tc ruleCase, method, path string) {
	t.Helper()

	t.Run(name, func(t *testing.T) {
		var reader io.Reader

		headers := map[string]string{}

		if tc.body != nil {
			var contentType string

			reader, contentType = tc.body()
			headers["Content-Type"] = contentType
		}

		if token := fx.tokens[tc.who]; token != "" {
			headers["Authorization"] = token
		}

		scenario := pbtests.ApiScenario{
			Name:                  name,
			Method:                method,
			URL:                   path,
			Body:                  reader,
			Headers:               headers,
			ExpectedStatus:        tc.want.status,
			ExpectedContent:       tc.want.contains,
			NotExpectedContent:    tc.want.notContains,
			ExpectedEvents:        tc.want.events,
			TestAppFactory:        func(testing.TB) *pbtests.TestApp { return fx.newApp(t) },
			DisableTestAppCleanup: true,
			BeforeTestFunc: func(_ testing.TB, app *pbtests.TestApp, _ *core.ServeEvent) {
				app.OnRecordCreateRequest().Unbind(
					governedRequestHandlerIDs.createInvitation,
					governedRequestHandlerIDs.createMembership,
				)
				app.OnRecordUpdateRequest().Unbind(
					governedRequestHandlerIDs.acceptInvitation,
					governedRequestHandlerIDs.updateMembership,
					governedRequestHandlerIDs.updateGroup,
					governedRequestHandlerIDs.updateUser,
					governedRequestHandlerIDs.updateCredential,
					governedRequestHandlerIDs.updateState,
				)
				app.OnRecordDeleteRequest().Unbind(
					governedRequestHandlerIDs.deleteInvitation,
					governedRequestHandlerIDs.deleteMembership,
					governedRequestHandlerIDs.deleteUser,
				)
			},
		}
		scenario.Test(t)
	})
}

func TestRulesMatrix(t *testing.T) {
	cases := []struct {
		collection string
		build      func(*rulesFixture) []ruleCase
	}{
		{"groups", (*rulesFixture).groupsCases},
		{"group_memberships", (*rulesFixture).groupMembershipCases},
		{"group_invitations", (*rulesFixture).groupInvitationCases},
		{"terraform_credentials", (*rulesFixture).terraformCredentialCases},
		{"logical_states", (*rulesFixture).logicalStateCases},
		{"state_versions", (*rulesFixture).stateVersionCases},
		{"audit_events", (*rulesFixture).auditEventCases},
		{"retired_groups", (*rulesFixture).retiredGroupCases},
		{"system_settings", (*rulesFixture).systemSettingCases},
		{"users", (*rulesFixture).userCases},
	}

	for _, tc := range cases {
		t.Run(tc.collection, func(t *testing.T) {
			fx := newRulesFixture(t)
			fx.runCases(tc.collection, tc.build(fx))
		})
	}
}

func (fx *rulesFixture) groupsCases() []ruleCase {
	a, b := fx.groupA.Id, fx.groupB.Id
	spare := fx.saveGroup("matrix-spare")

	create := func(name string) func() (io.Reader, string) {
		return jsonBody(fmt.Sprintf(`{"name":%q,"status":"active"}`, name))
	}

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(a, b)},
		{actionList, principalNonMember, "", nil, listWithout(a, b)},
		{actionList, principalMember, "", nil, allowList(a)},
		{actionList, principalMemberBoth, "", nil, allowList(a, b)},
		{actionList, principalOwner, "", nil, allowList(a)},
		{actionList, principalCrossOwner, "", nil, allowList(a, b)},
		{actionList, principalSuperuser, "", nil, allowList(a, b)},

		{actionView, principalAnonymous, a, nil, viewDenied()},
		{actionView, principalNonMember, a, nil, viewDenied()},
		{actionView, principalMember, a, nil, allow(actionView, a)},
		{actionView, principalMemberBoth, a, nil, allow(actionView, a)},
		{actionView, principalOwner, a, nil, allow(actionView, a)},
		{actionView, principalCrossOwner, a, nil, allow(actionView, a)},
		{actionView, principalSuperuser, a, nil, allow(actionView, a)},

		{actionView, principalAnonymous, b, nil, viewDenied()},
		{actionView, principalNonMember, b, nil, viewDenied()},
		{actionView, principalMember, b, nil, viewDenied()},
		{actionView, principalMemberBoth, b, nil, allow(actionView, b)},
		{actionView, principalOwner, b, nil, viewDenied()},
		{actionView, principalCrossOwner, b, nil, allow(actionView, b)},
		{actionView, principalSuperuser, b, nil, allow(actionView, b)},

		{actionCreate, principalAnonymous, "", create("anon"), createDenied()},
		{actionCreate, principalNonMember, "", create("non-member"), allow(actionCreate)},
		{actionCreate, principalMember, "", create("member"), allow(actionCreate)},
		{actionCreate, principalMemberBoth, "", create("member-both"), allow(actionCreate)},
		{actionCreate, principalOwner, "", create("owner"), allow(actionCreate)},
		{actionCreate, principalCrossOwner, "", create("owner-a-member-b"), allow(actionCreate)},
		{actionCreate, principalSuperuser, "", create("superuser"), allow(actionCreate)},

		{actionUpdate, principalAnonymous, a, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, a, emptyBody(), updateDenied()},
		{actionUpdate, principalMember, a, emptyBody(), updateDenied()},
		{actionUpdate, principalMemberBoth, a, emptyBody(), updateDenied()},
		{actionUpdate, principalOwner, a, emptyBody(), allow(actionUpdate, a)},
		{actionUpdate, principalCrossOwner, a, emptyBody(), allow(actionUpdate, a)},
		{actionUpdate, principalSuperuser, a, emptyBody(), allow(actionUpdate, a)},

		// The owner role does not cross the group boundary: owner of A is only
		// a member of B, so B's owner-only update rule must deny.
		{actionUpdate, principalCrossOwner, b, emptyBody(), updateDenied()},

		{actionDelete, principalAnonymous, spare.Id, nil, forbidden()},
		{actionDelete, principalNonMember, spare.Id, nil, forbidden()},
		{actionDelete, principalMember, spare.Id, nil, forbidden()},
		{actionDelete, principalMemberBoth, spare.Id, nil, forbidden()},
		{actionDelete, principalOwner, spare.Id, nil, forbidden()},
		{actionDelete, principalCrossOwner, spare.Id, nil, forbidden()},
		{actionDelete, principalSuperuser, spare.Id, nil, allowDelete()},
	}
}

//nolint:funlen // The matrix is one table per collection.
func (fx *rulesFixture) groupMembershipCases() []ruleCase {
	a := fx.groupA.Id
	memberA := fx.membershipMemberA.Id
	bothB := fx.membershipBothB.Id
	ownerA := fx.membershipOwnerA.Id
	bothA := fx.membershipBothA.Id
	crossB := fx.membershipCrossOwnerB.Id
	subjectA := fx.saveUser("subject-a@example.com")
	subjectA2 := fx.saveUser("subject-a2@example.com")
	subjectB := fx.saveUser("subject-b@example.com")
	subjectAMembership := fx.saveMembership(subjectA, fx.groupA, "member")
	subjectBMembership := fx.saveMembership(subjectB, fx.groupB, "member")

	create := jsonBody(fmt.Sprintf(
		`{"user":%q,"group":%q,"role":"member"}`, subjectA2.Id, a,
	))

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(memberA, bothB)},
		{actionList, principalNonMember, "", nil, listWithout(memberA, bothB)},
		{actionList, principalMember, "", nil, allowList(memberA)},
		{actionList, principalMemberBoth, "", nil, allowList(memberA, bothB)},
		{actionList, principalOwner, "", nil, allowList(memberA)},
		{actionList, principalCrossOwner, "", nil, allowList(memberA, bothB)},
		{actionList, principalSuperuser, "", nil, allowList(memberA, bothB)},

		{actionView, principalAnonymous, memberA, nil, viewDenied()},
		{actionView, principalNonMember, memberA, nil, viewDenied()},
		{actionView, principalMember, memberA, nil, allow(actionView, memberA)},
		{actionView, principalMemberBoth, memberA, nil, allow(actionView, memberA)},
		{actionView, principalOwner, memberA, nil, allow(actionView, memberA)},
		{actionView, principalCrossOwner, memberA, nil, allow(actionView, memberA)},
		{actionView, principalSuperuser, memberA, nil, allow(actionView, memberA)},

		{actionView, principalAnonymous, bothB, nil, viewDenied()},
		{actionView, principalNonMember, bothB, nil, viewDenied()},
		{actionView, principalMember, bothB, nil, viewDenied()},
		{actionView, principalMemberBoth, bothB, nil, allow(actionView, bothB)},
		{actionView, principalOwner, bothB, nil, viewDenied()},
		{actionView, principalCrossOwner, bothB, nil, allow(actionView, bothB)},
		{actionView, principalSuperuser, bothB, nil, allow(actionView, bothB)},

		{actionCreate, principalAnonymous, "", create, forbidden()},
		{actionCreate, principalNonMember, "", create, forbidden()},
		{actionCreate, principalMember, "", create, forbidden()},
		{actionCreate, principalMemberBoth, "", create, forbidden()},
		{actionCreate, principalOwner, "", create, forbidden()},
		{actionCreate, principalCrossOwner, "", create, forbidden()},
		{actionCreate, principalSuperuser, "", create, allow(actionCreate)},

		{actionUpdate, principalAnonymous, memberA, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, memberA, emptyBody(), updateDenied()},
		{actionUpdate, principalMember, memberA, emptyBody(), updateDenied()},
		{actionUpdate, principalMemberBoth, memberA, emptyBody(), updateDenied()},
		{actionUpdate, principalOwner, memberA, emptyBody(), allow(actionUpdate, memberA)},
		{actionUpdate, principalCrossOwner, memberA, emptyBody(), allow(actionUpdate, memberA)},
		{actionUpdate, principalSuperuser, memberA, emptyBody(), allow(actionUpdate, memberA)},

		// Owner of A is only a member of B, so B's owner-only update and
		// delete-of-another-membership rules must deny.
		{actionUpdate, principalCrossOwner, bothB, emptyBody(), updateDenied()},

		{actionDelete, principalAnonymous, memberA, nil, viewDenied()},
		{actionDelete, principalNonMember, ownerA, nil, viewDenied()},
		{actionDelete, principalMember, ownerA, nil, viewDenied()},
		{actionDelete, principalMember, memberA, nil, allowDelete()},
		{actionDelete, principalMemberBoth, bothA, nil, allowDelete()},
		{actionDelete, principalOwner, subjectAMembership.Id, nil, allowDelete()},
		{actionDelete, principalCrossOwner, subjectAMembership.Id, nil, allowDelete()},
		{actionDelete, principalCrossOwner, bothB, nil, viewDenied()},
		{actionDelete, principalCrossOwner, crossB, nil, allowDelete()},
		{actionDelete, principalSuperuser, subjectBMembership.Id, nil, allowDelete()},
	}
}

//nolint:funlen // The matrix is one table per collection.
func (fx *rulesFixture) groupInvitationCases() []ruleCase {
	subjectInvA := fx.saveUser("invite-subject-a@example.com")
	subjectInvB := fx.saveUser("invite-subject-b@example.com")
	subjectOwner := fx.saveUser("invite-subject-owner@example.com")
	subjectSuper := fx.saveUser("invite-subject-super@example.com")
	subjectCrossA := fx.saveUser("invite-subject-cross-a@example.com")
	subjectCrossB := fx.saveUser("invite-subject-cross-b@example.com")

	invA := fx.saveInvitation(fx.groupA, subjectInvA)
	invB := fx.saveInvitation(fx.groupB, subjectInvB)
	invOwner := fx.saveInvitation(fx.groupA, fx.users[principalOwner])
	invMember := fx.saveInvitation(fx.groupA, fx.users[principalMember])
	invBoth := fx.saveInvitation(fx.groupA, fx.users[principalMemberBoth])
	invNonMember := fx.saveInvitation(fx.groupA, fx.users[principalNonMember])
	invCrossOwner := fx.saveInvitation(fx.groupB, fx.users[principalCrossOwner])
	invSuper := fx.saveInvitation(fx.groupB, subjectSuper)

	createOwner := jsonBody(fmt.Sprintf(
		`{"group":%q,"user":%q,"email":%q,"invited_by":%q,"expires_at":%q}`,
		fx.groupA.Id, subjectOwner.Id, subjectOwner.Email(), fx.users[principalOwner].Id,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	))
	createCrossA := jsonBody(fmt.Sprintf(
		`{"group":%q,"user":%q,"email":%q,"invited_by":%q,"expires_at":%q}`,
		fx.groupA.Id, subjectCrossA.Id, subjectCrossA.Email(), fx.users[principalCrossOwner].Id,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	))
	createCrossB := jsonBody(fmt.Sprintf(
		`{"group":%q,"user":%q,"email":%q,"invited_by":%q,"expires_at":%q}`,
		fx.groupB.Id, subjectCrossB.Id, subjectCrossB.Email(), fx.users[principalCrossOwner].Id,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	))
	createSuper := jsonBody(fmt.Sprintf(
		`{"group":%q,"user":%q,"email":%q,"invited_by":%q,"expires_at":%q}`,
		fx.groupA.Id, subjectSuper.Id, subjectSuper.Email(), fx.users[principalOwner].Id,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	))

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(invA.Id, invB.Id)},
		{actionList, principalNonMember, "", nil, listWithout(invA.Id, invB.Id)},
		{actionList, principalMember, "", nil, listWithout(invA.Id, invB.Id)},
		{actionList, principalMemberBoth, "", nil, listWithout(invA.Id, invB.Id)},
		{actionList, principalOwner, "", nil, allowList(invA.Id)},
		{actionList, principalCrossOwner, "", nil, allowListWithout(invA.Id, invB.Id)},
		{actionList, principalSuperuser, "", nil, allowList(invA.Id, invB.Id)},

		{actionView, principalAnonymous, invA.Id, nil, viewDenied()},
		{actionView, principalNonMember, invA.Id, nil, viewDenied()},
		{actionView, principalMember, invA.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, invA.Id, nil, viewDenied()},
		{actionView, principalOwner, invA.Id, nil, allow(actionView, invA.Id)},
		{actionView, principalCrossOwner, invA.Id, nil, allow(actionView, invA.Id)},
		{actionView, principalSuperuser, invA.Id, nil, allow(actionView, invA.Id)},

		{actionView, principalAnonymous, invB.Id, nil, viewDenied()},
		{actionView, principalNonMember, invB.Id, nil, viewDenied()},
		{actionView, principalMember, invB.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, invB.Id, nil, viewDenied()},
		{actionView, principalOwner, invB.Id, nil, viewDenied()},
		{actionView, principalCrossOwner, invB.Id, nil, viewDenied()},
		{actionView, principalCrossOwner, invCrossOwner.Id, nil, allow(actionView, invCrossOwner.Id)},
		{actionView, principalSuperuser, invB.Id, nil, allow(actionView, invB.Id)},

		{actionCreate, principalAnonymous, "", createOwner, createDenied()},
		{actionCreate, principalNonMember, "", createOwner, createDenied()},
		{actionCreate, principalMember, "", createOwner, createDenied()},
		{actionCreate, principalMemberBoth, "", createOwner, createDenied()},
		{actionCreate, principalOwner, "", createOwner, allow(actionCreate)},
		{actionCreate, principalCrossOwner, "", createCrossA, allow(actionCreate)},
		// Owner of A is not owner of B, so B's owner-only create rule denies.
		{actionCreate, principalCrossOwner, "", createCrossB, createDenied()},
		{actionCreate, principalSuperuser, "", createSuper, allow(actionCreate)},

		{actionUpdate, principalAnonymous, invA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, invNonMember.Id, emptyBody(), allow(actionUpdate, invNonMember.Id)},
		{actionUpdate, principalMember, invMember.Id, emptyBody(), allow(actionUpdate, invMember.Id)},
		{actionUpdate, principalMemberBoth, invBoth.Id, emptyBody(), allow(actionUpdate, invBoth.Id)},
		{actionUpdate, principalOwner, invOwner.Id, emptyBody(), allow(actionUpdate, invOwner.Id)},
		{actionUpdate, principalCrossOwner, invCrossOwner.Id, emptyBody(), allow(actionUpdate, invCrossOwner.Id)},
		{actionUpdate, principalCrossOwner, invB.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalSuperuser, invA.Id, emptyBody(), allow(actionUpdate, invA.Id)},

		{actionDelete, principalAnonymous, invA.Id, nil, updateDenied()},
		{actionDelete, principalNonMember, invNonMember.Id, nil, allowDelete()},
		{actionDelete, principalMember, invMember.Id, nil, allowDelete()},
		{actionDelete, principalMember, invA.Id, nil, updateDenied()},
		{actionDelete, principalMemberBoth, invBoth.Id, nil, allowDelete()},
		{actionDelete, principalOwner, invA.Id, nil, allowDelete()},
		{actionDelete, principalCrossOwner, invA.Id, nil, allowDelete()},
		{actionDelete, principalCrossOwner, invB.Id, nil, updateDenied()},
		{actionDelete, principalCrossOwner, invCrossOwner.Id, nil, allowDelete()},
		{actionDelete, principalSuperuser, invSuper.Id, nil, allowDelete()},
	}
}

//nolint:funlen // The matrix is one table per collection.
func (fx *rulesFixture) terraformCredentialCases() []ruleCase {
	groupC := fx.saveGroup("credential-spare-delete")
	groupD := fx.saveGroup("credential-spare-create")
	credA := fx.saveCredential(fx.groupA, "matrix-cred-a")
	credB := fx.saveCredential(fx.groupB, "matrix-cred-b")
	credSpare := fx.saveCredential(groupC, "matrix-cred-spare")

	create := jsonBody(fmt.Sprintf(
		`{"group":%q,"username":"matrix-cred-created","password":%q,"enabled":true,"issued_at":%q}`,
		groupD.Id, strings.Repeat("c", 32), time.Now().UTC().Format(time.RFC3339),
	))

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(credA.Id, credB.Id)},
		{actionList, principalNonMember, "", nil, listWithout(credA.Id, credB.Id)},
		{actionList, principalMember, "", nil, listWithout(credA.Id, credB.Id)},
		{actionList, principalMemberBoth, "", nil, listWithout(credA.Id, credB.Id)},
		{actionList, principalOwner, "", nil, allowList(credA.Id)},
		{actionList, principalCrossOwner, "", nil, allowListWithout(credA.Id, credB.Id)},
		{actionList, principalSuperuser, "", nil, allowList(credA.Id, credB.Id)},

		{actionView, principalAnonymous, credA.Id, nil, viewDenied()},
		{actionView, principalNonMember, credA.Id, nil, viewDenied()},
		{actionView, principalMember, credA.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, credA.Id, nil, viewDenied()},
		{actionView, principalOwner, credA.Id, nil, allow(actionView, credA.Id)},
		{actionView, principalCrossOwner, credA.Id, nil, allow(actionView, credA.Id)},
		{actionView, principalSuperuser, credA.Id, nil, allow(actionView, credA.Id)},

		{actionView, principalAnonymous, credB.Id, nil, viewDenied()},
		{actionView, principalNonMember, credB.Id, nil, viewDenied()},
		{actionView, principalMember, credB.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, credB.Id, nil, viewDenied()},
		{actionView, principalOwner, credB.Id, nil, viewDenied()},
		// Owner of A is a plain member of B, so B's owner-only rules deny.
		{actionView, principalCrossOwner, credB.Id, nil, viewDenied()},
		{actionView, principalSuperuser, credB.Id, nil, allow(actionView, credB.Id)},

		{actionCreate, principalAnonymous, "", create, forbidden()},
		{actionCreate, principalNonMember, "", create, forbidden()},
		{actionCreate, principalMember, "", create, forbidden()},
		{actionCreate, principalMemberBoth, "", create, forbidden()},
		{actionCreate, principalOwner, "", create, forbidden()},
		{actionCreate, principalCrossOwner, "", create, forbidden()},
		{actionCreate, principalSuperuser, "", create, allow(actionCreate)},

		{actionUpdate, principalAnonymous, credA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, credA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalMember, credA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalMemberBoth, credA.Id, emptyBody(), updateDenied()},
		// A credential update is governed: the only accepted bodies rotate,
		// enable, or disable. The matrix submits a rotation so the owner rule,
		// not the governed handler, decides the status.
		{actionUpdate, principalOwner, credA.Id, credentialRotation(), allow(actionUpdate, credA.Id)},
		{actionUpdate, principalCrossOwner, credA.Id, credentialRotation(), allow(actionUpdate, credA.Id)},
		{actionUpdate, principalCrossOwner, credB.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalSuperuser, credA.Id, credentialRotation(), allow(actionUpdate, credA.Id)},

		{actionDelete, principalAnonymous, credA.Id, nil, forbidden()},
		{actionDelete, principalNonMember, credA.Id, nil, forbidden()},
		{actionDelete, principalMember, credA.Id, nil, forbidden()},
		{actionDelete, principalMemberBoth, credA.Id, nil, forbidden()},
		{actionDelete, principalOwner, credA.Id, nil, forbidden()},
		{actionDelete, principalCrossOwner, credA.Id, nil, forbidden()},
		{actionDelete, principalSuperuser, credSpare.Id, nil, allowDelete()},
	}
}

func (fx *rulesFixture) logicalStateCases() []ruleCase {
	stateA := fx.saveState(fx.groupA, "target-a")
	stateB := fx.saveState(fx.groupB, "target-b")
	spare := fx.saveState(fx.groupA, "matrix-spare")

	create := jsonBody(fmt.Sprintf(
		`{"group":%q,"name":"matrix-created","status":"empty"}`, fx.groupA.Id,
	))

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(stateA.Id, stateB.Id)},
		{actionList, principalNonMember, "", nil, listWithout(stateA.Id, stateB.Id)},
		{actionList, principalMember, "", nil, allowList(stateA.Id)},
		{actionList, principalMemberBoth, "", nil, allowList(stateA.Id, stateB.Id)},
		{actionList, principalOwner, "", nil, allowList(stateA.Id)},
		{actionList, principalCrossOwner, "", nil, allowList(stateA.Id, stateB.Id)},
		{actionList, principalSuperuser, "", nil, allowList(stateA.Id, stateB.Id)},

		{actionView, principalAnonymous, stateA.Id, nil, viewDenied()},
		{actionView, principalNonMember, stateA.Id, nil, viewDenied()},
		{actionView, principalMember, stateA.Id, nil, allow(actionView, stateA.Id)},
		{actionView, principalMemberBoth, stateA.Id, nil, allow(actionView, stateA.Id)},
		{actionView, principalOwner, stateA.Id, nil, allow(actionView, stateA.Id)},
		{actionView, principalCrossOwner, stateA.Id, nil, allow(actionView, stateA.Id)},
		{actionView, principalSuperuser, stateA.Id, nil, allow(actionView, stateA.Id)},

		{actionView, principalAnonymous, stateB.Id, nil, viewDenied()},
		{actionView, principalNonMember, stateB.Id, nil, viewDenied()},
		{actionView, principalMember, stateB.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, stateB.Id, nil, allow(actionView, stateB.Id)},
		{actionView, principalOwner, stateB.Id, nil, viewDenied()},
		{actionView, principalCrossOwner, stateB.Id, nil, allow(actionView, stateB.Id)},
		{actionView, principalSuperuser, stateB.Id, nil, allow(actionView, stateB.Id)},

		{actionCreate, principalAnonymous, "", create, forbidden()},
		{actionCreate, principalNonMember, "", create, forbidden()},
		{actionCreate, principalMember, "", create, forbidden()},
		{actionCreate, principalMemberBoth, "", create, forbidden()},
		{actionCreate, principalOwner, "", create, forbidden()},
		{actionCreate, principalCrossOwner, "", create, forbidden()},
		{actionCreate, principalSuperuser, "", create, allow(actionCreate)},

		{actionUpdate, principalAnonymous, stateA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, stateA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalMember, stateA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalMemberBoth, stateA.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalOwner, stateA.Id, emptyBody(), allow(actionUpdate, stateA.Id)},
		{actionUpdate, principalCrossOwner, stateA.Id, emptyBody(), allow(actionUpdate, stateA.Id)},
		// Owner of A is only a member of B, so B's owner-only update rule denies.
		{actionUpdate, principalCrossOwner, stateB.Id, emptyBody(), updateDenied()},
		{actionUpdate, principalSuperuser, stateA.Id, emptyBody(), allow(actionUpdate, stateA.Id)},

		{actionDelete, principalAnonymous, stateA.Id, nil, forbidden()},
		{actionDelete, principalNonMember, stateA.Id, nil, forbidden()},
		{actionDelete, principalMember, stateA.Id, nil, forbidden()},
		{actionDelete, principalMemberBoth, stateA.Id, nil, forbidden()},
		{actionDelete, principalOwner, stateA.Id, nil, forbidden()},
		{actionDelete, principalCrossOwner, stateA.Id, nil, forbidden()},
		{actionDelete, principalSuperuser, spare.Id, nil, allowDelete()},
	}
}

func (fx *rulesFixture) stateVersionCases() []ruleCase {
	stateA := fx.saveState(fx.groupA, "version-target-a")
	stateB := fx.saveState(fx.groupB, "version-target-b")
	versionA := fx.saveVersion(stateA)
	versionB := fx.saveVersion(stateB)
	spare := fx.saveVersion(stateA)

	create := multipartVersion(stateA.Id)

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(versionA.Id, versionB.Id)},
		{actionList, principalNonMember, "", nil, listWithout(versionA.Id, versionB.Id)},
		{actionList, principalMember, "", nil, allowList(versionA.Id)},
		{actionList, principalMemberBoth, "", nil, allowList(versionA.Id, versionB.Id)},
		{actionList, principalOwner, "", nil, allowList(versionA.Id)},
		{actionList, principalCrossOwner, "", nil, allowList(versionA.Id, versionB.Id)},
		{actionList, principalSuperuser, "", nil, allowList(versionA.Id, versionB.Id)},

		{actionView, principalAnonymous, versionA.Id, nil, viewDenied()},
		{actionView, principalNonMember, versionA.Id, nil, viewDenied()},
		{actionView, principalMember, versionA.Id, nil, allow(actionView, versionA.Id)},
		{actionView, principalMemberBoth, versionA.Id, nil, allow(actionView, versionA.Id)},
		{actionView, principalOwner, versionA.Id, nil, allow(actionView, versionA.Id)},
		{actionView, principalCrossOwner, versionA.Id, nil, allow(actionView, versionA.Id)},
		{actionView, principalSuperuser, versionA.Id, nil, allow(actionView, versionA.Id)},

		{actionView, principalAnonymous, versionB.Id, nil, viewDenied()},
		{actionView, principalNonMember, versionB.Id, nil, viewDenied()},
		{actionView, principalMember, versionB.Id, nil, viewDenied()},
		{actionView, principalMemberBoth, versionB.Id, nil, allow(actionView, versionB.Id)},
		{actionView, principalOwner, versionB.Id, nil, viewDenied()},
		{actionView, principalCrossOwner, versionB.Id, nil, allow(actionView, versionB.Id)},
		{actionView, principalSuperuser, versionB.Id, nil, allow(actionView, versionB.Id)},

		{actionCreate, principalAnonymous, "", create, forbidden()},
		{actionCreate, principalNonMember, "", create, forbidden()},
		{actionCreate, principalMember, "", create, forbidden()},
		{actionCreate, principalMemberBoth, "", create, forbidden()},
		{actionCreate, principalOwner, "", create, forbidden()},
		{actionCreate, principalCrossOwner, "", create, forbidden()},
		{actionCreate, principalSuperuser, "", create, allow(actionCreate)},

		{actionUpdate, principalAnonymous, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalNonMember, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalMember, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalMemberBoth, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalOwner, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalCrossOwner, versionA.Id, emptyBody(), forbidden()},
		{actionUpdate, principalSuperuser, versionA.Id, emptyBody(), allow(actionUpdate, versionA.Id)},

		{actionDelete, principalAnonymous, versionA.Id, nil, forbidden()},
		{actionDelete, principalNonMember, versionA.Id, nil, forbidden()},
		{actionDelete, principalMember, versionA.Id, nil, forbidden()},
		{actionDelete, principalMemberBoth, versionA.Id, nil, forbidden()},
		{actionDelete, principalOwner, versionA.Id, nil, forbidden()},
		{actionDelete, principalCrossOwner, versionA.Id, nil, forbidden()},
		{actionDelete, principalSuperuser, spare.Id, nil, allowDelete()},
	}
}

// lockedCollectionCases builds the matrix for a collection whose five rules are
// nil: only a superuser may list, view, create, update, or delete.
func (fx *rulesFixture) lockedCollectionCases(
	first, second *core.Record,
	create func() (io.Reader, string),
) []ruleCase {
	var cases []ruleCase

	for _, who := range allPrincipals {
		listWant := forbidden()
		if who == principalSuperuser {
			listWant = allowList(first.Id, second.Id)
		}

		cases = append(cases, ruleCase{actionList, who, "", nil, listWant})

		viewWant := forbidden()
		if who == principalSuperuser {
			viewWant = allow(actionView, first.Id)
		}

		cases = append(cases, ruleCase{actionView, who, first.Id, nil, viewWant})

		createWant := forbidden()
		if who == principalSuperuser {
			createWant = allow(actionCreate)
		}

		cases = append(cases, ruleCase{actionCreate, who, "", create, createWant})

		updateWant := forbidden()
		if who == principalSuperuser {
			updateWant = allow(actionUpdate, first.Id)
		}

		cases = append(cases, ruleCase{actionUpdate, who, first.Id, emptyBody(), updateWant})

		deleteWant := forbidden()
		if who == principalSuperuser {
			deleteWant = allowDelete()
		}

		cases = append(cases, ruleCase{actionDelete, who, second.Id, nil, deleteWant})
	}

	return cases
}

func (fx *rulesFixture) auditEventCases() []ruleCase {
	first := fx.saveAuditEvent()
	second := fx.saveAuditEvent()

	create := jsonBody(`{"event_type":"matrix.created","schema_version":1,` +
		`"actor_type":"system","actor_id":"system","subject_type":"matrix","subject_id":"created"}`)

	return fx.lockedCollectionCases(first, second, create)
}

func (fx *rulesFixture) retiredGroupCases() []ruleCase {
	first := fx.saveRetiredGroup("matrix-retired-a", "matrix-credential-a")
	second := fx.saveRetiredGroup("matrix-retired-b", "matrix-credential-b")

	now := time.Now().UTC().Format(time.RFC3339)
	create := jsonBody(fmt.Sprintf(`{"group_id":"matrix-retired-created",`+
		`"credential_username":"matrix-credential-created",`+
		`"created":%q,"retirement_requested_at":%q,"purged_at":%q}`,
		now, now, now,
	))

	return fx.lockedCollectionCases(first, second, create)
}

func (fx *rulesFixture) systemSettingCases() []ruleCase {
	settings, err := fx.template.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		fx.t.Fatalf("FindFirstRecordByFilter(system_settings) error = %v", err)
	}

	extra := core.NewRecord(settings.Collection())
	extra.Set("master_key_generation", settings.GetInt("master_key_generation"))
	extra.Set("key_sentinel", settings.GetString("key_sentinel"))
	extra.Set("invitation_ttl_days", 7)
	fx.mustSave(extra)

	// The create body carries a valid sentinel so the boot key gate keeps
	// verifying even if it happens to read the new row first.
	create := jsonBody(fmt.Sprintf(
		`{"master_key_generation":%d,"key_sentinel":%q,"invitation_ttl_days":7}`,
		settings.GetInt("master_key_generation"), settings.GetString("key_sentinel"),
	))

	return fx.lockedCollectionCases(settings, extra, create)
}

func (fx *rulesFixture) userCases() []ruleCase {
	spare := fx.saveUser("remove-me@example.com")

	ownerID := fx.users[principalOwner].Id
	nonMemberID := fx.users[principalNonMember].Id
	memberID := fx.users[principalMember].Id
	bothID := fx.users[principalMemberBoth].Id
	crossID := fx.users[principalCrossOwner].Id

	create := jsonBody(fmt.Sprintf(
		`{"email":"created-user@example.com","password":%q,"passwordConfirm":%q}`,
		strings.Repeat("p", 32), strings.Repeat("p", 32),
	))

	return []ruleCase{
		{actionList, principalAnonymous, "", nil, listWithout(ownerID, nonMemberID)},
		{actionList, principalNonMember, "", nil, listWithout(ownerID)},
		{actionList, principalMember, "", nil, listWithout(ownerID)},
		{actionList, principalMemberBoth, "", nil, listWithout(ownerID)},
		{actionList, principalOwner, "", nil, allowList(ownerID)},
		{actionList, principalCrossOwner, "", nil, allowList(crossID)},
		{actionList, principalSuperuser, "", nil, allowList(ownerID, nonMemberID)},

		{actionView, principalAnonymous, ownerID, nil, viewDenied()},
		{actionView, principalNonMember, nonMemberID, nil, allow(actionView, nonMemberID)},
		{actionView, principalMember, memberID, nil, allow(actionView, memberID)},
		{actionView, principalMemberBoth, bothID, nil, allow(actionView, bothID)},
		{actionView, principalOwner, ownerID, nil, allow(actionView, ownerID)},
		{actionView, principalCrossOwner, crossID, nil, allow(actionView, crossID)},
		{actionView, principalSuperuser, ownerID, nil, allow(actionView, ownerID)},

		// A signed-in user cannot read another user's record.
		{actionView, principalMember, ownerID, nil, viewDenied()},

		// Guest registration is open after Slice 3.
		{actionCreate, principalAnonymous, "", create, allow(actionCreate)},
		{actionCreate, principalNonMember, "", create, allow(actionCreate)},
		{actionCreate, principalMember, "", create, allow(actionCreate)},
		{actionCreate, principalMemberBoth, "", create, allow(actionCreate)},
		{actionCreate, principalOwner, "", create, allow(actionCreate)},
		{actionCreate, principalCrossOwner, "", create, allow(actionCreate)},
		{actionCreate, principalSuperuser, "", create, allow(actionCreate)},

		{actionUpdate, principalAnonymous, ownerID, emptyBody(), updateDenied()},
		{actionUpdate, principalNonMember, nonMemberID, emptyBody(), allow(actionUpdate, nonMemberID)},
		{actionUpdate, principalMember, memberID, emptyBody(), allow(actionUpdate, memberID)},
		{actionUpdate, principalMemberBoth, bothID, emptyBody(), allow(actionUpdate, bothID)},
		{actionUpdate, principalOwner, ownerID, emptyBody(), allow(actionUpdate, ownerID)},
		{actionUpdate, principalCrossOwner, crossID, emptyBody(), allow(actionUpdate, crossID)},
		{actionUpdate, principalSuperuser, ownerID, emptyBody(), allow(actionUpdate, ownerID)},

		// A signed-in user cannot change another user's record.
		{actionUpdate, principalMember, ownerID, emptyBody(), updateDenied()},

		{actionDelete, principalAnonymous, ownerID, nil, updateDenied()},
		{actionDelete, principalNonMember, nonMemberID, nil, allowDelete()},
		{actionDelete, principalMember, memberID, nil, allowDelete()},
		{actionDelete, principalMemberBoth, bothID, nil, allowDelete()},
		{actionDelete, principalOwner, ownerID, nil, allowDelete()},
		{actionDelete, principalCrossOwner, crossID, nil, allowDelete()},
		{actionDelete, principalSuperuser, spare.Id, nil, allowDelete()},

		// A signed-in user cannot delete another user's record.
		{actionDelete, principalMember, ownerID, nil, updateDenied()},
	}
}

// TestRulesLockedCollections proves that the operator-only collections stay
// unreachable from `/api` for every non-superuser principal.
func TestRulesLockedCollections(t *testing.T) {
	app, _ := integration.NewApp(t)

	for _, name := range []string{"audit_events", "retired_groups", "system_settings"} {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatalf("FindCollectionByNameOrId(%q) error = %v", name, err)
		}

		for label, rule := range map[string]*string{
			"list":   collection.ListRule,
			"view":   collection.ViewRule,
			"create": collection.CreateRule,
			"update": collection.UpdateRule,
			"delete": collection.DeleteRule,
		} {
			if rule != nil {
				t.Errorf("%s.%sRule = %q, want nil", name, label, *rule)
			}
		}
	}
}

// TestRulesMatchDocumentedExpressions proves that every stored rule equals the
// documented expression, so a future edit cannot silently widen access.
func TestRulesMatchDocumentedExpressions(t *testing.T) {
	app, _ := integration.NewApp(t)

	for name, want := range documentedRules() {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatalf("FindCollectionByNameOrId(%q) error = %v", name, err)
		}

		checkDocumentedRule(t, name, "list", collection.ListRule, want.list)
		checkDocumentedRule(t, name, "view", collection.ViewRule, want.view)
		checkDocumentedRule(t, name, "create", collection.CreateRule, want.create)
		checkDocumentedRule(t, name, "update", collection.UpdateRule, want.update)
		checkDocumentedRule(t, name, "delete", collection.DeleteRule, want.delete)
	}
}

// checkDocumentedRule fails when a stored rule differs from the documented one.
func checkDocumentedRule(t *testing.T, collection, label string, got, want *string) {
	t.Helper()

	switch {
	case want == nil && got != nil:
		t.Errorf("%s.%sRule = %q, want nil", collection, label, *got)
	case want != nil && got == nil:
		t.Errorf("%s.%sRule = nil, want %q", collection, label, *want)
	case want != nil && got != nil && *got != *want:
		t.Errorf("%s.%sRule = %q, want %q", collection, label, *got, *want)
	}
}

// TestRulesDownRestoresPreRulesState proves the rules migration's down path
// reopens the pre-rules state instead of leaving scoped rules behind.
func TestRulesDownRestoresPreRulesState(t *testing.T) {
	app, _ := integration.NewApp(t)

	reverted, err := core.NewMigrationsRunner(app, core.AppMigrations).Down(1)
	if err != nil {
		t.Fatalf("Down(1) error = %v", err)
	}

	if !slices.Contains(reverted, "202611210002_rules.go") {
		t.Fatalf("Down(1) reverted %q, want 202611210002_rules.go", reverted)
	}

	for _, name := range []string{
		"groups",
		"group_memberships",
		"group_invitations",
		"terraform_credentials",
		"logical_states",
		"state_versions",
		"audit_events",
		"retired_groups",
		"system_settings",
	} {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatalf("FindCollectionByNameOrId(%q) error = %v", name, err)
		}

		for label, rule := range map[string]*string{
			"list":   collection.ListRule,
			"view":   collection.ViewRule,
			"create": collection.CreateRule,
			"update": collection.UpdateRule,
			"delete": collection.DeleteRule,
		} {
			if rule != nil {
				t.Errorf("%s.%sRule = %q after down, want nil", name, label, *rule)
			}
		}
	}

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("FindCollectionByNameOrId(users) error = %v", err)
	}

	checkDocumentedRule(t, "users", "list", users.ListRule, types.Pointer(documentedSelfRule))
	checkDocumentedRule(t, "users", "view", users.ViewRule, types.Pointer(documentedSelfRule))
	checkDocumentedRule(t, "users", "create", users.CreateRule, nil)
	checkDocumentedRule(t, "users", "update", users.UpdateRule, nil)
	checkDocumentedRule(t, "users", "delete", users.DeleteRule, nil)
}

type documentedRuleSet struct {
	list, view, create, update, delete *string
}

func documentedRules() map[string]documentedRuleSet {
	member := func(group string) *string {
		return types.Pointer(fmt.Sprintf(documentedMemberTemplate, group))
	}
	owner := func(group string) *string {
		return types.Pointer(fmt.Sprintf(documentedOwnerTemplate, group))
	}
	self := types.Pointer(documentedSelfRule)
	authenticated := types.Pointer(documentedAuthRule)
	invitationParticipant := types.Pointer(fmt.Sprintf(documentedOwnerTemplate, "group") + ` || user = @request.auth.id`)

	return map[string]documentedRuleSet{
		"groups": {
			list: member("id"), view: member("id"),
			create: authenticated, update: owner("id"),
		},
		"group_memberships": {
			list: member("group"), view: member("group"),
			update: owner("group"),
			delete: types.Pointer(fmt.Sprintf(documentedOwnerTemplate, "group") + ` || user = @request.auth.id`),
		},
		"group_invitations": {
			list:   invitationParticipant,
			view:   invitationParticipant,
			create: owner("group"),
			update: types.Pointer(`user = @request.auth.id`),
			delete: invitationParticipant,
		},
		"terraform_credentials": {
			list: owner("group"), view: owner("group"), update: owner("group"),
		},
		"logical_states": {
			list: member("group"), view: member("group"), update: owner("group"),
		},
		"state_versions": {
			list: member("logical_state.group"), view: member("logical_state.group"),
		},
		"audit_events":    {},
		"retired_groups":  {},
		"system_settings": {},
		"users": {
			// Guest registration is open after Slice 3; the create handler
			// still creates an unverified record and grants no group.
			list: self, view: self, create: types.Pointer(""), update: self, delete: self,
		},
	}
}
