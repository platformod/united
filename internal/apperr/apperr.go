// SPDX-License-Identifier: MPL-2.0

// Package apperr defines United's closed set of error classes and carries
// errors across the domain core without leaking sensitive detail.
//
// It is part of the PocketBase-free domain core and imports only the standard
// library. Every error is either safe, meaning its message may be shown to a
// client, or unsafe, meaning it exposes nothing beyond its class label.
package apperr

import "errors"

// Class is a closed error category. Callers switch on the class to choose an
// HTTP status or a retry policy; they do not inspect messages.
type Class string

const (
	// ClassValidation marks a request that is malformed or violates a rule.
	ClassValidation Class = "validation"
	// ClassNotFound marks a missing object.
	ClassNotFound Class = "not_found"
	// ClassConflict marks a state conflict, such as an object that already
	// exists or a lock held by another actor.
	ClassConflict Class = "conflict"
	// ClassGone marks an object that existed but has been purged.
	ClassGone Class = "gone"
	// ClassUnauthorized marks a missing or invalid credential.
	ClassUnauthorized Class = "unauthorized"
	// ClassForbidden marks a valid credential without permission.
	ClassForbidden Class = "forbidden"
	// ClassStorage marks a storage-layer failure.
	ClassStorage Class = "storage"
	// ClassDatabase marks a database-layer failure.
	ClassDatabase Class = "database"
	// ClassCrypto marks an encryption or decryption failure.
	ClassCrypto Class = "crypto"
	// ClassInternal marks an unexpected failure with no better class.
	ClassInternal Class = "internal"
)

// Error is a classified error. Op names the operation that failed and is never
// sensitive. Msg may be shown to a client only when Safe is true. Err is the
// underlying cause and is never shown to a client.
type Error struct {
	Class Class
	Op    string
	Msg   string
	Err   error
	Safe  bool
}

// New returns an unsafe error. Its text exposes only the class label, so the
// underlying error cannot leak through logs that reach a client or an operator
// outside the trust boundary.
func New(class Class, op string, err error) *Error {
	return &Error{Class: class, Op: op, Err: err}
}

// NewSafe returns a safe error with a message that may be shown to a client.
// The caller is responsible for keeping msg free of secrets, request bodies,
// state documents, credentials, lock IDs, and key material.
func NewSafe(class Class, op, msg string) *Error {
	return &Error{Class: class, Op: op, Msg: msg, Safe: true}
}

// Error implements error. A safe error renders its safe message; an unsafe
// error renders only its class label and never the underlying error text.
func (e *Error) Error() string {
	if e.Safe {
		if e.Op != "" {
			return e.Op + ": " + e.Msg
		}

		return e.Msg
	}

	return string(e.Class)
}

// Unwrap returns the underlying cause for errors.Is and errors.As.
func (e *Error) Unwrap() error {
	return e.Err
}

// SafeMessage returns text that may be shown to a client. For a safe error it
// is Msg; for an unsafe error it is only the non-sensitive class label.
func (e *Error) SafeMessage() string {
	if e.Safe {
		return e.Msg
	}

	return string(e.Class)
}

// HTTPStatus maps a class to the HTTP status that represents it. Unknown
// classes are internal failures and map to 500.
//
//nolint:cyclop,mnd // The mapping is a flat, readable table; splitting it would obscure it.
func HTTPStatus(class Class) int {
	switch class {
	case ClassValidation:
		return 400
	case ClassNotFound:
		return 404
	case ClassConflict:
		return 409
	case ClassGone:
		return 410
	case ClassUnauthorized:
		return 401
	case ClassForbidden:
		return 403
	case ClassStorage:
		return 503
	case ClassDatabase:
		return 503
	case ClassCrypto:
		return 500
	case ClassInternal:
		return 500
	default:
		return 500
	}
}

// ClassOf returns the class of the first *Error in err's chain. It returns
// ClassInternal when err is nil or contains no classified error, which is the
// safe default: unclassified failures are treated as unexpected and never as
// something a client caused.
func ClassOf(err error) Class {
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e.Class
	}

	return ClassInternal
}
