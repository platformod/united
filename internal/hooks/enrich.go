// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

const (
	enrichGroupsID        = "unitedEnrichGroups"
	enrichCredentialsID   = "unitedEnrichCredentials"
	enrichLogicalStatesID = "unitedEnrichLogicalStates"
	enrichStateVersionsID = "unitedEnrichStateVersions"
)

// registerEnrichHooks shapes every domain response, including realtime SSE and
// superuser API views. Each handler runs after the default enrichment so it can
// hide fields PocketBase unhides for superusers.
func registerEnrichHooks(app core.App) {
	app.OnRecordEnrich("groups").Bind(&hook.Handler[*core.RecordEnrichEvent]{
		Id:   enrichGroupsID,
		Func: enrichGroup,
	})

	app.OnRecordEnrich("terraform_credentials").Bind(&hook.Handler[*core.RecordEnrichEvent]{
		Id:   enrichCredentialsID,
		Func: enrichCredential,
	})

	app.OnRecordEnrich("logical_states").Bind(&hook.Handler[*core.RecordEnrichEvent]{
		Id:   enrichLogicalStatesID,
		Func: enrichLogicalState,
	})

	app.OnRecordEnrich("state_versions").Bind(&hook.Handler[*core.RecordEnrichEvent]{
		Id:   enrichStateVersionsID,
		Func: enrichStateVersion,
	})
}

// enrichGroup hides the wrapped data key, the destructive-action intent flag,
// and the internal pre-retirement status marker after the default enrichment.
func enrichGroup(e *core.RecordEnrichEvent) error {
	if err := e.Next(); err != nil {
		return err
	}

	e.Record.Hide("wrapped_key", "confirm_destructive", "retirement_from_status")

	return nil
}

// enrichCredential hides the password hash and the rotation intent flag after
// the default enrichment.
func enrichCredential(e *core.RecordEnrichEvent) error {
	if err := e.Next(); err != nil {
		return err
	}

	e.Record.Hide("password", "rotate_credential")

	return nil
}

// enrichLogicalState hides the lock ID and stored payload and attaches the lock
// timing fields plus a live marker. Lock IDs are authorization secrets and never
// leave the server in a record response.
func enrichLogicalState(e *core.RecordEnrichEvent) error {
	if err := e.Next(); err != nil {
		return err
	}

	e.Record.Hide("lock_id", "lock_payload")
	e.Record.WithCustomData(true)

	expires := e.Record.GetDateTime("lock_expires_at")
	live := e.Record.GetString("lock_id") != "" &&
		!expires.IsZero() &&
		time.Now().UTC().Before(expires.Time())

	e.Record.Set("lock_live", live)

	return nil
}

// enrichStateVersion hides the encrypted file name and URL, and attaches a
// current marker derived from the parent state's current pointer.
func enrichStateVersion(e *core.RecordEnrichEvent) error {
	if err := e.Next(); err != nil {
		return err
	}

	e.Record.Hide("file")
	e.Record.WithCustomData(true)

	current := false

	if stateID := e.Record.GetString("logical_state"); stateID != "" {
		// A missing parent is not an enrichment failure; the marker stays false.
		if stateRecord, err := e.App.FindRecordById("logical_states", stateID); err == nil {
			current = stateRecord.GetString("current_version") == e.Record.Id
		}
	}

	e.Record.Set("current", current)

	return nil
}
