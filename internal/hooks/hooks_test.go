// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/hooks"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	fixtureGroupName     = "platform"
	fixtureStateName     = "prod"
	fixtureOwnerEmail    = "owner@example.test"
	fixtureOwnerPass     = "owner-password-fixture-1234567890"
	fixtureSuperuserMail = "root@example.test"
	fixtureSuperuserPass = "superuser-password-fixture-123456"
	fixtureRequestID     = "req-hooks-test"
)

// fixture is a migrated app with United's hooks bound, one group, and a
// superuser token for API scenarios.
type fixture struct {
	app       *pbtests.TestApp
	deps      *wire.Deps
	st        *store.Store
	group     store.Group
	user      *core.Record
	userToken string
	superuser *core.Record
	token     string
}

// newFixture builds a migrated app, binds the hooks, seeds the key sentinel, and
// creates one group through the real store.
func newFixture(t *testing.T) *fixture {
	t.Helper()

	app, deps := integration.NewApp(t)

	seedSentinel(t, app, deps.Config)

	user := createUser(t, app, fixtureOwnerEmail, fixtureOwnerPass)

	st := store.New(app, deps.Config, deps.Logger, nil)
	hooks.Register(app, st, deps.Logger)

	group, _, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        user.Id,
		RequestID: fixtureRequestID,
	}, fixtureGroupName)
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	superuser := createSuperuser(t, app)

	token, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatalf("build superuser token: %v", err)
	}

	userToken, err := user.NewAuthToken()
	if err != nil {
		t.Fatalf("build user token: %v", err)
	}

	return &fixture{
		app:       app,
		deps:      deps,
		st:        st,
		group:     group,
		user:      user,
		userToken: userToken,
		superuser: superuser,
		token:     token,
	}
}

// seedSentinel writes the key sentinel the serve key gate would create before a
// later ApiScenario triggers OnServe.
func seedSentinel(t *testing.T, app core.App, cfg *config.Config) {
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

// createUser saves one verified user and returns its record.
func createUser(t *testing.T, app core.App, email, password string) *core.Record {
	t.Helper()

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(password)
	record.Set("verified", true)

	if err := app.Save(record); err != nil {
		t.Fatalf("save fixture user: %v", err)
	}

	return record
}

// createSuperuser saves one _superusers record for API scenarios.
func createSuperuser(t *testing.T, app core.App) *core.Record {
	t.Helper()

	superusers, err := app.FindCollectionByNameOrId("_superusers")
	if err != nil {
		t.Fatalf("find _superusers collection: %v", err)
	}

	record := core.NewRecord(superusers)
	record.SetEmail(fixtureSuperuserMail)
	record.SetPassword(fixtureSuperuserPass)

	if err := app.Save(record); err != nil {
		t.Fatalf("save superuser: %v", err)
	}

	return record
}

// runScenario runs one ApiScenario against the fixture app and returns its
// response.
func runScenario(t *testing.T, f *fixture, scenario pbtests.ApiScenario) *http.Response {
	t.Helper()

	var response *http.Response

	scenario.TestAppFactory = func(testing.TB) *pbtests.TestApp { return f.app }
	scenario.DisableTestAppCleanup = true
	scenario.AfterTestFunc = func(_ testing.TB, _ *pbtests.TestApp, res *http.Response) {
		response = res
	}

	scenario.Test(t)

	if response == nil {
		t.Fatal("ApiScenario did not run")
	}

	return response
}

// authHeaders returns the raw bearer token header PocketBase reads.
func authHeaders(f *fixture) map[string]string {
	return map[string]string{"Authorization": f.token}
}

// userAuthHeaders returns the raw auth token header for the fixture user.
func userAuthHeaders(f *fixture) map[string]string {
	return map[string]string{"Authorization": f.userToken}
}

// publish writes one state through the real store.
func publish(t *testing.T, f *fixture, name string, body []byte, lockID string) store.Version {
	t.Helper()

	version, err := f.st.Publish(context.Background(), f.group.ID, name, body, lockID, store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	})
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	return version
}

