// SPDX-License-Identifier: MPL-2.0

package migrations_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/dbutils"

	_ "github.com/platformod/united/internal/migrations"
)

const (
	stateVersionsFileMaxSize int64 = 700 << 20
	lockPayloadMax                 = 1 << 20
	detailsJSONMax                 = 64 << 10
	keySentinelMax                 = 4096
)

func TestMigrationSchema(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}
	defer app.Cleanup()

	t.Run("collections exist", func(t *testing.T) {
		for _, name := range []string{
			"groups",
			"group_memberships",
			"group_invitations",
			"terraform_credentials",
			"logical_states",
			"state_versions",
			"audit_events",
			"system_settings",
			"retired_groups",
		} {
			collectionOf(t, app, name)
		}
	})
	t.Run("groups", func(t *testing.T) { assertGroupsSchema(t, app) })
	t.Run("group_memberships", func(t *testing.T) { assertGroupMembershipsSchema(t, app) })
	t.Run("group_invitations", func(t *testing.T) { assertGroupInvitationsSchema(t, app) })
	t.Run("terraform_credentials", func(t *testing.T) { assertTerraformCredentialsSchema(t, app) })
	t.Run("logical_states", func(t *testing.T) { assertLogicalStatesSchema(t, app) })
	t.Run("state_versions", func(t *testing.T) { assertStateVersionsSchema(t, app) })
	t.Run("audit_events", func(t *testing.T) { assertAuditEventsSchema(t, app) })
	t.Run("system_settings", func(t *testing.T) { assertSystemSettingsSchema(t, app) })
	t.Run("retired_groups", func(t *testing.T) { assertRetiredGroupsSchema(t, app) })
	t.Run("unique indexes", func(t *testing.T) { assertUniqueIndexes(t, app) })
	t.Run("logical_states retention indexes", func(t *testing.T) { assertLogicalStatesRetentionIndexes(t, app) })
	t.Run("locked collections have no rules", func(t *testing.T) { assertLockedCollections(t, app) })
	t.Run("users extension", func(t *testing.T) { assertUsersExtension(t, app) })
}

func assertGroupsSchema(t *testing.T, app core.App) {
	t.Helper()
	groups := collectionOf(t, app, "groups")
	assertAutodates(t, groups)

	name := fieldOf[*core.TextField](t, groups, "name")
	assertTrue(t, "groups.name required", name.Required)
	assertEqual(t, "groups.name max", name.Max, 100)

	status := fieldOf[*core.SelectField](t, groups, "status")
	assertEqual(t, "groups.status values", status.Values, []string{"active", "suspended", "pending_retirement"})

	retention := fieldOf[*core.NumberField](t, groups, "retention_days")
	assertEqual(t, "groups.retention_days min", derefFloat(t, retention.Min), 1.0)
	assertEqual(t, "groups.retention_days max", derefFloat(t, retention.Max), 365.0)

	lease := fieldOf[*core.TextField](t, groups, "lock_lease_duration")
	assertFalse(t, "groups.lock_lease_duration required", lease.Required)

	wrapped := fieldOf[*core.TextField](t, groups, "wrapped_key")
	assertTrue(t, "groups.wrapped_key required", wrapped.Required)
	assertTrue(t, "groups.wrapped_key hidden", wrapped.Hidden)

	retirement := fieldOf[*core.DateField](t, groups, "retirement_requested_at")
	assertFalse(t, "groups.retirement_requested_at required", retirement.Required)

	retirementFrom := fieldOf[*core.SelectField](t, groups, "retirement_from_status")
	assertFalse(t, "groups.retirement_from_status required", retirementFrom.Required)
	assertEqual(
		t,
		"groups.retirement_from_status values",
		retirementFrom.Values,
		[]string{"active", "suspended"},
	)

	confirm := fieldOf[*core.BoolField](t, groups, "confirm_destructive")
	assertFalse(t, "groups.confirm_destructive hidden", confirm.Hidden)
	assertFalse(t, "groups.confirm_destructive system", confirm.System)
}

