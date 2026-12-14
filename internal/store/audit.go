// SPDX-License-Identifier: MPL-2.0

package store

import (
	"errors"
	"fmt"

	"github.com/pocketbase/pocketbase/core"
)

// auditSchemaVersion is the version of the audit event payload shape.
const auditSchemaVersion = 1

// ErrUnknownAuditEvent means an event type is not in the audit catalog.
var ErrUnknownAuditEvent = errors.New("unknown audit event type")

// ErrInvalidAuditDetails means an event's details do not match the catalogued
// shape: a missing required key, an unknown key, a wrong value type, or an
// event with no details carrying some.
var ErrInvalidAuditDetails = errors.New("invalid audit event details")

// detailKind is the value type one catalogued detail key accepts.
type detailKind int

const (
	detailString detailKind = iota
	detailNumber
	detailBool
)

// detailField is one catalogued details key. Every key in a shape is allowed;
// only a required key must be present.
type detailField struct {
	kind     detailKind
	required bool
}

// detailsShape is one accepted details payload shape.
type detailsShape map[string]detailField

// auditSchema lists the alternative accepted shapes for one event type. An
// empty list means the event carries no details.
type auditSchema struct {
	shapes []detailsShape
}

// auditCatalog is the single source of truth for every audit event type and
// the exact details payload it accepts. writeAudit rejects anything not listed
// here, so a later producer can only append a catalogued event with valid
// details. Append-only is a property of this package, not of a PocketBase
// collection rule: no non-superuser principal can update or delete a row
// because audit_events has no rules, while a superuser can as a trusted
// operator (ADR 0002).
var auditCatalog = map[string]auditSchema{
	"group_created": {shapes: []detailsShape{{
		"group_name":          {kind: detailString, required: true},
		"credential_username": {kind: detailString, required: true},
	}}},
	"group_suspended":   {shapes: []detailsShape{statusChangeShape}},
	"group_reactivated": {shapes: []detailsShape{statusChangeShape}},
	"group_retirement_requested": {shapes: []detailsShape{{
		"from":           {kind: detailString, required: true},
		"retention_days": {kind: detailNumber, required: true},
	}}},
	"group_retirement_cancelled": {shapes: []detailsShape{{
		"from_status": {kind: detailString, required: true},
		"to":          {kind: detailString, required: true},
	}}},
	"group_retention_changed": {shapes: []detailsShape{{
		"from": {kind: detailNumber, required: true},
		"to":   {kind: detailNumber, required: true},
	}}},
	"group_lease_override_changed": {shapes: []detailsShape{statusChangeShape}},
	"invitation_created": {shapes: []detailsShape{{
		"user_id": {kind: detailString, required: true},
	}}},
	"invitation_accepted": {},
	"invitation_revoked":  {},
	"membership_removed": {shapes: []detailsShape{
		{"user_id": {kind: detailString, required: true}},
		{"self": {kind: detailBool, required: true}},
	}},
	"membership_role_changed": {shapes: []detailsShape{statusChangeShape}},
	"credential_rotated":      {},
	"credential_disabled":     {},
	"credential_enabled":      {},
	"logical_state_created": {shapes: []detailsShape{
		{"state_name": {kind: detailString, required: true}},
		{
			"version_id":      {kind: detailString, required: true},
			"plaintext_bytes": {kind: detailNumber, required: true},
		},
	}},
	"state_version_published": {shapes: []detailsShape{{
		"version_id":      {kind: detailString, required: true},
		"plaintext_bytes": {kind: detailNumber, required: true},
	}}},
	"state_tombstoned": {shapes: []detailsShape{{
		"state_name": {kind: detailString, required: true},
	}}},
	"state_restored": {shapes: []detailsShape{{
		"state_name": {kind: detailString, required: true},
	}}},
	"state_restoration_target_removed": {shapes: []detailsShape{{
		"state_name": {kind: detailString, required: true},
		"version_id": {kind: detailString, required: true},
	}}},
	"group_purged": {shapes: []detailsShape{{
		"credential_username": {kind: detailString, required: true},
	}}},
	"master_key_rekeyed": {shapes: []detailsShape{{
		"from_generation": {kind: detailNumber, required: true},
		"to_generation":   {kind: detailNumber, required: true},
		"host":            {kind: detailString, required: true},
	}}},
	"group_key_repaired": {shapes: []detailsShape{{
		"host": {kind: detailString, required: true},
	}}},
	"owner_recovered": {shapes: []detailsShape{{
		"user_id": {kind: detailString, required: true},
	}}},
	"user_deactivated":      {},
	"user_reactivated":      {},
	"user_password_changed": {},
	"user_verified_changed": {shapes: []detailsShape{{
		"from": {kind: detailBool, required: true},
		"to":   {kind: detailBool, required: true},
	}}},
	"user_mfa_changed": {},
	"user_deleted":     {},
}

