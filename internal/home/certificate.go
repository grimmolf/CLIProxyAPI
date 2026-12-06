package home

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const homeCertificateRequestTimeout = 30 * time.Second

// Supported home mTLS client key algorithms. RSA-2048 remains the default so
// existing deployments keep working; ECDSA P-256 and Ed25519 are available now
// so an ML-DSA option can be added later without another hard-coded path.
const (
	ClientKeyAlgorithmRSA       = "rsa"
	ClientKeyAlgorithmECDSAP256 = "ecdsa-p256"
	ClientKeyAlgorithmEd25519   = "ed25519"
	defaultClientKeyRSABits     = 2048
)

// ClientKeyOptions controls generation of a new home mTLS client private key.
// Existing key files are always loaded as-is regardless of these options.
type ClientKeyOptions struct {
	Algorithm string
	RSABits   int
}

func (o ClientKeyOptions) normalized() (ClientKeyOptions, error) {
	algorithm := strings.ToLower(strings.TrimSpace(o.Algorithm))
	if algorithm == "" {
		algorithm = ClientKeyAlgorithmRSA
	}
	bits := o.RSABits
	if bits <= 0 {
		bits = defaultClientKeyRSABits
	}
	switch algorithm {
	case ClientKeyAlgorithmRSA:
		if bits < 2048 {
			return ClientKeyOptions{}, fmt.Errorf("home client key rsa bits must be >= 2048")
		}
	case ClientKeyAlgorithmECDSAP256, ClientKeyAlgorithmEd25519:
	default:
		return ClientKeyOptions{}, fmt.Errorf("home client key algorithm %q is unsupported", o.Algorithm)
	}
	return ClientKeyOptions{Algorithm: algorithm, RSABits: bits}, nil
}

// ClientKeyOptionsFromEnv reads HOME_CLIENT_KEY_TYPE / HOME_CLIENT_KEY_BITS
// (also accepting the lower-case spellings used elsewhere for Home env vars).
func ClientKeyOptionsFromEnv() (ClientKeyOptions, error) {
	opts := ClientKeyOptions{
		Algorithm: firstNonEmptyEnv("HOME_CLIENT_KEY_TYPE", "home_client_key_type"),
	}
	if rawBits := firstNonEmptyEnv("HOME_CLIENT_KEY_BITS", "home_client_key_bits"); rawBits != "" {
		bits, errParse := strconv.Atoi(rawBits)
		if errParse != nil {
			return ClientKeyOptions{}, fmt.Errorf("home client key bits: %w", errParse)
		}
		opts.RSABits = bits
	}
	return opts.normalized()
}

