// SPDX-License-Identifier: MPL-2.0

package integration_test

import (
	"net/http"
	"testing"

	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/tests/integration"
)

// TestNewAppBootsWithMigrations proves the harness returns a migrated app whose
// composition root is registered and whose key gate accepts the harness config.
func TestNewAppBootsWithMigrations(t *testing.T) {
	app, deps := integration.NewApp(t)

	if deps.Config == nil {
		t.Fatal("NewApp() returned nil config")
	}

	if deps.Logger == nil {
		t.Fatal("NewApp() returned nil logger")
	}

	if len(deps.Config.MasterKey) != 32 {
		t.Fatalf("master key length = %d, want 32", len(deps.Config.MasterKey))
	}

	for _, name := range []string{
		"users",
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
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Errorf("collection %q is missing after NewApp(): %v", name, err)
		}
	}

	// Serving runs OnServe, which runs the startup key gate.
	scenario := pbtests.ApiScenario{
		Method:                http.MethodGet,
		URL:                   "/api/health",
		ExpectedStatus:        http.StatusOK,
		ExpectedContent:       []string{`"code":200`},
		TestAppFactory:        func(testing.TB) *pbtests.TestApp { return app },
		DisableTestAppCleanup: true,
	}
	scenario.Test(t)

	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("find system_settings record: %v", err)
	}

	if settings.GetString("key_sentinel") == "" {
		t.Fatal("key_sentinel is empty after the harness app served")
	}

	if got := settings.GetInt("master_key_generation"); got != deps.Config.MasterKeyGeneration {
		t.Fatalf("master_key_generation = %d, want %d", got, deps.Config.MasterKeyGeneration)
	}
}
