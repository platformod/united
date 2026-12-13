// SPDX-License-Identifier: MPL-2.0

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/httpapi"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	httpFixtureGroupName = "platform"
	httpFixtureOwnerPass = "owner-password-fixture-1234567890"
	httpFixtureRequestID = "req-httpapi-test"
	httpFixtureName      = "prod"
	httpFixtureToken     = "united-state-token"
)

// fixedClock is a state.Clock pinned to one instant.
type fixedClock struct {
	now time.Time
}

// Now returns the pinned instant.
func (c fixedClock) Now() time.Time {
	return c.now
}

// env is a migrated app with one group, its credential, and the store bound to
// the same clock and config.
type env struct {
	app      *pbtests.TestApp
	deps     *wire.Deps
	store    *store.Store
	clock    fixedClock
	group    store.Group
	username string
	password string
}

// newEnv builds the test app and creates one group with its first credential.
func newEnv(t *testing.T) *env {
	t.Helper()

	app, deps := integration.NewApp(t)
	seedSentinel(t, app, deps.Config)
	owner := createUser(t, app)

	clock := fixedClock{now: time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)}
	st := store.New(app, deps.Config, deps.Logger, clock)

	group, password, err := st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        owner.Id,
		RequestID: httpFixtureRequestID,
	}, httpFixtureGroupName)
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	credential := firstCredential(t, app, group.ID)

	return &env{
		app:      app,
		deps:     deps,
		store:    st,
		clock:    clock,
		group:    group,
		username: credential.GetString("username"),
		password: password,
	}
}

// seedSentinel writes the key sentinel the serve key gate would create. Tests
// create groups before the first request, so the sentinel must already exist.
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

// createUser saves one verified user and returns it.
func createUser(t *testing.T, app core.App) *core.Record {
	t.Helper()

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail("owner@example.test")
	record.SetPassword(httpFixtureOwnerPass)
	record.Set("verified", true)

	if err := app.Save(record); err != nil {
		t.Fatalf("save fixture user: %v", err)
	}

	return record
}

// firstCredential returns the group's first Terraform credential.
func firstCredential(t *testing.T, app core.App, groupID string) *core.Record {
	t.Helper()

	records, err := app.FindAllRecords("terraform_credentials")
	if err != nil {
		t.Fatalf("find credentials: %v", err)
	}

	for _, record := range records {
		if record.GetString("group") == groupID {
			return record
		}
	}

	t.Fatalf("no credential found for group %q", groupID)

	return nil
}

// seedState creates one active logical state with its current version.
func seedState(t *testing.T, e *env, name string, plaintext []byte) (stateID, versionID string) {
	t.Helper()

	groupKey := groupKey(t, e)
	envelope := encryptState(t, plaintext, groupKey)

	states, err := e.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(states)
	record.Set("group", e.group.ID)
	record.Set("name", name)
	record.Set("status", "active")

	saveRecord(t, e, record)

	versionID = seedVersion(t, e, record.Id, envelope, int64(len(plaintext)), digestHex(plaintext))

	record.Set("current_version", versionID)
	saveRecord(t, e, record)

	return record.Id, versionID
}

// seedVersion stores one version record with its encrypted file.
func seedVersion(t *testing.T, e *env, stateID, envelope string, plaintextBytes int64, digest string) string {
	t.Helper()

	versions, err := e.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	file, err := filesystem.NewFileFromBytes([]byte(envelope), "state.json")
	if err != nil {
		t.Fatalf("build state version file: %v", err)
	}

	record := core.NewRecord(versions)
	record.Set("logical_state", stateID)
	record.Set("file", file)
	record.Set("plaintext_bytes", plaintextBytes)
	record.Set("sha256", digest)

	saveRecord(t, e, record)

	return record.Id
}

// groupKey unwraps the fixture group's data key with the master key.
func groupKey(t *testing.T, e *env) string {
	t.Helper()

	record, err := e.app.FindRecordById("groups", e.group.ID)
	if err != nil {
		t.Fatalf("find group record: %v", err)
	}

	key, err := crypto.UnwrapGroupKey(record.GetString("wrapped_key"), e.deps.Config.MasterKey)
	if err != nil {
		t.Fatalf("unwrap group key: %v", err)
	}

	return key
}

// encryptState returns the base64 envelope for plaintext.
func encryptState(t *testing.T, plaintext []byte, key string) string {
	t.Helper()

	envelope, err := crypto.EncryptState(plaintext, key)
	if err != nil {
		t.Fatalf("encrypt fixture state: %v", err)
	}

	return envelope
}

// digestHex returns the lowercase hex SHA-256 of plaintext.
func digestHex(plaintext []byte) string {
	digest := sha256.Sum256(plaintext)

	return hex.EncodeToString(digest[:])
}

