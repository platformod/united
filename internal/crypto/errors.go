// SPDX-License-Identifier: MPL-2.0

package crypto

import "errors"

var (
	// ErrInvalidKey marks a key that is not exactly 32 bytes or characters.
	ErrInvalidKey = errors.New("invalid key")
	// ErrInvalidCiphertext marks ciphertext that is malformed or too short.
	ErrInvalidCiphertext = errors.New("invalid ciphertext")
	// ErrEncrypt marks a failure while encrypting.
	ErrEncrypt = errors.New("encryption failed")
	// ErrDecrypt marks a failure while decrypting.
	ErrDecrypt = errors.New("decryption failed")
	// ErrSentinelMismatch marks a sentinel that does not decrypt to the
	// expected plaintext.
	ErrSentinelMismatch = errors.New("master key sentinel mismatch")
)
