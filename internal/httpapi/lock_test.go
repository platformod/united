// SPDX-License-Identifier: MPL-2.0

package httpapi_test

import (
	"bytes"
	"crypto/md5" //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/httpapi"
)

const (
	// lockBodyLimit mirrors the handler's 1 MiB LOCK/UNLOCK body cap.
	lockBodyLimit = 1 << 20
	// lockPayloadMarker identifies a stored lock payload in responses.
	lockPayloadMarker = "stored-lock-payload-marker"
)

// lockBody builds a valid Terraform LOCK body for one ID.
func lockBody(id string) string {
	return fmt.Sprintf(
		`{"ID":%q,"Operation":"OperationTypeApply","Version":"1.9.0",`+
			`"Created":"2026-12-01T12:00:00Z","Info":"apply","Path":"infra","Who":"user@host"}`,
		id,
	)
}

// lockHeaders returns Basic Auth plus the JSON content type LOCK requires.
func lockHeaders(e *env) map[string]string {
	headers := basicAuth(e.username, e.password)
	headers["Content-Type"] = "application/json"

	return headers
}

// seedEmptyState creates an empty logical state and returns its record ID.
func seedEmptyState(t *testing.T, e *env, name string) string {
	t.Helper()

	states, err := e.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(states)
	record.Set("group", e.group.ID)
	record.Set("name", name)
	record.Set("status", "empty")

	saveRecord(t, e, record)

	return record.Id
}

// seedLockWithPayload stores a live lease with an exact payload on a state.
func seedLockWithPayload(t *testing.T, e *env, stateID, lockID, payload string, expiresAt time.Time) {
	t.Helper()

	record, err := e.app.FindRecordById("logical_states", stateID)
	if err != nil {
		t.Fatalf("find state record: %v", err)
	}

	record.Set("lock_id", lockID)
	record.Set("lock_payload", payload)
	record.Set("lock_acquired_at", time.Now())
	record.Set("lock_expires_at", expiresAt)

	saveRecord(t, e, record)
}

// lockRecord reloads the fixture state's logical_states record.
func lockRecord(t *testing.T, e *env, name string) *core.Record {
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

// TestLockContentionReturns423WithExactJSON proves a different live ID gets the
// stored lock body byte for byte and the lease is untouched.
func TestLockContentionReturns423WithExactJSON(t *testing.T) {
	e := newEnv(t)

	stored := `{"ID":"lock-a","Operation":"OperationTypeApply","Version":"1.9.0",` +
		`"Created":"2026-12-01T12:00:00Z","Info":"` + lockPayloadMarker + `"}`

	stateID := seedEmptyState(t, e, httpFixtureName)
	seedLockWithPayload(t, e, stateID, "lock-a", stored, time.Now().Add(10*time.Minute))

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:          "LOCK",
		URL:             stateURL(e, httpFixtureName),
		Headers:         lockHeaders(e),
		Body:            strings.NewReader(lockBody("lock-b")),
		ExpectedStatus:  http.StatusLocked,
		ExpectedContent: []string{lockPayloadMarker},
	})

	if got := readBody(t, res); !bytes.Equal(got, []byte(stored)) {
		t.Errorf("423 body = %q, want the exact stored %q", got, stored)
	}

	if got := res.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("423 Content-Type = %q, want %q", got, "application/json")
	}

	record := lockRecord(t, e, httpFixtureName)

	if got := record.GetString("lock_id"); got != "lock-a" {
		t.Errorf("lock_id = %q, want the unchanged %q", got, "lock-a")
	}

	if got := record.GetString("lock_payload"); got != stored {
		t.Errorf("lock_payload = %q, want the unchanged %q", got, stored)
	}
}

