// SPDX-License-Identifier: MPL-2.0

// Package migrations holds United's hand-written PocketBase migrations.
package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	pbmigrations "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	stateVersionsFileMaxSize = 700 << 20
	lockPayloadMax           = 1 << 20
	auditDetailsMax          = 64 << 10
	keySentinelMax           = 4096

	groupNameMax            = 100
	groupRetentionMinDays   = 1
	groupRetentionMaxDays   = 365
	stateNameMax            = 255
	plaintextBytesMax       = 536870912
	sha256HexLength         = 64
	eventTypeMax            = 64
	invitationTTLMaxDays    = 90
	passwordMinLength       = 32
	passwordMaxLength       = 71
	passwordHashCost        = 10
	seedMasterKeyGeneration = 1
	seedInvitationTTLDays   = 7

	selfRule = "id = @request.auth.id"
)

//nolint:gochecknoinits // Migration registration must happen at package init.
func init() {
	pbmigrations.Register(up, down)
}

func up(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("find built-in users collection: %w", err)
	}

	groups := newGroupsCollection()
	memberships := newGroupMembershipsCollection(users.Id, groups.Id)
	invitations := newGroupInvitationsCollection(users.Id, groups.Id)
	credentials := newTerraformCredentialsCollection(groups.Id)

	// current_version is a circular relation, so logical_states is created
	// first without it and the field is added after state_versions exists.
	states := newLogicalStatesCollection(groups.Id)
	versions := newStateVersionsCollection(states.Id)

	if err := saveCollections(app, groups, memberships, invitations, credentials, states); err != nil {
		return err
	}

	states.Fields.Add(&core.RelationField{
		Name:         "current_version",
		CollectionId: versions.Id,
		MaxSelect:    1,
	})

	// versions must be saved before the second logical_states save resolves
	// its current_version relation.
	if err := saveCollections(app, versions, states); err != nil {
		return err
	}

	audit := newAuditEventsCollection()
	settings := newSystemSettingsCollection()
	retired := newRetiredGroupsCollection()

	if err := saveCollections(app, audit, settings, retired); err != nil {
		return err
	}

	if err := seedSystemSettings(app, settings); err != nil {
		return err
	}

	return extendUsers(app, users)
}

func down(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("find built-in users collection: %w", err)
	}

	users.Fields.RemoveByName("disabled")
	users.AuthRule = types.Pointer("")
	users.ListRule = types.Pointer(selfRule)
	users.ViewRule = types.Pointer(selfRule)
	users.CreateRule = types.Pointer("")
	users.UpdateRule = types.Pointer(selfRule)
	users.DeleteRule = types.Pointer(selfRule)

	if err := app.Save(users); err != nil {
		return fmt.Errorf("restore built-in users collection: %w", err)
	}

	// Break the logical_states <-> state_versions cycle before deleting tables.
	states, err := app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		return fmt.Errorf("find logical_states collection: %w", err)
	}

	states.Fields.RemoveByName("current_version")

	if err := saveCollections(app, states); err != nil {
		return err
	}

	for _, name := range []string{
		"state_versions",
		"logical_states",
		"audit_events",
		"system_settings",
		"retired_groups",
		"group_invitations",
		"group_memberships",
		"terraform_credentials",
		"groups",
	} {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return fmt.Errorf("find %s collection: %w", name, err)
		}

		if err := app.Delete(c); err != nil {
			return fmt.Errorf("delete %s collection: %w", name, err)
		}
	}

	return nil
}

func saveCollections(app core.App, collections ...*core.Collection) error {
	for _, c := range collections {
		if err := app.Save(c); err != nil {
			return fmt.Errorf("save collection %q: %w", c.Name, err)
		}
	}

	return nil
}

func newGroupsCollection() *core.Collection {
	c := core.NewBaseCollection("groups")
	c.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: groupNameMax},
		&core.SelectField{
			Name:   "status",
			Values: []string{"active", "suspended", "pending_retirement"},
		},
		&core.NumberField{
			Name: "retention_days",
			Min:  types.Pointer(float64(groupRetentionMinDays)),
			Max:  types.Pointer(float64(groupRetentionMaxDays)),
		},
		&core.TextField{Name: "lock_lease_duration"},
		&core.TextField{Name: "wrapped_key", Required: true, Hidden: true},
		&core.DateField{Name: "retirement_requested_at"},
		&core.SelectField{Name: "retirement_from_status", Values: []string{"active", "suspended"}},
		&core.BoolField{Name: "confirm_destructive"},
	)
	addAutodates(c)

	return c
}

