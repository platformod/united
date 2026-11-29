// SPDX-License-Identifier: MPL-2.0

// Package state holds United's pure state-domain rules for names, lifecycle
// transitions, retention, and locks.
//
// It is part of the PocketBase-free domain core: it imports only the standard
// library and the domain's apperr package, and it never reads the clock or
// touches storage. Callers pass the current time so tests and handlers can
// control it.
package state

import (
	"regexp"
	"strings"

	"github.com/platformod/united/internal/apperr"
)

// namePattern matches a normalized state name: lowercase ASCII letters,
// digits, dots, underscores, and hyphens, starting with a letter or digit and
// at most 255 characters long.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,254}$`)

// NormalizeName lowercases s and validates it as a state name. It returns the
// normalized name, or a validation error when s cannot name a state.
func NormalizeName(s string) (string, error) {
	name := strings.ToLower(s)

	if !namePattern.MatchString(name) {
		return "", apperr.NewSafe(apperr.ClassValidation, "state.NormalizeName", "invalid state name")
	}

	return name, nil
}
