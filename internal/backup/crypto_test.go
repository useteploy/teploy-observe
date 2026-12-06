package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	cases := []int{0, 1, 100, backupEncChunkSize - 1, backupEncChunkSize, backupEncChunkSize + 1, backupEncChunkSize*3 + 12345}
	for _, size := range cases {
		plain := bytes.Repeat([]byte{0xAB}, size)
		var out bytes.Buffer
		ew, err := newEncryptWriter(&out, key)
		if err != nil {
			t.Fatalf("size %d: newEncryptWriter: %v", size, err)
		}
		if _, err := ew.Write(plain); err != nil {
			t.Fatalf("size %d: write: %v", size, err)
		}
		if err := ew.Close(); err != nil {
			t.Fatalf("size %d: close: %v", size, err)
		}

		dr, err := newDecryptReader(bytes.NewReader(out.Bytes()), key)
		if err != nil {
			t.Fatalf("size %d: newDecryptReader: %v", size, err)
		}
		got, err := io.ReadAll(dr)
		if err != nil {
			t.Fatalf("size %d: read: %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: round-trip mismatch: got %d bytes, want %d bytes", size, len(got), len(plain))
		}
	}
}

func TestDecrypt_WrongKeyFailsClosed(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	wrongKey := bytes.Repeat([]byte{0x99}, 32)
	plain := []byte("some backup content that must never leak")

	var out bytes.Buffer
	ew, err := newEncryptWriter(&out, key)
	if err != nil {
		t.Fatal(err)
	}
	ew.Write(plain)
	ew.Close()

	dr, err := newDecryptReader(bytes.NewReader(out.Bytes()), wrongKey)
	if err != nil {
		t.Fatal(err) // header/magic parse itself doesn't need the key
	}
	if _, err := io.ReadAll(dr); err == nil {
		t.Fatal("expected wrong key to fail closed, got no error")
	}
}

func TestDecrypt_TamperedCiphertextFailsClosed(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plain := bytes.Repeat([]byte{0xCD}, backupEncChunkSize+500) // spans two chunks

	var out bytes.Buffer
	ew, err := newEncryptWriter(&out, key)
	if err != nil {
		t.Fatal(err)
	}
	ew.Write(plain)
	ew.Close()

	tampered := append([]byte(nil), out.Bytes()...)
	tampered[len(tampered)-1] ^= 0xFF

	dr, err := newDecryptReader(bytes.NewReader(tampered), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); err == nil {
		t.Fatal("expected tampered ciphertext to fail closed, got no error")
	}
}

func TestDecrypt_TruncatedStreamFailsClosed(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plain := bytes.Repeat([]byte{0xEF}, backupEncChunkSize*2)

	var out bytes.Buffer
	ew, err := newEncryptWriter(&out, key)
	if err != nil {
		t.Fatal(err)
	}
	ew.Write(plain)
	ew.Close()

	truncated := out.Bytes()[:out.Len()-50]
	dr, err := newDecryptReader(bytes.NewReader(truncated), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); err == nil {
		t.Fatal("expected truncated stream to fail closed, got no error")
	}
}

func TestDecrypt_BadMagicRejected(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	if _, err := newDecryptReader(bytes.NewReader([]byte("not an encrypted backup at all!!")), key); err == nil {
		t.Fatal("expected bad magic to be rejected")
	}
}