func firstNonEmptyEnv(keys ...string) string {
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// clientKeyOptionsOverride lets command-line flags win over environment variables
// for newly generated keys. Existing on-disk keys are never rewritten.
var clientKeyOptionsOverride *ClientKeyOptions

// SetClientKeyOptions configures the algorithm/size used when generating a new
// home mTLS client key. Pass a zero-value Algorithm to keep the env/default path
// while still overriding RSA bit size when RSABits > 0.
func SetClientKeyOptions(opts ClientKeyOptions) error {
	if strings.TrimSpace(opts.Algorithm) == "" && opts.RSABits <= 0 {
		clientKeyOptionsOverride = nil
		return nil
	}
	if strings.TrimSpace(opts.Algorithm) == "" {
		envOpts, errEnv := ClientKeyOptionsFromEnv()
		if errEnv != nil {
			return errEnv
		}
		opts.Algorithm = envOpts.Algorithm
		if opts.RSABits <= 0 {
			opts.RSABits = envOpts.RSABits
		}
	}
	normalized, errNormalize := opts.normalized()
	if errNormalize != nil {
		return errNormalize
	}
	clientKeyOptionsOverride = &normalized
	return nil
}

func resolvedClientKeyOptions() (ClientKeyOptions, error) {
	if clientKeyOptionsOverride != nil {
		return *clientKeyOptionsOverride, nil
	}
	return ClientKeyOptionsFromEnv()
}

type homeJWTClaims struct {
	CertificateID    string `json:"certificate_id"`
	ClusterID        string `json:"cluster_id"`
	CAFingerprint    string `json:"ca_fingerprint"`
	EnrollmentSecret string `json:"enrollment_secret"`
	IP               string `json:"ip"`
	Port             int    `json:"port"`
	IssuedAt         int64  `json:"iat"`
}

type certificateRequestResponse struct {
	OK          bool   `json:"ok"`
	Certificate string `json:"certificate"`
	CA          string `json:"ca"`
}

type certificatePaths struct {
	Dir        string
	ClientCert string
	ClientKey  string
	CACert     string
}

// ConfigFromJWT prepares a Home config from the JWT and ensures local mTLS files exist.
func ConfigFromJWT(ctx context.Context, rawJWT string) (config.HomeConfig, error) {
	claims, errClaims := parseHomeJWTClaims(rawJWT)
	if errClaims != nil {
		return config.HomeConfig{}, errClaims
	}
	paths, errPaths := defaultCertificatePaths()
	if errPaths != nil {
		return config.HomeConfig{}, errPaths
	}
	if errEnsure := ensureHomeCertificateFiles(ctx, claims, paths); errEnsure != nil {
		return config.HomeConfig{}, errEnsure
	}
	return config.HomeConfig{
		Enabled: true,
		NodeID:  strings.TrimSpace(claims.CertificateID),
		Host:    strings.TrimSpace(claims.IP),
		Port:    claims.Port,
		TLS: config.HomeTLSConfig{
			Enable:              true,
			CACert:              paths.CACert,
			ClientCert:          paths.ClientCert,
			ClientKey:           paths.ClientKey,
			UseTargetServerName: true,
		},
	}, nil
}

func parseHomeJWTClaims(rawJWT string) (homeJWTClaims, error) {
	var claims homeJWTClaims
	parts := strings.Split(strings.TrimSpace(rawJWT), ".")
	if len(parts) != 3 {
		return claims, fmt.Errorf("home jwt is invalid")
	}
	payload, errDecode := decodeJWTPart(parts[1])
	if errDecode != nil {
		return claims, errDecode
	}
	if errUnmarshal := json.Unmarshal(payload, &claims); errUnmarshal != nil {
		return claims, errUnmarshal
	}
	if strings.TrimSpace(claims.CertificateID) == "" {
		return claims, fmt.Errorf("home jwt certificate_id is required")
	}
	if strings.TrimSpace(claims.ClusterID) == "" {
		return claims, fmt.Errorf("home jwt cluster_id is required")
	}
	if normalizeFingerprint(claims.CAFingerprint) == "" {
		return claims, fmt.Errorf("home jwt ca_fingerprint is required")
	}
	if strings.TrimSpace(claims.EnrollmentSecret) == "" {
		return claims, fmt.Errorf("home jwt enrollment_secret is required")
	}
	if strings.TrimSpace(claims.IP) == "" || claims.Port <= 0 {
		return claims, fmt.Errorf("home jwt target address is invalid")
	}
	return claims, nil
}

func decodeJWTPart(part string) ([]byte, error) {
	if decoded, errDecode := base64.RawURLEncoding.DecodeString(part); errDecode == nil {
		return decoded, nil
	}
	return base64.URLEncoding.DecodeString(part)
}

func defaultCertificatePaths() (certificatePaths, error) {
	homeDir, errHome := os.UserHomeDir()
	if errHome != nil {
		return certificatePaths{}, errHome
	}
	dir := filepath.Join(homeDir, ".cli-proxy-api")
	return certificatePaths{
		Dir:        dir,
		ClientCert: filepath.Join(dir, "client-crt.pem"),
		ClientKey:  filepath.Join(dir, "client-key.pem"),
		CACert:     filepath.Join(dir, "home-ca-crt.pem"),
	}, nil
}

func ensureHomeCertificateFiles(ctx context.Context, claims homeJWTClaims, paths certificatePaths) error {
	if fileExists(paths.ClientCert) && fileExists(paths.ClientKey) {
		if !fileExists(paths.CACert) {
			return fmt.Errorf("home ca certificate file is missing")
		}
		if errVerify := verifyCACertificateFile(paths.CACert, claims.CAFingerprint); errVerify != nil {
			return errVerify
		}
		if errChmod := chmodCertificateFiles(paths); errChmod != nil {
			return errChmod
		}
		return nil
	}
	if errMkdir := os.MkdirAll(paths.Dir, 0o700); errMkdir != nil {
		return errMkdir
	}
	keyOpts, errKeyOpts := resolvedClientKeyOptions()
	if errKeyOpts != nil {
		return errKeyOpts
	}
	key, errKey := loadOrCreateClientKey(paths.ClientKey, keyOpts)
	if errKey != nil {
		return errKey
	}
	csrPEM, errCSR := createClientCSR(claims.CertificateID, key)
	if errCSR != nil {
		return errCSR
	}
	response, errRequest := requestClientCertificate(ctx, claims, csrPEM)
	if errRequest != nil {
		return errRequest
	}
	if strings.TrimSpace(response.Certificate) == "" || strings.TrimSpace(response.CA) == "" {
		return fmt.Errorf("home certificate response is incomplete")
	}
	if errVerify := verifyCACertificatePEM([]byte(response.CA), claims.CAFingerprint); errVerify != nil {
		return errVerify
	}
	if errWrite := writeFile0600(paths.ClientCert, []byte(response.Certificate)); errWrite != nil {
		return errWrite
	}
	if errWrite := writeFile0600(paths.CACert, []byte(response.CA)); errWrite != nil {
		return errWrite
	}
	return nil
}

func verifyCACertificateFile(path string, expectedFingerprint string) error {
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return errRead
	}
	return verifyCACertificatePEM(raw, expectedFingerprint)
}

