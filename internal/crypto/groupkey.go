// SPDX-License-Identifier: MPL-2.0

package crypto

import (
	"github.com/platformod/united/internal/apperr"
	"github.com/pocketbase/pocketbase/tools/security"
)

// groupKeyLen is the length in characters of a group data key. It doubles as
// the AES-256 key length because the string is used directly as the key.
const groupKeyLen = 32

// NewGroupKey returns a new random 32-character alphanumeric group data key.
func NewGroupKey() (string, error) {
	return security.RandomString(groupKeyLen), nil
}

// WrapGroupKey encrypts a group data key with the master key. Both the group
// key and the master key must be exactly 32 bytes.
func WrapGroupKey(groupKey string, master []byte) (string, error) {
	const op = "crypto.WrapGroupKey"

	if err := checkGroupKeyLen(groupKey, op); err != nil {
		return "", err
	}

	if err := checkKeyLen(master, op); err != nil {
		return "", err
	}

	wrapped, err := security.Encrypt([]byte(groupKey), string(master))
	if err != nil {
		return "", apperr.New(apperr.ClassCrypto, op, err)
	}

	return wrapped, nil
}

// UnwrapGroupKey decrypts a wrapped group data key with the master key. It
// requires the master key to be exactly 32 bytes and the unwrapped plaintext
// to be exactly 32 characters.
func UnwrapGroupKey(wrapped string, master []byte) (string, error) {
	const op = "crypto.UnwrapGroupKey"

	if err := checkKeyLen(master, op); err != nil {
		return "", err
	}

	plaintext, err := decrypt(wrapped, string(master), op)
	if err != nil {
		return "", err
	}

	if len(plaintext) != groupKeyLen {
		return "", apperr.NewSafe(
			apperr.ClassCrypto,
			op,
			"unwrapped group key must be exactly 32 characters",
		)
	}

	return string(plaintext), nil
}

// checkGroupKeyLen rejects a group key that is not exactly 32 characters.
func checkGroupKeyLen(groupKey, op string) error {
	if len(groupKey) != groupKeyLen {
		return apperr.NewSafe(apperr.ClassCrypto, op, "group key must be exactly 32 characters")
	}

	return nil
}