// TestLockOnTombstonedReturns410 proves LOCK on a tombstoned or purged state is
// a 410 with an error body and no lock payload.
func TestLockOnTombstonedReturns410(t *testing.T) {
	for _, status := range []string{"tombstoned", "purged"} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)

			stateID, _ := seedState(t, e, httpFixtureName, []byte(`{"serial":1}`))
			setStateStatus(t, e, stateID, status)

			runScenario(t, e, pbtests.ApiScenario{
				Method:             "LOCK",
				URL:                stateURL(e, httpFixtureName),
				Headers:            lockHeaders(e),
				Body:               strings.NewReader(lockBody("lock-a")),
				ExpectedStatus:     http.StatusGone,
				ExpectedContent:    []string{`"status":410`},
				NotExpectedContent: []string{lockPayloadMarker, `"lock-a"`},
			})

			record := lockRecord(t, e, httpFixtureName)

			if got := record.GetString("lock_id"); got != "" {
				t.Errorf("lock_id = %q, want empty after a 410", got)
			}
		})
	}
}

// TestLockRequiresContentType proves LOCK rejects a missing content type and
// accepts one with a charset parameter.
func TestLockRequiresContentType(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		e := newEnv(t)

		headers := basicAuth(e.username, e.password)
		headers["Content-Type"] = ""

		runScenario(t, e, pbtests.ApiScenario{
			Method:          "LOCK",
			URL:             stateURL(e, httpFixtureName),
			Headers:         headers,
			Body:            strings.NewReader(lockBody("lock-a")),
			ExpectedStatus:  http.StatusBadRequest,
			ExpectedContent: []string{`"status":400`},
		})
	})

	t.Run("charset parameter", func(t *testing.T) {
		e := newEnv(t)

		headers := basicAuth(e.username, e.password)
		headers["Content-Type"] = "application/json; charset=utf-8"

		runScenario(t, e, pbtests.ApiScenario{
			Method:         "LOCK",
			URL:            stateURL(e, httpFixtureName),
			Headers:        headers,
			Body:           strings.NewReader(lockBody("lock-a")),
			ExpectedStatus: http.StatusOK,
		})
	})
}