// acquireLock takes a lease through the real store.
func acquireLock(t *testing.T, f *fixture, name, lockID string) *state.Lease {
	t.Helper()

	outcome, lease, err := f.st.AcquireLock(
		context.Background(),
		f.group.ID,
		name,
		lockRequest(lockID),
		store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
	)
	if err != nil {
		t.Fatalf("AcquireLock() error = %v", err)
	}

	if outcome != state.LockAcquired {
		t.Fatalf("AcquireLock() outcome = %q, want %q", outcome, state.LockAcquired)
	}

	return lease
}

// lockRequest builds a valid Terraform lock body for one ID.
func lockRequest(id string) state.LockRequest {
	raw := fmt.Sprintf(
		`{"ID":%q,"Operation":"OperationTypeApply","Version":"1.9.0",`+
			`"Created":"2026-12-01T12:00:00Z","Info":"apply","Path":"infra","Who":"user@host"}`,
		id,
	)

	return state.LockRequest{
		ID:        id,
		Operation: "OperationTypeApply",
		Version:   "1.9.0",
		Created:   "2026-12-01T12:00:00Z",
		Info:      "apply",
		Path:      "infra",
		Who:       "user@host",
		Raw:       raw,
	}
}

// stateRecord loads one logical state by name.
func stateRecord(t *testing.T, f *fixture, name string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": f.group.ID, "name": name},
	)
	if err != nil {
		t.Fatalf("find logical state %q: %v", name, err)
	}

	return record
}

// versionRecord loads one state version by ID.
func versionRecord(t *testing.T, f *fixture, id string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("state_versions", id)
	if err != nil {
		t.Fatalf("find state version %q: %v", id, err)
	}

	return record
}

// createEmptyState inserts an empty logical state directly.
func createEmptyState(t *testing.T, f *fixture, name string) *core.Record {
	t.Helper()

	states, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(states)
	record.Set("group", f.group.ID)
	record.Set("name", name)
	record.Set("status", string(state.StatusEmpty))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save empty state: %v", err)
	}

	return record
}

// createRawVersion inserts a version record directly. The bytes are not a valid
// encrypted envelope; tests use it only to exercise combination validation.
func createRawVersion(t *testing.T, f *fixture, stateID string, nonCurrent *time.Time) *core.Record {
	t.Helper()

	versions, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	file, err := filesystem.NewFileFromBytes([]byte("ciphertext"), "state.json")
	if err != nil {
		t.Fatalf("build version file: %v", err)
	}

	record := core.NewRecord(versions)
	record.Set("logical_state", stateID)
	record.Set("file", file)
	record.Set("plaintext_bytes", 1)
	record.Set("sha256", strings.Repeat("a", 64))

	if nonCurrent != nil {
		record.Set("non_current_at", *nonCurrent)
	}

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save raw version: %v", err)
	}

	return record
}

// deleteVersions removes every version row for a state.
func deleteVersions(t *testing.T, f *fixture, stateID string) {
	t.Helper()

	records, err := f.app.FindAllRecords("state_versions")
	if err != nil {
		t.Fatalf("find state versions: %v", err)
	}

	for _, record := range records {
		if record.GetString("logical_state") != stateID {
			continue
		}

		if err := f.app.Delete(record); err != nil {
			t.Fatalf("delete state version: %v", err)
		}
	}
}

// purgeState moves a published state through tombstoned to purged with no
// pointer and no versions, the committed combination #415 requires.
func purgeState(t *testing.T, f *fixture, name string) {
	t.Helper()

	publish(t, f, name, []byte(`{"serial":1}`), "")

	if err := f.st.Tombstone(
		context.Background(),
		f.group.ID,
		name,
		"",
		store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
	); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := stateRecord(t, f, name)

	deleteVersions(t, f, record.Id)

	record.Set("current_version", "")
	record.Set("status", string(state.StatusPurged))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save purged state: %v", err)
	}
}

// saveErr saves a record and returns the error instead of failing the test.
func saveErr(f *fixture, record *core.Record) error {
	return f.app.Save(record)
}

// versionMutation is one immutable-field violation.
type versionMutation struct {
	name   string
	mutate func(*core.Record)
}

