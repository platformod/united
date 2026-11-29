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
	"unicode/utf8"

	"github.com/platformod/united/internal/apperr"
)

// namePattern matches a normalized state name: lowercase ASCII letters,
// digits, dots, underscores, and hyphens, starting with a letter or digit and
// at most 255 characters long.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,254}$`)

// NormalizeName validates s as a state name and returns it lowercased. It
// returns a validation error when s cannot name a state.
//
// ASCII is checked before lowercasing because Unicode case folding maps some
// non-ASCII code points, such as U+0130 and U+212A, onto ASCII letters.
func NormalizeName(s string) (string, error) {
	if !isASCII(s) {
		return "", invalidNameError()
	}

	name := strings.ToLower(s)

	if !namePattern.MatchString(name) {
		return "", invalidNameError()
	}

	return name, nil
}

// isASCII reports whether every byte in s is an ASCII byte.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func invalidNameError() error {
	return apperr.NewSafe(apperr.ClassValidation, "state.NormalizeName", "invalid state name")
}