// TestLockRejectsWrongContentType proves a non-JSON content type is a 400.
func TestLockRejectsWrongContentType(t *testing.T) {
	e := newEnv(t)

	headers := basicAuth(e.username, e.password)
	headers["Content-Type"] = "text/plain"

	runScenario(t, e, pbtests.ApiScenario{
		Method:          "LOCK",
		URL:             stateURL(e, httpFixtureName),
		Headers:         headers,
		Body:            strings.NewReader(lockBody("lock-a")),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`},
	})
}

// TestLockRejectsBadContentMD5 proves a malformed or mismatched Content-MD5 is
// a 400 and writes no lease.
func TestLockRejectsBadContentMD5(t *testing.T) {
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

			body := lockBody("lock-a")

			headers := lockHeaders(e)
			headers["Content-MD5"] = test.md5([]byte(body))

			runScenario(t, e, pbtests.ApiScenario{
				Method:          "LOCK",
				URL:             stateURL(e, httpFixtureName),
				Headers:         headers,
				Body:            strings.NewReader(body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertNoLock(t, e)
		})
	}
}

// TestLockRejectsMissingFields proves LOCK requires ID, Operation, Version, and
// a Created that parses as RFC 3339.
func TestLockRejectsMissingFields(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "missing ID",
			body: `{"Operation":"OperationTypeApply","Version":"1.9.0","Created":"2026-12-01T12:00:00Z"}`,
		},
		{
			name: "missing Operation",
			body: `{"ID":"lock-a","Version":"1.9.0","Created":"2026-12-01T12:00:00Z"}`,
		},
		{
			name: "missing Version",
			body: `{"ID":"lock-a","Operation":"OperationTypeApply","Created":"2026-12-01T12:00:00Z"}`,
		},
		{
			name: "missing Created",
			body: `{"ID":"lock-a","Operation":"OperationTypeApply","Version":"1.9.0"}`,
		},
		{
			name: "invalid Created",
			body: `{"ID":"lock-a","Operation":"OperationTypeApply","Version":"1.9.0","Created":"2026-12-01"}`,
		},
		{
			name: "malformed JSON",
			body: `{"ID":"lock-a",`,
		},
		{
			name: "empty body",
			body: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)

			runScenario(t, e, pbtests.ApiScenario{
				Method:          "LOCK",
				URL:             stateURL(e, httpFixtureName),
				Headers:         lockHeaders(e),
				Body:            strings.NewReader(test.body),
				ExpectedStatus:  http.StatusBadRequest,
				ExpectedContent: []string{`"status":400`},
			})

			assertNoLock(t, e)
		})
	}
}

// TestLockRejectsOversizeBody proves a body larger than 1 MiB is a 413 before
// the store sees it, for both a declared and a chunked length.
func TestLockRejectsOversizeBody(t *testing.T) {
	t.Run("declared length", func(t *testing.T) {
		e := newEnv(t)

		body := strings.Repeat("x", lockBodyLimit+1)

		runScenario(t, e, pbtests.ApiScenario{
			Method:          "LOCK",
			URL:             stateURL(e, httpFixtureName),
			Headers:         lockHeaders(e),
			Body:            strings.NewReader(body),
			ExpectedStatus:  http.StatusRequestEntityTooLarge,
			ExpectedContent: []string{`"status":413`},
		})

		assertNoLock(t, e)
	})

	t.Run("chunked crossing", func(t *testing.T) {
		e := newEnv(t)

		body := strings.Repeat("x", lockBodyLimit+1)

		// io.LimitReader is not a type httptest recognizes, so the request has
		// no declared Content-Length and models a chunked body.
		runScenario(t, e, pbtests.ApiScenario{
			Method:          "LOCK",
			URL:             stateURL(e, httpFixtureName),
			Headers:         lockHeaders(e),
			Body:            io.LimitReader(strings.NewReader(body), int64(len(body))),
			ExpectedStatus:  http.StatusRequestEntityTooLarge,
			ExpectedContent: []string{`"status":413`},
		})

		assertNoLock(t, e)
	})
}

// TestLockAcceptsEmptyWhoPathInfo proves empty Info, Path, and Who are accepted.
func TestLockAcceptsEmptyWhoPathInfo(t *testing.T) {
	e := newEnv(t)

	body := `{"ID":"lock-a","Operation":"OperationTypeApply","Version":"1.9.0",` +
		`"Created":"2026-12-01T12:00:00Z","Info":"","Path":"","Who":""}`

	runScenario(t, e, pbtests.ApiScenario{
		Method:         "LOCK",
		URL:            stateURL(e, httpFixtureName),
		Headers:        lockHeaders(e),
		Body:           strings.NewReader(body),
		ExpectedStatus: http.StatusOK,
	})

	record := lockRecord(t, e, httpFixtureName)

	if got := record.GetString("lock_id"); got != "lock-a" {
		t.Errorf("lock_id = %q, want %q", got, "lock-a")
	}

	if got := record.GetString("lock_payload"); got != body {
		t.Errorf("lock_payload = %q, want the exact request %q", got, body)
	}
}

// TestLockAcceptsMigrationOperation proves Terraform's migration operations are
// accepted like any other operation.
func TestLockAcceptsMigrationOperation(t *testing.T) {
	for _, operation := range []string{"migration source state", "migration destination state"} {
		t.Run(operation, func(t *testing.T) {
			e := newEnv(t)

			body := `{"ID":"lock-a","Operation":"` + operation + `","Version":"1.9.0",` +
				`"Created":"2026-12-01T12:00:00Z"}`

			runScenario(t, e, pbtests.ApiScenario{
				Method:         "LOCK",
				URL:            stateURL(e, httpFixtureName),
				Headers:        lockHeaders(e),
				Body:           strings.NewReader(body),
				ExpectedStatus: http.StatusOK,
			})

			if got := lockRecord(t, e, httpFixtureName).GetString("lock_id"); got != "lock-a" {
				t.Errorf("lock_id = %q, want %q", got, "lock-a")
			}
		})
	}
}

// TestUnlockMatchingID proves the holder releases a live lease and keeps the
// reserved state.
func TestUnlockMatchingID(t *testing.T) {
	e := newEnv(t)

	stateID := seedEmptyState(t, e, httpFixtureName)
	seedLockWithPayload(t, e, stateID, "lock-a", lockBody("lock-a"), time.Now().Add(10*time.Minute))

	runScenario(t, e, pbtests.ApiScenario{
		Method:         "UNLOCK",
		URL:            stateURL(e, httpFixtureName),
		Headers:        basicAuth(e.username, e.password),
		Body:           strings.NewReader(`{"ID":"lock-a"}`),
		ExpectedStatus: http.StatusOK,
	})

	record := lockRecord(t, e, httpFixtureName)

	for _, field := range []string{"lock_id", "lock_payload"} {
		if got := record.GetString(field); got != "" {
			t.Errorf("%s = %q, want empty after a matching unlock", field, got)
		}
	}

	for _, field := range []string{"lock_acquired_at", "lock_expires_at"} {
		if got := record.GetDateTime(field); !got.IsZero() {
			t.Errorf("%s = %v, want zero after a matching unlock", field, got.Time())
		}
	}

	if got := record.GetString("status"); got != "empty" {
		t.Errorf("state status = %q, want %q", got, "empty")
	}
}

// TestUnlockMismatchedID proves a non-owner is a 409 and the lease is kept.
func TestUnlockMismatchedID(t *testing.T) {
	e := newEnv(t)

	stateID := seedEmptyState(t, e, httpFixtureName)
	seedLockWithPayload(t, e, stateID, "lock-a", lockBody("lock-a"), time.Now().Add(10*time.Minute))

	runScenario(t, e, pbtests.ApiScenario{
		Method:          "UNLOCK",
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		Body:            strings.NewReader(`{"ID":"lock-b"}`),
		ExpectedStatus:  http.StatusConflict,
		ExpectedContent: []string{`"status":409`},
	})

	record := lockRecord(t, e, httpFixtureName)

	if got := record.GetString("lock_id"); got != "lock-a" {
		t.Errorf("lock_id = %q, want the unchanged %q", got, "lock-a")
	}
}

// TestUnlockConflictOmitsPayload proves the 409 body never carries the stored
// lock JSON.
func TestUnlockConflictOmitsPayload(t *testing.T) {
	e := newEnv(t)

	stored := `{"ID":"lock-a","Operation":"OperationTypeApply","Version":"1.9.0",` +
		`"Created":"2026-12-01T12:00:00Z","Info":"` + lockPayloadMarker + `"}`

	stateID := seedEmptyState(t, e, httpFixtureName)
	seedLockWithPayload(t, e, stateID, "lock-a", stored, time.Now().Add(10*time.Minute))

	res := runScenario(t, e, pbtests.ApiScenario{
		Method:             "UNLOCK",
		URL:                stateURL(e, httpFixtureName),
		Headers:            basicAuth(e.username, e.password),
		Body:               strings.NewReader(`{"ID":"lock-b"}`),
		ExpectedStatus:     http.StatusConflict,
		ExpectedContent:    []string{`"status":409`},
		NotExpectedContent: []string{lockPayloadMarker, `"lock-a"`},
	})

	if body := readBody(t, res); strings.Contains(string(body), lockPayloadMarker) {
		t.Error("409 body contains the stored lock payload")
	}
}

// TestUnlockIDOnlyPayload proves UNLOCK reads only ID and ignores empty
// Operation, Version, Info, Path, Who, and a zero Created.
func TestUnlockIDOnlyPayload(t *testing.T) {
	e := newEnv(t)

	stateID := seedEmptyState(t, e, httpFixtureName)
	seedLockWithPayload(t, e, stateID, "lock-a", lockBody("lock-a"), time.Now().Add(10*time.Minute))

	body := `{"ID":"lock-a","Operation":"","Version":"","Created":"0001-01-01T00:00:00Z",` +
		`"Info":"","Path":"","Who":""}`

	runScenario(t, e, pbtests.ApiScenario{
		Method:         "UNLOCK",
		URL:            stateURL(e, httpFixtureName),
		Headers:        basicAuth(e.username, e.password),
		Body:           strings.NewReader(body),
		ExpectedStatus: http.StatusOK,
	})

	if got := lockRecord(t, e, httpFixtureName).GetString("lock_id"); got != "" {
		t.Errorf("lock_id = %q, want empty after an ID-only unlock", got)
	}
}

// TestUnlockMalformedJSONReturns400 proves malformed UNLOCK JSON is a 400.
func TestUnlockMalformedJSONReturns400(t *testing.T) {
	e := newEnv(t)

	runScenario(t, e, pbtests.ApiScenario{
		Method:          "UNLOCK",
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		Body:            strings.NewReader(`{"ID":`),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`},
	})
}

// TestUnlockAbsentLeaseReturns200 proves unlocking an absent state or a state
// with no live lease is a successful no-op.
func TestUnlockAbsentLeaseReturns200(t *testing.T) {
	t.Run("missing state", func(t *testing.T) {
		e := newEnv(t)

		runScenario(t, e, pbtests.ApiScenario{
			Method:         "UNLOCK",
			URL:            stateURL(e, httpFixtureName),
			Headers:        basicAuth(e.username, e.password),
			Body:           strings.NewReader(`{"ID":"lock-a"}`),
			ExpectedStatus: http.StatusOK,
		})
	})

	t.Run("state without lease", func(t *testing.T) {
		e := newEnv(t)
		seedEmptyState(t, e, httpFixtureName)

		runScenario(t, e, pbtests.ApiScenario{
			Method:         "UNLOCK",
			URL:            stateURL(e, httpFixtureName),
			Headers:        basicAuth(e.username, e.password),
			Body:           strings.NewReader(`{"ID":"lock-a"}`),
			ExpectedStatus: http.StatusOK,
		})

		if got := lockRecord(t, e, httpFixtureName).GetString("lock_id"); got != "" {
			t.Errorf("lock_id = %q, want empty", got)
		}
	})
}

// TestUnlockEmptyBodyReturns400 proves UNLOCK rejects a body with no ID, even
// when no lease exists.
func TestUnlockEmptyBodyReturns400(t *testing.T) {
	e := newEnv(t)

	runScenario(t, e, pbtests.ApiScenario{
		Method:          "UNLOCK",
		URL:             stateURL(e, httpFixtureName),
		Headers:         basicAuth(e.username, e.password),
		ExpectedStatus:  http.StatusBadRequest,
		ExpectedContent: []string{`"status":400`},
	})
}

// lockResult is one concurrent LOCK response.
type lockResult struct {
	code int
	body string
}

// TestLockConcurrentAcquire proves two different IDs racing for one unused name
// produce exactly one 200 and one 423.
func TestLockConcurrentAcquire(t *testing.T) {
	e := newEnv(t)

	handler := httpapi.New(httpapi.Deps{
		App:      e.app,
		Verifier: e.store,
		States:   e.store,
		Locks:    e.store,
		Clock:    e.clock,
		Logger:   e.deps.Logger,
		Config:   e.deps.Config,
	})

	ids := []string{"lock-a", "lock-b"}
	results := make([]lockResult, len(ids))

	start := make(chan struct{})

	var wg sync.WaitGroup

	for i, id := range ids {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			results[i] = runLockRequest(handler, e, id)
		}()
	}

	close(start)
	wg.Wait()

	assertConcurrentLockResults(t, e, ids, results)
}

