// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"bytes"
	"crypto/md5" //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	"encoding/base64"
	"errors"
	"io"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// readStateHandler serves the current state as exact decrypted bytes.
func readStateHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		name, err := state.NormalizeName(e.Request.PathValue("name"))
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		body, _, err := deps.States.ReadState(
			e.Request.Context(),
			credential.GroupID,
			name,
		)
		if err != nil {
			return mapStateError(err)
		}

		digest := md5.Sum(body) //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
		e.Response.Header().Set("Content-MD5", base64.StdEncoding.EncodeToString(digest[:]))

		return e.Blob(http.StatusOK, "application/json", body)
	}
}

// publishStateHandler publishes the request body as the named state's new
// current version. POST and PUT share it because the Terraform backend treats
// them identically. Success is 200 with an empty body.
func publishStateHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		maxSize := apis.DefaultMaxBodySize
		if deps.Config != nil {
			maxSize = deps.Config.MaxStateSize
		}

		body, err := readStateBody(e, maxSize)
		if err != nil {
			return err
		}

		name, err := state.NormalizeName(e.Request.PathValue("name"))
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		lockID, _ := e.Get(lockIDContextKey).(string)

		_, err = deps.States.Publish(
			e.Request.Context(),
			credential.GroupID,
			name,
			body,
			lockID,
			store.Actor{
				Type:      "terraform_credential",
				ID:        credential.ID,
				RequestID: e.Request.Header.Get("X-Request-ID"),
			},
		)
		if err != nil {
			return mapStateError(err)
		}

		e.Response.WriteHeader(http.StatusOK)

		return nil
	}
}

// deleteStateHandler tombstones the named state. A live lease requires the
// exact ?ID= presented by the caller; a stale ID without a live lease succeeds.
// Deleting an absent, tombstoned, or purged state is a 200 no-op.
func deleteStateHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		name, err := state.NormalizeName(e.Request.PathValue("name"))
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		lockID, _ := e.Get(lockIDContextKey).(string)

		if err := deps.States.Tombstone(
			e.Request.Context(),
			credential.GroupID,
			name,
			lockID,
			terraformActor(e, credential),
		); err != nil {
			return mapStateError(err)
		}

		e.Response.WriteHeader(http.StatusOK)

		return nil
	}
}

// readStateBody enforces the plaintext size cap and the Terraform Content-MD5
// contract before the store sees any bytes.
//
// A declared Content-Length above the cap is rejected without reading. A body
// that crosses the cap is rejected after reading at most one byte past it. A
// declared length that differs from the received length, a malformed
// Content-MD5, or a digest mismatch is a 400.
func readStateBody(e *core.RequestEvent, maxSize int64) ([]byte, error) {
	if maxSize <= 0 {
		maxSize = apis.DefaultMaxBodySize
	}

	if e.Request.ContentLength > maxSize {
		return nil, apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
	}

	body, err := io.ReadAll(io.LimitReader(e.Request.Body, maxSize+1))
	if err != nil {
		if errors.Is(err, apis.ErrRequestEntityTooLarge) {
			return nil, apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
		}

		return nil, apis.NewBadRequestError("", nil)
	}

	if int64(len(body)) > maxSize {
		return nil, apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
	}

	if len(body) == 0 {
		return nil, apis.NewBadRequestError("", nil)
	}

	if e.Request.ContentLength >= 0 && e.Request.ContentLength != int64(len(body)) {
		return nil, apis.NewBadRequestError("", nil)
	}

	if err := verifyContentMD5(e.Request.Header.Get("Content-MD5"), body); err != nil {
		return nil, err
	}

	return body, nil
}

// verifyContentMD5 compares the optional Content-MD5 header to the body digest.
// An absent header is allowed; a malformed or mismatched one is a 400.
func verifyContentMD5(header string, body []byte) error {
	if header == "" {
		return nil
	}

	expected, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return apis.NewBadRequestError("", nil)
	}

	digest := md5.Sum(body) //nolint:gosec // Content-MD5 is required by the Terraform HTTP backend contract.
	if !bytes.Equal(expected, digest[:]) {
		return apis.NewBadRequestError("", nil)
	}

	return nil
}
