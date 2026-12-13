// SPDX-License-Identifier: MPL-2.0

package crypto_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/platformod/united/internal/crypto"
)

const testGroupKey = "abcdefghijklmnopqrstuvwxyz012345"

// keyBytes returns a deterministic key of the requested length.
func keyBytes(fill byte, size int) []byte {
	return bytes.Repeat([]byte{fill}, size)
}

func assertCryptoError(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("expected an error, got nil")
	}

	sentinels := []error{
		crypto.ErrInvalidKey,
		crypto.ErrInvalidCiphertext,
		crypto.ErrEncrypt,
		crypto.ErrDecrypt,
		crypto.ErrSentinelMismatch,
	}
	for _, sentinel := range sentinels {
		if errors.Is(err, sentinel) {
			return
		}
	}

	t.Fatalf("error = %v, want a crypto sentinel error", err)
}

func assertAlphanumeric(t *testing.T, value string) {
	t.Helper()

	for _, char := range value {
		isLower := char >= 'a' && char <= 'z'
		isUpper := char >= 'A' && char <= 'Z'
		isDigit := char >= '0' && char <= '9'

		if !isLower && !isUpper && !isDigit {
			t.Fatalf("value = %q, want only alphanumeric characters", value)
		}
	}
}

func TestParseMasterKey(t *testing.T) {
	t.Run("accepts base64 of 32 bytes", func(t *testing.T) {
		want := keyBytes(0x2a, 32)

		key, err := crypto.ParseMasterKey(base64.StdEncoding.EncodeToString(want))
		if err != nil {
			t.Fatalf("ParseMasterKey() error = %v", err)
		}

		if !bytes.Equal(key, want) {
			t.Fatalf("ParseMasterKey() = %x, want %x", key, want)
		}
	})

	t.Run("rejects wrong lengths", func(t *testing.T) {
		for _, size := range []int{0, 16, 24, 31, 33} {
			t.Run(fmt.Sprintf("%d", size), func(t *testing.T) {
				encoded := base64.StdEncoding.EncodeToString(keyBytes(0x01, size))

				key, err := crypto.ParseMasterKey(encoded)
				assertCryptoError(t, err)

				if key != nil {
					t.Fatalf("ParseMasterKey() returned key material %x on error", key)
				}
			})
		}
	})

	t.Run("rejects non-base64", func(t *testing.T) {
		for _, value := range []string{"not base64!", "%%%"} {
			if _, err := crypto.ParseMasterKey(value); err == nil {
				t.Fatalf("ParseMasterKey(%q) error = nil, want error", value)
			}
		}
	})
}

func TestSentinelRoundTrip(t *testing.T) {
	key := keyBytes(0x11, 32)

	sentinel, err := crypto.NewSentinel(key)
	if err != nil {
		t.Fatalf("NewSentinel() error = %v", err)
	}

	if sentinel == "" {
		t.Fatal("NewSentinel() returned empty ciphertext")
	}

	if _, err := base64.StdEncoding.DecodeString(sentinel); err != nil {
		t.Fatalf("NewSentinel() is not standard base64: %v", err)
	}

	if err := crypto.CheckSentinel(key, sentinel); err != nil {
		t.Fatalf("CheckSentinel() with the same key error = %v", err)
	}
}

func TestSentinelRejectsWrongKey(t *testing.T) {
	sentinel, err := crypto.NewSentinel(keyBytes(0x11, 32))
	if err != nil {
		t.Fatalf("NewSentinel() error = %v", err)
	}

	assertCryptoError(t, crypto.CheckSentinel(keyBytes(0x22, 32), sentinel))

	t.Run("rejects an empty sentinel", func(t *testing.T) {
		assertCryptoError(t, crypto.CheckSentinel(keyBytes(0x11, 32), ""))
	})

	t.Run("rejects a malformed sentinel", func(t *testing.T) {
		assertCryptoError(t, crypto.CheckSentinel(keyBytes(0x11, 32), "not base64!"))
	})

	t.Run("rejects a short decoded sentinel", func(t *testing.T) {
		short := base64.StdEncoding.EncodeToString(keyBytes(0x01, 12))
		assertCryptoError(t, crypto.CheckSentinel(keyBytes(0x11, 32), short))
	})

	t.Run("rejects a tampered sentinel", func(t *testing.T) {
		raw, err := base64.StdEncoding.DecodeString(sentinel)
		if err != nil {
			t.Fatalf("decode sentinel: %v", err)
		}

		raw[len(raw)-1] ^= 0x01

		assertCryptoError(t, crypto.CheckSentinel(
			keyBytes(0x11, 32),
			base64.StdEncoding.EncodeToString(raw),
		))
	})

	t.Run("rejects a wrong-sized key", func(t *testing.T) {
		_, err := crypto.NewSentinel(keyBytes(0x11, 16))
		assertCryptoError(t, err)
	})
}