// runLockRequest performs one LOCK through the standalone handler.
func runLockRequest(handler http.Handler, e *env, id string) lockResult {
	request := httptest.NewRequest("LOCK", stateURL(e, httpFixtureName), strings.NewReader(lockBody(id)))
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth(e.username, e.password)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	return lockResult{code: response.Code, body: response.Body.String()}
}

// assertConcurrentLockResults checks the status split and that the winner's
// payload is the one stored and the one echoed by the 423.
func assertConcurrentLockResults(t *testing.T, e *env, ids []string, results []lockResult) {
	t.Helper()

	winner, okCount, lockedCount := lockStatusCounts(ids, results)
	if okCount != 1 || lockedCount != 1 {
		t.Fatalf("concurrent results = %+v, want exactly one 200 and one 423", results)
	}

	assertStoredWinner(t, e, winner)
	assertContendedBodies(t, results, winner)
}

// lockStatusCounts returns the 200 winner and the count of 200 and 423 results.
func lockStatusCounts(ids []string, results []lockResult) (winner string, okCount, lockedCount int) {
	for i, result := range results {
		switch result.code {
		case http.StatusOK:
			winner = ids[i]
			okCount++
		case http.StatusLocked:
			lockedCount++
		}
	}

	return winner, okCount, lockedCount
}

