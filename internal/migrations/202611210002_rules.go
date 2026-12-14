// SPDX-License-Identifier: MPL-2.0

package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	pbmigrations "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	// memberRuleTemplate lets any member of a group read the record. The
	// group reference is substituted per collection. `?=` keeps the check
	// existential across the membership rows the @collection join produces.
	memberRuleTemplate = `@collection.group_memberships:m.user ?= @request.auth.id` +
		` && @collection.group_memberships:m.group ?= %s`
	// ownerRuleTemplate lets only a group owner read or change the record.
	ownerRuleTemplate = `@collection.group_memberships:o.user ?= @request.auth.id` +
		` && @collection.group_memberships:o.group ?= %s` +
		` && @collection.group_memberships:o.role ?= "owner"`
	// authenticatedRule lets any signed-in user reach the record.
	authenticatedRule = `@request.auth.id != ""`
)

//nolint:gochecknoinits // Migration registration must happen at package init.
func init() {
	pbmigrations.Register(rulesUp, rulesDown)
}

// ruleSet is one collection's five collection API rules.
type ruleSet struct {
	list   *string
	view   *string
	create *string
	update *string
	delete *string
}

// domainRuleSets lists the rules applied to every domain collection.
var domainRuleSets = []struct {
	name  string
	rules ruleSet
}{
	{
		name: "groups",
		rules: ruleSet{
			list:   memberRule("id"),
			view:   memberRule("id"),
			create: types.Pointer(authenticatedRule),
			update: ownerRule("id"),
		},
	},
	{
		name: "group_memberships",
		rules: ruleSet{
			list:   memberRule("group"),
			view:   memberRule("group"),
			update: ownerRule("group"),
			delete: types.Pointer(fmt.Sprintf("%s || user = @request.auth.id", *ownerRule("group"))),
		},
	},
	{
		name: "group_invitations",
		rules: ruleSet{
			list:   types.Pointer(fmt.Sprintf("%s || user = @request.auth.id", *ownerRule("group"))),
			view:   types.Pointer(fmt.Sprintf("%s || user = @request.auth.id", *ownerRule("group"))),
			create: ownerRule("group"),
			update: types.Pointer(`user = @request.auth.id`),
			delete: types.Pointer(fmt.Sprintf("%s || user = @request.auth.id", *ownerRule("group"))),
		},
	},
	{
		name: "terraform_credentials",
		rules: ruleSet{
			list:   ownerRule("group"),
			view:   ownerRule("group"),
			update: ownerRule("group"),
		},
	},
	{
		name: "logical_states",
		rules: ruleSet{
			list:   memberRule("group"),
			view:   memberRule("group"),
			update: ownerRule("group"),
		},
	},
	{
		name: "state_versions",
		rules: ruleSet{
			list: memberRule("logical_state.group"),
			view: memberRule("logical_state.group"),
		},
	},
	{
		name:  "audit_events",
		rules: ruleSet{},
	},
	{
		name:  "retired_groups",
		rules: ruleSet{},
	},
	{
		name:  "system_settings",
		rules: ruleSet{},
	},
	{
		name: "users",
		rules: ruleSet{
			list: types.Pointer(selfRule),
			view: types.Pointer(selfRule),
			// Guest registration is open after Slice 3. The create handler
			// still creates an unverified record and grants no group; every
			// other rule stays scoped to the user's own record.
			create: types.Pointer(""),
			update: types.Pointer(selfRule),
			delete: types.Pointer(selfRule),
		},
	},
}

// memberRule renders the membership read rule for one group reference.
func memberRule(group string) *string {
	return types.Pointer(fmt.Sprintf(memberRuleTemplate, group))
}

// ownerRule renders the owner rule for one group reference.
func ownerRule(group string) *string {
	return types.Pointer(fmt.Sprintf(ownerRuleTemplate, group))
}

// rulesUp applies the documented rule table to every domain collection.
func rulesUp(app core.App) error {
	for _, entry := range domainRuleSets {
		collection, err := app.FindCollectionByNameOrId(entry.name)
		if err != nil {
			return fmt.Errorf("find %s collection: %w", entry.name, err)
		}

		collection.ListRule = entry.rules.list
		collection.ViewRule = entry.rules.view
		collection.CreateRule = entry.rules.create
		collection.UpdateRule = entry.rules.update
		collection.DeleteRule = entry.rules.delete

		if err := app.Save(collection); err != nil {
			return fmt.Errorf("save %s collection rules: %w", entry.name, err)
		}
	}

	return nil
}

// rulesDown restores the pre-rules state: no domain collection is reachable
// through the API, and the built-in users collection returns to the rules
// extendUsers left in place.
func rulesDown(app core.App) error {
	for _, entry := range domainRuleSets {
		if entry.name == "users" {
			continue
		}

		collection, err := app.FindCollectionByNameOrId(entry.name)
		if err != nil {
			return fmt.Errorf("find %s collection: %w", entry.name, err)
		}

		collection.ListRule = nil
		collection.ViewRule = nil
		collection.CreateRule = nil
		collection.UpdateRule = nil
		collection.DeleteRule = nil

		if err := app.Save(collection); err != nil {
			return fmt.Errorf("restore %s collection rules: %w", entry.name, err)
		}
	}

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("find built-in users collection: %w", err)
	}

	users.ListRule = types.Pointer(selfRule)
	users.ViewRule = types.Pointer(selfRule)
	users.CreateRule = nil
	users.UpdateRule = nil
	users.DeleteRule = nil

	if err := app.Save(users); err != nil {
		return fmt.Errorf("restore built-in users collection rules: %w", err)
	}

	return nil
}
