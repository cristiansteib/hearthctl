// Command sign manages hearthctl's ed25519 release signing key.
//
//	go run ./scripts/sign -genkey [-out path]          # new keypair; prints the public key
//	go run ./scripts/sign -key-env NAME checksums.txt  # writes checksums.txt.sig
//	go run ./scripts/sign -verify -pub <b64> checksums.txt
//
// Keys and signatures are standard base64. The private key is the 64-byte
// ed25519 private key (seed + public key); it is never printed.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sign:", err)
		os.Exit(1)
	}
}

func run() error {
	genkey := flag.Bool("genkey", false, "generate a new keypair")
	out := flag.String("out", "", "with -genkey: write the private key here (0600); required")
	keyEnv := flag.String("key-env", "", "sign: env var holding the base64 private key")
	verify := flag.Bool("verify", false, "verify file.sig against -pub")
	pub := flag.String("pub", "", "with -verify: base64 public key")
	flag.Parse()

	switch {
	case *genkey:
		if *out == "" {
			return errors.New("-genkey needs -out <path> for the private key")
		}
		pk, sk, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(base64.StdEncoding.EncodeToString(sk) + "\n"); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Println(base64.StdEncoding.EncodeToString(pk))
		return nil

	case *verify:
		if *pub == "" || flag.NArg() != 1 {
			return errors.New("usage: -verify -pub <b64> <file>")
		}
		pk, err := decode(*pub, ed25519.PublicKeySize)
		if err != nil {
			return fmt.Errorf("public key: %w", err)
		}
		data, err := os.ReadFile(flag.Arg(0))
		if err != nil {
			return err
		}
		sigText, err := os.ReadFile(flag.Arg(0) + ".sig")
		if err != nil {
			return err
		}
		sig, err := decode(string(sigText), ed25519.SignatureSize)
		if err != nil {
			return fmt.Errorf("signature: %w", err)
		}
		if !ed25519.Verify(pk, data, sig) {
			return errors.New("signature does NOT verify")
		}
		fmt.Println("signature OK:", flag.Arg(0))
		return nil

	case *keyEnv != "":
		if flag.NArg() != 1 {
			return errors.New("usage: -key-env NAME <file>")
		}
		v := os.Getenv(*keyEnv)
		if v == "" {
			return fmt.Errorf("$%s is empty", *keyEnv)
		}
		sk, err := decode(v, ed25519.PrivateKeySize)
		if err != nil {
			return fmt.Errorf("private key in $%s: %w", *keyEnv, err)
		}
		data, err := os.ReadFile(flag.Arg(0))
		if err != nil {
			return err
		}
		sig := ed25519.Sign(ed25519.PrivateKey(sk), data)
		return os.WriteFile(flag.Arg(0)+".sig", []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)
	}
	flag.Usage()
	return errors.New("one of -genkey, -key-env, -verify is required")
}

func decode(s string, size int) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	if len(b) != size {
		return nil, fmt.Errorf("got %d bytes, want %d", len(b), size)
	}
	return b, nil
}
