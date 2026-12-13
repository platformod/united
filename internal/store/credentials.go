// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
)

// ErrInvalidCredential is returned for every authentication failure: an
// unknown username, a wrong password, and a disabled credential. Callers must
// not learn which case occurred.
var ErrInvalidCredential = errors.New("invalid terraform credential")

// VerifyCredential authenticates a Terraform credential. It returns
// ErrInvalidCredential for every failure so the caller cannot distinguish an
// unknown user from a wrong password or a disabled credential.
//
// The username comes from an untrusted HTTP Basic Auth header, so it is always
// bound through dbx.Params and never interpolated into the filter.
func (s *Store) VerifyCredential(ctx context.Context, username, password string) (Credential, error) {
	record, err := s.app.FindFirstRecordByFilter(
		"terraform_credentials",
		"username = {:username}",
		dbx.Params{"username": username},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Compare against a cost-10 hash so an unknown username costs the
			// same bcrypt work as a real credential.
			_ = invalidCredentialHash().Validate(password)

			return Credential{}, ErrInvalidCredential
		}

		return Credential{}, fmt.Errorf("store: find credential: %w", err)
	}

	// Evaluate both checks before branching so a disabled credential does not
	// return faster than a wrong password.
	valid := record.ValidatePassword(password)
	enabled := record.GetBool("enabled")

	if !valid || !enabled {
		return Credential{}, ErrInvalidCredential
	}

	group, err := s.app.FindRecordById("groups", record.GetString("group"))
	if err != nil {
		// A dangling relation is not an authentication signal. Treat it as an
		// invalid credential rather than exposing the integrity failure.
		if errors.Is(err, sql.ErrNoRows) {
			return Credential{}, ErrInvalidCredential
		}

		return Credential{}, fmt.Errorf("store: load credential group: %w", err)
	}

	return Credential{
		ID:          record.Id,
		GroupID:     group.Id,
		Username:    record.GetString("username"),
		Enabled:     enabled,
		GroupStatus: group.GetString("status"),
	}, nil
}