// saveRecord saves a record or fails the test.
func saveRecord(t *testing.T, e *env, record *core.Record) {
	t.Helper()

	if err := e.app.Save(record); err != nil {
		t.Fatalf("save %s record: %v", record.Collection().Name, err)
	}
}

// setStateStatus updates one logical state's lifecycle status.
func setStateStatus(t *testing.T, e *env, stateID, status string) {
	t.Helper()

	record, err := e.app.FindRecordById("logical_states", stateID)
	if err != nil {
		t.Fatalf("find state record: %v", err)
	}

	record.Set("status", status)
	saveRecord(t, e, record)
}

// setGroupStatus updates the fixture group's lifecycle status.
func setGroupStatus(t *testing.T, e *env, status string) {
	t.Helper()

	record, err := e.app.FindRecordById("groups", e.group.ID)
	if err != nil {
		t.Fatalf("find group record: %v", err)
	}

	record.Set("status", status)
	saveRecord(t, e, record)
}

// basicAuth returns the Basic Auth header for username and password.
func basicAuth(username, password string) map[string]string {
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))

	return map[string]string{"Authorization": "Basic " + encoded}
}

// stateURL returns the state route URL for the fixture group.
func stateURL(e *env, name string) string {
	return "/state/" + e.group.ID + "/" + name
}

// runScenario runs one ApiScenario against the environment's app and returns
// its response. Each scenario needs its own app: PocketBase's test router binds
// UI extension routes on every OnServe trigger, so one app serves one request.
func runScenario(t *testing.T, e *env, scenario pbtests.ApiScenario) *http.Response {
	t.Helper()

	var response *http.Response

	after := scenario.AfterTestFunc
	scenario.TestAppFactory = func(testing.TB) *pbtests.TestApp { return e.app }
	scenario.DisableTestAppCleanup = true
	scenario.AfterTestFunc = func(tb testing.TB, scenarioApp *pbtests.TestApp, res *http.Response) {
		response = res

		if after != nil {
			after(tb, scenarioApp, res)
		}
	}

	scenario.Test(t)

	if response == nil {
		t.Fatal("ApiScenario did not run")
	}

	return response
}

// readBody reads the response body or fails the test.
func readBody(t *testing.T, res *http.Response) []byte {
	t.Helper()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}

	return body
}

// TestGetReturnsStateBytes proves GET returns the exact current bytes as JSON.
func TestGetReturnsStateBytes(t *testing.T) {
	e := newEnv(t)

	plaintext := []byte(`{"serial":1,"marker":"` + httpFixtureToken + `"}`)
	seedState(t, e, httpFixtureName, plaintext)

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{httpFixtureToken},
		ExpectedEvents:  map[string]int{"*": 0},
	})

	if got := readBody(t, res); !bytes.Equal(got, plaintext) {
		t.Errorf("GET body = %q, want %q", got, plaintext)
	}

	if got := res.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json")
	}
}

// TestGetReturns404ForMissingState proves an absent state is not found.
func TestGetReturns404ForMissingState(t *testing.T) {
	e := newEnv(t)
	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             stateURL(e, "absent"),
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
		ExpectedEvents:  map[string]int{"*": 0},
	})
}

// TestGetReturns404ForTombstonedState proves a tombstoned state is not found by
// the Terraform GET path.
func TestGetReturns404ForTombstonedState(t *testing.T) {
	e := newEnv(t)

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
	setStateStatus(t, e, stateID, "tombstoned")

	runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusNotFound,
		ExpectedContent: []string{`"status":404`},
		ExpectedEvents:  map[string]int{"*": 0},
	})
}

// TestGetReturns404ForInactiveStates proves empty and purged states are also
// indistinguishable from missing states.
func TestGetReturns404ForInactiveStates(t *testing.T) {
	for _, status := range []string{"empty", "purged"} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)

			stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
			setStateStatus(t, e, stateID, status)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodGet,
				URL:             stateURL(e, httpFixtureName),
				Headers:         basicAuth(e.username, e.password),
				ExpectedStatus:  http.StatusNotFound,
				ExpectedContent: []string{`"status":404`},
				ExpectedEvents:  map[string]int{"*": 0},
			})
		})
	}
}