// statusChangeShape is the shared {from, to} string pair used by group status,
// membership role, and lease override changes.
var statusChangeShape = detailsShape{
	"from": {kind: detailString, required: true},
	"to":   {kind: detailString, required: true},
}

// auditEvent is the input to writeAudit. Details must never contain a secret,
// a password, a key, or a state document.
type auditEvent struct {
	Type        string
	Actor       Actor
	SubjectType string
	SubjectID   string
	GroupID     string
	Details     any
}

// writeAudit appends one audit event through app, which may be a transaction
// app. It routes through the Store so tests can inject one audit failure and
// prove that the surrounding transaction rolls back.
func (s *Store) writeAudit(app core.App, event auditEvent) error {
	if s.failNextAudit {
		s.failNextAudit = false

		return errors.New("store: injected audit failure")
	}

	return writeAudit(app, event)
}

// writeAudit appends one audit event through app, which may be a transaction
// app. The catalog is checked before the collection lookup, so a rejected event
// writes no row and opens no transaction.
func writeAudit(app core.App, event auditEvent) error {
	details, err := validateAuditEvent(event.Type, event.Details)
	if err != nil {
		return err
	}

	collection, err := app.FindCollectionByNameOrId("audit_events")
	if err != nil {
		return fmt.Errorf("store: find audit_events collection: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("event_type", event.Type)
	record.Set("schema_version", auditSchemaVersion)
	record.Set("actor_type", event.Actor.Type)
	record.Set("actor_id", event.Actor.ID)
	record.Set("subject_type", event.SubjectType)
	record.Set("subject_id", event.SubjectID)
	record.Set("group_id", event.GroupID)
	record.Set("request_id", event.Actor.RequestID)
	record.Set("details", details)

	if err := app.Save(record); err != nil {
		return fmt.Errorf("store: save audit event: %w", err)
	}

	return nil
}

// validateAuditEvent checks that eventType is catalogued and details match one
// of its accepted shapes, and returns the normalized details map.
func validateAuditEvent(eventType string, raw any) (map[string]any, error) {
	schema, ok := auditCatalog[eventType]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAuditEvent, eventType)
	}

	details, ok := raw.(map[string]any)
	if !ok {
		if raw != nil {
			return nil, fmt.Errorf("%w: %q", ErrInvalidAuditDetails, eventType)
		}

		details = map[string]any{}
	}

	if !schema.accepts(details) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidAuditDetails, eventType)
	}

	return details, nil
}

// accepts reports whether details match one alternative shape.
func (s auditSchema) accepts(details map[string]any) bool {
	if len(s.shapes) == 0 {
		return len(details) == 0
	}

	for _, shape := range s.shapes {
		if shape.accepts(details) {
			return true
		}
	}

	return false
}

// accepts reports whether details hold exactly this shape's keys with the
// right types and every required key.
func (s detailsShape) accepts(details map[string]any) bool {
	for key, value := range details {
		field, ok := s[key]
		if !ok || !field.kind.matches(value) {
			return false
		}
	}

	for key, field := range s {
		if !field.required {
			continue
		}

		if _, ok := details[key]; !ok {
			return false
		}
	}

	return true
}

// matches reports whether value has this detail kind. Numbers accept every Go
// integer and float type because details are built with typed values and are
// decoded as float64 when read back.
func (k detailKind) matches(value any) bool {
	switch k {
	case detailString:
		_, ok := value.(string)

		return ok
	case detailNumber:
		return isNumber(value)
	case detailBool:
		_, ok := value.(bool)

		return ok
	default:
		return false
	}
}

// isNumber reports whether value is a Go integer or float.
func isNumber(value any) bool {
	switch value.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return true
	default:
		return false
	}
}

// auditGroupCreated returns the group_created event.
func auditGroupCreated(actor Actor, groupID, groupName, credentialUsername string) auditEvent {
	return auditEvent{
		Type:        "group_created",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details: map[string]any{
			"group_name":          groupName,
			"credential_username": credentialUsername,
		},
	}
}

// auditGroupStatusChanged returns a group_suspended or group_reactivated event.
func auditGroupStatusChanged(eventType string, actor Actor, groupID, from, to string) auditEvent {
	return auditEvent{
		Type:        eventType,
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"from": from, "to": to},
	}
}

