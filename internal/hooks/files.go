// SPDX-License-Identifier: MPL-2.0

// Package hooks binds United's PocketBase hook handlers. It is part of the
// adapter layer and may import the PocketBase framework.
package hooks

import (
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

// denyDirectFileDownloadID names the terminal file download guard so a later
// registration replaces it instead of stacking another handler.
const denyDirectFileDownloadID = "unitedDenyDirectFileDownload"

// Register binds United's hook handlers to app. The serve command calls it
// inside OnServe before the chain continues.
func Register(app core.App, st *store.Store) {
	registerRecordHooks(app)
	// The owner state administration binds at Priority -1 (see
	// registerStatesAdminHooks) so it runs before the 2.7 rejection; binding
	// order alone would not, because equal-priority handlers run first-bound
	// first.
	registerStatesAdminHooks(app, st)
	registerEnrichHooks(app)
	registerGroupHooks(app, st)
	registerGroupLifecycleHooks(app, st)
	registerMembershipHooks(app, st)
	registerCredentialHooks(app, st)

	app.OnFileDownloadRequest().Bind(&hook.Handler[*core.FileDownloadRequestEvent]{
		Id: denyDirectFileDownloadID,
		Func: func(*core.FileDownloadRequestEvent) error {
			// Deliberate replacement of the framework action: state bytes leave
			// only through /state and /download. Never call e.Next(), otherwise
			// a later handler could still serve the file.
			return apis.NewForbiddenError("", nil)
		},
	})
}
