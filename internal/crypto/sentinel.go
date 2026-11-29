// SPDX-License-Identifier: MPL-2.0

package crypto

import (
	"crypto/subtle"

	"github.com/platformod/united/internal/apperr"
	"github.com/pocketbase/pocketbase/tools/security"
)

// sentinelPlaintext is a fixed, non-secret value stored encrypted with the
// master key. It proves that a configured master key can still decrypt data
// protected by an earlier one. The version marker keeps a future format
// change distinguishable from a wrong key.
const sentinelPlaintext = "united/master-key-sentinel/v1"

// NewSentinel returns ciphertext of the sentinel plaintext under the master
// key. It rejects a key that is not exactly 32 bytes.
func NewSentinel(key []byte) (string, error) {
	const op = "crypto.NewSentinel"

	if err := checkKeyLen(key, op); err != nil {
		return "", err
	}

	sentinel, err := security.Encrypt([]byte(sentinelPlaintext), string(key))
	if err != nil {
		return "", apperr.New(apperr.ClassCrypto, op, err)
	}

	return sentinel, nil
}

// CheckSentinel verifies that sentinel decrypts under key to the expected
// plaintext. A wrong key, a malformed sentinel, and a mismatched plaintext all
// return a ClassCrypto error without exposing the key or the plaintext.
func CheckSentinel(key []byte, sentinel string) error {
	const op = "crypto.CheckSentinel"

	if err := checkKeyLen(key, op); err != nil {
		return err
	}

	plaintext, err := decrypt(sentinel, string(key), op)
	if err != nil {
		return err
	}

	if subtle.ConstantTimeCompare(plaintext, []byte(sentinelPlaintext)) != 1 {
		return apperr.NewSafe(apperr.ClassCrypto, op, "master key sentinel does not match")
	}

	return nil
}
