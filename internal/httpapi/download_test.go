// SPDX-License-Identifier: MPL-2.0

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/store"
)

// downloadMarker identifies the state bytes a download must return.
const downloadMarker = "download-state-marker"

// onePixelPNG is a valid 1x1 PNG, required by the users avatar field's MIME
// allowlist.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

// downloadURL returns the owner download route URL for one version.
func downloadURL(e *env, name, versionID string) string {
	return "/download/" + e.group.ID + "/" + name + "/" + versionID
}

// authorizationHeader returns the bearer-style header PocketBase reads.
func authorizationHeader(token string) map[string]string {
	return map[string]string{"Authorization": token}
}

// loadUser reloads one users record.
func loadUser(t *testing.T, e *env, userID string) *core.Record {
	t.Helper()

	record, err := e.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find user %q: %v", userID, err)
	}

	return record
}

// userAuthToken returns a valid auth token for one user record.
func userAuthToken(t *testing.T, user *core.Record) string {
	t.Helper()

	token, err := user.NewAuthToken()
	if err != nil {
		t.Fatalf("build auth token: %v", err)
	}

	return token
}

// newFixtureUser saves one verified user with a distinct email.
func newFixtureUser(t *testing.T, e *env, email string) *core.Record {
	t.Helper()

	users, err := e.app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(httpFixtureOwnerPass)
	record.Set("verified", true)

	if err := e.app.Save(record); err != nil {
		t.Fatalf("save fixture user %q: %v", email, err)
	}

	return record
}

// addMembership adds one group membership with the requested role.
func addMembership(t *testing.T, e *env, userID, role string) {
	t.Helper()

	memberships, err := e.app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		t.Fatalf("find group_memberships collection: %v", err)
	}

	record := core.NewRecord(memberships)
	record.Set("user", userID)
	record.Set("group", e.group.ID)
	record.Set("role", role)

	if err := e.app.Save(record); err != nil {
		t.Fatalf("save group membership: %v", err)
	}
}

// publishVersion stores one version through the real publication path.
func publishVersion(t *testing.T, e *env, name string, body []byte) store.Version {
	t.Helper()

	version, err := e.store.Publish(context.Background(), e.group.ID, name, body, "", store.Actor{
		Type:      "user",
		ID:        ownerID(t, e),
		RequestID: httpFixtureRequestID,
	})
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	return version
}

// stateVersionFileKey returns the filesystem key of one stored version file.
func stateVersionFileKey(t *testing.T, e *env, versionID string) string {
	t.Helper()

	record, err := e.app.FindRecordById("state_versions", versionID)
	if err != nil {
		t.Fatalf("find state version %q: %v", versionID, err)
	}

	return record.BaseFilesPath() + "/" + record.GetString("file")
}

// tamperVersionFile overwrites one committed version file with arbitrary bytes.
func tamperVersionFile(t *testing.T, e *env, versionID string, data []byte) {
	t.Helper()

	fsys, err := e.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}
	defer func() {
		if err := fsys.Close(); err != nil {
			t.Errorf("close app filesystem: %v", err)
		}
	}()

	if err := fsys.Upload(data, stateVersionFileKey(t, e, versionID)); err != nil {
		t.Fatalf("replace state version file: %v", err)
	}
}

// deleteVersionFile removes one committed version file.
func deleteVersionFile(t *testing.T, e *env, versionID string) {
	t.Helper()

	fsys, err := e.app.NewFilesystem()
	if err != nil {
		t.Fatalf("open app filesystem: %v", err)
	}
	defer func() {
		if err := fsys.Close(); err != nil {
			t.Errorf("close app filesystem: %v", err)
		}
	}()

	if err := fsys.Delete(stateVersionFileKey(t, e, versionID)); err != nil {
		t.Fatalf("delete state version file: %v", err)
	}
}

// attachAvatar stores one non-protected file on a user record and returns its
// stored filename.
func attachAvatar(t *testing.T, e *env, user *core.Record) string {
	t.Helper()

	png, err := base64.StdEncoding.DecodeString(onePixelPNG)
	if err != nil {
		t.Fatalf("decode fixture PNG: %v", err)
	}

	file, err := filesystem.NewFileFromBytes(png, "avatar.png")
	if err != nil {
		t.Fatalf("build avatar file: %v", err)
	}

	user.Set("avatar", file)

	if err := e.app.Save(user); err != nil {
		t.Fatalf("save user avatar: %v", err)
	}

	return loadUser(t, e, user.Id).GetString("avatar")
}