// TestGetReturns401WithoutAuth proves every authentication failure is a 401 with
// a Basic challenge.
func TestGetReturns401WithoutAuth(t *testing.T) {
	tests := []struct {
		name    string
		headers func(e *env) map[string]string
	}{
		{name: "missing header", headers: func(*env) map[string]string { return nil }},
		{name: "malformed header", headers: func(*env) map[string]string {
			return map[string]string{"Authorization": "Basic !!!not-base64!!!"}
		}},
		{name: "wrong scheme", headers: func(*env) map[string]string {
			return map[string]string{"Authorization": "Bearer token"}
		}},
		{name: "unknown user", headers: func(e *env) map[string]string {
			return basicAuth("missing-user", e.password)
		}},
		{name: "wrong password", headers: func(e *env) map[string]string {
			return basicAuth(e.username, "definitely-the-wrong-password-1234567890")
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)
			seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

			res := runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodGet,
				URL:             stateURL(e, httpFixtureName),
				Headers:         test.headers(e),
				ExpectedStatus:  http.StatusUnauthorized,
				ExpectedContent: []string{`"status":401`},
				ExpectedEvents:  map[string]int{"*": 0},
			})

			if got := res.Header.Get("WWW-Authenticate"); got != `Basic realm="united"` {
				t.Errorf("WWW-Authenticate = %q, want %q", got, `Basic realm="united"`)
			}
		})
	}
}

// TestGetReturns401ForWrongGroup proves a credential bound to another group is a
// 401, never a 404.
func TestGetReturns401ForWrongGroup(t *testing.T) {
	e := newEnv(t)

	if _, _, err := e.store.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        ownerID(t, e),
		RequestID: httpFixtureRequestID,
	}, "other-group"); err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	other, err := e.app.FindFirstRecordByFilter("groups", "name = {:name}", dbx.Params{"name": "other-group"})
	if err != nil {
		t.Fatalf("find other group: %v", err)
	}

	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	// The other group has no state at this name, so a 404 would prove the
	// handler checked state existence before authorization.
	runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             "/state/" + other.Id + "/" + httpFixtureName,
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
		ExpectedEvents:  map[string]int{"*": 0},
	})
}

// ownerID returns the fixture user ID from the group's owner membership.
func ownerID(t *testing.T, e *env) string {
	t.Helper()

	membership, err := e.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && role = 'owner'",
		dbx.Params{"group": e.group.ID},
	)
	if err != nil {
		t.Fatalf("find owner membership: %v", err)
	}

	return membership.GetString("user")
}

// TestGetReturns403ForSuspendedGroup proves suspended and pending-retirement
// groups get 403 after a valid credential check.
func TestGetReturns403ForSuspendedGroup(t *testing.T) {
	for _, status := range []string{"suspended", "pending_retirement"} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)
			seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
			setGroupStatus(t, e, status)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodGet,
				URL:             stateURL(e, httpFixtureName),
				Headers:         basicAuth(e.username, e.password),
				ExpectedStatus:  http.StatusForbidden,
				ExpectedContent: []string{`"status":403`},
				ExpectedEvents:  map[string]int{"*": 0},
			})
		})
	}
}

// TestGetDoesNotReturn404ForAuthFailure proves authentication runs before the
// state lookup, so an auth failure never leaks state existence.
func TestGetDoesNotReturn404ForAuthFailure(t *testing.T) {
	for _, headers := range []func(*env) map[string]string{
		func(*env) map[string]string { return nil },
		func(e *env) map[string]string {
			return basicAuth(e.username, "definitely-the-wrong-password-1234567890")
		},
	} {
		e := newEnv(t)

		runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodGet,
			URL:             stateURL(e, "absent"),
			Headers:         headers(e),
			ExpectedStatus:  http.StatusUnauthorized,
			ExpectedContent: []string{`"status":401`},
			ExpectedEvents:  map[string]int{"*": 0},
		})
	}
}

// TestGetReturnsContentMD5 proves the response carries the Terraform-compatible
// base64 MD5 of the decrypted bytes.
func TestGetReturnsContentMD5(t *testing.T) {
	e := newEnv(t)

	plaintext := []byte(`{"serial":9,"marker":"` + httpFixtureToken + `"}`)
	seedState(t, e, httpFixtureName, plaintext)

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{httpFixtureToken},
		ExpectedEvents:  map[string]int{"*": 0},
	})

	digest := md5.Sum(plaintext) //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	want := base64.StdEncoding.EncodeToString(digest[:])

	if got := res.Header.Get("Content-MD5"); got != want {
		t.Errorf("Content-MD5 = %q, want %q", got, want)
	}
}

// TestStateMiddlewareStripsLockIDFromURL proves a rejected request cannot log a
// lock ID: the query string is cleared before the activity logger reads the URL.
func TestStateMiddlewareStripsLockIDFromURL(t *testing.T) {
	e := newEnv(t)
	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	const lockID = "lock-secret-9f3ab27c"

	var loggedURI string

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             stateURL(e, httpFixtureName) + "?ID=" + lockID,
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
		ExpectedEvents:  map[string]int{"*": 0},
		BeforeTestFunc: func(_ testing.TB, _ *pbtests.TestApp, se *core.ServeEvent) {
			// Mimic the activity logger: observe the request URL after the whole
			// chain, including the middleware that strips the query string.
			se.Router.BindFunc(func(re *core.RequestEvent) error {
				err := re.Next()
				loggedURI = re.Request.URL.RequestURI()

				return err
			})
		},
	})

	if strings.Contains(loggedURI, lockID) {
		t.Errorf("logged request URI %q still contains the lock ID", loggedURI)
	}

	if loggedURI != stateURL(e, httpFixtureName) {
		t.Errorf("logged request URI = %q, want %q", loggedURI, stateURL(e, httpFixtureName))
	}

	if body := readBody(t, res); strings.Contains(string(body), lockID) {
		t.Error("response body contains the lock ID")
	}
}

