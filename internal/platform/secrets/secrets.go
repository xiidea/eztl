// Package secrets implements envelope encryption for credentials stored in the
// state database (connection passwords, API tokens).
//
// Each secret gets its own random AES-256 data key; the data key is wrapped by
// a key-encryption key (KEK) identified by an id. Consequences:
//
//   - a database dump is inert without the KEK;
//   - rotating the KEK re-wraps small data keys (Rewrap) instead of
//     re-encrypting every secret;
//   - AES-GCM authenticates as well as encrypts, and every ciphertext is bound
//     to its location (associated data such as "connection:crm:auth.token"),
//     so a ciphertext copied into another row or field fails to decrypt.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

const alg = "AES-256-GCM"

// ErrDecrypt is deliberately uninformative: distinguishing "wrong key" from
// "tampered ciphertext" would tell an attacker which one they achieved.
var ErrDecrypt = errors.New("secret material could not be decrypted")

// Sealed is the stored form of one secret. []byte fields marshal as base64.
type Sealed struct {
	KEK        string `json:"kek"`
	Alg        string `json:"alg"`
	WrappedKey []byte `json:"wk"`
	WrapIV     []byte `json:"wiv"`
	IV         []byte `json:"iv"`
	Ciphertext []byte `json:"ct"`
}

// Keyring holds KEKs by id; Current encrypts, all may decrypt.
type Keyring struct {
	current string
	keys    map[string][]byte
}

// NewKeyring validates keys (32 bytes each) and the current id.
func NewKeyring(current string, keys map[string][]byte) (*Keyring, error) {
	if _, ok := keys[current]; !ok {
		return nil, fmt.Errorf("current key %q is not in the keyring", current)
	}
	for id, k := range keys {
		if len(k) != 32 {
			return nil, fmt.Errorf("key %q must be 32 bytes (got %d); generate with: openssl rand -base64 32", id, len(k))
		}
		if id == "" || strings.ContainsAny(id, ":, ") {
			return nil, fmt.Errorf("invalid key id %q", id)
		}
	}
	return &Keyring{current: current, keys: keys}, nil
}

// Current is the id of the key used for new secrets.
func (k *Keyring) Current() string { return k.current }

// IDs lists all key ids, sorted.
func (k *Keyring) IDs() []string {
	ids := make([]string, 0, len(k.keys))
	for id := range k.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// FromEnv builds a keyring from the environment:
//
//	ETL_CRYPTO_KEYS="k2:<base64>,k1:<base64>"   first entry is current (rotation)
//	ETL_CRYPTO_KEY="<base64>" [ETL_CRYPTO_KEY_ID=k1] single key
//
// Each variable also has a _FILE form (e.g. /run/secrets/crypto_key) so keys
// need not appear in the environment. Returns (nil, nil) when nothing is set.
func FromEnv(lookup func(string) (string, bool)) (*Keyring, error) {
	read := func(name string) (string, error) {
		if v, ok := lookup(name); ok && v != "" {
			return strings.TrimSpace(v), nil
		}
		if path, ok := lookup(name + "_FILE"); ok && path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("%s_FILE: %w", name, err)
			}
			return strings.TrimSpace(string(b)), nil
		}
		return "", nil
	}
	multi, err := read("ETL_CRYPTO_KEYS")
	if err != nil {
		return nil, err
	}
	keys := map[string][]byte{}
	current := ""
	if multi != "" {
		for i, part := range strings.Split(multi, ",") {
			id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
			if !ok {
				return nil, errors.New("ETL_CRYPTO_KEYS entries must be id:base64")
			}
			key, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, fmt.Errorf("ETL_CRYPTO_KEYS %q: %w", id, err)
			}
			if i == 0 {
				current = id
			}
			keys[id] = key
		}
		return NewKeyring(current, keys)
	}
	single, err := read("ETL_CRYPTO_KEY")
	if err != nil || single == "" {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(single)
	if err != nil {
		return nil, fmt.Errorf("ETL_CRYPTO_KEY: %w", err)
	}
	id := "k1"
	if v, ok := lookup("ETL_CRYPTO_KEY_ID"); ok && v != "" {
		id = v
	}
	return NewKeyring(id, map[string][]byte{id: key})
}

// Seal encrypts plaintext bound to aad (its storage location).
func (k *Keyring) Seal(plaintext, aad string) (Sealed, error) {
	dataKey := make([]byte, 32)
	if _, err := rand.Read(dataKey); err != nil {
		return Sealed{}, err
	}
	iv, ct, err := gcmSeal(dataKey, []byte(plaintext), []byte(aad))
	if err != nil {
		return Sealed{}, err
	}
	s := Sealed{KEK: k.current, Alg: alg, IV: iv, Ciphertext: ct}
	if s.WrapIV, s.WrappedKey, err = gcmSeal(k.keys[k.current], dataKey, []byte("kek:"+k.current)); err != nil {
		return Sealed{}, err
	}
	return s, nil
}

// Open decrypts a sealed secret; aad must match the one used to Seal.
func (k *Keyring) Open(s Sealed, aad string) (string, error) {
	dataKey, err := k.unwrap(s)
	if err != nil {
		return "", err
	}
	pt, err := gcmOpen(dataKey, s.IV, s.Ciphertext, []byte(aad))
	if err != nil {
		return "", ErrDecrypt
	}
	return string(pt), nil
}

// Rewrap re-wraps the data key under the current KEK (rotation). changed is
// false when the secret already uses the current key.
func (k *Keyring) Rewrap(s Sealed) (out Sealed, changed bool, err error) {
	if s.KEK == k.current {
		return s, false, nil
	}
	dataKey, err := k.unwrap(s)
	if err != nil {
		return s, false, err
	}
	out = s
	out.KEK = k.current
	if out.WrapIV, out.WrappedKey, err = gcmSeal(k.keys[k.current], dataKey, []byte("kek:"+k.current)); err != nil {
		return s, false, err
	}
	return out, true, nil
}

func (k *Keyring) unwrap(s Sealed) ([]byte, error) {
	if s.Alg != alg {
		return nil, ErrDecrypt
	}
	kek, ok := k.keys[s.KEK]
	if !ok {
		return nil, fmt.Errorf("%w: key %q is not configured", ErrDecrypt, s.KEK)
	}
	dk, err := gcmOpen(kek, s.WrapIV, s.WrappedKey, []byte("kek:"+s.KEK))
	if err != nil {
		return nil, ErrDecrypt
	}
	return dk, nil
}

func gcmSeal(key, plaintext, aad []byte) (iv, ct []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	iv = make([]byte, g.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return nil, nil, err
	}
	return iv, g.Seal(nil, iv, plaintext, aad), nil
}

func gcmOpen(key, iv, ct, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(iv) != g.NonceSize() {
		return nil, ErrDecrypt
	}
	return g.Open(nil, iv, ct, aad)
}
