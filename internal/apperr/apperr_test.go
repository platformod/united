// SPDX-License-Identifier: MPL-2.0

package apperr_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/platformod/united/internal/apperr"
)

func TestHTTPStatus(t *testing.T) {
	tests := []struct {
		class apperr.Class
		want  int
	}{
		{apperr.ClassValidation, 400},
		{apperr.ClassNotFound, 404},
		{apperr.ClassConflict, 409},
		{apperr.ClassGone, 410},
		{apperr.ClassUnauthorized, 401},
		{apperr.ClassForbidden, 403},
		{apperr.ClassStorage, 503},
		{apperr.ClassDatabase, 503},
		{apperr.ClassCrypto, 500},
		{apperr.ClassInternal, 500},
		{apperr.Class("unknown_class"), 500},
	}

	for _, tt := range tests {
		t.Run(string(tt.class), func(t *testing.T) {
			if got := apperr.HTTPStatus(tt.class); got != tt.want {
				t.Errorf("HTTPStatus(%q) = %d, want %d", tt.class, got, tt.want)
			}
		})
	}
}

func TestClassOf(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		err := apperr.New(apperr.ClassConflict, "state.Write", errors.New("locked"))
		if got := apperr.ClassOf(err); got != apperr.ClassConflict {
			t.Errorf("ClassOf(direct) = %q, want %q", got, apperr.ClassConflict)
		}
	})

	t.Run("wrapped", func(t *testing.T) {
		err := fmt.Errorf("wrap: %w", apperr.New(apperr.ClassNotFound, "state.Read", errors.New("missing")))
		if got := apperr.ClassOf(err); got != apperr.ClassNotFound {
			t.Errorf("ClassOf(wrapped) = %q, want %q", got, apperr.ClassNotFound)
		}
	})

	t.Run("safe", func(t *testing.T) {
		err := apperr.NewSafe(apperr.ClassValidation, "state.Write", "invalid group name")
		if got := apperr.ClassOf(err); got != apperr.ClassValidation {
			t.Errorf("ClassOf(safe) = %q, want %q", got, apperr.ClassValidation)
		}
	})

	t.Run("nil", func(t *testing.T) {
		if got := apperr.ClassOf(nil); got != apperr.ClassInternal {
			t.Errorf("ClassOf(nil) = %q, want %q", got, apperr.ClassInternal)
		}
	})

	t.Run("plain error", func(t *testing.T) {
		if got := apperr.ClassOf(errors.New("plain")); got != apperr.ClassInternal {
			t.Errorf("ClassOf(plain) = %q, want %q", got, apperr.ClassInternal)
		}
	})

	t.Run("typed nil", func(t *testing.T) {
		var err error = (*apperr.Error)(nil)
		if got := apperr.ClassOf(err); got != apperr.ClassInternal {
			t.Errorf("ClassOf(typed nil) = %q, want %q", got, apperr.ClassInternal)
		}
	})
}

func TestSafeMessage(t *testing.T) {
	t.Run("safe error exposes its message", testSafeErrorExposesMessage)
	t.Run("unsafe error exposes only the class", testUnsafeErrorExposesOnlyClass)
	t.Run("wrapped unsafe error stays redacted", testWrappedUnsafeErrorStaysRedacted)
}

func testSafeErrorExposesMessage(t *testing.T) {
	t.Helper()

	const msg = "invalid group name"

	err := apperr.NewSafe(apperr.ClassValidation, "state.Write", msg)
	if got := err.SafeMessage(); got != msg {
		t.Errorf("SafeMessage() = %q, want %q", got, msg)
	}

	if !strings.Contains(err.Error(), msg) {
		t.Errorf("Error() = %q, want it to contain %q", err.Error(), msg)
	}

	if !err.Safe {
		t.Error("Safe = false, want true for NewSafe")
	}
}

func testUnsafeErrorExposesOnlyClass(t *testing.T) {
	t.Helper()

	const secret = "s3-secret-access-key-do-not-leak"

	underlying := errors.New(secret)
	err := apperr.New(apperr.ClassStorage, "store.Put", underlying)

	if err.Safe {
		t.Error("Safe = true, want false for New")
	}

	if got := err.Error(); got != string(apperr.ClassStorage) {
		t.Errorf("Error() = %q, want only the class label %q", got, apperr.ClassStorage)
	}

	if strings.Contains(err.Error(), secret) {
		t.Errorf("Error() = %q, must not contain the underlying error text", err.Error())
	}

	if got := err.SafeMessage(); got != string(apperr.ClassStorage) {
		t.Errorf("SafeMessage() = %q, want the class label %q", got, apperr.ClassStorage)
	}

	if strings.Contains(err.SafeMessage(), secret) {
		t.Errorf("SafeMessage() = %q, must not contain the underlying error text", err.SafeMessage())
	}

	if !errors.Is(errors.Unwrap(err), underlying) {
		t.Error("Unwrap() did not return the underlying error")
	}
}

func testWrappedUnsafeErrorStaysRedacted(t *testing.T) {
	t.Helper()

	const secret = "s3-secret-access-key-do-not-leak"

	err := fmt.Errorf("wrap: %w", apperr.New(apperr.ClassDatabase, "db.Query", errors.New(secret)))
	if got := err.Error(); strings.Contains(got, secret) {
		t.Errorf("wrapped Error() = %q, must not contain the underlying error text", got)
	}
}
