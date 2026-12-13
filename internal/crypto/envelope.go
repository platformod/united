// SPDX-License-Identifier: MPL-2.0

package crypto

import (
	"encoding/base64"
	"fmt"

	"github.com/pocketbase/pocketbase/tools/security"
)

// minCiphertextLen is the smallest possible AES-GCM envelope: a 12-byte
// nonce plus a 16-byte authentication tag. security.Decrypt slices the nonce
// without a length check and panics below this size, so decrypt guards it.
const minCiphertextLen = 12 + 16

// EncryptState encrypts plaintext with the group data key and returns
// standard-base64 ciphertext. The group key must be exactly 32 characters.
// The input slice is not modified.
func EncryptState(plaintext []byte, groupKey string) (string, error) {
	const op = "crypto.EncryptState"

	if err := checkGroupKeyLen(groupKey, op); err != nil {
		return "", err
	}

	ciphertext, err := security.Encrypt(plaintext, groupKey)
	if err != nil {
		return "", fmt.Errorf("%s: %w: state encryption failed", op, ErrEncrypt)
	}

	return ciphertext, nil
}

// DecryptState decrypts standard-base64 ciphertext with the group data key.
// The group key must be exactly 32 characters. A malformed or truncated
// ciphertext returns a ClassCrypto error instead of panicking.
func DecryptState(ciphertext, groupKey string) ([]byte, error) {
	const op = "crypto.DecryptState"

	if err := checkGroupKeyLen(groupKey, op); err != nil {
		return nil, err
	}

	return decrypt(ciphertext, groupKey, op)
}

// decrypt decodes and length-checks ciphertext before calling
// security.Decrypt, which panics on input shorter than its nonce. The op names
// the caller's operation in any returned error.
func decrypt(ciphertext, key, op string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: ciphertext is not valid base64", op, ErrInvalidCiphertext)
	}

	if len(raw) < minCiphertextLen {
		return nil, fmt.Errorf("%s: %w: ciphertext is too short", op, ErrInvalidCiphertext)
	}

	plaintext, err := security.Decrypt(ciphertext, key)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: ciphertext cannot be decrypted", op, ErrDecrypt)
	}

	return plaintext, nil
}