// versionMutationCases returns every immutable-field violation a version update
// must reject. The same-name upload is the important case because every stored
// file is named state.json.
func versionMutationCases(t *testing.T, otherStateID string) []versionMutation {
	t.Helper()

	file := func(name string) *filesystem.File {
		t.Helper()

		upload, err := filesystem.NewFileFromBytes([]byte("replacement"), name)
		if err != nil {
			t.Fatalf("build replacement file %q: %v", name, err)
		}

		return upload
	}

	return []versionMutation{
		{
			name: "renamed file",
			mutate: func(record *core.Record) {
				record.Set("file", file("other.json"))
			},
		},
		{
			name: "same-name file",
			mutate: func(record *core.Record) {
				record.Set("file", file("state.json"))
			},
		},
		{
			name: "plaintext_bytes",
			mutate: func(record *core.Record) {
				record.Set("plaintext_bytes", record.GetInt64("plaintext_bytes")+1)
			},
		},
		{
			name: "sha256",
			mutate: func(record *core.Record) {
				record.Set("sha256", strings.Repeat("0", 64))
			},
		},
		{
			name: "logical_state",
			mutate: func(record *core.Record) {
				record.Set("logical_state", otherStateID)
			},
		},
	}
}

// TestVersionFieldsImmutable proves a direct save cannot change a version's
// file, byte count, digest, or logical-state relation after creation.
func TestVersionFieldsImmutable(t *testing.T) {
	f := newFixture(t)

	current := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
	other := publish(t, f, "other", []byte(`{"serial":2}`), "")

	original := versionRecord(t, f, current.ID)

	cases := versionMutationCases(t, other.StateID)

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			record := versionRecord(t, f, current.ID)
			test.mutate(record)

			if err := saveErr(f, record); err == nil {
				t.Fatalf("Save() error = nil, want an immutable field rejection")
			}

			persisted := versionRecord(t, f, current.ID)
			assertVersionUnchanged(t, persisted, original)
		})
	}
}

// assertVersionUnchanged checks that a rejected save left every immutable field
// at its original value.
func assertVersionUnchanged(t *testing.T, persisted, original *core.Record) {
	t.Helper()

	if got := persisted.GetString("file"); got != original.GetString("file") {
		t.Errorf("file = %q, want the unchanged %q", got, original.GetString("file"))
	}

	if got := persisted.GetInt64("plaintext_bytes"); got != original.GetInt64("plaintext_bytes") {
		t.Errorf("plaintext_bytes = %d, want the unchanged %d", got, original.GetInt64("plaintext_bytes"))
	}

	if got := persisted.GetString("sha256"); got != original.GetString("sha256") {
		t.Errorf("sha256 = %q, want the unchanged digest", got)
	}

	if got := persisted.GetString("logical_state"); got != original.GetString("logical_state") {
		t.Errorf("logical_state = %q, want the unchanged %q", got, original.GetString("logical_state"))
	}
}