// createSuperuser saves one superuser record and returns it.
func createSuperuser(t *testing.T, e *env) *core.Record {
	t.Helper()

	collection, err := e.app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		t.Fatalf("find superusers collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.SetEmail("superuser@example.test")
	record.SetPassword("superuser-password-1234567890")

	if err := e.app.Save(record); err != nil {
		t.Fatalf("save superuser: %v", err)
	}

	return record
}

// TestDownloadOwnerGetsVersion proves an owner gets the exact bytes of the
// current version and of a retained non-current version.
func TestDownloadOwnerGetsVersion(t *testing.T) {
	t.Run("current version", func(t *testing.T) {
		e := newEnv(t)

		plaintext := []byte(`{"serial":2,"marker":"` + downloadMarker + `"}`)
		version := publishVersion(t, e, httpFixtureName, plaintext)

		token := userAuthToken(t, loadUser(t, e, ownerID(t, e)))

		res := runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodGet,
			URL:             downloadURL(e, httpFixtureName, version.ID),
			Headers:         authorizationHeader(token),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{downloadMarker},
			ExpectedEvents:  map[string]int{"*": 0},
		})

		if got := readBody(t, res); !bytes.Equal(got, plaintext) {
			t.Errorf("download body = %q, want the exact %q", got, plaintext)
		}

		if got := res.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want %q", got, "application/json")
		}
	})

	t.Run("retained non-current version", func(t *testing.T) {
		e := newEnv(t)

		older := []byte(`{"serial":1,"marker":"older-` + downloadMarker + `"}`)
		newer := []byte(`{"serial":2,"marker":"newer-` + downloadMarker + `"}`)

		olderVersion := publishVersion(t, e, httpFixtureName, older)
		publishVersion(t, e, httpFixtureName, newer)

		token := userAuthToken(t, loadUser(t, e, ownerID(t, e)))

		res := runScenario(t, e, pbtests.ApiScenario{
			Method:             http.MethodGet,
			URL:                downloadURL(e, httpFixtureName, olderVersion.ID),
			Headers:            authorizationHeader(token),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{"older-" + downloadMarker},
			NotExpectedContent: []string{"newer-" + downloadMarker},
			ExpectedEvents:     map[string]int{"*": 0},
		})

		if got := readBody(t, res); !bytes.Equal(got, older) {
			t.Errorf("download body = %q, want the retained %q", got, older)
		}
	})
}

// TestDownloadRequiresAuth proves the route runs the users auth middleware
// before the handler.
func TestDownloadRequiresAuth(t *testing.T) {
	e := newEnv(t)

	version := publishVersion(t, e, httpFixtureName, []byte(`{"serial":1,"marker":"`+downloadMarker+`"}`))

	runScenario(t, e, pbtests.ApiScenario{
		Method:          http.MethodGet,
		URL:             downloadURL(e, httpFixtureName, version.ID),
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{`"status":401`},
		ExpectedEvents:  map[string]int{"*": 0},
	})
}

// TestDownloadMemberDenied proves a group member, not owner, is forbidden.
func TestDownloadMemberDenied(t *testing.T) {
	e := newEnv(t)

	version := publishVersion(t, e, httpFixtureName, []byte(`{"serial":1,"marker":"`+downloadMarker+`"}`))

	member := newFixtureUser(t, e, "member@example.test")
	addMembership(t, e, member.Id, "member")

	token := userAuthToken(t, member)

	runScenario(t, e, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                downloadURL(e, httpFixtureName, version.ID),
		Headers:            authorizationHeader(token),
		ExpectedStatus:     http.StatusForbidden,
		ExpectedContent:    []string{`"status":403`},
		NotExpectedContent: []string{downloadMarker},
		ExpectedEvents:     map[string]int{"*": 0},
	})
}

// TestDownloadNonMemberDenied proves a user without any membership is forbidden.
func TestDownloadNonMemberDenied(t *testing.T) {
	e := newEnv(t)

	version := publishVersion(t, e, httpFixtureName, []byte(`{"serial":1,"marker":"`+downloadMarker+`"}`))

	outsider := newFixtureUser(t, e, "outsider@example.test")
	token := userAuthToken(t, outsider)

	runScenario(t, e, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                downloadURL(e, httpFixtureName, version.ID),
		Headers:            authorizationHeader(token),
		ExpectedStatus:     http.StatusForbidden,
		ExpectedContent:    []string{`"status":403`},
		NotExpectedContent: []string{downloadMarker},
		ExpectedEvents:     map[string]int{"*": 0},
	})
}

