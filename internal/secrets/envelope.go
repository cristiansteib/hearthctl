package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Envelope format of a <name>.enc file (version 1), one JSON object:
//
//	{"v":1,"alg":"AES-256-GCM","kid":"<16 hex>","nonce":"<b64 96-bit>","ct":"<b64 ciphertext+tag>"}
//
// The additional authenticated data is "hearthctl-secret", the version and
// the secret name, so a file copied to another name (or a downgraded
// version field) fails to decrypt. kid identifies the data key (a truncated
// SHA-256 of a domain-separated key, which reveals nothing about the key): it
// tells which key a file needs, e.g. after an interrupted rotation.
const (
	envelopeVersion = 1
	algAES256GCM    = "AES-256-GCM"
	// KeySize is the data key length (AES-256).
	KeySize = 32
	// FileSuffix is the extension of encrypted secret files.
	FileSuffix = ".enc"
)

var (
	// ErrWrongKey: the file was encrypted under another data key.
	ErrWrongKey = errors.New("secret was encrypted with a different data key")
	// ErrCorrupt: the file is not a valid envelope, or authentication failed
	// (tampered, truncated, or renamed from another secret).
	ErrCorrupt = errors.New("secret file is corrupt or was tampered with")
	// ErrBadKey: the data key has the wrong length.
	ErrBadKey = fmt.Errorf("data key must be %d bytes", KeySize)
)

type envelope struct {
	V     int    `json:"v"`
	Alg   string `json:"alg"`
	KID   string `json:"kid"`
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
}

// NewDataKey returns a fresh random data key (crypto/rand).
func NewDataKey() ([]byte, error) {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, nil
}

// KeyID returns the public identifier of key (16 hex digits).
func KeyID(key []byte) string {
	h := sha256.New()
	h.Write([]byte("hearthctl-data-key-id\x00"))
	h.Write(key)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func aad(name string, v int) []byte {
	return []byte("hearthctl-secret\x00v" + strconv.Itoa(v) + "\x00" + name)
}

func gcm(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, ErrBadKey
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Seal encrypts plaintext for the secret name under key with a random 96-bit
// nonce and returns the envelope.
func Seal(key []byte, name string, plaintext []byte) ([]byte, error) {
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := a.Seal(nil, nonce, plaintext, aad(name, envelopeVersion))
	b, err := json.Marshal(envelope{
		V: envelopeVersion, Alg: algAES256GCM, KID: KeyID(key),
		Nonce: base64.StdEncoding.EncodeToString(nonce), CT: base64.StdEncoding.EncodeToString(ct),
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func parse(data []byte) (envelope, error) {
	var e envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return e, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if e.V != envelopeVersion || e.Alg != algAES256GCM {
		return e, fmt.Errorf("%w: unsupported envelope (v=%d alg=%q)", ErrCorrupt, e.V, e.Alg)
	}
	return e, nil
}

// EnvelopeKeyID returns the kid recorded in an envelope.
func EnvelopeKeyID(data []byte) (string, error) {
	e, err := parse(data)
	return e.KID, err
}

// Open decrypts an envelope of the secret name with key.
func Open(key []byte, name string, data []byte) ([]byte, error) {
	e, err := parse(data)
	if err != nil {
		return nil, err
	}
	if kid := KeyID(key); e.KID != kid {
		return nil, fmt.Errorf("%w (file key id %s, current key id %s)", ErrWrongKey, e.KID, kid)
	}
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce, err1 := base64.StdEncoding.DecodeString(e.Nonce)
	ct, err2 := base64.StdEncoding.DecodeString(e.CT)
	if err1 != nil || err2 != nil || len(nonce) != a.NonceSize() {
		return nil, fmt.Errorf("%w: bad nonce or ciphertext encoding", ErrCorrupt)
	}
	pt, err := a.Open(nil, nonce, ct, aad(name, e.V))
	if err != nil {
		return nil, fmt.Errorf("%w: authentication failed", ErrCorrupt)
	}
	return pt, nil
}
