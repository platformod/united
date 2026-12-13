// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"net/http"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"

	"github.com/platformod/united/internal/config"
)

// TestRegisterRoutesBindsDistinctStateBodyLimit pins the middleware identity.
// The group must not reuse PocketBase's body-limit id, because the group's
// Unbind excludes every middleware that carries it.
func TestRegisterRoutesBindsDistinctStateBodyLimit(t *testing.T) {
	r := router.NewRouter(func(http.ResponseWriter, *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		return &core.RequestEvent{}, nil
	})

	group := r.Group("/state")
	registerRoutes(group, Deps{Config: &config.Config{MaxStateSize: 10 << 20}})

	limits := 0

	for _, middleware := range group.Middlewares {
		if middleware.Id == apis.DefaultBodyLimitMiddlewareId {
			t.Error("state group still binds PocketBase's default body limit id")
		}

		if middleware.Id == stateBodyLimitMiddlewareID {
			limits++

			if middleware.Priority != apis.DefaultBodyLimitMiddlewarePriority {
				t.Errorf(
					"state body limit priority = %d, want %d",
					middleware.Priority,
					apis.DefaultBodyLimitMiddlewarePriority,
				)
			}
		}
	}

	if limits != 1 {
		t.Fatalf("state body limit middleware count = %d, want 1", limits)
	}
}