// TestLogicalStateCombinationValid proves #415 holds for all four statuses:
// empty has nothing, active points at a current version, tombstoned may point
// at a non-current history version, and purged has nothing.
//
//nolint:funlen // The four valid and six invalid rows read as one table.
func TestLogicalStateCombinationValid(t *testing.T) {
	f := newFixture(t)

	t.Run("valid", func(t *testing.T) {
		createEmptyState(t, f, "empty-valid")
		publish(t, f, "active-valid", []byte(`{"serial":1}`), "")

		publish(t, f, "tombstoned-valid", []byte(`{"serial":1}`), "")

		if err := f.st.Tombstone(
			context.Background(), f.group.ID, "tombstoned-valid", "",
			store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
		); err != nil {
			t.Fatalf("Tombstone() error = %v", err)
		}

		purgeState(t, f, "purged-valid")
	})

	t.Run("empty with a version", func(t *testing.T) {
		record := createEmptyState(t, f, "empty-with-version")
		createRawVersion(t, f, record.Id, nil)

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an empty-with-version rejection")
		}
	})

	t.Run("active without a pointer", func(t *testing.T) {
		record := createEmptyState(t, f, "active-no-pointer")
		record.Set("status", string(state.StatusActive))

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an active-without-pointer rejection")
		}
	})

	t.Run("active pointing at a non-current version", func(t *testing.T) {
		record := createEmptyState(t, f, "active-non-current")
		nonCurrent := time.Now().UTC()
		version := createRawVersion(t, f, record.Id, &nonCurrent)

		record.Set("status", string(state.StatusActive))
		record.Set("current_version", version.Id)

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an active-with-non-current rejection")
		}
	})

	t.Run("tombstoned pointing at a current version", func(t *testing.T) {
		publish(t, f, "tombstoned-current", []byte(`{"serial":1}`), "")

		record := stateRecord(t, f, "tombstoned-current")
		record.Set("status", string(state.StatusTombstoned))

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want a tombstoned-current rejection")
		}
	})

	t.Run("purged with a pointer and versions", func(t *testing.T) {
		publish(t, f, "purged-with-history", []byte(`{"serial":1}`), "")

		if err := f.st.Tombstone(
			context.Background(), f.group.ID, "purged-with-history", "",
			store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
		); err != nil {
			t.Fatalf("Tombstone() error = %v", err)
		}

		record := stateRecord(t, f, "purged-with-history")
		record.Set("status", string(state.StatusPurged))

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want a purged-with-history rejection")
		}
	})

	t.Run("purged with versions and no pointer", func(t *testing.T) {
		publish(t, f, "purged-versions", []byte(`{"serial":1}`), "")

		if err := f.st.Tombstone(
			context.Background(), f.group.ID, "purged-versions", "",
			store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
		); err != nil {
			t.Fatalf("Tombstone() error = %v", err)
		}

		record := stateRecord(t, f, "purged-versions")
		record.Set("current_version", "")
		record.Set("status", string(state.StatusPurged))

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want a purged-with-versions rejection")
		}
	})
}

// TestLockFieldsAllOrNone proves the four lock fields are stored together or not
// at all.
func TestLockFieldsAllOrNone(t *testing.T) {
	f := newFixture(t)

	createEmptyState(t, f, "lock-fields")

	now := time.Now().UTC()

	t.Run("id only", func(t *testing.T) {
		record := stateRecord(t, f, "lock-fields")
		record.Set("lock_id", "partial-lock")

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an all-or-none rejection")
		}
	})

	t.Run("missing expiry", func(t *testing.T) {
		record := stateRecord(t, f, "lock-fields")
		record.Set("lock_id", "partial-lock")
		record.Set("lock_payload", `{"ID":"partial-lock"}`)
		record.Set("lock_acquired_at", now)

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an all-or-none rejection")
		}
	})

	t.Run("all four", func(t *testing.T) {
		record := stateRecord(t, f, "lock-fields")
		record.Set("lock_id", "full-lock")
		record.Set("lock_payload", `{"ID":"full-lock"}`)
		record.Set("lock_acquired_at", now)
		record.Set("lock_expires_at", now.Add(10*time.Minute))

		if err := f.app.Save(record); err != nil {
			t.Fatalf("Save() error = %v, want a valid all-four save", err)
		}
	})

	t.Run("clear one", func(t *testing.T) {
		record := stateRecord(t, f, "lock-fields")
		record.Set("lock_payload", "")

		if err := saveErr(f, record); err == nil {
			t.Fatal("Save() error = nil, want an all-or-none rejection")
		}
	})

	t.Run("clear all", func(t *testing.T) {
		record := stateRecord(t, f, "lock-fields")
		record.Set("lock_id", "")
		record.Set("lock_payload", "")
		record.Set("lock_acquired_at", "")
		record.Set("lock_expires_at", "")

		if err := f.app.Save(record); err != nil {
			t.Fatalf("Save() error = %v, want a valid cleared save", err)
		}
	})
}

// TestIntentFieldsNeverSerialize proves governed saves leave the two intent
// fields false and that the API response never carries them.
func TestIntentFieldsNeverSerialize(t *testing.T) {
	t.Run("groups", func(t *testing.T) {
		f := newFixture(t)

		group := loadRecord(t, f, "groups", f.group.ID)
		if group.GetBool("confirm_destructive") {
			t.Fatal("groups.confirm_destructive is true after CreateGroup()")
		}

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/groups/records",
			Headers:            authHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`},
			NotExpectedContent: []string{"confirm_destructive"},
		})
	})

	t.Run("credentials", func(t *testing.T) {
		f := newFixture(t)

		credentials, err := f.app.FindAllRecords("terraform_credentials")
		if err != nil {
			t.Fatalf("find terraform credentials: %v", err)
		}

		if len(credentials) == 0 {
			t.Fatal("no terraform credential was created")
		}

		if credentials[0].GetBool("rotate_credential") {
			t.Fatal("terraform_credentials.rotate_credential is true after CreateGroup()")
		}

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/terraform_credentials/records",
			Headers:            authHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`},
			NotExpectedContent: []string{"rotate_credential"},
		})
	})
}