func assertGroupMembershipsSchema(t *testing.T, app core.App) {
	t.Helper()
	groups := collectionOf(t, app, "groups")
	users := collectionOf(t, app, "users")
	memberships := collectionOf(t, app, "group_memberships")
	assertAutodates(t, memberships)

	user := fieldOf[*core.RelationField](t, memberships, "user")
	assertRelation(t, "group_memberships.user", user, users.Id, true)
	group := fieldOf[*core.RelationField](t, memberships, "group")
	assertRelation(t, "group_memberships.group", group, groups.Id, true)

	role := fieldOf[*core.SelectField](t, memberships, "role")
	assertEqual(t, "group_memberships.role values", role.Values, []string{"owner", "member"})
}

func assertGroupInvitationsSchema(t *testing.T, app core.App) {
	t.Helper()
	groups := collectionOf(t, app, "groups")
	users := collectionOf(t, app, "users")
	invitations := collectionOf(t, app, "group_invitations")
	assertAutodates(t, invitations)

	group := fieldOf[*core.RelationField](t, invitations, "group")
	assertRelation(t, "group_invitations.group", group, groups.Id, true)
	user := fieldOf[*core.RelationField](t, invitations, "user")
	assertRelation(t, "group_invitations.user", user, users.Id, true)

	email := fieldOf[*core.EmailField](t, invitations, "email")
	assertTrue(t, "group_invitations.email required", email.Required)

	invitedBy := fieldOf[*core.TextField](t, invitations, "invited_by")
	assertTrue(t, "group_invitations.invited_by required", invitedBy.Required)

	status := fieldOf[*core.SelectField](t, invitations, "status")
	assertEqual(t, "group_invitations.status values", status.Values, []string{"pending"})

	expiresAt := fieldOf[*core.DateField](t, invitations, "expires_at")
	assertTrue(t, "group_invitations.expires_at required", expiresAt.Required)
}

func assertTerraformCredentialsSchema(t *testing.T, app core.App) {
	t.Helper()
	groups := collectionOf(t, app, "groups")
	credentials := collectionOf(t, app, "terraform_credentials")

	group := fieldOf[*core.RelationField](t, credentials, "group")
	assertRelation(t, "terraform_credentials.group", group, groups.Id, true)

	username := fieldOf[*core.TextField](t, credentials, "username")
	assertTrue(t, "terraform_credentials.username required", username.Required)

	password := fieldOf[*core.PasswordField](t, credentials, "password")
	assertTrue(t, "terraform_credentials.password hidden", password.Hidden)
	assertTrue(t, "terraform_credentials.password system", password.System)
	assertTrue(t, "terraform_credentials.password required", password.Required)
	assertEqual(t, "terraform_credentials.password min", password.Min, 32)
	assertEqual(t, "terraform_credentials.password max", password.Max, 71)
	assertEqual(t, "terraform_credentials.password cost", password.Cost, 10)

	enabled := fieldOf[*core.BoolField](t, credentials, "enabled")
	assertFalse(t, "terraform_credentials.enabled required", enabled.Required)

	issuedAt := fieldOf[*core.DateField](t, credentials, "issued_at")
	assertTrue(t, "terraform_credentials.issued_at required", issuedAt.Required)

	for _, name := range []string{"rotated_at", "disabled_at", "enabled_at"} {
		f := fieldOf[*core.DateField](t, credentials, name)
		assertFalse(t, "terraform_credentials."+name+" required", f.Required)
	}

	rotate := fieldOf[*core.BoolField](t, credentials, "rotate_credential")
	assertFalse(t, "terraform_credentials.rotate_credential hidden", rotate.Hidden)
	assertFalse(t, "terraform_credentials.rotate_credential system", rotate.System)
}

