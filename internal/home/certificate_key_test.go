package home

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestClientKeyOptionsNormalizedDefaults(t *testing.T) {
	t.Parallel()

	opts, err := (ClientKeyOptions{}).normalized()
	if err != nil {
		t.Fatalf("normalized default: %v", err)
	}
	if opts.Algorithm != ClientKeyAlgorithmRSA || opts.RSABits != defaultClientKeyRSABits {
		t.Fatalf("default options = %+v, want rsa/%d", opts, defaultClientKeyRSABits)
	}
}

func TestClientKeyOptionsFromEnv(t *testing.T) {
	t.Setenv("HOME_CLIENT_KEY_TYPE", "ecdsa-p256")
	t.Setenv("HOME_CLIENT_KEY_BITS", "")
	opts, err := ClientKeyOptionsFromEnv()
	if err != nil {
		t.Fatalf("ClientKeyOptionsFromEnv: %v", err)
	}
	if opts.Algorithm != ClientKeyAlgorithmECDSAP256 {
		t.Fatalf("algorithm = %q, want %q", opts.Algorithm, ClientKeyAlgorithmECDSAP256)
	}

	t.Setenv("HOME_CLIENT_KEY_TYPE", "rsa")
	t.Setenv("HOME_CLIENT_KEY_BITS", "1024")
	if _, err = ClientKeyOptionsFromEnv(); err == nil {
		t.Fatal("expected rejection of RSA bits < 2048")
	}
}

func TestLoadOrCreateClientKeyGeneratesConfiguredAlgorithms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		opts  ClientKeyOptions
		check func(t *testing.T, key any)
	}{
		{
			name: "rsa-default",
			opts: ClientKeyOptions{},
			check: func(t *testing.T, key any) {
				rsaKey, ok := key.(*rsa.PrivateKey)
				if !ok {
					t.Fatalf("key type = %T, want *rsa.PrivateKey", key)
				}
				if rsaKey.N.BitLen() != 2048 {
					t.Fatalf("rsa bits = %d, want 2048", rsaKey.N.BitLen())
				}
			},
		},
		{
			name: "ecdsa-p256",
			opts: ClientKeyOptions{Algorithm: ClientKeyAlgorithmECDSAP256},
			check: func(t *testing.T, key any) {
				ecKey, ok := key.(*ecdsa.PrivateKey)
				if !ok {
					t.Fatalf("key type = %T, want *ecdsa.PrivateKey", key)
				}
				if ecKey.Curve != elliptic.P256() {
					t.Fatalf("curve = %v, want P-256", ecKey.Curve)
				}
			},
		},
		{
			name: "ed25519",
			opts: ClientKeyOptions{Algorithm: ClientKeyAlgorithmEd25519},
			check: func(t *testing.T, key any) {
				if _, ok := key.(ed25519.PrivateKey); !ok {
					t.Fatalf("key type = %T, want ed25519.PrivateKey", key)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "client-key.pem")
			key, err := loadOrCreateClientKey(path, tc.opts)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			tc.check(t, key)

			reloaded, errReload := loadOrCreateClientKey(path, ClientKeyOptions{Algorithm: ClientKeyAlgorithmRSA})
			if errReload != nil {
				t.Fatalf("reload existing key: %v", errReload)
			}
			tc.check(t, reloaded)

			csrPEM, errCSR := createClientCSR("node-1", key)
			if errCSR != nil {
				t.Fatalf("create CSR: %v", errCSR)
			}
			block, _ := pem.Decode(csrPEM)
			if block == nil || block.Type != "CERTIFICATE REQUEST" {
				t.Fatalf("CSR PEM type = %v", block)
			}
			csr, errParse := x509.ParseCertificateRequest(block.Bytes)
			if errParse != nil {
				t.Fatalf("parse CSR: %v", errParse)
			}
			if errCheck := csr.CheckSignature(); errCheck != nil {
				t.Fatalf("CSR signature: %v", errCheck)
			}
			if csr.Subject.CommonName != "node-1" {
				t.Fatalf("CSR CN = %q, want node-1", csr.Subject.CommonName)
			}
		})
	}
}

func TestParseClientPrivateKeyPEMAcceptsLegacyRSA(t *testing.T) {
	t.Parallel()

	key, errKey := rsa.GenerateKey(rand.Reader, 2048)
	if errKey != nil {
		t.Fatalf("generate rsa: %v", errKey)
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	parsed, errParse := parseClientPrivateKeyPEM(raw)
	if errParse != nil {
		t.Fatalf("parse legacy RSA: %v", errParse)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok || rsaKey.N.Cmp(key.N) != 0 {
		t.Fatalf("parsed key mismatch: %T", parsed)
	}
}

func TestLoadOrCreateClientKeyPreservesExistingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "client-key.pem")
	original, errOriginal := loadOrCreateClientKey(path, ClientKeyOptions{Algorithm: ClientKeyAlgorithmRSA, RSABits: 2048})
	if errOriginal != nil {
		t.Fatalf("create original: %v", errOriginal)
	}
	before, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read original: %v", errRead)
	}

	// A different configured algorithm must not rewrite an existing key.
	reloaded, errReload := loadOrCreateClientKey(path, ClientKeyOptions{Algorithm: ClientKeyAlgorithmEd25519})
	if errReload != nil {
		t.Fatalf("reload: %v", errReload)
	}
	after, errAfter := os.ReadFile(path)
	if errAfter != nil {
		t.Fatalf("read after: %v", errAfter)
	}
	if string(before) != string(after) {
		t.Fatal("existing client key was rewritten")
	}
	originalRSA, ok := original.(*rsa.PrivateKey)
	if !ok {
		t.Fatalf("original type = %T", original)
	}
	reloadedRSA, ok := reloaded.(*rsa.PrivateKey)
	if !ok || reloadedRSA.N.Cmp(originalRSA.N) != 0 {
		t.Fatal("reloaded key does not match original RSA key")
	}
}

func TestCreateClientCSRRejectsEmptyID(t *testing.T) {
	t.Parallel()

	key, errKey := rsa.GenerateKey(rand.Reader, 2048)
	if errKey != nil {
		t.Fatalf("generate: %v", errKey)
	}
	if _, err := createClientCSR(" ", key); err == nil {
		t.Fatal("expected empty certificate id to fail")
	}
}
