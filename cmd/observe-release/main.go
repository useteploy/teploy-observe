package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/useteploy/teploy-observe/internal/upgrade"
)

const usage = "usage: observe-release manifest ROOT VERSION ARTIFACT_DIR OUTPUT\n" +
	"       observe-release sign-ed ROOT MANIFEST PKCS8 OUTPUT\n" +
	"       observe-release cosign ROOT MANIFEST ED_SIGNATURE SEED APPROVAL REVISION ARTIFACT_DIR GATE_RECEIPTS OUTPUT\n" +
	"       observe-release verify ROOT MANIFEST ED_SIGNATURE PQ_SIGNATURE"

func read(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(raw) > limit {
		return nil, errors.New("release metadata exceeds size limit")
	}
	return raw, err
}

func writeSignature(path string, sig []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".observe-signature-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(sig)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	count := map[string]int{"manifest": 5, "sign-ed": 5, "cosign": 10, "verify": 5}
	if len(args) != count[args[0]] {
		return errors.New(usage)
	}
	rootData, err := read(args[1])
	if err != nil {
		return err
	}
	root, err := upgrade.ParseReleaseRoot(rootData)
	if err != nil {
		return err
	}
	if args[0] == "manifest" {
		raw, err := root.BuildManifest(args[2], args[3], time.Now())
		if err != nil {
			return err
		}
		return writeSignature(args[4], raw)
	}
	manifest, err := read(args[2])
	if err != nil {
		return err
	}
	now := time.Now()
	if args[0] == "sign-ed" {
		data, err := read(args[3])
		if err != nil {
			return err
		}
		defer clear(data)
		if block, rest := pem.Decode(data); block != nil {
			if block.Type != "PRIVATE KEY" || len(rest) != 0 {
				return errors.New("expected a single PKCS8 private key")
			}
			data = block.Bytes
			defer clear(data)
		}
		key, err := x509.ParsePKCS8PrivateKey(data)
		if err != nil {
			return errors.New("invalid Ed25519 PKCS8 key")
		}
		ed, ok := key.(ed25519.PrivateKey)
		if !ok {
			return errors.New("expected Ed25519 PKCS8 key")
		}
		defer clear(ed)
		sig, err := root.SignEd25519(manifest, ed, now)
		if err != nil {
			return err
		}
		return writeSignature(args[4], sig)
	}
	edSig, err := read(args[3])
	if err != nil {
		return err
	}
	if args[0] == "verify" {
		pqSig, err := read(args[4])
		if err != nil {
			return err
		}
		_, err = root.VerifyManifest(manifest, edSig, pqSig, now)
		return err
	}
	approval, err := read(args[5])
	if err != nil {
		return err
	}
	gate, err := read(args[8])
	if err != nil {
		return err
	}
	seed, err := read(args[4])
	if err != nil {
		return err
	}
	defer clear(seed)
	sig, err := root.CoSign(manifest, edSig, approval, gate, seed, args[6], args[7], now)
	if err != nil {
		return err
	}
	return writeSignature(args[9], sig)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "observe-release:", err)
		os.Exit(1)
	}
}