func assertLogicalStatesSchema(t *testing.T, app core.App) {
	t.Helper()
	groups := collectionOf(t, app, "groups")
	versions := collectionOf(t, app, "state_versions")
	states := collectionOf(t, app, "logical_states")
	assertAutodates(t, states)

	group := fieldOf[*core.RelationField](t, states, "group")
	assertRelation(t, "logical_states.group", group, groups.Id, true)

	name := fieldOf[*core.TextField](t, states, "name")
	assertTrue(t, "logical_states.name required", name.Required)
	assertEqual(t, "logical_states.name min", name.Min, 1)
	assertEqual(t, "logical_states.name max", name.Max, 255)

	status := fieldOf[*core.SelectField](t, states, "status")
	assertEqual(t, "logical_states.status values", status.Values, []string{"empty", "active", "tombstoned", "purged"})

	current := fieldOf[*core.RelationField](t, states, "current_version")
	assertEqual(t, "logical_states.current_version collection", current.CollectionId, versions.Id)
	assertEqual(t, "logical_states.current_version max select", current.MaxSelect, 1)

	for _, name := range []string{"tombstoned_at", "purged_at", "lock_acquired_at", "lock_expires_at"} {
		f := fieldOf[*core.DateField](t, states, name)
		assertFalse(t, "logical_states."+name+" required", f.Required)
	}

	lockPayload := fieldOf[*core.TextField](t, states, "lock_payload")
	assertTrue(t, "logical_states.lock_payload hidden", lockPayload.Hidden)
	assertEqual(t, "logical_states.lock_payload max", lockPayload.Max, lockPayloadMax)

	lockID := fieldOf[*core.TextField](t, states, "lock_id")
	assertFalse(t, "logical_states.lock_id required", lockID.Required)

	if f := states.Fields.GetByName("non_current_at"); f != nil {
		t.Fatalf("logical_states must not have a non_current_at field, got %T", f)
	}
}

func assertStateVersionsSchema(t *testing.T, app core.App) {
	t.Helper()
	states := collectionOf(t, app, "logical_states")
	versions := collectionOf(t, app, "state_versions")
	assertAutodates(t, versions)

	logicalState := fieldOf[*core.RelationField](t, versions, "logical_state")
	assertRelation(t, "state_versions.logical_state", logicalState, states.Id, true)

	file := fieldOf[*core.FileField](t, versions, "file")
	assertTrue(t, "state_versions.file required", file.Required)
	assertTrue(t, "state_versions.file protected", file.Protected)
	assertEqual(t, "state_versions.file max select", file.MaxSelect, 1)
	assertEqual(t, "state_versions.file max size", file.MaxSize, stateVersionsFileMaxSize)

	plaintext := fieldOf[*core.NumberField](t, versions, "plaintext_bytes")
	assertTrue(t, "state_versions.plaintext_bytes required", plaintext.Required)
	assertTrue(t, "state_versions.plaintext_bytes only int", plaintext.OnlyInt)
	assertEqual(t, "state_versions.plaintext_bytes min", derefFloat(t, plaintext.Min), 0.0)
	assertEqual(t, "state_versions.plaintext_bytes max", derefFloat(t, plaintext.Max), 536870912.0)

	sha := fieldOf[*core.TextField](t, versions, "sha256")
	assertTrue(t, "state_versions.sha256 required", sha.Required)
	assertEqual(t, "state_versions.sha256 min", sha.Min, 64)
	assertEqual(t, "state_versions.sha256 max", sha.Max, 64)

	nonCurrentAt := fieldOf[*core.DateField](t, versions, "non_current_at")
	assertFalse(t, "state_versions.non_current_at required", nonCurrentAt.Required)

	assertIndex(t, versions, "idx_state_versions_logical_state_created_id", false, "logical_state", "created", "id")
	assertIndex(t, versions, "idx_state_versions_non_current_at", false, "non_current_at")
}

