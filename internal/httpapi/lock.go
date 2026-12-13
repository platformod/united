// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

const (
	// lockMethod is Terraform's lock method, which the standard library does
	// not name.
	lockMethod = "LOCK"
	// unlockMethod is Terraform's unlock method.
	unlockMethod = "UNLOCK"
	// lockRequestBodyLimit caps a LOCK or UNLOCK body. Terraform's lock body is
	// tiny; the schema stores at most 1 MiB, so anything larger is rejected
	// here instead of reaching the store.
	lockRequestBodyLimit = 1 << 20
)

// lockHandler acquires the state lock. A malformed request is a 400, a live
// lease held by another ID is a 423 with the exact stored payload, and a
// tombstoned or purged state is a 410.
func lockHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		if err := requireJSONContentType(e); err != nil {
			return err
		}

		body, err := readLockBody(e)
		if err != nil {
			return err
		}

		req, err := parseLockRequest(body)
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		name, err := state.NormalizeName(e.Request.PathValue("name"))
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		outcome, lease, err := deps.Locks.AcquireLock(
			e.Request.Context(),
			credential.GroupID,
			name,
			req,
			terraformActor(e, credential),
		)
		if err != nil {
			return mapLockError(err)
		}

		return writeLockOutcome(e, outcome, lease)
	}
}

// writeLockOutcome maps an acquire outcome to its response. A contended lock
// writes the stored payload directly rather than through an ApiError.
func writeLockOutcome(e *core.RequestEvent, outcome state.LockOutcome, lease *state.Lease) error {
	switch outcome {
	case state.LockAcquired, state.LockIdempotent:
		e.Response.WriteHeader(http.StatusOK)

		return nil
	case state.LockContended:
		return writeLockConflict(e, lease)
	case state.LockGone:
		return apis.NewApiError(http.StatusGone, "", nil)
	default:
		return apis.NewBadRequestError("", nil)
	}
}

// unlockHandler releases the state lock. It reads only the body ID; a missing
// state or lease is a success, and a live lease owned by another ID is a 409
// that never echoes the stored payload.
func unlockHandler(deps Deps) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		credential, ok := credentialFromEvent(e)
		if !ok {
			return apis.NewUnauthorizedError("", nil)
		}

		body, err := readLockBody(e)
		if err != nil {
			return err
		}

		lockID, err := parseUnlockID(body)
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		name, err := state.NormalizeName(e.Request.PathValue("name"))
		if err != nil {
			return apis.NewBadRequestError("", nil)
		}

		outcome, err := deps.Locks.ReleaseLock(
			e.Request.Context(),
			credential.GroupID,
			name,
			lockID,
			terraformActor(e, credential),
		)
		if err != nil {
			return mapLockError(err)
		}

		switch outcome {
		case state.LockReleased, state.LockNotFound:
			e.Response.WriteHeader(http.StatusOK)

			return nil
		case state.LockMismatched:
			return apis.NewApiError(http.StatusConflict, "", nil)
		default:
			return apis.NewBadRequestError("", nil)
		}
	}
}

// lockPayload is the LOCK body shape shared with Terraform's lock info. Fields
// other than ID, Operation, Version, and Created may be empty.
type lockPayload struct {
	ID        string `json:"ID"`
	Operation string `json:"Operation"`
	Version   string `json:"Version"`
	Created   string `json:"Created"`
	Info      string `json:"Info"`
	Path      string `json:"Path"`
	Who       string `json:"Who"`
}

// parseLockRequest validates Terraform's LOCK body. Raw keeps the exact request
// bytes so a contended repeat can return them unchanged.
func parseLockRequest(body []byte) (state.LockRequest, error) {
	var payload lockPayload

	if err := json.Unmarshal(body, &payload); err != nil {
		return state.LockRequest{}, fmt.Errorf("httpapi: decode lock body: %w", err)
	}

	if payload.ID == "" || payload.Operation == "" || payload.Version == "" || payload.Created == "" {
		return state.LockRequest{}, errors.New("httpapi: lock body is missing a required field")
	}

	if _, err := time.Parse(time.RFC3339Nano, payload.Created); err != nil {
		return state.LockRequest{}, fmt.Errorf("httpapi: parse lock created: %w", err)
	}

	return state.LockRequest{
		ID:        payload.ID,
		Operation: payload.Operation,
		Version:   payload.Version,
		Created:   payload.Created,
		Info:      payload.Info,
		Path:      payload.Path,
		Who:       payload.Who,
		Raw:       string(body),
	}, nil
}

// unlockPayload is the UNLOCK body. Terraform sends the full lock info, but
// only ID decides the release.
type unlockPayload struct {
	ID string `json:"ID"`
}

// parseUnlockID returns the non-empty ID from an UNLOCK body.
func parseUnlockID(body []byte) (string, error) {
	var payload unlockPayload

	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("httpapi: decode unlock body: %w", err)
	}

	if payload.ID == "" {
		return "", errors.New("httpapi: unlock body has no ID")
	}

	return payload.ID, nil
}

// requireJSONContentType enforces the LOCK content type, allowing parameters
// such as a charset.
func requireJSONContentType(e *core.RequestEvent) error {
	raw := e.Request.Header.Get("Content-Type")
	if raw == "" {
		return apis.NewBadRequestError("", nil)
	}

	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || mediaType != "application/json" {
		return apis.NewBadRequestError("", nil)
	}

	return nil
}

// readLockBody reads at most one byte past the lock body limit, rejects an
// oversized body with 413, and verifies an optional Content-MD5 header.
func readLockBody(e *core.RequestEvent) ([]byte, error) {
	if e.Request.ContentLength > lockRequestBodyLimit {
		return nil, apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
	}

	body, err := io.ReadAll(io.LimitReader(e.Request.Body, lockRequestBodyLimit+1))
	if err != nil {
		if errors.Is(err, apis.ErrRequestEntityTooLarge) {
			return nil, apis.NewApiError(http.StatusRequestEntityTooLarge, "", nil)
		}

		return nil, apis.NewBadRequestError("", nil)
	}

	if int64(len(body)) > lockRequestBodyLimit {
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

// writeLockConflict writes the stored lock payload directly so the activity
// logger never persists it through an ApiError payload.
func writeLockConflict(e *core.RequestEvent, lease *state.Lease) error {
	payload := ""
	if lease != nil {
		payload = lease.Payload
	}

	e.Response.Header().Set("Content-Type", "application/json")
	e.Response.WriteHeader(http.StatusLocked)

	if _, err := e.Response.Write([]byte(payload)); err != nil {
		return fmt.Errorf("httpapi: write lock conflict: %w", err)
	}

	return nil
}

// terraformActor builds the audit actor for a state request.
func terraformActor(e *core.RequestEvent, credential store.Credential) store.Actor {
	return store.Actor{
		Type:      "terraform_credential",
		ID:        credential.ID,
		RequestID: e.Request.Header.Get("X-Request-ID"),
	}
}

// mapLockError maps lock-store failures to API errors. An invalid name is a
// 400; every other sentinel keeps its documented status.
func mapLockError(err error) error {
	if errors.Is(err, state.ErrInvalidName) {
		return apis.NewBadRequestError("", nil)
	}

	return mapStateError(err)
}
