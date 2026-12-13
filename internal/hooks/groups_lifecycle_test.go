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

	"github.com/platformod/united/internal/store"
)

const groupRecordURL = "/api/collections/groups/records"

// groupRecord reloads one group record.
func groupRecord(t *testing.T, f *fixture, groupID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("groups", groupID)
	if err != nil {
		t.Fatalf("find group %q: %v", groupID, err)
	}

	return record
}

// lifecycleAuditCount returns the number of one audit event type for a group.
func lifecycleAuditCount(t *testing.T, f *fixture, groupID, eventType string) int {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"group_id = {:group} && event_type = {:type}",
		"",
		0,
		0,
		dbx.Params{"group": groupID, "type": eventType},
	)
	if err != nil {
		t.Fatalf("find %s audit events: %v", eventType, err)
	}

	return len(records)
}

// suspendThroughStore suspends the fixture group as a superuser.
func suspendThroughStore(t *testing.T, f *fixture) {
	t.Helper()

	if err := f.st.SuspendGroup(context.Background(), store.Actor{
		Type: "superuser",
		ID:   f.superuser.Id,
	}, f.group.ID); err != nil {
		t.Fatalf("SuspendGroup() error = %v", err)
	}
}

// requestRetirementThroughStore starts retirement as the fixture owner.
func requestRetirementThroughStore(t *testing.T, f *fixture) {
	t.Helper()

	if err := f.st.RequestRetirement(context.Background(), store.Actor{
		Type: "user",
		ID:   f.user.Id,
	}, f.group.ID, true); err != nil {
		t.Fatalf("RequestRetirement() error = %v", err)
	}
}

// markRetirementEligible moves the stored request time past the recovery
// period so an owner cancellation is no longer allowed.
func markRetirementEligible(t *testing.T, f *fixture) {
	t.Helper()

	record := groupRecord(t, f, f.group.ID)
	record.Set("retirement_requested_at", time.Now().UTC().AddDate(0, 0, -31))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save eligible retirement: %v", err)
	}
}

// TestGroupLifecycleHookSuspends proves an owner cannot suspend through the API
// and a superuser can suspend and reactivate.
func TestGroupLifecycleHookSuspends(t *testing.T) {
	t.Run("owner suspend is forbidden", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"suspended"}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("status"); got != "active" {
			t.Errorf("group status after an owner suspend = %q, want %q", got, "active")
		}
	})

	t.Run("superuser suspends", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"status":"suspended"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"status":"suspended"`},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("status"); got != "suspended" {
			t.Errorf("group status = %q, want %q", got, "suspended")
		}
	})

	t.Run("superuser reactivates", func(t *testing.T) {
		f := newFixture(t)
		suspendThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"status":"active"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"status":"active"`},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("status"); got != "active" {
			t.Errorf("group status = %q, want %q", got, "active")
		}
	})
}