func TestLoadBackupEncryptionKey(t *testing.T) {
	t.Run("neither key set refuses", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "")
		t.Setenv("OBSERVE_SECRET_KEY", "")
		key, err := LoadBackupEncryptionKey()
		if !errors.Is(err, ErrNoBackupKey) || key != nil {
			t.Fatalf("expected ErrNoBackupKey, got (%v, %v)", key, err)
		}
		if !strings.Contains(err.Error(), "OBSERVE_BACKUP_ENCRYPTION_KEY") || !strings.Contains(err.Error(), "OBSERVE_SECRET_KEY") {
			t.Fatalf("the error must name both variables: %v", err)
		}
	})
	t.Run("derived from OBSERVE_SECRET_KEY via HKDF", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "")
		t.Setenv("OBSERVE_SECRET_KEY", "master-secret-for-tests")
		key, source, err := ResolveBackupKey()
		if err != nil || source != KeySourceDerived {
			t.Fatalf("got (%v, %q, %v)", key, source, err)
		}
		want, _ := hkdf.Key(sha256.New, []byte("master-secret-for-tests"), nil, "observe-backup-v1", 32)
		if !bytes.Equal(key, want) {
			t.Fatal("derived key does not match HKDF-SHA256(secret, info=observe-backup-v1)")
		}
		plain := sha256.Sum256([]byte("master-secret-for-tests"))
		if bytes.Equal(key, plain[:]) {
			t.Fatal("backup key must be domain-separated from the secretbox key")
		}
	})
	t.Run("explicit key wins over derived", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVoxMjM0NTY=")
		t.Setenv("OBSERVE_SECRET_KEY", "master-secret-for-tests")
		key, source, err := ResolveBackupKey()
		if err != nil || source != KeySourceExplicit || string(key) != "ABCDEFGHIJKLMNOPQRSTUVWXYZ123456" {
			t.Fatalf("got (%q, %q, %v)", key, source, err)
		}
	})
	t.Run("valid base64 32 bytes", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVoxMjM0NTY=")
		key, err := LoadBackupEncryptionKey()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(key) != 32 {
			t.Fatalf("expected 32-byte key, got %d", len(key))
		}
	})
	t.Run("invalid base64 rejected", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "not-valid-base64!!!")
		if _, err := LoadBackupEncryptionKey(); err == nil {
			t.Fatal("expected an error for invalid base64")
		}
	})
	t.Run("wrong length rejected", func(t *testing.T) {
		t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "dG9vc2hvcnQ=") // "tooshort", 8 bytes
		if _, err := LoadBackupEncryptionKey(); err == nil {
			t.Fatal("expected an error for a key of the wrong length")
		}
	})
}

func TestDump_RefusesWithoutKey(t *testing.T) {
	var out bytes.Buffer
	if err := DumpWithOptions(context.Background(), nil, &out, io.Discard, nil, nil); !errors.Is(err, ErrPlaintextBackupRefused) {
		t.Fatalf("nil key: got %v", err)
	}
	t.Setenv("OBSERVE_BACKUP_ENCRYPTION_KEY", "")
	t.Setenv("OBSERVE_SECRET_KEY", "")
	if err := DumpWithLog(context.Background(), nil, &out, io.Discard); !errors.Is(err, ErrNoBackupKey) {
		t.Fatalf("no env key: got %v", err)
	}
	if out.Len() != 0 {
		t.Fatal("a refused backup must write nothing")
	}
}

func partialArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(name string, v any) {
		raw, _ := json.Marshal(v)
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(raw)), ModTime: time.Now()})
		_, _ = tw.Write(raw)
	}
	write(manifestName, Manifest{Version: manifestVersion, CreatedAt: time.Now(), Tables: Tables})
	write(resultsName, []TableResult{{Table: "events", OK: false, Error: "boom"}})
	tw.Close()
	return buf.Bytes()
}

// Restore picks the format from the header: an encrypted archive decrypts
// (reaching archive validation), a legacy plaintext one is read as-is, and an
// encrypted one without a key fails with a clear message.
func TestRestore_DetectsEncryptedAndPlaintext(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plain := partialArchive(t)
	var enc bytes.Buffer
	ew, err := newEncryptWriter(&enc, key)
	if err != nil {
		t.Fatal(err)
	}
	ew.Write(plain)
	ew.Close()

	if err := RestoreWithKey(context.Background(), nil, bytes.NewReader(enc.Bytes()), key); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("encrypted archive should decrypt and reach validation, got %v", err)
	}
	if err := RestoreWithKey(context.Background(), nil, bytes.NewReader(plain), key); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("legacy plaintext archive should still be read with a key configured, got %v", err)
	}
	err = RestoreWithKey(context.Background(), nil, bytes.NewReader(enc.Bytes()), nil)
	if err == nil || !strings.Contains(err.Error(), "encrypted but no key") {
		t.Fatalf("encrypted archive without a key: got %v", err)
	}
	if err := RestoreWithKey(context.Background(), nil, bytes.NewReader(enc.Bytes()), bytes.Repeat([]byte{0x43}, 32)); err == nil || strings.Contains(err.Error(), "partial") {
		t.Fatalf("wrong key must fail authentication, got %v", err)
	}
}
