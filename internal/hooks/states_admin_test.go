// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

const logicalStatesURL = "/api/collections/logical_states/records"

// statePatchBody builds one submitted PATCH body.
func statePatchBody(fields string) string {
	return "{" + fields + "}"
}

// assertStateStatus loads one state by name and checks its stored status.
func assertStateStatus(t *testing.T, f *fixture, name, want string) *core.Record {
	t.Helper()

	record := stateRecord(t, f, name)
	if got := record.GetString("status"); got != want {
		t.Errorf("state status = %q, want %q", got, want)
	}

	return record
}

// nonCurrentSet reports whether a version's non_current_at is set.
func nonCurrentSet(t *testing.T, f *fixture, versionID string) bool {
	t.Helper()

	return !versionRecord(t, f, versionID).GetDateTime("non_current_at").IsZero()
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

// tamperStateFile replaces one stored encrypted file with arbitrary bytes.
func tamperStateFile(t *testing.T, f *fixture, versionID string) {
	t.Helper()

	record := versionRecord(t, f, versionID)

	fsys, err := f.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}
	defer func() {
		_ = fsys.Close()
	}()

	key := record.BaseFilesPath() + "/" + record.GetString("file")
	if err := fsys.Upload([]byte("not-a-valid-envelope"), key); err != nil {
		t.Fatalf("replace state file: %v", err)
	}
}

// TestOwnerTombstoneBlockedByLiveLease proves an owner PATCH cannot tombstone a
// state that holds a live lease, and that nothing changes.
func TestOwnerTombstoneBlockedByLiveLease(t *testing.T) {
	f := newFixture(t)

	version := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	acquireLock(t, f, fixtureStateName, "the-live-lock")

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
		ExpectedStatus:  http.StatusConflict,
		ExpectedContent: []string{`"status":409`},
	})

	record := assertStateStatus(t, f, fixtureStateName, string(state.StatusActive))

	if got := record.GetString("lock_id"); got != "the-live-lock" {
		t.Errorf("lock_id = %q, want the unchanged %q", got, "the-live-lock")
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want empty", got.Time())
	}

	if nonCurrentSet(t, f, version.ID) {
		t.Error("a rejected tombstone marked the current version non-current")
	}
}

// TestOwnerTombstoneThroughAPI proves an owner can tombstone through the
// control plane and keeps the retained pointer for a later restore.
func TestOwnerTombstoneThroughAPI(t *testing.T) {
	f := newFixture(t)

	version := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	runScenario(t, f, pbtests.ApiScenario{
		Method:             http.MethodPatch,
		URL:                logicalStatesURL + "/" + stateID,
		Headers:            userAuthHeaders(f),
		Body:               strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
		ExpectedStatus:     http.StatusOK,
		ExpectedContent:    []string{`"status":"tombstoned"`},
		NotExpectedContent: []string{"lock_id", "lock_payload"},
	})

	record := assertStateStatus(t, f, fixtureStateName, string(state.StatusTombstoned))

	if got := record.GetString("current_version"); got != version.ID {
		t.Errorf("current_version = %q, want the retained %q", got, version.ID)
	}

	if !nonCurrentSet(t, f, version.ID) {
		t.Error("tombstone did not mark the retained version non-current")
	}

	if got := len(auditTypes(t, f, "state_tombstoned")); got != 1 {
		t.Errorf("state_tombstoned events = %d, want 1", got)
	}
}

// TestOwnerRestoreThroughAPI proves a restore makes the retained former current
// version current again without creating a version.
func TestOwnerRestoreThroughAPI(t *testing.T) {
	f := newFixture(t)

	first := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	second := publish(t, f, fixtureStateName, []byte(`{"serial":2}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	if err := f.st.AdminTombstone(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(statePatchBody(`"status":"active"`)),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"status":"active"`},
	})

	record := assertStateStatus(t, f, fixtureStateName, string(state.StatusActive))

	if got := record.GetString("current_version"); got != second.ID {
		t.Errorf("current_version = %q, want the retained %q", got, second.ID)
	}

	if got := record.GetDateTime("tombstoned_at"); !got.IsZero() {
		t.Errorf("tombstoned_at = %v, want empty", got.Time())
	}

	if nonCurrentSet(t, f, second.ID) {
		t.Error("restored version is still marked non-current")
	}

	if !nonCurrentSet(t, f, first.ID) {
		t.Error("restore promoted or reset the older version's history marker")
	}

	if got := stateVersionCount(t, f, stateID); got != 2 {
		t.Errorf("state version count = %d, want the unchanged 2", got)
	}

	if got := len(auditTypes(t, f, "state_restored")); got != 1 {
		t.Errorf("state_restored events = %d, want 1", got)
	}
}