func TestGroupKeyRoundTrip(t *testing.T) {
	first, err := crypto.NewGroupKey()
	if err != nil {
		t.Fatalf("NewGroupKey() error = %v", err)
	}

	if len(first) != 32 {
		t.Fatalf("NewGroupKey() length = %d, want 32", len(first))
	}

	assertAlphanumeric(t, first)

	second, err := crypto.NewGroupKey()
	if err != nil {
		t.Fatalf("NewGroupKey() second call error = %v", err)
	}

	if first == second {
		t.Fatalf("NewGroupKey() returned the same key twice: %q", first)
	}

	master := keyBytes(0x33, 32)

	wrapped, err := crypto.WrapGroupKey(first, master)
	if err != nil {
		t.Fatalf("WrapGroupKey() error = %v", err)
	}

	if wrapped == "" {
		t.Fatal("WrapGroupKey() returned empty ciphertext")
	}

	if strings.Contains(wrapped, first) {
		t.Fatal("WrapGroupKey() output contains the plaintext group key")
	}

	unwrapped, err := crypto.UnwrapGroupKey(wrapped, master)
	if err != nil {
		t.Fatalf("UnwrapGroupKey() error = %v", err)
	}

	if unwrapped != first {
		t.Fatalf("UnwrapGroupKey() = %q, want %q", unwrapped, first)
	}
}

func TestWrapRejectsWrongMaster(t *testing.T) {
	wrapped, err := crypto.WrapGroupKey(testGroupKey, keyBytes(0x33, 32))
	if err != nil {
		t.Fatalf("WrapGroupKey() error = %v", err)
	}

	t.Run("different master key", func(t *testing.T) {
		_, err := crypto.UnwrapGroupKey(wrapped, keyBytes(0x44, 32))
		assertCryptoError(t, err)
	})

	t.Run("wrong group key lengths", func(t *testing.T) {
		for _, size := range []int{0, 16, 31, 33} {
			groupKey := strings.Repeat("a", size)

			_, err := crypto.WrapGroupKey(groupKey, keyBytes(0x33, 32))
			assertCryptoError(t, err)
		}
	})

	t.Run("wrong master key lengths", func(t *testing.T) {
		for _, size := range []int{0, 16, 24, 31, 33} {
			_, err := crypto.WrapGroupKey(testGroupKey, keyBytes(0x33, size))
			assertCryptoError(t, err)

			_, err = crypto.UnwrapGroupKey(wrapped, keyBytes(0x33, size))
			assertCryptoError(t, err)
		}
	})

	t.Run("empty and short wrapped keys", func(t *testing.T) {
		for _, value := range []string{
			"",
			base64.StdEncoding.EncodeToString(keyBytes(0x01, 12)),
			base64.StdEncoding.EncodeToString(keyBytes(0x01, 27)),
		} {
			_, err := crypto.UnwrapGroupKey(value, keyBytes(0x33, 32))
			assertCryptoError(t, err)
		}
	})
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		plaintext []byte
	}{
		{name: "empty", plaintext: []byte{}},
		{name: "small", plaintext: []byte("terraform state")},
		{name: "binary", plaintext: []byte{0x00, 0x01, 0xff, 0xfe, 0x7f, 0x80}},
		{name: "large", plaintext: bytes.Repeat([]byte("state-document;"), 1024)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := append([]byte(nil), tt.plaintext...)

			ciphertext, err := crypto.EncryptState(input, testGroupKey)
			if err != nil {
				t.Fatalf("EncryptState() error = %v", err)
			}

			if !bytes.Equal(input, tt.plaintext) {
				t.Fatal("EncryptState() mutated the input slice")
			}

			plaintext, err := crypto.DecryptState(ciphertext, testGroupKey)
			if err != nil {
				t.Fatalf("DecryptState() error = %v", err)
			}

			if !bytes.Equal(plaintext, tt.plaintext) {
				t.Fatalf("DecryptState() = %x, want %x", plaintext, tt.plaintext)
			}
		})
	}

	t.Run("different nonces produce different ciphertext", func(t *testing.T) {
		first, err := crypto.EncryptState([]byte("same"), testGroupKey)
		if err != nil {
			t.Fatalf("EncryptState() error = %v", err)
		}

		second, err := crypto.EncryptState([]byte("same"), testGroupKey)
		if err != nil {
			t.Fatalf("EncryptState() second error = %v", err)
		}

		if first == second {
			t.Fatal("EncryptState() reused a nonce")
		}
	})
}