func newGroupMembershipsCollection(usersID, groupsID string) *core.Collection {
	c := core.NewBaseCollection("group_memberships")
	c.Fields.Add(
		&core.RelationField{
			Name:          "user",
			CollectionId:  usersID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.RelationField{
			Name:          "group",
			CollectionId:  groupsID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.SelectField{Name: "role", Values: []string{"owner", "member"}},
	)
	addAutodates(c)
	c.AddIndex("idx_group_memberships_user_group", true, "`user`, `group`", "")

	return c
}

func newGroupInvitationsCollection(usersID, groupsID string) *core.Collection {
	c := core.NewBaseCollection("group_invitations")
	c.Fields.Add(
		&core.RelationField{
			Name:          "group",
			CollectionId:  groupsID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.RelationField{
			Name:          "user",
			CollectionId:  usersID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.EmailField{Name: "email", Required: true},
		&core.TextField{Name: "invited_by", Required: true},
		&core.SelectField{Name: "status", Values: []string{"pending"}},
		&core.DateField{Name: "expires_at", Required: true},
	)
	addAutodates(c)
	c.AddIndex("idx_group_invitations_group_user", true, "`group`, `user`", "")

	return c
}

func newTerraformCredentialsCollection(groupsID string) *core.Collection {
	c := core.NewBaseCollection("terraform_credentials")
	c.Fields.Add(
		&core.RelationField{
			Name:          "group",
			CollectionId:  groupsID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.TextField{Name: "username", Required: true},
		&core.PasswordField{
			Name:     "password",
			Required: true,
			Hidden:   true,
			System:   true,
			Min:      passwordMinLength,
			Max:      passwordMaxLength,
			Cost:     passwordHashCost,
		},
		&core.BoolField{Name: "enabled"},
		&core.DateField{Name: "issued_at", Required: true},
		&core.DateField{Name: "rotated_at"},
		&core.DateField{Name: "disabled_at"},
		&core.DateField{Name: "enabled_at"},
		&core.BoolField{Name: "rotate_credential"},
	)
	c.AddIndex("idx_terraform_credentials_group", true, "`group`", "")
	c.AddIndex("idx_terraform_credentials_username", true, "`username`", "")

	return c
}

func newLogicalStatesCollection(groupsID string) *core.Collection {
	c := core.NewBaseCollection("logical_states")
	c.Fields.Add(
		&core.RelationField{
			Name:          "group",
			CollectionId:  groupsID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.TextField{Name: "name", Required: true, Min: 1, Max: stateNameMax},
		&core.SelectField{
			Name:   "status",
			Values: []string{"empty", "active", "tombstoned", "purged"},
		},
		&core.DateField{Name: "tombstoned_at"},
		&core.DateField{Name: "purged_at"},
		&core.TextField{Name: "lock_payload", Hidden: true, Max: lockPayloadMax},
		&core.TextField{Name: "lock_id"},
		&core.DateField{Name: "lock_acquired_at"},
		&core.DateField{Name: "lock_expires_at"},
	)
	addAutodates(c)
	c.AddIndex("idx_logical_states_group_name", true, "`group`, `name`", "")
	c.AddIndex("idx_logical_states_status", false, "`status`", "")
	c.AddIndex("idx_logical_states_lock_id", false, "`lock_id`", "")
	c.AddIndex("idx_logical_states_lock_expires_at", false, "`lock_expires_at`", "")

	return c
}

func newStateVersionsCollection(statesID string) *core.Collection {
	c := core.NewBaseCollection("state_versions")
	c.Fields.Add(
		&core.RelationField{
			Name:          "logical_state",
			CollectionId:  statesID,
			Required:      true,
			CascadeDelete: true,
			MaxSelect:     1,
		},
		&core.FileField{
			Name:      "file",
			Required:  true,
			Protected: true,
			MaxSelect: 1,
			MaxSize:   stateVersionsFileMaxSize,
		},
		&core.NumberField{
			Name:     "plaintext_bytes",
			Required: true,
			OnlyInt:  true,
			Min:      types.Pointer(0.0),
			Max:      types.Pointer(float64(plaintextBytesMax)),
		},
		&core.TextField{Name: "sha256", Required: true, Min: sha256HexLength, Max: sha256HexLength},
		&core.DateField{Name: "non_current_at"},
	)
	addAutodates(c)
	c.AddIndex("idx_state_versions_logical_state_created_id", false, "`logical_state`, `created`, `id`", "")
	c.AddIndex("idx_state_versions_non_current_at", false, "`non_current_at`", "")

	return c
}

func newAuditEventsCollection() *core.Collection {
	c := core.NewBaseCollection("audit_events")
	c.Fields.Add(
		&core.TextField{Name: "event_type", Required: true, Max: eventTypeMax},
		&core.NumberField{
			Name:     "schema_version",
			Required: true,
			OnlyInt:  true,
			Min:      types.Pointer(1.0),
		},
		&core.SelectField{
			Name: "actor_type",
			Values: []string{
				"user",
				"superuser",
				"terraform_credential",
				"system",
				"offline_operator",
			},
		},
		&core.TextField{Name: "actor_id", Required: true},
		&core.TextField{Name: "subject_type", Required: true},
		&core.TextField{Name: "subject_id", Required: true},
		&core.TextField{Name: "group_id"},
		&core.TextField{Name: "request_id"},
		&core.JSONField{Name: "details", MaxSize: auditDetailsMax},
	)
	addAutodates(c)
	c.AddIndex("idx_audit_events_group_created", false, "`group_id`, `created`", "")
	c.AddIndex("idx_audit_events_event_type_created", false, "`event_type`, `created`", "")
	c.AddIndex("idx_audit_events_actor_created", false, "`actor_id`, `created`", "")

	return c
}

func newSystemSettingsCollection() *core.Collection {
	c := core.NewBaseCollection("system_settings")
	c.Fields.Add(
		&core.NumberField{
			Name:     "master_key_generation",
			Required: true,
			OnlyInt:  true,
			Min:      types.Pointer(1.0),
		},
		&core.TextField{Name: "key_sentinel", Hidden: true, Max: keySentinelMax},
		&core.NumberField{
			Name:     "invitation_ttl_days",
			Required: true,
			Min:      types.Pointer(1.0),
			Max:      types.Pointer(float64(invitationTTLMaxDays)),
		},
	)
	addAutodates(c)

	return c
}

func newRetiredGroupsCollection() *core.Collection {
	c := core.NewBaseCollection("retired_groups")
	c.Fields.Add(
		&core.TextField{Name: "group_id", Required: true},
		&core.TextField{Name: "credential_username", Required: true},
		&core.DateField{Name: "created", Required: true},
		&core.DateField{Name: "retirement_requested_at", Required: true},
		&core.DateField{Name: "purged_at", Required: true},
	)
	c.AddIndex("idx_retired_groups_group_id", true, "`group_id`", "")
	c.AddIndex("idx_retired_groups_credential_username", true, "`credential_username`", "")

	return c
}

func addAutodates(c *core.Collection) {
	c.Fields.Add(
		&core.AutodateField{Name: "created", OnCreate: true},
		&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
	)
}

func seedSystemSettings(app core.App, settings *core.Collection) error {
	record := core.NewRecord(settings)
	record.Set("master_key_generation", seedMasterKeyGeneration)
	record.Set("invitation_ttl_days", seedInvitationTTLDays)

	if err := app.Save(record); err != nil {
		return fmt.Errorf("seed system_settings: %w", err)
	}

	return nil
}

func extendUsers(app core.App, users *core.Collection) error {
	users.Fields.Add(&core.BoolField{Name: "disabled"})
	users.AuthRule = types.Pointer("verified = true && disabled != true")
	users.ListRule = types.Pointer(selfRule)
	users.ViewRule = types.Pointer(selfRule)
	users.CreateRule = nil
	users.UpdateRule = nil
	users.DeleteRule = nil

	if err := app.Save(users); err != nil {
		return fmt.Errorf("extend built-in users collection: %w", err)
	}

	return nil
}
