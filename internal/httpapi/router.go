// SPDX-License-Identifier: MPL-2.0

// Package httpapi serves United's custom Terraform state routes. It is part of
// the adapter layer and may import the PocketBase framework.
package httpapi

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// CredentialVerifier authenticates a Terraform Basic Auth credential.
type CredentialVerifier interface {
	VerifyCredential(ctx context.Context, username, password string) (store.Credential, error)
}

// StateStore reads, publishes, and tombstones encrypted state versions.
type StateStore interface {
	ReadState(ctx context.Context, groupID, name string) ([]byte, store.Version, error)
	ReadVersion(ctx context.Context, groupID, name, versionID string) ([]byte, store.Version, error)
	Publish(
		ctx context.Context,
		groupID, name string,
		body []byte,
		lockID string,
		actor store.Actor,
	) (store.Version, error)
	Tombstone(ctx context.Context, groupID, name, lockID string, actor store.Actor) error
}

// AccessStore authorizes a user to read a group's state history.
type AccessStore interface {
	AuthorizeOwner(ctx context.Context, groupID, userID string) error
}

// LockStore acquires and releases state lock leases. It is declared now and
// wired for requests in Task 2.4.
type LockStore interface {
	AcquireLock(
		ctx context.Context,
		groupID, name string,
		req state.LockRequest,
		actor store.Actor,
	) (state.LockOutcome, *state.Lease, error)
	ReleaseLock(ctx context.Context, groupID, name, id string, actor store.Actor) (state.LockOutcome, error)
}

// Deps carries the dependencies the state routes need.
type Deps struct {
	// App is used only by New to build a standalone router for tests. Register
	// binds the routes to PocketBase's own router and ignores it.
	App core.App

	Verifier CredentialVerifier
	States   StateStore
	Locks    LockStore
	Access   AccessStore
	Clock    state.Clock
	Logger   *slog.Logger
	Config   *config.Config
}

// Register binds the state and owner download routes to the serve event's
// router. PocketBase's serve chain calls se.Next() after Register returns.
func Register(e *core.ServeEvent, deps Deps) {
	registerRoutes(e.Router.Group("/state"), deps)
	registerDownloadRoutes(e.Router.Group("/download"), deps)
}

// New builds a standalone http.Handler that binds the same state routes.
func New(deps Deps) http.Handler {
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		event := &core.RequestEvent{}
		event.Response = w
		event.Request = req
		event.App = deps.App

		return event, nil
	})

	registerRoutes(r.Group("/state"), deps)

	mux, err := r.BuildMux()
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		})
	}

	return mux
}

// registerRoutes binds middleware and handlers to the state route group. Both
// Register and New use it so the two entry points cannot drift apart.
func registerRoutes(group *router.RouterGroup[*core.RequestEvent], deps Deps) {
	// OPTIONS must reach the fallback so it returns 405 with Allow instead of
	// PocketBase's CORS 204.
	group.Unbind(apis.DefaultCorsMiddlewareId)

	// Exclude PocketBase's 32 MiB framework body limit, then bind the state
	// limit under a distinct id. The distinct id matters: Unbind excludes every
	// middleware with the framework id, so a same-id group handler would also be
	// removed. The group limit is the only body limit on these routes.
	group.Unbind(apis.DefaultBodyLimitMiddlewareId)
	group.Bind(stateBodyLimitMiddleware(stateBodyLimit(deps.Config)))

	group.Bind(lockIDMiddleware())
	group.Bind(authMiddleware(deps))

	group.GET("/{group}/{name}", readStateHandler(deps))
	publish := publishStateHandler(deps)
	group.POST("/{group}/{name}", publish)
	group.PUT("/{group}/{name}", publish)
	group.DELETE("/{group}/{name}", deleteStateHandler(deps))
	group.Route(lockMethod, "/{group}/{name}", lockHandler(deps))
	group.Route(unlockMethod, "/{group}/{name}", unlockHandler(deps))

	// HEAD and unknown methods need no credential to report the method contract.
	head := group.HEAD("/{group}/{name}", methodNotAllowed)
	head.Unbind(authMiddlewareID)

	fallback := group.Any("/{group}/{name}", methodNotAllowed)
	fallback.Unbind(authMiddlewareID)
}

// allowedStateMethods is the Terraform HTTP backend method contract. Every
// method in the list is served; HEAD and OPTIONS are not.
const allowedStateMethods = "GET, POST, PUT, DELETE, LOCK, UNLOCK"

// methodNotAllowed reports a method that the state route does not serve.
func methodNotAllowed(e *core.RequestEvent) error {
	e.Response.Header().Set("Allow", allowedStateMethods)

	return apis.NewApiError(http.StatusMethodNotAllowed, "", nil)
}

// stateBodyOverhead is the request overhead granted on top of the base64 state
// size: multipart boundaries, headers, and form fields.
const stateBodyOverhead = 64 << 10

// stateBodyLimitMiddlewareID names the group's body limit so it is distinct
// from PocketBase's framework default and survives the group's Unbind.
const stateBodyLimitMiddlewareID = "unitedStateBodyLimit"

// stateBodyLimitMiddleware binds the state body limit under a group-specific
// id, keeping the framework's priority and behavior.
func stateBodyLimitMiddleware(limit int64) *hook.Handler[*core.RequestEvent] {
	handler := apis.BodyLimit(limit)
	handler.Id = stateBodyLimitMiddlewareID

	return handler
}

// stateBodyLimit is the base64 size of the largest accepted state plus request
// overhead. It replaces PocketBase's 32 MiB default on this group.
func stateBodyLimit(cfg *config.Config) int64 {
	if cfg == nil {
		return apis.DefaultMaxBodySize
	}

	return int64(base64.StdEncoding.EncodedLen(int(cfg.MaxStateSize))) + stateBodyOverhead
}