// TestGroupLifecycleHookRetirement proves the API retirement request requires
// confirmation, conflicts on repeat, and enforces the cancellation rules.
//
//nolint:funlen // The API flow needs each cancellation rule as its own fixture.
func TestGroupLifecycleHookRetirement(t *testing.T) {
	t.Run("owner request requires confirmation", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"pending_retirement"}`),
			ExpectedStatus:  http.StatusBadRequest,
			ExpectedContent: []string{`"status":400`},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("status"); got != "active" {
			t.Errorf("group status after an unconfirmed request = %q, want %q", got, "active")
		}
	})

	t.Run("owner request succeeds without leaking the intent flag", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodPatch,
			URL:                groupRecordURL + "/" + f.group.ID,
			Headers:            userAuthHeaders(f),
			Body:               strings.NewReader(`{"status":"pending_retirement","confirm_destructive":true}`),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"status":"pending_retirement"`},
			NotExpectedContent: []string{"confirm_destructive", "retirement_from_status"},
		})

		group := groupRecord(t, f, f.group.ID)
		if got := group.GetString("retirement_from_status"); got != "active" {
			t.Errorf("retirement_from_status = %q, want %q", got, "active")
		}

		if group.GetBool("confirm_destructive") {
			t.Error("confirm_destructive is still set after the request")
		}
	})

	t.Run("repeat conflicts without a reset or audit", func(t *testing.T) {
		f := newFixture(t)
		requestRetirementThroughStore(t, f)

		requestedAt := groupRecord(t, f, f.group.ID).GetDateTime("retirement_requested_at").Time()

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"pending_retirement","confirm_destructive":true}`),
			ExpectedStatus:  http.StatusConflict,
			ExpectedContent: []string{`"status":409`},
		})

		if got := groupRecord(t, f, f.group.ID).GetDateTime("retirement_requested_at").Time(); !got.Equal(requestedAt) {
			t.Errorf("retirement_requested_at = %v after a conflict, want %v", got, requestedAt)
		}

		if got := lifecycleAuditCount(t, f, f.group.ID, "group_retirement_requested"); got != 1 {
			t.Errorf("group_retirement_requested events = %d, want 1", got)
		}
	})

	t.Run("owner cancels while ineligible", func(t *testing.T) {
		f := newFixture(t)
		requestRetirementThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"active"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"status":"active"`},
		})
	})

	t.Run("eligible owner cancellation is a conflict", func(t *testing.T) {
		f := newFixture(t)
		requestRetirementThroughStore(t, f)
		markRetirementEligible(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"active"}`),
			ExpectedStatus:  http.StatusConflict,
			ExpectedContent: []string{`"status":409`},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("status"); got != "pending_retirement" {
			t.Errorf("group status = %q after a rejected cancellation, want %q", got, "pending_retirement")
		}
	})

	t.Run("eligible superuser cancellation succeeds", func(t *testing.T) {
		f := newFixture(t)
		requestRetirementThroughStore(t, f)
		markRetirementEligible(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         authHeaders(f),
			Body:            strings.NewReader(`{"status":"active"}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"status":"active"`},
		})
	})

	t.Run("suspended group request is superuser-only", func(t *testing.T) {
		f := newFixture(t)
		suspendThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"status":"pending_retirement","confirm_destructive":true}`),
			ExpectedStatus:  http.StatusForbidden,
			ExpectedContent: []string{`"status":403`},
		})
	})

	t.Run("superuser requests retirement for a suspended group", func(t *testing.T) {
		f := newFixture(t)
		suspendThroughStore(t, f)

		runScenario(t, f, pbtests.ApiScenario{
			Method:             http.MethodPatch,
			URL:                groupRecordURL + "/" + f.group.ID,
			Headers:            authHeaders(f),
			Body:               strings.NewReader(`{"status":"pending_retirement","confirm_destructive":true}`),
			ExpectedStatus:     http.StatusOK,
			ExpectedContent:    []string{`"status":"pending_retirement"`},
			NotExpectedContent: []string{"retirement_from_status"},
		})

		if got := groupRecord(t, f, f.group.ID).GetString("retirement_from_status"); got != "suspended" {
			t.Errorf("retirement_from_status = %q, want %q", got, "suspended")
		}
	})
}