func assertAuditEventsSchema(t *testing.T, app core.App) {
	t.Helper()
	audit := collectionOf(t, app, "audit_events")
	assertAutodates(t, audit)

	eventType := fieldOf[*core.TextField](t, audit, "event_type")
	assertTrue(t, "audit_events.event_type required", eventType.Required)
	assertEqual(t, "audit_events.event_type max", eventType.Max, 64)

	schemaVersion := fieldOf[*core.NumberField](t, audit, "schema_version")
	assertTrue(t, "audit_events.schema_version required", schemaVersion.Required)
	assertTrue(t, "audit_events.schema_version only int", schemaVersion.OnlyInt)
	assertEqual(t, "audit_events.schema_version min", derefFloat(t, schemaVersion.Min), 1.0)

	actorType := fieldOf[*core.SelectField](t, audit, "actor_type")
	assertEqual(t, "audit_events.actor_type values", actorType.Values, []string{
		"user", "superuser", "terraform_credential", "system", "offline_operator",
	})

	for _, name := range []string{"actor_id", "subject_type", "subject_id"} {
		f := fieldOf[*core.TextField](t, audit, name)
		assertTrue(t, "audit_events."+name+" required", f.Required)
	}

	for _, name := range []string{"group_id", "request_id"} {
		f := fieldOf[*core.TextField](t, audit, name)
		assertFalse(t, "audit_events."+name+" required", f.Required)
	}

	details := fieldOf[*core.JSONField](t, audit, "details")
	assertFalse(t, "audit_events.details required", details.Required)
	assertEqual(t, "audit_events.details max size", details.MaxSize, int64(detailsJSONMax))

	assertIndex(t, audit, "idx_audit_events_group_created", false, "group_id", "created")
	assertIndex(t, audit, "idx_audit_events_event_type_created", false, "event_type", "created")
	assertIndex(t, audit, "idx_audit_events_actor_created", false, "actor_id", "created")
}