// TestStateRoutesReturn405WithAllow proves HEAD, OPTIONS, and unknown methods
// return 405 with the full Terraform method list.
func TestStateRoutesReturn405WithAllow(t *testing.T) {
	wantAllow := "GET, POST, PUT, DELETE, LOCK, UNLOCK"

	tests := []struct {
		method string
		body   bool
	}{
		{method: http.MethodHead},
		{method: http.MethodOptions, body: true},
		{method: http.MethodPatch, body: true},
	}

	for _, test := range tests {
		t.Run(test.method, func(t *testing.T) {
			e := newEnv(t)

			scenario := pbtests.ApiScenario{
				Method:         test.method,
				URL:            stateURL(e, httpFixtureName),
				ExpectedStatus: http.StatusMethodNotAllowed,
				ExpectedEvents: map[string]int{"*": 0},
			}

			if test.body {
				scenario.ExpectedContent = []string{`"status":405`}
			}

			res := runScenario(t, e, scenario)

			if got := res.Header.Get("Allow"); got != wantAllow {
				t.Errorf("Allow = %q, want %q", got, wantAllow)
			}
		})
	}
}

// TestStateBodyLimitReplacesFrameworkDefault proves the configured state limit
// replaces PocketBase's 32 MiB framework default instead of stacking with it.
func TestStateBodyLimitReplacesFrameworkDefault(t *testing.T) {
	app, err := pbtests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)

	baseRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatalf("apis.NewRouter() error = %v", err)
	}

	cfg := &config.Config{MaxStateSize: 50 << 20}
	httpapi.Register(&core.ServeEvent{App: app, Router: baseRouter}, httpapi.Deps{Config: cfg})

	mux, err := baseRouter.BuildMux()
	if err != nil {
		t.Fatalf("BuildMux() error = %v", err)
	}

	// 40 MiB is above the framework's 32 MiB default but below the configured
	// limit. A 413 here would mean the default still caps the state routes; the
	// 401 proves the body limit passed and authentication rejected the request.
	belowLimit := httptest.NewRequest(http.MethodGet, "/state/group/name", nil)
	belowLimit.ContentLength = 40 << 20

	belowRecorder := httptest.NewRecorder()
	mux.ServeHTTP(belowRecorder, belowLimit)

	if belowRecorder.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("40 MiB request rejected by the framework default body limit")
	}

	if belowRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("40 MiB request status = %d, want %d", belowRecorder.Code, http.StatusUnauthorized)
	}

	// 70 MiB is above the configured limit, proving the group limit is live.
	aboveLimit := httptest.NewRequest(http.MethodGet, "/state/group/name", nil)
	aboveLimit.ContentLength = 70 << 20

	aboveRecorder := httptest.NewRecorder()
	mux.ServeHTTP(aboveRecorder, aboveLimit)

	if aboveRecorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("70 MiB request status = %d, want %d", aboveRecorder.Code, http.StatusRequestEntityTooLarge)
	}
}

// TestStateNameNormalization proves a mixed-case route name is stored
// normalized and remains addressable through the same normalized path, and that
// an unnormalizable name is a 400.
func TestStateNameNormalization(t *testing.T) {
	e := newEnv(t)

	handler := httpapi.New(httpapi.Deps{
		App:      e.app,
		Verifier: e.store,
		States:   e.store,
		Locks:    e.store,
		Access:   e.store,
		Clock:    e.clock,
		Logger:   e.deps.Logger,
		Config:   e.deps.Config,
	})

	plaintext := []byte(`{"serial":1,"marker":"normalized-name-marker"}`)
	headers := basicAuth(e.username, e.password)

	// POST with mixed case.
	post := serveStateRequest(handler, http.MethodPost, stateURL(e, "Prod-Mixed"), plaintext, headers)
	requireStatus(t, post, http.StatusOK)

	// The stored name is normalized.
	if _, err := e.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": e.group.ID, "name": "prod-mixed"},
	); err != nil {
		t.Fatalf("normalized state is not stored: %v", err)
	}

	// GET with a differently cased but equivalent name.
	get := serveStateRequest(handler, http.MethodGet, stateURL(e, "PROD-MIXED"), nil, headers)
	requireStatus(t, get, http.StatusOK)

	if got := get.Body.Bytes(); !bytes.Equal(got, plaintext) {
		t.Errorf("GET body = %q, want %q", got, plaintext)
	}

	// DELETE with mixed case tombstones the normalized state.
	del := serveStateRequest(handler, http.MethodDelete, stateURL(e, "Prod-Mixed"), nil, headers)
	requireStatus(t, del, http.StatusOK)

	// An invalid name never reaches the store.
	invalid := serveStateRequest(handler, http.MethodPost, stateURL(e, "bad!name"), plaintext, headers)
	requireStatus(t, invalid, http.StatusBadRequest)
}

