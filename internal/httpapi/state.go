// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"crypto/md5" //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	"encoding/base64"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

// readStateHandler serves the current state as exact decrypted bytes.
func readStateHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		body, _, err := deps.States.ReadState(
			e.Request.Context(),
			credential.GroupID,
			e.Request.PathValue("name"),
		)
		if err != nil {
			return mapStateError(err)
		}

		digest := md5.Sum(body) //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
		e.Response.Header().Set("Content-MD5", base64.StdEncoding.EncodeToString(digest[:]))

		return e.Blob(http.StatusOK, "application/json", body)
	}
}
