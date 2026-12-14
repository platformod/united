// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

const (
	// updateGroupRequestID names the governed group update handler so a repeated
	// Register replaces it instead of stacking another handler.
	updateGroupRequestID = "unitedUpdateGroupRequest"

	// Group status transitions handled by the update hook.
	groupStatusActive            = "active"
	groupStatusSuspended         = "suspended"
	groupStatusPendingRetirement = "pending_retirement"
)

// groupLifecycleFields are the only fields a governed group update may submit.
var groupLifecycleFields = map[string]struct{}{
	"status":              {},
	"retention_days":      {},
	"lock_lease_duration": {},
	"confirm_destructive": {},
}

// registerGroupLifecycleHooks binds the governed group update route.
func registerGroupLifecycleHooks(app core.App, st *store.Store) {
	app.OnRecordUpdateRequest("groups").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   updateGroupRequestID,
		Func: func(e *core.RecordRequestEvent) error { return updateGroupRequest(e, st) },
	})
}

// groupUpdateIntent records which governed field a group update submitted.
type groupUpdateIntent struct {
	hasStatus    bool
	hasRetention bool
	hasLease     bool
	hasConfirm   bool
}

// parseGroupUpdateIntent accepts exactly one lifecycle, retention, or lease
// intent, rejects every other field, and returns a static message on failure.
func parseGroupUpdateIntent(body map[string]any, status string) (groupUpdateIntent, string) {
	for field := range body {
		if _, allowed := groupLifecycleFields[field]; !allowed {
			return groupUpdateIntent{}, "Only group status, retention, and lease settings can change."
		}
	}

	intent := groupUpdateIntent{
		hasStatus:    hasField(body, "status"),
		hasRetention: hasField(body, "retention_days"),
		hasLease:     hasField(body, "lock_lease_duration"),
		hasConfirm:   hasField(body, "confirm_destructive"),
	}

	intents := 0

	for _, present := range []bool{intent.hasStatus, intent.hasRetention, intent.hasLease} {
		if present {
			intents++
		}
	}

	if intents != 1 {
		return groupUpdateIntent{}, "Submit exactly one group change."
	}

	if intent.hasConfirm && status != groupStatusPendingRetirement {
		return groupUpdateIntent{}, "Confirmation only accompanies a retirement request."
	}

	return intent, ""
}

// hasField reports whether the submitted body names field.
func hasField(body map[string]any, field string) bool {
	_, ok := body[field]

	return ok
}

// updateGroupRequest applies one group lifecycle, retention, or lease change.
//
// It is a deliberate terminal replacement: the default update handler would
// save every client-submitted field and bypass the store's transaction,
// permission checks, and audit event. It never calls e.Next().
// TestGroupLifecycleHookTerminal asserts that the default update did not run.
func updateGroupRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("Group update could not be read.", nil)
	}

	intent, problem := parseGroupUpdateIntent(info.Body, e.Record.GetString("status"))
	if problem != "" {
		return e.BadRequestError(problem, nil)
	}

	actor := requestActor(e)
	ctx := e.Request.Context()

	switch {
	case intent.hasStatus:
		from := e.Record.Original().GetString("status")
		to := e.Record.GetString("status")

		err = applyStatusIntent(ctx, st, actor, e.Record.Id, from, to, e.Record.GetBool("confirm_destructive"))
	case intent.hasRetention:
		err = st.SetRetentionDays(ctx, actor, e.Record.Id, e.Record.GetInt("retention_days"))
	case intent.hasLease:
		err = st.SetLeaseOverride(ctx, actor, e.Record.Id, e.Record.GetString("lock_lease_duration"))
	}

	if err != nil {
		return groupLifecycleError(e, err)
	}

	record, err := e.App.FindRecordById("groups", e.Record.Id)
	if err != nil {
		return e.InternalServerError("Updated group could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Updated group could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// applyStatusIntent maps one submitted status change to its governed store
// operation. A cancellation ignores the submitted value and restores the status
// recorded at request time.
func applyStatusIntent(
	ctx context.Context,
	st *store.Store,
	actor store.Actor,
	groupID, from, to string,
	confirm bool,
) error {
	switch to {
	case groupStatusSuspended:
		if from == groupStatusActive {
			return st.SuspendGroup(ctx, actor, groupID)
		}
	case groupStatusActive:
		switch from {
		case groupStatusSuspended:
			return st.ReactivateGroup(ctx, actor, groupID)
		case groupStatusPendingRetirement:
			return st.CancelRetirement(ctx, actor, groupID)
		}
	case groupStatusPendingRetirement:
		// A repeated request reaches the store so it can return its conflict
		// without resetting the request time.
		return st.RequestRetirement(ctx, actor, groupID, confirm)
	}

	return fmt.Errorf("store: apply status intent: %w", store.ErrInvalidStatusTransition)
}

// groupLifecycleAPIError maps one store sentinel to a static status and message.
type groupLifecycleAPIError struct {
	err     error
	status  int
	message string
}

// groupLifecycleAPIErrors is the static mapping from store errors to API
// errors. No message includes a group name, an email, or a secret.
var groupLifecycleAPIErrors = []groupLifecycleAPIError{
	{store.ErrGroupNotFound, http.StatusNotFound, "Group not found."},
	{
		store.ErrConflict,
		http.StatusConflict,
		"The group is already in that state.",
	},
	{
		store.ErrRetirementEligible,
		http.StatusConflict,
		"The retirement recovery period has ended; only a superuser can cancel.",
	},
	{store.ErrForbidden, http.StatusForbidden, "You are not allowed to change this group."},
	{
		store.ErrConfirmationRequired,
		http.StatusBadRequest,
		"Retirement requires explicit confirmation.",
	},
	{
		store.ErrInvalidRetention,
		http.StatusBadRequest,
		"Retention must be between 1 and 365 days.",
	},
	{
		store.ErrInvalidLeaseOverride,
		http.StatusBadRequest,
		"Lock lease override must be a Go duration between 5m and 24h, or empty.",
	},
	{
		store.ErrInvalidStatusTransition,
		http.StatusBadRequest,
		"Invalid group status transition.",
	},
}

// groupLifecycleError maps a store error to a static API error.
func groupLifecycleError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range groupLifecycleAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.InternalServerError("Group update failed.", nil)
}
