package crypto_test

import (
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/crypto"
)

func TestSevenZipKeyHashesSaltPasswordAndCounter(t *testing.T) {
	t.Parallel()
	want := sha256.Sum256(
		[]byte("na\x00b\x00\x00\x00\x00\x00\x00\x00\x00\x00na\x00b\x00\x01\x00\x00\x00\x00\x00\x00\x00"),
	)
	if got := crypto.SevenZipKey("ab", []byte("n"), 2); !slices.Equal(got, want[:]) {
		t.Fatalf("key = %x, want %x", got, want)
	}
}

func TestDecryptBlockAcceptsAES128Keys(t *testing.T) {
	t.Parallel()
	key, iv := crypto.RAR3Key("secret", []byte("12345678"))
	if len(key) != 16 || len(iv) != crypto.BlockSize {
		t.Fatalf("key is %d bytes and IV %d, want 16 and 16", len(key), len(iv))
	}
	if err := crypto.DecryptBlock(make([]byte, 32), key, iv); err != nil {
		t.Fatal(err)
	}
	if err := crypto.DecryptBlock(make([]byte, 32), key[:5], iv); err == nil {
		t.Fatal("a 5-byte key was accepted")
	}
}
