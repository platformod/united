// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
)

// ErrForbidden means the authenticated principal is not allowed to perform the
// operation. Callers must not distinguish a missing group from a lost role.
var ErrForbidden = errors.New("forbidden")

// AuthorizeOwner allows a user to read a group's state history only when the
// group is active and the user holds the owner role in that group.
//
// The group and user IDs come from the route and the auth record, so they are
// bound through dbx.Params and never interpolated into the filters. A missing
// group, a non-active group, and a missing owner membership are all
// indistinguishable to the caller.
func (s *Store) AuthorizeOwner(ctx context.Context, groupID, userID string) error {
	group, err := s.app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}

		return fmt.Errorf("store: find group for download: %w", err)
	}

	if group.GetString("status") != groupStatusActive {
		return ErrForbidden
	}

	_, err = s.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user} && role = 'owner'",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}

		return fmt.Errorf("store: find owner membership: %w", err)
	}

	return nil
}
