// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"time"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/state"
)

const (
	// Hook IDs are stable so a repeated Register (for example when OnServe runs
	// more than once in tests) replaces handlers instead of stacking them.
	validateStateVersionID      = "unitedValidateStateVersion"
	validateLogicalStateID      = "unitedValidateLogicalState"
	validateGroupID             = "unitedValidateGroup"
	requestLogicalStateUpdateID = "unitedLogicalStateUpdateRequest"
)

const (
	leaseDurationMinimum = 5 * time.Minute
	leaseDurationMaximum = 24 * time.Hour
)

// registerRecordHooks binds the state, version, and group model invariants that
// must hold on every save path.
func registerRecordHooks(app core.App) {
	app.OnRecordValidate("state_versions").Bind(&hook.Handler[*core.RecordEvent]{
		Id:   validateStateVersionID,
		Func: validateStateVersion,
	})

	app.OnRecordValidate("logical_states").Bind(&hook.Handler[*core.RecordEvent]{
		Id:   validateLogicalStateID,
		Func: validateLogicalState,
	})

	app.OnRecordValidate("groups").Bind(&hook.Handler[*core.RecordEvent]{
		Id:   validateGroupID,
		Func: validateGroup,
	})

	app.OnRecordUpdateRequest("logical_states").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   requestLogicalStateUpdateID,
		Func: rejectLogicalStateAPIPatch,
	})
}

// validateStateVersion makes a version's stored bytes and identity immutable.
// Creates are unrestricted because the store writes every field once.
func validateStateVersion(e *core.RecordEvent) error {
	original := e.Record.Original()
	if original.Id == "" {
		return e.Next()
	}

	// Every version file is named state.json, so a same-name replacement upload
	// would pass a name comparison. The store never uploads a file after create,
	// so any upload on update is a replacement and must be rejected.
	if containsFileUpload(e.Record.GetRaw("file")) || fileFieldName(e.Record) != fileFieldName(original) {
		return immutableFieldError("file")
	}

	if e.Record.GetInt64("plaintext_bytes") != original.GetInt64("plaintext_bytes") {
		return immutableFieldError("plaintext_bytes")
	}

	if e.Record.GetString("sha256") != original.GetString("sha256") {
		return immutableFieldError("sha256")
	}

	if e.Record.GetString("logical_state") != original.GetString("logical_state") {
		return immutableFieldError("logical_state")
	}

	return e.Next()
}

// immutableFieldError builds a static validation error that never includes the
// field value or any state bytes.
func immutableFieldError(field string) error {
	return validation.Errors{
		field: validation.NewError(
			"validation_state_version_immutable",
			"State version fields cannot change after creation.",
		),
	}
}

// fileFieldName returns the stored file name for a raw file field value.
func fileFieldName(record *core.Record) string {
	switch value := record.GetRaw("file").(type) {
	case string:
		return value
	case *filesystem.File:
		if value != nil {
			return value.Name
		}
	}

	return ""
}

// containsFileUpload reports whether a raw file field value holds an upload.
// Uploads can be single files, legacy values, or slices depending on MaxSelect.
func containsFileUpload(raw any) bool {
	switch value := raw.(type) {
	case *filesystem.File:
		return value != nil
	case filesystem.File:
		return true
	case []*filesystem.File:
		for _, file := range value {
			if file != nil {
				return true
			}
		}
	case []filesystem.File:
		return len(value) > 0
	case []any:
		for _, item := range value {
			if containsFileUpload(item) {
				return true
			}
		}
	}

	return false
}

// validateLogicalState enforces the name, lifecycle, lock, and committed
// combination invariants on every logical-state save.
func validateLogicalState(e *core.RecordEvent) error {
	record := e.Record

	name := record.GetString("name")

	normalized, err := state.NormalizeName(name)
	if err != nil || normalized != name {
		return validation.Errors{
			"name": validation.NewError(
				"validation_state_name",
				"State name must be lowercase ASCII letters, digits, dots, underscores, or hyphens.",
			),
		}
	}

	original := record.Original()
	if original.Id != "" {
		from := state.Status(original.GetString("status"))

		to := state.Status(record.GetString("status"))

		if from != "" && !state.CanTransition(from, to) {
			return validation.Errors{
				"status": validation.NewError(
					"validation_state_status_transition",
					"State status transition is not allowed.",
				),
			}
		}
	}

	if err := validateLockFields(record); err != nil {
		return err
	}

	if err := validateCombination(e, record); err != nil {
		return err
	}

	return e.Next()
}

// validateLockFields requires the lock ID, payload, acquisition time, and
// expiry to be either all present or all empty.
func validateLockFields(record *core.Record) error {
	set := 0

	if record.GetString("lock_id") != "" {
		set++
	}

	if record.GetString("lock_payload") != "" {
		set++
	}

	if !record.GetDateTime("lock_acquired_at").IsZero() {
		set++
	}

	if !record.GetDateTime("lock_expires_at").IsZero() {
		set++
	}

	if set != 0 && set != 4 {
		return validation.Errors{
			"lock_id": validation.NewError(
				"validation_state_lock_fields",
				"Lock ID, payload, acquisition time, and expiry must be set together.",
			),
		}
	}

	return nil
}