// auditGroupRetirementRequested returns the group_retirement_requested event.
func auditGroupRetirementRequested(actor Actor, groupID, from string, retentionDays int) auditEvent {
	return auditEvent{
		Type:        "group_retirement_requested",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details: map[string]any{
			"from":           from,
			"retention_days": retentionDays,
		},
	}
}

// auditGroupRetirementCancelled returns the group_retirement_cancelled event.
func auditGroupRetirementCancelled(actor Actor, groupID, to string) auditEvent {
	return auditEvent{
		Type:        "group_retirement_cancelled",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"from_status": "pending_retirement", "to": to},
	}
}

// auditGroupRetentionChanged returns the group_retention_changed event.
func auditGroupRetentionChanged(actor Actor, groupID string, from, to int) auditEvent {
	return auditEvent{
		Type:        "group_retention_changed",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"from": from, "to": to},
	}
}

// auditGroupLeaseOverrideChanged returns the group_lease_override_changed event.
func auditGroupLeaseOverrideChanged(actor Actor, groupID, from, to string) auditEvent {
	return auditEvent{
		Type:        "group_lease_override_changed",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"from": from, "to": to},
	}
}

// auditInvitationCreated returns the invitation_created event.
func auditInvitationCreated(actor Actor, groupID, userID string) auditEvent {
	return auditEvent{
		Type:        "invitation_created",
		Actor:       actor,
		SubjectType: "user",
		SubjectID:   userID,
		GroupID:     groupID,
		Details:     map[string]any{"user_id": userID},
	}
}

// auditInvitationAccepted returns the invitation_accepted event, which carries
// no details.
func auditInvitationAccepted(actor Actor, groupID, userID string) auditEvent {
	return auditEvent{
		Type:        "invitation_accepted",
		Actor:       actor,
		SubjectType: "user",
		SubjectID:   userID,
		GroupID:     groupID,
	}
}

// auditInvitationRevoked returns the invitation_revoked event, which carries no
// details.
func auditInvitationRevoked(actor Actor, groupID, userID string) auditEvent {
	return auditEvent{
		Type:        "invitation_revoked",
		Actor:       actor,
		SubjectType: "user",
		SubjectID:   userID,
		GroupID:     groupID,
	}
}

// auditMembershipRemoved returns the membership_removed event for an owner
// removing another user.
func auditMembershipRemoved(actor Actor, membershipID, groupID, userID string) auditEvent {
	return auditEvent{
		Type:        "membership_removed",
		Actor:       actor,
		SubjectType: "membership",
		SubjectID:   membershipID,
		GroupID:     groupID,
		Details:     map[string]any{"user_id": userID},
	}
}

// auditMembershipLeft returns the membership_removed event for a user leaving a
// group themselves.
func auditMembershipLeft(actor Actor, membershipID, groupID string) auditEvent {
	return auditEvent{
		Type:        "membership_removed",
		Actor:       actor,
		SubjectType: "membership",
		SubjectID:   membershipID,
		GroupID:     groupID,
		Details:     map[string]any{"self": true},
	}
}

// auditMembershipRoleChanged returns the membership_role_changed event.
func auditMembershipRoleChanged(actor Actor, membershipID, groupID, from, to string) auditEvent {
	return auditEvent{
		Type:        "membership_role_changed",
		Actor:       actor,
		SubjectType: "membership",
		SubjectID:   membershipID,
		GroupID:     groupID,
		Details:     map[string]any{"from": from, "to": to},
	}
}

// auditCredentialRotated returns the credential_rotated event, which carries no
// details.
func auditCredentialRotated(actor Actor, groupID, credentialID string) auditEvent {
	return auditEvent{
		Type:        "credential_rotated",
		Actor:       actor,
		SubjectType: "credential",
		SubjectID:   credentialID,
		GroupID:     groupID,
	}
}

// auditCredentialDisabled returns the credential_disabled event, which carries
// no details.
func auditCredentialDisabled(actor Actor, groupID, credentialID string) auditEvent {
	return auditEvent{
		Type:        "credential_disabled",
		Actor:       actor,
		SubjectType: "credential",
		SubjectID:   credentialID,
		GroupID:     groupID,
	}
}

// auditCredentialEnabled returns the credential_enabled event, which carries no
// details.
func auditCredentialEnabled(actor Actor, groupID, credentialID string) auditEvent {
	return auditEvent{
		Type:        "credential_enabled",
		Actor:       actor,
		SubjectType: "credential",
		SubjectID:   credentialID,
		GroupID:     groupID,
	}
}