func assertSystemSettingsSchema(t *testing.T, app core.App) {
	t.Helper()
	settings := collectionOf(t, app, "system_settings")
	assertAutodates(t, settings)

	generation := fieldOf[*core.NumberField](t, settings, "master_key_generation")
	assertTrue(t, "system_settings.master_key_generation required", generation.Required)
	assertTrue(t, "system_settings.master_key_generation only int", generation.OnlyInt)
	assertEqual(t, "system_settings.master_key_generation min", derefFloat(t, generation.Min), 1.0)

	sentinel := fieldOf[*core.TextField](t, settings, "key_sentinel")
	assertTrue(t, "system_settings.key_sentinel hidden", sentinel.Hidden)
	assertEqual(t, "system_settings.key_sentinel max", sentinel.Max, keySentinelMax)

	ttl := fieldOf[*core.NumberField](t, settings, "invitation_ttl_days")
	assertTrue(t, "system_settings.invitation_ttl_days required", ttl.Required)
	assertEqual(t, "system_settings.invitation_ttl_days min", derefFloat(t, ttl.Min), 1.0)
	assertEqual(t, "system_settings.invitation_ttl_days max", derefFloat(t, ttl.Max), 90.0)

	records, err := app.FindAllRecords("system_settings")
	if err != nil {
		t.Fatalf("FindAllRecords(system_settings) error = %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("system_settings record count = %d, want 1", len(records))
	}

	assertEqual(t, "system_settings.master_key_generation value", records[0].GetInt("master_key_generation"), 1)
	assertEqual(t, "system_settings.invitation_ttl_days value", records[0].GetInt("invitation_ttl_days"), 7)
}

func assertRetiredGroupsSchema(t *testing.T, app core.App) {
	t.Helper()
	retired := collectionOf(t, app, "retired_groups")

	groupID := fieldOf[*core.TextField](t, retired, "group_id")
	assertTrue(t, "retired_groups.group_id required", groupID.Required)

	username := fieldOf[*core.TextField](t, retired, "credential_username")
	assertTrue(t, "retired_groups.credential_username required", username.Required)

	created := fieldOf[*core.DateField](t, retired, "created")
	assertTrue(t, "retired_groups.created required", created.Required)

	retirement := fieldOf[*core.DateField](t, retired, "retirement_requested_at")
	assertTrue(t, "retired_groups.retirement_requested_at required", retirement.Required)

	purged := fieldOf[*core.DateField](t, retired, "purged_at")
	assertTrue(t, "retired_groups.purged_at required", purged.Required)

	assertIndex(t, retired, "idx_retired_groups_group_id", true, "group_id")
	assertIndex(t, retired, "idx_retired_groups_credential_username", true, "credential_username")
}

func assertUniqueIndexes(t *testing.T, app core.App) {
	t.Helper()
	states := collectionOf(t, app, "logical_states")
	memberships := collectionOf(t, app, "group_memberships")
	invitations := collectionOf(t, app, "group_invitations")
	credentials := collectionOf(t, app, "terraform_credentials")

	assertIndex(t, states, "idx_logical_states_group_name", true, "group", "name")
	assertIndex(t, memberships, "idx_group_memberships_user_group", true, "user", "group")
	assertIndex(t, invitations, "idx_group_invitations_group_user", true, "group", "user")
	assertIndex(t, credentials, "idx_terraform_credentials_group", true, "group")
	assertIndex(t, credentials, "idx_terraform_credentials_username", true, "username")
}

func assertLogicalStatesRetentionIndexes(t *testing.T, app core.App) {
	t.Helper()
	states := collectionOf(t, app, "logical_states")

	assertIndex(t, states, "idx_logical_states_status", false, "status")
	assertIndex(t, states, "idx_logical_states_lock_id", false, "lock_id")
	assertIndex(t, states, "idx_logical_states_lock_expires_at", false, "lock_expires_at")
}

func assertLockedCollections(t *testing.T, app core.App) {
	t.Helper()

	// The scoped domain rules are asserted in rules_test.go; these operator-only
	// collections must stay unreachable from /api.
	for _, name := range []string{
		"audit_events",
		"system_settings",
		"retired_groups",
	} {
		c := collectionOf(t, app, name)
		assertNilRule(t, c.Name+".listRule", c.ListRule)
		assertNilRule(t, c.Name+".viewRule", c.ViewRule)
		assertNilRule(t, c.Name+".createRule", c.CreateRule)
		assertNilRule(t, c.Name+".updateRule", c.UpdateRule)
		assertNilRule(t, c.Name+".deleteRule", c.DeleteRule)
	}
}

func assertUsersExtension(t *testing.T, app core.App) {
	t.Helper()
	users := collectionOf(t, app, "users")

	disabled := fieldOf[*core.BoolField](t, users, "disabled")
	assertFalse(t, "users.disabled required", disabled.Required)
	assertFalse(t, "users.disabled hidden", disabled.Hidden)
	assertFalse(t, "users.disabled system", disabled.System)
	assertFalse(t, "users.disabled zero value", core.NewRecord(users).GetBool("disabled"))

	assertRule(t, "users.authRule", users.AuthRule, "verified = true && disabled != true")
	assertRule(t, "users.listRule", users.ListRule, "id = @request.auth.id")
	assertRule(t, "users.viewRule", users.ViewRule, "id = @request.auth.id")
	assertRule(t, "users.createRule", users.CreateRule, "")
	assertRule(t, "users.updateRule", users.UpdateRule, "id = @request.auth.id")
	assertRule(t, "users.deleteRule", users.DeleteRule, "id = @request.auth.id")
}

func TestMigrationDownRestoresUsers(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}
	defer app.Cleanup()

	reverted, err := core.NewMigrationsRunner(app, core.AppMigrations).Down(2)
	if err != nil {
		t.Fatalf("Down(2) error = %v", err)
	}

	for _, name := range []string{"202611210001_schema.go", "202611210002_rules.go"} {
		if !slices.Contains(reverted, name) {
			t.Fatalf("Down(2) reverted %q, want %s", reverted, name)
		}
	}

	users := collectionOf(t, app, "users")

	if f := users.Fields.GetByName("disabled"); f != nil {
		t.Fatalf("users.disabled still present after down: %T", f)
	}

	assertRule(t, "users.authRule", users.AuthRule, "")
	assertRule(t, "users.listRule", users.ListRule, "id = @request.auth.id")
	assertRule(t, "users.viewRule", users.ViewRule, "id = @request.auth.id")
	assertRule(t, "users.createRule", users.CreateRule, "")
	assertRule(t, "users.updateRule", users.UpdateRule, "id = @request.auth.id")
	assertRule(t, "users.deleteRule", users.DeleteRule, "id = @request.auth.id")

	if _, err := app.FindCollectionByNameOrId("groups"); err == nil {
		t.Fatal("groups collection still exists after down")
	}
}