// validateCombination enforces #415: the current pointer and version history
// must match the lifecycle status. Versions are found with a bound filter.
func validateCombination(e *core.RecordEvent, record *core.Record) error {
	status := state.Status(record.GetString("status"))
	pointer := record.GetString("current_version")

	versions, err := e.App.FindAllRecords(
		"state_versions",
		dbx.NewExp("logical_state = {:state}", dbx.Params{"state": record.Id}),
	)
	if err != nil {
		return validation.Errors{
			"status": validation.NewError(
				"validation_state_combination",
				"State versions cannot be read.",
			),
		}
	}

	return validateStatusCombination(status, pointer, record.Id, versions)
}

// validateStatusCombination selects the invariant for one lifecycle status.
func validateStatusCombination(status state.Status, pointer, stateID string, versions []*core.Record) error {
	switch status {
	case state.StatusEmpty:
		return validateEmptyCombination(pointer, versions)
	case state.StatusActive:
		return validateActiveCombination(pointer, stateID, versions)
	case state.StatusTombstoned:
		return validateTombstonedCombination(pointer, stateID, versions)
	case state.StatusPurged:
		return validatePurgedCombination(pointer, versions)
	default:
		return combinationError("State status is not recognized.")
	}
}

// validateEmptyCombination requires an empty state to hold no pointer and no
// history.
func validateEmptyCombination(pointer string, versions []*core.Record) error {
	if pointer != "" || len(versions) != 0 {
		return combinationError("An empty state cannot have a current version or history.")
	}

	return nil
}

// validateActiveCombination requires an active state to point at a current
// version owned by the state.
func validateActiveCombination(pointer, stateID string, versions []*core.Record) error {
	current := findVersion(versions, pointer)
	if current == nil || !versionBelongsTo(current, stateID) || !current.GetDateTime("non_current_at").IsZero() {
		return combinationError("An active state must point at a current version.")
	}

	return nil
}

// validateTombstonedCombination allows a pointer only when it names a
// non-current history version owned by the state.
func validateTombstonedCombination(pointer, stateID string, versions []*core.Record) error {
	if pointer == "" {
		return nil
	}

	current := findVersion(versions, pointer)
	if current == nil || !versionBelongsTo(current, stateID) || current.GetDateTime("non_current_at").IsZero() {
		return combinationError("A tombstoned state may point only at non-current history.")
	}

	return nil
}

// validatePurgedCombination requires a purged state to hold no pointer and no
// history.
func validatePurgedCombination(pointer string, versions []*core.Record) error {
	if pointer != "" || len(versions) != 0 {
		return combinationError("A purged state cannot have a current version or history.")
	}

	return nil
}

// findVersion returns the version with id from versions.
func findVersion(versions []*core.Record, id string) *core.Record {
	if id == "" {
		return nil
	}

	for _, version := range versions {
		if version.Id == id {
			return version
		}
	}

	return nil
}

// versionBelongsTo reports whether version is owned by stateID.
func versionBelongsTo(version *core.Record, stateID string) bool {
	return version.GetString("logical_state") == stateID
}

// combinationError builds a static committed-combination error.
func combinationError(message string) error {
	return validation.Errors{
		"status": validation.NewError("validation_state_combination", message),
	}
}

// validateGroup enforces the group lease override range. Empty inherits the
// configured default.
func validateGroup(e *core.RecordEvent) error {
	raw := e.Record.GetString("lock_lease_duration")
	if raw == "" {
		return e.Next()
	}

	duration, err := time.ParseDuration(raw)
	if err != nil || duration < leaseDurationMinimum || duration > leaseDurationMaximum {
		return validation.Errors{
			"lock_lease_duration": validation.NewError(
				"validation_group_lease_duration",
				"Lock lease duration must be a Go duration between 5m and 24h.",
			),
		}
	}

	return e.Next()
}

// rejectLogicalStateAPIPatch prevents the generic REST update route from
// changing a state's identity, forging lifecycle transitions, or forging lock
// state. Names are permanently reserved and a state never moves between groups
// (#412), so name and group are as immutable as the pointer. Model saves from
// the store are unaffected because they do not trigger the request hook.
func rejectLogicalStateAPIPatch(e *core.RecordRequestEvent) error {
	original := e.Record.Original()
	if original.Id == "" {
		return e.Next()
	}

	fields := []string{
		"name",
		"group",
		"current_version",
		"status",
		"tombstoned_at",
		"purged_at",
		"lock_id",
		"lock_payload",
		"lock_acquired_at",
		"lock_expires_at",
	}

	for _, field := range fields {
		if fieldChanged(e.Record, original, field) {
			return e.BadRequestError(
				"State identity, lifecycle, and lock fields cannot be changed through the API.",
				nil,
			)
		}
	}

	return e.Next()
}

// fieldChanged reports whether a record's field differs from its original.
func fieldChanged(record, original *core.Record, field string) bool {
	return record.GetString(field) != original.GetString(field)
}
