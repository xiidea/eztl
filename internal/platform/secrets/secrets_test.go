package secrets_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiidea/eztl/internal/platform/secrets"
)

func key() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return k
}

func ring(t *testing.T, current string, keys map[string][]byte) *secrets.Keyring {
	t.Helper()
	r, err := secrets.NewKeyring(current, keys)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoundTripAndUniqueCiphertexts(t *testing.T) {
	r := ring(t, "k1", map[string][]byte{"k1": key()})
	a, err := r.Seal("s3cret", "connection:crm:auth.token")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.Seal("s3cret", "connection:crm:auth.token")
	if bytes.Equal(a.Ciphertext, b.Ciphertext) || bytes.Equal(a.WrappedKey, b.WrappedKey) {
		t.Fatal("same plaintext must not produce the same ciphertext")
	}
	got, err := r.Open(a, "connection:crm:auth.token")
	if err != nil || got != "s3cret" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestTamperingAndWrongContextFail(t *testing.T) {
	r := ring(t, "k1", map[string][]byte{"k1": key()})
	s, _ := r.Seal("s3cret", "connection:crm:auth.token")
	if _, err := r.Open(s, "connection:other:auth.token"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("moved ciphertext must not decrypt, got %v", err)
	}
	s.Ciphertext[0] ^= 1
	if _, err := r.Open(s, "connection:crm:auth.token"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("tampered ciphertext must not decrypt, got %v", err)
	}
	other := ring(t, "k1", map[string][]byte{"k1": key()})
	s2, _ := r.Seal("x", "a")
	if _, err := other.Open(s2, "a"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("wrong KEK must fail, got %v", err)
	}
}

func TestRotation(t *testing.T) {
	k1, k2 := key(), key()
	old := ring(t, "k1", map[string][]byte{"k1": k1})
	s, _ := old.Seal("pw", "ctx")

	rotated := ring(t, "k2", map[string][]byte{"k1": k1, "k2": k2})
	if got, err := rotated.Open(s, "ctx"); err != nil || got != "pw" {
		t.Fatalf("old secret unreadable after adding new key: %q %v", got, err)
	}
	re, changed, err := rotated.Rewrap(s)
	if err != nil || !changed || re.KEK != "k2" {
		t.Fatalf("rewrap: %+v %v %v", re, changed, err)
	}
	onlyNew := ring(t, "k2", map[string][]byte{"k2": k2})
	if got, err := onlyNew.Open(re, "ctx"); err != nil || got != "pw" {
		t.Fatalf("rewrapped secret unreadable with new key only: %q %v", got, err)
	}
	if _, changed, _ := onlyNew.Rewrap(re); changed {
		t.Fatal("rewrap under current key must be a no-op")
	}
}

func TestFromEnv(t *testing.T) {
	k1, k2 := key(), key()
	b := base64.StdEncoding.EncodeToString
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	r, err := secrets.FromEnv(env(map[string]string{"ETL_CRYPTO_KEYS": "k2:" + b(k2) + ",k1:" + b(k1)}))
	if err != nil || r.Current() != "k2" || len(r.IDs()) != 2 {
		t.Fatalf("multi: %v %v", r, err)
	}
	path := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(path, []byte(b(k1)+"\n"), 0o600)
	r, err = secrets.FromEnv(env(map[string]string{"ETL_CRYPTO_KEY_FILE": path}))
	if err != nil || r.Current() != "k1" {
		t.Fatalf("file: %v %v", r, err)
	}
	if r, err := secrets.FromEnv(env(nil)); r != nil || err != nil {
		t.Fatalf("unset must be nil,nil: %v %v", r, err)
	}
	if _, err := secrets.FromEnv(env(map[string]string{"ETL_CRYPTO_KEY": b([]byte("short"))})); err == nil {
		t.Fatal("short key must be rejected")
	}
}
