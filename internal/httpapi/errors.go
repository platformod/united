// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"errors"

	"github.com/pocketbase/pocketbase/apis"

	"github.com/platformod/united/internal/store"
)

// mapStateError turns domain sentinels into PocketBase API errors. Integrity
// failures are internal errors; their details never reach the response body.
func mapStateError(err error) error {
	switch {
	case errors.Is(err, store.ErrStateNotFound):
		return apis.NewNotFoundError("", nil)
	case errors.Is(err, store.ErrStateIntegrity):
		return apis.NewInternalServerError("", err)
	default:
		return apis.NewInternalServerError("", err)
	}
}