// TestGroupLifecycleHookRetentionAndLease proves the API accepts only one
// intent, validates both ranges, and rejects protected fields.
//
//nolint:cyclop,funlen // The case table and its audit proof belong together.
func TestGroupLifecycleHookRetentionAndLease(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
		check      func(t *testing.T, f *fixture)
	}{
		{"retention accepted", `{"retention_days":10}`, http.StatusOK, `"retention_days":10`, nil},
		{"retention below minimum", `{"retention_days":0}`, http.StatusBadRequest, `"status":400`, nil},
		{"lease accepted", `{"lock_lease_duration":"10m"}`, http.StatusOK, `"lock_lease_duration":"10m"`, nil},
		{"lease below minimum", `{"lock_lease_duration":"4m"}`, http.StatusBadRequest, `"status":400`, nil},
		{"two intents", `{"status":"active","retention_days":5}`, http.StatusBadRequest, `"status":400`, nil},
		{"protected name", `{"name":"renamed"}`, http.StatusBadRequest, `"status":400`, func(t *testing.T, f *fixture) {
			t.Helper()

			if got := groupRecord(t, f, f.group.ID).GetString("name"); got != fixtureGroupName {
				t.Errorf("group name = %q, want %q", got, fixtureGroupName)
			}
		}},
		{
			"protected request time",
			`{"retirement_requested_at":"2020-01-01T00:00:00Z"}`,
			http.StatusBadRequest,
			`"status":400`,
			func(t *testing.T, f *fixture) {
				t.Helper()

				if got := groupRecord(t, f, f.group.ID).GetDateTime("retirement_requested_at"); !got.IsZero() {
					t.Errorf("retirement_requested_at = %v, want zero", got)
				}
			},
		},
		{
			"protected from status",
			`{"retirement_from_status":"suspended"}`,
			http.StatusBadRequest,
			`"status":400`,
			func(t *testing.T, f *fixture) {
				t.Helper()

				if got := groupRecord(t, f, f.group.ID).GetString("retirement_from_status"); got != "" {
					t.Errorf("retirement_from_status = %q, want empty", got)
				}
			},
		},
		{
			"protected wrapped key",
			`{"wrapped_key":"evil"}`,
			http.StatusBadRequest,
			`"status":400`,
			func(t *testing.T, f *fixture) {
				t.Helper()

				if got := groupRecord(t, f, f.group.ID).GetString("wrapped_key"); got == "" || got == "evil" {
					t.Errorf("wrapped_key = %q, want the generated key unchanged", got)
				}
			},
		},
		{"confirmation alone", `{"confirm_destructive":true}`, http.StatusBadRequest, `"status":400`, nil},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)

			runScenario(t, f, pbtests.ApiScenario{
				Method:          http.MethodPatch,
				URL:             groupRecordURL + "/" + f.group.ID,
				Headers:         userAuthHeaders(f),
				Body:            strings.NewReader(test.body),
				ExpectedStatus:  test.wantStatus,
				ExpectedContent: []string{test.wantBody},
			})

			if test.check != nil {
				test.check(t, f)
			}
		})
	}

	t.Run("retention change is audited", func(t *testing.T) {
		f := newFixture(t)

		runScenario(t, f, pbtests.ApiScenario{
			Method:          http.MethodPatch,
			URL:             groupRecordURL + "/" + f.group.ID,
			Headers:         userAuthHeaders(f),
			Body:            strings.NewReader(`{"retention_days":10}`),
			ExpectedStatus:  http.StatusOK,
			ExpectedContent: []string{`"retention_days":10`},
		})

		events, err := f.app.FindRecordsByFilter(
			"audit_events",
			"group_id = {:group} && event_type = {:type}",
			"created,id",
			0,
			0,
			dbx.Params{"group": f.group.ID, "type": "group_retention_changed"},
		)
		if err != nil {
			t.Fatalf("find retention audit events: %v", err)
		}

		if len(events) != 1 {
			t.Fatalf("group_retention_changed events = %d, want 1", len(events))
		}

		var details map[string]any
		if err := json.Unmarshal([]byte(events[0].GetString("details")), &details); err != nil {
			t.Fatalf("decode retention audit details: %v", err)
		}

		if details["from"] != float64(30) || details["to"] != float64(10) {
			t.Errorf("retention audit details = %v, want from 30 to 10", details)
		}
	})
}

// TestGroupLifecycleHookPendingAdministration proves the hook leaves
// administration available while the group is pending retirement.
func TestGroupLifecycleHookPendingAdministration(t *testing.T) {
	f := newFixture(t)
	requestRetirementThroughStore(t, f)

	runScenario(t, f, pbtests.ApiScenario{
		Method:             http.MethodPatch,
		URL:                groupRecordURL + "/" + f.group.ID,
		Headers:            userAuthHeaders(f),
		Body:               strings.NewReader(`{"retention_days":10}`),
		ExpectedStatus:     http.StatusOK,
		ExpectedContent:    []string{`"retention_days":10`, `"status":"pending_retirement"`},
		NotExpectedContent: []string{"retirement_from_status"},
	})

	group := groupRecord(t, f, f.group.ID)
	if got := group.GetInt("retention_days"); got != 10 {
		t.Errorf("retention_days = %d, want 10 while pending retirement", got)
	}

	if got := group.GetString("status"); got != "pending_retirement" {
		t.Errorf("group status = %q, want %q", got, "pending_retirement")
	}
}

// TestGroupLifecycleHookTerminal proves the lifecycle handler replaced the
// default group update: the group model update runs once, not twice.
func TestGroupLifecycleHookTerminal(t *testing.T) {
	f := newFixture(t)

	modelUpdates := countRecordEvents(
		t,
		f,
		f.app.OnRecordUpdate("groups"),
		"testCountGroupModelUpdate",
	)

	runScenario(t, f, pbtests.ApiScenario{
		Method:          http.MethodPatch,
		URL:             groupRecordURL + "/" + f.group.ID,
		Headers:         authHeaders(f),
		Body:            strings.NewReader(`{"status":"suspended"}`),
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{`"status":"suspended"`},
	})

	if got := modelUpdates(); got != 1 {
		t.Errorf("group model updates = %d, want 1 (the default update must not run)", got)
	}
}