// serveStateRequest runs one state request through handler.
func serveStateRequest(
	handler http.Handler,
	method, url string,
	body []byte,
	headers map[string]string,
) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, url, bytes.NewReader(body))

	for key, value := range headers {
		request.Header.Set(key, value)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder
}

// requireStatus fails when the recorder does not have the expected status.
func requireStatus(t *testing.T, recorder *httptest.ResponseRecorder, want int) {
	t.Helper()

	if recorder.Code != want {
		t.Fatalf("status = %d, want %d", recorder.Code, want)
	}
}

// seedStateLease stores a lock lease on an existing logical state.
func seedStateLease(t *testing.T, e *env, stateID, lockID string, expiresAt time.Time) {
	t.Helper()

	record, err := e.app.FindRecordById("logical_states", stateID)
	if err != nil {
		t.Fatalf("find state record: %v", err)
	}

	record.Set("lock_id", lockID)
	record.Set("lock_acquired_at", e.clock.now)
	record.Set("lock_expires_at", expiresAt)

	saveRecord(t, e, record)
}

// TestPostAndPutReturn200 proves both write methods return 200 with an empty
// body.
func TestPostAndPutReturn200(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			e := newEnv(t)

			runScenario(t, e, pbtests.ApiScenario{
				Method:         method,
				URL:            stateURL(e, httpFixtureName),
				Headers:        basicAuth(e.username, e.password),
				Body:           strings.NewReader(`{"serial":1}`),
				ExpectedStatus: http.StatusOK,
			})
		})
	}
}

// TestPublishAcceptsPUT proves PUT publishes exactly like POST.
func TestPublishAcceptsPUT(t *testing.T) {
	e := newEnv(t)

	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	plaintext := []byte(`{"serial":2,"marker":"` + httpFixtureToken + `"}`)

	runScenario(t, e, pbtests.ApiScenario{
		Method:         http.MethodPut,
		URL:            stateURL(e, httpFixtureName),
		Headers:        basicAuth(e.username, e.password),
		Body:           bytes.NewReader(plaintext),
		ExpectedStatus: http.StatusOK,
	})

	body, _, err := e.store.ReadState(context.Background(), e.group.ID, httpFixtureName)
	if err != nil {
		t.Fatalf("ReadState() error = %v", err)
	}

	if !bytes.Equal(body, plaintext) {
		t.Errorf("ReadState() body = %q, want the PUT body %q", body, plaintext)
	}
}

// TestPublishRejectsEmptyBody proves R24: POST and PUT reject an empty body as
// a 400 and create no state.
func TestPublishRejectsEmptyBody(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			e := newEnv(t)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          method,
				URL:             stateURL(e, httpFixtureName),
				Headers:         basicAuth(e.username, e.password),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertNoState(t, e)
		})
	}
}

// TestPublishWritesEmptySuccessBody proves a successful POST or PUT writes zero
// response bytes.
func TestPublishWritesEmptySuccessBody(t *testing.T) {
	e := newEnv(t)

	handler := httpapi.New(httpapi.Deps{
		App:      e.app,
		Verifier: e.store,
		States:   e.store,
		Clock:    e.clock,
		Logger:   e.deps.Logger,
		Config:   e.deps.Config,
	})

	for _, method := range []string{http.MethodPost, http.MethodPut} {
		name := "write-" + strings.ToLower(method)

		request := httptest.NewRequest(method, stateURL(e, name), strings.NewReader(`{"serial":1}`))
		request.SetBasicAuth(e.username, e.password)

		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want %d", method, response.Code, http.StatusOK)
		}

		if response.Body.Len() != 0 {
			t.Errorf("%s response body = %q, want zero bytes", method, response.Body.String())
		}
	}
}

