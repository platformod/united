// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"errors"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

const (
	// authMiddlewareID lets the method-less routes skip authentication.
	authMiddlewareID = "unitedStateBasicAuth"
	// lockIDMiddlewareID is the query-stripping middleware.
	lockIDMiddlewareID = "unitedStateLockID"
	// credentialContextKey holds the authenticated credential for handlers.
	credentialContextKey = "united.state.credential"
	// lockIDContextKey holds the Terraform lock ID for later write handlers.
	lockIDContextKey = "united.state.lockID"
	// groupStatusActive is the only group status allowed to use state routes.
	groupStatusActive = "active"
	// authRealm is the Basic Auth challenge value.
	authRealm = `Basic realm="united"`
)

// lockIDMiddleware copies ?ID= into the request event and clears the query
// string. It runs before the body limit so a rejected request never logs a lock
// ID through PocketBase's activity logger, which reads the URL after the chain.
func lockIDMiddleware() *hook.Handler[*core.RequestEvent] {
	return &hook.Handler[*core.RequestEvent]{
		Id:       lockIDMiddlewareID,
		Priority: apis.DefaultBodyLimitMiddlewarePriority - 1,
		Func: func(e *core.RequestEvent) error {
			if id := e.Request.URL.Query().Get("ID"); id != "" {
				e.Set(lockIDContextKey, id)
			}

			e.Request.URL.RawQuery = ""

			return e.Next()
		},
	}
}

// authMiddleware authenticates the route-bound Terraform credential.
func authMiddleware(deps Deps) *hook.Handler[*core.RequestEvent] {
	return &hook.Handler[*core.RequestEvent]{
		Id: authMiddlewareID,
		Func: func(e *core.RequestEvent) error {
			return authenticate(e, deps)
		},
	}
}

// authenticate enforces Basic Auth, credential validity, route-group binding,
// and group access status. Every authentication failure is a 401; 403 is
// reserved for a valid credential whose group is suspended or pending
// retirement.
func authenticate(e *core.RequestEvent, deps Deps) error {
	username, password, ok := e.Request.BasicAuth()
	if !ok {
		return unauthorized(e)
	}

	credential, err := deps.Verifier.VerifyCredential(e.Request.Context(), username, password)
	if err != nil {
		if errors.Is(err, store.ErrInvalidCredential) {
			return unauthorized(e)
		}

		return apis.NewInternalServerError("", err)
	}

	// The route group segment is the group record ID. A credential for another
	// group is an authentication failure, never a state lookup failure.
	if credential.GroupID != e.Request.PathValue("group") {
		return unauthorized(e)
	}

	if credential.GroupStatus != groupStatusActive {
		return apis.NewForbiddenError("", nil)
	}

	e.Set(credentialContextKey, credential)

	return e.Next()
}

// unauthorized returns a 401 with the Basic Auth challenge.
func unauthorized(e *core.RequestEvent) error {
	e.Response.Header().Set("WWW-Authenticate", authRealm)

	return apis.NewUnauthorizedError("", nil)
}

// credentialFromEvent returns the credential stored by authenticate.
func credentialFromEvent(e *core.RequestEvent) (store.Credential, bool) {
	credential, ok := e.Get(credentialContextKey).(store.Credential)

	return credential, ok
}
