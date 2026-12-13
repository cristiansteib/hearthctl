package update

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// BinaryName is the only archive entry that is ever extracted.
const BinaryName = "hearthctl"

// PublicKey returns the embedded release signing key.
func PublicKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKeyB64))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("embedded release public key is invalid")
	}
	return ed25519.PublicKey(b), nil
}

// VerifySignature checks sigB64 (base64 ed25519 signature, surrounding
// whitespace allowed) over the exact bytes of data.
func VerifySignature(pub ed25519.PublicKey, data, sigB64 []byte) error {
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigB64)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("signature is malformed")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, data, sig) {
		return errors.New("signature verification failed: checksums.txt is not signed by the hearthctl release key")
	}
	return nil
}

// ParseChecksums parses sha256sum output ("<hex>  <file>" or "<hex> *<file>")
// into file -> lowercase hex.
func ParseChecksums(data []byte) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		sum, file, ok := strings.Cut(line, " ")
		file = strings.TrimPrefix(strings.TrimLeft(file, " "), "*")
		if b, err := hex.DecodeString(sum); !ok || err != nil || len(b) != 32 || file == "" || strings.ContainsAny(file, "/\\") {
			return nil, fmt.Errorf("checksums.txt line %d is malformed", n)
		}
		if _, dup := out[file]; dup {
			return nil, fmt.Errorf("checksums.txt lists %s twice", file)
		}
		out[file] = strings.ToLower(sum)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("checksums.txt is empty")
	}
	return out, nil
}

// ExtractBinary copies the top-level `hearthctl` regular-file entry of a
// tar.gz stream to w. Other entries are skipped and never touch disk; entries
// larger than maxSize are refused.
func ExtractBinary(r io.Reader, w io.Writer, maxSize int64) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("archive: no %q entry", BinaryName)
		}
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if path.Clean(strings.TrimPrefix(h.Name, "./")) != BinaryName {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive: %q is not a regular file", BinaryName)
		}
		if h.Size <= 0 || h.Size > maxSize {
			return fmt.Errorf("archive: %q has size %d (limit %d)", BinaryName, h.Size, maxSize)
		}
		n, err := io.Copy(w, io.LimitReader(tr, maxSize+1))
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if n != h.Size {
			return fmt.Errorf("archive: %q truncated", BinaryName)
		}
		return nil
	}
}
