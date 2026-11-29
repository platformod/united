// SPDX-License-Identifier: MPL-2.0

// Package crypto protects United's group data keys and state documents.
//
// It is part of the PocketBase-free domain core. The single exception is
// github.com/pocketbase/pocketbase/tools/security, which holds the
// sanctioned AES-256-GCM cipher and random generator (ADR 0002).
//
// Keys are exactly 32 bytes. The group data key is 32 alphanumeric
// characters used directly as the AES-256 key; it is never base64-decoded.
package crypto

import (
	"encoding/base64"

	"github.com/platformod/united/internal/apperr"
)

// keyLen is the required AES-256 key length in bytes or characters.
const keyLen = 32

// ParseMasterKey decodes a standard-base64 master key and requires exactly 32
// decoded bytes. The returned slice is a copy. Errors never expose the input.
func ParseMasterKey(s string) ([]byte, error) {
	const op = "crypto.ParseMasterKey"

	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, apperr.New(apperr.ClassCrypto, op, err)
	}

	if len(decoded) != keyLen {
		return nil, apperr.NewSafe(
			apperr.ClassCrypto,
			op,
			"master key must decode to exactly 32 bytes",
		)
	}

	key := make([]byte, keyLen)
	copy(key, decoded)

	return key, nil
}

// checkKeyLen rejects a key that is not exactly 32 bytes. security.Encrypt
// would otherwise silently use AES-128 or AES-192.
func checkKeyLen(key []byte, op string) error {
	if len(key) != keyLen {
		return apperr.NewSafe(apperr.ClassCrypto, op, "key must be exactly 32 bytes")
	}

	return nil
}
