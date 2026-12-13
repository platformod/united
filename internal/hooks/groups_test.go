// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/store"
)

const (
	// credentialHeader is the one-time secret response header.
	credentialHeader = "X-United-Credential" //nolint:gosec // A header name, not a credential.
	// createGroupURL is the generic PocketBase create route for groups.
	createGroupURL = "/api/collections/groups/records"
)

// TestCreateGroupReturnsSecretOnce proves the API create returns the one-time
// credential exactly once, that it authenticates, and that a later list never
// repeats it. It also proves client-supplied protected fields are ignored.
//
//nolint:funlen // The create and list proofs need their own fixtures.
func TestCreateGroupReturnsSecretOnce(t *testing.T) {
	f := newFixture(t)

	body := `{"name":"governed","status":"suspended","wrapped_key":"evil","retention_days":365}`

	res := runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             createGroupURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(body),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"name":"governed"`, `"status":"active"`, `"retention_days":30`},
		// No protected field or client-supplied key may reach the response.
		NotExpectedContent: []string{"wrapped_key", "evil", "365"},
	})

	secrets := res.Header.Values(credentialHeader)
	if len(secrets) != 1 {
		t.Fatalf("%s header count = %d, want exactly 1", credentialHeader, len(secrets))
	}

	secret := secrets[0]
	if secret == "" {
		t.Fatalf("%s header is empty", credentialHeader)
	}

	assertCredentialSecretShape(t, secret)

	responseBody := readBody(t, res)
	if bytes.Contains(responseBody, []byte(secret)) {
		t.Fatal("response body contains the one-time credential secret")
	}

	group, err := f.app.FindFirstRecordByFilter(
		"groups",
		"name = {:name}",
		dbx.Params{"name": "governed"},
	)
	if err != nil {
		t.Fatalf("find created group: %v", err)
	}

	assertCreatedGroupIsGoverned(t, f, group)

	credential, err := f.app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.Id},
	)
	if err != nil {
		t.Fatalf("find created credential: %v", err)
	}

	verified, err := f.st.VerifyCredential(
		context.Background(),
		credential.GetString("username"),
		secret,
	)
	if err != nil {
		t.Fatalf("VerifyCredential() error = %v, want the one-time secret to authenticate", err)
	}

	if verified.GroupID != group.Id {
		t.Errorf("verified credential group = %q, want %q", verified.GroupID, group.Id)
	}

	// The secret is not stored, so only the create response can carry it.
	t.Run("later list never repeats the secret", func(t *testing.T) {
		f := newFixture(t)

		listed, listedSecret := createGroupThroughStore(t, f, "listed")

		if listedSecret == "" {
			t.Fatal("CreateGroup() returned an empty secret")
		}

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                "/api/collections/groups/records",
			Headers:            userAuthHeaders(f),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"items"`, `"name":"listed"`},
			NotExpectedContent: []string{listedSecret},
		})

		if listed.ID == "" {
			t.Error("listed group has an empty ID")
		}
	})
}