// TestEnrichHidesSecrets proves every principal, including a superuser, never
// sees wrapped keys, passwords, lock payloads, or intent fields.
func TestEnrichHidesSecrets(t *testing.T) {
	t.Run("groups", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/groups/records",
			Headers:            authHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`},
			NotExpectedContent: []string{"wrapped_key", "confirm_destructive"},
		})
	})

	t.Run("credentials", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/terraform_credentials/records",
			Headers:            authHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`},
			NotExpectedContent: []string{"password", "rotate_credential"},
		})
	})

	t.Run("logical_states", func(t *testing.T) {
		f := newFixture(t)

		acquireLock(t, f, "locked-state", "secrets-lock")

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/logical_states/records",
			Headers:            authHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`},
			NotExpectedContent: []string{"lock_id", "lock_payload", "OperationTypeApply", "state.json"},
		})
	})
}

// TestEnrichAddsLockMetadata proves logical_states responses carry the lock
// timing fields and a live marker, never the lock ID, and that an expired lease
// is marked not live.
func TestEnrichAddsLockMetadata(t *testing.T) {
	f := newFixture(t)

	lease := acquireLock(t, f, "live-lock", "live-lock-id")
	if lease == nil {
		t.Fatal("AcquireLock() lease = nil")
	}

	expired := createEmptyState(t, f, "expired-lock")

	past := time.Now().UTC().Add(-time.Hour)

	expired.Set("lock_id", "expired-lock-id")
	expired.Set("lock_payload", `{"ID":"expired-lock-id"}`)
	expired.Set("lock_acquired_at", past.Add(-time.Minute))
	expired.Set("lock_expires_at", past)

	if err := f.app.Save(expired); err != nil {
		t.Fatalf("save expired lease: %v", err)
	}

	res := runScenario(t, f, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                "/api/collections/logical_states/records",
		Headers:            authHeaders(f),
		ExpectedStatus:     http.StatusOK,
		ExpectedContent:    []string{`"lock_expires_at"`},
		NotExpectedContent: []string{"lock_id"},
	})

	var body struct {
		Items []map[string]any `json:"items"`
	}

	if err := json.Unmarshal(readBody(t, res), &body); err != nil {
		t.Fatalf("decode logical_states response: %v", err)
	}

	assertLockMetadata(t, findItem(t, body.Items, "name", "live-lock"), true)
	assertLockMetadata(t, findItem(t, body.Items, "name", "expired-lock"), false)
}

// assertLockMetadata checks the timing fields and the live marker and proves the
// lock ID is absent.
func assertLockMetadata(t *testing.T, item map[string]any, wantLive bool) {
	t.Helper()

	if got, ok := item["lock_id"]; ok {
		t.Errorf("lock_id = %v, want it hidden", got)
	}

	if _, ok := item["lock_acquired_at"]; !ok {
		t.Error("response has no lock_acquired_at")
	}

	if _, ok := item["lock_expires_at"]; !ok {
		t.Error("response has no lock_expires_at")
	}

	if got, ok := item["lock_live"].(bool); !ok || got != wantLive {
		t.Errorf("lock_live = %v, want %t", item["lock_live"], wantLive)
	}
}

// TestEnrichHidesFileFields proves a generic REST view of state_versions never
// exposes the stored file name or a file URL, and adds the current marker.
func TestEnrichHidesFileFields(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

	res := runScenario(t, f, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                "/api/collections/state_versions/records",
		Headers:            authHeaders(f),
		ExpectedStatus:     http.StatusOK,
		ExpectedContent:    []string{`"current":true`, `"sha256"`},
		NotExpectedContent: []string{"state.json", `"file"`, `"file:url"`},
	})

	if bytes.Contains(readBody(t, res), []byte("state.json")) {
		t.Error("state_versions response contains the stored file name")
	}
}

// TestHookChainCallsNext proves a successful API update runs the full framework
// chain: the request, validate, model, and enrich hooks all fire. The body is a
// no-op because every logical-state field is immutable through the API; no hook
// in this task is terminal, and the pre-existing file-download guard is the only
// deliberate replacement and is asserted in httpapi/download_test.go.
func TestHookChainCallsNext(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

	record := stateRecord(t, f, fixtureStateName)

	runScenario(t, f, pbtests.ApiScenario{
		Method:         http.MethodPatch,
		URL:            "/api/collections/logical_states/records/" + record.Id,
		Headers:        authHeaders(f),
		Body:           strings.NewReader(`{}`),
		ExpectedStatus: http.StatusOK,
		ExpectedContent: []string{
			`"name":"` + fixtureStateName + `"`,
		},
		ExpectedEvents: map[string]int{
			"*":                          0,
			"OnRecordUpdateRequest":      1,
			"OnModelValidate":            1,
			"OnRecordValidate":           1,
			"OnModelUpdate":              1,
			"OnRecordUpdate":             1,
			"OnModelUpdateExecute":       1,
			"OnRecordUpdateExecute":      1,
			"OnModelAfterUpdateSuccess":  1,
			"OnRecordAfterUpdateSuccess": 1,
			"OnRecordEnrich":             1,
		},
	})
}

// TestStoreLifecycleUpdatePassesValidators proves publication, lock, lease
// extension, release, and tombstone all pass the model validators.
func TestStoreLifecycleUpdatePassesValidators(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

	lease := acquireLock(t, f, fixtureStateName, "lifecycle-lock")
	if lease == nil {
		t.Fatal("AcquireLock() lease = nil")
	}

	publish(t, f, fixtureStateName, []byte(`{"serial":2}`), "lifecycle-lock")

	if _, err := f.st.ReleaseLock(
		context.Background(), f.group.ID, fixtureStateName, "lifecycle-lock",
		store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
	); err != nil {
		t.Fatalf("ReleaseLock() error = %v", err)
	}

	if err := f.st.Tombstone(
		context.Background(), f.group.ID, fixtureStateName, "",
		store.Actor{Type: "user", ID: f.user.Id, RequestID: fixtureRequestID},
	); err != nil {
		t.Fatalf("Tombstone() error = %v", err)
	}

	record := stateRecord(t, f, fixtureStateName)
	if got := record.GetString("status"); got != string(state.StatusTombstoned) {
		t.Errorf("state status = %q, want %q", got, state.StatusTombstoned)
	}
}

// TestDirectStatePatchRejected proves a superuser cannot forge a lifecycle or
// lock change through the generic REST update path.
func TestDirectStatePatchRejected(t *testing.T) {
	cases := []struct {
		name  string
		field string
		value string
	}{
		// A submitted status is the owner administration intent handled by
		// Task 3.6 and covered by TestStateAdmin*. Every other lifecycle and
		// lock field stays unreachable through the generic REST route.
		{name: "current_version", field: "current_version", value: `""`},
		{name: "tombstoned_at", field: "tombstoned_at", value: `"2026-12-13 00:00:00.000Z"`},
		{name: "purged_at", field: "purged_at", value: `"2026-12-13 00:00:00.000Z"`},
		{name: "lock_id", field: "lock_id", value: `"forged-lock"`},
		{name: "lock_payload", field: "lock_payload", value: `"forged-payload"`},
		{name: "lock_acquired_at", field: "lock_acquired_at", value: `"2026-12-13 00:00:00.000Z"`},
		{name: "lock_expires_at", field: "lock_expires_at", value: `"2026-12-13 00:00:00.000Z"`},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// Each fixture serves one HTTP scenario; PocketBase's test router
			// must not be served twice on the same app.
			f := newFixture(t)

			version := publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")
			record := stateRecord(t, f, fixtureStateName)

			body := fmt.Sprintf(`{"%s":%s}`, test.field, test.value)

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             "/api/collections/logical_states/records/" + record.Id,
				Headers:         authHeaders(f),
				Body:            strings.NewReader(body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			persisted := stateRecord(t, f, fixtureStateName)

			if got := persisted.GetString("status"); got != string(state.StatusActive) {
				t.Errorf("status = %q, want the unchanged %q", got, state.StatusActive)
			}

			if got := persisted.GetString("current_version"); got != version.ID {
				t.Errorf("current_version = %q, want the unchanged %q", got, version.ID)
			}

			if got := persisted.GetString("lock_id"); got != "" {
				t.Errorf("lock_id = %q, want empty", got)
			}
		})
	}
}

// TestInvalidStateNameRejectedOnDirectSave proves a direct model save cannot
// store a name that NormalizeName would change or reject.
func TestInvalidStateNameRejectedOnDirectSave(t *testing.T) {
	f := newFixture(t)

	states, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	for _, name := range []string{"BadName", "bad name", "bad/name", "../escape"} {
		record := core.NewRecord(states)
		record.Set("group", f.group.ID)
		record.Set("name", name)
		record.Set("status", string(state.StatusEmpty))

		if err := saveErr(f, record); err == nil {
			t.Fatalf("Save(name=%q) error = nil, want a rejection", name)
		}
	}

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

	record := stateRecord(t, f, fixtureStateName)
	record.Set("name", "UPPERCASE")

	if err := saveErr(f, record); err == nil {
		t.Fatal("Save() error = nil, want an uppercase name rejection")
	}

	if got := stateRecord(t, f, fixtureStateName).GetString("name"); got != fixtureStateName {
		t.Errorf("stored name = %q, want the unchanged %q", got, fixtureStateName)
	}
}

// TestInvalidStatusTransitionRejectedOnDirectSave proves CanTransition gates
// every model save, including the terminal purged status.
func TestInvalidStatusTransitionRejectedOnDirectSave(t *testing.T) {
	f := newFixture(t)

	publish(t, f, fixtureStateName, []byte(`{"serial":1}`), "")

	active := stateRecord(t, f, fixtureStateName)
	active.Set("status", string(state.StatusPurged))

	if err := saveErr(f, active); err == nil {
		t.Fatal("Save(active -> purged) error = nil, want a transition rejection")
	}

	purgeState(t, f, "terminal")

	terminal := stateRecord(t, f, "terminal")
	terminal.Set("status", string(state.StatusActive))

	if err := saveErr(f, terminal); err == nil {
		t.Fatal("Save(purged -> active) error = nil, want a terminal rejection")
	}
}

// TestLeaseOverrideValidatedOnDirectSave proves a group lease override must
// parse as a Go duration within 5m-24h, and that empty inherits the default.
func TestLeaseOverrideValidatedOnDirectSave(t *testing.T) {
	f := newFixture(t)

	cases := []struct {
		duration string
		valid    bool
	}{
		{duration: "", valid: true},
		{duration: "5m", valid: true},
		{duration: "24h", valid: true},
		{duration: "4m59s", valid: false},
		{duration: "24h1s", valid: false},
		{duration: "not-a-duration", valid: false},
	}

	for _, test := range cases {
		t.Run(fmt.Sprintf("%q", test.duration), func(t *testing.T) {
			record := loadRecord(t, f, "groups", f.group.ID)
			record.Set("lock_lease_duration", test.duration)

			err := saveErr(f, record)
			if test.valid && err != nil {
				t.Fatalf("Save(%q) error = %v, want nil", test.duration, err)
			}

			if !test.valid && err == nil {
				t.Fatalf("Save(%q) error = nil, want a lease rejection", test.duration)
			}
		})
	}
}

// loadRecord loads one record by collection and ID.
func loadRecord(t *testing.T, f *fixture, collection, id string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById(collection, id)
	if err != nil {
		t.Fatalf("find %s record %q: %v", collection, id, err)
	}

	return record
}

// findItem returns the map whose key equals value.
func findItem(t *testing.T, items []map[string]any, key, value string) map[string]any {
	t.Helper()

	for _, item := range items {
		if item[key] == value {
			return item
		}
	}

	t.Fatalf("no item with %s = %q in %v", key, value, items)

	return nil
}

// readBody reads the response body or fails the test.
func readBody(t *testing.T, res *http.Response) []byte {
	t.Helper()

	defer func() {
		_ = res.Body.Close()
	}()

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(res.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}

	return buf.Bytes()
}
