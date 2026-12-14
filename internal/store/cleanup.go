// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/platformod/united/internal/state"
)

// cleanupActor is the audit actor for automatic retention and retirement
// cleanup. Cleanup is never attributed to a user.
var cleanupActor = Actor{Type: "system", ID: "retention-cleanup"}

// RetirementCandidate identifies one group eligible for automatic purge.
type RetirementCandidate struct {
	GroupID               string
	RetirementRequestedAt time.Time
}

// RetentionCandidate identifies one state version eligible for retention
// cleanup.
type RetentionCandidate struct {
	VersionID    string
	GroupID      string
	NonCurrentAt time.Time
}

// EligibleRetirementGroups returns the pending-retirement groups whose recovery
// period has elapsed, oldest request first. The query is bounded by the status
// and the per-group policy is applied in memory because every group owns its
// own retention window.
func (s *Store) EligibleRetirementGroups(ctx context.Context) ([]RetirementCandidate, error) {
	records, err := s.app.FindRecordsByFilter(
		"groups",
		"status = {:status} && retirement_requested_at != \"\"",
		"retirement_requested_at,id",
		0,
		0,
		dbx.Params{"status": groupStatusPendingRetirement},
	)
	if err != nil {
		return nil, fmt.Errorf("store: list retirement candidates: %w", err)
	}

	now := s.clock.Now()

	candidates := make([]RetirementCandidate, 0, len(records))

	for _, record := range records {
		requested := record.GetDateTime("retirement_requested_at")
		if requested.IsZero() {
			continue
		}

		requestedAt := requested.Time()
		if !retirementEligible(&requestedAt, groupRetentionDays(record), now) {
			continue
		}

		candidates = append(candidates, RetirementCandidate{
			GroupID:               record.Id,
			RetirementRequestedAt: requestedAt,
		})
	}

	sortRetirementCandidates(candidates)

	return candidates, nil
}

// EligibleRetentionVersions returns the non-current versions covered by their
// group's current retention policy, oldest non_current_at first.
func (s *Store) EligibleRetentionVersions(ctx context.Context) ([]RetentionCandidate, error) {
	groups, err := s.app.FindAllRecords("groups")
	if err != nil {
		return nil, fmt.Errorf("store: list groups for retention: %w", err)
	}

	sort.Slice(groups, func(i, j int) bool { return groups[i].Id < groups[j].Id })

	now := s.clock.Now()
	candidates := make([]RetentionCandidate, 0)

	for _, group := range groups {
		retention := groupRetentionDays(group)
		if retention <= 0 {
			continue
		}

		cutoff := now.AddDate(0, 0, -retention).UTC().Format(types.DefaultDateLayout)

		records, err := s.app.FindRecordsByFilter(
			"state_versions",
			`non_current_at != "" && non_current_at < {:cutoff} && `+
				`logical_state.group = {:group} && `+
				`(logical_state.status = "active" || logical_state.status = "tombstoned")`,
			"non_current_at,id",
			0,
			0,
			dbx.Params{"cutoff": cutoff, "group": group.Id},
		)
		if err != nil {
			return nil, fmt.Errorf("store: list retention candidates: %w", err)
		}

		for _, record := range records {
			nonCurrent := record.GetDateTime("non_current_at")
			if nonCurrent.IsZero() {
				continue
			}

			candidates = append(candidates, RetentionCandidate{
				VersionID:    record.Id,
				GroupID:      group.Id,
				NonCurrentAt: nonCurrent.Time(),
			})
		}
	}

	sortRetentionCandidates(candidates)

	return candidates, nil
}

// PurgeGroup performs one retirement purge transaction. It returns false when
// the group is gone or is no longer eligible. The marker and audit event commit
// with the cascaded deletes, so a failed audit or delete leaves the group
// intact.
func (s *Store) PurgeGroup(ctx context.Context, groupID string) (bool, error) {
	removed := false

	err := s.app.RunInTransaction(func(txApp core.App) error {
		purged, err := s.purgeGroup(txApp, groupID)
		removed = purged

		return err
	})
	if err != nil {
		return false, err
	}

	if removed && s.logger != nil {
		s.logger.DebugContext(ctx, "retirement group purged", "group_id", groupID)
	}

	return removed, nil
}

// purgeGroup applies one group's marker, audit, cascade, and delete inside the
// caller's transaction.
func (s *Store) purgeGroup(app core.App, groupID string) (bool, error) {
	group, err := eligibleGroupForPurge(app, groupID, s.clock.Now())
	if err != nil || group == nil {
		return false, err
	}

	credential, err := groupPurgeCredential(app, group.Id)
	if err != nil {
		return false, err
	}

	requested := group.GetDateTime("retirement_requested_at")

	if err := s.createRetiredMarker(app, group, requested, credential); err != nil {
		return false, err
	}

	event := auditGroupPurged(cleanupActor, group.Id, credential.GetString("username"))
	if err := s.writeAudit(app, event); err != nil {
		return false, err
	}

	if err := deleteGroupChildren(app, group.Id); err != nil {
		return false, err
	}

	if err := app.Delete(group); err != nil {
		return false, fmt.Errorf("store: delete group: %w", err)
	}

	return true, nil
}