// TestStateAdminTerminalReplacement proves the administration handler replaced
// both the default update and Task 2.7's rejection.
//
// The 2.7 guard rejects every submitted status with 400, so the 200 response
// alone proves it did not run. The model update count proves the default update
// did not save the record a second time.
func TestStateAdminTerminalReplacement(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	modelUpdates := countRecordEvents(
		t,
		f,
		f.app.OnRecordUpdate("logical_states"),
		"testCountStateAdminModelUpdate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"status":"tombstoned"`},
	})

	if got := modelUpdates(); got != 1 {
		t.Errorf("state model updates = %d, want 1 (the default update must not run)", got)
	}
}

// TestStateAdminRejectsInvalidIntents proves only the two lifecycle intents are
// accepted and that every other submission is a static 400.
//
//nolint:funlen // The five intent rows read as one table.
func TestStateAdminRejectsInvalidIntents(t *testing.T) {
	tests := []struct {
		name string
		seed func(t *testing.T, f *fixture) string
		body string
	}{
		{
			name: "same active status",
			seed: func(t *testing.T, f *fixture) string {
				t.Helper()
				publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

				return stateRecord(t, f, fixtureStateName).Id
			},
			body: `"status":"active"`,
		},
		{
			name: "empty to active",
			seed: func(t *testing.T, f *fixture) string {
				t.Helper()

				return createEmptyState(t, f, fixtureStateName).Id
			},
			body: `"status":"active"`,
		},
		{
			name: "status with another field",
			seed: func(t *testing.T, f *fixture) string {
				t.Helper()
				publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

				return stateRecord(t, f, fixtureStateName).Id
			},
			body: `"status":"tombstoned","current_version":""`,
		},
		{
			name: "purged restore",
			seed: func(t *testing.T, f *fixture) string {
				t.Helper()
				purgeState(t, f, fixtureStateName)

				return stateRecord(t, f, fixtureStateName).Id
			},
			body: `"status":"active"`,
		},
		{
			name: "lock field only",
			seed: func(t *testing.T, f *fixture) string {
				t.Helper()
				publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

				return stateRecord(t, f, fixtureStateName).Id
			},
			body: `"lock_id":"forged-lock"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			stateID := test.seed(t, f)
			before := stateRecord(t, f, fixtureStateName).GetString("status")

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             logicalStatesURL + "/" + stateID,
				Headers:         userAuthHeaders(f),
				Body:            strings.NewReader(statePatchBody(test.body)),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertStateStatus(t, f, fixtureStateName, before)
		})
	}
}

// TestStateAdminMemberRejected proves a plain member cannot tombstone a state.
//
// The logical_states update rule allows owners only, so PocketBase answers a
// member's PATCH with 404 before any hook runs. The store's own ErrForbidden
// mapping is asserted by the suspended-group cases and the store tests.
func TestStateAdminMemberRejected(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	member, token := createAuthUser(t, f, "member@example.test")
	addMemberThroughStore(t, f, member.Id)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         tokenHeaders(token),
		Body:            strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
	})

	assertStateStatus(t, f, fixtureStateName, string(state.StatusActive))
}

// TestStateAdminSuspendedGroup proves a suspended group cannot tombstone or
// restore through the control plane.
func TestStateAdminSuspendedGroup(t *testing.T) {
	t.Run("tombstone", func(t *testing.T) {
		f := newFixture(t)

		publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
		stateID := stateRecord(t, f, fixtureStateName).Id

		suspendThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             logicalStatesURL + "/" + stateID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})

		assertStateStatus(t, f, fixtureStateName, string(state.StatusActive))
	})

	t.Run("restore", func(t *testing.T) {
		f := newFixture(t)

		publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
		stateID := stateRecord(t, f, fixtureStateName).Id

		if err := f.st.AdminTombstone(context.Background(), store.Actor{
			Type:      "user",
			ID:        f.user.Id,
			RequestID: fixtureRequestID,
		}, stateID); err != nil {
			t.Fatalf("AdminTombstone() error = %v", err)
		}

		suspendThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             logicalStatesURL + "/" + stateID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(statePatchBody(`"status":"active"`)),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})

		assertStateStatus(t, f, fixtureStateName, string(state.StatusTombstoned))
	})
}

// TestStateAdminTamperReturns500 proves a tampered retained file fails the
// restore with an integrity error, leaving the tombstone untouched.
func TestStateAdminTamperReturns500(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	second := publish(t, f, fixtureStateName, []byte(`{"serial":2}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	if err := f.st.AdminTombstone(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, stateID); err != nil {
		t.Fatalf("AdminTombstone() error = %v", err)
	}

	before := versionRecord(t, f, second.ID).GetDateTime("non_current_at").Time()
	tamperStateFile(t, f, second.ID)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(statePatchBody(`"status":"active"`)),
		ExpectedStatus:  http.StatusInternalServerError,
		ExpectedContent: []string{`"status":500`},
	})

	assertStateStatus(t, f, fixtureStateName, string(state.StatusTombstoned))

	after := versionRecord(t, f, second.ID).GetDateTime("non_current_at").Time()
	if !after.Equal(before) {
		t.Errorf("version non_current_at = %v, want the unchanged %v", after, before)
	}

	if got := len(auditTypes(t, f, "state_restored")); got != 0 {
		t.Errorf("state_restored events = %d, want 0", got)
	}
}