func collectionOf(t *testing.T, app core.App, name string) *core.Collection {
	t.Helper()

	c, err := app.FindCollectionByNameOrId(name)
	if err != nil {
		t.Fatalf("FindCollectionByNameOrId(%q) error = %v", name, err)
	}

	return c
}

func fieldOf[T core.Field](t *testing.T, c *core.Collection, name string) T {
	t.Helper()

	raw := c.Fields.GetByName(name)
	if raw == nil {
		t.Fatalf("collection %q: field %q not found", c.Name, name)
	}

	typed, ok := raw.(T)
	if !ok {
		t.Fatalf("collection %q: field %q has type %T, want %T", c.Name, name, raw, typed)
	}

	return typed
}

func assertRelation(t *testing.T, label string, f *core.RelationField, collectionID string, required bool) {
	t.Helper()

	assertEqual(t, label+" collection", f.CollectionId, collectionID)
	assertEqual(t, label+" max select", f.MaxSelect, 1)
	assertEqual(t, label+" cascade delete", f.CascadeDelete, true)
	assertEqual(t, label+" required", f.Required, required)
}

func assertAutodates(t *testing.T, c *core.Collection) {
	t.Helper()

	created := fieldOf[*core.AutodateField](t, c, "created")
	assertTrue(t, c.Name+".created on create", created.OnCreate)
	assertFalse(t, c.Name+".created on update", created.OnUpdate)

	updated := fieldOf[*core.AutodateField](t, c, "updated")
	assertTrue(t, c.Name+".updated on create", updated.OnCreate)
	assertTrue(t, c.Name+".updated on update", updated.OnUpdate)
}

func assertIndex(t *testing.T, c *core.Collection, name string, unique bool, columns ...string) {
	t.Helper()

	var found *dbutils.Index

	for _, raw := range c.Indexes {
		idx := dbutils.ParseIndex(raw)
		if !idx.IsValid() {
			t.Fatalf("collection %q: unparsable index %q", c.Name, raw)
		}

		if idx.IndexName == name {
			found = &idx

			break
		}
	}

	if found == nil {
		t.Fatalf("collection %q: index %q not found in %q", c.Name, name, c.Indexes)
	}

	assertEqual(t, "index "+name+" unique", found.Unique, unique)
	assertEqual(t, "index "+name+" table", found.TableName, c.Name)

	got := make([]string, len(found.Columns))
	for i, col := range found.Columns {
		got[i] = col.Name
	}

	if !slices.Equal(got, columns) {
		t.Fatalf("index %q columns = %q, want %q", name, got, columns)
	}
}

func assertRule(t *testing.T, label string, got *string, want string) {
	t.Helper()

	if got == nil {
		t.Fatalf("%s is nil, want %q", label, want)
	}

	assertEqual(t, label, *got, want)
}

func assertNilRule(t *testing.T, label string, got *string) {
	t.Helper()

	if got != nil {
		t.Fatalf("%s = %q, want nil", label, *got)
	}
}

func derefFloat(t *testing.T, v *float64) float64 {
	t.Helper()

	if v == nil {
		t.Fatal("number bound is nil")
	}

	return *v
}

func assertTrue(t *testing.T, label string, got bool) {
	t.Helper()

	if !got {
		t.Fatalf("%s = false, want true", label)
	}
}

func assertFalse(t *testing.T, label string, got bool) {
	t.Helper()

	if got {
		t.Fatalf("%s = true, want false", label)
	}
}

func assertEqual(t *testing.T, label string, got, want any) {
	t.Helper()

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}