// TestDownloadSuspendedGroupDenied proves suspended and pending-retirement
// groups are forbidden even for an owner.
func TestDownloadSuspendedGroupDenied(t *testing.T) {
	for _, status := range []string{"suspended", "pending_retirement"} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)

			version := publishVersion(t, e, httpFixtureName, []byte(`{"serial":1,"marker":"`+downloadMarker+`"}`))
			setGroupStatus(t, e, status)

			token := userAuthToken(t, loadUser(t, e, ownerID(t, e)))

			runScenario(t, e, pbtests.ApiScenario{
				Method:             http.MethodGet,
				URL:                downloadURL(e, httpFixtureName, version.ID),
				Headers:            authorizationHeader(token),
				ExpectedStatus:     http.StatusForbidden,
				ExpectedContent:    []string{`"status":403`},
				NotExpectedContent: []string{downloadMarker},
				ExpectedEvents:     map[string]int{"*": 0},
			})
		})
	}
}

// TestDownloadTamperedFileFailsClosed proves a changed committed file returns
// 500 with no state bytes and no fallback to the retained older version.
func TestDownloadTamperedFileFailsClosed(t *testing.T) {
	e := newEnv(t)

	older := []byte(`{"serial":1,"marker":"older-` + downloadMarker + `"}`)
	newer := []byte(`{"serial":2,"marker":"newer-` + downloadMarker + `"}`)

	publishVersion(t, e, httpFixtureName, older)
	newerVersion := publishVersion(t, e, httpFixtureName, newer)

	tamperVersionFile(t, e, newerVersion.ID, []byte("not-a-valid-envelope"))

	token := userAuthToken(t, loadUser(t, e, ownerID(t, e)))

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                downloadURL(e, httpFixtureName, newerVersion.ID),
		Headers:            authorizationHeader(token),
		ExpectedStatus:     http.StatusInternalServerError,
		ExpectedContent:    []string{`"status":500`},
		NotExpectedContent: []string{"newer-" + downloadMarker, "older-" + downloadMarker},
		ExpectedEvents:     map[string]int{"*": 0},
	})

	body := readBody(t, res)

	if bytes.Contains(body, newer) || bytes.Contains(body, older) {
		t.Errorf("500 body leaked state bytes: %q", body)
	}
}

// TestDownloadMissingFileFailsClosed proves an absent committed file returns
// 500 with no state bytes and no fallback.
func TestDownloadMissingFileFailsClosed(t *testing.T) {
	e := newEnv(t)

	plaintext := []byte(`{"serial":1,"marker":"` + downloadMarker + `"}`)
	version := publishVersion(t, e, httpFixtureName, plaintext)

	deleteVersionFile(t, e, version.ID)

	token := userAuthToken(t, loadUser(t, e, ownerID(t, e)))

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:             http.MethodGet,
		URL:                downloadURL(e, httpFixtureName, version.ID),
		Headers:            authorizationHeader(token),
		ExpectedStatus:     http.StatusInternalServerError,
		ExpectedContent:    []string{`"status":500`},
		NotExpectedContent: []string{downloadMarker},
		ExpectedEvents:     map[string]int{"*": 0},
	})

	if body := readBody(t, res); bytes.Contains(body, plaintext) {
		t.Errorf("500 body leaked state bytes: %q", body)
	}
}

// TestDirectFileDownloadDenied proves the file hook denies the direct PocketBase
// file route for an owner and a superuser, so the route is not a containment
// bypass.
func TestDirectFileDownloadDenied(t *testing.T) {
	t.Run("owner", func(t *testing.T) {
		e := newEnv(t)

		owner := loadUser(t, e, ownerID(t, e))
		filename := attachAvatar(t, e, owner)
		token := userAuthToken(t, loadUser(t, e, owner.Id))

		url := "/api/files/users/" + owner.Id + "/" + filename

		runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodGet,
			URL:             url,
			Headers:         authorizationHeader(token),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
			ExpectedEvents:  map[string]int{"*": 0, "OnFileDownloadRequest": 1},
		})
	})

	t.Run("superuser", func(t *testing.T) {
		e := newEnv(t)

		owner := loadUser(t, e, ownerID(t, e))
		filename := attachAvatar(t, e, owner)
		superuser := createSuperuser(t, e)
		token := userAuthToken(t, superuser)

		url := "/api/files/users/" + owner.Id + "/" + filename

		runScenario(t, e, pbtests.ApiScenario{
			Method:          http.MethodGet,
			URL:             url,
			Headers:         authorizationHeader(token),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
			ExpectedEvents:  map[string]int{"*": 0, "OnFileDownloadRequest": 1},
		})
	})
}