// TestStateAdminSuperuserTombstone proves a superuser is trusted for state
// administration.
func TestStateAdminSuperuserTombstone(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	stateID := stateRecord(t, f, fixtureStateName).Id

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             logicalStatesURL + "/" + stateID,
		Headers:         authHeaders(f),
		Body:            strings.NewReader(statePatchBody(`"status":"tombstoned"`)),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"status":"tombstoned"`},
	})

	assertStateStatus(t, f, fixtureStateName, string(state.StatusTombstoned))

	events := auditTypes(t, f, "state_tombstoned")
	if len(events) != 1 {
		t.Fatalf("state_tombstoned events = %d, want 1", len(events))
	}

	if got := events[0].GetString("actor_type"); got != "superuser" {
		t.Errorf("audit actor_type = %q, want %q", got, "superuser")
	}
}

// createOwnedGroup creates one more group owned by the fixture owner.
func createOwnedGroup(t *testing.T, f *fixture, name string) store.Group {
	t.Helper()

	group, _, err := f.st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, name)
	if err != nil {
		t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	return group
}

// TestOwnerStateIdentityPatchRejected proves #412 through the API: an owner
// cannot rename a state or move it to another group it also owns, and a
// rejected patch leaves the row, its versions, and the data-plane lookup
// unchanged.
//
//nolint:cyclop,funlen // The two identity cases and their unchanged-state proof read as one story.
func TestOwnerStateIdentityPatchRejected(t *testing.T) {
	cases := []struct {
		name    string
		field   string
		prepare func(*testing.T, *fixture) (value, otherGroupID string)
	}{
		{
			name:  "rename",
			field: "name",
			prepare: func(*testing.T, *fixture) (string, string) {
				return `"prod-renamed"`, ""
			},
		},
		{
			name:  "move to another owned group",
			field: "group",
			prepare: func(t *testing.T, f *fixture) (string, string) {
				other := createOwnedGroup(t, f, "other-owner-group")

				return `"` + other.ID + `"`, other.ID
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			version := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
			record := stateRecord(t, f, fixtureStateName)
			value, otherGroupID := test.prepare(t, f)

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             logicalStatesURL + "/" + record.Id,
				Headers:         userAuthHeaders(f),
				Body:            strings.NewReader(statePatchBody(`"` + test.field + `":` + value)),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			persisted := stateRecord(t, f, fixtureStateName)
			if persisted.Id != record.Id || persisted.GetString("group") != f.group.ID {
				t.Errorf(
					"state identity = (%q, %q), want the unchanged (%q, %q)",
					persisted.Id,
					persisted.GetString("group"),
					record.Id,
					f.group.ID,
				)
			}

			if got := persisted.GetString("name"); got != fixtureStateName {
				t.Errorf("state name = %q, want the unchanged %q", got, fixtureStateName)
			}

			if got := stateVersionCount(t, f, record.Id); got != 1 {
				t.Errorf("state versions = %d, want the unchanged 1", got)
			}

			if got := versionRecord(t, f, version.ID).GetString("logical_state"); got != record.Id {
				t.Errorf("version logical_state = %q, want the unchanged %q", got, record.Id)
			}

			body, _, err := f.st.ReadState(context.Background(), f.group.ID, fixtureStateName)
			if err != nil || string(body) != `{"serial":1}` {
				t.Errorf("ReadState(original path) = %q, %v, want the unchanged state", body, err)
			}

			if otherGroupID != "" {
				if _, _, err := f.st.ReadState(context.Background(), otherGroupID, fixtureStateName); err == nil {
					t.Error("state became readable under another group")
				}
			}
		})
	}
}