// TestPublishRejectsOversize proves the plaintext cap is enforced before a
// declared length is read and when a chunked body crosses it.
func TestPublishRejectsOversize(t *testing.T) {
	t.Run("declared length", func(t *testing.T) {
		e := newEnv(t)
		e.deps.Config.MaxStateSize = 16

		body := strings.NewReader(strings.Repeat("x", 17))

		runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             stateURL(e, httpFixtureName),
			Headers:         basicAuth(e.username, e.password),
			Body:            body,
			ExpectedStatus:  http.StatusRequestEntityTooLarge,
			ExpectedContent: []string{`"status":413`},
		})

		if body.Len() != 17 {
			t.Error("the request body was read before the declared length was rejected")
		}
	})

	t.Run("chunked crossing", func(t *testing.T) {
		e := newEnv(t)
		e.deps.Config.MaxStateSize = 16

		// io.LimitReader is not one of the types httptest recognizes, so the
		// request has ContentLength -1 and models a chunked body.
		body := io.LimitReader(strings.NewReader(strings.Repeat("x", 17)), 17)

		runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             stateURL(e, httpFixtureName),
			Headers:         basicAuth(e.username, e.password),
			Body:            body,
			ExpectedStatus:  http.StatusRequestEntityTooLarge,
			ExpectedContent: []string{`"status":413`},
		})
	})
}

// TestPublishRejectsContentLengthMismatch proves a declared length that differs
// from the received length is a 400.
func TestPublishRejectsContentLengthMismatch(t *testing.T) {
	e := newEnv(t)

	handler := httpapi.New(httpapi.Deps{
		App:      e.app,
		Verifier: e.store,
		States:   e.store,
		Clock:    e.clock,
		Logger:   e.deps.Logger,
		Config:   e.deps.Config,
	})

	body := []byte(`{"serial":1}`)

	for _, declared := range []int64{int64(len(body)) - 1, int64(len(body)) + 1} {
		request := httptest.NewRequest(http.MethodPost, stateURL(e, httpFixtureName), bytes.NewReader(body))
		request.ContentLength = declared
		request.SetBasicAuth(e.username, e.password)

		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)

		if response.Code != http.StatusBadRequest {
			t.Errorf("declared length %d status = %d, want %d", declared, response.Code, http.StatusBadRequest)
		}
	}

	assertNoState(t, e)
}

// TestPublishRejectsBadContentMD5 proves a malformed or mismatched Content-MD5
// is a 400.
func TestPublishRejectsBadContentMD5(t *testing.T) {
	tests := []struct {
		name string
		md5  func(body []byte) string
	}{
		{
			name: "malformed",
			md5: func([]byte) string {
				return "not-a-valid-base64-digest"
			},
		},
		{
			name: "mismatched",
			md5: func([]byte) string {
				digest := md5.Sum([]byte("different bytes")) //nolint:gosec // Required by the Terraform contract.

				return base64.StdEncoding.EncodeToString(digest[:])
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)

			body := []byte(`{"serial":1}`)
			headers := basicAuth(e.username, e.password)
			headers["Content-MD5"] = test.md5(body)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodPost,
				URL:             stateURL(e, httpFixtureName),
				Headers:         headers,
				Body:            bytes.NewReader(body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertNoState(t, e)
		})
	}
}

// assertNoState proves the named state was never created.
func assertNoState(t *testing.T, e *env) {
	t.Helper()

	_, _, err := e.store.ReadState(context.Background(), e.group.ID, httpFixtureName)
	if !errors.Is(err, store.ErrStateNotFound) {
		t.Errorf("ReadState() error = %v, want %v after a rejected write", err, store.ErrStateNotFound)
	}
}

// stateWriteRejection is one publication rejection and its HTTP status.
type stateWriteRejection struct {
	name   string
	setup  func(*testing.T, *env) string
	status int
}

// TestStateWriteMapsRejections proves every publication rejection maps to the
// documented HTTP status.
func TestStateWriteMapsRejections(t *testing.T) {
	for _, test := range stateWriteRejectionCases() {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)
			url := test.setup(t, e)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodPost,
				URL:             url,
				Headers:         basicAuth(e.username, e.password),
				Body:            strings.NewReader(`{"serial":2}`),
				ExpectedStatus:  test.status,
				ExpectedContent: []string{`"status":` + strconv.Itoa(test.status)},
			})
		})
	}
}

// stateWriteRejectionCases returns each rejection status mapping.
func stateWriteRejectionCases() []stateWriteRejection {
	return []stateWriteRejection{
		{name: "missing lock ID", setup: rejectMissingLock, status: http.StatusConflict},
		{name: "mismatched lock ID", setup: rejectMismatchedLock, status: http.StatusConflict},
		{name: "stale lock ID", setup: rejectStaleLock, status: http.StatusConflict},
		{name: "tombstoned state", setup: rejectTombstonedState, status: http.StatusConflict},
		{name: "purged state", setup: rejectPurgedState, status: http.StatusGone},
	}
}

// rejectMissingLock seeds a live lease and returns the URL without an ID.
func rejectMissingLock(t *testing.T, e *env) string {
	t.Helper()

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
	seedStateLease(t, e, stateID, "the-live-lock", time.Now().Add(10*time.Minute))

	return stateURL(e, httpFixtureName)
}