// assertStoredWinner checks the persisted lease belongs to the 200 winner.
func assertStoredWinner(t *testing.T, e *env, winner string) {
	t.Helper()

	record := lockRecord(t, e, httpFixtureName)

	if got := record.GetString("lock_id"); got != winner {
		t.Errorf("stored lock_id = %q, want the 200 winner %q", got, winner)
	}

	if got := record.GetString("lock_payload"); got != lockBody(winner) {
		t.Errorf("stored lock_payload = %q, want the winner payload %q", got, lockBody(winner))
	}
}

// assertContendedBodies checks every 423 carries the winner's exact payload.
func assertContendedBodies(t *testing.T, results []lockResult, winner string) {
	t.Helper()

	for _, result := range results {
		if result.code == http.StatusLocked && !bytes.Equal([]byte(result.body), []byte(lockBody(winner))) {
			t.Errorf("423 body = %q, want the winner payload %q", result.body, lockBody(winner))
		}
	}
}

// TestMethodMatrixReturns405 proves only the served methods avoid 405 and that
// every other method reports the full Allow list.
func TestMethodMatrixReturns405(t *testing.T) {
	const wantAllow = "GET, POST, PUT, DELETE, LOCK, UNLOCK"

	for _, method := range []string{http.MethodPatch, http.MethodHead, http.MethodOptions} {
		t.Run("blocked "+method, func(t *testing.T) {
			e := newEnv(t)

			scenario := pbtests.ApiScenario{
				Method:         method,
				URL:            stateURL(e, httpFixtureName),
				ExpectedStatus: http.StatusMethodNotAllowed,
				ExpectedEvents: map[string]int{"*": 0},
			}

			if method != http.MethodHead {
				scenario.ExpectedContent = []string{`"status":405`}
			}

			res := runScenario(t, e, scenario)

			if got := res.Header.Get("Allow"); got != wantAllow {
				t.Errorf("Allow = %q, want %q", got, wantAllow)
			}
		})
	}

	served := []struct {
		method  string
		body    string
		status  int
		content string
	}{
		{method: http.MethodGet, status: http.StatusNotFound, content: `"status":404`},
		{method: http.MethodPost, body: `{"serial":1}`, status: http.StatusOK},
		{method: http.MethodPut, body: `{"serial":1}`, status: http.StatusOK},
		{method: "LOCK", body: lockBody("lock-a"), status: http.StatusOK},
		{method: "UNLOCK", body: `{"ID":"lock-a"}`, status: http.StatusOK},
	}

	for _, test := range served {
		t.Run("served "+test.method, func(t *testing.T) {
			e := newEnv(t)

			scenario := pbtests.ApiScenario{
				Method:         test.method,
				URL:            stateURL(e, httpFixtureName),
				Headers:        lockHeaders(e),
				ExpectedStatus: test.status,
			}

			if test.body != "" {
				scenario.Body = strings.NewReader(test.body)
			}

			if test.content != "" {
				scenario.ExpectedContent = []string{test.content}
			}

			runScenario(t, e, scenario)
		})
	}
}

// assertNoLock proves a rejected LOCK reserves no state or lease.
func assertNoLock(t *testing.T, e *env) {
	t.Helper()

	records, err := e.app.FindAllRecords("logical_states")
	if err != nil {
		t.Fatalf("find logical states: %v", err)
	}

	for _, record := range records {
		if record.GetString("group") == e.group.ID && record.GetString("name") == httpFixtureName {
			t.Fatal("a rejected LOCK created the logical state")
		}
	}
}