// eligibleGroupForPurge loads a group and rechecks its retirement eligibility.
// A missing or ineligible group returns (nil, nil).
func eligibleGroupForPurge(app core.App, groupID string, now time.Time) (*core.Record, error) {
	group, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("store: find group to purge: %w", err)
	}

	if group.GetString("status") != groupStatusPendingRetirement {
		return nil, nil
	}

	requested := group.GetDateTime("retirement_requested_at")
	if requested.IsZero() {
		return nil, nil
	}

	requestedAt := requested.Time()
	if !retirementEligible(&requestedAt, groupRetentionDays(group), now) {
		return nil, nil
	}

	return group, nil
}

// groupPurgeCredential loads the group's single Terraform credential. The
// credential username is required to reserve it permanently in the marker.
func groupPurgeCredential(app core.App, groupID string) (*core.Record, error) {
	credential, err := app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": groupID},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: purge group: credential is missing")
		}

		return nil, fmt.Errorf("store: find group credential: %w", err)
	}

	return credential, nil
}

// PurgeVersion performs one retention removal transaction. It returns false when
// the version, its state, or its group is gone, when the version became current
// again, or when the group's current policy no longer covers it.
func (s *Store) PurgeVersion(ctx context.Context, versionID string) (bool, error) {
	removed := false

	err := s.app.RunInTransaction(func(txApp core.App) error {
		version, stateRecord, groupRecord, err := retentionTarget(txApp, versionID, s.clock.Now())
		if err != nil || version == nil {
			return err
		}

		if err := s.removeRetainedVersion(txApp, stateRecord, groupRecord, version); err != nil {
			return err
		}

		removed = true

		return nil
	})
	if err != nil {
		return false, err
	}

	if removed && s.logger != nil {
		s.logger.DebugContext(ctx, "retained state version purged", "version_id", versionID)
	}

	return removed, nil
}

// retentionTarget re-reads a version, its state, and its group and rechecks
// eligibility from the current metadata. A gone or ineligible target returns
// four nil records.
func retentionTarget(
	app core.App,
	versionID string,
	now time.Time,
) (*core.Record, *core.Record, *core.Record, error) {
	version, err := findCleanupVersion(app, versionID)
	if err != nil || version == nil {
		return nil, nil, nil, err
	}

	stateRecord, err := findCleanupState(app, version.GetString("logical_state"))
	if err != nil || stateRecord == nil {
		return nil, nil, nil, err
	}

	groupRecord, err := findCleanupGroup(app, stateRecord.GetString("group"))
	if err != nil || groupRecord == nil {
		return nil, nil, nil, err
	}

	if !versionRetentionEligible(stateRecord, version, groupRecord, now) {
		return nil, nil, nil, nil
	}

	return version, stateRecord, groupRecord, nil
}

// findCleanupVersion loads one version. A missing row is a skip, not a failure.
func findCleanupVersion(app core.App, versionID string) (*core.Record, error) {
	version, err := app.FindRecordById("state_versions", versionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("store: find version to purge: %w", err)
	}

	return version, nil
}

// findCleanupState loads one logical state. A missing row is a skip.
func findCleanupState(app core.App, stateID string) (*core.Record, error) {
	stateRecord, err := app.FindRecordById("logical_states", stateID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("store: find version state: %w", err)
	}

	return stateRecord, nil
}

// findCleanupGroup loads one group. A missing row is a skip.
func findCleanupGroup(app core.App, groupID string) (*core.Record, error) {
	groupRecord, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("store: find version group: %w", err)
	}

	return groupRecord, nil
}

// versionRetentionEligible applies the current lifecycle and policy rules. A
// version is removable only while its state is active or tombstoned, it is not
// the active current pointer, it has a non-current timestamp, and the group's
// current retention window covers it.
func versionRetentionEligible(
	stateRecord, version, groupRecord *core.Record,
	now time.Time,
) bool {
	status := state.Status(stateRecord.GetString("status"))
	if status != state.StatusActive && status != state.StatusTombstoned {
		return false
	}

	// A restoration clears non_current_at, but recheck the pointer as well so a
	// current version can never be removed even from malformed data.
	if status == state.StatusActive && stateRecord.GetString("current_version") == version.Id {
		return false
	}

	nonCurrent := version.GetDateTime("non_current_at")
	if nonCurrent.IsZero() {
		return false
	}

	nonCurrentAt := nonCurrent.Time()

	return state.RetentionEligible(&nonCurrentAt, now, groupRetentionDays(groupRecord))
}