// rejectMismatchedLock seeds a live lease and returns a different ID.
func rejectMismatchedLock(t *testing.T, e *env) string {
	t.Helper()

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
	seedStateLease(t, e, stateID, "the-live-lock", time.Now().Add(10*time.Minute))

	return stateURL(e, httpFixtureName) + "?ID=another-lock"
}

// rejectStaleLock returns an ID with no live lease.
func rejectStaleLock(t *testing.T, e *env) string {
	t.Helper()

	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	return stateURL(e, httpFixtureName) + "?ID=stale-lock"
}

// rejectTombstonedState seeds a tombstoned state.
func rejectTombstonedState(t *testing.T, e *env) string {
	t.Helper()

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
	setStateStatus(t, e, stateID, "tombstoned")

	return stateURL(e, httpFixtureName)
}

// rejectPurgedState seeds a purged state.
func rejectPurgedState(t *testing.T, e *env) string {
	t.Helper()

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
	setStateStatus(t, e, stateID, "purged")

	return stateURL(e, httpFixtureName)
}

// deleteURL returns the state URL with an optional lock ID query parameter.
func deleteURL(e *env, name, lockID string) string {
	url := stateURL(e, name)
	if lockID != "" {
		url += "?ID=" + lockID
	}

	return url
}

// logicalStateRecord loads the fixture group's logical state by name.
func logicalStateRecord(t *testing.T, e *env, name string) *core.Record {
	t.Helper()

	record, err := e.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": e.group.ID, "name": name},
	)
	if err != nil {
		t.Fatalf("find logical state %q: %v", name, err)
	}

	return record
}

// TestDeleteReturns200 proves DELETE tombstones the state and writes no
// response body.
func TestDeleteReturns200(t *testing.T) {
	e := newEnv(t)

	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            deleteURL(e, httpFixtureName, ""),
		Headers:        basicAuth(e.username, e.password),
		ExpectedStatus: http.StatusOK,
	})

	if body := readBody(t, res); len(body) != 0 {
		t.Errorf("DELETE response body = %q, want zero bytes", body)
	}

	record := logicalStateRecord(t, e, httpFixtureName)

	if got := record.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	// The registered routes use the production clock, so assert the timestamp
	// exists rather than pinning it to the test clock.
	if got := record.GetDateTime("tombstoned_at"); got.IsZero() {
		t.Error("tombstoned_at is empty")
	}
}

// deleteOutcome is one delete response expectation. setup seeds the state and
// returns the lock ID to present.
type deleteOutcome struct {
	name       string
	setup      func(*testing.T, *env) string
	wantStatus int
}

// deleteOutcomeCases returns each documented DELETE outcome.
func deleteOutcomeCases() []deleteOutcome {
	return []deleteOutcome{
		{
			name: "never created is a no-op",
			setup: func(*testing.T, *env) string {
				return ""
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "missing lock ID is a conflict",
			setup:      seedLiveLeaseWithPayload(""),
			wantStatus: http.StatusConflict,
		},
		{
			name:       "mismatched lock ID is a conflict",
			setup:      seedLiveLeaseWithPayload("another-lock"),
			wantStatus: http.StatusConflict,
		},
		{
			name: "matching lock ID succeeds",
			setup: func(t *testing.T, e *env) string {
				t.Helper()
				stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
				seedStateLease(t, e, stateID, "the-live-lock", time.Now().Add(10*time.Minute))

				return "the-live-lock"
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "stale lock ID without a lease succeeds",
			setup: func(t *testing.T, e *env) string {
				t.Helper()
				seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

				return "stale-lock"
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "tombstoned state is a no-op",
			setup:      seedStateWithStatus("tombstoned"),
			wantStatus: http.StatusOK,
		},
		{
			name:       "purged state is a no-op",
			setup:      seedStateWithStatus("purged"),
			wantStatus: http.StatusOK,
		},
	}
}

// seedLiveLeaseWithPayload seeds a live lease with a stored payload and returns
// the lock ID to present.
func seedLiveLeaseWithPayload(lockID string) func(*testing.T, *env) string {
	return func(t *testing.T, e *env) string {
		t.Helper()

		stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
		seedLockWithPayload(
			t,
			e,
			stateID,
			"the-live-lock",
			`{"ID":"the-live-lock","Info":"`+lockPayloadMarker+`"}`,
			time.Now().Add(10*time.Minute),
		)

		return lockID
	}
}

// seedStateWithStatus seeds a state and forces one lifecycle status.
func seedStateWithStatus(status string) func(*testing.T, *env) string {
	return func(t *testing.T, e *env) string {
		t.Helper()

		stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
		setStateStatus(t, e, stateID, status)

		return ""
	}
}

// TestDeleteMapsOutcomes proves each delete outcome maps to its documented
// HTTP status and that a 409 never leaks the stored lock payload.
func TestDeleteMapsOutcomes(t *testing.T) {
	for _, test := range deleteOutcomeCases() {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)
			lockID := test.setup(t, e)

			if test.wantStatus == http.StatusOK {
				// A successful DELETE always writes an empty body.
				res := runScenario(t, e, pbtests.ApiScenario{
					Method:         http.MethodDelete,
					URL:            deleteURL(e, httpFixtureName, lockID),
					Headers:        basicAuth(e.username, e.password),
					ExpectedStatus: http.StatusOK,
				})

				if body := readBody(t, res); len(body) != 0 {
					t.Errorf("DELETE response body = %q, want zero bytes", body)
				}

				return
			}

			res := runScenario(t, e, pbtests.ApiScenario{
				Method:          http.MethodDelete,
				URL:             deleteURL(e, httpFixtureName, lockID),
				Headers:         basicAuth(e.username, e.password),
				ExpectedStatus:  test.wantStatus,
				ExpectedContent: []string{`"status":` + strconv.Itoa(test.wantStatus)},
			})

			if body := readBody(t, res); strings.Contains(string(body), lockPayloadMarker) {
				t.Error("DELETE conflict response contains the stored lock payload")
			}
		})
	}
}