func TestDecryptRejectsTamper(t *testing.T) {
	ciphertext, err := crypto.EncryptState([]byte("tamper-evident state"), testGroupKey)
	if err != nil {
		t.Fatalf("EncryptState() error = %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		t.Fatalf("decode ciphertext: %v", err)
	}

	t.Run("nonce", func(t *testing.T) {
		assertTamperedCiphertextRejected(t, raw, 0)
	})

	t.Run("body", func(t *testing.T) {
		assertTamperedCiphertextRejected(t, raw, 12)
	})

	t.Run("tag", func(t *testing.T) {
		assertTamperedCiphertextRejected(t, raw, len(raw)-1)
	})

	t.Run("every byte", func(t *testing.T) {
		for i := range raw {
			assertTamperedCiphertextRejected(t, raw, i)
		}
	})

	t.Run("malformed base64", func(t *testing.T) {
		_, err := crypto.DecryptState(ciphertext[:len(ciphertext)-1]+"!", testGroupKey)
		assertCryptoError(t, err)
	})
}

func assertTamperedCiphertextRejected(t *testing.T, raw []byte, index int) {
	t.Helper()

	tampered := append([]byte(nil), raw...)
	tampered[index] ^= 0x01

	_, err := crypto.DecryptState(base64.StdEncoding.EncodeToString(tampered), testGroupKey)
	assertCryptoError(t, err)
}

func TestEncryptUsesBase64Text(t *testing.T) {
	plaintext := []byte("plaintext must never appear")

	ciphertext, err := crypto.EncryptState(plaintext, testGroupKey)
	if err != nil {
		t.Fatalf("EncryptState() error = %v", err)
	}

	if strings.Contains(ciphertext, string(plaintext)) {
		t.Fatal("EncryptState() output contains the plaintext")
	}

	raw, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		t.Fatalf("EncryptState() output is not standard base64: %v", err)
	}

	const minEnvelope = 12 + 16
	if len(raw) < minEnvelope+len(plaintext) {
		t.Fatalf("decoded ciphertext length = %d, want at least %d", len(raw), minEnvelope+len(plaintext))
	}

	if base64.StdEncoding.EncodeToString(raw) != ciphertext {
		t.Fatal("EncryptState() output is not canonical standard base64")
	}
}

func TestEncryptRejectsWrongKeyLength(t *testing.T) {
	for _, size := range []int{0, 16, 24, 31, 33} {
		groupKey := strings.Repeat("k", size)

		_, err := crypto.EncryptState([]byte("state"), groupKey)
		assertCryptoError(t, err)

		_, err = crypto.DecryptState(base64.StdEncoding.EncodeToString(keyBytes(0x01, 32)), groupKey)
		assertCryptoError(t, err)
	}
}

func TestDecryptRejectsShortCiphertext(t *testing.T) {
	tests := []struct {
		name       string
		ciphertext string
	}{
		{name: "empty", ciphertext: ""},
		{name: "not base64", ciphertext: "not base64!"},
		{name: "empty payload", ciphertext: base64.StdEncoding.EncodeToString(nil)},
		{name: "one byte", ciphertext: base64.StdEncoding.EncodeToString(keyBytes(0x01, 1))},
		{name: "nonce only", ciphertext: base64.StdEncoding.EncodeToString(keyBytes(0x01, 12))},
		{name: "nonce and partial tag", ciphertext: base64.StdEncoding.EncodeToString(keyBytes(0x01, 27))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("DecryptState() panicked: %v", recovered)
				}
			}()

			_, err := crypto.DecryptState(tt.ciphertext, testGroupKey)
			assertCryptoError(t, err)
		})
	}

	t.Run("minimum envelope decrypts", func(t *testing.T) {
		// A 28-byte envelope is the smallest valid AES-GCM output: a 12-byte
		// nonce and a 16-byte tag around an empty plaintext.
		ciphertext, err := crypto.EncryptState(nil, testGroupKey)
		if err != nil {
			t.Fatalf("EncryptState(nil) error = %v", err)
		}

		raw, err := base64.StdEncoding.DecodeString(ciphertext)
		if err != nil {
			t.Fatalf("decode ciphertext: %v", err)
		}

		if len(raw) != 28 {
			t.Fatalf("empty-plaintext envelope length = %d, want 28", len(raw))
		}

		plaintext, err := crypto.DecryptState(ciphertext, testGroupKey)
		if err != nil {
			t.Fatalf("DecryptState() error = %v", err)
		}

		if len(plaintext) != 0 {
			t.Fatalf("DecryptState() = %x, want empty", plaintext)
		}
	})
}