// removeRetainedVersion deletes one eligible version, clears a removed
// restoration pointer, purges an emptied tombstone, and audits the pointer loss.
func (s *Store) removeRetainedVersion(
	app core.App,
	stateRecord, groupRecord, version *core.Record,
) error {
	status := state.Status(stateRecord.GetString("status"))
	pointerCleared := status == state.StatusTombstoned &&
		stateRecord.GetString("current_version") == version.Id

	if pointerCleared {
		stateRecord.Set("current_version", "")
	}

	if err := app.Delete(version); err != nil {
		return fmt.Errorf("store: delete state version: %w", err)
	}

	remaining, err := stateVersionExists(app, stateRecord.Id)
	if err != nil {
		return err
	}

	if err := s.savePostRemovalState(app, stateRecord, status, pointerCleared, remaining); err != nil {
		return err
	}

	if !pointerCleared {
		return nil
	}

	event := auditStateRestorationTargetRemoved(
		cleanupActor,
		groupRecord.Id,
		stateRecord.Id,
		stateRecord.GetString("name"),
		version.Id,
	)

	return s.writeAudit(app, event)
}

// savePostRemovalState writes the state transition a removal requires: purge an
// emptied tombstone, or persist a cleared restoration pointer.
func (s *Store) savePostRemovalState(
	app core.App,
	stateRecord *core.Record,
	status state.Status,
	pointerCleared, remaining bool,
) error {
	switch {
	case status == state.StatusTombstoned && !remaining:
		stateRecord.Set("status", string(state.StatusPurged))
		stateRecord.Set("purged_at", s.clock.Now())

		if err := app.Save(stateRecord); err != nil {
			return fmt.Errorf("store: save purged state: %w", err)
		}
	case pointerCleared:
		if err := app.Save(stateRecord); err != nil {
			return fmt.Errorf("store: save cleared restoration target: %w", err)
		}
	}

	return nil
}

// createRetiredMarker writes the permanent identity record for a purged group.
func (s *Store) createRetiredMarker(
	app core.App,
	group *core.Record,
	requestedAt types.DateTime,
	credential *core.Record,
) error {
	collection, err := app.FindCollectionByNameOrId("retired_groups")
	if err != nil {
		return fmt.Errorf("store: find retired_groups collection: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("group_id", group.Id)
	record.Set("credential_username", credential.GetString("username"))
	record.Set("created", group.GetDateTime("created"))
	record.Set("retirement_requested_at", requestedAt)
	record.Set("purged_at", s.clock.Now())

	if err := app.Save(record); err != nil {
		return fmt.Errorf("store: save retired group marker: %w", err)
	}

	return nil
}

// deleteGroupChildren removes the group's access records, credentials, and
// state lineages. Deleting a logical state cascades its versions.
func deleteGroupChildren(app core.App, groupID string) error {
	params := dbx.Params{"group": groupID}

	for _, collection := range []string{
		"group_memberships",
		"group_invitations",
		"terraform_credentials",
		"logical_states",
	} {
		records, err := app.FindRecordsByFilter(collection, "group = {:group}", "", 0, 0, params)
		if err != nil {
			return fmt.Errorf("store: list %s for purge: %w", collection, err)
		}

		for _, record := range records {
			if err := app.Delete(record); err != nil {
				return fmt.Errorf("store: delete %s for purge: %w", collection, err)
			}
		}
	}

	return nil
}

// groupRetentionDays returns the group's effective retention window, falling
// back to the documented default when the stored value is unset or invalid.
func groupRetentionDays(group *core.Record) int {
	days := group.GetInt("retention_days")
	if days < retentionDaysMinimum {
		return defaultRetentionDays
	}

	return days
}

// sortRetirementCandidates orders candidates oldest request first, then by ID.
func sortRetirementCandidates(candidates []RetirementCandidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].RetirementRequestedAt.Equal(candidates[j].RetirementRequestedAt) {
			return candidates[i].RetirementRequestedAt.Before(candidates[j].RetirementRequestedAt)
		}

		return candidates[i].GroupID < candidates[j].GroupID
	})
}

// sortRetentionCandidates orders candidates oldest non_current_at first, then
// by version ID.
func sortRetentionCandidates(candidates []RetentionCandidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].NonCurrentAt.Equal(candidates[j].NonCurrentAt) {
			return candidates[i].NonCurrentAt.Before(candidates[j].NonCurrentAt)
		}

		return candidates[i].VersionID < candidates[j].VersionID
	})
}