// TestDeleteRequiresAuth proves DELETE requires the route-bound credential.
func TestDeleteRequiresAuth(t *testing.T) {
	e := newEnv(t)
	seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodDelete,
		URL:             deleteURL(e, httpFixtureName, ""),
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
		ExpectedEvents:  map[string]int{"*": 0},
	})
}

// TestDeleteNeverCreatedLeavesNoRows proves DELETE on a never-created path
// writes no logical state row and no audit event.
func TestDeleteNeverCreatedLeavesNoRows(t *testing.T) {
	e := newEnv(t)

	// Creating the fixture group writes its own audit event; the delete must
	// add none.
	before, err := e.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	runScenario(t, e, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            deleteURL(e, httpFixtureName, ""),
		Headers:        basicAuth(e.username, e.password),
		ExpectedStatus: http.StatusOK,
	})

	states, err := e.app.FindAllRecords("logical_states")
	if err != nil {
		t.Fatalf("find logical states: %v", err)
	}

	if len(states) != 0 {
		t.Errorf("logical state count = %d, want 0", len(states))
	}

	events, err := e.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	if len(events) != len(before) {
		t.Errorf("audit event count = %d, want the unchanged %d", len(events), len(before))
	}
}

// TestDeleteWritesAuditEvent proves the HTTP delete path records one
// state_tombstoned event for the credential actor.
func TestDeleteWritesAuditEvent(t *testing.T) {
	e := newEnv(t)

	stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))

	runScenario(t, e, pbtests.ApiScenario{
		Method:         http.MethodDelete,
		URL:            deleteURL(e, httpFixtureName, ""),
		Headers:        basicAuth(e.username, e.password),
		ExpectedStatus: http.StatusOK,
	})

	events, err := e.app.FindAllRecords("audit_events")
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	var tombstones []*core.Record

	for _, event := range events {
		if event.GetString("event_type") == "state_tombstoned" {
			tombstones = append(tombstones, event)
		}
	}

	if len(tombstones) != 1 {
		t.Fatalf("state_tombstoned event count = %d, want 1", len(tombstones))
	}

	event := tombstones[0]

	if got := event.GetString("actor_type"); got != "terraform_credential" {
		t.Errorf("audit actor_type = %q, want %q", got, "terraform_credential")
	}

	if got := event.GetString("subject_type"); got != "logical_state" {
		t.Errorf("audit subject_type = %q, want %q", got, "logical_state")
	}

	if got := event.GetString("subject_id"); got != stateID {
		t.Errorf("audit subject_id = %q, want %q", got, stateID)
	}

	if got := event.GetString("group_id"); got != e.group.ID {
		t.Errorf("audit group_id = %q, want %q", got, e.group.ID)
	}
}

// TestNewServesStateReads proves New builds the same routes as Register.
func TestNewServesStateReads(t *testing.T) {
	e := newEnv(t)

	plaintext := []byte(`{"serial":11,"marker":"` + httpFixtureToken + `"}`)
	seedState(t, e, httpFixtureName, plaintext)

	handler := httpapi.New(httpapi.Deps{
		App:      e.app,
		Verifier: e.store,
		States:   e.store,
		Clock:    e.clock,
		Logger:   e.deps.Logger,
		Config:   e.deps.Config,
	})

	request := httptest.NewRequest(http.MethodGet, stateURL(e, httpFixtureName), nil)
	request.SetBasicAuth(e.username, e.password)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("New() GET status = %d, want %d", response.Code, http.StatusOK)
	}

	if got := response.Body.Bytes(); !bytes.Equal(got, plaintext) {
		t.Errorf("New() GET body = %q, want %q", got, plaintext)
	}
}