func verifyCACertificatePEM(raw []byte, expectedFingerprint string) error {
	actual, errFingerprint := certificateFingerprintPEM(raw)
	if errFingerprint != nil {
		return errFingerprint
	}
	expected := normalizeFingerprint(expectedFingerprint)
	if expected == "" {
		return fmt.Errorf("home ca fingerprint is required")
	}
	if actual != expected {
		return fmt.Errorf("home ca fingerprint mismatch")
	}
	return nil
}

func certificateFingerprintPEM(raw []byte) (string, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("home ca certificate pem is invalid")
	}
	cert, errParse := x509.ParseCertificate(block.Bytes)
	if errParse != nil {
		return "", errParse
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), nil
}

func normalizeFingerprint(fingerprint string) string {
	fingerprint = strings.TrimSpace(strings.ToLower(fingerprint))
	fingerprint = strings.ReplaceAll(fingerprint, ":", "")
	fingerprint = strings.ReplaceAll(fingerprint, " ", "")
	return fingerprint
}

func loadOrCreateClientKey(path string, opts ClientKeyOptions) (crypto.Signer, error) {
	if fileExists(path) {
		raw, errRead := os.ReadFile(path)
		if errRead != nil {
			return nil, errRead
		}
		key, errParse := parseClientPrivateKeyPEM(raw)
		if errParse != nil {
			return nil, errParse
		}
		if errChmod := os.Chmod(path, 0o600); errChmod != nil {
			return nil, errChmod
		}
		return key, nil
	}
	normalized, errNormalize := opts.normalized()
	if errNormalize != nil {
		return nil, errNormalize
	}
	key, pemBytes, errGenerate := generateClientPrivateKeyPEM(normalized)
	if errGenerate != nil {
		return nil, errGenerate
	}
	if errWrite := writeFile0600(path, pemBytes); errWrite != nil {
		return nil, errWrite
	}
	return key, nil
}

func generateClientPrivateKeyPEM(opts ClientKeyOptions) (crypto.Signer, []byte, error) {
	switch opts.Algorithm {
	case ClientKeyAlgorithmRSA:
		key, errKey := rsa.GenerateKey(rand.Reader, opts.RSABits)
		if errKey != nil {
			return nil, nil, errKey
		}
		// Keep PKCS#1 for newly generated RSA keys so existing tooling that
		// expects "RSA PRIVATE KEY" continues to work.
		return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
	case ClientKeyAlgorithmECDSAP256:
		key, errKey := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if errKey != nil {
			return nil, nil, errKey
		}
		der, errMarshal := x509.MarshalPKCS8PrivateKey(key)
		if errMarshal != nil {
			return nil, nil, errMarshal
		}
		return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
	case ClientKeyAlgorithmEd25519:
		_, key, errKey := ed25519.GenerateKey(rand.Reader)
		if errKey != nil {
			return nil, nil, errKey
		}
		der, errMarshal := x509.MarshalPKCS8PrivateKey(key)
		if errMarshal != nil {
			return nil, nil, errMarshal
		}
		return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
	default:
		return nil, nil, fmt.Errorf("home client key algorithm %q is unsupported", opts.Algorithm)
	}
}

func writeFile0600(path string, raw []byte) error {
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		return errWrite
	}
	return os.Chmod(path, 0o600)
}

