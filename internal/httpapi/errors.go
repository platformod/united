// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"errors"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// mapStateError turns domain sentinels into PocketBase API errors. Integrity
// failures are internal errors; their details never reach the response body.
func mapStateError(err error) error {
	switch {
	case errors.Is(err, state.ErrInvalidName):
		return apis.NewBadRequestError("", nil)
	case errors.Is(err, store.ErrStateNotFound):
		return apis.NewNotFoundError("", nil)
	case errors.Is(err, store.ErrLockMismatch):
		return apis.NewApiError(http.StatusConflict, "", nil)
	case errors.Is(err, store.ErrStateTombstoned):
		return apis.NewApiError(http.StatusConflict, "", nil)
	case errors.Is(err, store.ErrStatePurged):
		return apis.NewApiError(http.StatusGone, "", nil)
	case errors.Is(err, store.ErrStateTooLarge):
		return apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
	case errors.Is(err, store.ErrEmptyStateDoc):
		return apis.NewBadRequestError("", nil)
	case errors.Is(err, store.ErrGroupUnavailable):
		return apis.NewForbiddenError("", nil)
	case errors.Is(err, store.ErrStateIntegrity):
		return apis.NewInternalServerError("", err)
	}

	return apis.NewInternalServerError("", err)
}