// createGroupThroughStore creates one group through the store for a fixture and
// returns the one-time secret.
func createGroupThroughStore(t *testing.T, f *fixture, name string) (store.Group, string) {
	t.Helper()

	group, secret, err := f.st.CreateGroup(context.Background(), store.Actor{
		Type:      "user",
		ID:        f.user.Id,
		RequestID: fixtureRequestID,
	}, name)
	if err != nil {
		t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	return group, secret
}

// assertCredentialSecretShape checks the one-time secret is 32 random bytes as
// unpadded base64url.
func assertCredentialSecretShape(t *testing.T, secret string) {
	t.Helper()

	if strings.ContainsAny(secret, "=") {
		t.Error("credential secret is padded base64url, want unpadded")
	}

	decoded, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil {
		t.Fatalf("credential secret is not base64url: %v", err)
	}

	if len(decoded) != 32 {
		t.Errorf("credential secret decodes to %d bytes, want 32", len(decoded))
	}
}

// assertCreatedGroupIsGoverned proves the response-ignored fields kept their
// protected defaults and the group received its own wrapped key.
func assertCreatedGroupIsGoverned(t *testing.T, f *fixture, group *core.Record) {
	t.Helper()

	if got := group.GetString("status"); got != "active" {
		t.Errorf("created group status = %q, want %q", got, "active")
	}

	if got := group.GetInt("retention_days"); got != 30 {
		t.Errorf("created group retention days = %d, want the default 30", got)
	}

	if got := group.GetString("wrapped_key"); got == "" || got == "evil" {
		t.Errorf("created group wrapped_key = %q, want a generated wrapped key", got)
	}

	groupKey, err := crypto.UnwrapGroupKey(group.GetString("wrapped_key"), f.deps.Config.MasterKey)
	if err != nil {
		t.Fatalf("UnwrapGroupKey() error = %v", err)
	}

	if len(groupKey) != 32 {
		t.Errorf("unwrapped group key length = %d, want 32", len(groupKey))
	}
}

// TestCreateGroupHookSkipsDefaultCreate proves the terminal create handler
// replaced the default API create: the group model create path fires once, not
// twice, and the request chain runs once.
func TestCreateGroupHookSkipsDefaultCreate(t *testing.T) {
	f := newFixture(t)

	var requestEvents, groupCreates int

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPost,
		URL:             createGroupURL,
		Headers:         userAuthHeaders(f),
		Body:            strings.NewReader(`{"name":"terminal"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"name":"terminal"`},
		ExpectedEvents: map[string]int{
			// The terminal handler runs once. It never calls e.Next(), so the
			// default create handler (and a second group model create) does
			// not run.
			"OnRecordCreateRequest": 1,
		},
		BeforeTestFunc: func(_ testing.TB, app *pbtests.TestApp, _ *core.ServeEvent) {
			app.OnRecordCreateRequest("groups").Bind(&hook.Handler[*core.RecordRequestEvent]{
				Id:       "testCountCreateRequest",
				Priority: -100,
				Func: func(e *core.RecordRequestEvent) error {
					requestEvents++

					return e.Next()
				},
			})
			app.OnRecordCreate("groups").Bind(&hook.Handler[*core.RecordEvent]{
				Id:       "testCountGroupCreate",
				Priority: -100,
				Func: func(e *core.RecordEvent) error {
					groupCreates++

					return e.Next()
				},
			})
		},
	})

	if requestEvents != 1 {
		t.Errorf("group create request events = %d, want 1", requestEvents)
	}

	if groupCreates != 1 {
		t.Errorf("group model creates = %d, want 1 (the default create must not run)", groupCreates)
	}

	records, err := f.app.FindAllRecords(
		"groups",
		dbx.NewExp("name = {:name}", dbx.Params{"name": "terminal"}),
	)
	if err != nil {
		t.Fatalf("find terminal group: %v", err)
	}

	if len(records) != 1 {
		t.Errorf("groups named terminal = %d, want 1 (no duplicate from the default create)", len(records))
	}
}

// TestCreateGroupHookRejectsInvalidNames proves a duplicate name is a 409 and an
// overlong name is a 400, and neither creates a group.
func TestCreateGroupHookRejectsInvalidNames(t *testing.T) {
	t.Run("duplicate", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             createGroupURL,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"name":"platform"}`),
			ExpectedStatus:  http.StatusConflict,
			ExpectedContent: []string{`"status":409`},
		})

		records, err := f.app.FindAllRecords(
			"groups",
			dbx.NewExp("name = {:name}", dbx.Params{"name": "platform"}),
		)
		if err != nil {
			t.Fatalf("find platform group: %v", err)
		}

		if len(records) != 1 {
			t.Errorf("groups named platform = %d, want the original 1", len(records))
		}
	})

	t.Run("overlong", func(t *testing.T) {
		f := newFixture(t)

		longName := strings.Repeat("a", 101)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPost,
			URL:             createGroupURL,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"name":"` + longName + `"}`),
			ExpectedStatus:  http.StatusBadRequest,
			ExpectedContent: []string{`"status":400`},
		})

		records, err := f.app.FindAllRecords(
			"groups",
			dbx.NewExp("name = {:name}", dbx.Params{"name": longName}),
		)
		if err != nil {
			t.Fatalf("find overlong group: %v", err)
		}

		if len(records) != 0 {
			t.Errorf("groups named with 101 characters = %d, want 0", len(records))
		}
	})
}