// auditUserEvent returns one detail-free user lifecycle event.
func auditUserEvent(eventType string, actor Actor, userID string) auditEvent {
	return auditEvent{
		Type:        eventType,
		Actor:       actor,
		SubjectType: "user",
		SubjectID:   userID,
	}
}

// auditOwnerRecovered returns the owner_recovered event for the exceptional
// superuser recovery path. The group is the subject and the recovered user is
// carried in details (ADR 0003).
func auditOwnerRecovered(actor Actor, groupID, userID string) auditEvent {
	return auditEvent{
		Type:        "owner_recovered",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"user_id": userID},
	}
}

// auditUserVerifiedChanged returns the user_verified_changed event for a
// superuser verification flip.
func auditUserVerifiedChanged(actor Actor, userID string, from, to bool) auditEvent {
	return auditEvent{
		Type:        "user_verified_changed",
		Actor:       actor,
		SubjectType: "user",
		SubjectID:   userID,
		Details:     map[string]any{"from": from, "to": to},
	}
}

// auditLogicalStateReserved returns the logical_state_created event a LOCK
// writes when it reserves a new empty lineage.
func auditLogicalStateReserved(actor Actor, groupID, stateID, name string) auditEvent {
	return auditEvent{
		Type:        "logical_state_created",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details:     map[string]any{"state_name": name},
	}
}

// auditLogicalStateCreated returns the logical_state_created event a first
// write writes for a new lineage.
func auditLogicalStateCreated(
	actor Actor,
	groupID, stateID, versionID string,
	plaintextBytes int64,
) auditEvent {
	return auditEvent{
		Type:        "logical_state_created",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details: map[string]any{
			"version_id":      versionID,
			"plaintext_bytes": plaintextBytes,
		},
	}
}

// auditStateVersionPublished returns the state_version_published event.
func auditStateVersionPublished(
	actor Actor,
	groupID, stateID, versionID string,
	plaintextBytes int64,
) auditEvent {
	return auditEvent{
		Type:        "state_version_published",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details: map[string]any{
			"version_id":      versionID,
			"plaintext_bytes": plaintextBytes,
		},
	}
}

// auditStateTombstoned returns the state_tombstoned event.
func auditStateTombstoned(actor Actor, groupID, stateID, name string) auditEvent {
	return auditEvent{
		Type:        "state_tombstoned",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details:     map[string]any{"state_name": name},
	}
}

// auditStateRestored returns the state_restored event.
func auditStateRestored(actor Actor, groupID, stateID, name string) auditEvent {
	return auditEvent{
		Type:        "state_restored",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details:     map[string]any{"state_name": name},
	}
}

// auditStateRestorationTargetRemoved returns the permanent event written when
// retention removes the version a tombstoned state pointed at for restoration.
func auditStateRestorationTargetRemoved(
	actor Actor,
	groupID, stateID, name, versionID string,
) auditEvent {
	return auditEvent{
		Type:        "state_restoration_target_removed",
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateID,
		GroupID:     groupID,
		Details: map[string]any{
			"state_name": name,
			"version_id": versionID,
		},
	}
}

// auditMasterKeyRekeyed returns the global rekey event. It records the
// generation transition and the operator host, never key material.
func auditMasterKeyRekeyed(actor Actor, fromGeneration, toGeneration int, host string) auditEvent {
	return auditEvent{
		Type:        "master_key_rekeyed",
		Actor:       actor,
		SubjectType: "system_settings",
		SubjectID:   "master_key",
		Details: map[string]any{
			"from_generation": fromGeneration,
			"to_generation":   toGeneration,
			"host":            host,
		},
	}
}

// auditGroupKeyRepaired returns the scoped group-key repair event. The group
// data key is re-wrapped in place, so no generation changes.
func auditGroupKeyRepaired(actor Actor, groupID, host string) auditEvent {
	return auditEvent{
		Type:        "group_key_repaired",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"host": host},
	}
}

// auditGroupPurged returns the terminal group_purged event. The credential
// username stays reserved by the retired_groups marker.
func auditGroupPurged(actor Actor, groupID, credentialUsername string) auditEvent {
	return auditEvent{
		Type:        "group_purged",
		Actor:       actor,
		SubjectType: "group",
		SubjectID:   groupID,
		GroupID:     groupID,
		Details:     map[string]any{"credential_username": credentialUsername},
	}
}