func chmodCertificateFiles(paths certificatePaths) error {
	for _, path := range []string{paths.ClientCert, paths.ClientKey, paths.CACert} {
		if errChmod := os.Chmod(path, 0o600); errChmod != nil {
			return errChmod
		}
	}
	return nil
}

func parseClientPrivateKeyPEM(raw []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("client key pem is invalid")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, errParse := x509.ParsePKCS1PrivateKey(block.Bytes)
		if errParse != nil {
			return nil, errParse
		}
		return key, nil
	case "EC PRIVATE KEY":
		key, errParse := x509.ParseECPrivateKey(block.Bytes)
		if errParse != nil {
			return nil, errParse
		}
		return key, nil
	case "PRIVATE KEY":
		key, errParse := x509.ParsePKCS8PrivateKey(block.Bytes)
		if errParse != nil {
			return nil, errParse
		}
		signer, ok := key.(crypto.Signer)
		if !ok {
			return nil, fmt.Errorf("client key type %T is not a signer", key)
		}
		return signer, nil
	default:
		return nil, fmt.Errorf("client key pem type %q is unsupported", block.Type)
	}
}

func createClientCSR(certificateID string, key crypto.Signer) ([]byte, error) {
	certificateID = strings.TrimSpace(certificateID)
	if certificateID == "" {
		return nil, fmt.Errorf("certificate id is required")
	}
	if key == nil {
		return nil, fmt.Errorf("client key is required")
	}
	template := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName: certificateID,
		},
	}
	der, errCreate := x509.CreateCertificateRequest(rand.Reader, template, key)
	if errCreate != nil {
		return nil, errCreate
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

func requestClientCertificate(ctx context.Context, claims homeJWTClaims, csrPEM []byte) (certificateRequestResponse, error) {
	var response certificateRequestResponse
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, homeCertificateRequestTimeout)
	defer cancel()
	addr := net.JoinHostPort(strings.TrimSpace(claims.IP), strconv.Itoa(claims.Port))
	conn, errDial := (&net.Dialer{}).DialContext(dialCtx, "tcp", addr)
	if errDial != nil {
		return response, errDial
	}
	defer func() {
		_ = conn.Close()
	}()
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, errWrite := conn.Write(encodeRESPArray("CERTIFICATE", "REQUEST", claims.CertificateID, claims.EnrollmentSecret, string(csrPEM))); errWrite != nil {
		return response, errWrite
	}
	raw, errRead := readRESPBulk(bufio.NewReader(conn))
	if errRead != nil {
		return response, errRead
	}
	if errUnmarshal := json.Unmarshal(raw, &response); errUnmarshal != nil {
		return response, errUnmarshal
	}
	if !response.OK {
		return response, fmt.Errorf("home certificate request failed")
	}
	return response, nil
}

func encodeRESPArray(args ...string) []byte {
	var buf bytes.Buffer
	buf.WriteString("*")
	buf.WriteString(strconv.Itoa(len(args)))
	buf.WriteString("\r\n")
	for _, arg := range args {
		buf.WriteString("$")
		buf.WriteString(strconv.Itoa(len(arg)))
		buf.WriteString("\r\n")
		buf.WriteString(arg)
		buf.WriteString("\r\n")
	}
	return buf.Bytes()
}

func readRESPBulk(reader *bufio.Reader) ([]byte, error) {
	prefix, errRead := reader.ReadByte()
	if errRead != nil {
		return nil, errRead
	}
	switch prefix {
	case '$':
		line, errLine := reader.ReadString('\n')
		if errLine != nil {
			return nil, errLine
		}
		size, errSize := strconv.Atoi(strings.TrimSpace(line))
		if errSize != nil {
			return nil, errSize
		}
		if size < 0 {
			return nil, fmt.Errorf("home certificate request returned nil")
		}
		payload := make([]byte, size+2)
		if _, errFull := io.ReadFull(reader, payload); errFull != nil {
			return nil, errFull
		}
		return payload[:size], nil
	case '-':
		line, errLine := reader.ReadString('\n')
		if errLine != nil {
			return nil, errLine
		}
		return nil, fmt.Errorf("%s", strings.TrimSpace(line))
	default:
		return nil, fmt.Errorf("home certificate request returned unsupported resp prefix %q", prefix)
	}
}

func fileExists(path string) bool {
	info, errStat := os.Stat(path)
	return errStat == nil && !info.IsDir()
}
